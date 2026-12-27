//go:build integration

package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/channelmodules"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/factionhub"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// What the review of the official channels found: work that stopped half-way, answers that got
// lost, and requests nobody could answer any more.

// --- setup ----------------------------------------------------------------------------------------

// hangUp is a Discord that ends the website's request at the first channel anyone creates, as the
// website does when it stops waiting.
type hangUp struct {
	*fakeDiscordVerifier
	end context.CancelFunc
}

func (h *hangUp) CreateGuildCategory(guildID, name string) (*discord.RawGuildChannel, error) {
	h.end()
	return h.fakeDiscordVerifier.CreateGuildCategory(guildID, name)
}

// abandoned sends a request whose sender stops waiting as soon as the bot creates a channel.
func (w *moduleWorld) abandoned(f installationFixture, body any, handle http.HandlerFunc) *httptest.ResponseRecorder {
	w.t.Helper()
	ctx, end := context.WithCancel(context.Background())
	defer end()
	w.a.saasDiscordVerifier = &hangUp{w.disc, end}
	defer func() { w.a.saasDiscordVerifier = w.disc }()
	req := withPathValues(withActingUser(saasRequest(http.MethodPost, "/x", body), f.OwnerDiscordID),
		map[string]string{"organizationID": strconv.FormatInt(f.OrgID, 10), "installationID": strconv.FormatInt(f.InstallationID, 10)})
	rr := httptest.NewRecorder()
	handle(rr, req.WithContext(ctx))
	if ctx.Err() == nil {
		w.t.Fatal("nothing was created, so the request was never given up")
	}
	return rr
}

func TestReviewFirstSetupMakesTheKillfeedFirstPostgres(t *testing.T) {
	w := newModuleWorld(t)
	f := w.a1
	rr := w.abandoned(f, autoSetupChannelsRequest{}, w.a.handleAutoSetupChannels)
	if rr.Code != http.StatusOK {
		t.Fatalf("%d: %s", rr.Code, rr.Body.String())
	}
	resp := decodeBody[AutoSetupChannelsResponse](t, rr)
	if !resp.Configured || resp.Routes["KILLFEED"].ChannelID == "" || len(resp.Modules) != len(channelmodules.Types) {
		t.Fatalf("configured %v, killfeed %q, %d official channels", resp.Configured, resp.Routes["KILLFEED"].ChannelID, len(resp.Modules))
	}
	at := map[string]int{}
	for n, ch := range w.disc.channels[f.DiscordGuildID] {
		at[ch.ID] = n
	}
	standard, official := 0, len(at)
	for key, r := range resp.Routes {
		if !channelmodules.OnlyRoute(key) {
			standard = max(standard, at[r.ChannelID])
		}
	}
	for _, m := range resp.Modules {
		switch {
		case m.Type == channelmodules.Bounties || m.Type == channelmodules.FactionRecruitment:
			// One channel for both, and the standard layout's: not a second one.
			if m.Outcome != moduleKept {
				t.Errorf("%s: %s, want the standard channel kept", m.Type, m.Outcome)
			}
		case m.Outcome != moduleCreated:
			t.Errorf("%s: %s %s", m.Type, m.Outcome, m.Detail)
		default:
			official = min(official, at[m.ChannelID])
		}
	}
	if standard >= official {
		t.Fatalf("an official channel (%d) was created before a standard one (%d)", official, standard)
	}
	for _, typ := range channelmodules.Types {
		w.panel(f, typ.Key)
	}
	channels := len(w.disc.channels[f.DiscordGuildID])
	again := decodeBody[AutoSetupChannelsResponse](t, autoSetupChannels(t, w.a, f.OrgID, f.InstallationID, f.OwnerDiscordID, false))
	if !again.Configured || len(w.disc.channels[f.DiscordGuildID]) != channels {
		t.Fatalf("running it again: configured %v (%s), %d channels, want %d", again.Configured, again.Reason, len(w.disc.channels[f.DiscordGuildID]), channels)
	}
}

func TestReviewSetupFinishesWhenTheWebsiteStopsWaitingPostgres(t *testing.T) {
	w := newModuleWorld(t)
	f := w.a1
	rr := w.abandoned(f, map[string]any{"types": allModuleKeys()}, w.a.handleModulesSetup)
	if rr.Code != http.StatusOK {
		t.Fatalf("%d: %s", rr.Code, rr.Body.String())
	}
	for _, typ := range channelmodules.Types {
		s := w.state(f, typ.Key)
		if ch, _ := s["channelId"].(string); ch == "" || len(w.msgs.in(ch)) != 1 {
			t.Errorf("%s: %v", typ.Key, s)
		}
	}
}

