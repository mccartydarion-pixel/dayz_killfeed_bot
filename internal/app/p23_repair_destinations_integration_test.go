//go:build integration

package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/linking"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Phase 2.3, section 2: the observed situation through the owner's own surface, against a real
// database with a fake Discord. One Discord server's seven panel slots point at six deleted
// channels; a second server is whole. The owner's repair (diagnosis, preview, confirmation) and
// the workers that own each panel are the production ones.

// p23Poster is p21Poster with the several-embeds message the auto leaderboard sends.
type p23Poster struct{ *p21Poster }

func (p *p23Poster) ChannelMessageSendEmbeds(ch string, _ []*discordgo.MessageEmbed, c []discordgo.MessageComponent) (*discordgo.Message, error) {
	return p.ChannelMessageSendComplex(ch, nil, c)
}

func (p *p23Poster) ChannelMessageEditEmbeds(ch, id string, _ []*discordgo.MessageEmbed, c []discordgo.MessageComponent) (*discordgo.Message, error) {
	return p.ChannelMessageEditComplex(ch, id, nil, c)
}

var p23PanelRoutes = []string{"LINK_GAMERTAG", "STATS_LEADERBOARDS", "AUTO_LEADERBOARD", "SERVER_RANKS", "BOUNTY", "HEATMAPS", "SERVER_STATUS"}

type p23AppWorld struct {
	*p22World
	poster             *p23Poster
	guildRow, otherRow int64
	server, otherSrv   int64
	old, next, healthy map[string]string // base route -> channel
}

func newP23AppWorld(t *testing.T) *p23AppWorld {
	t.Helper()
	w := &p23AppWorld{p22World: newP22World(t), old: map[string]string{}, next: map[string]string{}, healthy: map[string]string{}}
	a, ctx := w.a, context.Background()
	a.Config.DiscordGuildID = fmt.Sprintf("p23-primary-%d", time.Now().UnixNano())
	a.GuildRoutePanels = repository.NewGuildRoutePanelRepository(a.DB.Pool)
	a.Bounties = repository.NewBountyRepository(a.DB.Pool)
	advanceFixtureToServerSelected(t, a, w.other)
	w.guildRow, w.otherRow = mustGuildRowID(t, a, w.guild), mustGuildRowID(t, a, w.other.DiscordGuildID)
	for id, into := range map[int64]*int64{w.f.InstallationID: &w.server, w.other.InstallationID: &w.otherSrv} {
		if err := a.DB.Pool.QueryRow(ctx, `SELECT game_server_id FROM installations WHERE id=$1`, id).Scan(into); err != nil {
			t.Fatal(err)
		}
	}

	text := discordgo.ChannelTypeGuildText
	for _, route := range p23PanelRoutes {
		slot := route
		if route == "STATS_LEADERBOARDS" {
			slot = "AUTO_LEADERBOARD" // the two leaderboard routes share a channel on purpose
		}
		name := w.kill + "-" + strings.ToLower(slot)
		w.old[route], w.next[route], w.healthy[route] = name+"-old", name+"-new", name+"-ok"
	}
	seen := map[string]bool{}
	for _, route := range p23PanelRoutes {
		if seen[w.next[route]] {
			continue
		}
		seen[w.next[route]] = true
		// The old channels are deleted: Discord no longer lists them.
		seedGuildChannels(w.v, w.guild, fakeGuildChannel{ID: w.next[route], Name: "new " + route, Type: text})
		seedGuildChannels(w.v, w.other.DiscordGuildID, fakeGuildChannel{ID: w.healthy[route], Name: "ok " + route, Type: text})
		w.v.channelFound[w.guild+"|"+w.next[route]] = true
	}
	for _, route := range p23PanelRoutes {
		if err := a.SaaSChannelRoutes.UpsertRoute(ctx, w.f.OrgID, w.f.InstallationID, route, w.old[route], true); err != nil {
			t.Fatal(err)
		}
		if err := a.SaaSChannelRoutes.UpsertRoute(ctx, w.other.OrgID, w.other.InstallationID, route, w.healthy[route], true); err != nil {
			t.Fatal(err)
		}
	}
	a.ChannelRoutes.InvalidateAll()

	w.poster = &p23Poster{&p21Poster{board: newBoard(), fail: map[string]error{}, calls: map[string]int{}}}
	for _, route := range p23PanelRoutes {
		w.poster.setFail(w.old[route], p21DiscordRefusal(http.StatusNotFound, 10003))
	}
	guilds := func(context.Context) ([]discord.GuildServers, error) {
		return []discord.GuildServers{{GuildRowID: w.guildRow, ServerIDs: []int64{w.server}}, {GuildRowID: w.otherRow, ServerIDs: []int64{w.otherSrv}}}, nil
	}
	a.routePanels = discord.NewRoutePanels(w.poster, discord.NewRoutePanelStore(a.GuildRoutePanels))
	a.RouteSyncer = discord.NewRouteSyncer(a.ChannelRoutes, guilds, a.routePanels, w.poster, discord.NewInMemorySetupStore(), a.Config.DiscordGuildID, 0)
	a.BountyBoard = discord.NewBountyBoard(a.ChannelRoutes, guilds, a.routePanels, a.Bounties)
	a.HeatmapBoard = discord.NewHeatmapBoard(a.ChannelRoutes, guilds, a.routePanels, stubHeatmaps{}, time.Hour)
	a.ServerStatusBoard = discord.NewServerStatusBoard(a.ChannelRoutes, guilds, a.routePanels)
	a.ServerRanksBoards = discord.NewServerRanksBoards(a.ChannelRoutes, guilds, a.routePanels, repository.NewRankedRepository(a.DB.Pool))
	a.LeaderboardScheduler = discord.NewLeaderboardScheduler(discord.NewLeaderboardPanel(w.poster, "", "", discord.DefaultLeaderboardConfig()),
		repository.NewStatsRepository(a.DB.Pool), 0, discord.DefaultLeaderboardConfig(), func(string) {})
	a.LeaderboardScheduler.SetRouting(a.ChannelRoutes, guilds, a.routePanels, nil)
	a.RouteSyncer.SetLeaderboard(a.LeaderboardScheduler)

	// The startup pass of every worker.
	_ = a.LeaderboardScheduler.RefreshOnce(ctx)
	for _, route := range p23PanelRoutes {
		w.work(route)
	}
	a.ServerRanksBoards.SyncOnce(ctx)
	return w
}

