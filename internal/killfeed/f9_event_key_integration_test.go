//go:build integration

package killfeed

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository/prev0147"
)

// F9: the event key across binaries, on PostgreSQL, with the production engine, parser, queue and
// repositories (the b10 fixture; only the Nitrado file server is a fake).
//
// "The previous binary" is the persistence store of the commit before migration 0147
// (package prev0147: its insert statements, frozen), behind today's engine. It writes rows in the
// old format - the fingerprint, no identity key - on the migrated schema, as an old process still
// running during a deploy does, and it reads lines again the way a rolled-back binary would:
// knowing the fingerprint only.

func (w *b10World) startPrevious(src LogSource, idx int, opts ...b10Opt) *b10Proc {
	w.t.Helper()
	return w.startWith(prev0147.NewStore(w.pool), src, idx, opts...)
}

// rewind moves server idx's stored read position to offset, as a crash before the checkpoint was
// saved leaves it.
func (w *b10World) rewind(idx int, offset int) {
	w.t.Helper()
	tag, err := w.pool.Exec(w.ctx, `UPDATE adm_checkpoints SET byte_offset=$3, pending_partial_line='' WHERE guild_id=$1 AND server_id=$2`,
		w.guildID, w.servers[idx], offset)
	if err != nil || tag.RowsAffected() != 1 {
		w.t.Fatalf("rewind of server %d: %d rows, %v", idx, tag.RowsAffected(), err)
	}
}

// keys counts the guild's kill rows by how they are stored: under the fingerprint without an
// identity key (the previous binary's format), under the fingerprint with a key (this binary's
// usual row), and under "v2:"+key (a second event with a fingerprint that was taken).
func (w *b10World) keys() (oldFormat, withKey, underKey int) {
	w.t.Helper()
	if err := w.pool.QueryRow(w.ctx, `SELECT COUNT(*) FILTER (WHERE event_key_v2 IS NULL),
 COUNT(*) FILTER (WHERE event_key_v2 IS NOT NULL AND event_fingerprint NOT LIKE 'v2:%'),
 COUNT(*) FILTER (WHERE event_fingerprint = 'v2:'||event_key_v2) FROM kills WHERE guild_id=$1`, w.guildID).Scan(&oldFormat, &withKey, &underKey); err != nil {
		w.t.Fatal(err)
	}
	return
}

func (w *b10World) wantKeys(what string, oldFormat, withKey, underKey int) {
	w.t.Helper()
	if a, b, c := w.keys(); a != oldFormat || b != withKey || c != underKey {
		w.t.Fatalf("%s: kill rows = %d old format, %d with a key, %d under their key; want %d, %d, %d", what, a, b, c, oldFormat, withKey, underKey)
	}
}

// pollTogether lets several processes read at the same time, as the two processes of a deploy do.
func pollTogether(t *testing.T, procs ...*b10Proc) {
	t.Helper()
	var wg sync.WaitGroup
	for _, proc := range procs {
		wg.Add(1)
		go func(proc *b10Proc) {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				proc.engine.lastBootScan = time.Time{}
				if err := proc.engine.PollOnce(context.Background()); err != nil {
					t.Error(err)
				}
			}
		}(proc)
	}
	wg.Wait()
}