// --- the panel worker -------------------------------------------------------------------------------

func TestReviewDashboardDoesNotWaitForTheWholeRefreshPostgres(t *testing.T) {
	w := newModuleWorld(t)
	ctx := context.Background()
	f := w.a1
	w.setup(f)
	b := w.a.moduleBoards
	// Only this server: the ones other tests left in the database use the same made-up channel IDs.
	list := b.list
	b.list = func(ctx context.Context) (mine []repository.ModuleTarget, err error) {
		all, err := list(ctx)
		for _, t := range all {
			if t.InstallationID == f.InstallationID {
				mine = append(mine, t)
			}
		}
		return mine, err
	}
	rich := w.state(f, channelmodules.RichList)["channelId"].(string)
	started, release := make(chan struct{}), make(chan struct{})
	var built []string
	for key, build := range b.build {
		b.build[key] = func(ctx context.Context, sc moduleScope) (discord.PanelContent, error) {
			if built = append(built, key); len(built) == 1 { // one panel at a time, so this needs no lock
				close(started)
				<-release
			}
			return build(ctx, sc)
		}
	}
	pass := make(chan struct{})
	go func() { defer close(pass); b.Sync(ctx, nil) }()
	<-started
	// Whoever runs out of time stops waiting, although the pass is still busy.
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	gaveUp := make(chan struct{})
	go func() { defer close(gaveUp); b.SyncInstallation(short, f.InstallationID, nil) }()
	select {
	case <-gaveUp:
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting for the pass after its time was up")
	}
	// The owner moves a channel meanwhile. Their refresh is next, not after every other panel, and
	// the pass, which listed its channels before that, doesn't write into the old one again.
	moved, _ := w.disc.createFakeChannel(f.DiscordGuildID, "top-money", discordgo.ChannelTypeGuildText, "")
	if err := w.a.SaaSChannelRoutes.UpsertRoute(ctx, f.OrgID, f.InstallationID, "RICH_LIST", moved.ID, false); err != nil {
		t.Fatal(err)
	}
	directed := make(chan struct{})
	go func() {
		defer close(directed)
		b.SyncInstallation(ctx, f.InstallationID, map[string]bool{channelmodules.RichList: true})
	}()
	time.Sleep(200 * time.Millisecond) // until it waits in line
	close(release)
	<-directed
	<-pass
	if len(built) < len(channelmodules.Types) || !slices.Contains(built[1:3], channelmodules.RichList) {
		t.Fatalf("the refresh was not served next: %v", built)
	}
	if n, m := len(w.msgs.in(rich)), len(w.msgs.in(moved.ID)); n != 0 || m != 1 {
		t.Fatalf("%d panels in the old channel and %d in the new one", n, m)
	}
}

// --- payments whose answer is lost -------------------------------------------------------------------

// lostAnswers is a database connection that can lose the answer to a commit: the change is saved,
// and the caller sees the connection drop.
type lostAnswers struct {
	loseNext atomic.Bool // the next commit's answer
	thenDown atomic.Bool // and no new connection after it
	down     atomic.Bool
}

type lossyConn struct {
	net.Conn
	l    *lostAnswers
	lose bool
}

func (c *lossyConn) Write(b []byte) (int, error) {
	if strings.Contains(string(b), "commit") && c.l.loseNext.CompareAndSwap(true, false) {
		c.lose = true
		if c.l.thenDown.Load() {
			c.l.down.Store(true)
		}
	}
	return c.Conn.Write(b)
}

func (c *lossyConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if c.lose && n > 0 { // the server has answered, so the change is in
		_ = c.Conn.Close()
		return 0, errors.New("connection reset")
	}
	return n, err
}

func (w *moduleWorld) losing() *lostAnswers {
	w.t.Helper()
	l := &lostAnswers{}
	cfg := w.a.DB.Pool.Config()
	cfg.MinConns, cfg.MaxConns = 0, 2
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if l.down.Load() {
			return nil, errors.New("no route to the database")
		}
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &lossyConn{Conn: c, l: l}, nil
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(pool.Close)
	w.a.EconomyChannels = repository.NewEconomyChannelsRepository(pool)
	return l
}

