package discord

// Audit B05: a slow channel (route) lookup against the card queue.
//
// Every wait in this file is a barrier: a lookup is held open on a channel and
// released by the test. The only timers are failure detectors ("this must have
// returned by now"), never a way to order two steps.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/routing"
)

// b05API is a fake Discord that records which card reached which channel, in
// arrival order, and can be given a fault per channel.
type b05API struct {
	mu      sync.Mutex
	faults  map[string]error
	cards   map[string][]string // channel -> card names, in the order Discord accepted them
	sends   int                 // requests made, failed ones included
	deletes map[string]int      // channel -> messages deleted
	next    int
}

func newB05API() *b05API {
	return &b05API{faults: map[string]error{}, cards: map[string][]string{}, deletes: map[string]int{}}
}

var b05CardName = regexp.MustCompile(`V\d+-\d{3}`)

func (a *b05API) fault(channelID string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err == nil {
		delete(a.faults, channelID)
		return
	}
	a.faults[channelID] = err
}

func (a *b05API) ChannelMessagesBulkDelete(channelID string, ids []string, _ ...discordgo.RequestOption) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.deletes[channelID] += len(ids)
	return nil
}

func (a *b05API) ChannelMessageDelete(channelID, _ string, _ ...discordgo.RequestOption) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.deletes[channelID]++
	return nil
}

func (a *b05API) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sends++
	if err := a.faults[channelID]; err != nil {
		return nil, err
	}
	a.next++
	for _, e := range data.Embeds {
		raw, _ := json.Marshal(e)
		a.cards[channelID] = append(a.cards[channelID], b05CardName.FindString(string(raw)))
	}
	return &discordgo.Message{ID: fmt.Sprintf("m%d", a.next), Embeds: data.Embeds}, nil
}

// in returns the cards accepted in a channel, in order.
func (a *b05API) in(channelID string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.cards[channelID]...)
}

// channels returns every channel that holds at least one card.
func (a *b05API) channels() map[string]int {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]int{}
	for ch, c := range a.cards {
		if len(c) > 0 {
			out[ch] = len(c)
		}
	}
	return out
}

