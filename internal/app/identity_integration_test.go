//go:build integration

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/featureflags"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/linking"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/routing"
)

// identityWorld presses the real buttons of Account Link 2.0 against the database.
type identityWorld struct {
	*factionWorld
	flags *memFlagStore
	f     installationFixture
	mu    sync.Mutex
	dms   []string
	staff []*discordgo.MessageSend
	live  []moduleReply
	saved []map[string]any
}

type identityRoles struct{}

func (identityRoles) AssignVerifiedRole(context.Context, int64, string) error        { return nil }
func (identityRoles) RemoveVerifiedRole(context.Context, int64, string) error        { return nil }
func (identityRoles) SetLinkedNickname(context.Context, int64, string, string) error { return nil }

func newIdentityAppWorld(t *testing.T) *identityWorld {
	fw := newFactionWorld(t)
	a, pool := fw.a, fw.a.DB.Pool
	w := &identityWorld{factionWorld: fw, f: fw.a1, flags: &memFlagStore{rows: []featureflags.Override{{InstallationID: fw.a1.InstallationID, Flag: featureflags.AccountLink, Enabled: true}}}}
	a.Links = repository.NewLinkRepository(pool)
	a.Guilds = repository.NewGuildRepository(pool)
	a.LinkService = linking.NewService(a.Links, repository.NewActivityRepository(pool), repository.NewServerRepository(pool), a.Links)
	a.LinkService.SetRoleAssigner(identityRoles{})
	a.LinkService.SetNicknamer(identityRoles{})
	a.FeatureFlags = featureflags.New(w.flags, 0)
	if err := a.FeatureFlags.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	a.Identities = repository.NewIdentityRepository(pool)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	a.ChannelRoutes = routing.NewResolver(repository.NewChannelRouteRepository(pool), time.Second)
	a.identityDMs = func(user, title, text string) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.dms = append(w.dms, user+"|"+title+"|"+text)
	}
	a.identitySend = func(_ string, m *discordgo.MessageSend) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.staff = append(w.staff, m)
		return nil
	}
	a.identityMember = func(_, user string) bool { return !strings.HasPrefix(user, "stranger") }
	a.startIdentity(ctx)
	a.registerIdentityAPIRoutes()
	a.registerDataDeletionRoutes()
	return w
}

func (w *identityWorld) toStaff() {
	w.a.alertsSendGateOverride = func(context.Context, int64, int64, string) discord.StaffAudience {
		return discord.StaffAudience{State: discord.StaffAudienceStaffOnly}
	}
	if _, err := w.a.DB.Pool.Exec(context.Background(), `INSERT INTO installation_channel_routes(installation_id,route_key,channel_id) VALUES($1,'ADMIN_ALERTS','900000000000000001') ON CONFLICT DO NOTHING`, w.f.InstallationID); err != nil {
		w.t.Fatal(err)
	}
	w.a.ChannelRoutes.InvalidateAll()
}

func (w *identityWorld) raw(user, as string, typ discordgo.InteractionType, data discordgo.InteractionData, opts ...pressOpt) moduleReply {
	w.t.Helper()
	i := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{ID: interactionID(time.Now()), GuildID: w.f.DiscordGuildID, Type: typ, Data: data, Member: &discordgo.Member{User: &discordgo.User{ID: user, Username: "name-" + user}}}}
	for _, o := range opts {
		o(i)
	}
	var got []moduleReply
	w.a.runIdentity(i, as, func(kind string, d *discordgo.InteractionResponseData) { got = append(got, moduleReply{kind, d}) }, func(d *discordgo.InteractionResponseData) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.live = append(w.live, moduleReply{replyUpdate, d})
	})
	if len(got) != 1 {
		w.t.Fatalf("%d replies", len(got))
	}
	w.check(got[0])
	return got[0]
}

