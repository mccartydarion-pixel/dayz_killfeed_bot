//go:build integration

package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/routing"
)

// p21Poster is the panels' Discord: the in-memory board, plus channels that refuse every call
// (a deleted channel, a channel the bot may not write to) and a count of the calls made.
type p21Poster struct {
	*board
	mu    sync.Mutex
	fail  map[string]error
	calls map[string]int
}

func (p *p21Poster) refused(ch string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls[ch]++
	return p.fail[ch]
}

func (p *p21Poster) setFail(ch string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err == nil {
		delete(p.fail, ch)
		return
	}
	p.fail[ch] = err
}

func (p *p21Poster) callsTo(ch string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[ch]
}

func (p *p21Poster) ChannelMessageSendComplex(ch string, e *discordgo.MessageEmbed, c []discordgo.MessageComponent) (*discordgo.Message, error) {
	if err := p.refused(ch); err != nil {
		return nil, err
	}
	return p.board.ChannelMessageSendComplex(ch, e, c)
}

func (p *p21Poster) ChannelMessageEditComplex(ch, id string, e *discordgo.MessageEmbed, c []discordgo.MessageComponent) (*discordgo.Message, error) {
	if err := p.refused(ch); err != nil {
		return nil, err
	}
	return p.board.ChannelMessageEditComplex(ch, id, e, c)
}

func (p *p21Poster) ChannelMessage(ch, id string) (*discordgo.Message, error) {
	if err := p.refused(ch); err != nil {
		return nil, err
	}
	return p.board.ChannelMessage(ch, id)
}

func (p *p21Poster) ChannelMessageDelete(ch, id string) error {
	if err := p.refused(ch); err != nil {
		return err
	}
	return p.board.ChannelMessageDelete(ch, id)
}

func p21DiscordRefusal(status, code int) error {
	return &discordgo.RESTError{Response: &http.Response{StatusCode: status}, Message: &discordgo.APIErrorMessage{Code: code}}
}

func p21RouteRepair(t *testing.T, a *App, orgID, installationID int64, actor string, req routeRepairRequest) *httptest.ResponseRecorder {
	t.Helper()
	r := withPathValues(withActingUser(saasRequest(http.MethodPost, "/x", req), actor),
		map[string]string{"organizationID": strconv.FormatInt(orgID, 10), "installationID": strconv.FormatInt(installationID, 10)})
	rr := httptest.NewRecorder()
	a.handleRouteRepair(rr, r)
	return rr
}

func p21Layout(t *testing.T, a *App, orgID, installationID int64, actor string) ChannelLayoutStatusResponse {
	t.Helper()
	r := withPathValues(withActingUser(saasRequest(http.MethodGet, "/x", nil), actor),
		map[string]string{"organizationID": strconv.FormatInt(orgID, 10), "installationID": strconv.FormatInt(installationID, 10)})
	rr := httptest.NewRecorder()
	a.handleChannelLayoutStatus(rr, r)
	if rr.Code != http.StatusOK {
		t.Fatalf("layout status: %d %s", rr.Code, rr.Body.String())
	}
	return decodeBody[ChannelLayoutStatusResponse](t, rr)
}

