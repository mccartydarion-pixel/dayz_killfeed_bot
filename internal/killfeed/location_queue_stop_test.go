package killfeed

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// stopLocationStore is a fakeLocationStore that behaves like the database at a stop: it refuses a
// cancelled context, and its inserts can be held (entered is signalled when one starts).
type stopLocationStore struct {
	*fakeLocationStore
	entered chan struct{}
	// hold, when set, keeps an insert waiting until it is closed or the insert's context ends.
	hold chan struct{}
	// upserts counts player upserts tried, whether or not they worked.
	upserts atomic.Int64
}

func newStopLocationStore() *stopLocationStore {
	return &stopLocationStore{fakeLocationStore: newFakeLocationStore(), entered: make(chan struct{}, 100)}
}

func (s *stopLocationStore) UpsertPlayer(ctx context.Context, guildID int64, dayzID, name string, at time.Time) (int64, error) {
	s.upserts.Add(1)
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return s.fakeLocationStore.UpsertPlayer(ctx, guildID, dayzID, name, at)
}

func (s *stopLocationStore) InsertLocationEvents(ctx context.Context, events []repository.LocationEventInput) (int, error) {
	s.entered <- struct{}{}
	if s.hold != nil {
		select {
		case <-s.hold:
		case <-ctx.Done():
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return s.fakeLocationStore.InsertLocationEvents(ctx, events)
}

type countingLocationObserver struct{ samples atomic.Int64 }

func (o *countingLocationObserver) ObserveLocations(s []LocationSample) {
	o.samples.Add(int64(len(s)))
}

// enqueuePositions queues n positions whose X is their index, starting at from.
func enqueuePositions(q *LocationQueue, from, n int) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for i := from; i < from+n; i++ {
		q.EnqueueEvent(posEvent("p1", EventPlayerHit, float64(i), 0, 0, base.Add(time.Duration(i)*time.Second)))
	}
}

// requireSavedInOrder checks that exactly positions 0..n-1 were saved, once each and in order.
func requireSavedInOrder(t *testing.T, store *stopLocationStore, n int) {
	t.Helper()
	records := store.allRecords()
	if len(records) != n {
		t.Fatalf("saved %d positions, want %d", len(records), n)
	}
	for i, r := range records {
		if r.X != float64(i) {
			t.Fatalf("record %d is position %v: order not kept", i, r.X)
		}
	}
}

func waitStopped(t *testing.T, done <-chan struct{}, limit time.Duration) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("the location queue did not stop within %v", limit)
	}
}

func waitInsert(t *testing.T, store *stopLocationStore) {
	t.Helper()
	select {
	case <-store.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no insert started")
	}
}

// TestLocationQueueCancelSavesQueuedPositions: positions queued when the worker is cancelled are
// saved. The checkpoint is already past their lines, so nothing would read them again.
func TestLocationQueueCancelSavesQueuedPositions(t *testing.T) {
	for _, c := range []struct {
		name string
		n    int
	}{
		{"partial batch", 50},
		{"full batch", locationBatchSize},
		{"several batches and a remainder", 2*locationBatchSize + 50},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := newStopLocationStore()
			q := NewLocationQueue(store, 1, 1)
			enqueuePositions(q, 0, c.n)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			go q.Run(ctx)
			waitStopped(t, q.done, 5*time.Second)
			q.Close() // the worker still calls it afterwards; it must return at once
			requireSavedInOrder(t, store, c.n)
			if h := q.Health(); h.Persisted != int64(c.n) || h.Dropped != 0 || h.Depth != 0 {
				t.Fatalf("health after the stop: %+v", h)
			}
		})
	}
}

// TestLocationQueueCancelSavesBatchAlreadyTaken: positions Run has taken off the channel but not
// written yet (below the batch size, before the tick) are saved too.
func TestLocationQueueCancelSavesBatchAlreadyTaken(t *testing.T) {
	store := newStopLocationStore()
	q := NewLocationQueue(store, 1, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go q.Run(ctx)
	enqueuePositions(q, 0, 50)
	for deadline := time.Now().Add(5 * time.Second); q.Health().Depth > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("Run did not take the queued positions")
		}
	}
	cancel()
	waitStopped(t, q.done, 5*time.Second)
	requireSavedInOrder(t, store, 50)
}

