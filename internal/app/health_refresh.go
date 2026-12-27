package app

import (
	"context"
	"fmt"
	"time"

	"github.com/yourname/dayz-killfeed/internal/health"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/operations"
	"github.com/yourname/dayz-killfeed/internal/server"
)

// OverallHealth implements discord.PresenceHealthProvider by reusing the
// application's existing health registry (populated by refreshHealth) -
// presence never runs its own duplicate health evaluation.
func (a *App) OverallHealth() health.State {
	if a.HealthRegistry == nil {
		return health.Healthy
	}
	return a.HealthRegistry.Snapshot().Overall
}

// stateHealthComponents maps the runtime state snapshot (server.State.Snapshot) to its health
// components. Keys must match the snapshot contract: Nitrado authentication is "nitrado_connected"
// - the snapshot never had a "nitrado_authenticated" key, which left the Nitrado component
// permanently DEGRADED (and the bot's Discord status idle) until Live Sync phase 2.1.
func stateHealthComponents(snap map[string]any) []health.Component {
	flag := func(key string) bool { v, _ := snap[key].(bool); return v }
	pick := func(ok bool, bad health.State) health.State {
		if ok {
			return health.Healthy
		}
		return bad
	}
	return []health.Component{
		{Name: "database", State: pick(flag("database_connected"), health.Unhealthy), Critical: true},
		{Name: "discord", State: pick(flag("discord_connected"), health.Degraded)},
		{Name: "nitrado", State: pick(flag("nitrado_connected"), health.Degraded)},
		{Name: "adm_pipeline", State: pick(flag("log_source_found"), health.Unhealthy), Critical: true},
	}
}

// serverPollSink is one server worker's reporter into the shared runtime state. The state keeps
// a single "last poll / last log change / log file" for the whole process, overwritten by
// whichever worker reported last; this also keeps each server's own, so a check about one
// server is made on that server's evidence.
type serverPollSink struct {
	*server.State
	app      *App
	serverID int64
}

// serverPoll is one server's latest poll report.
type serverPoll struct {
	lastPoll, lastLogChange time.Time
	file                    string
}

func (a *App) pollSinkFor(serverID int64) killfeed.StateSink {
	return serverPollSink{State: a.State, app: a, serverID: serverID}
}

func (s serverPollSink) SetPollStats(lastPoll, lastLogChange time.Time, interval time.Duration, bytesRead, lines int64) {
	s.app.serverPollMu.Lock()
	if s.app.serverPolls == nil {
		s.app.serverPolls = map[int64]serverPoll{}
	}
	p := s.app.serverPolls[s.serverID]
	p.lastPoll, p.lastLogChange = lastPoll, lastLogChange
	s.app.serverPolls[s.serverID] = p
	s.app.serverPollMu.Unlock()
	s.State.SetPollStats(lastPoll, lastLogChange, interval, bytesRead, lines)
}

func (s serverPollSink) SetLogSource(filename, path string, size int64, modified time.Time) {
	s.app.serverPollMu.Lock()
	if s.app.serverPolls == nil {
		s.app.serverPolls = map[int64]serverPoll{}
	}
	p := s.app.serverPolls[s.serverID]
	p.file = filename
	s.app.serverPolls[s.serverID] = p
	s.app.serverPollMu.Unlock()
	s.State.SetLogSource(filename, path, size, modified)
}

// forgetServerPoll drops a stopped worker's poll report.
func (a *App) forgetServerPoll(serverID int64) {
	a.serverPollMu.Lock()
	delete(a.serverPolls, serverID)
	a.serverPollMu.Unlock()
}

