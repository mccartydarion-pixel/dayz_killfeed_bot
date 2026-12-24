package discord

// Audit B07: the status board, the route syncer, the heatmap board and the bounty
// board each ask for the whole active fleet (App.allGuildServers ->
// ServerRepository.ListActive) on their own 30 s timer. These tests count what that
// costs over an hour and pin that a failed fleet read is never treated as "no
// servers": nothing is deleted, moved or re-posted.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/killfeed"
)

// b07Fleet is the fleet list with a per-consumer call counter.
type b07Fleet struct {
	mu     sync.Mutex
	guilds []GuildServers
	err    error
	empty  bool
	now    func() time.Time
	calls  map[string]int
	at     map[time.Time]int // calls per simulated instant
}

func (f *b07Fleet) as(consumer string) AllGuildServersFunc {
	return func(context.Context) ([]GuildServers, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls[consumer]++
		if f.now != nil {
			f.at[f.now()]++
		}
		if f.err != nil {
			return nil, f.err
		}
		if f.empty {
			return nil, nil
		}
		return append([]GuildServers(nil), f.guilds...), nil
	}
}

func (f *b07Fleet) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		n += c
	}
	return n
}

type b07Leaderboard struct{ refreshes int }

func (l *b07Leaderboard) RefreshOnce(context.Context) error { l.refreshes++; return nil }

// b07World is 3 guilds with 5 servers, every board routed to its own channel per
// guild, and the four fleet-wide consumers over one shared RoutePanels (as in the app).
type b07World struct {
	fleet       *b07Fleet
	clock       time.Time
	resolver    *keyedResolver
	api         *fakeDiscord
	store       *memPanelStore
	status      *ServerStatusBoard
	syncer      *RouteSyncer
	heatmap     *HeatmapBoard
	bounty      *BountyBoard
	heatmaps    *heatmapFake
	lister      *fakeBoardLister
	leaderboard *b07Leaderboard
	restored    int
}

var b07Guilds = []GuildServers{{GuildRowID: 10, ServerIDs: []int64{1, 2}}, {GuildRowID: 20, ServerIDs: []int64{3, 4}}, {GuildRowID: 30, ServerIDs: []int64{5}}}

func newB07World(t *testing.T) *b07World {
	t.Helper()
	w := &b07World{clock: time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC), resolver: newKeyedResolver(), api: newFakeDiscord(), store: newMemPanelStore(),
		heatmaps: &heatmapFake{}, lister: &fakeBoardLister{}, leaderboard: &b07Leaderboard{}}
	w.fleet = &b07Fleet{guilds: b07Guilds, calls: map[string]int{}, at: map[time.Time]int{}, now: func() time.Time { return w.clock }}
	for _, g := range b07Guilds {
		for _, server := range g.ServerIDs {
			for key, prefix := range map[string]string{routeKeyServerStatus: "status", routeKeyHeatmaps: "heat", routeKeyBounty: "bounty", routeKeyLinkGamertag: "link", routeKeyStatsLeaderboards: "stats", routeKeyAutoLeaderboard: "board"} {
				w.resolver.set(g.GuildRowID, server, key, fmt.Sprintf("%s-g%d", prefix, g.GuildRowID))
			}
		}
	}
	panels := NewRoutePanels(w.api, w.store)
	w.status = NewServerStatusBoard(w.resolver, w.fleet.as("status board"), panels)
	w.status.now = func() time.Time { return w.clock }
	w.syncer = NewRouteSyncer(w.resolver, w.fleet.as("route syncer"), panels, w.api, NewInMemorySetupStore(), "b07-primary", 10)
	w.syncer.SetLeaderboard(w.leaderboard)
	w.syncer.SetLegacyRestore(func() { w.restored++ })
	w.heatmap = NewHeatmapBoard(w.resolver, w.fleet.as("heatmap board"), panels, w.heatmaps, 30*time.Minute)
	w.heatmap.now = func() time.Time { return w.clock }
	w.bounty = NewBountyBoard(w.resolver, w.fleet.as("bounty board"), panels, w.lister)
	return w
}

// start is what each Run does first; tick is what each Run does on its 30 s timer.
func (w *b07World) start(ctx context.Context) {
	w.status.SyncOnce(ctx)
	w.syncer.SyncOnce(ctx)
	w.heatmap.SyncOnce(ctx)
	w.bounty.SyncOnce(ctx)
}

