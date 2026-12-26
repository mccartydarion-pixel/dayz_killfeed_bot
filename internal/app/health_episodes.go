package app

import (
	"fmt"
	"strings"
	"time"

	"github.com/yourname/dayz-killfeed/internal/health"
)

// Health episodes: what lowered the process's health, why, when it was first seen and when it
// was seen healthy again (health.Registry.Episodes), for the operator outputs. Phase 2.1,
// section 5: a status that goes DEGRADED for a minute must be explainable afterwards.

// HealthEpisode is one finished or lasting stretch of a component being DEGRADED or UNHEALTHY.
type HealthEpisode struct {
	Component string `json:"component"`
	State     string `json:"state"` // the latest state inside the episode
	Worst     string `json:"worst"` // the worst state it reached
	Reason    string `json:"reason"`
	// ObservedAt and RecoveredAt are when this process saw the component leave and return to
	// healthy on its 15-second refresh, not when the cause began or ended. RecoveredAt is null
	// while the episode lasts.
	ObservedAt  string  `json:"observedAt"`
	RecoveredAt *string `json:"recoveredAt"`
}

// episodeReason is a component message as an operator output may show it. Messages are fixed
// phrases and counters, except the leader component's, which quotes a database error: that
// tail is cut.
func episodeReason(component, message string) string {
	if component == "singleton_leader" {
		if i := strings.Index(message, " ("); i >= 0 {
			return message[:i]
		}
	}
	return message
}

func healthEpisodeOf(e health.Episode, component string) HealthEpisode {
	out := HealthEpisode{Component: component, State: string(e.State), Worst: string(e.Worst), Reason: episodeReason(e.Component, e.Reason),
		ObservedAt: e.ObservedAt.UTC().Format(time.RFC3339)}
	if !e.RecoveredAt.IsZero() {
		at := e.RecoveredAt.UTC().Format(time.RFC3339)
		out.RecoveredAt = &at
	}
	return out
}

// processHealthEpisodes is every recorded episode, newest first, for platform staff.
func (a *App) processHealthEpisodes() []HealthEpisode {
	if a.HealthRegistry == nil {
		return nil
	}
	eps := a.HealthRegistry.Episodes()
	out := make([]HealthEpisode, 0, len(eps))
	for _, e := range eps {
		out = append(out, healthEpisodeOf(e, e.Component))
	}
	return out
}

// serverHealthEpisodes is the episodes of one server's own components (its ADM source and its
// persistence queue; the ADM stall check too when it is the public counter server), newest
// first. Component names lose the server id. Another server's components, and the process-wide
// ones, are never listed: this answer is read by that server's own guild.
func (a *App) serverHealthEpisodes(serverID int64) []HealthEpisode {
	if a.HealthRegistry == nil || serverID == 0 {
		return nil
	}
	own := map[string]string{
		fmt.Sprintf("adm_source_%d", serverID):        "adm_source",
		fmt.Sprintf("persistence_queue_%d", serverID): "persistence_queue",
	}
	if a.ownsPublicCounter(serverID) {
		own["adm_stall"] = "adm_stall"
	}
	var out []HealthEpisode
	for _, e := range a.HealthRegistry.Episodes() {
		if name, ok := own[e.Component]; ok {
			out = append(out, healthEpisodeOf(e, name))
		}
	}
	return out
}

// HealthCauses implements discord.PresenceHealthCauseProvider: the components behind the
// overall state right now, so the presence log names what changed the bot's status.
func (a *App) HealthCauses() []string {
	if a.HealthRegistry == nil {
		return nil
	}
	causes := a.HealthRegistry.Causes()
	for i, c := range causes {
		if strings.HasPrefix(c, "singleton_leader=") {
			causes[i] = episodeReason("singleton_leader", c)
		}
	}
	return causes
}
