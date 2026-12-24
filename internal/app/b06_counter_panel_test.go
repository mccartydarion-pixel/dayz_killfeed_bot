package app

// Audit B06: one slow server against healthy counters, and cold server-panel reads.
//
// Provider reads here are held open on channels and released by the test. The only
// timers are failure detectors.

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/leader"
	"github.com/yourname/dayz-killfeed/internal/nitrado"
	"github.com/yourname/dayz-killfeed/internal/routing"
)

// b06Gauge counts provider reads in flight across every fake service.
type b06Gauge struct {
	mu       sync.Mutex
	inFlight int
	max      int
	total    int
}

func (g *b06Gauge) enter() {
	g.mu.Lock()
	g.inFlight++
	g.total++
	if g.inFlight > g.max {
		g.max = g.inFlight
	}
	g.mu.Unlock()
}

func (g *b06Gauge) leave() {
	g.mu.Lock()
	g.inFlight--
	g.mu.Unlock()
}

func (g *b06Gauge) snapshot() (max, total int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.max, g.total
}

// b06Live is one Nitrado service's live read. With a gate it stays open until the
// test closes the gate or the read's context ends.
type b06Live struct {
	live    nitrado.GameserverLive
	err     error
	gate    chan struct{}
	entered chan struct{}
	gauge   *b06Gauge
	calls   atomic.Int32
	mu      sync.Mutex
	budgets []time.Duration // time left on each read's context; -1 when it had no deadline
}

func (l *b06Live) GameserverLive(ctx context.Context, _ string) (nitrado.GameserverLive, error) {
	l.calls.Add(1)
	budget := time.Duration(-1)
	if deadline, ok := ctx.Deadline(); ok {
		budget = time.Until(deadline)
	}
	l.mu.Lock()
	l.budgets = append(l.budgets, budget)
	l.mu.Unlock()
	if l.gauge != nil {
		l.gauge.enter()
		defer l.gauge.leave()
	}
	if l.gate != nil {
		l.entered <- struct{}{}
		select {
		case <-l.gate:
		case <-ctx.Done():
			return nitrado.GameserverLive{}, ctx.Err()
		}
	}
	return l.live, l.err
}

func (l *b06Live) budget() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.budgets) == 0 {
		return 0
	}
	return l.budgets[0]
}

func b06Gated(live nitrado.GameserverLive, gauge *b06Gauge) *b06Live {
	return &b06Live{live: live, gate: make(chan struct{}), entered: make(chan struct{}, 4), gauge: gauge}
}

// b06Voice records every rename per voice channel.
type b06Voice struct {
	mu      sync.Mutex
	names   map[string]string
	renames map[string][]string
}

func newB06Voice() *b06Voice {
	return &b06Voice{names: map[string]string{}, renames: map[string][]string{}}
}

func (v *b06Voice) ChannelEdit(id string, data *discordgo.ChannelEdit) (*discordgo.Channel, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.names[id] = data.Name
	v.renames[id] = append(v.renames[id], data.Name)
	return &discordgo.Channel{ID: id, Name: data.Name}, nil
}

func (v *b06Voice) Channel(id string) (*discordgo.Channel, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return &discordgo.Channel{ID: id, Name: v.names[id], Type: discordgo.ChannelTypeGuildVoice}, nil
}

func (v *b06Voice) renamed(id string) []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.renames[id]...)
}

func (v *b06Voice) total() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	n := 0
	for _, r := range v.renames {
		n += len(r)
	}
	return n
}

// b06World is the primary guild (row 7, server 42) plus one guild per entry of lives:
// guild row 100+i, server 1000+i, Nitrado service 5000+i, voice channel "vc-<service>".
type b06World struct {
	app     *App
	primary *b06Live
	lives   []*b06Live
	voice   *b06Voice
	gauge   *b06Gauge
}

func b06Service(i int) int64 { return int64(5000 + i) }
func b06Server(i int) int64  { return int64(1000 + i) }
func b06Channel(i int) string {
	return "vc-" + itoa(5000+i)
}

func b06Started(service int64, players int) nitrado.GameserverLive {
	return nitrado.GameserverLive{ServiceID: service, Status: "started", Slots: 40, PlayerCurrent: intp(players), PlayerMax: 40}
}