// Kills and a death recorded BEFORE the change (old-format rows), then the same lines through
// this binary in every way a line is read again: the whole old log by a new process, a restart
// in the middle of the file with new lines behind it, two overlapping processes (the previous
// binary and this one) on a growing file, both from byte zero at once, and the previous binary
// alone once more. Each kill and death is stored, posted and rewarded once.
func TestF9KillsStoredByThePreviousBinaryPostgres(t *testing.T) {
	w := newB10World(t, "f9-previous", 1)
	f := newBootFake()
	p := b10Noftp + "/DayZServer_PS4_x64_2026-12-20_10-00-00.ADM"
	head := quietADM("2026-12-20", "10:00:00")
	f.put(p, head, b10T0)
	previous := w.startPrevious(f, 0)
	previous.poll() // first install: baseline at the end of the header
	k1 := b10Kill("10:30:00", "V1", "K")
	content := head + k1 + b10Kill("10:30:01", "V2", "K") + b10Death("10:31:00", "Starved1") + b10Kill("10:32:00", "V3", "K")
	f.put(p, content, b10T0.Add(time.Minute))
	previous.poll()
	w.want("stored by the previous binary", 3, 1)
	w.wantKeys("stored by the previous binary", 3, 0, 0)
	previous.stop()

	// 1. Old-log replay: this binary reads the whole file again from byte zero.
	w.rewind(0, 0)
	f.put(p, content, b10T0.Add(2*time.Minute))
	replay := w.start(f, 0)
	replay.poll()
	if m := replay.engine.metrics; m.ExplicitKillsParsed != 3 || m.DeathsParsed != 1 {
		t.Fatalf("the replay parsed %d kills and %d deaths, want 3 and 1", m.ExplicitKillsParsed, m.DeathsParsed)
	}
	w.want("old log read again by this binary", 3, 1)
	w.wantKeys("old log read again by this binary", 3, 0, 0)
	replay.stop()

	// 2. Restart in the middle of the file: the stored position is after the first kill, and the
	// game wrote two kills and a death while no bot was running.
	w.rewind(0, len(head+k1))
	content += b10Kill("10:40:00", "V4", "K") + b10Death("10:40:30", "Starved2") + b10Kill("10:41:00", "V5", "K")
	f.put(p, content, b10T0.Add(3*time.Minute))
	resumed := w.start(f, 0)
	resumed.poll()
	if m := resumed.engine.metrics; m.ExplicitKillsParsed != 4 || m.DeathsParsed != 2 {
		t.Fatalf("the restart mid-file parsed %d kills and %d deaths, want 4 and 2 (2 old kills, 1 old death, the new lines)", m.ExplicitKillsParsed, m.DeathsParsed)
	}
	w.want("restart mid-file", 5, 2)
	w.wantKeys("restart mid-file", 3, 2, 0) // the new kills carry a key and keep the fingerprint

	// 3. Two overlapping processes on the growing file: the previous binary joins this one.
	joined := w.startPrevious(f, 0)
	joined.poll()
	w.want("after the previous binary joined", 5, 2)
	for i := 0; i < 6; i++ {
		content += b10Kill(fmt.Sprintf("10:50:%02d", i), fmt.Sprintf("W%02d", i), "K") + b10Death(fmt.Sprintf("10:50:%02d", i), fmt.Sprintf("S%02d", i))
		f.put(p, content, b10T0.Add(time.Duration(10+i)*time.Minute))
		pollTogether(t, resumed, joined)
	}
	w.want("6 rounds read by both binaries at once", 11, 8)
	if a, b, c := w.keys(); a+b != 11 || c != 0 {
		t.Fatalf("after the overlap: %d old format + %d with a key + %d under their key, want 11 rows and none under a key", a, b, c)
	}
	resumed.stop()
	joined.stop()

	// 4. Both binaries read the whole file from byte zero at the same time.
	w.rewind(0, 0)
	f.put(p, content, b10T0.Add(30*time.Minute))
	again, againPrevious := w.start(f, 0), w.startPrevious(f, 0)
	pollTogether(t, again, againPrevious)
	for _, proc := range []*b10Proc{again, againPrevious} {
		if got := proc.engine.metrics.ExplicitKillsParsed; got != 11 {
			t.Fatalf("a process of the overlapping replay parsed %d kill lines, want 11", got)
		}
	}
	w.want("whole file read again by both binaries at once", 11, 8)
	again.stop()
	againPrevious.stop()

	// 5. A code rollback: the previous binary alone reads everything again.
	w.rewind(0, 0)
	f.put(p, content, b10T0.Add(31*time.Minute))
	rolledBack := w.startPrevious(f, 0)
	rolledBack.poll()
	if got := rolledBack.engine.metrics.ExplicitKillsParsed; got != 11 {
		t.Fatalf("the rolled-back binary parsed %d kill lines, want 11", got)
	}
	w.want("whole file read again by the previous binary", 11, 8)
}

