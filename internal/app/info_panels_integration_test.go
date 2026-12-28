//go:build integration

package app

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

type infoWorld struct{ *moduleWorld }

func newInfoWorld(t *testing.T) infoWorld {
	w := infoWorld{newModuleWorld(t)}
	// The worker serves every installation, so panels an earlier test left would be posted too.
	if _, err := w.a.DB.Pool.Exec(context.Background(), `DELETE FROM installation_info_panels`); err != nil {
		t.Fatal(err)
	}
	w.a.InfoPanels = repository.NewInfoPanelRepository(w.a.DB.Pool)
	w.restart()
	if w.disc.channels == nil {
		w.disc.channels = map[string][]fakeGuildChannel{}
	}
	if w.disc.missing == nil {
		w.disc.missing = map[string][]string{}
	}
	base := " /api/saas/organizations/{organizationID}/installations/{installationID}/channels/info-panels"
	w.a.HTTPServer.Handle("GET"+base, w.a.handleInfoPanels)
	w.a.HTTPServer.Handle("PUT"+base+"/{key}", w.a.handleInfoPanelUpdate)
	w.a.HTTPServer.Handle("POST"+base+"/{key}/preview", w.a.handleInfoPanelPreview)
	return w
}

// restart is a new process over the same database and the same Discord.
func (w infoWorld) restart() {
	w.a.infoBoards = newInfoBoards(w.a.InfoPanels, discord.NewRoutePanels(w.msgs, discord.NewRoutePanelStore(w.a.GuildRoutePanels)))
	w.a.infoBoards.gap = 0
}

func (w infoWorld) url(f installationFixture, tail string) string {
	return fmt.Sprintf("/api/saas/organizations/%d/installations/%d/channels/info-panels%s", f.OrgID, f.InstallationID, tail)
}

func (w infoWorld) channel(f installationFixture, id string, typ discordgo.ChannelType) string {
	w.disc.channels[f.DiscordGuildID] = append(w.disc.channels[f.DiscordGuildID], fakeGuildChannel{ID: id, Name: "c" + id, Type: typ})
	w.disc.channelFound[f.DiscordGuildID+"|"+id] = true
	return id
}

func (w infoWorld) put(f installationFixture, key string, status int, body map[string]any) map[string]any {
	w.t.Helper()
	return w.expect(w.do("PUT", w.url(f, "/"+key), f.OwnerDiscordID, body), status, key).JSON(w.t)
}

func infoStatus(m map[string]any, key string) string {
	for _, p := range m["panels"].([]any) {
		if pm := p.(map[string]any); pm["key"] == key {
			return pm["status"].(string)
		}
	}
	return ""
}

func text(title, body string) map[string]any { return map[string]any{"title": title, "body": body} }

func TestInfoPanelLifecyclePostgres(t *testing.T) {
	w := newInfoWorld(t)
	f, ctx := w.a1, context.Background()
	ch, other := w.channel(f, "200000000000000001", discordgo.ChannelTypeGuildText), w.channel(f, "200000000000000002", discordgo.ChannelTypeGuildText)

	// A draft reaches nobody.
	w.put(f, "server_rules", 200, map[string]any{"content": text("Rules", "One")})
	if w.msgs.sends != 0 {
		t.Fatal("a draft was posted")
	}
	got := w.put(f, "server_rules", 200, map[string]any{"channelId": ch, "enabled": true})
	if s := infoStatus(got, "server_rules"); s != infoPanelLive || len(w.msgs.in(ch)) != 1 {
		t.Fatalf("status %s, %d messages", s, len(w.msgs.in(ch)))
	}
	first := w.msgs.in(ch)[0].ID

	// A change edits the same message.
	w.put(f, "server_rules", 200, map[string]any{"content": text("Rules", "Two")})
	if m := w.msgs.in(ch); len(m) != 1 || m[0].ID != first || m[0].Embeds[0].Description != "Two" {
		t.Fatalf("not edited in place: %+v", m)
	}

	// Restarts never post again; unchanged passes do not write.
	for range 3 {
		w.restart()
		w.a.infoBoards.syncAll(ctx)
	}
	edits := w.msgs.edits
	w.a.infoBoards.syncAll(ctx)
	if m := w.msgs.in(ch); len(m) != 1 || m[0].ID != first || w.msgs.sends != 1 || w.msgs.edits != edits {
		t.Fatalf("after restarts: %d messages, %d sends, edits %d then %d", len(m), w.msgs.sends, edits, w.msgs.edits)
	}

	// A deleted message comes back once.
	_ = w.msgs.ChannelMessageDelete(ch, first)
	w.restart()
	w.a.infoBoards.syncAll(ctx)
	w.a.infoBoards.syncAll(ctx)
	if len(w.msgs.in(ch)) != 1 {
		t.Fatalf("%d messages after a deletion", len(w.msgs.in(ch)))
	}

	// Another channel: the old message goes.
	w.put(f, "server_rules", 200, map[string]any{"channelId": other})
	if len(w.msgs.in(ch)) != 0 || len(w.msgs.in(other)) != 1 {
		t.Fatalf("moved: %d old, %d new", len(w.msgs.in(ch)), len(w.msgs.in(other)))
	}

	// A refusal by Discord is reported, not hidden, and heals.
	_ = w.msgs.ChannelMessageDelete(other, w.msgs.in(other)[0].ID)
	w.msgs.fail[other] = p21DiscordRefusal(403, discordgo.ErrCodeMissingPermissions)
	if s := infoStatus(w.put(f, "server_rules", 200, map[string]any{"content": text("Rules", "Three")}), "server_rules"); s != infoPanelMissing {
		t.Fatalf("a refused panel is %s", s)
	}
	delete(w.msgs.fail, other)
	if s := infoStatus(w.put(f, "server_rules", 200, map[string]any{"enabled": true}), "server_rules"); s != infoPanelLive {
		t.Fatalf("not healed: %s", s)
	}

	if used, err := repository.NewRetiredChannelRepository(w.a.DB.Pool).ChannelUsedByFeature(ctx, other); err != nil || !used {
		t.Fatalf("channel clean-up may delete a panel's channel: %v %v", used, err)
	}

	// Off removes the message and keeps the text.
	if got := w.put(f, "server_rules", 200, map[string]any{"enabled": false}); infoStatus(got, "server_rules") != infoPanelOff || len(w.msgs.in(other)) != 0 {
		t.Fatal("the message stayed after switching off")
	}
	if r := w.do("GET", w.url(f, ""), f.OwnerDiscordID, nil); !strings.Contains(string(r.Body), "Three") {
		t.Fatal("switching off lost the text")
	}
}