func newB06World(lives []*b06Live, gauge *b06Gauge) *b06World {
	a := &App{}
	a.publicCounterServerID = 42
	primary := &b06Live{live: nitrado.GameserverLive{ServiceID: 19806451, Status: "started", Slots: 18, PlayerCurrent: intp(2), PlayerMax: 18}, gauge: gauge}
	a.registerCounterSource(42, counterSource{serviceID: "19806451", live: primary, engine: killfeed.NewEngine(nil, "19806451", killfeed.NewADMParser())})
	voice := newB06Voice()
	routes := &guildRouteStore{channels: map[int64]string{}}
	guilds := []discord.GuildServers{{GuildRowID: 7, ServerIDs: []int64{42}}}
	for i, l := range lives {
		l.gauge = gauge
		svc := itoa(5000 + i)
		a.registerCounterSource(b06Server(i), counterSource{serviceID: svc, live: l, engine: killfeed.NewEngine(nil, svc, killfeed.NewADMParser())})
		routes.channels[int64(100+i)] = b06Channel(i)
		guilds = append(guilds, discord.GuildServers{GuildRowID: int64(100 + i), ServerIDs: []int64{b06Server(i)}})
	}
	a.ChannelRoutes = routing.NewResolver(routes, time.Minute)
	a.guildServers = func(context.Context) (int64, []int64, error) { return 7, []int64{42}, nil }
	a.allGuildServers = func(context.Context) ([]discord.GuildServers, error) { return guilds, nil }
	a.voiceNamer = voice
	return &b06World{app: a, primary: primary, lives: lives, voice: voice, gauge: gauge}
}

func b06Within(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
}

func b06Go(fn func()) <-chan struct{} {
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	return done
}

// b06Drained fails when goroutines started since base have not ended. It yields
// instead of sleeping: the goroutines it waits for have nothing left to wait on.
func b06Drained(t *testing.T, base int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for runtime.NumGoroutine() > base {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			t.Fatalf("%d goroutines running, %d before the test:\n%s", runtime.NumGoroutine(), base, buf[:runtime.Stack(buf, true)])
		}
		runtime.Gosched()
	}
}

// TestB06StalledGuildReadLeavesHealthyGuildsCurrent: one guild's Nitrado read stalls.
// The healthy guilds' counts are read and recorded while it is still stalled, no more
// than guildCounterReadParallelism reads run at once, each service is read once, and
// every guild's own channel gets its own count when the pass ends.
func TestB06StalledGuildReadLeavesHealthyGuildsCurrent(t *testing.T) {
	const healthy = 6
	base := runtime.NumGoroutine()
	gauge := &b06Gauge{}
	stalled := b06Gated(b06Started(b06Service(0), 30), nil)
	lives := []*b06Live{stalled}
	for i := 1; i <= healthy; i++ {
		lives = append(lives, &b06Live{live: b06Started(b06Service(i), i)})
	}
	// The last guild's read is held too. It is started only once a healthy read before
	// it has completely finished (the bound), so when it has begun, healthy counts have
	// been recorded while the stalled read is still open.
	probeIndex := healthy + 1
	probe := b06Gated(b06Started(b06Service(probeIndex), 9), nil)
	lives = append(lives, probe)
	w := newB06World(lives, gauge)

	pass := b06Go(func() { w.app.evaluateGuildCounters(context.Background()) })
	b06Within(t, "the stalled read starting", stalled.entered)
	b06Within(t, "the last guild's read starting", probe.entered)

	known := 0
	for i := 1; i <= healthy; i++ {
		if count, ok := w.app.knownPresenceCount(b06Server(i)); ok {
			if count != i {
				t.Fatalf("server %d shows %d, want its own count %d", b06Server(i), count, i)
			}
			known++
		}
	}
	// With the stalled read holding one of the 4 slots, the probe is the 7th read to
	// start behind 6 healthy ones on 3 slots: at least 4 of them have finished.
	if min := healthy - (guildCounterReadParallelism - 1) + 1; known < min {
		t.Fatalf("%d healthy counts recorded while a neighbour's read is stalled, want at least %d of %d", known, min, healthy)
	}
	if _, ok := w.app.knownPresenceCount(b06Server(0)); ok {
		t.Fatal("the stalled server has a count before its read returned")
	}
	// Renames go out together when the pass's reads have all finished (the pass waits
	// for the slowest read, bounded by onlineCounterLiveTimeout).
	if n := w.voice.total(); n != 0 {
		t.Fatalf("%d renames before the pass's reads finished", n)
	}
	select {
	case <-pass:
		t.Fatal("the pass ended with reads still open")
	default:
	}
	t.Logf("B06: with one read stalled, %d of %d healthy guild counts were already recorded; renames so far %d (they follow the slowest read of the pass, at most %s)",
		known, healthy, w.voice.total(), onlineCounterLiveTimeout)

	close(probe.gate)
	close(stalled.gate)
	b06Within(t, "the pass finishing", pass)

	want := map[int]int{0: 30, probeIndex: 9}
	for i := 1; i <= healthy; i++ {
		want[i] = i
	}
	for i, players := range want {
		if count, ok := w.app.knownPresenceCount(b06Server(i)); !ok || count != players {
			t.Fatalf("server %d: count %d known=%t, want %d", b06Server(i), count, ok, players)
		}
		if n := lives[i].calls.Load(); n != 1 {
			t.Fatalf("service %d read %d times in one pass, want 1", b06Service(i), n)
		}
		name := discord.CounterReading{Count: players, Slots: 40, Known: true}.Name()
		if got := w.voice.renamed(b06Channel(i)); len(got) != 1 || got[0] != name {
			t.Fatalf("guild %d channel renames = %q, want exactly %q", i, got, name)
		}
		if budget := lives[i].budget(); budget <= 0 || budget > onlineCounterLiveTimeout {
			t.Fatalf("guild %d read ran with %s left on its context, want a bound of at most %s", i, budget, onlineCounterLiveTimeout)
		}
	}
	max, total := gauge.snapshot()
	if max > guildCounterReadParallelism || total != len(lives) {
		t.Fatalf("provider reads: %d at once (bound %d), %d in all (want %d)", max, guildCounterReadParallelism, total, len(lives))
	}
	t.Logf("B06: %d guilds, %d provider reads in the pass, at most %d at once (bound %d)", len(lives), total, max, guildCounterReadParallelism)
	b06Drained(t, base)
}

