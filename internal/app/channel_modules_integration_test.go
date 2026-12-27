//go:build integration

package app

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/bounties"
	"github.com/yourname/dayz-killfeed/internal/channelmodules"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/economy"
	"github.com/yourname/dayz-killfeed/internal/entitlements"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The official channels against a real database and a Discord made of memory: nothing here
// reaches the network.

// moduleMessages is Discord's side of the panels.
type moduleMessages struct {
	mu    sync.Mutex
	seq   int
	msgs  map[string]*discordgo.Message // "<channel>|<message>"
	fail  map[string]error
	sends int
	edits int
}

func (d *moduleMessages) gone() error { return p21DiscordRefusal(404, discordgo.ErrCodeUnknownMessage) }

func (d *moduleMessages) ChannelMessageSendComplex(ch string, e *discordgo.MessageEmbed, c []discordgo.MessageComponent) (*discordgo.Message, error) {
	return d.ChannelMessageSendEmbeds(ch, []*discordgo.MessageEmbed{e}, c)
}

func (d *moduleMessages) ChannelMessageSendEmbeds(ch string, e []*discordgo.MessageEmbed, c []discordgo.MessageComponent) (*discordgo.Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.fail[ch]; err != nil {
		return nil, err
	}
	d.seq++
	d.sends++
	m := &discordgo.Message{ID: fmt.Sprintf("m-%d", d.seq), ChannelID: ch, Embeds: e, Components: c}
	d.msgs[ch+"|"+m.ID] = m
	return m, nil
}

func (d *moduleMessages) ChannelMessageEditComplex(ch, id string, e *discordgo.MessageEmbed, c []discordgo.MessageComponent) (*discordgo.Message, error) {
	return d.ChannelMessageEditEmbeds(ch, id, []*discordgo.MessageEmbed{e}, c)
}

func (d *moduleMessages) ChannelMessageEditEmbeds(ch, id string, e []*discordgo.MessageEmbed, c []discordgo.MessageComponent) (*discordgo.Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.fail[ch]; err != nil {
		return nil, err
	}
	m := d.msgs[ch+"|"+id]
	if m == nil {
		return nil, d.gone()
	}
	d.edits++
	m.Embeds, m.Components = e, c
	return m, nil
}

func (d *moduleMessages) ChannelMessage(ch, id string) (*discordgo.Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if m := d.msgs[ch+"|"+id]; m != nil {
		return m, nil
	}
	return nil, d.gone()
}

func (d *moduleMessages) ChannelMessageDelete(ch, id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.msgs, ch+"|"+id)
	return nil
}

func (d *moduleMessages) in(ch string) []*discordgo.Message {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []*discordgo.Message
	for _, m := range d.msgs {
		if m.ChannelID == ch {
			out = append(out, m)
		}
	}
	return out
}

type moduleWorld struct {
	*factionWorld
	disc *fakeDiscordVerifier
	msgs *moduleMessages
	bot  *moduleBounties
	// later receives a picture that was ready only after the answer.
	later func([]*discordgo.MessageEmbed, *discordgo.File)
}

type moduleBounties struct{ events []bounties.Event }

func (b *moduleBounties) Notify(e bounties.Event) { b.events = append(b.events, e) }

