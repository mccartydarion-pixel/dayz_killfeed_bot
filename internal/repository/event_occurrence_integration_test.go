//go:build integration

package repository_test

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/repository/prevph06"
)

// PH06: step 4 of the event identity rule (event_identity.go) on PostgreSQL - the occurrence of
// an identity within one ADM boot - against rows of this binary, rows of the binary before the
// occurrence migration (package prevph06, its statements frozen) and rows from before 0147.

func occ(epoch int, enforce bool) repository.EventOccurrence {
	return repository.EventOccurrence{Epoch: epoch, Known: true, Enforce: enforce}
}

func (w *identityWorld) killAt(fingerprint string, serverIdx int, file string, offset int64, o repository.EventOccurrence) repository.KillRecord {
	k := w.kill(fingerprint, serverIdx, file)
	k.SourceOffset, k.Occurrence = offset, o
	return k
}

func (w *identityWorld) deathAt(fingerprint string, serverIdx int, file string, offset int64, o repository.EventOccurrence) repository.DeathRecord {
	d := w.death(fingerprint, serverIdx, file)
	d.SourceOffset, d.Occurrence = offset, o
	return d
}

func TestPH06OccurrenceRulePostgres(t *testing.T) {
	const fp = "ph06-rule-fingerprint"

	t.Run("enforced: each known epoch of one identity is stored once", func(t *testing.T) {
		w := newIdentityWorld(t, "ph06-rule")
		if ok, stored := w.stored(w.killAt(fp, 0, f9BootA, 100, occ(0, true))); !ok || stored != fp {
			t.Fatalf("epoch 0: stored=%v under %q, want under the fingerprint", ok, stored)
		}
		key := repository.EventIdentityKey(w.servers[0], f9BootA, fp)
		ok, stored := w.stored(w.killAt(fp, 0, f9BootA, 900, occ(1, true)))
		if want := repository.IdentityFingerprint(repository.OccurrenceKey(key, 1)); !ok || stored != want {
			t.Fatalf("epoch 1: stored=%v under %q, want %q", ok, stored, want)
		}
		if ok, _ := w.stored(w.killAt(fp, 0, f9BootA, 1700, occ(2, true))); !ok {
			t.Fatal("epoch 2 was not stored")
		}
		w.wantCounts("three epochs", 3, 0)
		for epoch, offset := range []int64{100, 900, 1700} {
			if ok, _ := w.stored(w.killAt(fp, 0, f9BootA, offset, occ(epoch, true))); ok {
				t.Fatalf("epoch %d was stored again", epoch)
			}
			// The same epoch at another byte offset is the same event (a repeated record).
			if ok, _ := w.stored(w.killAt(fp, 0, f9BootA, offset+50, occ(epoch, true))); ok {
				t.Fatalf("epoch %d was stored again from another offset", epoch)
			}
			// A reader that does not know the epoch, and the previous binaries, add nothing.
			if ok, _ := w.stored(w.killAt(fp, 0, f9BootA, offset, repository.EventOccurrence{})); ok {
				t.Fatalf("epoch %d was stored again by a reader without the epoch", epoch)
			}
			if _, _, err := prevph06.NewStore(w.pool).InsertKillIdentified(w.ctx, w.killAt(fp, 0, f9BootA, offset, repository.EventOccurrence{})); !errors.Is(err, repository.ErrDuplicate) {
				t.Fatalf("epoch %d read by the previous binary: %v, want duplicate", epoch, err)
			}
			if w.storedByPrevious(w.killAt(fp, 0, f9BootA, offset, repository.EventOccurrence{})) {
				t.Fatalf("epoch %d was stored again by the binary before 0147", epoch)
			}
		}
		w.wantCounts("after every replay", 3, 0)

		// Deaths follow the same rule.
		const dfp = "ph06-rule-death"
		for epoch := 0; epoch < 2; epoch++ {
			if ok, _ := w.storedDeath(w.deathAt(dfp, 0, f9BootA, int64(200+epoch*800), occ(epoch, true))); !ok {
				t.Fatalf("death in epoch %d was not stored", epoch)
			}
			if ok, _ := w.storedDeath(w.deathAt(dfp, 0, f9BootA, int64(200+epoch*800), occ(epoch, true))); ok {
				t.Fatalf("death in epoch %d was stored twice", epoch)
			}
		}
		w.wantCounts("two deaths", 3, 2)
	})

	t.Run("not enforced: the answer is the one before, whatever the epochs", func(t *testing.T) {
		w := newIdentityWorld(t, "ph06-observe")
		before := repository.EventIdentityOutcomes()[repository.OutcomeOccurrenceObserved]
		w.stored(w.killAt(fp, 0, f9BootA, 100, occ(0, false)))
		if ok, _ := w.stored(w.killAt(fp, 0, f9BootA, 900, occ(1, false))); ok {
			t.Fatal("another epoch was stored without enforcement")
		}
		w.wantCounts("observed", 1, 0)
		if got := repository.EventIdentityOutcomes()[repository.OutcomeOccurrenceObserved] - before; got != 1 {
			t.Fatalf("observed occurrences = %d, want 1", got)
		}
	})

	t.Run("a row without an epoch decides nothing", func(t *testing.T) {
		w := newIdentityWorld(t, "ph06-null")
		// Stored by this binary without an epoch, by the previous binary, and by the one before 0147.
		w.stored(w.killAt("a", 0, f9BootA, 100, repository.EventOccurrence{}))
		if _, _, err := prevph06.NewStore(w.pool).InsertKillIdentified(w.ctx, w.killAt("b", 0, f9BootA, 100, repository.EventOccurrence{})); err != nil {
			t.Fatal(err)
		}
		w.storedByPrevious(w.killAt("c", 0, f9BootA, 100, repository.EventOccurrence{}))
		for _, fingerprint := range []string{"a", "b", "c"} {
			if ok, _ := w.stored(w.killAt(fingerprint, 0, f9BootA, 900, occ(1, true))); ok {
				t.Fatalf("row %q without an epoch let another occurrence be stored", fingerprint)
			}
		}
		w.wantCounts("rows without an epoch", 3, 0)
	})

	t.Run("servers and boots first, then epochs", func(t *testing.T) {
		w := newIdentityWorld(t, "ph06-boots")
		// Server 0 boot A epoch 0 holds the fingerprint. Then, each once: server 1 boot A epochs
		// 0 and 1, server 0 boot B epochs 1 and 0 (the later epoch read first).
		events := []repository.KillRecord{
			w.killAt(fp, 0, f9BootA, 100, occ(0, true)),
			w.killAt(fp, 1, f9BootA, 100, occ(0, true)),
			w.killAt(fp, 1, f9BootA, 900, occ(1, true)),
			w.killAt(fp, 0, f9BootB, 900, occ(1, true)),
			w.killAt(fp, 0, f9BootB, 100, occ(0, true)),
		}
		for i, ev := range events {
			if ok, _ := w.stored(ev); !ok {
				t.Fatalf("event %d was not stored", i)
			}
		}
		for round := 0; round < 2; round++ {
			for i, ev := range events {
				if ok, _ := w.stored(ev); ok {
					t.Fatalf("event %d was stored again", i)
				}
				if _, _, err := prevph06.NewStore(w.pool).InsertKillIdentified(w.ctx, ev); !errors.Is(err, repository.ErrDuplicate) {
					t.Fatalf("event %d read by the previous binary: %v, want duplicate", i, err)
				}
			}
		}
		w.wantCounts("five events", 5, 0)
	})
}