// work runs the one worker a confirmed repair of route wakes, as its loop would. The ranks
// boards run only for who asked (SyncTriggered): the confirmation has to have asked.
func (w *p23AppWorld) work(route string) {
	ctx := context.Background()
	switch route {
	case "BOUNTY":
		w.a.BountyBoard.SyncOnce(ctx)
	case "HEATMAPS":
		w.a.HeatmapBoard.SyncOnce(ctx)
	case "SERVER_STATUS":
		w.a.ServerStatusBoard.SyncOnce(ctx)
	case "SERVER_RANKS":
		w.a.ServerRanksBoards.SyncTriggered(ctx)
	default:
		w.a.RouteSyncer.SyncOnce(ctx)
	}
}

func (w *p23AppWorld) panelKey(route string, server int64) string {
	if route == "SERVER_RANKS" {
		return fmt.Sprintf("%s:%d", route, server)
	}
	return route
}

func (w *p23AppWorld) layout(f installationFixture) ChannelLayoutStatusResponse {
	w.t.Helper()
	return p21Layout(w.t, w.a, f.OrgID, f.InstallationID, f.OwnerDiscordID)
}

// faults are the owner's listed faults by route.
func (w *p23AppWorld) faults(f installationFixture) map[string]RouteFaultInfo {
	w.t.Helper()
	list := w.layout(f).RouteFaults
	if list == nil {
		w.t.Fatal("a manager is always given the list")
	}
	out := map[string]RouteFaultInfo{}
	for _, fault := range *list {
		if _, dup := out[fault.RouteKey]; dup {
			w.t.Fatalf("%s is listed twice", fault.RouteKey)
		}
		out[fault.RouteKey] = fault
	}
	return out
}

func (w *p23AppWorld) awaiting() map[string]RouteAwaitingInfo {
	w.t.Helper()
	out := map[string]RouteAwaitingInfo{}
	for _, info := range w.layout(w.f).RoutesAwaitingVerification {
		out[info.RouteKey] = info
	}
	return out
}