func newModuleWorld(t *testing.T) *moduleWorld {
	w := newFactionWorld(t)
	a, pool := w.a, w.a.DB.Pool
	a.Links = repository.NewLinkRepository(pool)
	a.Stats = repository.NewStatsRepository(pool)
	a.Upgrades = repository.NewUpgradeRepository(pool)
	a.Challenges = repository.NewChallengeRepository(pool)
	a.Territory = repository.NewTerritoryRepository(pool)
	a.Wars = repository.NewPostgresWarRepository(pool)
	a.HubMembership = repository.NewFactionHubMembershipRepository(pool)
	a.Bounties = repository.NewBountyRepository(pool)
	a.BountyService = bounties.NewService(a.Bounties, nil)
	bot := &moduleBounties{}
	a.BountyService.SetNotifier(bot)
	a.ChannelModules = repository.NewChannelModuleRepository(pool)
	a.Economy = repository.NewEconomyRepository(pool)
	a.EconomyChannels = repository.NewEconomyChannelsRepository(pool)
	a.GuildRoutePanels = repository.NewGuildRoutePanelRepository(pool)
	msgs := &moduleMessages{msgs: map[string]*discordgo.Message{}, fail: map[string]error{}}
	a.moduleBoards = newModuleBoards(a, discord.NewRoutePanels(msgs, discord.NewRoutePanelStore(a.GuildRoutePanels)))
	a.moduleBoards.gap = 0
	for method, h := range map[string]func(http.ResponseWriter, *http.Request){
		"GET ": a.handleModules, "POST /setup": a.handleModulesSetup, "POST /repair": a.handleModulesRepair, "PUT /settings": a.handleModuleSettings,
		"PUT /{type}": a.handleModuleUpdate, "POST /{type}/refresh": a.handleModuleRefresh, "GET /{type}/preview": a.handleModulePreview} {
		verb, tail, _ := strings.Cut(method, " ")
		a.HTTPServer.Handle(verb+" /api/saas/organizations/{organizationID}/installations/{installationID}/channels/modules"+tail, h)
	}
	return &moduleWorld{factionWorld: w, disc: a.saasDiscordVerifier.(*fakeDiscordVerifier), msgs: msgs, bot: bot}
}

func (w *moduleWorld) url(f installationFixture, tail string) string {
	return fmt.Sprintf("/api/saas/organizations/%d/installations/%d/channels/modules%s", f.OrgID, f.InstallationID, tail)
}

func allModuleKeys() []string {
	var out []string
	for _, t := range channelmodules.Types {
		out = append(out, t.Key)
	}
	return out
}

// setup switches every official channel on.
func (w *moduleWorld) setup(f installationFixture) map[string]any {
	w.t.Helper()
	return w.expect(w.do("POST", w.url(f, "/setup"), f.OwnerDiscordID, map[string]any{"types": allModuleKeys()}), 200, "setup").JSON(w.t)
}

func moduleStates(m map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, s := range m["sections"].([]any) {
		for _, c := range s.(map[string]any)["channels"].([]any) {
			cm := c.(map[string]any)
			out[cm["type"].(string)] = cm
		}
	}
	return out
}

func moduleResults(m map[string]any) map[string]string {
	out := map[string]string{}
	list, _ := m["results"].([]any)
	for _, r := range list {
		rm := r.(map[string]any)
		out[rm["type"].(string)] = rm["outcome"].(string)
	}
	return out
}

func (w *moduleWorld) state(f installationFixture, typ string) map[string]any {
	w.t.Helper()
	return moduleStates(w.expect(w.do("GET", w.url(f, ""), f.OwnerDiscordID, nil), 200, "overview").JSON(w.t))[typ]
}

func (w *moduleWorld) server(f installationFixture) int64 { _, s := w.gameContext(f); return s }

type moduleReply struct {
	kind string
	data *discordgo.InteractionResponseData
}

func (r moduleReply) text() string {
	out := r.data.Content
	for _, e := range r.data.Embeds {
		out += "\n" + e.Title + "\n" + e.Description
		for _, f := range e.Fields {
			out += "\n" + f.Name + ": " + f.Value
		}
	}
	return out
}

// button returns the custom ID of the button or menu with the label.
func (r moduleReply) button(t *testing.T, label string) string {
	t.Helper()
	for _, row := range r.data.Components {
		for _, c := range row.(discordgo.ActionsRow).Components {
			switch c := c.(type) {
			case discordgo.Button:
				if strings.HasPrefix(c.Label, label) {
					return c.CustomID
				}
			case discordgo.SelectMenu:
				if strings.HasPrefix(c.Placeholder, label) {
					return c.CustomID
				}
			}
		}
	}
	t.Fatalf("no %q in reply %q", label, r.text())
	return ""
}

var factionTagText = regexp.MustCompile(`\\?\[[A-Z0-9]+\\?\]`)

