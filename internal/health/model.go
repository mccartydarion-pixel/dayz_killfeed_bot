package health

import (
	"log/slog"
	"sort"
	"sync"
	"time"
)

type State string

const (
	Healthy   State = "HEALTHY"
	Degraded  State = "DEGRADED"
	Unhealthy State = "UNHEALTHY"
	Unknown   State = "UNKNOWN"
)

type Component struct {
	Name                         string
	State                        State
	Message                      string
	LastSuccessAt, LastFailureAt *time.Time
	ConsecutiveFailures          int
	Critical                     bool
}
type Snapshot struct {
	Overall     State
	Components  []Component
	GeneratedAt time.Time
}
type Registry struct {
	mu         sync.RWMutex
	components map[string]Component
	started    time.Time
	// episodes are the stretches during which a component lowered the overall state, oldest
	// first, at most maxEpisodes (the oldest finished ones are dropped first).
	episodes []Episode
	now      func() time.Time
}

// Episode is one stretch during which a component was DEGRADED or UNHEALTHY: which component,
// why, when this process first saw it and when it saw it healthy again. It answers "what made
// the status change, and for how long" after the fact. Times are this process's observations
// (its refresh ticks), not the moment the cause began or ended.
type Episode struct {
	Component string
	// State and Reason are the latest the component reported during the episode; Worst is the
	// worst state it reached.
	State, Worst State
	Reason       string
	ObservedAt   time.Time
	// RecoveredAt is zero while the episode lasts.
	RecoveredAt time.Time
}

const maxEpisodes = 64

func lowersOverall(s State) bool { return s == Degraded || s == Unhealthy }

func NewRegistry() *Registry {
	return &Registry{components: make(map[string]Component), started: time.Now(), now: time.Now}
}
func (r *Registry) Set(c Component) {
	if r == nil {
		return
	}
	r.mu.Lock()
	prev, had := r.components[c.Name]
	r.components[c.Name] = c
	logged := r.noteTransitionLocked(c.Name, prev, had, c)
	r.mu.Unlock()
	logged()
}

func (r *Registry) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// noteTransitionLocked keeps the episode list in step with one component's change and returns
// the log call to make once the lock is released. Caller holds mu.
func (r *Registry) noteTransitionLocked(name string, prev Component, had bool, c Component) func() {
	was, is := had && lowersOverall(prev.State), lowersOverall(c.State)
	open := -1
	for i := len(r.episodes) - 1; i >= 0; i-- {
		if r.episodes[i].Component == name && r.episodes[i].RecoveredAt.IsZero() {
			open = i
			break
		}
	}
	now := r.clock()
	switch {
	case is && open < 0:
		r.episodes = append(r.episodes, Episode{Component: name, State: c.State, Worst: c.State, Reason: c.Message, ObservedAt: now})
		r.trimEpisodesLocked()
		state, reason := c.State, c.Message
		return func() {
			slog.Warn("component=health", "event", "component_not_healthy", "name", name, "state", string(state), "reason", reason, "observed_at", now.UTC().Format(time.RFC3339))
		}
	case is:
		e := &r.episodes[open]
		changed := e.State != c.State
		e.State, e.Reason = c.State, c.Message
		if c.State == Unhealthy {
			e.Worst = Unhealthy
		}
		if changed {
			state, reason := c.State, c.Message
			return func() {
				slog.Warn("component=health", "event", "component_state_changed", "name", name, "state", string(state), "reason", reason)
			}
		}
	case was || open >= 0:
		if open >= 0 {
			e := &r.episodes[open]
			e.RecoveredAt = now
			observed, reason := e.ObservedAt, e.Reason
			return func() {
				slog.Info("component=health", "event", "component_recovered", "name", name, "was", reason,
					"observed_at", observed.UTC().Format(time.RFC3339), "recovered_at", now.UTC().Format(time.RFC3339), "lasted", now.Sub(observed).Round(time.Second).String())
			}
		}
	}
	return func() {}
}

// trimEpisodesLocked keeps at most maxEpisodes, dropping the oldest finished ones first. Caller holds mu.
func (r *Registry) trimEpisodesLocked() {
	for len(r.episodes) > maxEpisodes {
		drop := 0
		for i, e := range r.episodes {
			if !e.RecoveredAt.IsZero() {
				drop = i
				break
			}
		}
		r.episodes = append(r.episodes[:drop], r.episodes[drop+1:]...)
	}
}

// Episodes returns the recorded episodes, newest first. Ones still lasting have a zero
// RecoveredAt.
func (r *Registry) Episodes() []Episode {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	out := append([]Episode(nil), r.episodes...)
	r.mu.RUnlock()
	sort.SliceStable(out, func(i, j int) bool { return out[i].ObservedAt.After(out[j].ObservedAt) })
	return out
}

// Causes lists the components that lower the overall state right now, as "name=STATE: message",
// sorted by name. Empty while the overall state is HEALTHY.
func (r *Registry) Causes() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []string
	for _, c := range r.components {
		if c.State == Degraded || (c.State == Unhealthy && c.Critical) {
			out = append(out, c.Name+"="+string(c.State)+": "+c.Message)
		}
	}
	sort.Strings(out)
	return out
}

// Remove forgets a component, e.g. a per-worker queue whose worker stopped, so
// the snapshot stops reporting something that no longer exists.
func (r *Registry) Remove(name string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	prev, had := r.components[name]
	delete(r.components, name)
	// A removed component no longer lowers anything: its episode ends here.
	logged := r.noteTransitionLocked(name, prev, had, Component{Name: name, State: Healthy})
	r.mu.Unlock()
	logged()
}
func (r *Registry) Get(name string) (Component, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.components[name]
	return c, ok
}
func (r *Registry) Snapshot() Snapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := Snapshot{Overall: Healthy, GeneratedAt: time.Now()}
	for _, c := range r.components {
		out.Components = append(out.Components, c)
		if c.State == Unhealthy && c.Critical {
			out.Overall = Unhealthy
		} else if c.State == Degraded && out.Overall == Healthy {
			out.Overall = Degraded
		}
	}
	return out
}
func (r *Registry) Uptime() time.Duration {
	if r == nil {
		return 0
	}
	return time.Since(r.started)
}