func (w *p23AppWorld) previewRoute(route, channel string) RouteRepairResponse {
	w.t.Helper()
	rr := w.repair(w.f.OwnerDiscordID, w.f, route, channel, "")
	if rr.Code != http.StatusOK {
		w.t.Fatalf("preview %s -> %s: %d %s", route, channel, rr.Code, rr.Body.String())
	}
	return decodeBody[RouteRepairResponse](w.t, rr)
}

// recorded returns the channels a guild's panel slot is recorded in, and checks each is live.
func (w *p23AppWorld) recorded(guildRow int64, key string) []string {
	w.t.Helper()
	rows, err := w.a.GuildRoutePanels.List(context.Background(), guildRow, key)
	if err != nil {
		w.t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		if _, err := w.poster.board.edit(r.ChannelID, r.MessageID); err != nil {
			w.t.Fatalf("%s: the recorded panel %s/%s is not live", key, r.ChannelID, r.MessageID)
		}
		out = append(out, r.ChannelID)
	}
	return out
}

func TestP23EveryPanelDestinationRecoversThroughTheOwnersRepairPostgres(t *testing.T) {
	w := newP23AppWorld(t)
	a, ctx := w.a, context.Background()

	// A claimed bounty with its reward: a panel repair must not touch it.
	var player int64
	if err := a.DB.Pool.QueryRow(ctx, `INSERT INTO players(guild_id,dayz_player_id,display_name) VALUES($1,$2,'Hunter') RETURNING id`, w.guildRow, w.kill+"-player").Scan(&player); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DB.Pool.Exec(ctx, `INSERT INTO bounties(guild_id, server_id, target_player_id, created_by_type, status, reward_points, starts_at, claimed_by_player_id, claimed_at)
VALUES($1,$2,$3,'SYSTEM','CLAIMED',500,NOW(),$3,NOW()), ($1,$2,$3,'MANUAL','ACTIVE',250,NOW(),NULL,NULL)`, w.guildRow, w.server, player); err != nil {
		t.Fatal(err)
	}
	bounties := func() string {
		var out string
		if err := a.DB.Pool.QueryRow(ctx, `SELECT COALESCE(string_agg(b::text, E'\n' ORDER BY id),'') FROM bounties b WHERE guild_id=$1`, w.guildRow).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	bountiesBefore := bounties()
	otherBefore := w.routes(w.other)

	// Diagnosis: seven slots, six channels, each with what the owner needs; the other server none.
	faults := w.faults(w.f)
	channels := map[string]bool{}
	for _, route := range p23PanelRoutes {
		f, ok := faults[route]
		if !ok || f.ChannelID != w.old[route] || f.Class != discord.CounterFaultUnknownChannel || f.Reason != discord.ChannelReasonNotFound ||
			f.PermittedAction != RepairReassignChannel || f.LastAttemptAt == "" || f.NextRetryAt == "" || f.LastSuccessAt != "" {
			t.Fatalf("%s: diagnosis = %+v", route, f)
		}
		if f.ServerName == "" || f.ServerName != a.serverName(w.server) {
			t.Fatalf("%s: the affected server is named, got %q", route, f.ServerName)
		}
		channels[f.ChannelID] = true
	}
	if len(faults) != 7 || len(channels) != 6 {
		t.Fatalf("want seven slots on six channels, got %d on %d", len(faults), len(channels))
	}
	if got := faults["SERVER_RANKS"].PanelKey; got != w.panelKey("SERVER_RANKS", w.server) {
		t.Fatalf("the rank fault names its server's slot, got %q", got)
	}
	if got := faults["AUTO_LEADERBOARD"].SharedWith; len(got) != 1 || got[0] != "STATS_LEADERBOARDS" {
		t.Fatalf("the shared channel is shown: %v", got)
	}
	if got := w.faults(w.other); len(got) != 0 {
		t.Fatalf("the healthy server has no fault: %v", got)
	}

	for i, route := range p23PanelRoutes {
		target := w.next[route]
		preview := w.previewRoute(route, target)
		if preview.ConfirmToken == "" || len(preview.Blockers) != 0 || preview.AwaitingVerification != nil {
			t.Fatalf("%s preview = %+v", route, preview)
		}
		if route == "STATS_LEADERBOARDS" && (len(preview.StaysOnCurrentChannel) != 1 || preview.StaysOnCurrentChannel[0] != "AUTO_LEADERBOARD") {
			t.Fatalf("what stays behind on a shared channel is said before the confirmation: %+v", preview)
		}
		// Two owners' clicks (or one owner's double click) with the same confirmation.
		var wg sync.WaitGroup
		codes := make([]*httptest.ResponseRecorder, 4)
		for n := range codes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				codes[n] = w.repair(w.f.OwnerDiscordID, w.f, route, target, preview.ConfirmToken)
			}()
		}
		wg.Wait()
		var confirmed *RouteRepairResponse
		for _, rr := range codes {
			switch rr.Code {
			case http.StatusOK:
				if confirmed != nil {
					t.Fatalf("%s: one confirmation was accepted twice", route)
				}
				got := decodeBody[RouteRepairResponse](t, rr)
				confirmed = &got
			case http.StatusConflict:
			default:
				t.Fatalf("%s confirm: %d %s", route, rr.Code, rr.Body.String())
			}
		}
		if confirmed == nil || !confirmed.Applied || confirmed.Refresh != "REQUESTED" {
			t.Fatalf("%s confirmation = %+v", route, confirmed)
		}

		// Saved is not working: nothing was posted yet, and the page says so.
		if confirmed.AwaitingVerification == nil || !*confirmed.AwaitingVerification {
			t.Fatalf("%s: a saved route waits for its proof: %+v", route, confirmed)
		}
		wait, ok := w.awaiting()[route]
		if !ok || wait.ChannelID != target || wait.ConfirmedAt == "" || (route == "SERVER_RANKS") != (wait.PanelKey != "") {
			t.Fatalf("%s: waiting = %+v", route, wait)
		}
		// Another server's workers succeeding, or another route of this one, proves nothing here.
		if _, err := a.routePanels.Sync(ctx, w.otherRow, w.panelKey(route, w.otherSrv), []string{w.healthy[route]}, discord.PanelContent{Embed: &discordgo.MessageEmbed{Title: "x"}}, false, false); err != nil {
			t.Fatal(err)
		}
		if _, ok := w.awaiting()[route]; !ok {
			t.Fatalf("%s: verified by another server's success", route)
		}

		w.work(route)
		w.work(route) // a second pass posts nothing more
		if _, ok := w.awaiting()[route]; ok {
			t.Fatalf("%s: still waiting after its worker posted", route)
		}
		if got := w.recorded(w.guildRow, w.panelKey(route, w.server)); len(got) != 1 || got[0] != target {
			t.Fatalf("%s: want exactly one panel in %s, got %v", route, target, got)
		}
		left := w.faults(w.f)
		if _, still := left[route]; still || len(left) != len(p23PanelRoutes)-i-1 {
			t.Fatalf("after repairing %s: %d faults left: %v", route, len(left), left)
		}
	}

	// One message per slot, nothing in a deleted channel, the other server as it was.
	for _, route := range p23PanelRoutes {
		want := 1
		if route == "AUTO_LEADERBOARD" || route == "STATS_LEADERBOARDS" {
			want = 2 // both leaderboards ended on one channel again
		}
		if got := w.poster.inChannel(w.next[route]); got != want {
			t.Fatalf("%s: %d messages in the new channel, want %d", route, got, want)
		}
		if got := w.recorded(w.otherRow, w.panelKey(route, w.otherSrv)); len(got) != 1 || got[0] != w.healthy[route] {
			t.Fatalf("the other server's %s panel moved: %v", route, got)
		}
	}
	for key, before := range otherBefore {
		if now := w.routes(w.other)[key]; now.ChannelID != before.ChannelID || !now.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("the other customer's %s route changed", key)
		}
	}
	if got := bounties(); got != bountiesBefore {
		t.Fatalf("a panel repair changed bounties, claims or rewards:\n%s\nwas\n%s", got, bountiesBefore)
	}
}