// admStallSnapshot is what the adm_stall check is evaluated on.
//
// The check asks one question: does the public counter server have players while its ADM log
// stopped advancing. Both halves must be about that one server. "Players online" is the public
// counter's reading of it - a known count, or the count still displayed while a short outage is
// held; after the public server changes, or once its count is unknown, nobody is known to be
// online on it and the stall rule has nothing to judge. "Last log change" is that server's own
// worker's report, not whichever worker of the process polled last. The poll-failure rule and
// the file rule keep reading the process-wide state, as before. While no public server is
// selected, everything is read from the process-wide state, as before.
func (a *App) admStallSnapshot(snap map[string]any, now time.Time) operations.ADMHealthSnapshot {
	var poll, change time.Time
	if v, ok := snap["last_poll"].(string); ok {
		poll, _ = time.Parse(time.RFC3339, v)
	}
	if v, ok := snap["last_log_change"].(string); ok {
		change, _ = time.Parse(time.RFC3339, v)
	}
	online, _ := snap["online_players"].(int)
	file, _ := snap["log_filename"].(string)
	out := operations.ADMHealthSnapshot{LastPollSuccessAt: poll, LastChangeAt: change, OnlinePlayers: online, CurrentFile: file}

	a.counterOwnerMu.RLock()
	public := a.publicCounterServerID
	a.counterOwnerMu.RUnlock()
	if public == 0 {
		return out
	}
	a.serverPollMu.Lock()
	own, reported := a.serverPolls[public]
	a.serverPollMu.Unlock()
	out.LastChangeAt, out.OnlinePlayers = time.Time{}, 0
	if reported {
		out.LastChangeAt = own.lastLogChange
	}
	if st, ok := a.freshOnlineCounterStatusFor(public, now); ok {
		switch {
		case st.Reading.Known:
			out.OnlinePlayers = st.Reading.Count
		case st.Held:
			out.OnlinePlayers = st.LastKnown.Count
		}
	}
	return out
}

func (a *App) refreshHealth(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	reportedQueues := make(map[string]bool)
	update := func() {
		if a.HealthRegistry == nil || a.State == nil {
			return
		}
		snap := a.State.Snapshot()
		for _, c := range stateHealthComponents(snap) {
			a.HealthRegistry.Set(c)
		}
		for _, c := range a.admSourceComponents(time.Now()) {
			a.HealthRegistry.Set(c)
		}
		a.HealthRegistry.Set(leaderHealthComponent(a.Leader.Status()))
		if a.ADMHealth != nil {
			now := time.Now()
			st, reason := a.ADMHealth.Evaluate(a.admStallSnapshot(snap, now), now)
			a.HealthRegistry.Set(health.Component{Name: "adm_stall", State: st, Message: reason, Critical: st == health.Unhealthy})
		}
		// Queues belong to running workers only (runServerWorker's exit path
		// removes them); a component reported last tick for a queue that has
		// since gone is removed, so a stopped server never reports a dead queue.
		seen := make(map[string]bool)
		for _, pq := range a.allPersistQueues() {
			depth, capacity, highWater, dropped, oldest := pq.QueueHealth()
			name := fmt.Sprintf("persistence_queue_%d", pq.ServerID())
			seen[name] = true
			q := health.EvaluateQueue(health.QueueHealth{Name: name, Depth: depth, Capacity: capacity, HighWaterMark: highWater, Dropped: uint64(dropped), OldestAge: oldest})
			a.HealthRegistry.Set(health.Component{Name: name, State: q.State, Message: fmt.Sprintf("queue %d/%d high-water %d oldest %s", depth, capacity, highWater, oldest.Round(time.Second)), Critical: true})
		}
		for _, eq := range a.allEvidenceQueues() {
			c := evidenceQueueHealth(eq.ServerID(), eq.Health())
			seen[c.Name] = true
			a.HealthRegistry.Set(c)
		}
		for name := range reportedQueues {
			if !seen[name] {
				a.HealthRegistry.Remove(name)
			}
		}
		reportedQueues = seen
	}
	update()
	for {
		select {
		case <-ticker.C:
			update()
		case <-ctx.Done():
			return
		}
	}
}