// TestLocationQueueCancelDuringWriteFinishesIt: the batch being written at the cancellation is
// completed once, and what is queued behind it follows. Neither reaches the location observer.
func TestLocationQueueCancelDuringWriteFinishesIt(t *testing.T) {
	store := newStopLocationStore()
	store.hold = make(chan struct{})
	q := NewLocationQueue(store, 1, 1)
	observer := &countingLocationObserver{}
	q.SetLocationObserver(observer)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	enqueuePositions(q, 0, locationBatchSize)
	go q.Run(ctx)
	waitInsert(t, store)
	enqueuePositions(q, locationBatchSize, 30)
	cancel()
	select {
	case <-q.done:
		t.Fatal("the queue stopped without finishing the write in flight")
	case <-time.After(30 * time.Millisecond):
	}
	close(store.hold)
	waitStopped(t, q.done, 5*time.Second)
	requireSavedInOrder(t, store, locationBatchSize+30)
	if n := observer.samples.Load(); n != 0 {
		t.Fatalf("%d positions saved during a stop were handed to the observer", n)
	}
}

// TestLocationQueueHungStoreStaysWithinBudget: a database that never answers cannot hold a stop
// open: the write in flight and the drain end within one budget plus the floor, the drain does not
// try every remaining batch, and what was given up is counted.
func TestLocationQueueHungStoreStaysWithinBudget(t *testing.T) {
	store := newStopLocationStore()
	store.hold = make(chan struct{}) // never closed
	q := NewLocationQueue(store, 1, 1)
	q.drainBudget = 200 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const n = 10 * locationBatchSize
	enqueuePositions(q, 0, n)
	go q.Run(ctx)
	waitInsert(t, store)
	cancel()
	began := time.Now()
	waitStopped(t, q.done, 5*time.Second)
	if took, limit := time.Since(began), q.drainBudget+locationDrainFloor+500*time.Millisecond; took > limit {
		t.Fatalf("the stop took %v, want at most about %v", took, limit)
	}
	if got := store.upserts.Load(); got != 2 {
		t.Fatalf("%d batches tried, want the one in flight and one in the drain", got)
	}
	if h := q.Health(); h.Persisted != 0 || h.Dropped != n || h.Depth != 0 {
		t.Fatalf("positions given up must be counted as dropped: %+v", h)
	}
}

// TestLocationDrainEndsBeforePersistenceDrain: with a hung database the location queue gives up
// before the persistence queue does, so it never makes a worker's stop longer.
func TestLocationDrainEndsBeforePersistenceDrain(t *testing.T) {
	if locationDrainBudget+locationDrainFloor >= persistDrainBudget {
		t.Fatalf("location drain %v+%v must end before the persistence drain's %v", locationDrainBudget, locationDrainFloor, persistDrainBudget)
	}
}

// TestLocationQueueCloseSavesThenNotifies: a normal Close with a live context saves everything and
// still hands it to the observer.
func TestLocationQueueCloseSavesThenNotifies(t *testing.T) {
	store := newStopLocationStore()
	q := NewLocationQueue(store, 1, 1)
	observer := &countingLocationObserver{}
	q.SetLocationObserver(observer)
	const n = 2*locationBatchSize + 50
	enqueuePositions(q, 0, n)
	go q.Run(context.Background())
	q.Close()
	q.Close() // idempotent
	requireSavedInOrder(t, store, n)
	if got := observer.samples.Load(); got != n {
		t.Fatalf("the observer saw %d positions, want %d", got, n)
	}
}

// TestLocationQueueCancelSkipsZoneChecks: a position saved while the worker stops raises no zone
// alert and changes no zone state, so the next process still sees the entry.
func TestLocationQueueCancelSkipsZoneChecks(t *testing.T) {
	store := newStopLocationStore()
	q := NewLocationQueue(store, 1, 5)
	istore := newFakeIntrusionStore()
	cache := NewZoneCache(&fakeZoneSource{zones: []repository.Zone{testZone(1, 5, repository.ZoneTypeRestricted, 0, 0, 50, 300, "chan-1")}})
	pub := &fakePublisher{}
	q.SetIntrusionEngine(NewIntrusionEngine(istore, cache, nil, pub))
	enqueuePositions(q, 0, 1) // at the zone's centre
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	go q.Run(ctx)
	waitStopped(t, q.done, 5*time.Second)
	requireSavedInOrder(t, store, 1)
	if len(istore.created) != 0 || pub.count() != 0 {
		t.Fatalf("a stop must not run zone checks: created=%d published=%d", len(istore.created), pub.count())
	}
}