func TestReviewTransferWithALostAnswerPostgres(t *testing.T) {
	w := newModuleWorld(t)
	f, a, b := w.a1, w.players[0], w.players[1]
	w.setup(f)
	pa, pb := w.linkPlayer(f, a, "Alpha_One"), w.linkPlayer(f, b, "Bravo_Two")
	w.fund(f, pa, 1000)
	l := w.losing()
	send := func(amount string) string {
		t.Helper()
		return w.says(w.submit(f, a, "sendask", map[string]string{"to": "Bravo_Two", "amount": amount}), "Check the transfer").button(t, "Send")
	}
	has := func(x, y int64) {
		t.Helper()
		if gx, gy := w.balance(f, pa), w.balance(f, pb); gx != x || gy != y {
			t.Fatalf("balances %d and %d, want %d and %d", gx, gy, x, y)
		}
	}
	// The books are asked, so the player hears that it worked.
	l.loseNext.Store(true)
	w.says(w.press(f, a, send("100"), nil), "sent to **Bravo\\_Two**. Your balance is 900")
	has(900, 100)
	// Not even that works: the retry is the same request and moves nothing a second time.
	confirm := send("200")
	l.loseNext.Store(true)
	l.thenDown.Store(true)
	unsure := w.says(w.press(f, a, confirm, nil), "can't tell yet")
	if unsure.button(t, "Try again") != confirm {
		t.Fatal("the retry is a different request")
	}
	w.says(w.press(f, a, confirm, nil), "can't tell yet")
	l.down.Store(false)
	has(700, 300)
	w.says(w.press(f, a, confirm, nil), "Already sent")
	has(700, 300)
	// The database was gone before anything was saved: the player reads that, and may retry.
	confirm = send("300")
	if _, err := w.a.DB.Pool.Exec(context.Background(), `CREATE FUNCTION review_fail() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'broken'; END $$ LANGUAGE plpgsql; CREATE TRIGGER review_fail BEFORE INSERT ON point_transfers FOR EACH ROW EXECUTE FUNCTION review_fail()`); err != nil {
		t.Fatal(err)
	}
	drop := func() {
		_, _ = w.a.DB.Pool.Exec(context.Background(), `DROP TRIGGER IF EXISTS review_fail ON point_transfers; DROP FUNCTION IF EXISTS review_fail`)
	}
	t.Cleanup(drop)
	failed := w.says(w.press(f, a, confirm, nil), "didn't go through, and nothing was moved")
	has(700, 300)
	drop()
	w.says(w.press(f, a, failed.button(t, "Try again"), nil), "Your balance is 400")
	has(400, 600)
	// A confirmation that is too old moves nothing, but still tells what became of it.
	old := interactionID(time.Now().Add(-time.Hour))
	if _, err := w.a.EconomyChannels.Transfer(context.Background(), repository.TransferRequest{GuildID: w.guildOf(f), SenderID: pa, RecipientID: pb, Amount: 50, Key: old}); err != nil {
		t.Fatal(err)
	}
	w.says(w.press(f, a, w.id(f, "sendok", pb, 50, old), nil), "Already sent")
	w.says(w.press(f, a, w.id(f, "sendok", pb, 60, interactionID(time.Now().Add(-time.Hour))), nil), "expired")
	has(350, 650)
	w.ledgerIntegrity(f)
	// Points from a friend are not earned: not on the disconnect card either.
	var dayz string
	if err := w.a.DB.Pool.QueryRow(context.Background(), `SELECT dayz_player_id FROM players WHERE id=$1`, pb).Scan(&dayz); err != nil {
		t.Fatal(err)
	}
	if got, err := w.a.Economy.EarnedSince(context.Background(), w.guildOf(f), dayz, time.Now().Add(-time.Hour)); err != nil || got != 0 {
		t.Fatalf("earned %d (%v), want 0", got, err)
	}
}

