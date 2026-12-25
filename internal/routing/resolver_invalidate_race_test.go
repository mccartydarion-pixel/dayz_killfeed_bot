package routing

import (
	"context"
	"sync"
	"testing"
	"time"
)

// gatedStore is a RouteStore whose read can be held open: the value is taken
// when the read starts (like a database snapshot) and returned when the test
// lets it go.
type gatedStore struct {
	mu      sync.Mutex
	channel string
	calls   int
	gates   int // how many of the next reads are held
	entered chan struct{}
	release chan struct{}
}

func (s *gatedStore) set(channel string) {
	s.mu.Lock()
	s.channel = channel
	s.mu.Unlock()
}

func (s *gatedStore) reads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *gatedStore) ResolveChannel(context.Context, int64, int64, string) (string, bool, error) {
	s.mu.Lock()
	s.calls++
	channel, gate := s.channel, s.gates > 0
	if gate {
		s.gates--
	}
	s.mu.Unlock()
	if gate {
		s.entered <- struct{}{}
		s.release <- struct{}{}
	}
	return channel, channel != "", nil
}

// TestRouteChangedDuringAReadIsNeverCachedOrReturnedStale: a route is changed
// in this process (the SaaS API writes it, then calls InvalidateAll) while a
// lookup that began before the change is still reading. The answer of that
// read describes the route before the change. It must not be handed to the
// caller as the destination, and above all must not be written into the cache,
// where it would send every card to the outdated channel until the TTL ends.
func TestRouteChangedDuringAReadIsNeverCachedOrReturnedStale(t *testing.T) {
	store := &gatedStore{channel: "old-chan", gates: 1, entered: make(chan struct{}, 1), release: make(chan struct{})}
	r := NewResolver(store, time.Hour)

	type answer struct {
		channel string
		found   bool
		err     error
	}
	first := make(chan answer, 1)
	go func() {
		id, found, err := r.Resolve(context.Background(), 7, 1, RouteKillfeed)
		first <- answer{id, found, err}
	}()
	<-store.entered // the lookup has read "old-chan" and has not returned yet

	store.set("new-chan") // the route is changed and committed ...
	r.InvalidateAll()     // ... and the API drops the cache, as it does today
	<-store.release

	got := <-first
	if got.err != nil {
		t.Fatalf("lookup failed: %v", got.err)
	}
	if got.channel != "new-chan" {
		t.Errorf("the lookup that raced the change returned %q; a card would be posted to the outdated channel", got.channel)
	}
	// Whatever that first call returned, nothing stale may be left behind.
	id, found, err := r.Resolve(context.Background(), 7, 1, RouteKillfeed)
	if err != nil || !found || id != "new-chan" {
		t.Fatalf("lookup after the change = (%q, %v, %v), want new-chan: the outdated channel was cached", id, found, err)
	}
	if n := store.reads(); n != 2 {
		t.Errorf("store reads = %d, want 2 (the read that raced the change and one re-read)", n)
	}
	// And the fresh answer is cached as usual: no extra read per lookup.
	r.Resolve(context.Background(), 7, 1, RouteKillfeed)
	if n := store.reads(); n != 2 {
		t.Errorf("store reads after a warm lookup = %d, want 2", n)
	}
}

// TestRouteReadWithoutAChangeIsReadOnce pins the normal path next to the test
// above: with no invalidation during the read there is exactly one store read.
func TestRouteReadWithoutAChangeIsReadOnce(t *testing.T) {
	store := &gatedStore{channel: "chan", gates: 1, entered: make(chan struct{}, 1), release: make(chan struct{})}
	r := NewResolver(store, time.Hour)
	done := make(chan string, 1)
	go func() {
		id, _, _ := r.Resolve(context.Background(), 7, 1, RouteKillfeed)
		done <- id
	}()
	<-store.entered
	<-store.release
	if id := <-done; id != "chan" {
		t.Fatalf("got %q, want chan", id)
	}
	if n := store.reads(); n != 1 {
		t.Fatalf("store reads = %d, want 1", n)
	}
}

// TestRouteChangedTwiceDuringAReadIsReturnedButNotCached: the routes change
// during the read and again during the one re-read. The lookup stays bounded at
// two store reads, returns the newest answer it has, and caches nothing, so the
// next lookup reads the store again.
func TestRouteChangedTwiceDuringAReadIsReturnedButNotCached(t *testing.T) {
	store := &gatedStore{channel: "chan-1", gates: 2, entered: make(chan struct{}, 1), release: make(chan struct{})}
	r := NewResolver(store, time.Hour)
	done := make(chan string, 1)
	go func() {
		id, _, _ := r.Resolve(context.Background(), 7, 1, RouteKillfeed)
		done <- id
	}()
	<-store.entered
	store.set("chan-2")
	r.InvalidateAll()
	<-store.release
	<-store.entered // the re-read has read "chan-2"
	store.set("chan-3")
	r.InvalidateAll()
	<-store.release
	if id := <-done; id != "chan-2" {
		t.Fatalf("got %q, want the newest answer read (chan-2)", id)
	}
	if n := store.reads(); n != 2 {
		t.Fatalf("store reads = %d, want 2: the re-read is bounded", n)
	}
	if id, _, _ := r.Resolve(context.Background(), 7, 1, RouteKillfeed); id != "chan-3" {
		t.Fatalf("next lookup = %q, want chan-3: nothing outdated may be cached", id)
	}
	if n := store.reads(); n != 3 {
		t.Fatalf("store reads = %d, want 3", n)
	}
}