// TestB06StalledPrimaryReadComesBeforeTheGuildReads characterizes what is left of the
// audit's finding: within one evaluation the primary guild's read runs first, on the
// loop's goroutine, so the other guilds' reads start when it returns - at the latest
// after onlineCounterLiveTimeout. A provider failure there is never shown as a count.
func TestB06StalledPrimaryReadComesBeforeTheGuildReads(t *testing.T) {
	base := runtime.NumGoroutine()
	gauge := &b06Gauge{}
	healthy := &b06Live{live: b06Started(b06Service(0), 4)}
	w := newB06World([]*b06Live{healthy}, gauge)
	w.primary.gate, w.primary.entered = make(chan struct{}), make(chan struct{}, 4)
	w.primary.err = context.DeadlineExceeded // what the stalled read ends with

	evaluation := b06Go(func() { // the body of runOnlineCounter's evaluate
		w.app.evaluateOnlineCounter(context.Background(), nil)
		w.app.evaluateGuildCounters(context.Background())
	})
	b06Within(t, "the primary read starting", w.primary.entered)
	if n := healthy.calls.Load(); n != 0 {
		t.Fatalf("the healthy guild was read %d times while the primary read was still open", n)
	}
	if budget := w.primary.budget(); budget <= 0 || budget > onlineCounterLiveTimeout {
		t.Fatalf("primary read context has %s left, want at most %s", budget, onlineCounterLiveTimeout)
	}
	close(w.primary.gate)
	b06Within(t, "the evaluation finishing", evaluation)

	if count, ok := w.app.knownPresenceCount(b06Server(0)); !ok || count != 4 {
		t.Fatalf("healthy guild: count %d known=%t, want 4", count, ok)
	}
	if st := w.app.OnlineCounterStatus(); st.Reading.Known || !st.Held || st.NitradoError == "" {
		t.Fatalf("primary after a failed read: %+v, want unknown and held (never a 0)", st)
	}
	t.Logf("B06: a stalled primary read delays the other guilds' reads of that evaluation by its own duration, bounded at %s; evaluations run every %s", onlineCounterLiveTimeout, onlineCounterPollInterval)
	b06Drained(t, base)
}