// checkModuleMessage holds a message to Discord's limits, the design rules and the action table.
func checkModuleMessage(t *testing.T, where string, embeds []*discordgo.MessageEmbed, rows []discordgo.MessageComponent) {
	t.Helper()
	total := 0
	for _, e := range embeds {
		// A faction's tag is the players' own spelling, not Champion shouting.
		plain := *e
		plain.Title = factionTagText.ReplaceAllString(e.Title, "")
		for _, problem := range presentation.CheckEmbed(&plain) {
			t.Errorf("%s: %s", where, problem)
		}
		total += presentation.EmbedLength(e)
		if len([]rune(e.Description)) > presentation.LimitDescription || len([]rune(e.Title)) > presentation.LimitTitle || len(e.Fields) > presentation.LimitFields {
			t.Errorf("%s: an embed is over a limit", where)
		}
	}
	if total > presentation.LimitTotal || len(rows) > 5 {
		t.Errorf("%s: %d characters, %d rows", where, total, len(rows))
	}
	seen := map[string]bool{}
	for _, row := range rows {
		cells := row.(discordgo.ActionsRow).Components
		if len(cells) == 0 || len(cells) > 5 {
			t.Errorf("%s: a row of %d", where, len(cells))
		}
		for _, c := range cells {
			id := ""
			switch c := c.(type) {
			case discordgo.Button:
				id = c.CustomID
				if len([]rune(c.Label)) > 80 {
					t.Errorf("%s: long label %q", where, c.Label)
				}
				if c.Style == discordgo.LinkButton {
					continue
				}
			case discordgo.SelectMenu:
				id = c.CustomID
				if len(c.Options) > 25 || len(cells) != 1 {
					t.Errorf("%s: bad menu %s", where, id)
				}
			}
			if id == "" || len(id) > 100 || seen[id] {
				t.Errorf("%s: bad custom id %q", where, id)
			}
			seen[id] = true
			if strings.HasPrefix(id, modulePrefix) {
				parts := strings.Split(strings.TrimPrefix(id, modulePrefix), ":")
				if act, ok := moduleActions[parts[1]]; !ok || act.mode != parts[0] {
					t.Errorf("%s: %s has no action", where, id)
				}
			}
		}
	}
}

func interactionID(at time.Time) string {
	return fmt.Sprint((at.UnixMilli()-1420070400000)<<22 + time.Now().UnixNano()%4000000)
}

type pressOpt func(*discordgo.InteractionCreate)

func asStaff(i *discordgo.InteractionCreate) { i.Member.Permissions = discordgo.PermissionManageServer }

func (w *moduleWorld) send(f installationFixture, user string, typ discordgo.InteractionType, data discordgo.InteractionData, opts []pressOpt) moduleReply {
	w.t.Helper()
	i := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{ID: interactionID(time.Now()), GuildID: f.DiscordGuildID, Type: typ, Data: data,
		Member: &discordgo.Member{User: &discordgo.User{ID: user, Username: "name-" + user}}}}
	for _, o := range opts {
		o(i)
	}
	var got []moduleReply
	w.a.runModulePress(i, w.later, func(kind string, d *discordgo.InteractionResponseData) { got = append(got, moduleReply{kind, d}) })
	if len(got) != 1 {
		w.t.Fatalf("%d replies, want 1", len(got))
	}
	if got[0].kind != replyModal {
		checkModuleMessage(w.t, "reply", got[0].data.Embeds, got[0].data.Components)
		if strings.TrimSpace(got[0].text()) == "" {
			w.t.Errorf("an empty reply")
		}
	}
	return got[0]
}

func (w *moduleWorld) press(f installationFixture, user, id string, values []string, opts ...pressOpt) moduleReply {
	w.t.Helper()
	return w.send(f, user, discordgo.InteractionMessageComponent, discordgo.MessageComponentInteractionData{CustomID: id, Values: values}, opts)
}

