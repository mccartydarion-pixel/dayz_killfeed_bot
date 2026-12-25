package discord

import (
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/permissions"
)

// b06PowerButtons returns which of the panel's power buttons are disabled, by label.
func b06PowerButtons(t *testing.T, data *discordgo.InteractionResponseData) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, row := range data.Components {
		r, ok := row.(discordgo.ActionsRow)
		if !ok {
			continue
		}
		for _, c := range r.Components {
			if btn, ok := c.(discordgo.Button); ok && (btn.Label == "Restart" || btn.Label == "Start" || btn.Label == "Stop") {
				out[btn.Label] = btn.Disabled
			}
		}
	}
	if len(out) != 2 {
		t.Fatalf("power buttons found: %v", out)
	}
	return out
}

// TestB06PlayerCountNeverChangesThePowerButtons (audit B06): the Restart / Start / Stop
// buttons depend on the viewer's staff level and the server's run state. A player
// count on the panel - present, absent, zero or full - never enables one.
func TestB06PlayerCountNeverChangesThePowerButtons(t *testing.T) {
	now := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	server := PanelServer{InstallationID: 7, Name: "Test server"}
	zero, some, full := 0, 31, 40
	levels := []permissions.Level{permissions.LevelNone, permissions.LevelGatekeeper, permissions.LevelModerator, permissions.LevelAdministrator, permissions.LevelOwner}
	for _, state := range []string{"started", "stopped", "restarting", ""} {
		for _, level := range levels {
			base := b06PowerButtons(t, BuildServerPanel([]PanelServer{server}, server, PanelStatus{State: state, ReadAt: now}, level, nil, now))
			for _, players := range []*int{&zero, &some, &full} {
				got := b06PowerButtons(t, BuildServerPanel([]PanelServer{server}, server, PanelStatus{State: state, Players: players, Capacity: 40, ReadAt: now}, level, nil, now))
				for label, disabled := range base {
					if got[label] != disabled {
						t.Fatalf("state %q, level %s, %d players: %s disabled=%t, without a player count disabled=%t", state, levelLabel(level), *players, label, got[label], disabled)
					}
				}
			}
			// A viewer with no staff level never has a usable power button.
			if level == permissions.LevelNone {
				for label, disabled := range base {
					if !disabled {
						t.Fatalf("state %q: %s is usable by a viewer with no staff level", state, label)
					}
				}
			}
		}
	}
}
