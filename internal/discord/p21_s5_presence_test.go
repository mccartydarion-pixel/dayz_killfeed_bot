package discord

import (
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/health"
)

type p21CauseHealth struct {
	fakeHealthProvider
	causes []string
}

func (p *p21CauseHealth) HealthCauses() []string { return p.causes }

// When the bot's status follows health, the log says which component moved it. Without the
// cause a one-minute DEGRADED cannot be explained afterwards.
func TestP21PresenceHealthChangeNamesItsCause(t *testing.T) {
	lines := captureLogs(t)
	updater := &fakePresenceUpdater{}
	provider := &p21CauseHealth{causes: []string{"adm_source_1=DEGRADED: SOURCE_LAGGING: players online and the ADM is not advancing"}}
	provider.set(health.Degraded)
	m := NewPresenceManager(updater, nil, provider, PresenceModeStatic, time.Minute)
	m.apply("online", presenceActivity{discordgo.ActivityTypeCompeting, "Competitive DayZ"})

	m.pollHealth()
	got := lines("event=health_changed")
	if len(got) != 1 || !strings.Contains(got[0], "state=DEGRADED") || !strings.Contains(got[0], "SOURCE_LAGGING: players online and the ADM is not advancing") {
		t.Fatalf("the change must name its cause, got %v", got)
	}
	if status, _, _ := updater.last(); status != "idle" {
		t.Fatalf("the status still follows the overall state, got %q", status)
	}

	// The fault is gone on the next poll, but a change is applied at most once per debounce:
	// the DEGRADED status stays up for that long. This is why a fault of a few seconds shows
	// as about a minute.
	provider.causes = nil
	provider.set(health.Healthy)
	m.pollHealth()
	if status, _, _ := updater.last(); status != "idle" || len(lines("event=health_changed")) != 1 {
		t.Fatalf("inside the debounce the recovery is not applied yet, status %q", status)
	}
	m.mu.Lock()
	m.lastHealthChangeAt = time.Now().Add(-presenceHealthDebounce - time.Second)
	m.mu.Unlock()
	m.pollHealth()
	got = lines("event=health_changed")
	if status, _, _ := updater.last(); status != "online" || len(got) != 2 || !strings.Contains(got[1], "previous=DEGRADED") || !strings.Contains(got[1], "previous_for=") {
		t.Fatalf("the recovery is applied after the debounce and says how long the previous state was shown: %q %v", status, got)
	}
}