// b05Gate holds one call open: arm it, wait for entered, then let it go.
type b05Gate struct {
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func newB05Gate() *b05Gate {
	return &b05Gate{entered: make(chan struct{}, 1), release: make(chan struct{})}
}

func (g *b05Gate) arm() { g.armed.Store(true) }

func (g *b05Gate) pass() {
	if g != nil && g.armed.CompareAndSwap(true, false) {
		g.entered <- struct{}{}
		<-g.release
	}
}

// b05Within fails the test when ch has not delivered within the failure bound.
func b05Within(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
}

func b05Go(fn func()) <-chan struct{} {
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	return done
}

func b05Card(serverID int64, n int) *discordgo.MessageEmbed {
	return &discordgo.MessageEmbed{Title: fmt.Sprintf("V%d-%03d", serverID, n)}
}

func b05Names(serverID int64, from, to int) []string {
	var out []string
	for n := from; n <= to; n++ {
		out = append(out, fmt.Sprintf("V%d-%03d", serverID, n))
	}
	return out
}

func b05Pass(f *RotatingFeed) {
	if f.Mode() == FeedModeImmediate {
		f.postImmediate()
		return
	}
	f.flush()
}

func b05NoCoalesce(t *testing.T) {
	t.Helper()
	old := feedCoalesceWindow
	feedCoalesceWindow = 0
	t.Cleanup(func() { feedCoalesceWindow = old })
}

// b05RouteStore is the database behind routing.Resolver: it counts reads, can
// fail, and can hold a read open after it has taken its value.
type b05RouteStore struct {
	mu     sync.Mutex
	routes map[int64]string // server id -> channel
	err    error
	reads  int
	gate   *b05Gate
}

func (s *b05RouteStore) set(serverID int64, channelID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if channelID == "" {
		delete(s.routes, serverID)
		return
	}
	s.routes[serverID] = channelID
}

func (s *b05RouteStore) fail(err error) {
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
}

func (s *b05RouteStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

func (s *b05RouteStore) ResolveChannel(_ context.Context, _, serverID int64, _ string) (string, bool, error) {
	s.mu.Lock()
	s.reads++
	channelID, err := s.routes[serverID], s.err
	s.mu.Unlock()
	s.gate.pass() // the value above is what this read saw, like a database snapshot
	if err != nil {
		return "", false, err
	}
	return channelID, channelID != "", nil
}

// b05CountingResolver counts lookups made through the resolver (cache hits
// included), separately from the store reads behind it.
type b05CountingResolver struct {
	inner RouteResolver
	calls atomic.Int64
	gate  *b05Gate
}

func (r *b05CountingResolver) Resolve(ctx context.Context, guildRowID, serverID int64, routeKey string) (string, bool, error) {
	r.calls.Add(1)
	r.gate.pass()
	return r.inner.Resolve(ctx, guildRowID, serverID, routeKey)
}

// b05SetupStore counts reads of the legacy guild setup (a database read in
// production: PostgresSetupStore.Get has no cache).
type b05SetupStore struct {
	*InMemorySetupStore
	gets atomic.Int64
}

func (s *b05SetupStore) Get(guildID string) (*GuildSetup, error) {
	s.gets.Add(1)
	return s.InMemorySetupStore.Get(guildID)
}

// b05Server is one game server's publisher and kill feed, wired the way
// runServerWorker wires them (server_worker.go: publisher.SetRouting,
// killFeed.SetRouteChannelResolver(publisher.RouteChannelID), publisher.SetFeed).
type b05Server struct {
	id        int64
	publisher *KillfeedPublisher
	feed      *RotatingFeed
	resolver  *b05CountingResolver
	setup     *b05SetupStore
}

func newB05Server(api rotatingFeedAPI, routes RouteResolver, guildRowID, serverID int64, mode, legacyChannel string) *b05Server {
	setup := &b05SetupStore{InMemorySetupStore: NewInMemorySetupStore()}
	if legacyChannel != "" {
		_ = setup.Save(GuildSetup{GuildID: "bound-guild", KillfeedChannelID: legacyChannel})
	}
	counting := &b05CountingResolver{inner: routes}
	p := NewKillfeedPublisher(&Client{session: &discordgo.Session{}}, "")
	p.BindStore(setup, "bound-guild")
	p.SetRouting(counting, guildRowID, serverID)
	f := NewRotatingFeed(api, setup, "bound-guild", func(s *GuildSetup) string { return s.KillfeedChannelID }, time.Hour, 50)
	f.SetRouteChannelResolver(p.RouteChannelID)
	f.SetMode(mode)
	f.SetDeliveryScope(Deliveries.Activate(serverID))
	p.SetFeed(f)
	return &b05Server{id: serverID, publisher: p, feed: f, resolver: counting, setup: setup}
}

func b05Kill(serverID int64, n int) *killfeed.Event {
	return &killfeed.Event{Type: killfeed.EventPlayerKill, Timestamp: time.Date(2026, 9, 21, 0, 0, n, 0, time.UTC),
		Killer: &killfeed.PlayerRef{ID: "k", Name: "Killer"},
		Victim: &killfeed.PlayerRef{ID: fmt.Sprintf("v%d-%d", serverID, n), Name: fmt.Sprintf("V%d-%03d", serverID, n)}}
}

// TestB05EnqueueReturnsWhileTheRouteLookupIsBlocked (1): while one server's
// feed is inside a blocked route lookup, queuing a card returns at once - for
// that same feed and for an unrelated server's feed - in both delivery modes,
// and the unrelated server delivers its card meanwhile.
func TestB05EnqueueReturnsWhileTheRouteLookupIsBlocked(t *testing.T) {
	for _, mode := range []string{FeedModeImmediate, FeedModeRotating} {
		t.Run(mode, func(t *testing.T) {
			freshLedger(t)
			noFaultPause(t)
			b05NoCoalesce(t)
			api := newB05API()
			gate := newB05Gate()
			feedA := NewRotatingFeed(api, nil, "", func(*GuildSetup) string { return "" }, time.Hour, 50)
			feedA.SetRouteChannelResolver(func() string { gate.pass(); return "chan-101" })
			feedA.SetMode(mode)
			feedA.SetDeliveryScope(Deliveries.Activate(101))
			feedB := NewRotatingFeed(api, nil, "", func(*GuildSetup) string { return "" }, time.Hour, 50)
			feedB.SetRouteChannelResolver(func() string { return "chan-201" })
			feedB.SetMode(mode)
			feedB.SetDeliveryScope(Deliveries.Activate(201))

			feedA.Enqueue(b05Card(101, 1))
			gate.arm()
			passA := b05Go(func() { b05Pass(feedA) })
			b05Within(t, "server 101's route lookup starting", gate.entered)

			// Same feed: the lookup is in progress and holds no lock the queue needs.
			start := time.Now()
			b05Within(t, "EnqueueTimed on the feed whose lookup is blocked", b05Go(func() {
				feedA.EnqueueTimed(b05Card(101, 2), killfeed.FeedTiming{})
			}))
			sameFeed := time.Since(start)
			// Unrelated server: queue, and deliver, while 101 is still blocked.
			start = time.Now()
			b05Within(t, "EnqueueTimed on an unrelated server's feed", b05Go(func() {
				feedB.EnqueueTimed(b05Card(201, 1), killfeed.FeedTiming{})
			}))
			otherFeed := time.Since(start)
			b05Within(t, "the unrelated server's delivery pass", b05Go(func() { b05Pass(feedB) }))
			if got := api.in("chan-201"); !reflect.DeepEqual(got, b05Names(201, 1, 1)) {
				t.Fatalf("unrelated server delivered %v while its neighbour's lookup was blocked, want its one card", got)
			}
			if got := api.in("chan-101"); len(got) != 0 {
				t.Fatalf("server 101 posted %v before its lookup returned", got)
			}
			select {
			case <-passA:
				t.Fatal("server 101's pass ended while its lookup was still blocked")
			default:
			}

			close(gate.release)
			b05Within(t, "server 101's pass finishing", passA)
			b05Pass(feedA) // rotating: the card queued during the lookup belongs to the next cycle
			if got := api.in("chan-101"); !reflect.DeepEqual(got, b05Names(101, 1, 2)) {
				t.Fatalf("server 101 cards = %v, want both, in queue order", got)
			}
			if got := api.channels(); !reflect.DeepEqual(got, map[string]int{"chan-101": 2, "chan-201": 1}) {
				t.Fatalf("cards per channel = %v: a card reached a channel that is not its server's", got)
			}
			a, _ := serverRoute(t, 101, "KILLFEED")
			b, _ := serverRoute(t, 201, "KILLFEED")
			if a.Queued != 2 || a.Delivered != 2 || b.Queued != 1 || b.Delivered != 1 {
				t.Fatalf("ledger: 101 %+v, 201 %+v", a, b)
			}
			t.Logf("B05 %s: EnqueueTimed during a blocked lookup returned in %s (same feed) and %s (unrelated server)", mode, sameFeed, otherFeed)
		})
	}
}

// TestB05LookupsAndStoreReadsPerCard (2): how many resolver lookups, route
// store reads (database queries in production) and legacy-setup reads one card
// costs, with the route cache warm and cold. Lookups and database reads are
// counted separately: two lookups are not two queries.
func TestB05LookupsAndStoreReadsPerCard(t *testing.T) {
	const cards = 10
	cases := []struct {
		name, mode   string
		routed, cold bool
		// expected totals for `cards` kills
		lookups, routeReads, setupReads int
	}{
		// Immediate: one lookup when the kill is published (persistence
		// goroutine) and one when the feed posts it (feed goroutine).
		{"routed, warm cache", FeedModeImmediate, true, false, 2 * cards, 1, 0},
		{"routed, cache dropped before every kill", FeedModeImmediate, true, true, 2 * cards, cards, 0},
		{"no route (legacy channel)", FeedModeImmediate, false, false, 2 * cards, 1, 2 * cards},
		// Rotating: one lookup per kill when it is published, one per cycle.
		{"routed, warm cache", FeedModeRotating, true, false, cards + 1, 1, 0},
		{"routed, cache dropped before every kill", FeedModeRotating, true, true, cards + 1, cards, 0},
		{"no route (legacy channel)", FeedModeRotating, false, false, cards + 1, 1, cards + 1},
	}
	for _, tc := range cases {
		t.Run(tc.mode+"/"+tc.name, func(t *testing.T) {
			freshLedger(t)
			noFaultPause(t)
			b05NoCoalesce(t)
			api := newB05API()
			store := &b05RouteStore{routes: map[int64]string{}}
			want := "legacy-chan"
			if tc.routed {
				store.set(101, "chan-101")
				want = "chan-101"
			}
			cache := routing.NewResolver(store, time.Hour)
			s := newB05Server(api, cache, 1, 101, tc.mode, "legacy-chan")
			for n := 1; n <= cards; n++ {
				if tc.cold {
					cache.InvalidateAll()
				}
				if err := s.publisher.PublishKill(b05Kill(101, n)); err != nil {
					t.Fatalf("kill %d: %v", n, err)
				}
				if tc.mode == FeedModeImmediate {
					s.feed.postImmediate()
				}
			}
			if tc.mode == FeedModeRotating {
				s.feed.flush()
			}
			if got := api.in(want); !reflect.DeepEqual(got, b05Names(101, 1, cards)) {
				t.Fatalf("cards in %s = %v, want all %d in order", want, got, cards)
			}
			lookups, routeReads, setupReads := int(s.resolver.calls.Load()), store.count(), int(s.setup.gets.Load())
			t.Logf("B05 %-9s %-40s: %d cards -> %d resolver lookups (%.1f/card), %d route store reads (%.1f/card), %d legacy setup reads (%.1f/card)",
				tc.mode, tc.name, cards, lookups, float64(lookups)/cards, routeReads, float64(routeReads)/cards, setupReads, float64(setupReads)/cards)
			if lookups != tc.lookups || routeReads != tc.routeReads || setupReads != tc.setupReads {
				t.Fatalf("lookups/routeReads/setupReads = %d/%d/%d, want %d/%d/%d", lookups, routeReads, setupReads, tc.lookups, tc.routeReads, tc.setupReads)
			}
		})
	}
}

// TestB05RouteChangedDuringTheLookup (3): the route is changed (and the cache
// dropped, as the SaaS API does) while the feed's lookup is still reading the
// store. The card that was waiting, and the next one, go to the channel that is
// valid when they are sent: never to the outdated channel, never to another
// server's.
func TestB05RouteChangedDuringTheLookup(t *testing.T) {
	for _, mode := range []string{FeedModeImmediate, FeedModeRotating} {
		t.Run(mode, func(t *testing.T) {
			freshLedger(t)
			noFaultPause(t)
			b05NoCoalesce(t)
			api := newB05API()
			gate := newB05Gate()
			store := &b05RouteStore{routes: map[int64]string{101: "chan-old", 102: "chan-102"}, gate: gate}
			cache := routing.NewResolver(store, time.Hour)
			s := newB05Server(api, cache, 1, 101, mode, "")
			neighbour := newB05Server(api, cache, 1, 102, mode, "")

			s.feed.Enqueue(b05Card(101, 1))
			gate.arm()
			pass := b05Go(func() { b05Pass(s.feed) })
			b05Within(t, "the store read starting", gate.entered) // it has read chan-old

			store.set(101, "chan-new")
			cache.InvalidateAll()
			close(gate.release)
			b05Within(t, "the pass finishing", pass)

			s.feed.Enqueue(b05Card(101, 2))
			b05Pass(s.feed)
			if err := neighbour.publisher.PublishKill(b05Kill(102, 1)); err != nil {
				t.Fatal(err)
			}
			b05Pass(neighbour.feed)

			if got := api.in("chan-old"); len(got) != 0 {
				t.Fatalf("cards posted to the outdated channel: %v", got)
			}
			if got := api.in("chan-new"); !reflect.DeepEqual(got, b05Names(101, 1, 2)) {
				t.Fatalf("cards in the new channel = %v, want both, in order", got)
			}
			if got := api.channels(); !reflect.DeepEqual(got, map[string]int{"chan-new": 2, "chan-102": 1}) {
				t.Fatalf("cards per channel = %v", got)
			}
			if r, _ := serverRoute(t, 101, "KILLFEED"); r.ChannelID != "chan-new" || r.Delivered != 2 {
				t.Fatalf("server 101 ledger: %+v", r)
			}
			if r, _ := serverRoute(t, 102, "KILLFEED"); r.ChannelID != "chan-102" || r.Delivered != 1 {
				t.Fatalf("server 102 ledger: %+v", r)
			}
		})
	}
}

// TestB05RouteMovedBetweenPassesTakesTheOldWindowDown pins the revalidation
// policy itself (immediate mode): the destination is resolved afresh on every
// pass, so after a move the next card goes to the new channel and the cards
// this feed still shows in the old channel are removed.
func TestB05RouteMovedBetweenPassesTakesTheOldWindowDown(t *testing.T) {
	freshLedger(t)
	noFaultPause(t)
	b05NoCoalesce(t)
	api := newB05API()
	store := &b05RouteStore{routes: map[int64]string{101: "chan-old"}}
	cache := routing.NewResolver(store, time.Hour)
	s := newB05Server(api, cache, 1, 101, FeedModeImmediate, "")
	for n := 1; n <= 2; n++ {
		if err := s.publisher.PublishKill(b05Kill(101, n)); err != nil {
			t.Fatal(err)
		}
		s.feed.postImmediate()
	}
	store.set(101, "chan-new")
	cache.InvalidateAll()
	if err := s.publisher.PublishKill(b05Kill(101, 3)); err != nil {
		t.Fatal(err)
	}
	s.feed.postImmediate()
	if got := api.in("chan-new"); !reflect.DeepEqual(got, b05Names(101, 3, 3)) {
		t.Fatalf("new channel = %v", got)
	}
	if got := api.in("chan-old"); !reflect.DeepEqual(got, b05Names(101, 1, 2)) {
		t.Fatalf("old channel received %v: only the two cards sent before the move belong there", got)
	}
	api.mu.Lock()
	deleted := api.deletes["chan-old"]
	api.mu.Unlock()
	if deleted != 2 {
		t.Fatalf("old channel: %d messages removed after the move, want 2", deleted)
	}
}

// TestB05Destinations (4): missing, transient lookup error, forbidden and
// stale (deleted) destinations.
func TestB05Destinations(t *testing.T) {
	forbidden := restErr(403, 50013, "")
	unknownChannel := restErr(404, 10003, "")

	t.Run("missing: no route and no legacy channel -> no card is queued", func(t *testing.T) {
		for _, mode := range []string{FeedModeImmediate, FeedModeRotating} {
			freshLedger(t)
			api := newB05API()
			store := &b05RouteStore{routes: map[int64]string{102: "chan-102"}}
			s := newB05Server(api, routing.NewResolver(store, time.Hour), 1, 101, mode, "")
			err := s.publisher.PublishKill(b05Kill(101, 1))
			if err == nil || err.Error() != "killfeed channel not configured" {
				t.Fatalf("%s: PublishKill = %v, want the not-configured error (the engine counts it as a publish error)", mode, err)
			}
			b05Pass(s.feed)
			if waiting, _ := s.feed.Backlog(); waiting != 0 {
				t.Fatalf("%s: %d cards queued for a server with no destination", mode, waiting)
			}
			// Hardening PH02: the stored kill with no card is counted once as unrouted, with the
			// proven reason (no destination), and still never queued or sent. Before, the ledger
			// had no record at all (evidence/PH02-b05-missing-destination-before.txt).
			if r, ok := serverRoute(t, 101, "KILLFEED"); !ok || r.Queued != 0 || r.Delivered != 0 || r.Sent != 0 || r.Unrouted != 1 || r.Destination != DestinationNone {
				t.Fatalf("%s: want the kill counted once as unrouted (destination NONE) and never queued: %+v", mode, r)
			}
			if got := api.channels(); len(got) != 0 {
				t.Fatalf("%s: cards were posted somewhere: %v", mode, got)
			}
		}
	})

	t.Run("missing when the card is already queued: it waits (immediate) or is counted unrouted (rotating), never posted elsewhere", func(t *testing.T) {
		freshLedger(t)
		noFaultPause(t)
		b05NoCoalesce(t)
		api := newB05API()
		store := &b05RouteStore{routes: map[int64]string{102: "chan-102"}}
		cache := routing.NewResolver(store, time.Hour)
		imm := newB05Server(api, cache, 1, 101, FeedModeImmediate, "")
		rot := newB05Server(api, cache, 1, 103, FeedModeRotating, "")
		imm.feed.Enqueue(b05Card(101, 1))
		rot.feed.Enqueue(b05Card(103, 1))
		imm.feed.postImmediate()
		rot.feed.flush()
		if got := api.channels(); len(got) != 0 {
			t.Fatalf("cards were posted without a destination: %v", got)
		}
		if waiting, _ := imm.feed.Backlog(); waiting != 1 {
			t.Fatalf("immediate: %d cards waiting, want 1", waiting)
		}
		if r, _ := serverRoute(t, 103, "KILLFEED"); r.Queued != 1 || r.Unrouted != 1 || r.Delivered != 0 {
			t.Fatalf("rotating: %+v, want 1 queued and 1 unrouted", r)
		}
		// The route appears: the waiting card goes there, exactly once.
		store.set(101, "chan-101")
		cache.InvalidateAll()
		imm.feed.postImmediate()
		imm.feed.postImmediate()
		if got := api.channels(); !reflect.DeepEqual(got, map[string]int{"chan-101": 1}) {
			t.Fatalf("after the route appeared: %v", got)
		}
	})

	t.Run("transient lookup error: legacy fallback as documented, error never cached, route used again once it reads", func(t *testing.T) {
		for _, mode := range []string{FeedModeImmediate, FeedModeRotating} {
			freshLedger(t)
			noFaultPause(t)
			b05NoCoalesce(t)
			api := newB05API()
			store := &b05RouteStore{routes: map[int64]string{101: "chan-101", 102: "chan-102"}}
			cache := routing.NewResolver(store, time.Hour)
			s := newB05Server(api, cache, 1, 101, mode, "legacy-chan")
			store.fail(errors.New("database unavailable"))
			if err := s.publisher.PublishKill(b05Kill(101, 1)); err != nil {
				t.Fatalf("%s: %v", mode, err)
			}
			b05Pass(s.feed)
			before := store.count()
			store.fail(nil)
			if err := s.publisher.PublishKill(b05Kill(101, 2)); err != nil {
				t.Fatalf("%s: %v", mode, err)
			}
			b05Pass(s.feed)
			if store.count() != before+1 {
				t.Fatalf("%s: %d store reads after recovery, want 1: a failed lookup must not be cached", mode, store.count()-before)
			}
			if got := api.channels(); !reflect.DeepEqual(got, map[string]int{"legacy-chan": 1, "chan-101": 1}) {
				t.Fatalf("%s: cards per channel = %v, want the first on the legacy channel and the second on the route", mode, got)
			}
		}
	})

	t.Run("transient lookup error with no legacy channel: nothing is posted anywhere", func(t *testing.T) {
		freshLedger(t)
		api := newB05API()
		store := &b05RouteStore{routes: map[int64]string{101: "chan-101", 102: "chan-102"}, err: errors.New("database unavailable")}
		s := newB05Server(api, routing.NewResolver(store, time.Hour), 1, 101, FeedModeImmediate, "")
		if err := s.publisher.PublishKill(b05Kill(101, 1)); err == nil {
			t.Fatal("PublishKill succeeded with no readable destination")
		}
		s.feed.postImmediate()
		if got := api.channels(); len(got) != 0 {
			t.Fatalf("cards posted: %v", got)
		}
	})

	for _, tc := range []struct {
		name  string
		fault error
	}{{"forbidden", forbidden}, {"stale (channel deleted)", unknownChannel}} {
		t.Run(tc.name+": the card is kept, the fault stays on its own server, and it is delivered once to the valid destination", func(t *testing.T) {
			freshLedger(t)
			noFaultPause(t)
			b05NoCoalesce(t)
			api := newB05API()
			store := &b05RouteStore{routes: map[int64]string{101: "chan-101", 201: "chan-201"}}
			cache := routing.NewResolver(store, time.Hour)
			s := newB05Server(api, cache, 1, 101, FeedModeImmediate, "")
			other := newB05Server(api, cache, 2, 201, FeedModeImmediate, "")
			api.fault("chan-101", tc.fault)
			if err := s.publisher.PublishKill(b05Kill(101, 1)); err != nil {
				t.Fatal(err)
			}
			s.feed.postImmediate()
			if err := other.publisher.PublishKill(b05Kill(201, 1)); err != nil {
				t.Fatal(err)
			}
			other.feed.postImmediate()
			a, _ := serverRoute(t, 101, "KILLFEED")
			b, _ := serverRoute(t, 201, "KILLFEED")
			if a.LastErrorClass != DeliveryConfigFault || a.ChannelID != "chan-101" || a.Delivered != 0 {
				t.Fatalf("faulted server: %+v", a)
			}
			if b.LastErrorClass != "" || b.Delivered != 1 || b.ChannelID != "chan-201" {
				t.Fatalf("healthy server took the neighbour's fault: %+v", b)
			}
			if waiting, _ := s.feed.Backlog(); waiting != 1 {
				t.Fatalf("%d cards waiting, want the faulted card kept", waiting)
			}
			// The owner points the route at a channel that works.
			store.set(101, "chan-101b")
			cache.InvalidateAll()
			s.feed.postImmediate()
			s.feed.postImmediate()
			if got := api.channels(); !reflect.DeepEqual(got, map[string]int{"chan-101b": 1, "chan-201": 1}) {
				t.Fatalf("cards per channel = %v", got)
			}
		})
	}
}

// TestB05OrderSingleOwnerAndCancellation (5): cards queued while the feed's own
// goroutine is inside a blocked lookup, with the worker stopped during that
// lookup, are all posted by that one goroutine, in queue order, exactly once,
// and Run returns.
func TestB05OrderSingleOwnerAndCancellation(t *testing.T) {
	const cards = 20
	for _, mode := range []string{FeedModeImmediate, FeedModeRotating} {
		t.Run(mode, func(t *testing.T) {
			freshLedger(t)
			noFaultPause(t)
			b05NoCoalesce(t)
			api := newB05API()
			gate := newB05Gate()
			f := NewRotatingFeed(api, nil, "", func(*GuildSetup) string { return "" }, time.Hour, 50)
			f.SetRouteChannelResolver(func() string { gate.pass(); return "chan-101" })
			f.SetMode(mode)
			f.SetDeliveryScope(Deliveries.Activate(101))
			ctx, cancel := context.WithCancel(context.Background())
			gate.arm()
			run := b05Go(func() { f.Run(ctx) })
			f.Enqueue(b05Card(101, 1))
			if mode == FeedModeRotating {
				cancel() // the rotating feed looks the route up in its final flush
			}
			b05Within(t, "the feed goroutine's lookup starting", gate.entered)
			for n := 2; n <= cards; n++ {
				f.Enqueue(b05Card(101, n))
			}
			cancel()
			close(gate.release)
			b05Within(t, "Run returning after cancellation", run)

			got := api.in("chan-101")
			if mode == FeedModeImmediate {
				if !reflect.DeepEqual(got, b05Names(101, 1, cards)) {
					t.Fatalf("cards = %v, want all %d, once each, in queue order", got, cards)
				}
			} else {
				// A rotating cycle posts what was queued when it began; the cards
				// queued during its lookup arrived after the last cycle and are
				// counted, never posted out of order or silently lost.
				if !reflect.DeepEqual(got, b05Names(101, 1, 1)) {
					t.Fatalf("cards = %v, want the one card of the final cycle", got)
				}
			}
			r, _ := serverRoute(t, 101, "KILLFEED")
			if r.Queued != cards || r.Delivered+r.Dropped != cards {
				t.Fatalf("ledger does not account for every card: %+v", r)
			}
			if mode == FeedModeImmediate && r.Dropped != 0 {
				t.Fatalf("immediate mode dropped %d cards", r.Dropped)
			}
			if waiting, _ := f.Backlog(); waiting != 0 {
				t.Fatalf("%d cards left in a stopped feed", waiting)
			}
			if got := api.channels(); len(got) != 1 {
				t.Fatalf("cards per channel = %v", got)
			}
		})
	}
}

// b05Store is the persistence store of the queue test: it reports every kill
// insert on a channel.
type b05Store struct {
	inserted chan struct{}
	kills    atomic.Int64
}

func (s *b05Store) UpsertPlayer(context.Context, int64, string, string, time.Time) (int64, error) {
	return 1, nil
}

func (s *b05Store) InsertKill(context.Context, repository.KillRecord) error {
	s.kills.Add(1)
	s.inserted <- struct{}{}
	return nil
}

func (s *b05Store) InsertDeath(context.Context, repository.DeathRecord) error { return nil }

// TestB05PublishKillLookupRunsOnThePersistenceQueue measures the lookup that is
// still made before a card is queued (KillfeedPublisher.PublishKill ->
// channelID). It runs in the kill-persisted hook, on the server's persistence
// goroutine, which handles one event at a time in log order. While that lookup
// is blocked, the server's next event stays in the queue, untouched; another
// server's queue is not affected. The delay for the next event equals the
// lookup time, one for one.
//
// This is a characterization of today's behaviour, kept as evidence. It is not
// a defect assertion: the lookup is what decides that a server with no
// destination gets no card at all.
func TestB05PublishKillLookupRunsOnThePersistenceQueue(t *testing.T) {
	freshLedger(t)
	noFaultPause(t)
	b05NoCoalesce(t)
	api := newB05API()
	store := &b05RouteStore{routes: map[int64]string{101: "chan-101", 201: "chan-201"}}
	cache := routing.NewResolver(store, time.Hour)
	slow := newB05Server(api, cache, 1, 101, FeedModeImmediate, "")
	healthy := newB05Server(api, cache, 2, 201, FeedModeImmediate, "")
	gate := newB05Gate()
	slow.resolver.gate = gate

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type rig struct {
		store *b05Store
		pq    *killfeed.PersistenceQueue
		done  <-chan struct{}
	}
	start := func(s *b05Server, guild int64) rig {
		st := &b05Store{inserted: make(chan struct{}, 8)}
		pq := killfeed.NewPersistenceQueueWithServerID(st, guild, s.id, "svc")
		pq.SetKillPersistedHook(func(ev *killfeed.Event) { _ = s.publisher.PublishKill(ev) })
		return rig{store: st, pq: pq, done: b05Go(func() { pq.Run(ctx) })}
	}
	a, b := start(slow, 1), start(healthy, 2)

	gate.arm()
	first := b05Go(func() {
		if err := a.pq.EnqueueAndWait(context.Background(), b05Kill(101, 1)); err != nil {
			t.Errorf("kill 1: %v", err)
		}
	})
	// The first kill is stored, and its hook is now inside the blocked lookup.
	b05Within(t, "the first kill being stored", b05Go(func() { <-a.store.inserted }))
	b05Within(t, "the publish lookup starting", gate.entered)

	if !a.pq.Enqueue(b05Kill(101, 2)) {
		t.Fatal("the second kill was not accepted by the queue")
	}
	// Another server's persistence and delivery complete meanwhile.
	b05Within(t, "the healthy server's kill being persisted", b05Go(func() {
		if err := b.pq.EnqueueAndWait(context.Background(), b05Kill(201, 1)); err != nil {
			t.Errorf("healthy kill: %v", err)
		}
	}))
	healthy.feed.postImmediate()
	if got := api.in("chan-201"); !reflect.DeepEqual(got, b05Names(201, 1, 1)) {
		t.Fatalf("healthy server delivered %v", got)
	}
	// The slow server's second kill has not been touched: it is still in the
	// queue, and nothing of it has been written.
	if depth := a.pq.Depth(); depth != 1 {
		t.Fatalf("queue depth = %d, want the second kill still waiting", depth)
	}
	if n := a.store.kills.Load(); n != 1 {
		t.Fatalf("%d kills stored on the slow server, want 1: the second must wait for the first kill's lookup", n)
	}
	select {
	case <-first:
		t.Fatal("the first kill was acknowledged while its lookup was blocked")
	default:
	}

	close(gate.release)
	b05Within(t, "the first kill being acknowledged", first)
	b05Within(t, "the second kill being stored", b05Go(func() { <-a.store.inserted }))
	a.pq.Close()
	b.pq.Close()
	cancel()
	b05Within(t, "queue A stopping", a.done)
	b05Within(t, "queue B stopping", b.done)
	slow.feed.postImmediate()
	if got := api.in("chan-101"); !reflect.DeepEqual(got, b05Names(101, 1, 2)) {
		t.Fatalf("slow server cards = %v, want both in order", got)
	}
	t.Log("B05: the next event of server 101 stayed in the persistence queue (depth 1, 1 of 2 kills stored) until the first kill's publish lookup returned; server 201 persisted and delivered meanwhile")
}

// TestB05LegacyFallbackIsKeyedOnTheBoundGuild pins the legacy fallback at feed
// level: a publisher with no KILLFEED route uses the legacy channel of the
// Discord guild it was bound to (BindStore), whatever guild row its server
// belongs to. Which guild a worker binds is the app's decision: since F2 each
// worker binds its server's OWN guild (server_worker.go: killfeedDelivery,
// pinned by TestF2LegacyKillChannelIsTheServersOwnGuildsPostgres), so the
// second case below is no longer what production wires.
func TestB05LegacyFallbackIsKeyedOnTheBoundGuild(t *testing.T) {
	freshLedger(t)
	api := newB05API()
	cache := routing.NewResolver(&b05RouteStore{routes: map[int64]string{}}, time.Hour)
	own := newB05Server(api, cache, 1, 101, FeedModeRotating, "legacy-chan")
	otherGuildRow := newB05Server(api, cache, 2, 201, FeedModeRotating, "legacy-chan")
	if got := own.publisher.channelID(); got != "legacy-chan" {
		t.Fatalf("server of the bound guild: %q", got)
	}
	if got := otherGuildRow.publisher.channelID(); got != "legacy-chan" {
		t.Fatalf("a publisher bound to a guild resolves that guild's legacy channel whatever its server's guild row; got %q", got)
	}
}