// TestB06WrongServiceReplyIsNeverAppliedToAnotherServer: guild A's read comes back
// naming guild B's service (with B's player count). Nothing of it is applied to A -
// no count, no capacity, no rename - and B keeps its own.
func TestB06WrongServiceReplyIsNeverAppliedToAnotherServer(t *testing.T) {
	crossed := &b06Live{live: nitrado.GameserverLive{ServiceID: b06Service(1), Status: "started", Slots: 64, PlayerCurrent: intp(31), PlayerMax: 64}}
	own := &b06Live{live: b06Started(b06Service(1), 5)}
	w := newB06World([]*b06Live{crossed, own}, &b06Gauge{})
	w.app.evaluateGuildCounters(context.Background())

	a, ok := w.app.onlineCounterStatusFor(b06Server(0))
	if !ok || !a.NitradoWrongService || a.Reading.Known || a.Reading.Slots != 0 || a.NitradoCount != nil || a.NitradoStatus != "" {
		t.Fatalf("server A took something from another service's reply: %+v", a)
	}
	if got := w.voice.renamed(b06Channel(0)); len(got) != 0 {
		t.Fatalf("guild A's channel was renamed from another service's reply: %q", got)
	}
	b, _ := w.app.onlineCounterStatusFor(b06Server(1))
	if !b.Reading.Known || b.Reading.Count != 5 || b.Reading.Slots != 40 || b.NitradoWrongService {
		t.Fatalf("server B: %+v", b)
	}
	if got := w.voice.renamed(b06Channel(1)); len(got) != 1 || got[0] != (discord.CounterReading{Count: 5, Slots: 40, Known: true}).Name() {
		t.Fatalf("guild B's channel renames = %q", got)
	}
}

// TestB06CounterLoopNeverOverlapsAndStopsClean: the loop runs one evaluation at a
// time, so a server never has two reads in flight and an older read can never land
// after a newer one. Pokes that arrive during a stalled read start nothing. When the
// loop's context ends, the open read ends with it and no goroutine is left.
func TestB06CounterLoopNeverOverlapsAndStopsClean(t *testing.T) {
	base := runtime.NumGoroutine()
	gauge := &b06Gauge{}
	guild := b06Gated(b06Started(b06Service(0), 3), nil)
	w := newB06World([]*b06Live{guild}, gauge)
	w.primary.gate, w.primary.entered = make(chan struct{}), make(chan struct{}, 4)

	ctx, cancel := context.WithCancel(context.Background())
	loop := b06Go(func() { w.app.runOnlineCounter(ctx, nil) })
	b06Within(t, "the first read starting", w.primary.entered)
	for i := 0; i < 50; i++ {
		w.app.pokeOnlineCounter() // what the ADM pipeline does on a presence change
	}
	if n := w.primary.calls.Load(); n != 1 {
		t.Fatalf("%d reads of the primary service during one stalled read, want 1", n)
	}
	if n := guild.calls.Load(); n != 0 {
		t.Fatalf("the guild pass began (%d reads) before the primary read returned", n)
	}
	cancel()
	b06Within(t, "the loop stopping", loop)
	if max, _ := gauge.snapshot(); max != 1 {
		t.Fatalf("%d reads in flight at once, want 1", max)
	}
	if st := w.app.OnlineCounterStatus(); st.Reading.Known {
		t.Fatalf("a cancelled read produced a count: %+v", st)
	}
	if n := w.voice.total(); n != 0 {
		t.Fatalf("%d renames from a cancelled evaluation", n)
	}
	b06Drained(t, base)
}

// TestB06PresencePokeMakesNoProviderCall: the only thing the ADM pipeline does to the
// counter is poke its loop. The poke returns at once and reads nothing, even with no
// loop running to take it.
func TestB06PresencePokeMakesNoProviderCall(t *testing.T) {
	gauge := &b06Gauge{}
	guild := b06Gated(b06Started(b06Service(0), 3), nil)
	w := newB06World([]*b06Live{guild}, gauge)
	w.primary.gate, w.primary.entered = make(chan struct{}), make(chan struct{}, 4)
	b06Within(t, "1000 pokes returning", b06Go(func() {
		for i := 0; i < 1000; i++ {
			w.app.pokeOnlineCounter()
			_ = w.app.counterServes(42)
		}
	}))
	if _, total := gauge.snapshot(); total != 0 {
		t.Fatalf("%d provider reads were made by pokes", total)
	}
}

// TestB06StandbyProcessReadsButNeverRenames pins the voice-channel update policy the
// bounded reads must leave alone: every process keeps its own reading, only the
// leader renames.
func TestB06StandbyProcessReadsButNeverRenames(t *testing.T) {
	w := newB06World([]*b06Live{{live: b06Started(b06Service(0), 6)}}, &b06Gauge{})
	// An elector that has not won the lock: this process is a standby.
	w.app.Leader = leader.New(nil, leader.Options{})
	if w.app.isSingletonLeader() {
		t.Fatal("test setup: the process must be a standby")
	}
	w.app.evaluateGuildCounters(context.Background())
	if count, ok := w.app.knownPresenceCount(b06Server(0)); !ok || count != 6 {
		t.Fatalf("standby reading: %d known=%t, want 6", count, ok)
	}
	if n := w.voice.total(); n != 0 {
		t.Fatalf("a standby process renamed a channel %d times", n)
	}
}

