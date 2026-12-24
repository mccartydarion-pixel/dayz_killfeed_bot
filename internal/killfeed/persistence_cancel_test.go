package killfeed

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// cancelAfterCommitStore cancels the worker's context the moment a kill row is committed: the
// worst point for a shutdown or worker restart to arrive.
type cancelAfterCommitStore struct {
	*stagedStore
	cancel context.CancelFunc
}

func (s *cancelAfterCommitStore) InsertKillReturning(ctx context.Context, k repository.KillRecord) (int64, error) {
	id, err := s.stagedStore.InsertKillReturning(ctx, k)
	if err == nil {
		s.cancel()
	}
	return id, err
}

// ctxRecorder is a two-stage post-processor that records whether each stage was handed a
// context it could still write with.
type ctxRecorder struct {
	mu     sync.Mutex
	stages map[string]error
}

func (r *ctxRecorder) set(stage string, err error) {
	r.mu.Lock()
	if r.stages == nil {
		r.stages = map[string]error{}
	}
	r.stages[stage] = err
	r.mu.Unlock()
}

func (r *ctxRecorder) get(stage string) (error, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	err, ok := r.stages[stage]
	return err, ok
}

func (r *ctxRecorder) ProcessPersistedKill(ctx context.Context, _ int64, _ repository.KillRecord, _ *Event) {
	r.set("legacy", ctx.Err())
}

func (r *ctxRecorder) ProcessPersistedKillStaged(ctx context.Context, _ int64, _ repository.KillRecord, _ *Event) func(context.Context) {
	r.set("card-inputs", ctx.Err())
	return func(finishCtx context.Context) { r.set("finish", finishCtx.Err()) }
}

// TestKillCommittedAtCancellationStillGetsItsWrites: a kill whose row is committed the instant
// the worker is cancelled must still get everything that follows the commit - the victim death,
// streaks, awards, the card - under a bounded context. The row is durable and deduplicated, so
// nothing would ever run these again: skipped here means lost for good.
func TestKillCommittedAtCancellationStillGetsItsWrites(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &cancelAfterCommitStore{stagedStore: &stagedStore{fakePersistenceStore: newFakePersistenceStore()}, cancel: cancel}
	pq := NewPersistenceQueue(store, 1, "sess-cancel")
	rec := &ctxRecorder{}
	pq.SetKillPostProcessor(rec)
	var cards int
	pq.SetKillPersistedHook(func(*Event) { cards++ })

	done := make(chan struct{})
	go func() { defer close(done); pq.Run(ctx) }()
	if err := pq.EnqueueAndWait(context.Background(), stagedKillEvent("victim", time.Now())); err != nil {
		t.Fatalf("the committed kill must be answered as done, got %v", err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the queue did not stop after cancellation")
	}
	if ctx.Err() == nil {
		t.Fatal("test setup: the worker context was never cancelled")
	}
	for _, stage := range []string{"card-inputs", "finish"} {
		err, ran := rec.get(stage)
		if !ran {
			t.Fatalf("%s never ran for a committed kill", stage)
		}
		if err != nil {
			t.Fatalf("%s was handed a dead context (%v): its writes would all fail and never be retried", stage, err)
		}
	}
	if cards != 1 {
		t.Fatalf("the committed kill's card must be queued exactly once, got %d", cards)
	}
}

// TestInFlightEventContextIsBounded: the grace an in-flight event gets after cancellation ends,
// so a stuck write cannot hold a shutdown open.
func TestInFlightEventContextIsBounded(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	ctx, release := detachBounded(parent, 40*time.Millisecond)
	defer release()
	if ctx.Err() != nil {
		t.Fatal("live before the parent is cancelled")
	}
	cancelParent()
	if ctx.Err() != nil {
		t.Fatal("cancelling the parent must not cancel the in-flight event at once")
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the grace never ended")
	}

	// Never cancelled: the event context lives until released, and releasing frees it.
	parent2, cancelParent2 := context.WithCancel(context.Background())
	defer cancelParent2()
	ctx2, release2 := detachBounded(parent2, time.Hour)
	release2()
	if ctx2.Err() == nil {
		t.Fatal("release must end the event context")
	}
}

// TestInFlightEventAndDrainShareOneBudget: the event being written at cancellation and the drain
// that follows take one drain budget between them, so a stuck write cannot make a worker's stop
// last two budgets (which no shutdown waits for).
func TestInFlightEventAndDrainShareOneBudget(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	const budget, floor = 10 * time.Second, time.Second
	cases := []struct {
		name string
		ago  time.Duration // how long before now the stop began; negative: not cancelled
		want time.Duration
	}{
		{"closed without a cancellation", -1, budget},
		{"cancelled just now", 0, budget},
		{"in-flight event took 4s", 4 * time.Second, 6 * time.Second},
		{"in-flight event used the whole grace", 10 * time.Second, floor},
		{"long past the budget", time.Minute, floor},
	}
	for _, c := range cases {
		began := time.Time{}
		if c.ago >= 0 {
			began = now.Add(-c.ago)
		}
		if got := drainBudgetLeft(budget, floor, began, now); got != c.want {
			t.Errorf("%s: drain budget %v, want %v", c.name, got, c.want)
		}
	}
}
