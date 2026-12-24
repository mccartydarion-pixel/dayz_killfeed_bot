package app

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/nitrado"
	"github.com/yourname/dayz-killfeed/internal/routing"
)

// slowLive is a Nitrado live read that takes delay to answer (or until ctx ends) and records
// when it was called and how many reads ran at once.
type slowLive struct {
	delay    time.Duration
	live     nitrado.GameserverLive
	mu       sync.Mutex
	calledAt []time.Time
	shared   *liveGauge
}

type liveGauge struct {
	mu          sync.Mutex
	inFlight    int
	maxInFlight int
}

func (g *liveGauge) enter() {
	g.mu.Lock()
	g.inFlight++
	if g.inFlight > g.maxInFlight {
		g.maxInFlight = g.inFlight
	}
	g.mu.Unlock()
}

func (g *liveGauge) leave() {
	g.mu.Lock()
	g.inFlight--
	g.mu.Unlock()
}

func (s *slowLive) GameserverLive(ctx context.Context, _ string) (nitrado.GameserverLive, error) {
	s.mu.Lock()
	s.calledAt = append(s.calledAt, time.Now())
	s.mu.Unlock()
	s.shared.enter()
	defer s.shared.leave()
	select {
	case <-time.After(s.delay):
		return s.live, nil
	case <-ctx.Done():
		return nitrado.GameserverLive{}, ctx.Err()
	}
}

func (s *slowLive) firstCall() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.calledAt) == 0 {
		return time.Time{}
	}
	return s.calledAt[0]
}

// guildCounterWorld is n guilds besides the primary one, each with one server, an ONLINE_COUNTER
// route and its own Nitrado service; guild i's live read takes delays[i].
func guildCounterWorld(t *testing.T, delays []time.Duration) (*counterHarness, []*slowLive, *liveGauge) {
	t.Helper()
	h := newCounterHarness("")
	h.live.set(started(2), nil)
	gauge := &liveGauge{}
	routes := &guildRouteStore{channels: map[int64]string{}}
	guilds := []discord.GuildServers{{GuildRowID: 7, ServerIDs: []int64{42}}}
	lives := make([]*slowLive, len(delays))
	for i, d := range delays {
		guildRow, serverID, service := int64(100+i), int64(1000+i), 5000+i
		lives[i] = &slowLive{delay: d, shared: gauge, live: nitrado.GameserverLive{ServiceID: int64(service), Status: "started", Slots: 40, PlayerCurrent: intp(i), PlayerMax: 40}}
		svc := itoa(service)
		h.app.registerCounterSource(serverID, counterSource{serviceID: svc, live: lives[i], engine: killfeed.NewEngine(nil, svc, killfeed.NewADMParser())})
		routes.channels[guildRow] = "vc-" + svc
		guilds = append(guilds, discord.GuildServers{GuildRowID: guildRow, ServerIDs: []int64{serverID}})
	}
	h.app.ChannelRoutes = routing.NewResolver(routes, time.Minute)
	h.app.guildServers = func(context.Context) (int64, []int64, error) { return 7, []int64{42}, nil }
	h.app.allGuildServers = func(context.Context) ([]discord.GuildServers, error) { return guilds, nil }
	h.app.voiceNamer = h.channel
	return h, lives, gauge
}

func itoa(n int) string {
	const digits = "0123456789"
	if n == 0 {
		return "0"
	}
	out := ""
	for ; n > 0; n /= 10 {
		out = string(digits[n%10]) + out
	}
	return out
}

// TestGuildCounterSlowNeighbourDoesNotDelayOthers: one guild's slow Nitrado read must not hold
// back the next guilds' reads. Before the fix the loop read guild after guild, so every guild
// behind a slow one waited its whole delay (up to the 10 s live timeout each).
func TestGuildCounterSlowNeighbourDoesNotDelayOthers(t *testing.T) {
	const slow = 400 * time.Millisecond
	h, lives, gauge := guildCounterWorld(t, []time.Duration{slow, 0, 0, 0})
	start := time.Now()
	h.app.evaluateGuildCounters(context.Background())
	total := time.Since(start)

	for i := 1; i < len(lives); i++ {
		first := lives[i].firstCall()
		if first.IsZero() {
			t.Fatalf("guild %d was never read", i)
		}
		if waited := first.Sub(start); waited > slow/2 {
			t.Fatalf("guild %d waited %s behind the slow neighbour (its read takes %s)", i, waited, slow)
		}
	}
	if total > slow+slow/2 {
		t.Fatalf("the pass took %s; it must be bounded by the slowest read (%s), not their sum", total, slow)
	}
	if gauge.maxInFlight > guildCounterReadParallelism {
		t.Fatalf("%d live reads ran at once, above the bound of %d", gauge.maxInFlight, guildCounterReadParallelism)
	}
	// Every guild still got its own server's count.
	for i := range lives {
		if count, ok := h.app.knownPresenceCount(int64(1000 + i)); !ok || count != i {
			t.Fatalf("server %d: count %d known=%t, want %d", 1000+i, count, ok, i)
		}
	}
}

// TestGuildCounterReadsStayBounded: many guilds never mean many simultaneous provider reads,
// and each server's service is read exactly once per pass.
func TestGuildCounterReadsStayBounded(t *testing.T) {
	delays := make([]time.Duration, 12)
	for i := range delays {
		delays[i] = 30 * time.Millisecond
	}
	h, lives, gauge := guildCounterWorld(t, delays)
	h.app.evaluateGuildCounters(context.Background())
	if gauge.maxInFlight > guildCounterReadParallelism || gauge.maxInFlight < 2 {
		t.Fatalf("max simultaneous reads = %d, want between 2 and %d", gauge.maxInFlight, guildCounterReadParallelism)
	}
	for i, l := range lives {
		l.mu.Lock()
		n := len(l.calledAt)
		l.mu.Unlock()
		if n != 1 {
			t.Fatalf("guild %d: %d reads in one pass, want exactly 1", i, n)
		}
	}
}