func (w *moduleWorld) submit(f installationFixture, user, action string, fields map[string]string, opts ...pressOpt) moduleReply {
	w.t.Helper()
	var rows []discordgo.MessageComponent
	for id, v := range fields {
		rows = append(rows, &discordgo.ActionsRow{Components: []discordgo.MessageComponent{&discordgo.TextInput{CustomID: id, Value: v}}})
	}
	return w.send(f, user, discordgo.InteractionModalSubmit, discordgo.ModalSubmitInteractionData{CustomID: moduleID(moduleModePrivate, action, w.server(f)), Components: rows}, opts)
}

func (w *moduleWorld) id(f installationFixture, action string, args ...any) string {
	w.t.Helper()
	act, ok := moduleActions[action]
	if !ok {
		w.t.Fatalf("no action %s", action)
	}
	return moduleID(act.mode, action, w.server(f), args...)
}

func (w *moduleWorld) says(r moduleReply, want string) moduleReply {
	w.t.Helper()
	if !strings.Contains(r.text(), want) {
		w.t.Fatalf("reply %q does not say %q", r.text(), want)
	}
	return r
}

// panel is the current message of a type's channel.
func (w *moduleWorld) panel(f installationFixture, typ string) moduleReply {
	w.t.Helper()
	w.a.moduleBoards.SyncInstallation(context.Background(), f.InstallationID, map[string]bool{typ: true})
	ch, _ := w.state(f, typ)["channelId"].(string)
	got := w.msgs.in(ch)
	if len(got) != 1 {
		w.t.Fatalf("%s: %d messages in its channel, want 1", typ, len(got))
	}
	checkModuleMessage(w.t, typ, got[0].Embeds, got[0].Components)
	return moduleReply{"panel", &discordgo.InteractionResponseData{Embeds: got[0].Embeds, Components: got[0].Components}}
}

func (w *moduleWorld) balance(f installationFixture, player int64) int64 {
	w.t.Helper()
	b, err := w.a.EconomyService.Balance(context.Background(), w.guildOf(f), player)
	if err != nil {
		w.t.Fatal(err)
	}
	return b
}

func (w *moduleWorld) fund(f installationFixture, player, amount int64) {
	w.t.Helper()
	if _, err := w.a.EconomyService.AdminCredit(context.Background(), economy.Request{GuildID: w.guildOf(f), PlayerID: player, Amount: amount, ReferenceID: fmt.Sprintf("t-%d", time.Now().UnixNano()), Actor: "test"}); err != nil {
		w.t.Fatal(err)
	}
}

// --- setup, repair and the dashboard -------------------------------------------------------------

func TestModuleSetupCreatesEverythingOncePostgres(t *testing.T) {
	w := newModuleWorld(t)
	got := w.setup(w.a1)
	for key, outcome := range moduleResults(got) {
		if outcome != moduleCreated {
			t.Errorf("%s: %s", key, outcome)
		}
	}
	cats, texts := 0, 0
	for _, ch := range w.disc.channels[w.a1.DiscordGuildID] {
		if ch.Type == discordgo.ChannelTypeGuildCategory {
			cats++
		} else {
			texts++
		}
	}
	if cats != 3 || texts != 18 {
		t.Fatalf("%d categories and %d channels, want 3 and 18", cats, texts)
	}
	for key, c := range moduleStates(got) {
		want := moduleStatusOperational
		if key == channelmodules.DailyRewards {
			want = moduleStatusConfiguration // no amount is set
		}
		if c["status"] != want {
			t.Errorf("%s: %v (%v), want %s", key, c["status"], c["detail"], want)
		}
		w.panel(w.a1, key)
	}
	sends := w.msgs.sends
	for key, outcome := range moduleResults(w.setup(w.a1)) {
		if outcome != moduleKept {
			t.Errorf("second run %s: %s", key, outcome)
		}
	}
	if len(w.disc.channels[w.a1.DiscordGuildID]) != 21 || w.msgs.sends != sends {
		t.Fatalf("a second run made something new: %d channels, %d messages", len(w.disc.channels[w.a1.DiscordGuildID]), w.msgs.sends-sends)
	}
	// Another organization sees and changes nothing of it.
	w.expect(w.do("GET", w.url(w.a1, ""), w.b1.OwnerDiscordID, nil), 403, "foreign read")
	w.expect(w.do("POST", w.url(w.a1, "/repair"), w.member, map[string]any{}), 403, "member repair")
	if s := w.state(w.b1, channelmodules.Bank); s["status"] != moduleStatusOff {
		t.Fatalf("org B: %v", s)
	}
}