func TestInfoPanelRefusalsPostgres(t *testing.T) {
	w := newInfoWorld(t)
	f := w.a1
	ch, voice := w.channel(f, "200000000000000011", discordgo.ChannelTypeGuildText), w.channel(f, "200000000000000012", discordgo.ChannelTypeGuildVoice)
	feed, blocked := w.channel(f, "200000000000000013", discordgo.ChannelTypeGuildText), w.channel(f, "200000000000000014", discordgo.ChannelTypeGuildText)
	if err := w.a.SaaSChannelRoutes.UpsertRoute(context.Background(), f.OrgID, f.InstallationID, "KILLFEED", feed, false); err != nil {
		t.Fatal(err)
	}
	w.disc.missing[f.DiscordGuildID+"|"+blocked] = []string{"Send Messages"}
	hidden := w.channel(f, "200000000000000015", discordgo.ChannelTypeGuildText)
	delete(w.disc.channelFound, f.DiscordGuildID+"|"+hidden) // the bot cannot see it
	on := func(channel string, content map[string]any) map[string]any {
		return map[string]any{"enabled": true, "channelId": channel, "content": content}
	}
	link := text("a", "b")
	link["buttons"] = []any{map[string]any{"kind": "channel", "label": "x", "channelId": "300000000000000001"}}
	w.put(f, "nonsense", 404, on(ch, text("a", "b")))
	w.put(f, "welcome", 400, map[string]any{})
	w.put(f, "welcome", 400, map[string]any{"enabled": true, "channelId": ch}) // nothing written
	w.put(f, "welcome", 400, on("", text("a", "b")))
	w.put(f, "welcome", 400, on("300000000000000001", text("a", "b"))) // another Discord server's
	w.put(f, "welcome", 400, on(voice, text("a", "b")))
	w.put(f, "welcome", 400, on(feed, text("a", "b")))
	w.put(f, "welcome", 400, on(blocked, text("a", "b")))
	w.put(f, "welcome", 400, on(hidden, text("a", "b")))
	w.put(f, "welcome", 400, on(ch, link))
	w.expect(w.do("PUT", w.url(f, "/welcome"), w.member, on(ch, text("a", "b"))), 403, "member")
	if w.msgs.sends != 0 {
		t.Fatalf("a refused panel was posted %d times", w.msgs.sends)
	}
	w.put(f, "welcome", 200, on(ch, text("a", "b")))
	w.put(f, "server_map", 400, on(ch, text("a", "b"))) // the channel is taken

	sends := w.msgs.sends
	w.expect(w.do("POST", w.url(f, "/welcome/preview"), f.OwnerDiscordID, text("Hi", "There")), 200, "preview")
	w.expect(w.do("POST", w.url(f, "/welcome/preview"), f.OwnerDiscordID, text("", "There")), 400, "bad preview")
	if w.msgs.sends != sends {
		t.Fatal("a preview reached Discord")
	}

	// The channel is deleted in Discord: the panel can still be switched off.
	w.disc.channels[f.DiscordGuildID] = nil
	w.put(f, "welcome", 200, map[string]any{"enabled": false})
}

// Two installations keep their own panels, also in one Discord server.
func TestInfoPanelIsolationPostgres(t *testing.T) {
	w := newInfoWorld(t)
	f := w.a1
	second := w.secondInstallation(f)
	a, b := w.channel(f, "200000000000000021", discordgo.ChannelTypeGuildText), w.channel(f, "200000000000000022", discordgo.ChannelTypeGuildText)
	w.put(f, "welcome", 200, map[string]any{"enabled": true, "channelId": a, "content": text("First", "x")})
	w.put(second, "welcome", 200, map[string]any{"enabled": true, "channelId": b, "content": text("Second", "x")})
	w.put(second, "welcome", 200, map[string]any{"enabled": false})
	w.restart()
	w.a.infoBoards.syncAll(context.Background())
	if m := w.msgs.in(a); len(m) != 1 || m[0].Embeds[0].Title != "First" || len(w.msgs.in(b)) != 0 {
		t.Fatalf("installations touched each other's panels: %d and %d", len(m), len(w.msgs.in(b)))
	}
	// Someone else's organization can neither read nor write.
	if r := w.do("PUT", w.url(f, "/welcome"), w.b1.OwnerDiscordID, map[string]any{"enabled": false}); r.Status == 200 {
		t.Fatal("another organization changed the panel")
	}
}
