package app

import (
	"context"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/health"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/operations"
)

const p21ADMOnePlayer = "AdminLog started on 2026-09-24 at 08:08:14\n" +
	`08:10:00 | Player "Alice" (id=a001 pos=<1.0, 2.0, 3.0>) is connected` + "\n" +
	"08:15:00 | ##### PlayerList log: 1 players\n" +
	`08:15:00 | Player "Alice" (id=a001 pos=<1.0, 2.0, 3.0>)` + "\n" +
	"08:15:00 | #####\n"

// p21StallWorld is a process with the public counter server 42 running a real ADM engine that
// has just read its log, reporting into the shared runtime state as production does.
func p21StallWorld(t *testing.T) (*counterHarness, *operations.ADMMonitor) {
	t.Helper()
	h := newCounterHarness("")
	h.engine = killfeed.NewEngine(admFileSource{content: p21ADMOnePlayer}, "19806451", killfeed.NewADMParser())
	h.engine.SetStateSink(h.app.pollSinkFor(42))
	for i := 0; i < 3; i++ {
		if err := h.engine.PollOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	h.app.registerPresenceEngine(42, h.engine)
	h.app.registerCounterSource(42, counterSource{serviceID: "19806451", live: h.live, engine: h.engine})
	return h, operations.NewADMMonitor()
}

func p21Stall(h *counterHarness, m *operations.ADMMonitor, now time.Time) (health.State, string) {
	return m.Evaluate(h.app.admStallSnapshot(h.app.State.Snapshot(), now), now)
}

// The process keeps ONE "last log change" and ONE "players online" for every server it runs:
// whichever server's worker polled last writes the first, the public counter server writes the
// second. An empty server that has been quiet for twenty minutes must not make the check say
// the busy server's log is stalled.
func TestP21ADMStallIsJudgedOnOneServersOwnEvidence(t *testing.T) {
	h, monitor := p21StallWorld(t)
	now := time.Now()
	h.live.set(started(2), nil)
	h.eval(t) // the public server has 2 players; its log was read a moment ago
	if st, reason := p21Stall(h, monitor, now); st != health.Healthy {
		t.Fatalf("setup: the public server alone is healthy, got %s %q", st, reason)
	}

	// Another server's worker, empty and quiet for twenty minutes, completes a poll after it.
	other := h.app.pollSinkFor(99)
	other.SetLogSource("DayZServer_PS4_x64_other.ADM", "/other", 10, now.Add(-20*time.Minute))
	other.SetPollStats(now, now.Add(-20*time.Minute), time.Minute, 0, 0)
	if snap := h.app.State.Snapshot(); snap["log_filename"] != "DayZServer_PS4_x64_other.ADM" {
		t.Fatalf("setup: the shared state now shows the other server, got %v", snap["log_filename"])
	}

	if st, reason := p21Stall(h, monitor, now); st != health.Healthy {
		t.Fatalf("another server's quiet log is not this server's stall: %s %q", st, reason)
	}
}

// After the public server changes, the players of the old one are not evidence about the new
// one. Until the new server's count is known, nobody is known to be online on it.
func TestP21ADMStallDoesNotCarryTheOldServersPlayersToTheNewOne(t *testing.T) {
	h, monitor := p21StallWorld(t)
	now := time.Now()
	h.live.set(started(5), nil)
	h.eval(t) // server 42: five players

	// The owner selects server 43: an empty server whose log has been quiet for twenty minutes
	// and whose count is not known yet (its Nitrado read fails, no player list yet).
	quiet := killfeed.NewEngine(nil, "777", killfeed.NewADMParser())
	h.app.registerPresenceEngine(43, quiet)
	h.app.counterOwnerMu.Lock()
	h.app.publicCounterServerID = 43
	h.app.counterOwnerMu.Unlock()
	h.app.pollSinkFor(43).SetPollStats(now, now.Add(-20*time.Minute), time.Minute, 0, 0)

	if st, reason := p21Stall(h, monitor, now); st == health.Degraded {
		t.Fatalf("the old server's five players are not on the new server: %s %q", st, reason)
	}
}

// The check still fires for what it is for: the public server has players and its own log
// stopped advancing.
func TestP21ADMStallStillReportsARealStall(t *testing.T) {
	h, monitor := p21StallWorld(t)
	h.live.set(started(2), nil)
	h.eval(t)
	later := time.Now().Add(monitor.ActiveStallAfter + time.Minute)
	// Polls keep succeeding, the log does not grow.
	h.app.pollSinkFor(42).SetPollStats(later, time.Now(), time.Minute, 0, 0)
	h.app.counterLoop().mu.Lock()
	st := h.app.counterLoop().status
	st.EvaluatedAt = later
	h.app.counterLoop().status = st
	h.app.counterLoop().serverStatus[42] = st
	h.app.counterLoop().mu.Unlock()
	if st, reason := p21Stall(h, monitor, later); st != health.Degraded {
		t.Fatalf("players online and the server's own log not advancing is a stall: %s %q", st, reason)
	}
}

// The two stall rules as they stand today, written down because their threshold is an owner
// decision this phase does not take. Both call a log "stalled" when players are online and it
// has not changed for more than five minutes. With idle players a DayZ server writes its player
// list every five minutes and nothing else, and a change is only noticed at the next poll. So a
// healthy server sits right at the threshold: between the five-minute mark and the poll that
// sees the next list, both rules report DEGRADED, and the bot's status - which changes at most
// once a minute - then shows it for about a minute.
//
// This is one way the observed one-minute DEGRADED can arise. It is not proven to be what
// happened: the log of that day does not name the component. From this build on it does
// (component=health event=component_not_healthy, and the presence log's causes).
func TestP21StallRulesAsTheyStandSitOnTheFiveMinuteListCadence(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	monitor := operations.NewADMMonitor()
	for _, tc := range []struct {
		sinceLastChange time.Duration
		players         int
		stalled         bool
	}{
		{4*time.Minute + 59*time.Second, 2, false},
		{5*time.Minute + time.Second, 2, true}, // the next list is due now and not polled yet
		{5*time.Minute + time.Second, 0, false},
		{20 * time.Minute, 0, false}, // an empty server is quiet, never stalled
	} {
		changed := now.Add(-tc.sinceLastChange)
		st, _ := monitor.Evaluate(operations.ADMHealthSnapshot{LastPollSuccessAt: now, LastChangeAt: changed, OnlinePlayers: tc.players, CurrentFile: "x.ADM"}, now)
		if (st == health.Degraded) != tc.stalled {
			t.Errorf("adm_stall after %s with %d players: %s, want stalled=%v", tc.sinceLastChange, tc.players, st, tc.stalled)
		}
		state, _ := killfeed.ClassifyADMSourceHealth(killfeed.ADMSourceHealth{LastCycleAt: now, LastChangeAt: changed, OnlinePlayers: tc.players}, now)
		if (state == killfeed.ADMSourceLagging) != tc.stalled {
			t.Errorf("adm_source after %s with %d players: %s, want lagging=%v", tc.sinceLastChange, tc.players, state, tc.stalled)
		}
	}
}