func TestModuleRepairPostgres(t *testing.T) {
	w := newModuleWorld(t)
	f := w.a1
	w.setup(f)
	guild := f.DiscordGuildID
	id := func(typ string) string { return w.state(f, typ)["channelId"].(string) }
	bank, rich, wars, rosters := id(channelmodules.Bank), id(channelmodules.RichList), id(channelmodules.WarDeclarations), id(channelmodules.FactionRosters)
	// The owner deletes the bank channel, renames the rich list, deletes the war panel, and turns
	// the rosters' permissions off.
	kept := w.disc.channels[guild][:0]
	for _, ch := range w.disc.channels[guild] {
		if ch.ID == rich {
			ch.Name = "top-money"
		}
		if ch.ID != bank {
			kept = append(kept, ch)
		}
	}
	w.disc.channels[guild] = kept
	for _, m := range w.msgs.in(wars) {
		_ = w.msgs.ChannelMessageDelete(wars, m.ID)
	}
	w.disc.channelFound[guild+"|"+rosters], w.disc.missing[guild+"|"+rosters] = true, []string{"Send Messages"}
	if s := w.state(f, channelmodules.Bank); s["status"] != moduleStatusMissing {
		t.Fatalf("bank: %v", s)
	}
	if s := w.state(f, channelmodules.FactionRosters); s["status"] != moduleStatusPermissions {
		t.Fatalf("rosters: %v", s)
	}
	got := w.expect(w.do("POST", w.url(f, "/repair"), f.OwnerDiscordID, map[string]any{}), 200, "repair").JSON(t)
	res := moduleResults(got)
	if res[channelmodules.Bank] != moduleCreated || res[channelmodules.RichList] != moduleKept || res[channelmodules.WarDeclarations] != moduleKept {
		t.Fatalf("results %v", res)
	}
	if n := len(w.msgs.in(wars)); n != 1 {
		t.Fatalf("war panel: %d messages after repair, want 1", n)
	}
	if moduleStates(got)[channelmodules.RichList]["channelName"] != "top-money" {
		t.Fatal("a renamed channel was not kept")
	}
	// Repairing one channel leaves the others alone.
	channels := len(w.disc.channels[guild])
	one := moduleResults(w.expect(w.do("POST", w.url(f, "/repair"), f.OwnerDiscordID, map[string]any{"types": []string{"bank"}}), 200, "repair one").JSON(t))
	if len(one) != 1 || one["bank"] != moduleKept || len(w.disc.channels[guild]) != channels {
		t.Fatalf("repair one: %v", one)
	}
	w.expect(w.do("POST", w.url(f, "/repair"), f.OwnerDiscordID, map[string]any{"types": []string{"nonsense"}}), 400, "unknown type")
}