func TestReviewBountyWithALostAnswerIsAnnouncedOncePostgres(t *testing.T) {
	w := newModuleWorld(t)
	f, a := w.a1, w.players[0]
	w.setup(f)
	pa, target := w.linkPlayer(f, a, "Alpha_One"), w.linkPlayer(f, w.players[2], "Target_X")
	w.fund(f, pa, 5000)
	l := w.losing()
	announced := func(want int) {
		t.Helper()
		if len(w.bot.events) != want {
			t.Fatalf("%d announcements, want %d", len(w.bot.events), want)
		}
	}
	// In the bounties channel.
	place := w.submit(f, a, "btyask", map[string]string{"to": "Target_X", "amount": "300"}).button(t, "Place it")
	l.loseNext.Store(true)
	w.says(w.press(f, a, place, nil), "Your balance is 4,700")
	announced(1)
	w.says(w.press(f, a, place, nil), "already placed")
	announced(1)
	// In the bank: found at once, and found only later by looking at the status.
	bank := func(amount int64) string {
		return w.id(f, "bkok", bankBounty, target, amount, interactionID(time.Now()))
	}
	confirm := bank(400)
	l.loseNext.Store(true)
	if got := w.says(w.press(f, a, confirm, nil), "400"); strings.Contains(got.text(), "already gone through") {
		t.Fatalf("a first payment reads as a repeat: %s", got.text())
	}
	announced(2)
	w.says(w.press(f, a, confirm, nil), "already gone through")
	announced(2)
	confirm = bank(500)
	l.loseNext.Store(true)
	l.thenDown.Store(true)
	waiting := w.says(w.press(f, a, confirm, nil), "can't say yet")
	announced(2)
	l.down.Store(false)
	w.says(w.tap(f, a, waiting, "View transaction status"), "500")
	announced(3)
	w.says(w.tap(f, a, waiting, "View transaction status"), "500")
	announced(3)
	if n := w.count(`SELECT COUNT(*) FROM bounties WHERE guild_id=$1`, w.guildOf(f)); n != 3 || w.balance(f, pa) != 3800 {
		t.Fatalf("%d bounties, balance %d", n, w.balance(f, pa))
	}
	w.ledgerIntegrity(f)
}

// --- requests that must keep an answer ---------------------------------------------------------------

func TestReviewRegistrationSurvivesATimeoutPostgres(t *testing.T) {
	w := newModuleWorld(t)
	ctx := context.Background()
	f, user := w.a1, w.players[0]
	w.setup(f)
	w.expect(w.do("PUT", w.url(f, "/settings"), f.OwnerDiscordID, map[string]any{"factions": map[string]any{"registrationApproval": true, "rankingMetric": "KILLS"}}), 200, "approval on")
	w.says(w.register(f, user, "Night Wolves", "NW"), "with staff")
	list, _, err := w.a.FactionHub.PendingRegistrations(ctx, f.InstallationID, 5)
	if err != nil || len(list) != 1 {
		t.Fatalf("%v %v", list, err)
	}
	drop := func() {
		_, _ = w.a.DB.Pool.Exec(ctx, `DROP TRIGGER IF EXISTS review_slow ON hub_factions; DROP FUNCTION IF EXISTS review_slow`)
	}
	t.Cleanup(drop)
	if _, err := w.a.DB.Pool.Exec(ctx, `CREATE FUNCTION review_slow() RETURNS trigger AS $$ BEGIN PERFORM pg_sleep(20); RETURN NEW; END $$ LANGUAGE plpgsql; CREATE TRIGGER review_slow BEFORE INSERT ON hub_factions FOR EACH ROW EXECUTE FUNCTION review_slow()`); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if _, _, err := w.a.FactionHub.ReviewRegistration(short, f.OrgID, f.InstallationID, list[0].ID, true, "staff", 0); err == nil {
		t.Fatal("the slow database answered in time")
	}
	drop()
	// Still with staff, and the next press approves it.
	ok := w.says(w.press(f, "staff", w.id(f, "regnext"), nil, asStaff), "Night Wolves").button(t, "Approve")
	w.says(w.press(f, "staff", ok, nil, asStaff), "approved")
	if n := w.count(`SELECT COUNT(*) FROM faction_registration_requests WHERE id=$1 AND status='APPROVED' AND faction_id=$2`, list[0].ID, w.factionID(f, "NW")); n != 1 {
		t.Fatal("the approved request doesn't name its faction")
	}
	// A full server leaves the request waiting too.
	w.says(w.register(f, w.players[1], "Bears", "BR"), "with staff")
	list, _, _ = w.a.FactionHub.PendingRegistrations(ctx, f.InstallationID, 5)
	if _, _, err := w.a.FactionHub.ReviewRegistration(ctx, f.OrgID, f.InstallationID, list[0].ID, true, "staff", 1); !errors.Is(err, factionhub.ErrFactionLimitReached) {
		t.Fatalf("over the limit: %v", err)
	}
	w.says(w.panel(f, channelmodules.FactionRegistration), "1 registration is waiting")
}

