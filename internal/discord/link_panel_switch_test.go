package discord

import (
	"context"
	"testing"

	"github.com/bwmarrin/discordgo"
)

// The guided link panel goes up when a community is switched over, comes back when it is deleted,
// and gives way to the old panel when it is switched back. There is one panel throughout.
func TestLinkPanelFollowsTheSwitch(t *testing.T) {
	f := newRoutedFixture(t)
	on := false
	f.syncer.SetLinkPanel(func(guild int64) (PanelContent, bool) {
		return PanelContent{Embed: &discordgo.MessageEmbed{Description: "Guided"}}, on && guild == f.guild
	})
	f.resolver.set(f.guild, 1, routeKeyLinkGamertag, "link")
	ctx := context.Background()
	text := func() string {
		t.Helper()
		if n := f.api.liveIn("link"); n != 1 {
			t.Fatalf("%d panels", n)
		}
		f.api.mu.Lock()
		defer f.api.mu.Unlock()
		return f.api.lastEmbed["link"]
	}
	f.syncer.SyncOnce(ctx)
	old := text()
	if old == "Guided" {
		t.Fatal("the guided panel is up without the switch")
	}
	on = true
	f.syncer.SyncOnce(ctx)
	if text() != "Guided" {
		t.Fatal("switching on did not change the panel")
	}
	on = false
	f.syncer.SyncOnce(ctx)
	if text() != old {
		t.Fatal("switching off did not bring the old panel back")
	}
}

// switchingAPI answers like Discord about pictures: they stay until an edit takes them away.
type switchingAPI struct {
	*fakeDiscord
	files int
}

func (a *switchingAPI) ChannelMessageSendWithFiles(ch string, e []*discordgo.MessageEmbed, c []discordgo.MessageComponent, f []*discordgo.File) (*discordgo.Message, error) {
	a.files = len(f)
	return a.ChannelMessageSendComplex(ch, e[0], c)
}

func (a *switchingAPI) ChannelMessageEditWithFiles(ch, id string, e []*discordgo.MessageEmbed, c []discordgo.MessageComponent, f []*discordgo.File) (*discordgo.Message, error) {
	a.files = len(f)
	return a.ChannelMessageEditComplex(ch, id, e[0], c)
}

func TestSwitchingBackTakesThePictureAway(t *testing.T) {
	f := newRoutedFixture(t)
	api := &switchingAPI{fakeDiscord: f.api}
	s := NewRouteSyncer(f.resolver, SingleGuild(func(context.Context) (int64, []int64, error) { return f.guild, f.servers, nil }), NewRoutePanels(api, f.store), f.api, f.setup, "g1", f.guild)
	on := true
	s.SetLinkPanel(func(int64) (PanelContent, bool) {
		return PanelContent{Embed: &discordgo.MessageEmbed{Description: "Guided"}, Files: []PanelFile{{Name: "a.png", Data: []byte("x")}}}, on
	})
	f.resolver.set(f.guild, 1, routeKeyLinkGamertag, "link")
	s.SyncOnce(context.Background())
	if api.files != 1 {
		t.Fatal("no picture")
	}
	on = false
	s.SyncOnce(context.Background())
	if api.files != 0 {
		t.Fatal("the guided panel's picture stays under the old panel")
	}
}