func TestModuleAdoptionAndChoicePostgres(t *testing.T) {
	w := newModuleWorld(t)
	f := w.a1
	make := func(name string, typ discordgo.ChannelType) string {
		ch, _ := w.disc.createFakeChannel(f.DiscordGuildID, name, typ, "")
		return ch.ID
	}
	bank := make("🏦┃Bank", discordgo.ChannelTypeGuildText)
	make("bounties", discordgo.ChannelTypeGuildText)
	make("🎯・Bounties", discordgo.ChannelTypeGuildText)
	voice := make("rich-list", discordgo.ChannelTypeGuildVoice)
	other := make("general", discordgo.ChannelTypeGuildText)
	got := w.expect(w.do("POST", w.url(f, "/setup"), f.OwnerDiscordID, map[string]any{"types": []string{"bank", "bounties", "rich_list"}}), 200, "setup").JSON(t)
	res := moduleResults(got)
	if res["bank"] != moduleAdopted || res["bounties"] != moduleAmbiguous || res["rich_list"] != moduleCreated {
		t.Fatalf("results %v", res)
	}
	st := moduleStates(got)
	if st["bank"]["channelId"] != bank || st["rich_list"]["channelId"] == voice || st["bounties"]["status"] != moduleStatusConfiguration {
		t.Fatalf("states %v", st)
	}
	// The owner chooses; a voice channel, a foreign channel and a used one are refused.
	put := func(typ string, body map[string]any) *apiResult {
		return w.do("PUT", w.url(f, "/"+typ), f.OwnerDiscordID, body)
	}
	w.expect(put("bounties", map[string]any{"channelId": voice}), 400, "voice")
	foreign, _ := w.disc.createFakeChannel(w.b1.DiscordGuildID, "x", discordgo.ChannelTypeGuildText, "")
	w.expect(put("bounties", map[string]any{"channelId": foreign.ID}), 400, "foreign")
	w.expect(put("rich_list", map[string]any{"channelId": bank}), 400, "used")
	w.expect(put("bounties", map[string]any{"channelId": other}), 200, "choose")
	if n := len(w.msgs.in(other)); n != 1 {
		t.Fatalf("%d panels in the chosen channel", n)
	}
	// Moving the bank takes its panel along; switching it off removes the panel, not the channel.
	w.expect(put("bank", map[string]any{"channelId": make("vault", discordgo.ChannelTypeGuildText)}), 200, "move")
	if len(w.msgs.in(bank)) != 0 {
		t.Fatal("the old panel stayed")
	}
	moved := w.state(f, "bank")["channelId"].(string)
	before := len(w.disc.channels[f.DiscordGuildID])
	w.expect(put("bank", map[string]any{"enabled": false}), 200, "off")
	if len(w.msgs.in(moved)) != 0 || len(w.disc.channels[f.DiscordGuildID]) != before || len(w.disc.deletedChannels) != 0 {
		t.Fatal("switching off must remove only the panel")
	}
	w.says(w.press(f, w.players[0], moduleID("p", "richme", w.server(w.b1)), nil), "isn't switched on")
}

func TestModuleConcurrentSetupAndRepairPostgres(t *testing.T) {
	w := newModuleWorld(t)
	f := w.a1
	w.expect(w.do("POST", w.url(f, "/setup"), f.OwnerDiscordID, map[string]any{"types": []string{"bank"}}), 200, "first")
	var wg sync.WaitGroup
	for n := 0; n < 6; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tail := "/setup"
			if n%2 == 0 {
				tail = "/repair"
			}
			body := map[string]any{"types": []string{"bank", "rich_list", "economy_guide"}}
			if r := w.do("POST", w.url(f, tail), f.OwnerDiscordID, body); r.Status != 200 && r.Status != 409 {
				t.Errorf("%s: %d %s", tail, r.Status, r.Body)
			}
		}()
	}
	wg.Wait()
	w.setup(f)
	names := map[string]int{}
	for _, ch := range w.disc.channels[f.DiscordGuildID] {
		names[ch.Name]++
	}
	for name, n := range names {
		if n != 1 {
			t.Errorf("%s exists %d times", name, n)
		}
	}
	for _, k := range []string{"bank", "rich_list", "economy_guide"} {
		w.panel(f, k)
	}
}

