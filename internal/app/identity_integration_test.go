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

// gestures makes the member's open check in the game, through the same path as the log.
func (w *identityWorld) gestures(user, dayz string, n int) {
	w.t.Helper()
	guild, server := w.gameContext(w.f)
	c, err := w.a.Identities.LatestChallenge(context.Background(), guild, user)
	if err != nil || c == nil {
		w.t.Fatal(c, err)
	}
	for i := c.StepIndex; i < n; i++ {
		w.a.ObserveEmote(killfeed.EmoteObservation{GuildID: guild, ServerID: server, DayZID: dayz, Emote: c.Steps[i], At: c.CreatedAt.Add(time.Duration(i+1) * time.Second)})
	}
	w.wait(func() bool {
		got, _ := w.a.Identities.LatestChallenge(context.Background(), guild, user)
		return got.StepIndex >= n || got.Status != linking.ChallengeOpen
	})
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

// shiftCheck moves a member's latest check in time, as if they had started it earlier or later.
func (w *identityWorld) shiftCheck(user string, by time.Duration) {
	w.t.Helper()
	if _, err := w.a.DB.Pool.Exec(context.Background(), `UPDATE identity_challenges SET created_at=created_at+make_interval(secs => $2), expires_at=expires_at+make_interval(secs => $2), last_step_at=last_step_at+make_interval(secs => $2) WHERE id=(SELECT max(id) FROM identity_challenges WHERE discord_user_id=$1)`, user, by.Seconds()); err != nil {
		w.t.Fatal(err)
	}
}

// A check that fails after its message can no longer change is told by direct message.
func TestIdentityLateFailure(t *testing.T) {
	w := newIdentityAppWorld(t)
	name := fmt.Sprintf("Late%d", time.Now().UnixNano()%1000000)
	id, dayz := w.player(name)
	user := "id-late-" + name
	w.has(w.press(user, identityID(moduleModeUpdate, "start", id, w.platform())), "0 of 4")
	guild, server := w.gameContext(w.f)
	c, err := w.a.Identities.LatestChallenge(context.Background(), guild, user)
	if err != nil {
		t.Fatal(err)
	}
	w.a.identity.mu.Lock()
	w.a.identity.live = nil // the 15 minutes Discord allows are over
	w.a.identity.mu.Unlock()
	for n := 0; n < linking.ChallengeMaxWrong; n++ {
		w.a.ObserveEmote(killfeed.EmoteObservation{GuildID: guild, ServerID: server, DayZID: dayz, Emote: c.Steps[1], At: c.CreatedAt.Add(time.Duration(n+1) * time.Second), Logged: true})
	}
	w.wait(func() bool { w.mu.Lock(); defer w.mu.Unlock(); return len(w.dms) == 1 })
	if !strings.Contains(w.dms[0], "didn't pass") {
		t.Fatal(w.dms)
	}
}

func TestIdentityScreens(t *testing.T) {
	w := newIdentityAppWorld(t)
	w.toStaff()
	name := fmt.Sprintf("Raven%d", time.Now().UnixNano()%1000000)
	player, dayz := w.player(name)
	other, otherDayz := w.player("X" + name)
	p := w.platform()
	user, thief := "id-user-"+name, "id-thief-"+name

	w.save("Not linked yet", w.has(w.open(user, "me"), "not linked"))
	w.save("Need help?", w.has(w.open(user, "help"), "not linked"))
	first := w.save("Step 1 · platform", w.has(w.open(user, "link"), "Step 1 of 3"))
	form := w.press(user, first.button(t, identityPlatform(p)))
	if form.kind != replyModal {
		t.Fatal("no form")
	}
	w.has(w.find(user, p, "not a name!!"), "isn't a")
	w.save("Player not found", w.has(w.find(user, p, "Nobody_"+name[len(name)-5:]), "not found"))
	found := w.save("Step 3 · match", w.has(w.find(user, p, strings.ToLower(name)), "Player found", name))
	guild, _ := w.gameContext(w.f)
	if l, _ := w.a.Identities.IdentityLink(context.Background(), guild, user); l != nil {
		t.Fatal("a name match linked the account")
	}
	check := w.has(w.press(user, found.button(t, "Start in-game check")), "0 of 4")
	w.gestures(user, dayz, 2)
	w.save("In-game check, two gestures in", w.has(w.press(user, check.button(t, "Check progress")), "2 of 4"))
	// The time is up while the log is late: the check stays pending instead of starting from nothing.
	w.shiftCheck(user, -40*time.Minute)
	w.save("Time is up, log still late", w.has(w.open(user, "link"), "Waiting for the server", "2 of 4", "Start over"))
	w.has(w.open(user, "help"), "waiting for the server")
	w.shiftCheck(user, -40*time.Minute)
	w.has(w.open(user, "link"), "ran out of time")
	w.shiftCheck(user, 80*time.Minute)
	w.has(w.open(user, "link"), "2 of 4")
	w.gestures(user, dayz, 4)
	w.wait(func() bool { w.mu.Lock(); defer w.mu.Unlock(); return len(w.dms) == 1 && len(w.live) >= 2 })
	w.mu.Lock()
	last := w.live[len(w.live)-1]
	w.mu.Unlock()
	w.check(last)
	w.has(last, "Verified", name)
	card := w.save("Identity card", w.has(w.open(user, "me"), "Verified", "in the game", "Stats"))
	if len(card.data.Files) != 1 {
		t.Fatal("no card picture")
	}
	manage := w.save("Manage account", w.has(w.press(user, card.button(t, "Manage Account")), "Proven in the game", identityReference(player), "Communities"))
	w.save("After a sync", w.has(w.press(user, manage.button(t, "Sync and repair")), "Synced", "Verified role given"))
	w.save("Recent changes", w.has(w.press(user, manage.button(t, "Recent changes")), "Linked"))
	for _, pr := range identityProblems {
		w.press(user, identityID(moduleModeUpdate, "why"), pr.key)
		w.press(thief, identityID(moduleModeUpdate, "why"), pr.key)
	}
	w.save("Help: role missing", w.press(user, identityID(moduleModeUpdate, "why"), "role"))

	// Someone else holds the player: the proof goes to staff, and the holder is never named.
	claimed := w.has(w.find(thief, p, name), "linked to another member")
	if strings.Contains(claimed.text(), user) {
		t.Fatal("the holder is named")
	}
	w.press(thief, claimed.button(t, "Start in-game check"))
	w.gestures(thief, dayz, 4)
	w.wait(func() bool { w.mu.Lock(); defer w.mu.Unlock(); return len(w.staff) == 1 })
	w.save("Waiting for staff", w.has(w.open(thief, "link"), "With the staff"))
	w.mu.Lock()
	m := w.staff[0]
	w.mu.Unlock()
	staffCard := w.save("Staff review card", moduleReply{replyUpdate, &discordgo.InteractionResponseData{Embeds: m.Embeds, Components: m.Components}})
	yes := staffCard.button(t, "Approve")
	w.has(w.press("id-nobody", yes), "permission")
	if r := w.raw(thief, "", discordgo.InteractionMessageComponent, discordgo.MessageComponentInteractionData{CustomID: yes}, asStaff); !strings.Contains(r.text(), "Someone else on staff") {
		t.Fatal(r.text())
	}
	w.save("Staff review, approved", w.has(w.raw("id-staff", "", discordgo.InteractionMessageComponent, discordgo.MessageComponentInteractionData{CustomID: yes}, asStaff), "approved"))
	w.has(w.raw("id-staff", "", discordgo.InteractionMessageComponent, discordgo.MessageComponentInteractionData{CustomID: yes}, asStaff), "closed")
	w.has(w.open(user, "me"), "not linked")
	w.wait(func() bool { w.mu.Lock(); defer w.mu.Unlock(); return len(w.dms) >= 4 })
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
	_ = otherDayz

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
	w.gestures(user, dayz, 4)
	links := get(user, "")["links"].([]any)
	if len(links) != 1 {
		t.Fatal(links)
	}
	l := links[0].(map[string]any)
	if l["gamertag"] != name || l["method"] != "IN_GAME" || l["ownershipShown"] != true {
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
