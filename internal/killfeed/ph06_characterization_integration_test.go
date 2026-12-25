//go:build integration

package killfeed

import (
	"fmt"
	"testing"
	"time"
)

// PH06 characterization (production hardening, phase 3). Like the B10 tests these change
// nothing: they pin what the stored identity does today for the cases the B10 and F9 tests do
// not already cover, on PostgreSQL, with the production engine, parser, queue and repositories.
//
// Already pinned elsewhere, and not repeated here:
//   - the same record fetched twice by a new process ............ TestB10ConsecutiveIdenticalLinesPostgres (replay half)
//   - overlap on rotation, the old boot's tail .................. TestB10TwoBootsPostgres
//   - a restart on the other mount ............................... TestB10ColdRestartOnAlternateMountPostgres
//   - truncated files, partial lines ............................. TestB10TruncationPostgres, TestB10PartialLinePostgres
//   - two processes on one file .................................. TestB10OverlapPostgres
//   - two servers of one guild, two boots on two days ............ TestB10SameDetailsOnAnotherServerOrBootPostgres
//   - rows without origin metadata, old and new writers together . TestF9* (killfeed, repository, app)
//   - a failed checkpoint read is not a first install ............ TestB10FailedCheckpointRead*Postgres

const ph06Boot = "DayZServer_PS4_x64_2026-12-20_10-00-00.ADM"

// ph06Filler is a line that is not stored (a connect), carrying only a clock.
func ph06Filler(clock, player string) string {
	return fmt.Sprintf(`%s | Player "%s" (id=%s) is connected`+"\n", clock, player, "id-"+player)
}

// Two DIFFERENT source records with identical details in one ADM file and the same clock second,
// with other lines between them and read in two separate downloads, by two separate processes.
// Nothing in the log tells a second event from a line the game wrote twice, and a player cannot
// die twice within one second, so it is one event: stored, posted and rewarded once.
func TestPH06TwoRecordsSameSecondSameFilePostgres(t *testing.T) {
	w := newB10World(t, "ph06-same-second", 1)
	f := newBootFake()
	p := b10Noftp + "/" + ph06Boot
	head := quietADM("2026-12-20", "10:00:00")
	f.put(p, head, b10T0)
	proc := w.start(f, 0)
	proc.poll()

	kill, death := b10Kill("10:30:00", "V", "K"), b10Death("10:30:05", "Starved")
	first := head + kill + death
	f.put(p, first, b10T0.Add(30*time.Minute))
	proc.poll()
	w.want("first records", 1, 1)

	// The same two lines again at other byte offsets, behind other lines, in another download.
	second := first + ph06Filler("10:30:00", "Other") + kill + ph06Filler("10:30:05", "Other2") + death
	f.put(p, second, b10T0.Add(31*time.Minute))
	proc.poll()
	w.want("a second record of each, same second, same process (memory)", 1, 1)

	// And once more read by a new process that has nothing in memory: the stored key decides.
	proc.stop()
	third := second + kill + death
	f.put(p, third, b10T0.Add(32*time.Minute))
	fresh := w.start(f, 0)
	fresh.poll()
	if got := fresh.engine.metrics.ExplicitKillsParsed; got != 1 {
		t.Fatalf("the new process parsed %d kill lines, want 1 (the third record)", got)
	}
	w.want("a third record of each, read by a new process (stored key)", 1, 1)
}

// The same file read through the other Nitrado mount from byte zero: the boot is the file's own
// name, so every line is the event it was under the first mount.
func TestPH06SameFileThroughTheOtherMountPostgres(t *testing.T) {
	w := newB10World(t, "ph06-mounts", 1)
	f := newBootFake()
	noftp, ftp := b10Noftp+"/"+ph06Boot, b10Ftp+"/"+ph06Boot
	head := quietADM("2026-12-20", "10:00:00")
	f.put(noftp, head, b10T0)
	proc := w.start(f, 0)
	proc.poll()
	content := head + b10Kill("10:30:00", "V", "K") + b10Death("10:30:05", "Starved")
	f.put(noftp, content, b10T0.Add(30*time.Minute))
	proc.poll()
	w.want("read under noftp", 1, 1)
	proc.stop()

	// Only the ftproot copy is listed now and the stored position is lost: the whole file is
	// read again under the other path.
	f.mu.Lock()
	delete(f.files, noftp)
	f.mu.Unlock()
	f.put(ftp, content, b10T0.Add(31*time.Minute))
	if _, err := w.pool.Exec(w.ctx, `UPDATE adm_checkpoints SET adm_filename=$3, byte_offset=0, pending_partial_line='' WHERE guild_id=$1 AND server_id=$2`,
		w.guildID, w.servers[0], ftp); err != nil {
		t.Fatal(err)
	}
	second := w.start(f, 0)
	second.poll()
	if got := second.engine.metrics.ExplicitKillsParsed; got != 1 {
		t.Fatalf("the read under ftproot parsed %d kill lines, want 1 (the bytes really were read again)", got)
	}
	w.want("read again under ftproot", 1, 1)
}

