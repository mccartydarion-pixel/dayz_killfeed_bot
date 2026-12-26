//go:build integration

package app

import (
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/routing"
)

// Phase 2.1, section 10: the access matrix of the two things Phase 2.1 added to the channel
// surface - the routeFaults list on GET .../channels/layout and POST .../channels/route-repair
// (preview without a token, confirmation with one) - recorded in the form and in the world of
// the L05 matrix (l05_authorization_matrix_integration_test.go): who asked, for which
// installation, and what came back: status, error code, response shape, audit rows, rows written.
// routeFaults visibility is the response shape: the key is present for a reader who is shown the
// list and absent for one who is not.
//
// The rows are compared with p21RouteRepairMatrixGolden, so a change to who may read or repair
// shows up as a diff of that table. Set P21_AUTH_MATRIX_OUT to a file path to write the rows.

func TestP21RouteRepairAuthorizationMatrix(t *testing.T) {
	w := newL05World(t)
	a := w.a
	a.ChannelRoutes = routing.NewResolver(a.SaaSChannelRoutes, time.Hour)
	a.GuildRoutePanels = repository.NewGuildRoutePanelRepository(a.DB.Pool)
	a.Servers = repository.NewServerRepository(a.DB.Pool)
	// This process tracks panel faults (none is standing): a reader who is shown them gets a list.
	a.routePanels = discord.NewRoutePanels(newBoard(), discord.NewRoutePanelStore(a.GuildRoutePanels))

	const g = "route-repair"
	text := discordgo.ChannelTypeGuildText
	feed, bounty, fresh, other, foreign, foreignFeed := "p21a-g1-feed", "p21a-g1-bounty", "p21a-g1-new", "p21a-g1-other", "p21a-g2-theirs", "p21a-g2-feed"
	seedGuildChannels(w.v, w.a1.DiscordGuildID,
		fakeGuildChannel{ID: feed, Name: "killfeed", Type: text},
		fakeGuildChannel{ID: bounty, Name: "bounties", Type: text},
		fakeGuildChannel{ID: fresh, Name: "bounties-new", Type: text},
		fakeGuildChannel{ID: other, Name: "elsewhere", Type: text})
	seedGuildChannels(w.v, w.c.DiscordGuildID, fakeGuildChannel{ID: foreign, Name: "theirs", Type: text}, fakeGuildChannel{ID: foreignFeed, Name: "their-killfeed", Type: text})
	for _, id := range []string{feed, bounty, fresh, other} {
		w.v.channelFound[w.a1.DiscordGuildID+"|"+id] = true
	}
	w.v.channelFound[w.c.DiscordGuildID+"|"+foreign] = true
	w.v.channelFound[w.c.DiscordGuildID+"|"+foreignFeed] = true
	for _, f := range []installationFixture{w.a1, w.a2} {
		if rr := saveChannelRoutes(t, a, f.OrgID, f.InstallationID, w.actors["owner"], map[string]string{"KILLFEED": feed, "BOUNTY": bounty}); rr.Code != http.StatusOK {
			t.Fatalf("seed route: %d %s", rr.Code, rr.Body.String())
		}
	}
	if rr := saveChannelRoutes(t, a, w.c.OrgID, w.c.InstallationID, w.actors["ownerC"], map[string]string{"KILLFEED": foreignFeed, "BOUNTY": foreign}); rr.Code != http.StatusOK {
		t.Fatalf("seed route: %d %s", rr.Code, rr.Body.String())
	}

	layout := func(actor string, f installationFixture) l05Req {
		return l05Req{handler: a.handleChannelLayoutStatus, method: http.MethodGet, actor: actor, org: f.OrgID, inst: f.InstallationID}
	}
	repair := func(actor string, f installationFixture, route, channel, token string) l05Req {
		return l05Req{handler: a.handleRouteRepair, method: http.MethodPost, actor: actor, org: f.OrgID, inst: f.InstallationID,
			body: routeRepairRequest{RouteKey: route, ChannelID: channel, ConfirmToken: token}}
	}
	// token previews a repair as actor, outside the matrix, and returns its confirmation token.
	token := func(actor string, f installationFixture) string {
		t.Helper()
		rr := w.send(repair(actor, f, "BOUNTY", fresh, ""))
		if rr.Code != http.StatusOK {
			t.Fatalf("preview as %s: %d %s", actor, rr.Code, rr.Body.String())
		}
		tok := decodeBody[RouteRepairResponse](t, rr).ConfirmToken
		if tok == "" {
			t.Fatalf("preview as %s gave no confirmation token: %s", actor, rr.Body.String())
		}
		return tok
	}
	everyone := []string{"owner", "orgAdmin", "orgMember", "administrator", "moderator", "gatekeeper", "player", "adminA2", "ownerC", "anonymous"}

	// Who is shown routeFaults, and who may preview a repair.
	for _, actor := range everyone {
		w.record(g, "layout (GET channels/layout)", "a1", layout(actor, w.a1))
	}
	for _, actor := range everyone {
		w.record(g, "preview (POST channels/route-repair)", "a1, own channel", repair(actor, w.a1, "BOUNTY", fresh, ""))
	}
	for _, actor := range []string{"owner", "orgAdmin", "administrator", "adminA2", "orgMember"} {
		w.record(g, "layout (GET channels/layout)", "a2 (same Discord server)", layout(actor, w.a2))
		w.record(g, "preview (POST channels/route-repair)", "a2 (same Discord server)", repair(actor, w.a2, "BOUNTY", fresh, ""))
	}
	w.record(g, "layout (GET channels/layout)", "c (own installation)", layout("ownerC", w.c))
	w.record(g, "layout (GET channels/layout)", "c", layout("owner", w.c))
	mixed := layout("owner", w.a1)
	mixed.inst = w.c.InstallationID
	w.record(g, "layout (GET channels/layout)", "path: organization A + installation c", mixed)
	mixed = layout("ownerC", w.a1)
	mixed.org = w.c.OrgID
	w.record(g, "layout (GET channels/layout)", "path: organization C + installation a1", mixed)

	w.record(g, "preview (POST channels/route-repair)", "c, channel of the first Discord server", repair("ownerC", w.c, "BOUNTY", fresh, ""))
	w.record(g, "preview (POST channels/route-repair)", "c", repair("owner", w.c, "BOUNTY", foreign, ""))
	mixed = repair("owner", w.a1, "BOUNTY", fresh, "")
	mixed.inst = w.c.InstallationID
	w.record(g, "preview (POST channels/route-repair)", "path: organization A + installation c", mixed)
	mixed = repair("ownerC", w.a1, "BOUNTY", fresh, "")
	mixed.org = w.c.OrgID
	w.record(g, "preview (POST channels/route-repair)", "path: organization C + installation a1", mixed)
	w.record(g, "preview (POST channels/route-repair)", "a1, channel of the other Discord server", repair("owner", w.a1, "BOUNTY", foreign, ""))
	w.record(g, "preview (POST channels/route-repair)", "a1, channel of the other Discord server", repair("orgMember", w.a1, "BOUNTY", foreign, ""))
	w.record(g, "preview (POST channels/route-repair)", "a1, a route this surface does not repair (KILLFEED)", repair("owner", w.a1, "KILLFEED", fresh, ""))
	w.record(g, "preview (POST channels/route-repair)", "a1, a route this surface does not repair (KILLFEED)", repair("player", w.a1, "KILLFEED", fresh, ""))
	w.record(g, "preview (POST channels/route-repair)", "a1, unknown route key", repair("owner", w.a1, "NOT_A_ROUTE", fresh, ""))
	w.record(g, "preview (POST channels/route-repair)", "a1, a route that has no channel", repair("owner", w.a1, "SERVER_STATUS", fresh, ""))

	// Confirmations: the token is for the person, organization, installation, route and channel
	// it was previewed for; every refusal writes nothing.
	for _, actor := range []string{"orgAdmin", "orgMember", "administrator", "player", "ownerC", "anonymous"} {
		w.record(g, "confirm (POST channels/route-repair + token)", "a1, token previewed by owner", repair(actor, w.a1, "BOUNTY", fresh, token("owner", w.a1)))
	}
	stolen := repair("ownerC", w.c, "BOUNTY", fresh, token("owner", w.a1))
	w.record(g, "confirm (POST channels/route-repair + token)", "c, token previewed by owner for a1", stolen)
	w.record(g, "confirm (POST channels/route-repair + token)", "a2, token previewed by owner for a1", repair("owner", w.a2, "BOUNTY", fresh, token("owner", w.a1)))
	w.record(g, "confirm (POST channels/route-repair + token)", "a1, token previewed for another channel", repair("owner", w.a1, "BOUNTY", other, token("owner", w.a1)))
	w.record(g, "confirm (POST channels/route-repair + token)", "a1, a token that was never issued", repair("owner", w.a1, "BOUNTY", fresh, "not-a-token"))

	// Permission taken away between preview and confirmation.
	tok := token("orgAdmin", w.a1)
	w.exec(`UPDATE organization_members SET role='MEMBER' WHERE organization_id=$1 AND user_id=$2`, w.a1.OrgID, mustAppUserID(t, a, w.actors["orgAdmin"]))
	w.record(g, "confirm (POST channels/route-repair + token)", "a1, own token, role lowered to MEMBER after the preview", repair("orgAdmin", w.a1, "BOUNTY", fresh, tok))
	w.exec(`UPDATE organization_members SET role='ADMIN' WHERE organization_id=$1 AND user_id=$2`, w.a1.OrgID, mustAppUserID(t, a, w.actors["orgAdmin"]))
	tok = token("orgAdmin", w.a1)
	w.exec(`DELETE FROM organization_members WHERE organization_id=$1 AND user_id=$2`, w.a1.OrgID, mustAppUserID(t, a, w.actors["orgAdmin"]))
	w.record(g, "confirm (POST channels/route-repair + token)", "a1, own token, organization membership removed after the preview", repair("orgAdmin", w.a1, "BOUNTY", fresh, tok))
	w.record(g, "layout (GET channels/layout)", "a1, organization membership removed", layout("orgAdmin", w.a1))
	w.record(g, "preview (POST channels/route-repair)", "a1, organization membership removed", repair("orgAdmin", w.a1, "BOUNTY", fresh, ""))
	tok = token("owner", w.a1)
	w.v.missing[w.a1.DiscordGuildID+"|"+fresh] = []string{"Send Messages"}
	w.record(g, "confirm (POST channels/route-repair + token)", "a1, the bot lost Send Messages in the channel after the preview", repair("owner", w.a1, "BOUNTY", fresh, tok))
	delete(w.v.missing, w.a1.DiscordGuildID+"|"+fresh)
	w.record(g, "confirm (POST channels/route-repair + token)", "a1, the refused confirmation again", repair("owner", w.a1, "BOUNTY", fresh, tok))

	// The one accepted confirmation, and its duplicate.
	tok = token("owner", w.a1)
	w.record(g, "confirm (POST channels/route-repair + token)", "a1, own token", repair("owner", w.a1, "BOUNTY", fresh, tok))
	w.record(g, "confirm (POST channels/route-repair + token)", "a1, the same token again", repair("owner", w.a1, "BOUNTY", fresh, tok))

	// Phase 2.2, section 2: the staff alerts destination. Who may ask is unchanged; what is new is
	// that a channel people who are not staff can read is refused for everyone, managers
	// included, at the preview (no token), at the confirmation and at a direct save - and that a
	// refusal still writes nothing. Rows are appended: none of the 62 above changed.
	// (orgAdmin's membership was removed by the rows above; it is an organization ADMIN again here.)
	w.exec(`INSERT INTO organization_members(organization_id, user_id, role) VALUES($1,$2,'ADMIN')`, w.a1.OrgID, mustAppUserID(t, a, w.actors["orgAdmin"]))
	staffCat, alerts, alerts2, general := "p22a-g1-staff", "p22a-g1-alerts", "p22a-g1-alerts-2", "p22a-g1-general"
	seedGuildChannels(w.v, w.a1.DiscordGuildID,
		fakeGuildChannel{ID: staffCat, Name: "STAFF", Type: discordgo.ChannelTypeGuildCategory, Private: true},
		fakeGuildChannel{ID: alerts, Name: "alerts", Type: text, ParentID: staffCat},
		fakeGuildChannel{ID: alerts2, Name: "alerts-2", Type: text, ParentID: staffCat},
		fakeGuildChannel{ID: general, Name: "general", Type: text})
	for _, id := range []string{alerts, alerts2, general} {
		w.v.channelFound[w.a1.DiscordGuildID+"|"+id] = true
	}
	if rr := saveChannelRoutes(t, a, w.a1.OrgID, w.a1.InstallationID, w.actors["owner"], map[string]string{"ADMIN_ALERTS": alerts}); rr.Code != http.StatusOK {
		t.Fatalf("seed alerts route: %d %s", rr.Code, rr.Body.String())
	}
	save := func(actor string, f installationFixture, channel string) l05Req {
		return l05Req{handler: a.handleSaveChannelRoutes, method: http.MethodPut, actor: actor, org: f.OrgID, inst: f.InstallationID,
			body: saveChannelRoutesRequest{Routes: map[string]string{"ADMIN_ALERTS": channel}}}
	}
	alertsToken := func(actor string) string {
		t.Helper()
		rr := w.send(repair(actor, w.a1, "ADMIN_ALERTS", alerts2, ""))
		tok := decodeBody[RouteRepairResponse](t, rr).ConfirmToken
		if rr.Code != http.StatusOK || tok == "" {
			t.Fatalf("alerts preview as %s: %d %s", actor, rr.Code, rr.Body.String())
		}
		return tok
	}
	const alertsPreview, alertsConfirm, alertsSave = "preview (POST channels/route-repair)", "confirm (POST channels/route-repair + token)", "save (PUT channel-routes)"
	for _, actor := range []string{"owner", "orgAdmin", "administrator", "orgMember", "moderator", "player", "ownerC", "anonymous"} {
		w.record(g, alertsPreview, "a1, ADMIN_ALERTS to a channel everyone can read", repair(actor, w.a1, "ADMIN_ALERTS", general, ""))
	}
	for _, actor := range []string{"owner", "orgAdmin", "administrator", "orgMember"} {
		w.record(g, alertsPreview, "a1, ADMIN_ALERTS to a staff-only channel", repair(actor, w.a1, "ADMIN_ALERTS", alerts2, ""))
	}
	w.record(g, alertsPreview, "a1, ADMIN_ALERTS to a private channel of the other Discord server", repair("owner", w.a1, "ADMIN_ALERTS", foreign, ""))
	for _, actor := range []string{"owner", "orgAdmin", "orgMember", "moderator", "ownerC", "anonymous"} {
		w.record(g, alertsSave, "a1, ADMIN_ALERTS to a channel everyone can read", save(actor, w.a1, general))
	}
	tok = alertsToken("owner")
	w.record(g, alertsConfirm, "a1, ADMIN_ALERTS, token previewed by owner", repair("orgAdmin", w.a1, "ADMIN_ALERTS", alerts2, tok))
	w.record(g, alertsConfirm, "a1, ADMIN_ALERTS, token previewed by owner", repair("orgMember", w.a1, "ADMIN_ALERTS", alerts2, tok))
	w.record(g, alertsConfirm, "a1, ADMIN_ALERTS, token previewed for the staff-only channel, sent for the public one", repair("owner", w.a1, "ADMIN_ALERTS", general, tok))
	tok = alertsToken("owner")
	for i, ch := range w.v.channels[w.a1.DiscordGuildID] {
		if ch.ID == alerts2 {
			w.v.channels[w.a1.DiscordGuildID][i].PublicViewOverride = true // opened to everyone after the preview
		}
	}
	w.record(g, alertsConfirm, "a1, ADMIN_ALERTS, the channel was opened to everyone after the preview", repair("owner", w.a1, "ADMIN_ALERTS", alerts2, tok))
	for i, ch := range w.v.channels[w.a1.DiscordGuildID] {
		if ch.ID == alerts2 {
			w.v.channels[w.a1.DiscordGuildID][i].PublicViewOverride = false
		}
	}
	w.record(g, alertsConfirm, "a1, ADMIN_ALERTS, the refused confirmation again", repair("owner", w.a1, "ADMIN_ALERTS", alerts2, tok))
	tok = alertsToken("owner")
	w.record(g, alertsConfirm, "a1, ADMIN_ALERTS, own token, staff-only channel", repair("owner", w.a1, "ADMIN_ALERTS", alerts2, tok))
	w.record(g, alertsConfirm, "a1, ADMIN_ALERTS, the same token again", repair("owner", w.a1, "ADMIN_ALERTS", alerts2, tok))
	w.record(g, alertsSave, "a1, ADMIN_ALERTS to a staff-only channel", save("owner", w.a1, alerts))

	got := strings.Join(w.rows, "\n")
	if path := os.Getenv("P21_AUTH_MATRIX_OUT"); path != "" {
		if err := os.WriteFile(path, []byte(got+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := strings.Split(strings.TrimSpace(strings.ReplaceAll(p21RouteRepairMatrixGolden, "\r\n", "\n")), "\n")
	if len(want) != len(w.rows) {
		t.Errorf("the matrix has %d rows, the recorded one has %d", len(w.rows), len(want))
	}
	for i, row := range w.rows {
		if i >= len(want) {
			t.Errorf("row %d is new:\n  %s", i+1, row)
			continue
		}
		if row != want[i] {
			t.Errorf("row %d changed:\n  recorded: %s\n  now:      %s", i+1, want[i], row)
		}
	}
	// Whatever the table says, these hold: no refusal writes anything, and routeFaults is never
	// shown to someone who is not a manager (an organization member, a moderator, a gatekeeper,
	// a player, nobody).
	for i, row := range w.rows {
		cols := strings.Split(row, " | ")
		if len(cols) != 9 {
			t.Fatalf("row %d is malformed: %s", i+1, row)
		}
		refused := cols[4] != "200"
		if refused && (cols[7] != "0" || cols[8] != "0") {
			t.Errorf("row %d: a refusal left something behind: %s", i+1, row)
		}
		// A staff alerts request for the channel everyone can read is never accepted, whoever asks.
		if strings.Contains(cols[2], "everyone can read") && strings.Contains(cols[6], "confirmToken") {
			t.Errorf("row %d: a confirmation token for a public staff alerts channel: %s", i+1, row)
		}
		if strings.Contains(cols[2], "everyone") && strings.HasPrefix(cols[1], "save") && !refused {
			t.Errorf("row %d: a public staff alerts channel was saved: %s", i+1, row)
		}
		if strings.Contains(cols[6], "routeFaults") {
			switch cols[3] {
			case "orgMember", "moderator", "gatekeeper", "player", "anonymous":
				t.Errorf("row %d: %s is shown routeFaults: %s", i+1, cols[3], row)
			}
			if refused {
				t.Errorf("row %d: a refusal carries routeFaults: %s", i+1, row)
			}
		}
	}
}
