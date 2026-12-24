package discord

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// replayStats is a leaderboard reader whose all-time kills board follows the kills replayed into
// it, the way the real reader follows the kills table. The other boards stay empty.
type replayStats struct {
	mu      sync.Mutex
	kills   map[string]int
	fail    bool
	queries int
	started chan struct{} // closed by the first kills query
	once    sync.Once
}

func newReplayStats() *replayStats {
	return &replayStats{kills: map[string]int{}, started: make(chan struct{})}
}

func (r *replayStats) kill(name string) {
	r.mu.Lock()
	r.kills[name]++
	r.mu.Unlock()
}

func (r *replayStats) setFail(fail bool) {
	r.mu.Lock()
	r.fail = fail
	r.mu.Unlock()
}

func (r *replayStats) queryCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.queries
}

func (r *replayStats) total() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, k := range r.kills {
		n += k
	}
	return n
}

func (r *replayStats) TopByKills(_ context.Context, _ int64, limit int) ([]repository.LeaderboardEntry, error) {
	r.once.Do(func() { close(r.started) })
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queries++
	if r.fail {
		return nil, errors.New("db down")
	}
	rows := make([]repository.LeaderboardEntry, 0, len(r.kills))
	for name := range r.kills {
		rows = append(rows, repository.LeaderboardEntry{DisplayName: name, Value: strconv.Itoa(r.kills[name])})
	}
	sort.Slice(rows, func(i, j int) bool {
		if ki, kj := r.kills[rows[i].DisplayName], r.kills[rows[j].DisplayName]; ki != kj {
			return ki > kj
		}
		return rows[i].DisplayName < rows[j].DisplayName
	})
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (*replayStats) TopByBestStreak(context.Context, int64, int) ([]repository.LeaderboardEntry, error) {
	return nil, nil
}
func (*replayStats) TopByDeaths(context.Context, int64, int) ([]repository.LeaderboardEntry, error) {
	return nil, nil
}
func (*replayStats) TopLongestKill(context.Context, int64, int) ([]repository.LeaderboardEntry, error) {
	return nil, nil
}

// replayKiller is the killer of the i-th replayed kill. Over 100 kills: Bravo 60, Alpha 30, Charlie 10.
func replayKiller(i int) string {
	switch {
	case i%10 == 9:
		return "Charlie"
	case i%3 == 0:
		return "Alpha"
	default:
		return "Bravo"
	}
}

// perKillHook is what the kill pipeline did to the scheduler after each kill. While the scheduler
// still has the per-kill MarkDirty it is called here; once it is gone there is nothing to call.
// The type assertion keeps this file compiling on both sides of that removal.
func perKillHook(s *LeaderboardScheduler) (present bool) {
	if d, ok := any(s).(interface{ MarkDirty() }); ok {
		d.MarkDirty()
		return true
	}
	return false
}

var relativeStamp = regexp.MustCompile(`<t:\d+:R>`)

// replayHarness is a primary guild with a live legacy leaderboard message, a routed scheduler and
// the route syncer, all over the in-memory fakes.
type replayHarness struct {
	*routedFixture
	stats *replayStats
	sched *LeaderboardScheduler
	saved []string
	log   []string
	kills int
	hook  bool
}

func newReplayHarness(t *testing.T, hook bool) *replayHarness {
	t.Helper()
	h := &replayHarness{routedFixture: newRoutedFixture(t), stats: newReplayStats(), hook: hook}
	_ = h.setup.Save(GuildSetup{GuildID: "g1", LeaderboardsChannelID: "legacy-chan", LeaderboardMessageID: "legacy-msg"})
	h.api.seed("legacy-chan", "legacy-msg")
	panel := NewLeaderboardPanel(h.api, "legacy-chan", "legacy-msg", DefaultLeaderboardConfig())
	h.sched = NewLeaderboardScheduler(panel, h.stats, h.guild, DefaultLeaderboardConfig(), func(id string) {
		h.saved = append(h.saved, id)
		if gs, _ := h.setup.Get("g1"); gs != nil {
			gs.LeaderboardMessageID = id
			_ = h.setup.Save(*gs)
		}
	})
	h.sched.SetRouting(h.resolver, SingleGuild(func(context.Context) (int64, []int64, error) { return h.guild, h.servers, nil }), h.panels,
		NewLegacyLeaderboardRetirer(h.api, h.setup, "g1"))
	h.syncer.SetLeaderboard(h.sched)
	return h
}

// replay feeds the next n kills: the stats change, then the per-kill hook runs (when asked to).
func (h *replayHarness) replay(n int) {
	for i := 0; i < n; i++ {
		h.stats.kill(replayKiller(h.kills))
		h.kills++
		if h.hook {
			perKillHook(h.sched)
		}
	}
}

// board renders what a channel currently shows, with the refresh time masked.
func (h *replayHarness) board(channelID string) string {
	var b strings.Builder
	for _, e := range h.api.embedsIn(channelID) {
		fmt.Fprintf(&b, "    [%s] %s\n", e.Title, strings.ReplaceAll(relativeStamp.ReplaceAllString(e.Description, "<t:T:R>"), "\n", " / "))
		for _, f := range e.Fields {
			fmt.Fprintf(&b, "      %s = %s\n", strings.ReplaceAll(f.Name, "\n", " "), strings.ReplaceAll(f.Value, "\n", " "))
		}
	}
	return b.String()
}

// note records everything observable about the scheduler after one step.
func (h *replayHarness) note(step string, err error) {
	h.api.mu.Lock()
	sends := append([]string(nil), h.api.sends...)
	edits := append([]string(nil), h.api.edits...)
	deletes := append([]string(nil), h.api.deletes...)
	multi := h.api.multiCalls
	h.api.mu.Unlock()
	errText := "<nil>"
	if err != nil {
		errText = err.Error()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n  kills replayed=%d err=%s failed=%v\n", step, h.kills, errText, h.sched.RefreshFailed(h.guild))
	fmt.Fprintf(&b, "  stats queries=%d multi-embed calls=%d\n  sends=%v\n  edits=%v\n  deletes=%v\n  saved ids=%v\n  live=%v\n",
		h.stats.queryCount(), multi, sends, edits, deletes, h.saved, h.api.live())
	for _, ch := range []string{"legacy-chan", "chan-old", "chan-new"} {
		if board := h.board(ch); board != "" {
			fmt.Fprintf(&b, "  board in %s:\n%s", ch, board)
		}
	}
	h.log = append(h.log, b.String())
}

// activity is the Discord and database work done so far.
func (h *replayHarness) activity() string {
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	return fmt.Sprintf("sends=%d edits=%d deletes=%d multi=%d queries=%d", len(h.api.sends), len(h.api.edits), len(h.api.deletes), h.api.multiCalls, h.stats.queryCount())
}

// replayScenario replays 100 kills around every way the scheduler refreshes and returns the
// transcript of what it did.
func replayScenario(t *testing.T, hook bool) (transcript string, h *replayHarness) {
	t.Helper()
	h = newReplayHarness(t, hook)
	ctx := context.Background()
	// The manual path: exactly the closure app_run.go hands to AdminService.SetLeaderboardRefresh.
	manual := func(c context.Context) error { return h.sched.RefreshOnce(c) }
	quiet := func(step string, n int) {
		t.Helper()
		before := h.activity()
		h.replay(n)
		if after := h.activity(); after != before {
			t.Fatalf("%s: a kill must never refresh the board directly: %s -> %s", step, before, after)
		}
	}

	// 1. Startup: Run refreshes once at once, then waits for its 3-hour ticker. RefreshFailed takes
	// the refresh lock, so it returns only after that first refresh has finished.
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { h.sched.Run(runCtx); close(done) }()
	<-h.stats.started
	_ = h.sched.RefreshFailed(h.guild)
	stop()
	<-done
	h.note("1. startup refresh from Run (legacy channel, no kills yet)", nil)

	// 2. Kills, then the scheduled refresh (the ticker calls RefreshOnce).
	quiet("2", 20)
	h.note("2. scheduled refresh after 20 kills (legacy message edited in place)", h.sched.RefreshOnce(ctx))

	// 3. Discord rejects the legacy edit; the next refresh recovers.
	quiet("3a", 10)
	h.api.mu.Lock()
	h.api.editErr["legacy-chan/legacy-msg"] = errors.New("discord 500")
	h.api.mu.Unlock()
	h.note("3a. scheduled refresh while Discord rejects the edit", h.sched.RefreshOnce(ctx))
	quiet("3b", 5)
	h.api.mu.Lock()
	delete(h.api.editErr, "legacy-chan/legacy-msg")
	h.api.mu.Unlock()
	h.note("3b. scheduled refresh after Discord recovers", h.sched.RefreshOnce(ctx))

	// 4. A route is configured and an admin refreshes by hand: the route wins, legacy is retired.
	h.resolver.set(h.guild, 1, routeKeyAutoLeaderboard, "chan-old")
	h.note("4. manual refresh after a route was added", manual(ctx))
	h.syncer.SyncOnce(ctx) // first observation only records the routes
	h.note("4b. route syncer first pass (records the route, no refresh)", nil)

	// 5. Kills, then the route moves: the syncer refreshes without waiting for the timer.
	quiet("5", 25)
	h.resolver.set(h.guild, 1, routeKeyAutoLeaderboard, "chan-new")
	h.syncer.SyncOnce(ctx)
	h.note("5. route change refresh by the syncer after 25 more kills", nil)
	h.syncer.SyncOnce(ctx)
	h.note("5b. syncer pass with an unchanged route (no refresh)", nil)

	// 6. The database fails during a manual refresh: the last good board stays.
	quiet("6", 20)
	h.stats.setFail(true)
	h.note("6. manual refresh while the stats query fails", manual(ctx))

	// 7. The database recovers: the scheduled refresh shows every kill.
	quiet("7", 20)
	h.stats.setFail(false)
	h.note("7. scheduled refresh after the database recovers (100 kills)", h.sched.RefreshOnce(ctx))

	// 8. A scheduled refresh with no new kill still edits the routed board (its refresh time).
	h.note("8. scheduled refresh with no new kills", h.sched.RefreshOnce(ctx))

	return strings.Join(h.log, "\n"), h
}

// TestLeaderboardSchedulerReplay100Kills pins what the leaderboard scheduler does around 100
// replayed kills (B04): the startup refresh, scheduled refreshes, a manual refresh, a route change,
// a Discord failure and a database failure with their recoveries, and the final board. The same
// scenario runs with and without the per-kill hook and must produce the same transcript: the hook
// changes nothing that can be observed.
func TestLeaderboardSchedulerReplay100Kills(t *testing.T) {
	with, h := replayScenario(t, true)
	without, _ := replayScenario(t, false)
	t.Logf("scheduler has a per-kill MarkDirty: %v", perKillHook(h.sched))
	t.Logf("transcript:\n%s", with)
	if with != without {
		t.Fatalf("the per-kill hook changed the scheduler's behaviour:\n--- with hook\n%s\n--- without hook\n%s", with, without)
	}

	if h.kills != 100 || h.stats.total() != 100 {
		t.Fatalf("expected 100 replayed kills, got %d (stats %d)", h.kills, h.stats.total())
	}
	// Nine refreshes ran: startup, 2, 3a, 3b, 4, 5, 6, 7 and 8, one kills query each.
	if got := h.stats.queryCount(); got != 9 {
		t.Fatalf("expected 9 refreshes (one kills query each), got %d", got)
	}
	// Sends: the routed board in chan-old, then in chan-new. Everything else is an edit.
	h.api.mu.Lock()
	sends, edits := strings.Join(h.api.sends, ","), strings.Join(h.api.edits, ",")
	h.api.mu.Unlock()
	if sends != "chan-old/m1,chan-new/m2" {
		t.Fatalf("sends = %s", sends)
	}
	if edits != "legacy-chan/legacy-msg,legacy-chan/legacy-msg,legacy-chan/legacy-msg,chan-new/m2,chan-new/m2" {
		t.Fatalf("edits = %s", edits)
	}
	if live := strings.Join(h.api.live(), ","); live != "chan-new/m2" {
		t.Fatalf("exactly one live board expected, live = %s", live)
	}
	if h.sched.RefreshFailed(h.guild) {
		t.Fatal("the last refresh succeeded, RefreshFailed must be false")
	}
	// The final board: all 100 kills, in order.
	embeds := h.api.embedsIn("chan-new")
	if len(embeds) < 2 || embeds[1].Title != AutoBoardKillsTitle {
		t.Fatalf("kills board missing: %d embeds", len(embeds))
	}
	var cells []string
	for _, f := range embeds[1].Fields {
		cells = append(cells, f.Name+" "+f.Value)
	}
	final := strings.Join(cells, " | ")
	bravo, alpha, charlie := strings.Index(final, "Bravo"), strings.Index(final, "Alpha"), strings.Index(final, "Charlie")
	if len(cells) != 3 || bravo < 0 || !(bravo < alpha && alpha < charlie) ||
		!strings.Contains(cells[0], "60") || !strings.Contains(cells[1], "30") || !strings.Contains(cells[2], "10") {
		t.Fatalf("final kills board = %s, want Bravo 60, Alpha 30, Charlie 10", final)
	}
}

// TestLeaderboardSchedulerKillsDuringRefresh replays 100 kills while refreshes and RefreshFailed
// reads run on other goroutines (for the race detector), then checks the board converges.
func TestLeaderboardSchedulerKillsDuringRefresh(t *testing.T) {
	h := newReplayHarness(t, true)
	ctx := context.Background()
	h.resolver.set(h.guild, 1, routeKeyAutoLeaderboard, "chan-new")
	if err := h.sched.RefreshOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); h.replay(100) }()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			if err := h.sched.RefreshOnce(ctx); err != nil {
				t.Errorf("refresh %d: %v", i, err)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			_ = h.sched.RefreshFailed(h.guild)
		}
	}()
	wg.Wait()
	if err := h.sched.RefreshOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if h.api.sendCount() != 1 || h.api.liveIn("chan-new") != 1 {
		t.Fatalf("one persistent board expected, sends=%d live=%v", h.api.sendCount(), h.api.live())
	}
	board := h.board("chan-new")
	for _, want := range []string{"Bravo", "60", "Alpha", "30", "Charlie", "10"} {
		if !strings.Contains(board, want) {
			t.Fatalf("final board misses %q:\n%s", want, board)
		}
	}
}