// A file whose name carries no boot stamp names no boot: when a second boot writes the same
// details at the same clock second under the same name, the stored key is the same and the
// second event is not stored. DayZ on console stamps every boot's file name, so this needs a
// provider that renames or reuses the file.
func TestPH06NoBootStampIsOneBootPostgres(t *testing.T) {
	w := newB10World(t, "ph06-plain", 1)
	f := newBootFake()
	p := b10Noftp + "/" + b10Plain
	f.put(p, "", b10T0)
	proc := w.start(f, 0)
	proc.poll()
	boot1 := quietADM("2026-12-20", "10:00:00") + b10Kill("10:30:00", "V", "K") + b10Death("10:30:05", "Starved")
	f.put(p, boot1, b10T0.Add(30*time.Minute))
	proc.poll()
	w.want("first boot", 1, 1)
	proc.stop()

	// The next day's boot under the same name, longer than the first, read from byte zero.
	boot2 := quietADM("2026-12-21", "10:00:00") + ph06Filler("10:10:00", "Other") + b10Kill("10:30:00", "V", "K") + b10Death("10:30:05", "Starved")
	f.put(p, boot2, b10T0.Add(24*time.Hour+30*time.Minute))
	if _, err := w.pool.Exec(w.ctx, `UPDATE adm_checkpoints SET byte_offset=0, pending_partial_line='' WHERE guild_id=$1 AND server_id=$2`,
		w.guildID, w.servers[0]); err != nil {
		t.Fatal(err)
	}
	second := w.start(f, 0)
	second.poll()
	if got := second.engine.metrics.ExplicitKillsParsed; got != 1 {
		t.Fatalf("the second boot parsed %d kill lines, want 1", got)
	}
	// Known limit, pinned: the second boot's kill and death are answered as duplicates.
	w.want("second boot under the same unstamped name", 1, 1)
}

// ph06TwoDayBoot is one boot's ADM that runs over midnight: the same kill and the same death at
// the same clock second on its first and on its second day.
func ph06TwoDayBoot() (head, day1, day2 string) {
	head = quietADM("2026-12-20", "10:00:00")
	kill, death := b10Kill("12:00:00", "V", "K"), b10Death("12:00:30", "Starved")
	day1 = kill + death + ph06Filler("23:59:50", "Late")
	day2 = ph06Filler("00:00:10", "Early") + kill + death
	return head, day1, day2
}

// One boot over two days, the same details at the same clock second on both. With the default
// setting the second day's kill and death are answered as duplicates of the first day's: the
// stored key has the boot in it, not the day.
//
// This is the remaining same-file collision the release notes of migration 0147 name. It is
// pinned here as it stands; TestPH06OccurrenceEnforced* (ph06_occurrence_integration_test.go)
// hold the stronger guarantee for a server on which occurrence identity is switched on.
func TestPH06OneBootTwoDaysDefaultPostgres(t *testing.T) {
	w := newB10World(t, "ph06-two-days", 1)
	f := newBootFake()
	p := b10Noftp + "/" + ph06Boot
	head, day1, day2 := ph06TwoDayBoot()
	f.put(p, head, b10T0)
	proc := w.start(f, 0)
	proc.poll()
	f.put(p, head+day1, b10T0.Add(14*time.Hour))
	proc.poll()
	w.want("day one", 1, 1)
	f.put(p, head+day1+day2, b10T0.Add(26*time.Hour+time.Minute))
	proc.poll()
	if got := proc.engine.metrics.ExplicitKillsParsed; got != 2 {
		t.Fatalf("parsed %d kill lines, want 2 (day two's line was read)", got)
	}
	w.want("day two, default setting: answered as day one's events", 1, 1)
}