func TestReviewWaitingRequestsKeepTheirButtonPostgres(t *testing.T) {
	w := newModuleWorld(t)
	ctx := context.Background()
	f, lead := w.a1, w.players[0]
	w.setup(f)
	approval := func(on bool) {
		t.Helper()
		w.expect(w.do("PUT", w.url(f, "/settings"), f.OwnerDiscordID, map[string]any{"factions": map[string]any{"registrationApproval": on, "rankingMetric": "KILLS"}}), 200, "approval")
	}
	approval(true)
	w.register(f, lead, "Alpha", "AAA")
	approval(false)
	review := w.says(w.panel(f, channelmodules.FactionRegistration), "still waiting for staff").button(t, "Review (staff)")
	w.says(w.press(f, "staff", w.press(f, "staff", review, nil, asStaff).button(t, "Approve"), nil, asStaff), "approved")
	if hasButton(w.panel(f, channelmodules.FactionRegistration), "Review") {
		t.Fatal("the review button stayed with nothing to review")
	}
	// The same for claims when fighting starts to decide.
	server := w.server(f)
	claim := w.press(f, lead, w.id(f, "claim"), nil)
	menu := claim.button(t, "Choose a territory")
	zone := claim.data.Components[0].(discordgo.ActionsRow).Components[0].(discordgo.SelectMenu).Options[0].Value
	w.says(w.press(f, lead, menu, []string{zone}), "with staff")
	if _, err := w.a.DB.Pool.Exec(ctx, `INSERT INTO territory_settings(server_id,enabled) VALUES($1,TRUE) ON CONFLICT (server_id) DO UPDATE SET enabled=TRUE`, server); err != nil {
		t.Fatal(err)
	}
	review = w.says(w.panel(f, channelmodules.TerritoryControl), "1 claim sent earlier").button(t, "Review claims")
	c, _, err := w.a.FactionHub.PendingTerritoryClaims(ctx, f.InstallationID, 1)
	if err != nil || len(c) != 1 {
		t.Fatal(c, err)
	}
	// A claim whose hand-over ran out of time goes back to waiting although that time is over.
	if _, err := w.a.FactionHub.ReviewTerritoryClaim(ctx, f.InstallationID, c[0].ID, true, "staff"); err != nil {
		t.Fatal(err)
	}
	over, cancel := context.WithCancel(ctx)
	cancel()
	if err := w.a.FactionHub.ReopenTerritoryClaim(over, c[0].ID); err != nil {
		t.Fatal(err)
	}
	w.says(w.press(f, "staff", w.press(f, "staff", review, nil, asStaff).button(t, "Approve"), nil, asStaff), "now holds")
	if hasButton(w.panel(f, channelmodules.TerritoryControl), "Review") {
		t.Fatal("the claims button stayed with nothing to review")
	}
}

func hasButton(r moduleReply, label string) bool {
	for _, row := range r.data.Components {
		for _, c := range row.(discordgo.ActionsRow).Components {
			if b, ok := c.(discordgo.Button); ok && strings.HasPrefix(b.Label, label) {
				return true
			}
		}
	}
	return false
}

func TestReviewMapWithoutTerritoriesPostgres(t *testing.T) {
	w := newModuleWorld(t)
	f, lead := w.a1, w.players[0]
	w.setup(f)
	w.register(f, lead, "Alpha", "AAA")
	if _, err := w.a.DB.Pool.Exec(context.Background(), `INSERT INTO shop_delivery_settings(installation_id,organization_id,map_key) VALUES($1,$2,'nasdara') ON CONFLICT (installation_id) DO UPDATE SET map_key='nasdara'`, f.InstallationID, f.OrgID); err != nil {
		t.Fatal(err)
	}
	panel := w.says(w.panel(f, channelmodules.TerritoryControl), "no territories yet")
	for _, label := range []string{"Claim", "Set holder", "Review"} {
		if hasButton(panel, label) {
			t.Errorf("%s is offered on a map without territories", label)
		}
	}
	// A button of the panel as it was before.
	w.says(w.press(f, lead, w.id(f, "claim"), nil), "no territories yet")
	w.says(w.press(f, "staff", w.id(f, "terrset"), nil, asStaff), "no territories yet")
}

