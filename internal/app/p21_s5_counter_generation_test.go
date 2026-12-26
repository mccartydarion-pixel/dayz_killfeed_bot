package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/nitrado"
)

// p21GatedLive is a Nitrado read that can be held open: a slow answer whose result arrives
// after the world moved on.
type p21GatedLive struct {
	mu      sync.Mutex
	live    nitrado.GameserverLive
	err     error
	gate    chan struct{} // non-nil: the next read waits for it
	entered chan struct{}
}

func (g *p21GatedLive) set(live nitrado.GameserverLive, err error) {
	g.mu.Lock()
	g.live, g.err = live, err
	g.mu.Unlock()
}

// hold makes the next read wait and returns the function that lets it answer.
func (g *p21GatedLive) hold() (entered <-chan struct{}, release func()) {
	g.mu.Lock()
	g.gate, g.entered = make(chan struct{}), make(chan struct{})
	gate, in := g.gate, g.entered
	g.mu.Unlock()
	return in, func() { close(gate) }
}

func (g *p21GatedLive) GameserverLive(ctx context.Context, _ string) (nitrado.GameserverLive, error) {
	g.mu.Lock()
	live, err, gate, entered := g.live, g.err, g.gate, g.entered
	g.gate, g.entered = nil, nil
	g.mu.Unlock()
	if gate != nil {
		close(entered)
		select {
		case <-gate:
		case <-ctx.Done():
			return nitrado.GameserverLive{}, ctx.Err()
		}
	}
	return live, err
}

func p21Started(service int64, n int) nitrado.GameserverLive {
	return nitrado.GameserverLive{ServiceID: service, Status: "started", Slots: 18, PlayerCurrent: intp(n), PlayerMax: 18}
}

func (h *counterHarness) selectPublic(serverID int64) {
	h.app.counterOwnerMu.Lock()
	h.app.publicCounterServerID = serverID
	h.app.counterOwnerMu.Unlock()
}

// noRename fails if the channel is renamed to bad within a short wait (renames are asynchronous).
func (h *counterHarness) neverShows(t *testing.T, bad string) {
	t.Helper()
	deadline := time.After(150 * time.Millisecond)
	for {
		if name, _ := h.channel.current(); name == bad {
			t.Fatalf("the channel must never show %q", bad)
		}
		select {
		case <-h.channel.edited:
		case <-deadline:
			return
		}
	}
}

// p21TwoServers is the harness with a gated Nitrado for server 42 (service 19806451) and a
// second server 43 (service 777) of the same guild.
func p21TwoServers(t *testing.T, initialName string) (*counterHarness, *p21GatedLive, *fakeLive) {
	t.Helper()
	h := newCounterHarness(initialName)
	a := &p21GatedLive{}
	h.app.registerCounterSource(42, counterSource{serviceID: "19806451", live: a, engine: h.engine})
	b := &fakeLive{}
	h.app.registerCounterSource(43, counterSource{serviceID: "777", live: b, engine: killfeed.NewEngine(nil, "777", killfeed.NewADMParser())})
	return h, a, b
}

// A slow answer for server A that arrives after the owner selected server B is A's count, not
// the public server's. It must not rename the channel, become the public status, or be counted
// as the process's online players. Then A -> B -> A each show their own server.
func TestP21CounterDropsASlowAnswerForAServerNoLongerSelected(t *testing.T) {
	h, liveA, liveB := p21TwoServers(t, "🟢・Online: 1/18")
	liveA.set(p21Started(19806451, 5), nil)
	liveB.set(p21Started(777, 7), nil)

	entered, release := liveA.hold()
	done := make(chan struct{})
	go func() { h.eval(t); close(done) }()
	<-entered          // the read for A is in flight
	h.selectPublic(43) // the owner selects B
	release()
	<-done

	h.neverShows(t, "🟢・Online: 5/18")
	if st := h.app.OnlineCounterStatus(); st.ServerID == 42 {
		t.Fatalf("the public status must not become the deselected server's reading: %+v", st)
	}
	if online, _ := h.app.State.Snapshot()["online_players"].(int); online == 5 {
		t.Fatal("the deselected server's count must not be recorded as the public player count")
	}

	h.eval(t)
	h.waitName(t, "🟢・Online: 7/18")
	if st := h.app.OnlineCounterStatus(); st.ServerID != 43 || st.Reading.Count != 7 {
		t.Fatalf("B is shown: %+v", st)
	}
	// Back to A: its own fresh count, not B's and not the dropped one.
	liveA.set(p21Started(19806451, 4), nil)
	h.selectPublic(42)
	h.eval(t)
	h.waitName(t, "🟢・Online: 4/18")
}

// A worker that restarts registers a new source for the same server. An answer still in flight
// from the old one (an old generation) must not be recorded as that server's reading.
func TestP21CounterDropsAnAnswerFromAReplacedSource(t *testing.T) {
	h, old, _ := p21TwoServers(t, "🟢・Online: 1/18")
	old.set(p21Started(19806451, 9), nil)

	entered, release := old.hold()
	done := make(chan struct{})
	go func() { h.eval(t); close(done) }()
	<-entered
	// The worker restarts: a new engine and a new Nitrado client for the same server.
	fresh := &fakeLive{}
	fresh.set(started(3), nil)
	h.app.registerCounterSource(42, counterSource{serviceID: "19806451", live: fresh, engine: killfeed.NewEngine(nil, "19806451", killfeed.NewADMParser())})
	release()
	<-done

	h.neverShows(t, "🟢・Online: 9/18")
	if st, ok := h.app.onlineCounterStatusFor(42); ok && st.Reading.Known && st.Reading.Count == 9 {
		t.Fatalf("an old source's answer must not be the server's reading: %+v", st)
	}
	h.eval(t)
	h.waitName(t, "🟢・Online: 3/18")

	// The same when the worker stopped altogether while the read was in flight.
	entered, release = old.hold()
	h.app.registerCounterSource(42, counterSource{serviceID: "19806451", live: old, engine: h.engine})
	done = make(chan struct{})
	go func() { h.eval(t); close(done) }()
	<-entered
	h.app.unregisterCounterSource(42)
	release()
	<-done
	h.neverShows(t, "🟢・Online: 9/18")
}

// While a server's count is briefly unknown its last known value is held. After the public
// server changed, the value to hold is the NEW server's last known count - the channel must
// not go on showing the previous server's number under the new server's name.
func TestP21HeldCountAfterAServerChangeIsTheNewServersOwn(t *testing.T) {
	h, liveA, liveB := p21TwoServers(t, "")
	liveB.set(p21Started(777, 2), nil)
	h.selectPublic(43)
	h.eval(t)
	h.waitName(t, "🟢・Online: 2/18")
	liveA.set(p21Started(19806451, 5), nil)
	h.selectPublic(42)
	h.eval(t)
	h.waitName(t, "🟢・Online: 5/18")

	// Back to B, whose Nitrado read now fails: unknown, held.
	liveB.set(nitrado.GameserverLive{}, errors.New("nitrado 503"))
	h.selectPublic(43)
	h.eval(t)
	st := h.app.OnlineCounterStatus()
	if st.ServerID != 43 || st.Reading.Known || !st.Held || st.LastKnown.Count != 2 {
		t.Fatalf("setup: B is unknown and held at its last known 2, got %+v", st)
	}
	h.waitName(t, "🟢・Online: 2/18") // B's own last known count, not A's 5
}
