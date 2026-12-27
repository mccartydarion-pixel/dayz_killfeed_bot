package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/routing"
)

// layoutGuildFake is an in-memory Discord guild for applyChannelLayout.
type layoutGuildFake struct {
	channels      []discord.RawGuildChannel
	private       map[string]bool // category IDs created private
	botMessages   map[string]int  // channel ID -> bot messages present
	starters      map[string]int  // channel ID -> starter cards sent
	starterEmbeds map[string]*discordgo.MessageEmbed
	missing       map[string][]string
	seq           int
	createCalls   int
	listErr       error
	failCreate    string // a text channel name whose creation fails
	// Live checks run concurrently, so these count atomically.
	listCalls   int
	verifyCalls atomic.Int32
	hasCalls    atomic.Int32
}

func newLayoutGuildFake(seed ...discord.RawGuildChannel) *layoutGuildFake {
	return &layoutGuildFake{channels: seed, private: map[string]bool{}, botMessages: map[string]int{}, starters: map[string]int{}, starterEmbeds: map[string]*discordgo.MessageEmbed{}, missing: map[string][]string{}}
}

func (f *layoutGuildFake) ListAllGuildChannels(string) ([]discord.RawGuildChannel, error) {
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]discord.RawGuildChannel(nil), f.channels...), nil
}
func (f *layoutGuildFake) create(name string, t discordgo.ChannelType, parent string) *discord.RawGuildChannel {
	f.seq++
	f.createCalls++
	ch := discord.RawGuildChannel{ID: fmt.Sprintf("new-%d", f.seq), Name: name, Type: t, ParentID: parent}
	f.channels = append(f.channels, ch)
	return &ch
}
func (f *layoutGuildFake) CreateGuildCategory(_, name string) (*discord.RawGuildChannel, error) {
	return f.create(name, discordgo.ChannelTypeGuildCategory, ""), nil
}
func (f *layoutGuildFake) CreatePrivateGuildCategory(_, name string) (*discord.RawGuildChannel, error) {
	ch := f.create(name, discordgo.ChannelTypeGuildCategory, "")
	ch.Private = true
	f.channels[len(f.channels)-1].Private = true
	f.private[ch.ID] = true
	return ch, nil
}
func (f *layoutGuildFake) CreateGuildTextChannel(_, name, parent string) (*discord.RawGuildChannel, error) {
	if f.failCreate == name {
		return nil, errors.New("discord: missing access")
	}
	return f.create(name, discordgo.ChannelTypeGuildText, parent), nil
}
func (f *layoutGuildFake) CreateGuildVoiceCounter(_, name, parent string) (*discord.RawGuildChannel, error) {
	return f.create(name, discordgo.ChannelTypeGuildVoice, parent), nil
}
func (f *layoutGuildFake) Verify(_, channelID string) discord.Verification {
	f.verifyCalls.Add(1)
	for _, ch := range f.channels {
		if ch.ID == channelID {
			return discord.Verification{GuildFound: true, ChannelFound: true, Missing: f.missing[channelID]}
		}
	}
	return discord.Verification{GuildFound: true}
}
func (f *layoutGuildFake) SendChannelEmbed(channelID string, embed *discordgo.MessageEmbed) error {
	f.starterEmbeds[channelID] = embed
	f.starters[channelID]++
	f.botMessages[channelID]++
	return nil
}
func (f *layoutGuildFake) ChannelHasBotMessage(channelID string) (bool, error) {
	f.hasCalls.Add(1)
	return f.botMessages[channelID] > 0, nil
}
func (f *layoutGuildFake) byName(name string) (discord.RawGuildChannel, int) {
	var found discord.RawGuildChannel
	n := 0
	for _, ch := range f.channels {
		if ch.Name == name {
			found = ch
			n++
		}
	}
	return found, n
}

// layoutRoutesFake records route writes.
type layoutRoutesFake struct {
	routes  map[string]string
	deleted []string
	upserts int
}

func (w *layoutRoutesFake) UpsertRoute(_ context.Context, _, _ int64, key, channelID string, managed bool) error {
	if !managed {
		return errors.New("auto-setup routes must be managed")
	}
	w.upserts++
	w.routes[key] = channelID
	return nil
}
func (w *layoutRoutesFake) DeleteRoute(_ context.Context, _, _ int64, key string) error {
	delete(w.routes, key)
	w.deleted = append(w.deleted, key)
	return nil
}
func (w *layoutRoutesFake) existing() []repository.ChannelRoute {
	var out []repository.ChannelRoute
	for k, v := range w.routes {
		out = append(out, repository.ChannelRoute{RouteKey: k, ChannelID: v, ManagedByChampion: true})
	}
	return out
}

func auditProducers() map[string]routeProducer {
	out := map[string]routeProducer{}
	for k, v := range routeProducerAudit {
		out[k] = v
	}
	// The layout fixture has no running Ranked board. Production activates
	// this route only after the panel producer is instantiated.
	out["SERVER_RANKS"] = routeProducer{HealthBlocked, "server ranks board is not running"}
	return out
}