// Events recorded AFTER the change, including the ones stored under their version-2 key (the same
// details on a second server and in a second boot), then a code rollback without undoing the
// migration: the previous binary reads the same lines again and stores, posts and rewards
// nothing; it keeps working for new lines; and this binary recognises what it wrote meanwhile.
func TestF9EventsStoredUnderTheirKeySurviveARollbackPostgres(t *testing.T) {
	w := newB10World(t, "f9-rollback", 2)
	// Both game servers booted in the same second: the same ADM file name on both.
	boot1 := b10Noftp + "/DayZServer_PS4_x64_2026-12-20_10-00-00.ADM"
	boot2 := b10Noftp + "/DayZServer_PS4_x64_2026-12-21_10-00-00.ADM"
	head1, head2 := quietADM("2026-12-20", "10:00:00"), quietADM("2026-12-21", "10:00:00")
	line, died := b10Kill("16:40:12", "V", "K"), b10Death("16:41:00", "Starved")
	files := []*bootFake{newBootFake(), newBootFake()}
	var procs []*b10Proc
	for i := range w.servers {
		files[i].put(boot1, head1, b10T0)
		procs = append(procs, w.start(files[i], i))
		procs[i].poll()
	}
	content1 := head1 + line + died
	for i := range w.servers {
		files[i].put(boot1, content1, b10T0.Add(time.Minute))
		procs[i].poll()
	}
	w.want("the same two lines on both servers", 2, 2)
	w.wantKeys("the same two lines on both servers", 0, 1, 1)
	for _, proc := range procs {
		proc.stop()
	}

	// Rollback 1: the previous binary reads both files again from byte zero.
	for i := range w.servers {
		w.rewind(i, 0)
		files[i].put(boot1, content1, b10T0.Add(2*time.Minute))
		old := w.startPrevious(files[i], i)
		old.poll()
		if m := old.engine.metrics; m.ExplicitKillsParsed != 1 || m.DeathsParsed != 1 {
			t.Fatalf("server %d: the previous binary parsed %d kills and %d deaths, want 1 and 1", i, m.ExplicitKillsParsed, m.DeathsParsed)
		}
		old.stop()
	}
	w.want("both files read again by the previous binary", 2, 2)

	// Forward again: server A's game server restarts (a new boot file) and the same second comes
	// round with the same details. This binary stores it as the third event.
	a := w.start(files[0], 0)
	a.poll()
	content2 := head2 + line + died
	files[0].put(boot2, content2, b10T0.Add(24*time.Hour))
	a.poll()
	if got := a.engine.selected.Path; got != boot2 {
		t.Fatalf("selected %s, want the new boot", got)
	}
	w.want("the same two lines in server A's next boot", 3, 3)
	w.wantKeys("the same two lines in server A's next boot", 0, 1, 2)
	a.stop()

	// Rollback 2: the previous binary reads the new boot again, alone and then together with this
	// binary, from byte zero.
	w.rewind(0, 0)
	files[0].put(boot2, content2, b10T0.Add(24*time.Hour+time.Minute))
	old := w.startPrevious(files[0], 0)
	old.poll()
	if got := old.engine.metrics.ExplicitKillsParsed; got != 1 {
		t.Fatalf("the previous binary parsed %d kill lines of the new boot, want 1", got)
	}
	w.want("the new boot read again by the previous binary", 3, 3)
	old.stop()
	w.rewind(0, 0)
	files[0].put(boot2, content2, b10T0.Add(24*time.Hour+2*time.Minute))
	both := []*b10Proc{w.start(files[0], 0), w.startPrevious(files[0], 0)}
	pollTogether(t, both...)
	w.want("the new boot read again by both binaries at once", 3, 3)
	both[0].stop()

	// The rolled-back binary keeps working: a new line is stored by it (old format) ...
	content2 += b10Kill("16:50:00", "V", "K")
	files[0].put(boot2, content2, b10T0.Add(24*time.Hour+3*time.Minute))
	both[1].poll()
	w.want("a new kill stored by the previous binary after the rollback", 4, 3)
	w.wantKeys("a new kill stored by the previous binary after the rollback", 1, 1, 2)
	both[1].stop()

	// ... and after the next deploy this binary recognises it.
	w.rewind(0, 0)
	files[0].put(boot2, content2, b10T0.Add(24*time.Hour+4*time.Minute))
	forward := w.start(files[0], 0)
	forward.poll()
	if got := forward.engine.metrics.ExplicitKillsParsed; got != 2 {
		t.Fatalf("this binary parsed %d kill lines of the new boot, want 2", got)
	}
	w.want("everything read again by this binary", 4, 3)
	w.wantKeys("everything read again by this binary", 1, 1, 2)
}