// A confirmed move whose new channel then refuses Champion is a fault of the new channel, not a
// silent wait; and a route the owner points elsewhere stops waiting for the old choice.
func TestP23RefusedVerificationBecomesAFaultPostgres(t *testing.T) {
	w := newP23AppWorld(t)
	target := w.next["BOUNTY"]
	w.poster.setFail(target, p21DiscordRefusal(http.StatusForbidden, 50013))
	preview := w.previewRoute("BOUNTY", target)
	if rr := w.repair(w.f.OwnerDiscordID, w.f, "BOUNTY", target, preview.ConfirmToken); rr.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", rr.Code, rr.Body.String())
	}
	w.work("BOUNTY")
	f, ok := w.faults(w.f)["BOUNTY"]
	if !ok || f.ChannelID != target || f.PermittedAction != RepairGrantThenRetry {
		t.Fatalf("the refusal of the new channel is listed: %+v", f)
	}
	if _, waiting := w.awaiting()["BOUNTY"]; waiting {
		t.Fatal("a refused destination is a fault, not a wait")
	}
	// Access granted, the same channel retried: verified, with its success kept for next time.
	w.poster.setFail(target, nil)
	retry := w.previewRoute("BOUNTY", target)
	if retry.Action != routeRepairActionRetry || retry.Fault == nil {
		t.Fatalf("retry preview = %+v", retry)
	}
	if rr := w.repair(w.f.OwnerDiscordID, w.f, "BOUNTY", target, retry.ConfirmToken); rr.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", rr.Code, rr.Body.String())
	}
	w.work("BOUNTY")
	if _, still := w.faults(w.f)["BOUNTY"]; still {
		t.Fatal("the retry was accepted by Discord and the fault still stands")
	}
	w.poster.setFail(target, p21DiscordRefusal(http.StatusForbidden, 50013))
	if _, err := w.a.routePanels.Sync(context.Background(), w.guildRow, "BOUNTY", []string{target}, discord.PanelContent{}, false, false); err != nil {
		t.Fatal(err)
	}
	if f := w.faults(w.f)["BOUNTY"]; f.LastSuccessAt == "" {
		t.Fatalf("a panel that worked before says when: %+v", f)
	}

	// Waiting for one channel, then pointed at another by a plain save.
	w.poster.setFail(target, nil)
	move := w.previewRoute("HEATMAPS", w.next["HEATMAPS"])
	if rr := w.repair(w.f.OwnerDiscordID, w.f, "HEATMAPS", w.next["HEATMAPS"], move.ConfirmToken); rr.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", rr.Code, rr.Body.String())
	}
	if err := w.a.SaaSChannelRoutes.UpsertRoute(context.Background(), w.f.OrgID, w.f.InstallationID, "HEATMAPS", w.kill, false); err != nil {
		t.Fatal(err)
	}
	if _, waiting := w.awaiting()["HEATMAPS"]; waiting {
		t.Fatal("a route that moved on no longer waits for the previous choice")
	}
	// Nobody but a manager is told any of this.
	member := syncUser(t, w.a, fmt.Sprintf("p23-member-%d", time.Now().UnixNano()), "Member")
	if _, err := w.a.DB.Pool.Exec(context.Background(), `INSERT INTO organization_members(organization_id, user_id, role) VALUES($1,$2,'MEMBER')`, w.f.OrgID, mustAppUserID(t, w.a, member.DiscordUserID)); err != nil {
		t.Fatal(err)
	}
	if got := p21Layout(t, w.a, w.f.OrgID, w.f.InstallationID, member.DiscordUserID); got.RouteFaults != nil || got.RoutesAwaitingVerification != nil || got.VerifiedRoleStatus != "" {
		t.Fatalf("a member is shown repair state: %+v", got)
	}
}