// panelsPosted simulates the panel owners posting into every panel channel.
func panelsPosted(g *layoutGuildFake, w *layoutRoutesFake) func(context.Context) {
	return func(context.Context) {
		for _, key := range []string{"BOUNTY", "HEATMAPS", "SERVER_STATUS", "AUTO_LEADERBOARD", "SERVER_RANKS", "STATS_LEADERBOARDS", "LINK_GAMERTAG"} {
			if ch := w.routes[key]; ch != "" {
				g.botMessages[ch] = 1
			}
		}
	}
}

func runLayout(t *testing.T, g *layoutGuildFake, w *layoutRoutesFake, producers map[string]routeProducer, sync func(context.Context)) *channelLayoutResult {
	t.Helper()
	res, err := applyChannelLayout(context.Background(), g, w, channelLayoutInput{OrganizationID: 1, InstallationID: 2, GuildID: "g", Existing: w.existing(), Producers: producers, SyncPanels: sync})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func report(res *channelLayoutResult, key string) ChannelDestinationReport {
	for _, d := range res.Destinations {
		if d.Key == key {
			return d
		}
	}
	return ChannelDestinationReport{}
}

func TestRouteVocabularyHasNoCasinoAndEveryRouteOneDestination(t *testing.T) {
	seen := map[string]string{}
	for _, d := range championDestinations {
		for _, r := range d.Routes {
			if prev, dup := seen[r]; dup {
				t.Fatalf("route %s mapped to both %s and %s", r, prev, d.Key)
			}
			seen[r] = d.Key
		}
		for _, a := range d.Anchors {
			if seen[a] != d.Key {
				t.Fatalf("anchor %s of %s is not one of its routes", a, d.Key)
			}
		}
	}
	if championRouteKeys["CASINO"] {
		t.Fatal("CASINO must not exist")
	}
	if len(routeProducerAudit) != len(championRouteKeys) {
		t.Fatalf("producer audit covers %d routes, vocabulary has %d", len(routeProducerAudit), len(championRouteKeys))
	}
	for k := range championRouteKeys {
		if _, ok := routeProducerAudit[k]; !ok {
			t.Fatalf("route %s has no audited producer", k)
		}
	}
	want := map[string]string{
		"KILLFEED": "COMBAT_FEED", "PVE_FEED": "PVE_FEED", "HITFEED": "HITFEED", "BOUNTY": "BOUNTIES", "BOUNTY_TRACKING": "BOUNTIES",
		"CONNECTIONS": "CONNECTIONS", "HEATMAPS": "HEATMAPS", "AUTO_LEADERBOARD": "LEADERBOARDS", "SERVER_RANKS": "SERVER_RANKS", "STATS_LEADERBOARDS": "LEADERBOARDS",
		"LINK_GAMERTAG": "PLAYER_LINK", "ECONOMY": "ECONOMY", "SHOP": "ECONOMY", "ADMIN_LOGS": "ADMIN_LOGS", "ADMIN_ALERTS": "ADMIN_LOGS", "BUILD_FEED": "ADMIN_LOGS",
		"SERVER_STATUS": "SERVER_STATUS", "ONLINE_COUNTER": "ONLINE_COUNTER",
	}
	for route, dest := range want {
		if seen[route] != dest {
			t.Fatalf("route %s -> %s, want %s", route, seen[route], dest)
		}
	}
}

func TestPlanChannelLayoutSkipsDestinationsWithoutProducers(t *testing.T) {
	plans := planChannelLayout(auditProducers())
	health := map[string]ChannelHealth{}
	for _, p := range plans {
		health[p.Destination.Key] = p.Health
	}
	for _, key := range []string{"COMBAT_FEED", "PVE_FEED", "HITFEED", "BOUNTIES", "CONNECTIONS", "HEATMAPS", "SERVER_STATUS", "LEADERBOARDS", "PLAYER_LINK", "ECONOMY", "ONLINE_COUNTER", "ADMIN_LOGS"} {
		if health[key] != HealthActive {
			t.Fatalf("%s want ACTIVE, got %s", key, health[key])
		}
	}
	if health["SERVER_RANKS"] != HealthBlocked {
		t.Fatalf("server ranks without a running board must be blocked, got %s", health["SERVER_RANKS"])
	}

	// A source-blocked BUILD_FEED never justifies admin-logs on its own.
	producers := auditProducers()
	producers["ADMIN_LOGS"] = routeProducer{HealthBroken, "down"}
	producers["ADMIN_ALERTS"] = routeProducer{HealthBroken, "down"}
	for _, p := range planChannelLayout(producers) {
		if p.Destination.Key == "ADMIN_LOGS" && p.Health != HealthBroken {
			t.Fatalf("admin-logs with only a blocked source must not be ACTIVE, got %s", p.Health)
		}
	}
}

func TestSetupCreatesServerRanksOnlyWithPanelProducer(t *testing.T) {
	blocked := auditProducers()
	for _, p := range planChannelLayout(blocked) {
		if p.Destination.Key == "SERVER_RANKS" && p.Health != HealthBlocked {
			t.Fatal("server ranks must remain blocked without its panel producer")
		}
	}
	blocked["SERVER_RANKS"] = routeProducer{HealthActive, "test panel producer"}
	g := newLayoutGuildFake()
	w := &layoutRoutesFake{routes: map[string]string{}}
	res := runLayout(t, g, w, blocked, panelsPosted(g, w))
	if route := w.routes["SERVER_RANKS"]; route == "" || report(res, "SERVER_RANKS").Health != HealthActive || g.botMessages[route] == 0 {
		t.Fatalf("server ranks setup did not create a populated route: %+v", report(res, "SERVER_RANKS"))
	}
}

func TestApplyChannelLayoutFreshGuild(t *testing.T) {
	g := newLayoutGuildFake()
	w := &layoutRoutesFake{routes: map[string]string{}}
	res := runLayout(t, g, w, auditProducers(), panelsPosted(g, w))

	for _, cat := range championCategories {
		ch, n := g.byName(cat.Name)
		if n != 1 {
			t.Fatalf("want one %q category, got %d", cat.Name, n)
		}
		if g.private[ch.ID] != cat.Private {
			t.Fatalf("category %q private=%v, want %v", cat.Name, g.private[ch.ID], cat.Private)
		}
	}
	// None of the retired names.
	for _, name := range []string{"casino", "shop", "build-feed", "admin-alerts", "bounty-tracking", "stats-leaderboards", "auto-leaderboard", "death-feed", "pvefeed"} {
		if _, n := g.byName(name); n != 0 {
			t.Fatalf("channel %q must not be created", name)
		}
	}
	adminLogs, _ := g.byName("🛡️・admin-logs")
	staff, _ := g.byName("🔒 CHAMPION • STAFF")
	if adminLogs.ParentID != staff.ID {
		t.Fatal("admin-logs must sit under the private staff category")
	}
	for _, key := range []string{"ADMIN_LOGS", "ADMIN_ALERTS", "BUILD_FEED"} {
		if w.routes[key] != adminLogs.ID {
			t.Fatalf("%s must route to admin-logs, got %q", key, w.routes[key])
		}
	}
	economy, _ := g.byName("💰・economy")
	if w.routes["SHOP"] != economy.ID || w.routes["ECONOMY"] != economy.ID {
		t.Fatal("SHOP and ECONOMY must share the economy channel")
	}
	combat, _ := g.byName("🔫・combat-feed")
	pve, n := g.byName("☠️・pve-feed")
	if n != 1 || pve.ID == combat.ID || w.routes["KILLFEED"] != combat.ID || w.routes["PVE_FEED"] != pve.ID {
		t.Fatal("/setup must route kills and deaths/PvE to separate destinations")
	}
	heat, _ := g.byName("🗺️・heatmaps")
	live, _ := g.byName("🏆 CHAMPION • LIVE")
	if w.routes["HEATMAPS"] != heat.ID || heat.ParentID != live.ID {
		t.Fatal("HEATMAPS must route to the heatmaps channel under LIVE")
	}

	// Every created channel shows Champion content: starter for feeds, the
	// panel for panel channels (no starter on top of it).
	for _, d := range res.Destinations {
		if d.Health == HealthBlocked {
			continue
		}
		if d.Health != HealthActive || d.Checks == nil || !d.Checks.passed() {
			t.Fatalf("%s want ACTIVE with all checks passing, got %+v", d.Key, d)
		}
		wantStarter := destinationByKey(d.Key).Starter != nil
		if d.StarterSent != wantStarter || g.starters[d.ChannelID] != map[bool]int{true: 1, false: 0}[wantStarter] {
			t.Fatalf("%s starterSent=%v starters=%d, want starter=%v", d.Key, d.StarterSent, g.starters[d.ChannelID], wantStarter)
		}
	}
	admin := report(res, "ADMIN_LOGS")
	details := map[string]string{}
	for _, r := range admin.Routes {
		details[r.RouteKey] = r.Detail
	}
	health := map[string]ChannelHealth{}
	for _, r := range admin.Routes {
		health[r.RouteKey] = r.Health
	}
	if health["ADMIN_ALERTS"] != HealthActive || health["BUILD_FEED"] != HealthBlocked || !strings.HasPrefix(details["BUILD_FEED"], detailSourceBlocked) {
		t.Fatalf("admin-logs route states wrong: %+v", admin.Routes)
	}
}

func TestApplyChannelLayoutIsIdempotent(t *testing.T) {
	g := newLayoutGuildFake()
	w := &layoutRoutesFake{routes: map[string]string{}}
	first := runLayout(t, g, w, auditProducers(), panelsPosted(g, w))
	creates := g.createCalls
	second := runLayout(t, g, w, auditProducers(), panelsPosted(g, w))
	if g.createCalls != creates {
		t.Fatalf("second run created %d more channels", g.createCalls-creates)
	}
	for k, v := range first.Routes {
		if second.Routes[k].ChannelID != v.ChannelID {
			t.Fatalf("route %s moved from %s to %s", k, v.ChannelID, second.Routes[k].ChannelID)
		}
	}
	for ch, n := range g.starters {
		if n != 1 {
			t.Fatalf("channel %s got %d starter cards, want exactly one", ch, n)
		}
	}
	if len(second.Retirable) != 0 {
		t.Fatalf("nothing is retirable on a rerun, got %+v", second.Retirable)
	}
}

func TestApplyChannelLayoutMigratesV1WithoutDeleting(t *testing.T) {
	g := newLayoutGuildFake(
		discord.RawGuildChannel{ID: "old-cat", Name: "CHAMPION KILLFEED", Type: discordgo.ChannelTypeGuildCategory},
		discord.RawGuildChannel{ID: "old-killfeed", Name: "killfeed", Type: discordgo.ChannelTypeGuildText, ParentID: "old-cat"},
		discord.RawGuildChannel{ID: "old-casino", Name: "casino", Type: discordgo.ChannelTypeGuildText, ParentID: "old-cat"},
		discord.RawGuildChannel{ID: "old-heatmaps", Name: "heatmaps", Type: discordgo.ChannelTypeGuildText, ParentID: "old-cat"},
	)
	w := &layoutRoutesFake{routes: map[string]string{"KILLFEED": "old-killfeed", "CASINO": "old-casino", "HEATMAPS": "old-heatmaps"}}
	before := len(g.channels)
	res := runLayout(t, g, w, auditProducers(), panelsPosted(g, w))

	if _, ok := w.routes["CASINO"]; ok {
		t.Fatal("the CASINO route must be removed")
	}
	heat, _ := g.byName("🗺️・heatmaps")
	if w.routes["HEATMAPS"] != heat.ID {
		t.Fatal("HEATMAPS must move to the V2 heatmaps channel")
	}
	combat, _ := g.byName("🔫・combat-feed")
	if w.routes["KILLFEED"] != combat.ID {
		t.Fatal("KILLFEED must move to the V2 combat-feed channel")
	}
	if len(g.channels) < before {
		t.Fatal("Champion must never delete Discord channels")
	}
	retired := map[string]bool{}
	for _, r := range res.Retirable {
		retired[r.ChannelID] = true
	}
	for _, id := range []string{"old-killfeed", "old-casino", "old-heatmaps"} {
		if !retired[id] {
			t.Fatalf("%s must be reported as retirable, got %+v", id, res.Retirable)
		}
	}
}

func TestApplyChannelLayoutBrokenProducerCreatesNoChannel(t *testing.T) {
	g := newLayoutGuildFake()
	w := &layoutRoutesFake{routes: map[string]string{"BOUNTY": "stale", "BOUNTY_TRACKING": "stale"}}
	producers := auditProducers()
	producers["BOUNTY"] = routeProducer{HealthBroken, "bounty board is not running"}
	res := runLayout(t, g, w, producers, panelsPosted(g, w))

	if _, n := g.byName("💀・bounties"); n != 0 {
		t.Fatal("no bounties channel while the board is broken")
	}
	if _, ok := w.routes["BOUNTY_TRACKING"]; ok {
		t.Fatal("bounty routes must be unmapped with their destination")
	}
	if d := report(res, "BOUNTIES"); d.Health != HealthBroken || d.Detail != "bounty board is not running" || d.ChannelID != "" {
		t.Fatalf("want BROKEN bounties with the producer detail and no channel, got %+v", d)
	}
}

func TestApplyChannelLayoutReportsBlankOrUnwritableChannels(t *testing.T) {
	g := newLayoutGuildFake()
	w := &layoutRoutesFake{routes: map[string]string{}}
	// Panels never appear, and the bot cannot write in one feed channel.
	res, err := applyChannelLayout(context.Background(), g, w, channelLayoutInput{GuildID: "g", Producers: auditProducers(), SyncPanels: func(context.Context) {
		if ch, n := g.byName("🎯・hitfeed"); n == 1 {
			g.missing[ch.ID] = []string{"SendMessages"}
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	if d := report(res, "PLAYER_LINK"); d.Health != HealthBroken || d.Checks.VisibleContent || !strings.Contains(d.Detail, "panel") {
		t.Fatalf("a panel channel without its panel must be BROKEN, got %+v", d)
	}
	hit := report(res, "HITFEED")
	if hit.Health != HealthBroken || hit.Checks.BotCanSend || hit.StarterSent || g.starters[hit.ChannelID] != 0 {
		t.Fatalf("an unwritable channel must be BROKEN with no starter attempt, got %+v", hit)
	}
}

func TestApplyChannelLayoutRequiresKillfeed(t *testing.T) {
	g := newLayoutGuildFake()
	w := &layoutRoutesFake{routes: map[string]string{}}
	producers := auditProducers()
	producers["KILLFEED"] = routeProducer{HealthBroken, "down"}
	producers["PVE_FEED"] = routeProducer{HealthBroken, "down"}
	_, err := applyChannelLayout(context.Background(), g, w, channelLayoutInput{GuildID: "g", Producers: producers})
	if !errors.Is(err, errKillfeedUnavailable) {
		t.Fatalf("want errKillfeedUnavailable, got %v", err)
	}
	if g.createCalls != 0 || len(w.routes) != 0 {
		t.Fatal("nothing may be created or mapped when the killfeed cannot work")
	}
}

func TestApplyChannelLayoutNameRecoveryStaysInCategory(t *testing.T) {
	g := newLayoutGuildFake(
		discord.RawGuildChannel{ID: "live", Name: "🏆 CHAMPION • LIVE", Type: discordgo.ChannelTypeGuildCategory},
		discord.RawGuildChannel{ID: "mine", Name: "🔫・combat-feed", Type: discordgo.ChannelTypeGuildText, ParentID: "live"},
		discord.RawGuildChannel{ID: "elsewhere", Name: "🎯・hitfeed", Type: discordgo.ChannelTypeGuildText, ParentID: "other"},
	)
	w := &layoutRoutesFake{routes: map[string]string{}}
	runLayout(t, g, w, auditProducers(), panelsPosted(g, w))
	if w.routes["KILLFEED"] != "mine" {
		t.Fatalf("combat-feed under the LIVE category must be reused, got %q", w.routes["KILLFEED"])
	}
	if w.routes["HITFEED"] == "elsewhere" {
		t.Fatal("a same-named channel outside the category must never be adopted")
	}
}

func TestChannelRouteProducersDowngradeMissingRuntime(t *testing.T) {
	got := (&App{}).channelRouteProducers()
	for _, key := range []string{"KILLFEED", "BOUNTY", "HEATMAPS", "AUTO_LEADERBOARD", "SERVER_RANKS", "LINK_GAMERTAG", "ECONOMY", "SHOP", "ADMIN_ALERTS"} {
		if got[key].Health != HealthBroken {
			t.Fatalf("%s must be BROKEN when its runtime is absent, got %+v", key, got[key])
		}
	}
	if got["BUILD_FEED"].Health != HealthBlocked || !strings.HasPrefix(got["BUILD_FEED"].Detail, detailSourceBlocked) {
		t.Fatalf("BUILD_FEED stays SOURCE_BLOCKED until a build line is parsed, got %+v", got["BUILD_FEED"])
	}

	// A parsed build line proves the source - but only with routing running.
	a := &App{}
	a.buildActionsSeen.Add(1)
	if got := a.channelRouteProducers()["BUILD_FEED"]; got.Health != HealthBlocked {
		t.Fatalf("without routing BUILD_FEED cannot be ACTIVE, got %+v", got)
	}
	a.ChannelRoutes = routing.NewResolver(nil, 0)
	if got := a.channelRouteProducers()["BUILD_FEED"]; got.Health != HealthActive {
		t.Fatalf("a parsed build line makes BUILD_FEED ACTIVE, got %+v", got)
	}
}

func TestApplyChannelLayoutKeepsCustomerRouteOfSkippedDestination(t *testing.T) {
	g := newLayoutGuildFake(discord.RawGuildChannel{ID: "mine", Name: "my-heat", Type: discordgo.ChannelTypeGuildText})
	w := &layoutRoutesFake{routes: map[string]string{}}
	existing := []repository.ChannelRoute{{RouteKey: "HEATMAPS", ChannelID: "mine", ManagedByChampion: false}}
	w.routes["HEATMAPS"] = "mine"
	producers := auditProducers()
	producers["HEATMAPS"] = routeProducer{HealthBroken, "heatmap publisher is not running"}
	res, err := applyChannelLayout(context.Background(), g, w, channelLayoutInput{GuildID: "g", Existing: existing, Producers: producers, SyncPanels: panelsPosted(g, w)})
	if err != nil {
		t.Fatal(err)
	}
	if w.routes["HEATMAPS"] != "mine" {
		t.Fatal("a customer-owned route must never be unmapped by auto-setup")
	}
	for _, r := range res.Retirable {
		if r.ChannelID == "mine" {
			t.Fatal("a customer channel must never be reported as retirable")
		}
	}
}

func TestCASESetupCreatesPrivateInformationalDestinationsIdempotently(t *testing.T) {
	g := newLayoutGuildFake()
	w := &layoutRoutesFake{routes: map[string]string{}}
	first := runLayout(t, g, w, auditProducers(), panelsPosted(g, w))
	cat, n := g.byName("🔒 CHAMPION • C.A.S.E.")
	if n != 1 || !cat.Private || !g.private[cat.ID] {
		t.Fatalf("CASE category must be private, count=%d category=%+v", n, cat)
	}
	want := map[string]string{"CASE_STATUS": "🛡️・case-status", "CASE_EVIDENCE": "📁・case-evidence", "CASE_ALERTS": "🚨・case-alerts"}
	for route, name := range want {
		ch, count := g.byName(name)
		if count != 1 || ch.ParentID != cat.ID || w.routes[route] != ch.ID {
			t.Fatalf("%s not routed under CASE: channel=%+v count=%d route=%q", route, ch, count, w.routes[route])
		}
		rep := report(first, route)
		if rep.Health != HealthActive || rep.Checks == nil || !rep.Checks.passed() || !rep.StarterSent {
			t.Fatalf("%s has no verified setup notice: %+v", route, rep)
		}
		if g.starters[ch.ID] != 1 {
			t.Fatalf("%s starter count=%d", route, g.starters[ch.ID])
		}
		embed := g.starterEmbeds[ch.ID]
		if embed == nil || embed.Title == "" || embed.Description == "" {
			t.Fatalf("%s must receive an actual Discord embed, got %+v", route, embed)
		}
		if route == "CASE_ALERTS" && (!strings.Contains(embed.Title, "NOT ENABLED") || !strings.Contains(embed.Description, "No live detection")) {
			t.Fatalf("alert starter must not imply a live finding: %+v", embed)
		}
	}
	before := g.createCalls
	second := runLayout(t, g, w, auditProducers(), panelsPosted(g, w))
	if g.createCalls != before {
		t.Fatalf("repeat setup created %d duplicate channels", g.createCalls-before)
	}
	for route, name := range want {
		ch, _ := g.byName(name)
		if g.starters[ch.ID] != 1 || report(second, route).StarterSent {
			t.Fatalf("%s posted duplicate starter", route)
		}
	}
}

func TestCASESetupRejectsPublicCategoryAndChannelReuse(t *testing.T) {
	publicCat := discord.RawGuildChannel{ID: "public-cat", Name: "🔒 CHAMPION • C.A.S.E.", Type: discordgo.ChannelTypeGuildCategory}
	publicAlert := discord.RawGuildChannel{ID: "public-alert", Name: "🚨・case-alerts", Type: discordgo.ChannelTypeGuildText, ParentID: publicCat.ID}
	g := newLayoutGuildFake(publicCat, publicAlert)
	w := &layoutRoutesFake{routes: map[string]string{"CASE_ALERTS": publicAlert.ID}}
	res := runLayout(t, g, w, auditProducers(), panelsPosted(g, w))
	caseCat := res.Categories[categoryCASE]
	if caseCat.ID == publicCat.ID || !caseCat.Private || !g.private[caseCat.ID] {
		t.Fatalf("public category was adopted: %+v", caseCat)
	}
	newAlert := report(res, "CASE_ALERTS")
	if newAlert.ChannelID == publicAlert.ID || newAlert.ChannelID == "" || w.routes["CASE_ALERTS"] != newAlert.ChannelID {
		t.Fatalf("public alert channel reused: %+v", newAlert)
	}
	ch, _ := g.byName("🚨・case-alerts")
	_ = ch // Existing customer-visible channel is preserved, never modified or deleted.
	if len(g.channels) < 5 {
		t.Fatalf("expected private category plus three channels, got %d", len(g.channels))
	}
	// A private category with a channel explicitly allowing @everyone is also refused.
	g2 := newLayoutGuildFake(discord.RawGuildChannel{ID: "private-cat", Name: "🔒 CHAMPION • C.A.S.E.", Type: discordgo.ChannelTypeGuildCategory, Private: true},
		discord.RawGuildChannel{ID: "public-override", Name: "🚨・case-alerts", Type: discordgo.ChannelTypeGuildText, ParentID: "private-cat", PublicViewOverride: true})
	w2 := &layoutRoutesFake{routes: map[string]string{"CASE_ALERTS": "public-override"}}
	res2 := runLayout(t, g2, w2, auditProducers(), panelsPosted(g2, w2))
	if report(res2, "CASE_ALERTS").ChannelID == "public-override" {
		t.Fatal("publicly overridden CASE channel was reused")
	}
}

func TestCASESetupCardsCannotImplyLiveFindings(t *testing.T) {
	for _, key := range []string{"CASE_STATUS", "CASE_EVIDENCE", "CASE_ALERTS"} {
		dest := destinationByKey(key)
		if dest.Category != categoryCASE || dest.Starter == nil || len(dest.Routes) != 1 || dest.Routes[0] != key {
			t.Fatalf("%s must have a dedicated setup-only destination: %+v", key, dest)
		}
		if dest.Starter.Body == "" || !strings.Contains(strings.ToUpper(dest.Starter.Title), map[string]string{
			"CASE_STATUS": "INFORMATION ONLY", "CASE_EVIDENCE": "STAFF GUIDE", "CASE_ALERTS": "NOT ENABLED",
		}[key]) {
			t.Fatalf("%s missing clear informational status: %+v", key, dest.Starter)
		}
	}
	alerts := destinationByKey("CASE_ALERTS").Starter.Body
	for _, s := range []string{"No live detection", "BLOCKED", "no scores", "not evidence about any player"} {
		if !strings.Contains(strings.ToLower(alerts), strings.ToLower(s)) {
			t.Fatalf("alerts notice missing %q", s)
		}
	}
	if routeProducerAudit["CASE_ALERTS"].Detail == "" {
		t.Fatal("setup-only route must advertise its limitation")
	}
}

func TestCASESetupDoesNotApprovePublicCustomerRoute(t *testing.T) {
	publicCat := discord.RawGuildChannel{ID: "public", Name: "custom", Type: discordgo.ChannelTypeGuildCategory}
	publicChan := discord.RawGuildChannel{ID: "public-alert", Name: "custom-case", Type: discordgo.ChannelTypeGuildText, ParentID: publicCat.ID}
	g := newLayoutGuildFake(publicCat, publicChan)
	w := &layoutRoutesFake{routes: map[string]string{"CASE_ALERTS": publicChan.ID}}
	existing := []repository.ChannelRoute{{RouteKey: "CASE_ALERTS", ChannelID: publicChan.ID, ManagedByChampion: false}}
	res, err := applyChannelLayout(context.Background(), g, w, channelLayoutInput{OrganizationID: 1, InstallationID: 2, GuildID: "g", Existing: existing, Producers: auditProducers(), Preserve: true, SyncPanels: panelsPosted(g, w)})
	if err != nil {
		t.Fatal(err)
	}
	rep := report(res, "CASE_ALERTS")
	if rep.Health != HealthBroken || rep.ChannelID != publicChan.ID || !strings.Contains(rep.Detail, "not in a private category") {
		t.Fatalf("public manual route was approved: %+v", rep)
	}
	status, err := inspectChannelLayout(g, "g", existing, auditProducers())
	if err != nil {
		t.Fatal(err)
	}
	var observed ChannelDestinationReport
	for _, item := range status {
		if item.Key == "CASE_ALERTS" {
			observed = item
			break
		}
	}
	if observed.Health != HealthBroken || !strings.Contains(observed.Detail, "not staff-private") {
		t.Fatalf("read-only layout status approved public route: %+v", observed)
	}
	if w.routes["CASE_ALERTS"] != publicChan.ID || g.starters[publicChan.ID] != 0 {
		t.Fatal("setup changed or posted into customer's public channel")
	}
}

func TestCASESetupRejectsCategoryWithPublicViewOverride(t *testing.T) {
	cat := discord.RawGuildChannel{ID: "unsafe", Name: "🔒 CHAMPION • C.A.S.E.", Type: discordgo.ChannelTypeGuildCategory, Private: true, PublicViewOverride: true}
	g := newLayoutGuildFake(cat)
	w := &layoutRoutesFake{routes: map[string]string{}}
	res := runLayout(t, g, w, auditProducers(), panelsPosted(g, w))
	if res.Categories[categoryCASE].ID == cat.ID {
		t.Fatal("category with explicit @everyone allow was reused")
	}
	if !res.Categories[categoryCASE].Private {
		t.Fatal("replacement category is not private")
	}
}

// A repair runs the layout once per installation in the guild. Sharing one
// layoutRun means the later installations reuse the first one's channel
// checks and panel sync instead of repeating every Discord call.
func TestSharedLayoutRunChecksEachChannelOnce(t *testing.T) {
	g := newLayoutGuildFake()
	w := &layoutRoutesFake{routes: map[string]string{}}
	syncs := 0
	posted := panelsPosted(g, w)
	sync := func(ctx context.Context) { syncs++; posted(ctx) }
	run := newLayoutRun()
	apply := func(inst int64) *channelLayoutResult {
		t.Helper()
		res, err := applyChannelLayout(context.Background(), g, w, channelLayoutInput{OrganizationID: 1, InstallationID: inst, GuildID: "g", Existing: w.existing(), Producers: auditProducers(), Preserve: true, SyncPanels: sync, Run: run})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	// The first installation creates the layout, then a second pass settles it.
	apply(2)
	settled := apply(3)
	verifies, has := g.verifyCalls.Load(), g.hasCalls.Load()
	again := apply(4)
	if d := g.verifyCalls.Load() - verifies; d != 0 {
		t.Fatalf("the third installation re-verified %d channels", d)
	}
	if d := g.hasCalls.Load() - has; d != 0 {
		t.Fatalf("the third installation re-read %d channels", d)
	}
	if syncs > 2 {
		t.Fatalf("panels synced %d times, want at most once per changed run", syncs)
	}
	for ch, n := range g.starters {
		if n != 1 {
			t.Fatalf("channel %s got %d starter cards", ch, n)
		}
	}
	for _, d := range again.Destinations {
		before := report(settled, d.Key)
		if d.Health != before.Health || d.ChannelID != before.ChannelID {
			t.Fatalf("%s: reused checks changed the report: %+v vs %+v", d.Key, d, before)
		}
	}
}

// /setup repair writes every installation's routes first, syncs the guild-wide panels once, then
// verifies each installation against the shared checks.
func TestDeferredLayoutRunSyncsPanelsOnce(t *testing.T) {
	g := newLayoutGuildFake()
	w := &layoutRoutesFake{routes: map[string]string{}}
	// Settle the guild first, as an earlier setup would have.
	runLayout(t, g, w, auditProducers(), panelsPosted(g, w))
	g.listCalls = 0
	verifies, has := g.verifyCalls.Load(), g.hasCalls.Load()

	syncs := 0
	posted := panelsPosted(g, w)
	sync := func(ctx context.Context) { syncs++; posted(ctx) }
	run := newLayoutRun()
	run.deferSync = true
	var drafts []*layoutDraft
	for inst := int64(2); inst <= 4; inst++ {
		draft, err := prepareChannelLayout(context.Background(), g, w, channelLayoutInput{OrganizationID: 1, InstallationID: inst, GuildID: "g", Existing: w.existing(), Producers: auditProducers(), Preserve: true, SyncPanels: sync, Run: run})
		if err != nil {
			t.Fatal(err)
		}
		drafts = append(drafts, draft)
	}
	sync(context.Background())
	run.synced()
	var results []*channelLayoutResult
	for _, draft := range drafts {
		results = append(results, draft.finish(context.Background(), g))
	}
	if syncs != 1 {
		t.Fatalf("panels synced %d times, want once for the whole run", syncs)
	}
	if g.listCalls != 1 {
		t.Fatalf("guild channels listed %d times, want once", g.listCalls)
	}
	channels := 0
	for _, d := range results[0].Destinations {
		if d.Checks != nil && !destinationByKey(d.Key).Voice {
			channels++
		}
	}
	if got := int(g.verifyCalls.Load() - verifies); got != channels {
		t.Fatalf("verified %d channels, want each of the %d once", got, channels)
	}
	if got := int(g.hasCalls.Load() - has); got > 2*channels {
		t.Fatalf("read channel content %d times for %d channels", got, channels)
	}
	for _, res := range results[1:] {
		for _, d := range res.Destinations {
			if before := report(results[0], d.Key); d.Health != before.Health || d.ChannelID != before.ChannelID {
				t.Fatalf("%s differs between installations: %+v vs %+v", d.Key, d, before)
			}
		}
	}
}

// A category or channel created by one installation is listed afresh by the next, never taken
// from the run's cached list.
func TestLayoutRunRelistsAfterCreating(t *testing.T) {
	g := newLayoutGuildFake()
	w := &layoutRoutesFake{routes: map[string]string{}}
	run := newLayoutRun()
	run.deferSync = true
	for inst := int64(2); inst <= 3; inst++ {
		if _, err := prepareChannelLayout(context.Background(), g, w, channelLayoutInput{OrganizationID: 1, InstallationID: inst, GuildID: "g", Existing: w.existing(), Producers: auditProducers(), Preserve: true, Run: run}); err != nil {
			t.Fatal(err)
		}
	}
	if g.listCalls != 2 {
		t.Fatalf("listed %d times; the installation after one that created channels must list again", g.listCalls)
	}
	creates := g.createCalls
	if _, err := prepareChannelLayout(context.Background(), g, w, channelLayoutInput{OrganizationID: 1, InstallationID: 4, GuildID: "g", Existing: w.existing(), Producers: auditProducers(), Preserve: true, Run: run}); err != nil {
		t.Fatal(err)
	}
	if g.createCalls != creates {
		t.Fatalf("a later installation created %d duplicate channels", g.createCalls-creates)
	}
}

// Champion's link channel was called player-link before. A server that has one keeps it.
func TestLinkChannelIsNamedLinkAccountAndKeepsTheOldOne(t *testing.T) {
	d := destinationByKey("PLAYER_LINK")
	if d.ChannelName != "🔗・link-account" {
		t.Fatal(d.ChannelName)
	}
	for name, want := range map[string]bool{"🔗・link-account": true, "🔗・player-link": true, "🔗・Player-Link": true, "general": false} {
		if got := d.matches(discord.RawGuildChannel{Name: name, Type: discordgo.ChannelTypeGuildText}); got != want {
			t.Errorf("%s: %v", name, got)
		}
	}
	if d.matches(discord.RawGuildChannel{Name: "🔗・player-link", Type: discordgo.ChannelTypeGuildVoice}) {
		t.Error("a voice channel is not the link channel")
	}
}
