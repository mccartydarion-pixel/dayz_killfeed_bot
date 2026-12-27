//go:build integration

package killfeed

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The restart scenarios with evidence written behind the killfeed, on PostgreSQL: whatever happens
// to a process, every byte up to the checkpoint either has its evidence or is a visible hole.

type evidenceBot struct {
	*testBot
	queue *EvidenceQueue
	wait  func(*testing.T)
}

func startEvidenceBot(t *testing.T, apiURL, svc string, db restartDB, i int, store EvidenceBatchStore) evidenceBot {
	b := evidenceBot{testBot: startTestBot(t, apiURL, svc, db, db.stores[i], db.checkpoints), queue: NewEvidenceQueue(store, db.serverID)}
	b.engine.SetEvidenceSink(b.queue)
	b.wait = runQueue(b.queue)
	t.Cleanup(b.queue.Close)
	return b
}

func evidencePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// evidenceState returns the kills kept as evidence and the gaps between the first covered byte and
// the checkpoint.
func evidenceState(t *testing.T, pool *pgxpool.Pool, db restartDB) (kills int, gaps []repository.CaseEvidenceRange) {
	t.Helper()
	ctx := context.Background()
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM case_evidence_events WHERE server_id=$1 AND event_type='PLAYER_KILL'`, db.serverID).Scan(&kills); err != nil {
		t.Fatal(err)
	}
	cp, err := db.checkpoints.LoadADMCheckpoint(ctx, db.guildID, db.serverID)
	if err != nil || cp == nil {
		t.Fatalf("checkpoint: %v %v", cp, err)
	}
	ranges, err := repository.NewCaseEvidenceRepository(pool).Coverage(ctx, db.guildID, db.serverID, canonicalADMID(cp.Filename))
	if err != nil || len(ranges) == 0 {
		t.Fatalf("coverage: %v %v", ranges, err)
	}
	return kills, repository.CaseEvidenceGaps(ranges, ranges[0].FromOffset, cp.ProcessedOffset, false)
}

func TestEvidenceQueueStoresEverythingAcrossACleanRestartPostgres(t *testing.T) {
	db, _ := pgRestartDB(t, "evclean")
	pool := evidencePool(t)
	repo := repository.NewCaseEvidenceRepository(pool)
	fx, apiURL, svc := newRestartFixture(t, 90000121)
	first := startEvidenceBot(t, apiURL, svc, db, 0, repo)
	first.pollUntilKills(t, "start", 0)
	fx.AddKills(4)
	first.pollUntilKills(t, "first", 4)
	first.stop()
	first.queue.Close()
	first.wait(t)
	fx.AddKills(6)
	second := startEvidenceBot(t, apiURL, svc, db, 1, repo)
	second.pollUntilKills(t, "second", 6)
	second.queue.Close()
	second.wait(t)
	if kills, gaps := evidenceState(t, pool, db); kills != 10 || len(gaps) != 0 {
		t.Fatalf("kills=%d gaps=%v", kills, gaps)
	}
}

// The process dies with evidence waiting, after the checkpoint moved past it. The evidence is
// gone; the hole says so.
func TestEvidenceQueueCrashLeavesAVisibleHolePostgres(t *testing.T) {
	db, storedKills := pgRestartDB(t, "evcrash")
	pool := evidencePool(t)
	repo := repository.NewCaseEvidenceRepository(pool)
	fx, apiURL, svc := newRestartFixture(t, 90000122)
	var mu sync.Mutex
	crashed := false
	dying := &fakeBatchStore{fn: func(ctx context.Context, _ int, b repository.CaseEvidenceBatch) (repository.CaseEvidenceBatchResult, error) {
		mu.Lock()
		dead := crashed
		mu.Unlock()
		if dead {
			<-ctx.Done()
			return repository.CaseEvidenceBatchResult{}, ctx.Err()
		}
		return repo.RecordCaseEvidenceBatch(ctx, b)
	}}
	first := startEvidenceBot(t, apiURL, svc, db, 0, dying)
	first.queue.drainBudget = 10 * time.Millisecond
	first.pollUntilKills(t, "start", 0)
	fx.AddKills(3)
	first.pollUntilKills(t, "stored", 3)
	eventually(t, "first evidence", func() bool { return first.queue.Health().Lines == 0 })
	mu.Lock()
	crashed = true
	mu.Unlock()
	fx.AddKills(2)
	first.pollUntilKills(t, "lost evidence", 5)
	first.stop()
	first.queue.Close()
	first.wait(t)

	fx.AddKills(4)
	second := startEvidenceBot(t, apiURL, svc, db, 1, repo)
	second.pollUntilKills(t, "after", 4)
	second.queue.Close()
	second.wait(t)
	kills, gaps := evidenceState(t, pool, db)
	if kills != 7 || len(gaps) != 1 || second.queue.Health().Holes != 1 {
		t.Fatalf("kills=%d gaps=%v health=%+v", kills, gaps, second.queue.Health())
	}
	if storedKills() != 9 {
		t.Fatalf("the killfeed must not lose a kill: %d", storedKills())
	}
}

func TestEvidenceQueueOverlappingProcessesPostgres(t *testing.T) {
	db, storedKills := pgRestartDB(t, "evoverlap")
	pool := evidencePool(t)
	repo := repository.NewCaseEvidenceRepository(pool)
	fx, apiURL, svc := newRestartFixture(t, 90000123)
	old := startEvidenceBot(t, apiURL, svc, db, 0, repo)
	old.pollUntilKills(t, "old", 0)
	fresh := startEvidenceBot(t, apiURL, svc, db, 1, repo)
	fresh.pollUntilKills(t, "fresh", 0)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for _, b := range []evidenceBot{old, fresh} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				case <-time.After(5 * time.Millisecond):
				}
				if err := b.poll(); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	for range 4 {
		fx.AddKills(5)
		time.Sleep(100 * time.Millisecond)
	}
	eventually(t, "all kills posted", func() bool { return len(old.killVictims())+len(fresh.killVictims()) >= 20 })
	time.Sleep(150 * time.Millisecond)
	close(stop)
	wg.Wait()
	for _, b := range []evidenceBot{old, fresh} {
		b.queue.Close()
		b.wait(t)
		if h := b.queue.Health(); h.Rejected != 0 || h.DroppedBatches != 0 {
			t.Fatalf("%+v", h)
		}
	}
	kills, gaps := evidenceState(t, pool, db)
	if kills != 20 || len(gaps) != 0 || storedKills() != 20 || len(old.killVictims())+len(fresh.killVictims()) != 20 {
		t.Fatalf("evidence kills=%d gaps=%v stored=%d", kills, gaps, storedKills())
	}
}