// The staff alerts destination: a deleted channel, one Champion cannot see, one players can see
// and one Discord would not describe are four different answers with three different actions.
func TestP23AlertsDestinationSaysWhatIsWrongPostgres(t *testing.T) {
	w := newP22World(t)
	a := w.a
	a.AdminAlerts = discord.NewAdminAlertPublisher(&p22Sender{sent: map[string]int{}}, a.ChannelRoutes)
	alerts := func() RouteFaultInfo {
		t.Helper()
		list := p21Layout(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID).RouteFaults
		if list == nil || len(*list) != 1 {
			t.Fatalf("want the staff alerts fault alone, got %+v", list)
		}
		return (*list)[0]
	}
	point := func(channel string) {
		t.Helper()
		if err := a.SaaSChannelRoutes.UpsertRoute(context.Background(), w.f.OrgID, w.f.InstallationID, "ADMIN_ALERTS", channel, false); err != nil {
			t.Fatal(err)
		}
		a.ChannelRoutes.InvalidateAll()
	}

	point(w.kill + "-deleted")
	if f := alerts(); f.Class != discord.CounterFaultUnknownChannel || f.Reason != discord.ChannelReasonNotFound || f.PermittedAction != RepairReassignChannel {
		t.Fatalf("a deleted channel: %+v", f)
	}
	point(w.foreign)
	if f := alerts(); f.Class != discord.CounterFaultUnknownChannel || f.PermittedAction != RepairReassignChannel {
		t.Fatalf("a channel of another server is not one of this server's: %+v", f)
	}

	point(w.private)
	p22AudienceDown(w.v, w.private, true)
	if f := alerts(); f.Class != discord.AlertHoldClass || f.Reason != discord.AudienceChannelLookupFailed || f.PermittedAction != RepairRestrictThenRetry {
		t.Fatalf("a listed channel Discord would not describe stays unverified: %+v", f)
	}
	delete(w.v.channelFound, w.guild+"|"+w.private)
	if f := alerts(); f.Class != discord.CounterFaultMissingPermissions || f.Reason != discord.ChannelReasonMissingAccess || f.PermittedAction != RepairGrantThenRetry {
		t.Fatalf("a channel Champion cannot see: %+v", f)
	}
	w.v.channelFound[w.guild+"|"+w.private] = true
	p22AudienceDown(w.v, w.private, false)

	point(w.public)
	if f := alerts(); f.Class != discord.AlertHoldClass || f.Reason != discord.AudienceEveryoneCanView || f.PermittedAction != RepairRestrictThenRetry {
		t.Fatalf("a channel players can see: %+v", f)
	}
	// Whatever the reason, the confirmation has no "saved, waiting" claim for alerts.
	preview := w.preview(w.private2)
	rr := w.repair(w.f.OwnerDiscordID, w.f, "ADMIN_ALERTS", w.private2, preview.ConfirmToken)
	if rr.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", rr.Code, rr.Body.String())
	}
	if got := decodeBody[RouteRepairResponse](t, rr); got.Refresh != "ON_NEXT_ALERT" || got.AwaitingVerification != nil {
		t.Fatalf("alerts confirmation = %+v", got)
	}
}