func TestReviewInvitationsRunOutPostgres(t *testing.T) {
	w := newModuleWorld(t)
	ctx := context.Background()
	f, lead := w.a1, w.players[0]
	w.setup(f)
	w.register(f, lead, "Alpha", "AAA")
	faction, leader := w.factionID(f, "AAA"), mustAppUserID(t, w.a, lead)
	invite := func(user int64) error {
		return w.a.FactionHub.InvitePlayer(ctx, f.OrgID, f.InstallationID, faction, leader, user)
	}
	var users []int64
	for n := range 26 {
		id := syncUser(t, w.a, fmt.Sprintf("review-%d-%d", time.Now().UnixNano(), n), fmt.Sprintf("Silent %d", n)).ID
		users = append(users, id)
	}
	for _, u := range users[:25] {
		if err := invite(u); err != nil {
			t.Fatal(err)
		}
	}
	if err := invite(users[25]); !errors.Is(err, repository.ErrTooManyOpen) {
		t.Fatalf("the 26th: %v", err)
	}
	if err := invite(users[0]); !errors.Is(err, repository.ErrTooManyOpen) {
		t.Fatalf("a repeat: %v", err)
	}
	age := func(days int) {
		t.Helper()
		if _, err := w.a.DB.Pool.Exec(ctx, `UPDATE hub_faction_invites SET created_at=NOW()-make_interval(days => $2) WHERE faction_id=$1`, faction, days); err != nil {
			t.Fatal(err)
		}
	}
	age(repository.InviteDays - 1)
	if err := invite(users[25]); !errors.Is(err, repository.ErrTooManyOpen) {
		t.Fatalf("a day early: %v", err)
	}
	mine, err := w.a.FactionHub.Invites(ctx, f.InstallationID, users[0], 5)
	if err != nil || len(mine) != 1 {
		t.Fatal(mine, err)
	}
	age(repository.InviteDays + 1)
	if list, err := w.a.FactionHub.Invites(ctx, f.InstallationID, users[0], 5); err != nil || len(list) != 0 {
		t.Fatalf("a run-out invitation is still shown: %v %v", list, err)
	}
	if _, err := w.a.FactionHub.AnswerInvite(ctx, f.OrgID, f.InstallationID, mine[0].ID, users[0], true); !errors.Is(err, repository.ErrRequestClosed) {
		t.Fatalf("a run-out invitation was accepted: %v", err)
	}
	for _, u := range []int64{users[25], users[0]} { // somebody new, and somebody who let it run out
		if err := invite(u); err != nil {
			t.Fatal(err)
		}
	}
	if list, err := w.a.FactionHub.Invites(ctx, f.InstallationID, users[0], 5); err != nil || len(list) != 1 {
		t.Fatalf("the new invitation: %v %v", list, err)
	}
}

func TestReviewStaffReachEveryFactionPostgres(t *testing.T) {
	w := newModuleWorld(t)
	ctx := context.Background()
	f := w.a1
	w.setup(f)
	want := map[string]bool{}
	oldest := ""
	for n := range 103 {
		u := syncUser(t, w.a, fmt.Sprintf("chief-%d-%d", time.Now().UnixNano(), n), fmt.Sprintf("Chief %d", n))
		made, err := w.a.FactionHub.CreateFaction(ctx, f.OrgID, f.InstallationID, u.ID, repository.HubFactionInput{Name: fmt.Sprintf("Clan %d", n), Tag: fmt.Sprintf("C%d", n), RecruitmentStatus: factionhub.RecruitmentClosed})
		if err != nil {
			t.Fatal(err)
		}
		want[fmt.Sprint(made.ID)] = true
		if n == 0 {
			oldest = fmt.Sprint(made.ID)
		}
	}
	pick := w.press(f, "staff", w.id(f, "terrset"), nil, asStaff)
	zone := pick.data.Components[0].(discordgo.ActionsRow).Components[0].(discordgo.SelectMenu).Options[0].Value
	page := w.press(f, "staff", pick.button(t, "Choose a territory"), []string{zone}, asStaff)
	for pages := 1; ; pages++ {
		menu := page.data.Components[0].(discordgo.ActionsRow).Components[0].(discordgo.SelectMenu)
		if menu.Options[0].Value != "0" {
			t.Fatal("a page without Nobody")
		}
		for _, o := range menu.Options[1:] {
			if !want[o.Value] {
				t.Fatalf("%s is listed twice or doesn't belong here", o.Label)
			}
			delete(want, o.Value)
		}
		if !hasButton(page, "More factions") {
			if pages != 5 || !hasButton(page, "Back to the first") {
				t.Fatalf("%d pages", pages)
			}
			w.says(w.press(f, "staff", menu.CustomID, []string{oldest}, asStaff), "Clan 0")
			break
		}
		page = w.press(f, "staff", page.button(t, "More factions"), nil, asStaff)
	}
	if len(want) != 0 {
		t.Fatalf("%d factions are on no page", len(want))
	}
	w.says(w.panel(f, channelmodules.TerritoryControl), "Clan 0")
}