// check holds an answer to the design rules, and to an action table with no dead buttons.
func (w *identityWorld) check(r moduleReply) {
	w.t.Helper()
	if r.kind == replyModal {
		return
	}
	checkModuleMessage(w.t, "identity", r.data.Embeds, r.data.Components)
	for _, row := range r.data.Components {
		for _, c := range row.(discordgo.ActionsRow).Components {
			id := ""
			switch c := c.(type) {
			case discordgo.Button:
				id = c.CustomID
			case discordgo.SelectMenu:
				id = c.CustomID
			}
			if strings.HasPrefix(id, identityPrefix) {
				p := strings.Split(strings.TrimPrefix(id, identityPrefix), ":")
				if act, ok := identityActions[p[1]]; !ok || act.mode != p[0] {
					w.t.Errorf("%s has no action", id)
				}
			}
		}
	}
}

func (w *identityWorld) press(user, id string, values ...string) moduleReply {
	w.t.Helper()
	return w.raw(user, "", discordgo.InteractionMessageComponent, discordgo.MessageComponentInteractionData{CustomID: id, Values: values})
}

func (w *identityWorld) open(user, action string) moduleReply {
	w.t.Helper()
	return w.press(user, identityID(moduleModePrivate, action))
}

func (w *identityWorld) find(user, platform, name string) moduleReply {
	w.t.Helper()
	return w.raw(user, "", discordgo.InteractionModalSubmit, discordgo.ModalSubmitInteractionData{CustomID: identityID(moduleModeUpdate, "find", platform), Components: []discordgo.MessageComponent{&discordgo.ActionsRow{Components: []discordgo.MessageComponent{&discordgo.TextInput{CustomID: "name", Value: name}}}}})
}

func (w *identityWorld) has(r moduleReply, parts ...string) moduleReply {
	w.t.Helper()
	for _, p := range parts {
		if !strings.Contains(r.text(), p) {
			w.t.Fatalf("no %q in:\n%s", p, r.text())
		}
	}
	return r
}

// save keeps a real answer for the preview page.
func (w *identityWorld) save(title string, r moduleReply) moduleReply {
	entry := map[string]any{"title": title, "embeds": r.data.Embeds, "components": r.data.Components}
	for _, f := range r.data.Files {
		b := make([]byte, 4<<20)
		n, _ := f.Reader.Read(b)
		entry["file"] = b[:n]
	}
	if r.kind == replyModal {
		entry["modal"] = r.data.Title
	}
	w.saved = append(w.saved, entry)
	return r
}

func (w *identityWorld) player(name string) (int64, string) {
	w.t.Helper()
	guild, server := w.gameContext(w.f)
	dayz := fmt.Sprintf("dz-%s-%d", name, time.Now().UnixNano())
	id, err := repository.NewPlayerRepository(w.a.DB.Pool).UpsertPlayer(context.Background(), guild, dayz, name, time.Now())
	if err != nil {
		w.t.Fatal(err)
	}
	if err := repository.NewActivityRepository(w.a.DB.Pool).Connect(context.Background(), guild, server, id, time.Now()); err != nil {
		w.t.Fatal(err)
	}
	return id, dayz
}

// played sets how long the player has been on the server.
func (w *identityWorld) played(player int64, d time.Duration) {
	w.t.Helper()
	guild, server := w.gameContext(w.f)
	if _, err := w.a.DB.Pool.Exec(context.Background(), `UPDATE player_server_activity SET total_observed_seconds=$4, currently_connected=FALSE, last_observed_at=NULL WHERE guild_id=$1 AND server_id=$2 AND player_id=$3`, guild, server, player, int64(d/time.Second)); err != nil {
		w.t.Fatal(err)
	}
}

func (w *identityWorld) wait(ok func() bool) {
	w.t.Helper()
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	w.t.Fatal("it never happened")
}

func (w *identityWorld) platform() string {
	c, err := w.a.Identities.Community(context.Background(), w.f.DiscordGuildID)
	if err != nil || c == nil || len(c.Servers) == 0 {
		w.t.Fatal(c, err)
	}
	return c.Servers[0].Platform
}