func (w *b07World) tick(ctx context.Context) {
	w.status.SyncOnce(ctx)
	w.syncer.SyncOnce(ctx)
	w.heatmap.sync(ctx, false)
	w.bounty.SyncOnce(ctx)
}

// writes counts Discord writes whose channel starts with prefix.
func (w *b07World) writes(prefix string) (sends, edits, deletes int) {
	w.api.mu.Lock()
	defer w.api.mu.Unlock()
	count := func(list []string) int {
		n := 0
		for _, key := range list {
			if strings.HasPrefix(key, prefix) {
				n++
			}
		}
		return n
	}
	return count(w.api.sends), count(w.api.edits), count(w.api.deletes)
}

// TestB07FleetListCallsOverASimulatedHour measures, it does not gate a design: how
// often the four consumers read the fleet in an hour, how many of those reads fall on
// the same instant, and how much Discord traffic comes out of them.
func TestB07FleetListCallsOverASimulatedHour(t *testing.T) {
	ctx := context.Background()
	w := newB07World(t)
	observe := func(online int) {
		for server := int64(1); server <= 5; server++ {
			w.status.Observe(server, killfeed.AdmSnapshot{State: killfeed.StatePolling, LastPoll: w.clock, LastLogChange: w.clock.Truncate(10 * time.Minute), OnlineCount: online + int(server)})
		}
	}
	observe(0)
	w.start(ctx)

	const ticks = int(time.Hour / RouteSyncInterval)
	for i := 1; i <= ticks; i++ {
		w.clock = w.clock.Add(RouteSyncInterval)
		observe(i / 20) // the player counts move every 10 minutes
		if i == 40 || i == 80 {
			w.lister.set(boardRow{server: 1, target: fmt.Sprintf("Target%d", i), amount: int64(100 * i)})
		}
		w.tick(ctx)
	}

	passes := ticks + 1
	for _, consumer := range []string{"status board", "route syncer", "heatmap board", "bounty board"} {
		if got := w.fleet.calls[consumer]; got != passes {
			t.Fatalf("%s read the fleet %d times in an hour, want one per pass (%d)", consumer, got, passes)
		}
	}
	shared := 0
	for _, n := range w.fleet.at {
		if n > 1 {
			shared += n - 1
		}
	}
	const channels = 3 // one per guild and board
	statusSends, statusEdits, statusDeletes := w.writes("status-")
	bountySends, bountyEdits, bountyDeletes := w.writes("bounty-")
	heatSends, heatEdits, heatDeletes := w.writes("heat-")
	linkSends, linkEdits, linkDeletes := w.writes("link-")
	statsSends, statsEdits, statsDeletes := w.writes("stats-")
	if statusSends != channels || bountySends != channels || heatSends != channels || linkSends != channels || statsSends != channels {
		t.Fatalf("messages posted: status %d, bounty %d, heatmap %d, link %d, stats %d, want %d each (one per channel, then edited in place)", statusSends, bountySends, heatSends, linkSends, statsSends, channels)
	}
	if n := statusDeletes + bountyDeletes + heatDeletes + linkDeletes + statsDeletes; n != 0 {
		t.Fatalf("%d messages deleted in an hour with no route change", n)
	}
	if linkEdits+statsEdits != 0 {
		t.Fatalf("static panels were edited %d times", linkEdits+statsEdits)
	}
	evaluations := passes * channels
	t.Logf("B07 simulated hour, 3 guilds / 5 servers, %d passes per consumer (start + every %s):", passes, RouteSyncInterval)
	t.Logf("B07 fleet reads: %d (status %d, route syncer %d, heatmap %d, bounty %d); %d fall on an instant another consumer already read at (what one shared read per pass would save)",
		w.fleet.total(), w.fleet.calls["status board"], w.fleet.calls["route syncer"], w.fleet.calls["heatmap board"], w.fleet.calls["bounty board"], shared)
	t.Logf("B07 status board: %d channel checks -> %d posts, %d edits, %d unchanged skips", evaluations, statusSends, statusEdits, evaluations-statusSends-statusEdits)
	t.Logf("B07 bounty board: %d channel checks -> %d posts, %d edits, %d unchanged skips", evaluations, bountySends, bountyEdits, evaluations-bountySends-bountyEdits)
	t.Logf("B07 heatmap board: %d channel checks -> %d posts, %d edits, %d not due or unchanged; %d aggregate queries", evaluations, heatSends, heatEdits, evaluations-heatSends-heatEdits, w.heatmaps.count())
	t.Logf("B07 route syncer: %d posts, %d edits, leaderboard refreshes %d (static panels are re-verified on wall-clock time, every %s; none fell inside this run)", linkSends+statsSends, linkEdits+statsEdits, w.leaderboard.refreshes, routePanelVerifyEvery)
	t.Logf("B07 route lookups through the resolver: %d", w.resolver.calls)
}