// --- server panel -----------------------------------------------------------------

// TestB06PanelColdReadsAreSharedPerInstallationOnly: simultaneous cold reads of two
// installations cost one provider read each, and no caller gets the other
// installation's answer.
func TestB06PanelColdReadsAreSharedPerInstallationOnly(t *testing.T) {
	base := runtime.NumGoroutine()
	b, _ := panelStatusBackend()
	reads := map[int64]*gatedRead{7: newGatedRead("started"), 8: newGatedRead("stopped")}
	const callers = 20
	type result struct {
		installation int64
		status       discord.PanelStatus
		err          error
	}
	results := make(chan result, 2*callers)
	// One caller per installation first, so the read is provably in progress when the
	// others arrive.
	for id, g := range reads {
		go func(id int64, g *gatedRead) {
			st, err := b.sharedStatus(context.Background(), id, false, g.read)
			results <- result{id, st, err}
		}(id, g)
		<-g.started
	}
	for i := 1; i < callers; i++ {
		for id, g := range reads {
			go func(id int64, g *gatedRead, fresh bool) {
				st, err := b.sharedStatus(context.Background(), id, fresh, g.read)
				results <- result{id, st, err}
			}(id, g, i%2 == 0)
		}
	}
	close(reads[7].release)
	close(reads[8].release)
	want := map[int64]string{7: "started", 8: "stopped"}
	for i := 0; i < 2*callers; i++ {
		select {
		case r := <-results:
			if r.err != nil || r.status.State != want[r.installation] {
				t.Fatalf("installation %d caller got %+v %v, want %q", r.installation, r.status, r.err, want[r.installation])
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a caller never got its answer")
		}
	}
	for id, g := range reads {
		if n := g.calls.Load(); n != 1 {
			t.Fatalf("installation %d: %d provider reads for %d simultaneous callers, want 1", id, n, callers)
		}
	}
	t.Logf("B06: %d simultaneous cold panel callers on 2 installations -> %d provider reads", 2*callers, reads[7].calls.Load()+reads[8].calls.Load())
	b06Drained(t, base)
}

// TestB06PanelLateOlderReadNeverReplacesANewerOne: a read that began before a control
// action finishes after a newer read has started. It must not remove the newer read,
// must not be stored, and later callers join the newer read instead of starting a
// third.
func TestB06PanelLateOlderReadNeverReplacesANewerOne(t *testing.T) {
	base := runtime.NumGoroutine()
	b, _ := panelStatusBackend()
	older, newer := newGatedRead("started"), newGatedRead("stopped")
	olderDone := make(chan discord.PanelStatus, 1)
	go func() {
		st, _ := b.sharedStatus(context.Background(), 7, false, older.read)
		olderDone <- st
	}()
	<-older.started
	b.invalidateStatus(7) // a stop was sent

	newerDone := make(chan discord.PanelStatus, 2)
	go func() {
		st, _ := b.sharedStatus(context.Background(), 7, false, newer.read)
		newerDone <- st
	}()
	<-newer.started

	close(older.release) // the older answer arrives while the newer read is open
	if st := <-olderDone; st.State != "started" {
		t.Fatalf("the earlier caller's own answer: %+v", st)
	}
	b.mu.Lock()
	_, cached := b.statuses[7]
	flight := b.flights[7]
	b.mu.Unlock()
	if cached {
		t.Fatal("the older read was stored although a newer read had replaced it")
	}
	if flight == nil {
		t.Fatal("the older read removed the newer read in progress")
	}
	go func() { // a later caller joins the newer read
		st, _ := b.sharedStatus(context.Background(), 7, true, newer.read)
		newerDone <- st
	}()
	close(newer.release)
	for i := 0; i < 2; i++ {
		if st := <-newerDone; st.State != "stopped" {
			t.Fatalf("caller %d got %+v, want the newer answer", i, st)
		}
	}
	if st, err := b.sharedStatus(context.Background(), 7, false, older.read); err != nil || st.State != "stopped" {
		t.Fatalf("stored status = %+v %v, want the newer answer", st, err)
	}
	if o, n := older.calls.Load(), newer.calls.Load(); o != 1 || n != 1 {
		t.Fatalf("provider reads: older %d, newer %d, want 1 and 1", o, n)
	}
	b06Drained(t, base)
}

// TestB06PanelReadIsBoundedAndLeavesNoGoroutine: the shared read is not cancelled by
// the caller that started it, carries its own deadline of panelStatusReadTimeout, and
// when it ends - by answering, failing or panicking - its goroutine is gone and a
// failure is not stored.
func TestB06PanelReadIsBoundedAndLeavesNoGoroutine(t *testing.T) {
	base := runtime.NumGoroutine()
	b, _ := panelStatusBackend()

	// The caller gives up; the read keeps its own bounded context.
	budget := make(chan time.Duration, 1)
	cancelled := make(chan bool, 1)
	entered, release := make(chan struct{}), make(chan struct{})
	caller, giveUp := context.WithCancel(context.Background())
	gone := b06Go(func() {
		_, err := b.sharedStatus(caller, 7, false, func(ctx context.Context, now time.Time) (discord.PanelStatus, error) {
			deadline, _ := ctx.Deadline()
			budget <- time.Until(deadline)
			close(entered)
			<-release
			cancelled <- ctx.Err() != nil
			return discord.PanelStatus{State: "started", ReadAt: now}, nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the caller who gave up: %v", err)
		}
	})
	<-entered
	giveUp()
	b06Within(t, "the cancelled caller returning", gone)
	if got := <-budget; got <= 0 || got > panelStatusReadTimeout {
		t.Fatalf("shared read context has %s left, want at most %s", got, panelStatusReadTimeout)
	}
	close(release)
	if <-cancelled {
		t.Fatal("the shared read was cancelled by the caller that started it")
	}
	b06Drained(t, base)
	// Its answer was stored for the next caller: no second read.
	again := newGatedRead("stopped")
	if st, err := b.sharedStatus(context.Background(), 7, false, again.read); err != nil || st.State != "started" || again.calls.Load() != 0 {
		t.Fatalf("after the abandoned read: %+v %v, reads %d", st, err, again.calls.Load())
	}

	// A read that panics answers its callers with the provider error and stores nothing.
	panics := 0
	boom := func(context.Context, time.Time) (discord.PanelStatus, error) {
		panics++
		panic("provider client blew up")
	}
	for i := 0; i < 2; i++ {
		if _, err := b.sharedStatus(context.Background(), 9, false, boom); !errors.Is(err, discord.ErrPanelNitrado) {
			t.Fatalf("a panicking read: %v", err)
		}
	}
	if panics != 2 {
		t.Fatalf("%d reads, want 2: a failed read must not be stored", panics)
	}
	b.mu.Lock()
	left := len(b.flights)
	b.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d reads still registered", left)
	}
	b06Drained(t, base)
}

// TestB06PanelStatusChecksTheCallerBeforeTheSharedRead: PanelStatus resolves the
// caller's own Discord server before it looks at the shared read. With a read for the
// installation already in progress, a caller whose check fails gets its own error at
// once and never that read's answer. (Here the check fails because no repository is
// attached; TestServerPanelSharedReadIsNotAWayAroundTheCallersGuild runs the same
// order against PostgreSQL with a real foreign guild.)
func TestB06PanelStatusChecksTheCallerBeforeTheSharedRead(t *testing.T) {
	base := runtime.NumGoroutine()
	b, _ := panelStatusBackend()
	inFlight := newGatedRead("started")
	first := make(chan discord.PanelStatus, 1)
	go func() {
		st, _ := b.sharedStatus(context.Background(), 7, false, inFlight.read)
		first <- st
	}()
	<-inFlight.started

	refused := make(chan error, 1)
	go func() {
		st, err := b.PanelStatus(context.Background(), "another-discord-server", 7, true)
		if st.State != "" || st.Players != nil {
			t.Errorf("a refused caller received a status: %+v", st)
		}
		refused <- err
	}()
	select {
	case err := <-refused:
		if err == nil {
			t.Fatal("a caller that failed its own check was served from another caller's read")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the refused caller waited on the shared read")
	}
	close(inFlight.release)
	if st := <-first; st.State != "started" {
		t.Fatalf("the authorized caller lost its answer: %+v", st)
	}
	if n := inFlight.calls.Load(); n != 1 {
		t.Fatalf("provider reads = %d, want 1", n)
	}
	b06Drained(t, base)
}