// The counter: a success on the channel it showed before is not reported as this channel's, and
// a confirmed repair waits until the bound channel shows the wanted name.
func TestP23CounterRepairWaitsForTheBoundChannelPostgres(t *testing.T) {
	w := newP22World(t)
	a, ctx := w.a, context.Background()
	guildRow := mustGuildRowID(t, a, w.guild)
	first, second := w.kill+"-counter-1", w.kill+"-counter-2"
	seedGuildChannels(w.v, w.guild, fakeGuildChannel{ID: second, Name: discord.OnlineCounterUnknownName(0), Type: discordgo.ChannelTypeGuildVoice})
	route := func(channel string) {
		t.Helper()
		if err := a.SaaSChannelRoutes.UpsertRoute(ctx, w.f.OrgID, w.f.InstallationID, "ONLINE_COUNTER", channel, true); err != nil {
			t.Fatal(err)
		}
	}
	channel := &fakeVoiceChannel{edited: make(chan string, 16)}
	counter := discord.NewVoiceChannelCounter(channel, w.kill+"-counter-0")
	counter.SetDebounce(0)
	counter.SetMinRenameInterval(0)
	l := a.counterLoop()
	l.mu.Lock()
	l.guilds[guildRow] = &guildCounter{guildRowID: guildRow, discordGuildID: w.guild, counter: counter}
	l.mu.Unlock()
	a.onlineCounter = discord.NewVoiceChannelCounter(&fakeVoiceChannel{}, "")
	reading := discord.CounterReading{Count: 4, Slots: 18, Known: true}
	if err := counter.Reconcile(reading); err != nil {
		t.Fatal(err)
	}

	// The counter moves to a channel that turns out to be deleted.
	route(first)
	counter.SetChannelID(first)
	channel.mu.Lock()
	channel.err = p21DiscordRefusal(http.StatusNotFound, 10003)
	channel.name = "something else"
	channel.mu.Unlock()
	_ = counter.Reconcile(reading)
	list := p21Layout(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID).RouteFaults
	if list == nil || len(*list) != 1 || (*list)[0].RouteKey != "ONLINE_COUNTER" || (*list)[0].PermittedAction != RepairReassignChannel {
		t.Fatalf("counter fault: %+v", list)
	}
	if got := (*list)[0].LastSuccessAt; got != "" {
		t.Fatalf("the previous channel's rename is reported as this channel's success: %s", got)
	}

	preview := w.repair(w.f.OwnerDiscordID, w.f, "ONLINE_COUNTER", second, "")
	token := decodeBody[RouteRepairResponse](t, preview).ConfirmToken
	rr := w.repair(w.f.OwnerDiscordID, w.f, "ONLINE_COUNTER", second, token)
	if rr.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", rr.Code, rr.Body.String())
	}
	if got := decodeBody[RouteRepairResponse](t, rr); got.AwaitingVerification == nil || !*got.AwaitingVerification {
		t.Fatalf("a saved counter route waits for its proof: %+v", got)
	}
	waiting := func() bool {
		return len(p21Layout(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID).RoutesAwaitingVerification) == 1
	}
	if !waiting() {
		t.Fatal("the counter's loop has not run yet")
	}
	channel.mu.Lock()
	channel.err = nil
	channel.mu.Unlock()
	counter.SetChannelID(second) // the loop's next evaluation binds the route's channel
	if !waiting() {
		t.Fatal("binding a channel is not proof")
	}
	if err := counter.Reconcile(reading); err != nil {
		t.Fatal(err)
	}
	if waiting() {
		t.Fatalf("the bound channel shows the count: %+v", counter.Health())
	}
}

