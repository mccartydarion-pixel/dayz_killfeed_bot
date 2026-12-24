package app

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/nitrado"
)

// panelClock is a fake clock for the status cache.
type panelClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *panelClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *panelClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func panelStatusBackend() (*serverPanelBackend, *panelClock) {
	clock := &panelClock{now: time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)}
	b := newServerPanelBackend(&App{})
	b.now = clock.Now
	return b, clock
}

// gatedRead is a provider read that blocks until released and counts its calls.
type gatedRead struct {
	calls   atomic.Int32
	started chan struct{}
	release chan struct{}
	state   atomic.Value // string
	err     atomic.Value // error
}

func newGatedRead(state string) *gatedRead {
	g := &gatedRead{started: make(chan struct{}, 64), release: make(chan struct{})}
	g.state.Store(state)
	return g
}

func (g *gatedRead) read(ctx context.Context, now time.Time) (discord.PanelStatus, error) {
	g.calls.Add(1)
	g.started <- struct{}{}
	select {
	case <-g.release:
	case <-ctx.Done():
		return discord.PanelStatus{}, ctx.Err()
	}
	if err, _ := g.err.Load().(error); err != nil {
		return discord.PanelStatus{}, err
	}
	return discord.PanelStatus{State: g.state.Load().(string), ReadAt: now}, nil
}

// TestPanelStatusColdCacheSharesOneRead: many panels refreshing one installation at once on a
// cold cache cost the provider a single read, and all of them get its answer.
func TestPanelStatusColdCacheSharesOneRead(t *testing.T) {
	b, _ := panelStatusBackend()
	g := newGatedRead("started")
	const callers = 25
	var wg sync.WaitGroup
	results := make([]discord.PanelStatus, callers)
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = b.sharedStatus(context.Background(), 7, i%2 == 0, g.read) // manual refreshes and plain views alike
		}(i)
	}
	<-g.started
	// Give every caller time to arrive while the one read is still in progress.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		if g.calls.Load() > 1 {
			break
		}
	}
	close(g.release)
	wg.Wait()
	if n := g.calls.Load(); n != 1 {
		t.Fatalf("%d provider reads for %d simultaneous panel requests, want 1", n, callers)
	}
	for i := range results {
		if errs[i] != nil || results[i].State != "started" {
			t.Fatalf("caller %d: %+v %v", i, results[i], errs[i])
		}
	}
}

// TestPanelStatusFreshnessAndManualRefresh: a plain view reuses a read for panelStatusTTL, a
// manual refresh reads again once the last read is panelRefreshMin old, and a burst of manual
// refreshes inside that window costs nothing.
func TestPanelStatusFreshnessAndManualRefresh(t *testing.T) {
	b, clock := panelStatusBackend()
	g := newGatedRead("started")
	close(g.release)
	get := func(fresh bool) discord.PanelStatus {
		t.Helper()
		st, err := b.sharedStatus(context.Background(), 7, fresh, g.read)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	get(false)
	get(true) // a click right after: still the same read
	get(false)
	if n := g.calls.Load(); n != 1 {
		t.Fatalf("reads inside the refresh window = %d, want 1", n)
	}
	clock.advance(panelRefreshMin + time.Second)
	get(false) // a plain view still reuses it
	if n := g.calls.Load(); n != 1 {
		t.Fatalf("a plain view inside the TTL must not read, got %d reads", n)
	}
	g.state.Store("stopped")
	if st := get(true); st.State != "stopped" || g.calls.Load() != 2 {
		t.Fatalf("a manual refresh after the window must read again: %+v reads=%d", st, g.calls.Load())
	}
	clock.advance(panelStatusTTL + time.Second)
	get(false)
	if n := g.calls.Load(); n != 3 {
		t.Fatalf("an expired entry must be read again, got %d reads", n)
	}
	// Another installation never shares this one's entry.
	get2, err := b.sharedStatus(context.Background(), 8, false, g.read)
	if err != nil || g.calls.Load() != 4 || get2.State != "stopped" {
		t.Fatalf("installation 8 must have its own read: %+v %v reads=%d", get2, err, g.calls.Load())
	}
}

// TestPanelStatusInvalidatedByControlAction: a read that began before a restart/stop is never
// stored as the status after it, and the next caller reads again.
func TestPanelStatusInvalidatedByControlAction(t *testing.T) {
	b, _ := panelStatusBackend()
	before := newGatedRead("started")
	var early discord.PanelStatus
	var earlyErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		early, earlyErr = b.sharedStatus(context.Background(), 7, false, before.read)
	}()
	<-before.started
	b.invalidateStatus(7) // the control action lands while the read is in progress

	after := newGatedRead("stopped")
	close(after.release)
	st, err := b.sharedStatus(context.Background(), 7, false, after.read)
	if err != nil || st.State != "stopped" || after.calls.Load() != 1 {
		t.Fatalf("after the action a caller must get a new read, got %+v %v", st, err)
	}
	close(before.release)
	<-done
	if earlyErr != nil || early.State != "started" {
		t.Fatalf("the earlier caller still gets the answer it asked for: %+v %v", early, earlyErr)
	}
	// The pre-action answer was not written over the post-action one.
	st, err = b.sharedStatus(context.Background(), 7, false, after.read)
	if err != nil || st.State != "stopped" || after.calls.Load() != 1 {
		t.Fatalf("cache must hold the post-action status: %+v %v reads=%d", st, err, after.calls.Load())
	}
}