// TestB07FleetListFailureIsNeverAnEmptyFleet: with every board live, the fleet read
// fails (a database error, then a timeout). None of the four consumers deletes,
// moves, re-posts or edits anything, forgets a recorded message, refreshes the
// leaderboard or restores a legacy panel. When the read works again the same
// messages are still the only ones.
func TestB07FleetListFailureIsNeverAnEmptyFleet(t *testing.T) {
	ctx := context.Background()
	for _, failure := range []error{errors.New("connection refused"), context.DeadlineExceeded} {
		t.Run(failure.Error(), func(t *testing.T) {
			w := newB07World(t)
			w.lister.set(boardRow{server: 1, target: "Target", amount: 500})
			w.start(ctx)
			live := w.api.live()
			if len(live) != 15 {
				t.Fatalf("setup: %d live messages, want 15 (5 boards x 3 guilds): %v", len(live), live)
			}
			sends, edits, deletes := w.writes("")
			recorded := len(w.store.rows)
			refreshes := w.leaderboard.refreshes

			w.fleet.err = failure
			consumers := []struct {
				name string
				run  func()
			}{
				{"status board", func() { w.status.SyncOnce(ctx) }},
				{"route syncer", func() { w.syncer.SyncOnce(ctx) }},
				{"heatmap board", func() { w.heatmap.SyncOnce(ctx) }},
				{"bounty board", func() { w.bounty.SyncOnce(ctx) }},
			}
			for _, c := range consumers {
				before := w.fleet.calls[c.name]
				// Things did change meanwhile; none of it may be acted on blind.
				w.clock = w.clock.Add(time.Hour)
				w.lister.set()
				c.run()
				if w.fleet.calls[c.name] != before+1 {
					t.Fatalf("%s did not read the fleet", c.name)
				}
				s, e, d := w.writes("")
				if s != sends || e != edits || d != deletes {
					t.Fatalf("%s acted on a failed fleet read: posts %d->%d, edits %d->%d, deletes %d->%d", c.name, sends, s, edits, e, deletes, d)
				}
				if got := w.api.live(); strings.Join(got, ",") != strings.Join(live, ",") {
					t.Fatalf("%s: live messages changed after a failed fleet read:\n was %v\n now %v", c.name, live, got)
				}
				if len(w.store.rows) != recorded {
					t.Fatalf("%s: recorded messages %d -> %d after a failed fleet read", c.name, recorded, len(w.store.rows))
				}
			}
			if w.leaderboard.refreshes != refreshes || w.restored != 0 {
				t.Fatalf("after a failed fleet read: leaderboard refreshes %d -> %d, legacy restores %d", refreshes, w.leaderboard.refreshes, w.restored)
			}

			// The read works again: the same 15 messages, edited in place where due.
			w.fleet.err = nil
			w.tick(ctx)
			if got := w.api.live(); strings.Join(got, ",") != strings.Join(live, ",") {
				t.Fatalf("after recovery the live messages differ:\n was %v\n now %v", live, got)
			}
			if s, _, d := w.writes(""); s != sends || d != deletes {
				t.Fatalf("after recovery: posts %d->%d, deletes %d->%d", sends, s, deletes, d)
			}
		})
	}
}

// TestB07AGuildMissingFromTheFleetKeepsItsMessages: even a fleet read that succeeds
// with no guilds at all - which a failure must never be turned into - deletes
// nothing: the consumers only ever clean up inside a guild the list names.
func TestB07AGuildMissingFromTheFleetKeepsItsMessages(t *testing.T) {
	ctx := context.Background()
	w := newB07World(t)
	w.start(ctx)
	live := w.api.live()
	w.fleet.empty = true
	w.clock = w.clock.Add(time.Hour)
	w.start(ctx)
	if _, _, deletes := w.writes(""); deletes != 0 {
		t.Fatalf("%d messages deleted for guilds missing from the list", deletes)
	}
	if got := w.api.live(); strings.Join(got, ",") != strings.Join(live, ",") {
		t.Fatalf("live messages changed:\n was %v\n now %v", live, got)
	}
}