func TestP23VerifiedRoleStatusTellsAChoiceFromAFaultPostgres(t *testing.T) {
	w := newP22World(t)
	a, ctx := w.a, context.Background()
	a.AdminAlerts = discord.NewAdminAlertPublisher(&p22Sender{sent: map[string]int{}}, a.ChannelRoutes)
	guildRow := mustGuildRowID(t, a, w.guild)
	answer := &p22RoleAnswer{}
	a.LinkService = linking.NewService(nil, linking.RoleAssigner(answer), linking.RoleSyncRepository(p22DueLinks{users: []string{"member-1"}}))
	see := func(f installationFixture) (string, *VerifiedRoleFault) {
		got := p21Layout(t, a, f.OrgID, f.InstallationID, f.OwnerDiscordID)
		return got.VerifiedRoleStatus, got.VerifiedRole
	}
	if status, fault := see(w.f); status != "" || fault != nil {
		t.Fatalf("nothing proven, nothing claimed: %q %+v", status, fault)
	}
	answer.err = fmt.Errorf("%w; run /setup verified-role", linking.ErrRoleNotConfigured)
	_, _ = a.LinkService.ReconcileRoles(ctx, guildRow, 10)
	if status, fault := see(w.f); status != linking.RoleHealthNotConfigured || fault != nil {
		t.Fatalf("no role is a choice: %q %+v", status, fault)
	}
	answer.err = &linking.RoleNotAssignableError{Reason: linking.RoleReasonAboveChampion, Err: fmt.Errorf("HTTP 403")}
	_, _ = a.LinkService.ReconcileRoles(ctx, guildRow, 10)
	if status, fault := see(w.f); status != linking.RoleHealthNotAssignable || fault == nil || fault.Reason != linking.RoleReasonAboveChampion || !strings.Contains(fault.Action, "above") {
		t.Fatalf("a hierarchy problem: %q %+v", status, fault)
	}
	if status, fault := see(w.other); status != "" || fault != nil {
		t.Fatalf("another customer is shown this server's role: %q %+v", status, fault)
	}
}