// TestPanelStatusCancellationIsBounded: a caller who gives up stops waiting at once, does not
// cancel the read for the others, and a failed read is not cached.
func TestPanelStatusCancellationIsBounded(t *testing.T) {
	b, _ := panelStatusBackend()
	g := newGatedRead("started")
	impatient, cancel := context.WithCancel(context.Background())
	gone := make(chan error, 1)
	go func() {
		_, err := b.sharedStatus(impatient, 7, false, g.read)
		gone <- err
	}()
	<-g.started
	patient := make(chan discord.PanelStatus, 1)
	go func() {
		st, _ := b.sharedStatus(context.Background(), 7, false, g.read)
		patient <- st
	}()
	cancel()
	select {
	case err := <-gone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the caller who gave up: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a cancelled caller kept waiting")
	}
	close(g.release)
	select {
	case st := <-patient:
		if st.State != "started" {
			t.Fatalf("the remaining caller lost its answer: %+v", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the shared read was cancelled with the first caller")
	}
	if n := g.calls.Load(); n != 1 {
		t.Fatalf("reads = %d, want 1", n)
	}

	// A failed read reaches its callers and is not cached.
	failing := newGatedRead("started")
	failing.err.Store(discord.ErrPanelNitrado)
	close(failing.release)
	if _, err := b.sharedStatus(context.Background(), 9, false, failing.read); !errors.Is(err, discord.ErrPanelNitrado) {
		t.Fatalf("failure must be returned: %v", err)
	}
	if _, err := b.sharedStatus(context.Background(), 9, false, failing.read); err == nil || failing.calls.Load() != 2 {
		t.Fatalf("a failure must not be cached: err=%v reads=%d", err, failing.calls.Load())
	}
}

// TestPanelStatusWrongServiceResponseShowsNoPlayers: an answer that does not name the requested
// service never supplies a player count.
func TestPanelStatusWrongServiceResponseShowsNoPlayers(t *testing.T) {
	now := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	n := 31
	mine := panelStatusFromLive(nitrado.GameserverLive{ServiceID: 555, Status: "started", Slots: 40, PlayerCurrent: &n, PlayerMax: 40}, "555", now)
	if mine.Players == nil || *mine.Players != 31 || mine.Capacity != 40 || mine.State != "started" {
		t.Fatalf("own service: %+v", mine)
	}
	other := panelStatusFromLive(nitrado.GameserverLive{ServiceID: 999, Status: "started", Slots: 40, PlayerCurrent: &n, PlayerMax: 40}, "555", now)
	if other.Players != nil {
		t.Fatalf("another service's player count was shown: %+v", other)
	}
}
