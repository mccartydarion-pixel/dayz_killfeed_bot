//go:build integration

package killfeed

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/repository/prevph06"
)

// PH06: occurrence identity (occurrence.go, repository/event_identity.go step 4) on PostgreSQL,
// with the production engine, parser, queue and repositories; only the Nitrado file server is a
// fake. The fixture is ph06TwoDayBoot: one boot over midnight with the same kill and the same
// death at the same clock second on both days.
//
// "The previous binary" is package prevph06: the insert rule of commit 9a66f4b, frozen, behind
// today's engine with occurrence identity off - an old process during a deploy, or a rollback.

var (
	ph06Enforce = b10Opt(func(e *Engine) { e.SetOccurrenceMode(OccurrenceEnforce) })
	ph06Observe = b10Opt(func(e *Engine) { e.SetOccurrenceMode(OccurrenceObserve) })
	ph06Off     = b10Opt(func(e *Engine) { e.SetOccurrenceMode(OccurrenceOff) })
)

func (w *b10World) startPreviousPH06(src LogSource, idx int) *b10Proc {
	w.t.Helper()
	return w.startWith(prevph06.NewStore(w.pool), src, idx, ph06Off)
}

// epochs lists the guild's kill rows as "<epoch or null>" in id order.
func (w *b10World) epochs(table string) []string {
	w.t.Helper()
	rows, err := w.pool.Query(w.ctx, `SELECT COALESCE(occurrence_epoch::text, 'null') FROM `+table+` WHERE guild_id=$1 ORDER BY id`, w.guildID)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			w.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func (w *b10World) wantEpochs(what, table string, want ...string) {
	w.t.Helper()
	if got := w.epochs(table); fmt.Sprint(got) != fmt.Sprint(want) {
		w.t.Fatalf("%s: %s epochs = %v, want %v", what, table, got, want)
	}
}

func (w *b10World) occurrenceState(idx int) string {
	w.t.Helper()
	var state *string
	if err := w.pool.QueryRow(w.ctx, `SELECT occurrence_state FROM adm_checkpoints WHERE guild_id=$1 AND server_id=$2 ORDER BY updated_at DESC LIMIT 1`,
		w.guildID, w.servers[idx]).Scan(&state); err != nil {
		w.t.Fatal(err)
	}
	if state == nil {
		return ""
	}
	return *state
}

func ph06Outcome(name string) int64 { return repository.EventIdentityOutcomes()[name] }

// ph06EarlierBoot is the boot before ph06Boot. A reader knows a file's epochs only when it
// followed the file from its first byte, and a first install starts at the END of the file it
// finds (TestB10FirstInstallSkipsHistoryPostgres). So every scenario here starts as a running
// bot does: it is already following an earlier boot when the game server boots again, and reads
// the new boot's file from byte zero.
const ph06EarlierBoot = "DayZServer_PS4_x64_2026-12-19_10-00-00.ADM"

// ph06Follow starts a process for server idx on f, lets it settle on the earlier boot and then
// shows it boot (header only), which it follows from byte zero.
func ph06Follow(t *testing.T, w *b10World, f *bootFake, idx int, boot, head string, start func() *b10Proc) *b10Proc {
	t.Helper()
	f.put(b10Noftp+"/"+ph06EarlierBoot, quietADM("2026-12-19", "10:00:00"), b10T0.Add(-24*time.Hour))
	proc := start()
	proc.poll()
	f.put(boot, head, b10T0)
	proc.poll()
	if got := proc.engine.selected.Path; got != boot {
		t.Fatalf("selected %s, want the new boot %s", got, boot)
	}
	if state := decodeOccurrenceState(w.occurrenceState(idx)); proc.engine.occurrenceMode != OccurrenceOff && (!state.known() || state.offset != int64(len(head))) {
		t.Fatalf("the new boot's header was not followed from byte zero: stored state %+v", state)
	}
	return proc
}

// ph06World is one server whose bot followed the two-day boot from its first byte (header read).
func ph06World(t *testing.T, label string, opts ...b10Opt) (w *b10World, f *bootFake, path, head, day1, day2 string, proc *b10Proc) {
	t.Helper()
	w = newB10World(t, label, 1)
	f = newBootFake()
	path = b10Noftp + "/" + ph06Boot
	head, day1, day2 = ph06TwoDayBoot()
	proc = ph06Follow(t, w, f, 0, path, head, func() *b10Proc { return w.start(f, 0, opts...) })
	return
}

// The stronger guarantee that replaces TestPH06OneBootTwoDaysDefaultPostgres's last assertion
// where occurrence identity is enforced: both days' events are stored, posted and rewarded once,
// however often and by whomever the file is read again.
func TestPH06OccurrenceEnforcedTwoDaysPostgres(t *testing.T) {
	t.Run("day by day, then the whole file again", func(t *testing.T) {
		w, f, p, head, day1, day2, proc := ph06World(t, "ph06-enf", ph06Enforce)
		f.put(p, head+day1, b10T0.Add(14*time.Hour))
		proc.poll()
		w.want("day one", 1, 1)
		stored := ph06Outcome(repository.OutcomeOccurrenceStored)
		f.put(p, head+day1+day2, b10T0.Add(26*time.Hour+time.Minute))
		proc.poll()
		w.want("day two: its own kill and death", 2, 2)
		w.wantEpochs("day two", "kills", "0", "1")
		if got := ph06Outcome(repository.OutcomeOccurrenceStored) - stored; got != 2 {
			t.Fatalf("occurrences stored = %d, want 2 (one kill, one death)", got)
		}
		proc.stop()

		// A new process reads the whole file again from byte zero: nothing is added.
		w.rewind(0, 0)
		f.put(p, head+day1+day2, b10T0.Add(27*time.Hour))
		again := w.start(f, 0, ph06Enforce)
		again.poll()
		if got := again.engine.metrics.ExplicitKillsParsed; got != 2 {
			t.Fatalf("the replay parsed %d kill lines, want 2", got)
		}
		w.want("the whole file again", 2, 2)
		again.stop()

		// And the previous binary reads it again (a rollback): nothing is added either.
		w.rewind(0, 0)
		f.put(p, head+day1+day2, b10T0.Add(28*time.Hour))
		previous := w.startPreviousPH06(f, 0)
		previous.poll()
		if got := previous.engine.metrics.ExplicitKillsParsed; got != 2 {
			t.Fatalf("the previous binary parsed %d kill lines, want 2", got)
		}
		w.want("the whole file again by the previous binary", 2, 2)
	})

	t.Run("both days in one download", func(t *testing.T) {
		w, f, p, head, day1, day2, proc := ph06World(t, "ph06-enf-one", ph06Enforce)
		f.put(p, head+day1+day2, b10T0.Add(26*time.Hour))
		proc.poll()
		w.want("both days read in one go (the 90 s window tells the epochs apart)", 2, 2)
	})

	t.Run("a restart between the days", func(t *testing.T) {
		w, f, p, head, day1, day2, proc := ph06World(t, "ph06-enf-restart", ph06Enforce)
		f.put(p, head+day1, b10T0.Add(14*time.Hour))
		proc.poll()
		proc.stop()
		if w.occurrenceState(0) == "" {
			t.Fatal("no epoch state was stored with the checkpoint")
		}
		f.put(p, head+day1+day2, b10T0.Add(26*time.Hour))
		second := w.start(f, 0, ph06Enforce)
		second.poll()
		if !second.engine.diagnostics.Snapshot().CheckpointResumed {
			t.Fatal("the restart was meant to resume from the checkpoint")
		}
		w.want("day two read by a process that resumed with the stored epoch state", 2, 2)
		w.wantEpochs("after the restart", "kills", "0", "1")
	})

	t.Run("a restart between the days onto the other mount", func(t *testing.T) {
		w, f, noftp, head, day1, day2, proc := ph06World(t, "ph06-enf-mount", ph06Enforce)
		f.put(noftp, head+day1, b10T0.Add(14*time.Hour))
		proc.poll()
		proc.stop()
		f.mu.Lock()
		delete(f.files, noftp)
		f.mu.Unlock()
		f.put(b10Ftp+"/"+ph06Boot, head+day1+day2, b10T0.Add(26*time.Hour))
		second := w.start(f, 0, ph06Enforce)
		second.poll()
		w.want("day two read through the other mount", 2, 2)
	})

	t.Run("three days", func(t *testing.T) {
		w, f, p, head, day1, day2, proc := ph06World(t, "ph06-enf-three", ph06Enforce)
		day3 := ph06Filler("23:59:55", "Late2") + ph06Filler("00:00:05", "Early2") + b10Kill("12:00:00", "V", "K") + b10Death("12:00:30", "Starved")
		f.put(p, head+day1+day2+day3, b10T0.Add(50*time.Hour))
		proc.poll()
		w.want("three days", 3, 3)
		w.wantEpochs("three days", "deaths", "0", "0", "1", "1", "2", "2")
	})

	t.Run("the same second on day two, twice", func(t *testing.T) {
		// Two records with the same details in the same epoch stay one event: in one download
		// (the 90 s window) and in two (the stored occurrence). Each is counted as the bounded
		// ambiguity it is.
		w, f, p, head, day1, day2, proc := ph06World(t, "ph06-enf-twice", ph06Enforce)
		kill := b10Kill("12:00:00", "V", "K")
		repeat := ph06Outcome(repository.OutcomeRepeatRecord)
		content := head + day1 + day2 + ph06Filler("12:00:00", "Other") + kill
		f.put(p, content, b10T0.Add(26*time.Hour))
		proc.poll()
		w.want("a second record on day two, same download", 2, 2)
		if got := ph06Outcome(repository.OutcomeRepeatRecord) - repeat; got != 1 {
			t.Fatalf("repeat records counted in memory = %d, want 1", got)
		}
		proc.stop()
		content += ph06Filler("12:00:00", "Other2") + kill
		f.put(p, content, b10T0.Add(27*time.Hour))
		again := w.start(f, 0, ph06Enforce)
		again.poll()
		if got := again.engine.metrics.ExplicitKillsParsed; got != 1 {
			t.Fatalf("the new process parsed %d kill lines, want 1 (the third record)", got)
		}
		w.want("a third record on day two, read by a new process", 2, 2)
		if got := ph06Outcome(repository.OutcomeRepeatRecord) - repeat; got != 2 {
			t.Fatalf("repeat records counted = %d, want 2 (one in memory, one against the stored occurrence)", got)
		}
	})
}

// The same two-day boot on two servers, and in two boots of one server: every (server, boot,
// epoch) is its own event, once.
func TestPH06OccurrenceEnforcedAcrossServersAndBootsPostgres(t *testing.T) {
	w := newB10World(t, "ph06-enf-many", 2)
	head, day1, day2 := ph06TwoDayBoot()
	content := head + day1 + day2
	files := []*bootFake{newBootFake(), newBootFake()}
	p := b10Noftp + "/" + ph06Boot
	for i := range w.servers {
		proc := ph06Follow(t, w, files[i], i, p, head, func() *b10Proc { return w.start(files[i], i, ph06Enforce) })
		files[i].put(p, content, b10T0.Add(26*time.Hour))
		proc.poll()
		proc.stop()
	}
	w.want("two servers, two days each", 4, 4)

	// Server A boots again and its new boot runs over midnight with the same lines.
	bootB := b10Noftp + "/DayZServer_PS4_x64_2026-12-22_10-00-00.ADM"
	proc := w.start(files[0], 0, ph06Enforce)
	proc.poll()
	headB := quietADM("2026-12-22", "10:00:00")
	files[0].put(bootB, headB, b10T0.Add(48*time.Hour))
	proc.poll()
	if got := proc.engine.selected.Path; got != bootB {
		t.Fatalf("selected %s, want the newer boot", got)
	}
	files[0].put(bootB, headB+day1+day2, b10T0.Add(74*time.Hour))
	proc.poll()
	w.want("a second boot of server A, two days", 6, 6)
	proc.stop()

	// Everything again, by new processes from byte zero.
	for i, path := range []string{bootB, p} {
		if _, err := w.pool.Exec(w.ctx, `UPDATE adm_checkpoints SET byte_offset=0, pending_partial_line='', occurrence_state=NULL WHERE guild_id=$1 AND server_id=$2`,
			w.guildID, w.servers[i]); err != nil {
			t.Fatal(err)
		}
		bf := files[i].files[path]
		files[i].put(path, string(bf.content), bf.modified.Add(time.Hour))
		again := w.start(files[i], i, ph06Enforce)
		again.poll()
		again.stop()
	}
	w.want("after every file was read again", 6, 6)
}

// A reader that does not know the epoch never stores a second event, and a row without an epoch
// never lets one be stored. Each case ends with the whole file read again by a reader that does
// know: what it may add is only what was never stored, once.
func TestPH06OccurrenceUnknownIsNeverGuessedPostgres(t *testing.T) {
	t.Run("the checkpoint carries no state", func(t *testing.T) {
		w, f, p, head, day1, day2, proc := ph06World(t, "ph06-unk-state", ph06Enforce)
		f.put(p, head+day1, b10T0.Add(14*time.Hour))
		proc.poll()
		proc.stop()
		// As the previous binary leaves the row: its save does not name the column.
		if _, err := w.pool.Exec(w.ctx, `UPDATE adm_checkpoints SET occurrence_state=NULL WHERE guild_id=$1`, w.guildID); err != nil {
			t.Fatal(err)
		}
		unknown := ph06Outcome(repository.OutcomeOccurrenceUnknown)
		f.put(p, head+day1+day2, b10T0.Add(26*time.Hour))
		second := w.start(f, 0, ph06Enforce)
		second.poll()
		w.want("day two read without the epoch state: answered as before", 1, 1)
		if got := ph06Outcome(repository.OutcomeOccurrenceUnknown) - unknown; got != 2 {
			t.Fatalf("unknown-epoch repeats counted = %d, want 2", got)
		}
		if w.occurrenceState(0) != "" {
			t.Fatal("a reader without the state stored one")
		}
	})

	t.Run("the stored state is for another position", func(t *testing.T) {
		w, f, p, head, day1, day2, proc := ph06World(t, "ph06-unk-stale", ph06Enforce)
		f.put(p, head+day1, b10T0.Add(14*time.Hour))
		proc.poll()
		proc.stop()
		state := w.occurrenceState(0)
		// The previous binary read on and saved its position; the state column kept the old one.
		more := head + day1 + ph06Filler("00:00:10", "Early")
		if _, err := w.pool.Exec(w.ctx, `UPDATE adm_checkpoints SET byte_offset=$2 WHERE guild_id=$1`, w.guildID, len(more)); err != nil {
			t.Fatal(err)
		}
		if w.occurrenceState(0) != state {
			t.Fatal("setup: the stale state is gone")
		}
		f.put(p, head+day1+day2, b10T0.Add(26*time.Hour))
		second := w.start(f, 0, ph06Enforce)
		second.poll()
		if got := second.engine.metrics.ExplicitKillsParsed; got != 1 {
			t.Fatalf("parsed %d kill lines, want 1 (day two's)", got)
		}
		w.want("day two read from a position the stored state does not describe", 1, 1)
	})

	t.Run("day one was stored by the previous binary", func(t *testing.T) {
		w := newB10World(t, "ph06-unk-prev", 1)
		f := newBootFake()
		p := b10Noftp + "/" + ph06Boot
		head, day1, day2 := ph06TwoDayBoot()
		previous := ph06Follow(t, w, f, 0, p, head, func() *b10Proc { return w.startPreviousPH06(f, 0) })
		f.put(p, head+day1, b10T0.Add(14*time.Hour))
		previous.poll()
		previous.stop()
		w.want("day one by the previous binary", 1, 1)
		w.wantEpochs("the previous binary's row", "kills", "null")

		// This binary from byte zero, knowing every epoch: day one's row says nothing about its
		// epoch, so day two cannot be shown to be another event.
		w.rewind(0, 0)
		f.put(p, head+day1+day2, b10T0.Add(26*time.Hour))
		proc := w.start(f, 0, ph06Enforce)
		proc.poll()
		w.want("day two beside a row without an epoch", 1, 1)
	})

	t.Run("a file without a boot stamp", func(t *testing.T) {
		w := newB10World(t, "ph06-unk-plain", 1)
		f := newBootFake()
		p := b10Noftp + "/" + b10Plain
		head, day1, day2 := ph06TwoDayBoot()
		f.put(p, "", b10T0)
		proc := w.start(f, 0, ph06Enforce)
		proc.poll()
		f.put(p, head+day1+day2, b10T0.Add(26*time.Hour))
		proc.poll()
		w.want("two days in an unstamped file", 1, 1)
		w.wantEpochs("an unstamped file", "kills", "null")
	})

	t.Run("a first install starts at the end of the file", func(t *testing.T) {
		w := newB10World(t, "ph06-unk-first", 1)
		f := newBootFake()
		p := b10Noftp + "/" + ph06Boot
		head, day1, day2 := ph06TwoDayBoot()
		f.put(p, head+ph06Filler("11:00:00", "History"), b10T0)
		proc := w.start(f, 0, ph06Enforce)
		proc.poll()
		f.put(p, head+ph06Filler("11:00:00", "History")+day1+day2, b10T0.Add(26*time.Hour))
		proc.poll()
		w.want("two days behind a first-install baseline", 1, 1)
		w.wantEpochs("a first install", "kills", "null")
	})

	t.Run("a failed checkpoint read", func(t *testing.T) {
		w, f, p, head, day1, day2, proc := ph06World(t, "ph06-unk-failed", ph06Enforce)
		f.put(p, head+day1, b10T0.Add(14*time.Hour))
		proc.poll()
		proc.stop()
		w.failLoad.Store(true)
		f.put(p, head+day1+day2, b10T0.Add(26*time.Hour))
		second := w.start(f, 0, ph06Enforce)
		second.poll()
		w.want("while the checkpoint cannot be read nothing is processed", 1, 1)
		w.failLoad.Store(false)
		second.poll()
		// The read works again: the position AND the epoch state are resumed, not guessed.
		w.want("day two after the checkpoint could be read", 2, 2)
		w.wantEpochs("after the failed reads", "kills", "0", "1")
	})
}

// ph06FailOnce fails the first identified kill insert whose record is in epoch failEpoch, as a
// database error in the middle of a download does.
type ph06FailOnce struct {
	rankedADMStore
	failEpoch int
	failed    atomic.Bool
}

func (s *ph06FailOnce) InsertKillIdentified(ctx context.Context, k repository.KillRecord) (int64, string, error) {
	if k.Occurrence.Known && k.Occurrence.Epoch == s.failEpoch && s.failed.CompareAndSwap(false, true) {
		return 0, "", errors.New("insert failed (injected)")
	}
	return s.rankedADMStore.InsertKillIdentified(ctx, k)
}

// A line whose insert fails is read again and keeps its epoch; the checkpoint saved in between
// carries the state of the position before it.
func TestPH06OccurrenceSurvivesAFailedInsertPostgres(t *testing.T) {
	w := newB10World(t, "ph06-fail", 1)
	f := newBootFake()
	p := b10Noftp + "/" + ph06Boot
	head, day1, day2 := ph06TwoDayBoot()
	store := &ph06FailOnce{rankedADMStore: rankedADMStore{repository.NewPlayerRepository(w.pool), repository.NewKillRepository(w.pool), repository.NewDeathRepository(w.pool)}, failEpoch: 1}
	proc := ph06Follow(t, w, f, 0, p, head, func() *b10Proc { return w.startWith(store, f, 0, ph06Enforce) })
	f.put(p, head+day1+day2, b10T0.Add(26*time.Hour))
	if err := proc.engine.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !store.failed.Load() {
		t.Fatal("setup: the insert of day two's kill did not fail")
	}
	w.want("day two's kill failed: only day one is stored", 1, 1)
	state := decodeOccurrenceState(w.occurrenceState(0))
	if want := int64(len(head + day1 + ph06Filler("00:00:10", "Early"))); !state.known() || state.offset != want || state.epoch != 1 {
		t.Fatalf("stored state after the failure = %+v, want offset %d in epoch 1", state, want)
	}
	// The rest of the download is read again when the file is next seen to change.
	f.put(p, head+day1+day2, b10T0.Add(26*time.Hour+time.Minute))
	proc.poll()
	w.want("the failed line read again", 2, 2)
	w.wantEpochs("after the retry", "kills", "0", "1")

	// The same when a NEW process picks the failed line up from the stored checkpoint.
	w2 := newB10World(t, "ph06-fail-restart", 1)
	f2 := newBootFake()
	store2 := &ph06FailOnce{rankedADMStore: rankedADMStore{repository.NewPlayerRepository(w2.pool), repository.NewKillRepository(w2.pool), repository.NewDeathRepository(w2.pool)}, failEpoch: 1}
	first := ph06Follow(t, w2, f2, 0, p, head, func() *b10Proc { return w2.startWith(store2, f2, 0, ph06Enforce) })
	f2.put(p, head+day1+day2, b10T0.Add(26*time.Hour))
	if err := first.engine.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	first.stop()
	f2.put(p, head+day1+day2, b10T0.Add(26*time.Hour+time.Minute))
	second := w2.start(f2, 0, ph06Enforce)
	second.poll()
	w2.want("the failed line read by a new process", 2, 2)
	w2.wantEpochs("after the restart", "kills", "0", "1")
}

// Observe (the default): what is a duplicate is decided as before, the epoch is stored beside
// the rows and the checkpoint, and what enforcement would store is counted. Switching to
// enforce afterwards uses those epochs.
func TestPH06OccurrenceObservedThenEnforcedPostgres(t *testing.T) {
	w, f, p, head, day1, day2, proc := ph06World(t, "ph06-observe", ph06Observe)
	f.put(p, head+day1, b10T0.Add(14*time.Hour))
	proc.poll()
	observed := ph06Outcome(repository.OutcomeOccurrenceObserved)
	f.put(p, head+day1+day2, b10T0.Add(26*time.Hour))
	proc.poll()
	w.want("observed: day two is answered as day one's events", 1, 1)
	w.wantEpochs("observed", "kills", "0")
	w.wantEpochs("observed", "deaths", "0", "0")
	if got := ph06Outcome(repository.OutcomeOccurrenceObserved) - observed; got != 2 {
		t.Fatalf("observed occurrences counted = %d, want 2 (one kill, one death)", got)
	}
	if state := decodeOccurrenceState(w.occurrenceState(0)); !state.known() || state.epoch != 1 {
		t.Fatalf("stored state = %+v, want epoch 1", state)
	}
	proc.stop()

	// The default (no switch set) is observe.
	t.Setenv(occurrenceModeEnv, "")
	if got := ParseOccurrenceMode("", "", w.servers[0]); got != OccurrenceObserve {
		t.Fatalf("default mode = %d, want observe", got)
	}

	// Enforce is switched on and the file is read again: day two is stored now, once.
	w.rewind(0, 0)
	f.put(p, head+day1+day2, b10T0.Add(27*time.Hour))
	enforced := w.start(f, 0, ph06Enforce)
	enforced.poll()
	w.want("enforced over rows stored while observing", 2, 2)
	enforced.stop()

	// Switched back to observe (or off): nothing is added and nothing is lost.
	for _, opt := range []b10Opt{ph06Observe, ph06Off} {
		w.rewind(0, 0)
		bf := f.files[p]
		f.put(p, string(bf.content), bf.modified.Add(time.Hour))
		back := w.start(f, 0, opt)
		back.poll()
		back.stop()
		w.want("after switching enforcement off again", 2, 2)
	}
}

// Off: nothing of occurrence identity is stored.
func TestPH06OccurrenceOffStoresNothingPostgres(t *testing.T) {
	w, f, p, head, day1, day2, proc := ph06World(t, "ph06-off", ph06Off)
	f.put(p, head+day1+day2, b10T0.Add(26*time.Hour))
	proc.poll()
	w.want("off", 1, 1)
	w.wantEpochs("off", "kills", "null")
	if state := w.occurrenceState(0); state != "" {
		t.Fatalf("off stored a state: %q", state)
	}
}

// The previous binary and this one read the growing two-day boot at the same time, as the two
// processes of a deploy do, and then each alone from byte zero. Whatever the interleaving, no
// event is stored, posted or rewarded twice; day two is stored at most once.
func TestPH06OccurrenceOldAndNewWritersTogetherPostgres(t *testing.T) {
	for round := 0; round < 4; round++ {
		t.Run(fmt.Sprintf("round %d", round), func(t *testing.T) {
			w := newB10World(t, fmt.Sprintf("ph06-mixed-%d", round), 1)
			f := newBootFake()
			p := b10Noftp + "/" + ph06Boot
			head, day1, day2 := ph06TwoDayBoot()
			// Even rounds: the previous binary is the running process and this binary joins it
			// (a deploy). Odd rounds: this binary followed the boot from byte zero and the
			// previous binary joins (a rollback starting).
			var previous, current *b10Proc
			if round%2 == 0 {
				previous = ph06Follow(t, w, f, 0, p, head, func() *b10Proc { return w.startPreviousPH06(f, 0) })
				current = w.start(f, 0, ph06Enforce)
			} else {
				current = ph06Follow(t, w, f, 0, p, head, func() *b10Proc { return w.start(f, 0, ph06Enforce) })
				previous = w.startPreviousPH06(f, 0)
			}
			pollTogether(t, previous, current)
			f.put(p, head+day1, b10T0.Add(14*time.Hour))
			pollTogether(t, previous, current)
			w.want("day one read by both", 1, 1)
			f.put(p, head+day1+day2, b10T0.Add(26*time.Hour))
			pollTogether(t, previous, current)
			check := func(what string) int {
				t.Helper()
				got := w.counts()
				if got.Kills < 1 || got.Kills > 2 || got.PvPDeaths != got.Kills || got.OtherDeaths != got.Kills ||
					got.KillCards != got.Kills || got.DeathCards != got.Kills || got.RewardedKills != got.Kills || got.RewardCalls != got.Kills ||
					got.KillsWithoutVictimDeath != 0 {
					t.Fatalf("%s: %+v: an event was stored, posted or rewarded twice, or a kill has no victim death", what, got)
				}
				return got.Kills
			}
			before := check("day two read by both")
			previous.stop()
			current.stop()
			for i, start := range []func() *b10Proc{
				func() *b10Proc { return w.startPreviousPH06(f, 0) },
				func() *b10Proc { return w.start(f, 0, ph06Enforce) },
				func() *b10Proc { return w.startPreviousPH06(f, 0) },
			} {
				w.rewind(0, 0)
				bf := f.files[p]
				f.put(p, string(bf.content), bf.modified.Add(time.Hour))
				proc := start()
				proc.poll()
				proc.stop()
				after := check(fmt.Sprintf("replay %d", i))
				if after < before {
					t.Fatalf("replay %d lost rows: %d -> %d", i, before, after)
				}
				before = after
			}
			t.Logf("round %d: %d kills stored (2 = day one's row carried its epoch, 1 = it was the previous binary's)", round, before)
		})
	}
}