// A check that was already running when members stopped being asked for one still finishes, and the
// member hears of it.
func TestIdentityRunningCheckStillFinishes(t *testing.T) {
	w := newIdentityAppWorld(t)
	name := fmt.Sprintf("Late%d", time.Now().UnixNano()%1000000)
	id, dayz := w.player(name)
	user := "id-late-" + name
	guild, server := w.gameContext(w.f)
	c, err := w.a.Identity.Start(context.Background(), guild, user, id, w.platform())
	if err != nil {
		t.Fatal(err)
	}
	w.has(w.open(user, "link"), "Step 1 of 2")
	for n, s := range c.Steps {
		w.a.ObserveEmote(killfeed.EmoteObservation{GuildID: guild, ServerID: server, DayZID: dayz, Emote: s, At: c.CreatedAt.Add(time.Duration(n+1) * time.Second), Logged: true})
	}
	w.wait(func() bool { w.mu.Lock(); defer w.mu.Unlock(); return len(w.dms) == 1 })
	if !strings.Contains(w.dms[0], "You're linked") {
		t.Fatal(w.dms)
	}
}

func TestIdentityScreens(t *testing.T) {
	w := newIdentityAppWorld(t)
	w.toStaff()
	name := fmt.Sprintf("Raven%d", time.Now().UnixNano()%1000000)
	player, _ := w.player(name)
	other, _ := w.player("X" + name)
	p := w.platform()
	user, thief := "id-user-"+name, "id-thief-"+name

	w.save("Not linked yet", w.has(w.open(user, "me"), "not linked"))
	w.save("Need help?", w.has(w.open(user, "help"), "not linked"))
	first := w.save("Step 1 · platform", w.has(w.open(user, "link"), "Step 1 of 2"))
	form := w.press(user, first.button(t, identityPlatform(p)))
	if form.kind != replyModal {
		t.Fatal("no form")
	}
	w.has(w.find(user, p, "not a name!!"), "isn't a")
	w.save("Player not found", w.has(w.find(user, p, "Nobody_"+name[len(name)-5:]), "not found"))
	found := w.save("Is this you?", w.has(w.find(user, p, strings.ToLower(name)), "Is this you?", name))
	guild, _ := w.gameContext(w.f)
	if l, _ := w.a.Identities.IdentityLink(context.Background(), guild, user); l != nil {
		t.Fatal("a name match linked the account")
	}
	yes := found.button(t, "Yes, link me")
	w.has(w.press(user, yes), "0 of 5 minutes")
	w.played(player, 3*time.Minute+50*time.Second)
	short := w.save("Not enough time yet", w.has(w.press(user, yes), "Play a little longer", "3 of 5 minutes"))
	if l, _ := w.a.Identities.IdentityLink(context.Background(), guild, user); l != nil {
		t.Fatal("linked before the time was played")
	}
	w.played(player, 5*time.Minute)
	w.has(w.press(user, short.button(t, "Link me")), "Linked", name)
	w.has(w.press(user, yes), "Linked", name) // pressed again: the same answer
	card := w.save("Identity card", w.has(w.open(user, "me"), "✅ **Linked**", "Stats"))
	if len(card.data.Files) != 1 {
		t.Fatal("no card picture")
	}
	manage := w.save("Manage account", w.has(w.press(user, card.button(t, "Manage Account")), "Linked by name and playtime", identityReference(player), "Communities"))
	w.save("After a sync", w.has(w.press(user, manage.button(t, "Sync and repair")), "Synced", "Verified role given"))
	w.save("Recent changes", w.has(w.press(user, manage.button(t, "Recent changes")), "Linked"))
	for _, pr := range identityProblems {
		w.press(user, identityID(moduleModeUpdate, "why"), pr.key)
		w.press(thief, identityID(moduleModeUpdate, "why"), pr.key)
	}
	w.save("Help: role missing", w.press(user, identityID(moduleModeUpdate, "why"), "role"))

	// Someone else holds the player: only staff can move it, and the holder is never named.
	claimed := w.has(w.find(thief, p, name), "linked to another member")
	if strings.Contains(claimed.text(), user) {
		t.Fatal("the holder is named")
	}
	w.has(w.press(thief, yes), "linked to another member") // a button from before it was taken
	if l, _ := w.a.Identities.IdentityLink(context.Background(), guild, thief); l != nil {
		t.Fatal("took a player from someone else")
	}
	w.has(w.press(thief, claimed.button(t, "Ask staff")), "With the staff")
	w.wait(func() bool { w.mu.Lock(); defer w.mu.Unlock(); return len(w.staff) == 1 })
	w.save("Waiting for staff", w.has(w.open(thief, "link"), "With the staff"))
	w.mu.Lock()
	m := w.staff[0]
	w.mu.Unlock()
	staffCard := w.save("Staff review card", moduleReply{replyUpdate, &discordgo.InteractionResponseData{Embeds: m.Embeds, Components: m.Components}})
	yes = staffCard.button(t, "Approve")
	w.has(w.press("id-nobody", yes), "permission")
	if r := w.raw(thief, "", discordgo.InteractionMessageComponent, discordgo.MessageComponentInteractionData{CustomID: yes}, asStaff); !strings.Contains(r.text(), "Someone else on staff") {
		t.Fatal(r.text())
	}
	w.save("Staff review, approved", w.has(w.raw("id-staff", "", discordgo.InteractionMessageComponent, discordgo.MessageComponentInteractionData{CustomID: yes}, asStaff), "approved"))
	w.has(w.raw("id-staff", "", discordgo.InteractionMessageComponent, discordgo.MessageComponentInteractionData{CustomID: yes}, asStaff), "closed")
	w.has(w.open(user, "me"), "not linked")
	w.wait(func() bool { w.mu.Lock(); defer w.mu.Unlock(); return len(w.dms) >= 2 })
	for _, d := range w.dms {
		if strings.HasPrefix(d, user+"|") && strings.Contains(d, thief) {
			t.Fatal("the message to the old holder names the claimant")
		}
	}

	// Unlink from an old message about a different player does nothing.
	ask := w.save("Unlink, asked first", w.has(w.raw(thief, "bye", discordgo.InteractionApplicationCommand, discordgo.ApplicationCommandInteractionData{Name: "unlink"}), "Nothing is deleted"))
	w.has(w.press(thief, identityID(moduleModeUpdate, "byeok", other)), "")
	if l, _ := w.a.Identities.IdentityLink(context.Background(), guild, thief); l == nil {
		t.Fatal("an old button unlinked the account")
	}
	w.save("Unlinked", w.has(w.press(thief, ask.button(t, "Yes, unlink")), "Unlinked"))

	// Forged and stale IDs.
	for _, id := range []string{"champion:id:u:start", "champion:id:u:start:0:" + p, "champion:id:u:start:x:XBOX9", "champion:id:p:yes:1", "champion:id:u:nope", "champion:id:", "champion:id:u:pass:99999999", "champion:id:u:pick:" + p + ":99999999", "champion:id:u:ask:1"} {
		w.press("id-forger", id)
	}

	// The switch off: the panel is the old one again, and the old buttons are not taken over.
	if _, on := w.a.identityPanel(guild); !on {
		t.Fatal("no panel")
	}
	panel := identityPanelContent()
	w.save("Public panel", moduleReply{replyPrivate, &discordgo.InteractionResponseData{Embeds: []*discordgo.MessageEmbed{panel.Embed}, Components: panel.Components}})
	w.saved[len(w.saved)-1]["file"] = panel.Files[0].Data
	w.check(moduleReply{replyPrivate, &discordgo.InteractionResponseData{Embeds: []*discordgo.MessageEmbed{panel.Embed}, Components: panel.Components}})
	w.flags.rows = nil
	_ = w.a.FeatureFlags.Refresh(context.Background())
	if _, on := w.a.identityPanel(guild); on {
		t.Fatal("the new panel stays without the switch")
	}
	w.has(w.open(user, "link"), "isn't in use")

	if path := os.Getenv("IDENTITY_PREVIEW_OUT"); path != "" {
		b, _ := json.Marshal(w.saved)
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestIdentityStaffChannelMissing(t *testing.T) {
	w := newIdentityAppWorld(t)
	name := fmt.Sprintf("Solo%d", time.Now().UnixNano()%1000000)
	id, _ := w.player(name)
	user := "id-solo-" + name
	w.has(w.press(user, identityID(moduleModeUpdate, "ask", id, w.platform())), "can't be reached")
	guild, _ := w.gameContext(w.f)
	if o, _ := w.a.Identity.Overview(context.Background(), guild, user); o.Review != nil {
		t.Fatal("a request nobody can see stays open")
	}
}

func TestIdentityAPI(t *testing.T) {
	w := newIdentityAppWorld(t)
	name := fmt.Sprintf("Api%d", time.Now().UnixNano()%1000000)
	id, dayz := w.player(name)
	user := fmt.Sprintf("%d", 100000000000000000+time.Now().UnixNano()%100000000000000000)
	syncUser(t, w.a, user, "api")
	// The fixture's Discord server ID isn't a real one; the route only takes real ones.
	snow := fmt.Sprint(200000000000000000 + time.Now().UnixNano()%100000000000000000)
	for _, table := range []string{"guilds"} {
		if _, err := w.a.DB.Pool.Exec(context.Background(), `UPDATE `+table+` SET discord_guild_id=$1 WHERE discord_guild_id=$2`, snow, w.f.DiscordGuildID); err != nil {
			t.Fatal(err)
		}
	}
	w.f.DiscordGuildID = snow
	get := func(actor, q string) map[string]any {
		return w.expect(w.do("GET", "/api/saas/player/identity"+q, actor, nil), 200, "identity").JSON(t)
	}
	q := "?discordGuildId=" + w.f.DiscordGuildID
	if c := get(user, q)["community"].(map[string]any); c["state"] != "UNLINKED" || c["guided"] != true {
		t.Fatal(c)
	}
	w.a.identityMember = func(string, string) bool { return false }
	if c := get(user, q)["community"]; c != nil {
		t.Fatal("a non-member sees the community", c)
	}
	w.expect(w.do("GET", "/api/saas/player/identity?discordGuildId=x'", user, nil), 400, "bad id")
	w.press(user, identityID(moduleModeUpdate, "start", id, w.platform()))
	links := get(user, "")["links"].([]any)
	if len(links) != 0 {
		t.Fatal(links)
	}
	w.played(id, 6*time.Minute)
	w.press(user, identityID(moduleModeUpdate, "start", id, w.platform()))
	links = get(user, "")["links"].([]any)
	if len(links) != 1 {
		t.Fatal(links)
	}
	l := links[0].(map[string]any)
	if l["gamertag"] != name || l["method"] != "" || l["ownershipShown"] != false {
		t.Fatal(l)
	}
	if raw, _ := json.Marshal(links); strings.Contains(string(raw), dayz) {
		t.Fatal("the DayZ ID is exposed")
	}
	if other := get(w.f.OwnerDiscordID, "")["links"].([]any); len(other) != 0 {
		t.Fatal("somebody else's link", other)
	}
	w.expect(w.do("POST", "/api/saas/player/identity/sync", user, map[string]any{"discordGuildId": w.f.DiscordGuildID}), 200, "sync")
	w.expect(w.do("POST", "/api/saas/player/identity/sync", w.f.OwnerDiscordID, map[string]any{"discordGuildId": w.f.DiscordGuildID}), 409, "sync of nobody")
	if n := w.expect(w.do("POST", "/api/saas/player/identity/unlink", user, nil), 200, "unlink").JSON(t)["unlinked"]; n != float64(1) {
		t.Fatal(n)
	}
	if left := get(user, "")["links"].([]any); len(left) != 0 {
		t.Fatal(left)
	}
}