// An old-format row and the same details elsewhere: on another server of the guild and in
// another boot of the same server they are new events; in the same boot file listed under the
// other Nitrado mount they are the same event.
func TestF9SameDetailsBesideAnOldFormatRowPostgres(t *testing.T) {
	w := newB10World(t, "f9-beside", 2)
	boot1 := "DayZServer_PS4_x64_2026-12-20_10-00-00.ADM"
	boot2 := "DayZServer_PS4_x64_2026-12-21_10-00-00.ADM"
	head1, head2 := quietADM("2026-12-20", "10:00:00"), quietADM("2026-12-21", "10:00:00")
	line, died := b10Kill("16:40:12", "V", "K"), b10Death("16:41:00", "Starved")
	fa, fb := newBootFake(), newBootFake()

	fa.put(b10Noftp+"/"+boot1, head1, b10T0)
	previous := w.startPrevious(fa, 0)
	previous.poll()
	content1 := head1 + line + died
	fa.put(b10Noftp+"/"+boot1, content1, b10T0.Add(time.Minute))
	previous.poll()
	w.want("server A, stored by the previous binary", 1, 1)
	w.wantKeys("server A, stored by the previous binary", 1, 0, 0)
	previous.stop()

	// The same boot file, now listed only under the other mount (F3: the checkpoint is resumed
	// there), read again from byte zero by this binary: the same events.
	w.rewind(0, 0)
	delete(fa.files, b10Noftp+"/"+boot1)
	fa.put(b10Ftp+"/"+boot1, content1, b10T0.Add(2*time.Minute))
	alias := w.start(fa, 0)
	alias.poll()
	if m := alias.engine.metrics; m.ExplicitKillsParsed != 1 || m.DeathsParsed != 1 {
		t.Fatalf("on the other mount this binary parsed %d kills and %d deaths, want 1 and 1", m.ExplicitKillsParsed, m.DeathsParsed)
	}
	w.want("the same file under the other mount", 1, 1)

	// Another server of the guild writes the same two lines.
	fb.put(b10Noftp+"/"+boot1, head1, b10T0)
	b := w.start(fb, 1)
	b.poll()
	fb.put(b10Noftp+"/"+boot1, content1, b10T0.Add(time.Minute))
	b.poll()
	w.want("server B's own kill and death", 2, 2)
	w.wantKeys("server B's own kill and death", 1, 0, 1)

	// Server A's next boot writes them too.
	fa.put(b10Ftp+"/"+boot2, head2+line+died, b10T0.Add(24*time.Hour))
	alias.poll()
	w.want("server A's next boot", 3, 3)
	w.wantKeys("server A's next boot", 1, 0, 2)
	// The first row is still exactly what the previous binary wrote.
	var session string
	var key *string
	if err := w.pool.QueryRow(w.ctx, `SELECT session_id, event_key_v2 FROM kills WHERE guild_id=$1 AND server_id=$2 AND event_fingerprint NOT LIKE 'v2:%'`,
		w.guildID, w.servers[0]).Scan(&session, &key); err != nil {
		t.Fatal(err)
	}
	if key != nil {
		t.Fatalf("the previous binary's row was given a key (%s): existing rows must not be rewritten", *key)
	}
}

// The restart scenarios of restart_safety_test.go (kills written while the bot was down, a restart
// in the middle of a batch, two overlapping processes) with the two processes being two different
// binaries, in both orders: a deploy (previous, then this) and a rollback (this, then previous).
func TestF9RestartScenariosAcrossBinariesPostgres(t *testing.T) {
	scenarios := []struct {
		name string
		run  func(*testing.T, int64, restartDB)
		rows int
	}{
		{"kills while down", runKillsWhileDownArePostedInOrder, 10},
		{"restart mid-batch", runRestartMidBatchPostsEachKillOnce, 6},
		{"overlapping processes", runOverlappingProcessesPostEachKillOnce, 25},
	}
	service := int64(90000140)
	for _, order := range []struct {
		name          string
		previousFirst bool
	}{{"deploy: previous binary then this one", true}, {"rollback: this binary then the previous one", false}} {
		for _, sc := range scenarios {
			service++
			id := service
			t.Run(order.name+"/"+sc.name, func(t *testing.T) {
				db, storedKills := pgRestartDB(t, fmt.Sprintf("f9-%d", id))
				previous := prev0147.NewStore(b10Pool(t))
				if order.previousFirst {
					db.stores[0] = previous
				} else {
					db.stores[1] = previous
				}
				sc.run(t, id, db)
				if got := storedKills(); got != sc.rows {
					t.Fatalf("kills rows = %d, want %d", got, sc.rows)
				}
			})
		}
	}
}