// TestP21RouteRepairDiagnosisPreviewAndConfirmPostgres drives the whole repair surface against a
// real database with a fake Discord: a deleted panel channel is diagnosed (managers only), a
// repair is previewed without changing anything, every stale or unsafe confirmation is refused,
// and a confirmed repair moves exactly one route, after which the owning worker - not the API -
// puts up exactly one panel. A permission fault on the same channel is then retried in place.
func TestP21RouteRepairDiagnosisPreviewAndConfirmPostgres(t *testing.T) {
	a, verifier := saasIntegrationApp(t)
	ctx := context.Background()
	a.Config.DiscordGuildID = fmt.Sprintf("p21-primary-%d", time.Now().UnixNano())
	a.ChannelRoutes = routing.NewResolver(a.SaaSChannelRoutes, time.Hour) // a long TTL: only an invalidation can move a route
	a.GuildRoutePanels = repository.NewGuildRoutePanelRepository(a.DB.Pool)
	a.Servers = repository.NewServerRepository(a.DB.Pool)
	a.Bounties = repository.NewBountyRepository(a.DB.Pool)
	fixture := buildInstallationFixture(t, a, verifier)
	advanceFixtureToServerSelected(t, a, fixture)
	other := buildInstallationFixture(t, a, verifier)
	guild := fixture.DiscordGuildID
	guildRowID := mustGuildRowID(t, a, guild)

	// Channel ids are unique to this run: servers and routes of earlier runs stay in the database.
	run := fmt.Sprintf("p21-%d-", time.Now().UnixNano())
	chKill, chBounty, chNew, chOther, chVoice := run+"kill", run+"bounty", run+"new", run+"other", run+"voice"
	chStaff, chAlerts, chAlerts2, chPublic, chForeign := run+"staff", run+"alerts", run+"alerts-2", run+"public", run+"foreign"

	text := discordgo.ChannelTypeGuildText
	seedGuildChannels(verifier, guild,
		fakeGuildChannel{ID: chKill, Name: "killfeed", Type: text},
		fakeGuildChannel{ID: chBounty, Name: "bounties", Type: text},
		fakeGuildChannel{ID: chNew, Name: "bounties-new", Type: text},
		fakeGuildChannel{ID: chOther, Name: "elsewhere", Type: text},
		fakeGuildChannel{ID: chVoice, Name: "Voice", Type: discordgo.ChannelTypeGuildVoice},
		fakeGuildChannel{ID: chStaff, Name: "STAFF", Type: discordgo.ChannelTypeGuildCategory, Private: true},
		fakeGuildChannel{ID: chAlerts, Name: "alerts", Type: text, ParentID: chStaff},
		fakeGuildChannel{ID: chAlerts2, Name: "alerts-2", Type: text, ParentID: chStaff},
		fakeGuildChannel{ID: chPublic, Name: "general", Type: text},
	)
	seedGuildChannels(verifier, other.DiscordGuildID, fakeGuildChannel{ID: chForeign, Name: "theirs", Type: text})
	for _, ch := range verifier.channels[guild] {
		verifier.channelFound[guild+"|"+ch.ID] = true
	}
	verifier.channelFound[guild+"|"+chForeign] = true // Discord knows the channel; it is just not this server's

	if rr := saveChannelRoutes(t, a, fixture.OrgID, fixture.InstallationID, fixture.OwnerDiscordID, map[string]string{
		"KILLFEED": chKill, "BOUNTY": chBounty, "HEATMAPS": chBounty, "ADMIN_ALERTS": chAlerts,
	}); rr.Code != http.StatusOK {
		t.Fatalf("seed routes: %d %s", rr.Code, rr.Body.String())
	}

	poster := &p21Poster{board: newBoard(), fail: map[string]error{}, calls: map[string]int{}}
	allGuilds := func(ctx context.Context) ([]discord.GuildServers, error) {
		rows, err := a.Servers.ListActive(ctx)
		if err != nil {
			return nil, err
		}
		// This run's guild only: the database keeps the servers of earlier runs.
		var own []discord.GuildServers
		for _, g := range groupServersByGuild(rows) {
			if g.GuildRowID == guildRowID {
				own = append(own, g)
			}
		}
		if len(own) != 1 {
			return nil, fmt.Errorf("the fixture guild must have its active server, got %d", len(own))
		}
		return own, nil
	}
	// start is one process start: fault state and content hashes are in memory, the panel
	// records are in the database.
	start := func() {
		a.routePanels = discord.NewRoutePanels(poster, discord.NewRoutePanelStore(a.GuildRoutePanels))
		a.BountyBoard = discord.NewBountyBoard(a.ChannelRoutes, allGuilds, a.routePanels, a.Bounties)
	}
	start()
	a.BountyBoard.SyncOnce(ctx)
	if poster.inChannel(chBounty) != 1 {
		t.Fatalf("the bounty panel is up before the fault, live=%v", poster.all())
	}
	if faults := p21Layout(t, a, fixture.OrgID, fixture.InstallationID, fixture.OwnerDiscordID).RouteFaults; faults == nil || len(*faults) != 0 {
		t.Fatalf("a manager sees an empty list while nothing is wrong, got %v", faults)
	}

	// The owner deletes the bounty channel, and the bot restarts.
	poster.setFail(chBounty, p21DiscordRefusal(http.StatusNotFound, 10003))
	kept := verifier.channels[guild][:0]
	for _, ch := range verifier.channels[guild] {
		if ch.ID != chBounty {
			kept = append(kept, ch)
		}
	}
	verifier.channels[guild] = kept
	delete(verifier.channelFound, guild+"|"+chBounty)
	start()
	a.BountyBoard.SyncOnce(ctx)
	a.BountyBoard.SyncOnce(ctx)
	if poster.inChannel(chNew) != 0 || len(poster.all()) != 1 {
		t.Fatalf("a deleted channel never makes the bot post somewhere else, live=%v", poster.all())
	}

	// Diagnosis: route, reason, last attempt, next retry, permitted action, shared channel.
	layout := p21Layout(t, a, fixture.OrgID, fixture.InstallationID, fixture.OwnerDiscordID)
	if layout.RouteFaults == nil || len(*layout.RouteFaults) != 1 {
		t.Fatalf("one fault for this installation, got %+v", layout.RouteFaults)
	}
	fault := (*layout.RouteFaults)[0]
	if fault.RouteKey != "BOUNTY" || fault.ChannelID != chBounty || fault.Reason != discord.ChannelReasonNotFound ||
		fault.Class != discord.CounterFaultUnknownChannel || fault.PermittedAction != RepairReassignChannel ||
		fault.LastAttemptAt == "" || fault.NextRetryAt == "" || fault.Attempts != 1 ||
		len(fault.SharedWith) != 1 || fault.SharedWith[0] != "HEATMAPS" {
		t.Fatalf("diagnosis = %+v", fault)
	}

	// Only a manager reads it, and only for their own installation.
	suffix := time.Now().UnixNano()
	member := syncUser(t, a, fmt.Sprintf("p21-member-%d", suffix), "Member")
	admin := syncUser(t, a, fmt.Sprintf("p21-admin-%d", suffix), "Admin")
	for user, role := range map[string]string{member.DiscordUserID: "MEMBER", admin.DiscordUserID: "ADMIN"} {
		if _, err := a.DB.Pool.Exec(ctx, `INSERT INTO organization_members(organization_id, user_id, role) VALUES($1,$2,$3)`, fixture.OrgID, mustAppUserID(t, a, user), role); err != nil {
			t.Fatal(err)
		}
	}
	if got := p21Layout(t, a, fixture.OrgID, fixture.InstallationID, member.DiscordUserID); got.RouteFaults != nil {
		t.Fatalf("a member who is not a manager is not shown route faults, got %+v", got.RouteFaults)
	}
	if got := p21Layout(t, a, other.OrgID, other.InstallationID, other.OwnerDiscordID); got.RouteFaults == nil || len(*got.RouteFaults) != 0 {
		t.Fatalf("another customer sees none of this installation's faults, got %+v", got.RouteFaults)
	}

	repair := func(actor, routeKey, channel, token string) *httptest.ResponseRecorder {
		return p21RouteRepair(t, a, fixture.OrgID, fixture.InstallationID, actor, routeRepairRequest{RouteKey: routeKey, ChannelID: channel, ConfirmToken: token})
	}
	preview := func(actor, routeKey, channel string) RouteRepairResponse {
		t.Helper()
		rr := repair(actor, routeKey, channel, "")
		if rr.Code != http.StatusOK {
			t.Fatalf("preview %s -> %s: %d %s", routeKey, channel, rr.Code, rr.Body.String())
		}
		got := decodeBody[RouteRepairResponse](t, rr)
		if got.Applied {
			t.Fatal("a preview applies nothing")
		}
		return got
	}
	routeOf := func(key string) repository.ChannelRoute {
		t.Helper()
		routes, err := a.SaaSChannelRoutes.ListForInstallation(ctx, fixture.OrgID, fixture.InstallationID)
		if err != nil {
			t.Fatal(err)
		}
		for _, rt := range routes {
			if rt.RouteKey == key {
				return rt
			}
		}
		t.Fatalf("route %s is gone", key)
		return repository.ChannelRoute{}
	}
	before := routeOf("BOUNTY")
	unchanged := func(why string) {
		t.Helper()
		if now := routeOf("BOUNTY"); now.ChannelID != before.ChannelID || !now.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("%s: the route must be untouched, got %+v", why, now)
		}
	}

	// Who may ask, and for what.
	if rr := repair(member.DiscordUserID, "BOUNTY", chNew, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("a member cannot preview a repair: %d", rr.Code)
	}
	if rr := p21RouteRepair(t, a, other.OrgID, fixture.InstallationID, other.OwnerDiscordID, routeRepairRequest{RouteKey: "BOUNTY", ChannelID: chNew}); rr.Code != http.StatusNotFound {
		t.Fatalf("another organization cannot reach this installation: %d %s", rr.Code, rr.Body.String())
	}
	if rr := repair(fixture.OwnerDiscordID, "KILLFEED", chNew, ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("only panel routes and the alert destination are repaired here: %d", rr.Code)
	}
	if rr := repair(fixture.OwnerDiscordID, "SERVER_STATUS", chNew, ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("a route with no channel is set up in channel settings, not repaired: %d", rr.Code)
	}

	// Channels that are refused, each with its reason and no token.
	for _, tc := range []struct{ channel, blocker string }{
		{chForeign, RepairBlockChannelNotInGuild}, // another server's channel
		{chBounty, RepairBlockChannelNotInGuild},  // the deleted one cannot be retried
		{chVoice, RepairBlockWrongChannelType},
	} {
		got := preview(fixture.OwnerDiscordID, "BOUNTY", tc.channel)
		if len(got.Blockers) != 1 || got.Blockers[0] != tc.blocker || got.ConfirmToken != "" {
			t.Fatalf("%s: want blocker %s and no token, got %+v", tc.channel, tc.blocker, got)
		}
	}
	for _, missing := range [][]string{{"Send Messages"}, {"Embed Links"}, {"Read Message History"}} {
		verifier.missing[guild+"|"+chNew] = missing
		got := preview(fixture.OwnerDiscordID, "BOUNTY", chNew)
		if len(got.Blockers) != 1 || got.Blockers[0] != RepairBlockMissingPermission || len(got.MissingPermissions) != 1 || got.MissingPermissions[0] != missing[0] || got.ConfirmToken != "" {
			t.Fatalf("missing %v: got %+v", missing, got)
		}
	}
	delete(verifier.missing, guild+"|"+chNew)
	unchanged("refused previews")

	// A good preview: what moves, what stays, what is shared - and still nothing changed.
	good := preview(fixture.OwnerDiscordID, "BOUNTY", chNew)
	if good.Action != routeRepairActionMove || good.ConfirmToken == "" || good.ExpiresAt == "" || len(good.Blockers) != 0 ||
		good.CurrentChannelID != chBounty || good.NewChannelName != "bounties-new" || good.Fault == nil ||
		len(good.StaysOnCurrentChannel) != 1 || good.StaysOnCurrentChannel[0] != "HEATMAPS" || len(good.AlsoOnNewChannel) != 0 {
		t.Fatalf("preview = %+v", good)
	}
	unchanged("a preview")

	// Permission revoked between preview and confirmation: refused, and the token is spent.
	verifier.missing[guild+"|"+chNew] = []string{"Send Messages"}
	if rr := repair(fixture.OwnerDiscordID, "BOUNTY", chNew, good.ConfirmToken); rr.Code != http.StatusConflict {
		t.Fatalf("permission revoked before the confirmation: %d %s", rr.Code, rr.Body.String())
	}
	delete(verifier.missing, guild+"|"+chNew)
	if rr := repair(fixture.OwnerDiscordID, "BOUNTY", chNew, good.ConfirmToken); rr.Code != http.StatusConflict {
		t.Fatalf("a refused confirmation cannot be replayed: %d", rr.Code)
	}
	unchanged("a confirmation after the permission was revoked")

	// A token is for the channel, route and person it was previewed for.
	tok := preview(fixture.OwnerDiscordID, "BOUNTY", chNew).ConfirmToken
	if rr := repair(fixture.OwnerDiscordID, "BOUNTY", chOther, tok); rr.Code != http.StatusConflict {
		t.Fatalf("a token cannot confirm another channel: %d", rr.Code)
	}
	tok = preview(fixture.OwnerDiscordID, "BOUNTY", chNew).ConfirmToken
	if rr := repair(admin.DiscordUserID, "BOUNTY", chNew, tok); rr.Code != http.StatusConflict {
		t.Fatalf("a token cannot be confirmed by someone else: %d", rr.Code)
	}
	// Role removed between preview and confirmation.
	tok = preview(admin.DiscordUserID, "BOUNTY", chNew).ConfirmToken
	if _, err := a.DB.Pool.Exec(ctx, `UPDATE organization_members SET role='MEMBER' WHERE organization_id=$1 AND user_id=$2`, fixture.OrgID, mustAppUserID(t, a, admin.DiscordUserID)); err != nil {
		t.Fatal(err)
	}
	if rr := repair(admin.DiscordUserID, "BOUNTY", chNew, tok); rr.Code != http.StatusForbidden {
		t.Fatalf("a manager who lost the role cannot confirm: %d", rr.Code)
	}
	// Expired.
	clock := time.Now()
	a.routeRepairClock = func() time.Time { return clock }
	tok = preview(fixture.OwnerDiscordID, "BOUNTY", chNew).ConfirmToken
	clock = clock.Add(routeRepairConfirmTTL + time.Second)
	if rr := repair(fixture.OwnerDiscordID, "BOUNTY", chNew, tok); rr.Code != http.StatusConflict {
		t.Fatalf("an expired confirmation is refused: %d", rr.Code)
	}
	unchanged("refused confirmations")

	// The route is changed elsewhere after the preview (and changed back): the revision moved.
	tok = preview(fixture.OwnerDiscordID, "BOUNTY", chNew).ConfirmToken
	for _, ch := range []string{chOther, chBounty} {
		verifier.channels[guild] = append(verifier.channels[guild], fakeGuildChannel{ID: chBounty, Name: "bounties", Type: text})
		rr := saveChannelRoutes(t, a, fixture.OrgID, fixture.InstallationID, fixture.OwnerDiscordID, map[string]string{"BOUNTY": ch})
		verifier.channels[guild] = verifier.channels[guild][:len(verifier.channels[guild])-1]
		if rr.Code != http.StatusOK {
			t.Fatalf("change the route elsewhere: %d %s", rr.Code, rr.Body.String())
		}
	}
	if rr := repair(fixture.OwnerDiscordID, "BOUNTY", chNew, tok); rr.Code != http.StatusConflict {
		t.Fatalf("a route changed since the preview refuses the old confirmation: %d %s", rr.Code, rr.Body.String())
	}
	before = routeOf("BOUNTY")
	if before.ChannelID != chBounty {
		t.Fatalf("the route is back on the deleted channel, got %+v", before)
	}

	// The confirmed repair: one route moves, nothing is posted by the API.
	tok = preview(fixture.OwnerDiscordID, "BOUNTY", chNew).ConfirmToken
	callsBefore := poster.callsTo(chNew)
	rr := repair(fixture.OwnerDiscordID, "BOUNTY", chNew, tok)
	if rr.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", rr.Code, rr.Body.String())
	}
	done := decodeBody[RouteRepairResponse](t, rr)
	if !done.Applied || done.Refresh != "REQUESTED" || done.FaultStanding == nil {
		t.Fatalf("confirmation = %+v", done)
	}
	if moved := routeOf("BOUNTY"); moved.ChannelID != chNew || moved.ManagedByChampion {
		t.Fatalf("BOUNTY points at the chosen channel as a customer choice, got %+v", moved)
	}
	if routeOf("HEATMAPS").ChannelID != chBounty || routeOf("ADMIN_ALERTS").ChannelID != chAlerts || routeOf("KILLFEED").ChannelID != chKill {
		t.Fatal("no other route moves")
	}
	if poster.callsTo(chNew) != callsBefore {
		t.Fatal("the confirmation itself makes no Discord call")
	}
	if rr := repair(fixture.OwnerDiscordID, "BOUNTY", chNew, tok); rr.Code != http.StatusConflict {
		t.Fatalf("a duplicate confirmation is refused: %d", rr.Code)
	}
	// The worker that owns the panel puts it up: once, however often it runs.
	for i := 0; i < 3; i++ {
		a.BountyBoard.SyncOnce(ctx)
	}
	if poster.inChannel(chNew) != 1 {
		t.Fatalf("exactly one bounty panel in the repaired channel, live=%v", poster.all())
	}
	if rows, err := a.GuildRoutePanels.List(ctx, guildRowID, "BOUNTY"); err != nil || len(rows) != 1 || rows[0].ChannelID != chNew {
		t.Fatalf("one recorded panel, in the new channel: %+v %v", rows, err)
	}
	if faults := p21Layout(t, a, fixture.OrgID, fixture.InstallationID, fixture.OwnerDiscordID).RouteFaults; faults == nil || len(*faults) != 0 {
		t.Fatalf("no fault remains once the panel is really up, got %+v", faults)
	}
	if len(a.routePanels.Faults()) != 0 {
		t.Fatalf("the fault of the channel the route left is forgotten, got %+v", a.routePanels.Faults())
	}

	// Permission fault on the same channel: grant, then retry in place.
	poster.setFail(chNew, p21DiscordRefusal(http.StatusForbidden, 50013))
	start() // restart: the next sync really tries the channel
	a.BountyBoard.SyncOnce(ctx)
	layout = p21Layout(t, a, fixture.OrgID, fixture.InstallationID, fixture.OwnerDiscordID)
	if layout.RouteFaults == nil || len(*layout.RouteFaults) != 1 || (*layout.RouteFaults)[0].Reason != discord.ChannelReasonMissingPermission ||
		(*layout.RouteFaults)[0].PermittedAction != RepairGrantThenRetry {
		t.Fatalf("permission fault diagnosis = %+v", layout.RouteFaults)
	}
	tried := poster.callsTo(chNew)
	a.BountyBoard.SyncOnce(ctx)
	a.BountyBoard.SyncOnce(ctx)
	if poster.callsTo(chNew) != tried {
		t.Fatal("a faulted channel is not tried again inside its retry time")
	}
	poster.setFail(chNew, nil) // the owner grants the permission in Discord
	beforeRetry := routeOf("BOUNTY")
	retry := preview(fixture.OwnerDiscordID, "BOUNTY", chNew)
	if retry.Action != routeRepairActionRetry || retry.ConfirmToken == "" || retry.Fault == nil {
		t.Fatalf("retry preview = %+v", retry)
	}
	a.BountyBoard.SyncOnce(ctx)
	if poster.callsTo(chNew) != tried {
		t.Fatal("a preview does not start the retry")
	}
	rr = repair(fixture.OwnerDiscordID, "BOUNTY", chNew, retry.ConfirmToken)
	if rr.Code != http.StatusOK {
		t.Fatalf("confirm retry: %d %s", rr.Code, rr.Body.String())
	}
	retried := decodeBody[RouteRepairResponse](t, rr)
	if !retried.Applied || retried.FaultStanding == nil || !*retried.FaultStanding {
		t.Fatalf("the fault stands until Discord accepts a call: %+v", retried)
	}
	if now := routeOf("BOUNTY"); !now.UpdatedAt.Equal(beforeRetry.UpdatedAt) {
		t.Fatal("retrying the same channel writes nothing")
	}
	a.BountyBoard.SyncOnce(ctx)
	a.BountyBoard.SyncOnce(ctx)
	if poster.callsTo(chNew) == tried || poster.inChannel(chNew) != 1 || len(a.routePanels.Faults()) != 0 {
		t.Fatalf("the confirmed retry recovers the recorded panel without a second one: calls %d -> %d live=%v faults=%+v",
			tried, poster.callsTo(chNew), poster.all(), a.routePanels.Faults())
	}

	// The alert destination: a channel everyone can read is refused. Phase 2.1 only warned and
	// still issued a token; Phase 2.2 (section 2) makes it a blocker. The older warning is kept
	// beside the blocker so a website that only knows it still says why.
	if got := preview(fixture.OwnerDiscordID, "ADMIN_ALERTS", chPublic); len(got.Warnings) != 1 || got.Warnings[0] != RepairWarnAlertsNotPrivate ||
		len(got.Blockers) != 1 || got.Blockers[0] != RepairBlockAlertsNotStaffOnly || got.ConfirmToken != "" {
		t.Fatalf("public alert channel preview = %+v", got)
	}
	if got := preview(fixture.OwnerDiscordID, "ADMIN_ALERTS", chAlerts2); len(got.Warnings) != 0 || got.ConfirmToken == "" {
		t.Fatalf("private alert channel preview = %+v", got)
	}
}
