package routing

import (
	"context"
	"sync"
	"testing"
	"time"
)

// A confirmed repair of one guild's route drops that route's cached answers and no other: the
// repaired route is read again on the very next lookup, every other guild and route keeps its
// cached answer.
func TestP21InvalidateDropsOnlyTheNamedGuildRoute(t *testing.T) {
	store := &fakeStore{routes: map[cacheKey]string{
		{7, 1, RouteBounty}: "old", {7, 2, RouteBounty}: "old", {7, 1, RouteHeatmaps}: "heat", {8, 5, RouteBounty}: "other",
	}}
	r := NewResolver(store, time.Minute)
	ctx := context.Background()
	read := func(guild, server int64, key string) string {
		id, _, err := r.Resolve(ctx, guild, server, key)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	read(7, 1, RouteBounty)
	read(7, 2, RouteBounty)
	read(7, 1, RouteHeatmaps)
	read(8, 5, RouteBounty)
	store.routes[cacheKey{7, 1, RouteBounty}] = "new"
	store.routes[cacheKey{7, 2, RouteBounty}] = "new"
	store.routes[cacheKey{7, 1, RouteHeatmaps}] = "changed-elsewhere"
	store.routes[cacheKey{8, 5, RouteBounty}] = "changed-elsewhere"
	calls := store.calls

	r.Invalidate(7, RouteBounty)

	if read(7, 1, RouteBounty) != "new" || read(7, 2, RouteBounty) != "new" {
		t.Fatal("the repaired route must be read again for every server of the guild")
	}
	if read(7, 1, RouteHeatmaps) != "heat" || read(8, 5, RouteBounty) != "other" {
		t.Fatal("another route and another guild keep their cached answers")
	}
	if got := store.calls - calls; got != 2 {
		t.Fatalf("exactly the two dropped entries are read again, got %d store reads", got)
	}
	var nilResolver *Resolver
	nilResolver.Invalidate(7, RouteBounty) // nil-safe
}

// blockingStore lets a test hold one store read open.
type blockingStore struct {
	mu      sync.Mutex
	value   string
	entered chan struct{}
	release chan struct{}
	block   bool
}

func (b *blockingStore) ResolveChannel(context.Context, int64, int64, string) (string, bool, error) {
	b.mu.Lock()
	value, block := b.value, b.block
	b.block = false
	b.mu.Unlock()
	if block {
		b.entered <- struct{}{}
		<-b.release
	}
	return value, true, nil
}

// A store read that began before the repair must not be cached after it, exactly as with
// InvalidateAll: the answer it carries is from before the route changed.
func TestP21InvalidateDuringAReadNeverCachesTheOldAnswer(t *testing.T) {
	store := &blockingStore{value: "old", entered: make(chan struct{}), release: make(chan struct{}), block: true}
	r := NewResolver(store, time.Minute)
	ctx := context.Background()
	got := make(chan string, 1)
	go func() {
		id, _, _ := r.Resolve(ctx, 7, 1, RouteBounty)
		got <- id
	}()
	<-store.entered // the read holds the old answer
	store.mu.Lock()
	store.value = "new"
	store.mu.Unlock()
	r.Invalidate(7, RouteBounty)
	close(store.release)
	if id := <-got; id != "new" {
		t.Fatalf("the in-flight lookup must re-read after the invalidation, got %q", id)
	}
	if id, _, _ := r.Resolve(ctx, 7, 1, RouteBounty); id != "new" {
		t.Fatalf("the old answer must never be cached, got %q", id)
	}
}
