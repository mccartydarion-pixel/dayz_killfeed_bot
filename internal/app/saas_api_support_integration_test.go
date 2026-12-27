//go:build integration

package app

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/shop"
)

func supportMinePath(f installationFixture, suffix string) string {
	return fmt.Sprintf("/api/saas/player/servers/%d/support/tickets%s", f.InstallationID, suffix)
}

func supportStaffPath(f installationFixture, suffix string) string {
	return fmt.Sprintf("/api/saas/organizations/%d/installations/%d/support/admin/tickets%s", f.OrgID, f.InstallationID, suffix)
}

// supportPlayer links a user on f's Discord server and lets them be seen on its game server.
func (w *factionWorld) supportPlayer(f installationFixture, user, name string) {
	w.t.Helper()
	w.insertKill(f, w.linkPlayer(f, user, name), time.Now(), false)
}

func (w *factionWorld) supportSwitch(f installationFixture, on bool) {
	w.t.Helper()
	_, server := w.gameContext(f)
	s := repository.DefaultUpgradeSettings()
	s.SupportTickets = on
	if _, err := w.a.Upgrades.SaveSettings(context.Background(), server, s, "t", time.Now()); err != nil {
		w.t.Fatal(err)
	}
}

func TestSupportTicketRoutes(t *testing.T) {
	w := newFactionWorld(t)
	w.a.ShopConfirmations = shop.NewConfirmations(repository.NewShopConfirmationRepository(w.a.DB.Pool), w.a.EconomyAccounts)
	me, other, unlinked, elsewhere := w.players[0], w.players[1], w.players[2], w.players[3]
	w.supportPlayer(w.a1, me, "Asker")
	w.supportPlayer(w.a1, other, "Neighbour")
	w.supportPlayer(w.b1, elsewhere, "Foreigner")
	body := func(key string) map[string]any {
		return map[string]any{"category": "bug", "subject": "Door stuck", "message": "It will not open", "clientKey": key}
	}
	want := func(r *apiResult, status int, code, what string) {
		t.Helper()
		if w.expect(r, status, what); r.errCode(t) != code {
			t.Fatalf("%s: code %s, want %s", what, r.errCode(t), code)
		}
	}

	want(w.do(http.MethodPost, supportMinePath(w.a1, ""), me, body("web-000001")), 409, codeSupportOff, "switched off")
	if list := w.getJSON(supportMinePath(w.a1, ""), me); list["enabled"] != false || len(list["items"].([]any)) != 0 {
		t.Fatalf("list while off: %v", list)
	}
	w.supportSwitch(w.a1, true)
	w.supportSwitch(w.b1, true)
	want(w.do(http.MethodPost, supportMinePath(w.a1, ""), unlinked, body("web-000001")), http.StatusConflict, codePlayerIdentityRequired, "no verified link")
	want(w.do(http.MethodPost, supportMinePath(w.a1, ""), me, map[string]any{"category": "BUG", "subject": "x", "message": "m", "clientKey": "web-000001"}), 400, codeInvalidRequest, "short subject")

	created := w.expect(w.do(http.MethodPost, supportMinePath(w.a1, ""), me, body("web-000001")), 201, "open").JSON(t)["ticket"].(map[string]any)
	id := idOf(created)
	if created["status"] != "WAITING_STAFF" || created["kind"] != "GENERAL" || created["category"] != "BUG" || created["canReply"] != true || created["purchaseId"] != nil {
		t.Fatalf("ticket %v", created)
	}
	if again := w.expect(w.do(http.MethodPost, supportMinePath(w.a1, ""), me, body("web-000001")), 200, "double click").JSON(t)["ticket"].(map[string]any); idOf(again) != id {
		t.Fatalf("double click opened ticket %d", idOf(again))
	}

	one := fmt.Sprintf("/%d", id)
	msg := func(text, key string) map[string]any { return map[string]any{"message": text, "clientKey": key} }
	// Nobody but the player and this organization's managers reaches it, by any path.
	for _, c := range []struct{ what, actor, path, code string }{
		{"another player", other, supportMinePath(w.a1, one), codeSupportTicketNotFound},
		{"another server's player on their own server", elsewhere, supportMinePath(w.b1, one), codeSupportTicketNotFound},
		{"another organization's owner on their own server", w.b1.OwnerDiscordID, supportStaffPath(w.b1, one), codeSupportTicketNotFound},
		{"the player as staff", me, supportStaffPath(w.a1, one), codeSupportForbidden},
		{"a plain organization member", w.member, supportStaffPath(w.a1, one), codeSupportForbidden},
		{"another organization's owner", w.b1.OwnerDiscordID, supportStaffPath(w.a1, one), codeSupportForbidden},
	} {
		status := http.StatusNotFound
		if c.code == codeSupportForbidden {
			status = http.StatusForbidden
		}
		want(w.do(http.MethodGet, c.path, c.actor, nil), status, c.code, c.what+" reads")
		want(w.do(http.MethodPost, c.path+"/messages", c.actor, msg("hi", "web-000009")), status, c.code, c.what+" replies")
		want(w.do(http.MethodPost, c.path+"/close", c.actor, nil), status, c.code, c.what+" closes")
	}
	if list := w.getJSON(supportMinePath(w.a1, ""), other); len(list["items"].([]any)) != 0 {
		t.Fatalf("another player's list: %v", list)
	}

	// Staff answer; the player sees the text but not who wrote it.
	w.expect(w.do(http.MethodPost, supportStaffPath(w.a1, one+"/messages"), w.admin, msg("Which door?", "web-000002")), 201, "staff reply")
	raw := w.expect(w.do(http.MethodGet, supportMinePath(w.a1, one), me, nil), 200, "read")
	thread := raw.JSON(t)
	first := thread["messages"].([]any)[0].(map[string]any)
	if thread["ticket"].(map[string]any)["status"] != "WAITING_PLAYER" || first["author"] != "STAFF" || first["message"] != "Which door?" {
		t.Fatalf("thread %v", thread)
	}
	for _, leak := range []string{w.admin, "iscordId", "iscordChannel", "playerId"} {
		if strings.Contains(string(raw.Body), leak) {
			t.Fatalf("the player's view contains %q: %s", leak, raw.Body)
		}
	}
	w.expect(w.do(http.MethodPost, supportMinePath(w.a1, one+"/messages"), me, msg("The red one", "web-000003")), 201, "player reply")
	staff := w.getJSON(supportStaffPath(w.a1, "?status=waiting_staff"), w.admin)["items"].([]any)
	if len(staff) != 1 || staff[0].(map[string]any)["playerName"] != "Asker" || staff[0].(map[string]any)["openedByDiscordId"] != me {
		t.Fatalf("staff list %v", staff)
	}
	want(w.do(http.MethodGet, supportStaffPath(w.a1, "?status=OPEN"), w.admin, nil), 400, codeInvalidRequest, "an order status")

	// A gamertag linked to a new account does not open the old account's ticket.
	guild, _ := w.gameContext(w.a1)
	relink := func(from, to string) {
		if _, err := w.a.DB.Pool.Exec(context.Background(), `UPDATE player_links SET discord_user_id=$3 WHERE guild_id=$1 AND discord_user_id=$2`, guild, from, to); err != nil {
			t.Fatal(err)
		}
	}
	relink(me, unlinked)
	want(w.do(http.MethodGet, supportMinePath(w.a1, one), unlinked, nil), 404, codeSupportTicketNotFound, "the re-linked account")
	want(w.do(http.MethodGet, supportMinePath(w.a1, one), me, nil), http.StatusConflict, codePlayerIdentityRequired, "the old account")
	relink(unlinked, me)

	// Switching the feature off stops new tickets, not open conversations.
	w.supportSwitch(w.a1, false)
	closed := w.expect(w.do(http.MethodPost, supportMinePath(w.a1, one+"/close"), me, nil), 200, "close").JSON(t)["ticket"].(map[string]any)
	if closed["status"] != "CLOSED" || closed["canReply"] != false || closed["closedAt"] == nil {
		t.Fatalf("closed %v", closed)
	}
	want(w.do(http.MethodPost, supportMinePath(w.a1, one+"/messages"), me, msg("x", "web-000004")), 409, codeSupportTicketClosed, "reply after close")
	want(w.do(http.MethodPost, supportStaffPath(w.a1, one+"/close"), w.admin, nil), 409, codeSupportTicketClosed, "close twice")
	// The Shop's own routes do not return it.
	want(w.do(http.MethodGet, w.shopPath(w.a1, "/admin/tickets"+one), w.admin, nil), 404, codeShopTicketNotFound, "as an order ticket")
	if items := w.getJSON(w.shopPath(w.a1, "/admin/tickets"), w.admin)["items"].([]any); len(items) != 0 {
		t.Fatalf("order ticket list %v", items)
	}
}