// Many inserts of the same occurrence at once, by this binary (with and without the epoch) and
// by the previous one, store each occurrence at most once.
func TestPH06ConcurrentOccurrenceInsertsPostgres(t *testing.T) {
	w := newIdentityWorld(t, "ph06-race")
	previous := prevph06.NewStore(w.pool)
	const fp = "ph06-race-fingerprint"
	race := func(what string, records []repository.KillRecord, withPrevious bool) int64 {
		t.Helper()
		var won atomic.Int64
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 32; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				ev := records[i%len(records)]
				var err error
				if withPrevious && i%4 == 3 {
					_, _, err = previous.InsertKillIdentified(w.ctx, ev)
				} else {
					_, _, err = w.kills.InsertKillIdentified(w.ctx, ev)
				}
				switch {
				case err == nil:
					won.Add(1)
				case !errors.Is(err, repository.ErrDuplicate):
					t.Errorf("%s: %v", what, err)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		return won.Load()
	}
	epoch0, epoch1 := w.killAt(fp, 0, f9BootA, 100, occ(0, true)), w.killAt(fp, 0, f9BootA, 900, occ(1, true))
	if got := race("two epochs at once, this binary", []repository.KillRecord{epoch0, epoch1}, false); got != 2 {
		t.Fatalf("two epochs raced by this binary: %d stored, want 2", got)
	}
	w.wantCounts("after the first race", 2, 0)
	if got := race("both again, with the previous binary and readers without the epoch",
		[]repository.KillRecord{epoch0, epoch1, w.killAt(fp, 0, f9BootA, 900, repository.EventOccurrence{})}, true); got != 0 {
		t.Fatalf("replays stored %d rows, want 0", got)
	}
	// A third epoch raced against the previous binary reading the same line: the previous
	// binary can never store it (its key is taken), so it is stored exactly once.
	if got := race("a third epoch, both binaries at once", []repository.KillRecord{w.killAt(fp, 0, f9BootA, 1700, occ(2, true))}, true); got != 1 {
		t.Fatalf("a third epoch: %d stored, want 1", got)
	}
	w.wantCounts("after everything", 3, 0)
}