func TestModuleRestartIsolationAndPlanPostgres(t *testing.T) {
	w := newModuleWorld(t)
	f := w.a1
	w.setup(f)
	sends := w.msgs.sends
	// A restart: a new worker over the same table. Nothing is posted again and the old buttons work.
	w.a.moduleBoards = newModuleBoards(w.a, discord.NewRoutePanels(w.msgs, discord.NewRoutePanelStore(w.a.GuildRoutePanels)))
	w.a.moduleBoards.gap = 0
	w.a.moduleBoards.SyncInstallation(context.Background(), f.InstallationID, nil)
	if w.msgs.sends != sends {
		t.Fatalf("a restart posted %d new messages", w.msgs.sends-sends)
	}
	w.says(w.press(f, w.players[0], w.panel(f, "faction_registration").button(t, "My faction"), nil), "not in a faction")
	// One channel Discord refuses does not stop the others.
	bank := w.state(f, "bank")["channelId"].(string)
	w.msgs.fail[bank] = p21DiscordRefusal(403, discordgo.ErrCodeMissingPermissions)
	for _, m := range w.msgs.in(bank) {
		_ = w.msgs.ChannelMessageDelete(bank, m.ID)
	}
	for _, m := range w.msgs.in(w.state(f, "rich_list")["channelId"].(string)) {
		_ = w.msgs.ChannelMessageDelete(m.ChannelID, m.ID)
	}
	w.a.moduleBoards.SyncInstallation(context.Background(), f.InstallationID, nil)
	if s := w.state(f, "bank"); s["status"] != moduleStatusPanelMissing {
		t.Fatalf("bank: %v", s)
	}
	w.panel(f, "rich_list")
	delete(w.msgs.fail, bank)
	w.expect(w.do("POST", w.url(f, "/bank/refresh"), f.OwnerDiscordID, nil), 200, "refresh")
	w.panel(f, "bank")
	// Enforced plans: what the plan leaves out shows as restricted and its buttons refuse.
	enforcePlanGating(t)
	w.setPlan(f, entitlements.PlanSurvivor)
	restricted := 0
	for key, s := range moduleStates(w.expect(w.do("GET", w.url(f, ""), f.OwnerDiscordID, nil), 200, "read").JSON(t)) {
		if s["status"] == moduleStatusPlan {
			restricted++
			if r := w.do("PUT", w.url(f, "/"+key), f.OwnerDiscordID, map[string]any{"enabled": true}); r.Status == 200 {
				t.Errorf("%s could be switched on without the plan", key)
			}
		}
	}
	if restricted != 7 {
		t.Fatalf("%d channels are restricted on the lowest plan, want the seven economy channels", restricted)
	}
	w.says(w.press(f, w.players[0], w.id(f, "sendold"), nil), "isn't switched on")
}

func TestModuleTwoServersShareChannelsPostgres(t *testing.T) {
	w := newModuleWorld(t)
	f := w.a1
	w.setup(f)
	second := w.secondInstallation(f)
	got := w.setup(second)
	for key, outcome := range moduleResults(got) {
		if outcome != moduleAdopted {
			t.Errorf("%s: %s, want the first server's channel", key, outcome)
		}
	}
	for typ, want := range map[string]int{"bank": 1, "faction_rosters": 2} {
		ch := w.state(f, typ)["channelId"].(string)
		if n := len(w.msgs.in(ch)); n != want {
			t.Errorf("%s: %d panels for two servers, want %d", typ, n, want)
		}
	}
}

func TestModulePreviewAndSettingsPostgres(t *testing.T) {
	w := newModuleWorld(t)
	f := w.a1
	for _, key := range allModuleKeys() {
		p := w.expect(w.do("GET", w.url(f, "/"+key+"/preview"), f.OwnerDiscordID, nil), 200, key).JSON(t)
		if len(p["embeds"].([]any)) == 0 {
			t.Errorf("%s: an empty preview", key)
		}
	}
	if w.msgs.sends != 0 || len(w.disc.channels[f.DiscordGuildID]) != 0 {
		t.Fatal("a preview reached Discord")
	}
	put := func(body any) *apiResult { return w.do("PUT", w.url(f, "/settings"), f.OwnerDiscordID, body) }
	eco := map[string]any{"transferMin": 10, "transferMax": 500, "transferDailyLimit": 800, "playerBounties": true, "bountyMin": 50, "bountyMax": 0, "bountyDays": 3}
	w.expect(put(map[string]any{"factions": map[string]any{"registrationApproval": true, "rankingMetric": "KD"}, "economy": eco}), 200, "save")
	eco["transferMin"] = 0
	w.expect(put(map[string]any{"economy": eco}), 400, "zero minimum")
	w.expect(put(map[string]any{"factions": map[string]any{"rankingMetric": "LUCK"}}), 400, "metric")
	w.expect(w.do("PUT", w.url(f, "/settings"), w.member, map[string]any{"economy": eco}), 403, "member")
}
