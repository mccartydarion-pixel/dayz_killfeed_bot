package discord

import (
	"testing"

	"github.com/bwmarrin/discordgo"
)

// d06LegacyAPI is the setup fake with a message lookup that can fail, and a count of what it posts.
type d06LegacyAPI struct {
	*fakeGuildAPI
	getErr error
	posts  []string
}

func (a *d06LegacyAPI) ChannelMessage(channelID, messageID string) (*discordgo.Message, error) {
	if a.getErr != nil {
		return nil, a.getErr
	}
	return &discordgo.Message{ID: messageID, ChannelID: channelID}, nil
}

func (a *d06LegacyAPI) ChannelMessageSendEmbed(channelID string, embed *discordgo.MessageEmbed) (*discordgo.Message, error) {
	a.posts = append(a.posts, channelID)
	return &discordgo.Message{ID: "new-" + channelID, ChannelID: channelID}, nil
}

func (a *d06LegacyAPI) ChannelMessageSendComplex(channelID string, embed *discordgo.MessageEmbed, components []discordgo.MessageComponent) (*discordgo.Message, error) {
	a.posts = append(a.posts, channelID)
	return &discordgo.Message{ID: "new-" + channelID, ChannelID: channelID}, nil
}

func newD06Legacy() (*d06LegacyAPI, *InMemorySetupStore, *SetupManager) {
	api := &d06LegacyAPI{fakeGuildAPI: newFakeGuildAPI()}
	api.channels = []*discordgo.Channel{{ID: "lb"}, {ID: "stats"}, {ID: "link"}}
	store := NewInMemorySetupStore()
	_ = store.Save(GuildSetup{GuildID: "g1",
		LeaderboardsChannelID: "lb", LeaderboardMessageID: "old-lb",
		PlayerStatsChannelID: "stats", PlayerStatsInfoMessageID: "old-stats",
		LinkPanelChannelID: "link", LinkPanelMessageID: "old-link"})
	return api, store, NewSetupManager(api, store, "bot")
}

// The legacy panel restore (run when a guild's routes are removed) checks each recorded legacy
// message. A failed check that does not say the message is gone must leave the message and its
// stored id alone: posting again would put a second panel next to the one still there.
func TestD06LegacyRestoreKeepsAPanelItCouldNotCheck(t *testing.T) {
	failures := d06Transient()
	failures["403 response"] = d06Forbidden()
	for name, failure := range failures {
		t.Run(name, func(t *testing.T) {
			api, store, m := newD06Legacy()
			api.getErr = failure
			setup, report, err := m.RestoreLegacyPanels("g1")
			if err != nil {
				t.Fatal(err)
			}
			if len(api.posts) != 0 {
				t.Fatalf("a panel that could not be checked was posted again in %v", api.posts)
			}
			saved, _ := store.Get("g1")
			for _, s := range []*GuildSetup{setup, saved} {
				if s.LeaderboardMessageID != "old-lb" || s.PlayerStatsInfoMessageID != "old-stats" || s.LinkPanelMessageID != "old-link" {
					t.Fatalf("the stored ids must stay: %+v", s)
				}
			}
			if len(report.Created) != 0 || len(report.Repaired) != 0 || len(report.Failed) != 3 {
				t.Fatalf("three checks failed, nothing was created: %+v", report)
			}
		})
	}
}

// Gone (404, code 10008) is the one answer that posts again: once, with the stored id updated.
func TestD06LegacyRestoreRecreatesADeletedPanelOnce(t *testing.T) {
	api, store, m := newD06Legacy()
	api.getErr = unknownMessageErr()
	setup, report, err := m.RestoreLegacyPanels("g1")
	if err != nil || len(api.posts) != 3 || len(report.Repaired) != 3 || len(report.Created) != 3 {
		t.Fatalf("each deleted panel is posted once: posts=%v report=%+v err=%v", api.posts, report, err)
	}
	if setup.LeaderboardMessageID != "new-lb" || setup.PlayerStatsInfoMessageID != "new-stats" || setup.LinkPanelMessageID != "new-link" {
		t.Fatalf("the stored ids move to the new messages: %+v", setup)
	}
	api.getErr = nil
	again, _, _ := m.RestoreLegacyPanels("g1")
	saved, _ := store.Get("g1")
	if len(api.posts) != 3 || again.LeaderboardMessageID != "new-lb" || saved.LinkPanelMessageID != "new-link" {
		t.Fatalf("a second run posts nothing: posts=%v", api.posts)
	}
}
