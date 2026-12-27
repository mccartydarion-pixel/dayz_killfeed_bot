package app

import (
	"context"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Phase 2.3, section 2: Repair Discord layout is the way back for a deleted players-online
// counter, whoever the route belongs to. It creates (or finds) one counter voice channel, never
// takes over a voice room people talk in, and leaves a counter that still exists alone.
func TestP23LayoutRepairBringsBackADeletedCounterWhoeverOwnsTheRoute(t *testing.T) {
	voice := discordgo.ChannelTypeGuildVoice
	run := func(t *testing.T, managed bool, routed string, seed ...discord.RawGuildChannel) (*layoutGuildFake, string) {
		t.Helper()
		g := newLayoutGuildFake(seed...)
		w := &layoutRoutesFake{routes: map[string]string{}}
		existing := []repository.ChannelRoute{{RouteKey: "ONLINE_COUNTER", ChannelID: routed, ManagedByChampion: managed}}
		w.routes["ONLINE_COUNTER"] = routed
		if _, err := applyChannelLayout(context.Background(), g, w, channelLayoutInput{OrganizationID: 1, InstallationID: 2, GuildID: "g", Preserve: true,
			Existing: existing, Producers: auditProducers(), SyncPanels: panelsPosted(g, w)}); err != nil {
			t.Fatal(err)
		}
		return g, w.routes["ONLINE_COUNTER"]
	}
	talk := discord.RawGuildChannel{ID: "talk", Name: "General voice", Type: voice}
	for name, managed := range map[string]bool{"made by Champion": true, "moved by the owner": false} {
		t.Run(name, func(t *testing.T) {
			g, now := run(t, managed, "deleted-counter", talk)
			counters := 0
			for _, ch := range g.channels {
				if ch.Type == voice && discord.IsOnlineCounterName(ch.Name) {
					counters++
					if ch.ID != now {
						t.Fatalf("the route points at %s, the counter channel is %s", now, ch.ID)
					}
				}
				if ch.ID == "talk" && ch.Name != "General voice" {
					t.Fatalf("a voice room was renamed to %q", ch.Name)
				}
			}
			if counters != 1 || now == "deleted-counter" || now == "talk" {
				t.Fatalf("want one new counter channel, got %d and route %s", counters, now)
			}
		})
	}
	t.Run("a live counter the owner chose stays", func(t *testing.T) {
		mine := discord.RawGuildChannel{ID: "mine", Name: discord.OnlineCounterName(2, 10), Type: voice}
		if _, now := run(t, false, "mine", mine, talk); now != "mine" {
			t.Fatalf("the owner's working counter was replaced by %s", now)
		}
	})
}
