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
	nd "github.com/yourname/dayz-killfeed/internal/shop/nitradodelivery"
)

// The buyer's delivery preference of a department cart order (migration 0170,
// docs/SHOP_CONSTRUCTION_DELIVERY.md) against the real database and routes; the game server is the
// simulated one.

// orderWith places a cart order with an explicit delivery preference ("" sends none).
func (rw *restartWorld) orderWith(key, preference string, expected int64, ls ...conLine) *apiResult {
	rw.t.Helper()
	body := map[string]any{"lines": rw.lines(ls...), "idempotencyKey": key, "expectedTotalPoints": expected}
	if preference != "" {
		body["deliveryPreference"] = preference
	}
	return rw.do(http.MethodPost, rw.con(rw.a1, "/orders"), rw.buyer, body)
}

// activity sets what the activity store holds about the buyer on the server: what a connect line
// (connected) or a disconnect line (not connected) at that time leaves behind.
func (rw *restartWorld) activity(connected bool, at time.Time) {
	rw.t.Helper()
	rw.exec(`INSERT INTO player_server_activity(guild_id, server_id, player_id, first_seen_at, last_seen_at, current_session_started_at, last_observed_at, currently_connected)
VALUES($1,$2,$3,$4::timestamptz,$4::timestamptz,CASE WHEN $5::boolean THEN $4::timestamptz END,CASE WHEN $5::boolean THEN $4::timestamptz END,$5::boolean)
ON CONFLICT (guild_id, server_id, player_id) DO UPDATE SET last_seen_at=EXCLUDED.last_seen_at, current_session_started_at=EXCLUDED.current_session_started_at,
 last_observed_at=EXCLUDED.last_observed_at, currently_connected=EXCLUDED.currently_connected`, rw.guild, rw.server, rw.pid, at, connected)
}

func restartBlock(t *testing.T, response map[string]any) map[string]any {
	t.Helper()
	block, _ := response["purchase"].(map[string]any)["restartDelivery"].(map[string]any)
	if block == nil {
		t.Fatalf("no restartDelivery in %v", response)
	}
	return block
}

// noAltitude fails when a position shown to a client carries anything but x, z and times.
func noAltitude(t *testing.T, what string, position map[string]any, keys ...string) {
	t.Helper()
	if len(position) != len(keys) {
		t.Fatalf("%s: %v, want exactly %v", what, position, keys)
	}
	for _, k := range keys {
		if _, ok := position[k]; !ok {
			t.Fatalf("%s has no %q: %v", what, k, position)
		}
	}
}

func TestConstructionDeliveryPreferenceCheckout(t *testing.T) {
	rw := newRestartWorld(t)
	f := rw.a1
	ctx := context.Background()
	two := []conLine{{"construction-nails", 1}, {"construction-hammer", 1}} // 1100
	quote := func(preference any) *apiResult {
		body := map[string]any{"lines": rw.lines(two...)}
		if preference != nil {
			body["deliveryPreference"] = preference
		}
		return rw.do(http.MethodPost, rw.con(f, "/quote"), rw.buyer, body)
	}
	stored := func(purchase int64) (preference string, positions int64) {
		t.Helper()
		if err := rw.a.DB.Pool.QueryRow(ctx, `SELECT COALESCE(delivery_preference,''), (purchase_pos_x IS NOT NULL)::int FROM shop_deliveries WHERE purchase_id=$1`, purchase).Scan(&preference, &positions); err != nil {
			t.Fatal(err)
		}
		return preference, positions
	}

	// --- while staff deliver everything ----------------------------------------------------------
	cd := rw.catalogDelivery()
	if prefs, ok := cd["preferences"].([]any); !ok || len(prefs) != 0 {
		t.Fatalf("preferences in STAFF mode: %v", cd["preferences"])
	}
	if v, ok := cd["purchasePosition"]; !ok || v != nil {
		t.Fatalf("purchasePosition in STAFF mode: %v (present=%v)", v, ok)
	}
	// An unknown preference is a 400 on both routes and writes nothing.
	before, balance := rw.written(), rw.balanceOf(f, rw.buyer)
	for _, bad := range []any{"NEAREST_ROAD", "purchase_position", "", 7} {
		if r := quote(bad); r.Status != http.StatusBadRequest {
			t.Fatalf("quote with preference %v: HTTP %d %s", bad, r.Status, r.Body)
		}
		body := map[string]any{"lines": rw.lines(two...), "idempotencyKey": idemKeyFor("pref-bad"), "expectedTotalPoints": 1100, "deliveryPreference": bad}
		if r := rw.do(http.MethodPost, rw.con(f, "/orders"), rw.buyer, body); r.Status != http.StatusBadRequest {
			t.Fatalf("order with preference %v: HTTP %d %s", bad, r.Status, r.Body)
		}
	}
	// A position is never taken from the client.
	for _, extra := range []string{"position", "purchasePosition", "x"} {
		body := map[string]any{"lines": rw.lines(two...), "idempotencyKey": idemKeyFor("pref-pos"), "expectedTotalPoints": 1100, "deliveryPreference": "PURCHASE_POSITION",
			extra: map[string]any{"x": 100.5, "z": 200.5}}
		if r := rw.do(http.MethodPost, rw.con(f, "/orders"), rw.buyer, body); r.Status != http.StatusBadRequest {
			t.Fatalf("order carrying %q: HTTP %d %s", extra, r.Status, r.Body)
		}
	}
	if rw.written() != before || rw.balanceOf(f, rw.buyer) != balance {
		t.Fatal("a refused request wrote something")
	}
	if q := rw.expect(quote(nil), http.StatusOK, "quote").JSON(t); q["deliveryPreference"] != "LOGOUT_POSITION" || q["purchasePosition"] != nil || q["deliveryMode"] != "STAFF" {
		t.Fatalf("quote without a preference: %v", q)
	}
	if q := rw.expect(quote("PURCHASE_POSITION"), http.StatusOK, "quote").JSON(t); q["deliveryPreference"] != "PURCHASE_POSITION" || q["purchasePosition"] != nil {
		t.Fatalf("quote with a preference in STAFF mode: %v", q)
	}
	// A staff-delivered order keeps the preference and does nothing with it: no position is needed.
	staffOrder := purchaseID(rw.expect(rw.orderWith(idemKeyFor("pref-staff"), "PURCHASE_POSITION", 1100, two...), http.StatusCreated, "PURCHASE_POSITION order in STAFF mode").JSON(t))
	if p, n := stored(staffOrder); p != "PURCHASE_POSITION" || n != 0 {
		t.Fatalf("staff order stored %q with %d positions", p, n)
	}
	if r := rw.restartOf(staffOrder); r["state"] != "STAFF" || r["preference"] != "PURCHASE_POSITION" || r["positionSource"] != nil || r["reason"] != nil {
		t.Fatalf("staff order: %v", r)
	}
	if _, has := rw.restartOf(staffOrder)["position"]; has {
		t.Fatal("a staff order shows a position")
	}

	// --- restart delivery on ---------------------------------------------------------------------
	rw.switchOn()
	now := time.Now().UTC().Truncate(time.Second)
	boot := rw.currentBoot(now.Add(-2 * time.Hour))
	cd = rw.catalogDelivery()
	if fmt.Sprint(cd["preferences"]) != "[PURCHASE_POSITION LOGOUT_POSITION]" || cd["purchasePosition"] != nil || cd["mode"] != "RESTART" {
		t.Fatalf("catalog with restart delivery on, nothing logged: %v", cd)
	}
	// The order placed in STAFF mode has no position and is never given one: it stays with staff.
	if r := rw.restartOf(staffOrder); r["state"] != "STAFF" || r["reason"] != "PURCHASE_POSITION_NOT_RECORDED" {
		t.Fatalf("staff-mode PURCHASE_POSITION order after switching on: %v", r)
	}
	if got := cartCandidateIDs(t, rw); len(got) != 0 {
		t.Fatalf("an order without its purchase position is a candidate: %v", got)
	}

	// No position logged: PURCHASE_POSITION is refused before anything is charged or written.
	before, balance = rw.written(), rw.balanceOf(f, rw.buyer)
	nails, hammers := rw.stockLeft("construction-nails"), rw.stockLeft("construction-hammer")
	unchanged := func(what string) {
		t.Helper()
		if rw.written() != before || rw.balanceOf(f, rw.buyer) != balance || rw.stockLeft("construction-nails") != nails || rw.stockLeft("construction-hammer") != hammers {
			t.Fatalf("%s: a refused order changed rows, balance or stock", what)
		}
	}
	key := idemKeyFor("pref-refused")
	if r := rw.orderWith(key, "PURCHASE_POSITION", 1100, two...); r.Status != http.StatusConflict || r.errCode(t) != "DELIVERY_POSITION_REQUIRED" {
		t.Fatalf("PURCHASE_POSITION without a position: HTTP %d %s", r.Status, r.Body)
	}
	unchanged("no position")
	// A position that is too old is shown as unavailable and refused the same way.
	rw.logged(boot, "PLAYER_LIST", 6000.5, 8000.5, 190.25, 4000, now.Add(-30*time.Minute))
	shown, _ := rw.catalogDelivery()["purchasePosition"].(map[string]any)
	noAltitude(t, "catalog purchasePosition", shown, "available", "x", "z", "observedAt", "ageSeconds")
	if shown["available"] != false || shown["x"] != 6000.5 || shown["z"] != 8000.5 || shown["observedAt"] != now.Add(-30*time.Minute).Format(time.RFC3339) || shown["ageSeconds"].(float64) < 1800 {
		t.Fatalf("stale purchasePosition: %v", shown)
	}
	if r := rw.orderWith(key, "PURCHASE_POSITION", 1100, two...); r.Status != http.StatusConflict || r.errCode(t) != "DELIVERY_POSITION_REQUIRED" {
		t.Fatalf("PURCHASE_POSITION with a stale position: HTTP %d %s", r.Status, r.Body)
	}
	unchanged("stale position")
	// An order over the unit limit is staff's: the preference is stored and no position is asked for.
	large := purchaseID(rw.expect(rw.orderWith(idemKeyFor("pref-large"), "PURCHASE_POSITION", 6250, conLine{"construction-nails", 6}, conLine{"construction-hammer", 5}),
		http.StatusCreated, "eleven units with PURCHASE_POSITION").JSON(t))
	if p, n := stored(large); p != "PURCHASE_POSITION" || n != 0 {
		t.Fatalf("large order stored %q with %d positions", p, n)
	}
	if r := rw.restartOf(large); r["state"] != "STAFF" || r["reason"] != "OVER_MAX_UNITS" || r["preference"] != "PURCHASE_POSITION" {
		t.Fatalf("large order: %v", r)
	}
	// The refusal did not use up the key: the buyer chooses the other preference with it.
	logoutOrder := purchaseID(rw.expect(rw.orderWith(key, "LOGOUT_POSITION", 1100, two...), http.StatusCreated, "LOGOUT_POSITION with the refused key").JSON(t))
	if p, n := stored(logoutOrder); p != "LOGOUT_POSITION" || n != 0 {
		t.Fatalf("logout order stored %q with %d positions", p, n)
	}
	r := rw.restartOf(logoutOrder)
	if r["state"] != "QUEUED" || r["preference"] != "LOGOUT_POSITION" || r["positionSource"] != nil {
		t.Fatalf("logout order: %v", r)
	}
	if _, has := r["position"]; has {
		t.Fatalf("a LOGOUT_POSITION order shows a position: %v", r)
	}
	// The same key without a preference is the same order (the default); with the other preference
	// it is a conflict, like another cart.
	balance = rw.balanceOf(f, rw.buyer)
	if again := rw.expect(rw.orderWith(key, "", 1100, two...), http.StatusOK, "replay without a preference").JSON(t); purchaseID(again) != logoutOrder || again["duplicate"] != true {
		t.Fatalf("replay without a preference: %v", again)
	}

	// A fresh position: shown, and fixed into a PURCHASE_POSITION order at checkout.
	seenAt := now.Add(-2 * time.Minute)
	rw.logged(boot, "PLAYER_LIST", 7000.5, 9000.5, 210.4, 5000, seenAt)
	shown, _ = rw.catalogDelivery()["purchasePosition"].(map[string]any)
	noAltitude(t, "catalog purchasePosition", shown, "available", "x", "z", "observedAt", "ageSeconds")
	if shown["available"] != true || shown["x"] != 7000.5 || shown["z"] != 9000.5 || shown["observedAt"] != seenAt.Format(time.RFC3339) {
		t.Fatalf("fresh purchasePosition: %v", shown)
	}
	q := rw.expect(quote("PURCHASE_POSITION"), http.StatusOK, "quote").JSON(t)
	quoted, _ := q["purchasePosition"].(map[string]any)
	if q["deliveryPreference"] != "PURCHASE_POSITION" || q["deliveryMode"] != "RESTART" || quoted["available"] != true || quoted["x"] != 7000.5 || quoted["z"] != 9000.5 {
		t.Fatalf("quote: %v", q)
	}
	noAltitude(t, "quote purchasePosition", quoted, "available", "x", "z", "observedAt", "ageSeconds")
	if r := rw.orderWith(key, "PURCHASE_POSITION", 1100, two...); r.Status != http.StatusConflict || r.errCode(t) != "DUPLICATE_PURCHASE" {
		t.Fatalf("the LOGOUT_POSITION key with PURCHASE_POSITION: HTTP %d %s", r.Status, r.Body)
	}
	if rw.balanceOf(f, rw.buyer) != balance {
		t.Fatal("a replay or a conflict charged the buyer")
	}
	pkey := idemKeyFor("pref-purchase")
	created := rw.expect(rw.orderWith(pkey, "PURCHASE_POSITION", 1100, two...), http.StatusCreated, "PURCHASE_POSITION order").JSON(t)
	purchaseOrder := purchaseID(created)
	if rw.balanceOf(f, rw.buyer) != balance-1100 {
		t.Fatal("the order was not charged exactly once")
	}
	wantPosition := fmt.Sprint(map[string]any{"x": 7000.5, "z": 9000.5, "observedAt": seenAt.Format(time.RFC3339)})
	for what, block := range map[string]map[string]any{"order response": restartBlock(t, created), "detail": rw.restartOf(purchaseOrder)} {
		position, _ := block["position"].(map[string]any)
		if block["state"] != "QUEUED" || block["preference"] != "PURCHASE_POSITION" || block["positionSource"] != nil || fmt.Sprint(position) != wantPosition {
			t.Fatalf("%s: %v", what, block)
		}
	}
	var y float64
	var file string
	var offset int64
	var observed time.Time
	if err := rw.a.DB.Pool.QueryRow(ctx, `SELECT purchase_pos_y, purchase_pos_source_file, purchase_pos_source_offset, purchase_pos_observed_at FROM shop_deliveries WHERE purchase_id=$1`,
		purchaseOrder).Scan(&y, &file, &offset, &observed); err != nil || y != 210.4 || file != boot || offset != 5000 || !observed.Equal(seenAt) {
		t.Fatalf("stored purchase position: y=%v file=%q offset=%d at=%s (%v)", y, file, offset, observed, err)
	}
	// The buyer moves on. A replay is the same order at the same position, charged once; the key
	// with the other preference, or none, is a conflict.
	rw.logged(boot, "PLAYER_LIST", 1234.5, 4321.5, 50.5, 5400, now.Add(-time.Minute))
	replay := rw.expect(rw.orderWith(pkey, "PURCHASE_POSITION", 1100, two...), http.StatusOK, "replay").JSON(t)
	if purchaseID(replay) != purchaseOrder || replay["duplicate"] != true || fmt.Sprint(restartBlock(t, replay)["position"]) != wantPosition || rw.balanceOf(f, rw.buyer) != balance-1100 {
		t.Fatalf("replay after the buyer moved: %v", replay)
	}
	for _, other := range []string{"LOGOUT_POSITION", ""} {
		if r := rw.orderWith(pkey, other, 1100, two...); r.Status != http.StatusConflict || r.errCode(t) != "DUPLICATE_PURCHASE" {
			t.Fatalf("the PURCHASE_POSITION key with preference %q: HTTP %d %s", other, r.Status, r.Body)
		}
	}
	if rw.balanceOf(f, rw.buyer) != balance-1100 {
		t.Fatal("a conflict charged the buyer")
	}
	// Fixed for good: neither the preference nor the position can be changed afterwards.
	delivery := rw.deliveryID(purchaseOrder)
	rw.refused("a changed preference", `UPDATE shop_deliveries SET delivery_preference='LOGOUT_POSITION' WHERE id=$1`, delivery)
	rw.refused("a moved purchase position", `UPDATE shop_deliveries SET purchase_pos_x=1234.5, purchase_pos_z=4321.5 WHERE id=$1`, delivery)
	rw.refused("a preference change on the other order", `UPDATE shop_deliveries SET delivery_preference='PURCHASE_POSITION' WHERE id=$1`, rw.deliveryID(logoutOrder))

	// The worker's view: both open orders of at most ten units, each with its preference.
	found, err := rw.a.ShopAuto.CartCandidates(ctx, f.OrgID, f.InstallationID, rw.server, "construction", nd.MaxUnitsPerOrder, 50)
	if err != nil || len(found) != 2 {
		t.Fatalf("candidates: %+v %v", found, err)
	}
	for _, c := range found {
		switch c.PurchaseID {
		case logoutOrder:
			if c.Preference != repository.DeliveryPreferenceLogout || c.Purchase != nil {
				t.Fatalf("logout candidate: %+v", c)
			}
		case purchaseOrder:
			if c.Preference != repository.DeliveryPreferencePurchase || c.Purchase == nil || c.Purchase.X != 7000.5 || c.Purchase.Z != 9000.5 || c.Purchase.AltitudeY != 210.4 ||
				c.Purchase.SourceOffset != 5000 || c.Purchase.SourceFile != boot {
				t.Fatalf("purchase candidate: %+v %+v", c, c.Purchase)
			}
		default:
			t.Fatalf("unexpected candidate %+v", c)
		}
	}
	// An order from before preferences existed reads as LOGOUT_POSITION.
	rw.exec(`ALTER TABLE shop_deliveries DISABLE TRIGGER trg_shop_delivery_preference_guard`)
	rw.exec(`UPDATE shop_deliveries SET delivery_preference=NULL WHERE id=$1`, rw.deliveryID(logoutOrder))
	rw.exec(`ALTER TABLE shop_deliveries ENABLE TRIGGER trg_shop_delivery_preference_guard`)
	if r := rw.restartOf(logoutOrder); r["preference"] != "LOGOUT_POSITION" || r["state"] != "QUEUED" {
		t.Fatalf("an order without a stored preference: %v", r)
	}
	// A refund works as for every queued order.
	rw.expect(rw.refund(purchaseOrder), http.StatusOK, "refund")
	if r := rw.restartOf(purchaseOrder); r["state"] != "CANCELLED" || r["preference"] != "PURCHASE_POSITION" {
		t.Fatalf("refunded: %v", r)
	}
	if rw.balanceOf(f, rw.buyer) != balance {
		t.Fatal("the refund did not return the credits once")
	}
	rw.allIntegrity(f)
}

// preferenceWorld is a restart world with every switch on, a server that restarts every four hours
// and whose staging window is open now, and the worker against the simulated server.
type preferenceWorld struct {
	*restartWorld
	cw       *cartWorker
	attempts *repository.ShopAttemptRepository
	start    time.Time // now
	restart  time.Time // the expected restart, fifteen minutes from now
	boot     string
	empty    string
}

func newPreferenceWorld(t *testing.T) *preferenceWorld {
	t.Helper()
	rw := newRestartWorld(t)
	rw.switchOn()
	pw := &preferenceWorld{restartWorld: rw, attempts: repository.NewShopAttemptRepository(rw.a.DB.Pool), start: time.Now().UTC().Truncate(time.Second)}
	boot0 := pw.start.Add(-3*time.Hour - 45*time.Minute)
	for i := 0; i <= 3; i++ {
		rw.pastBoot(boot0.Add(-time.Duration(i) * 4 * time.Hour))
	}
	pw.boot, pw.restart = rw.currentBoot(boot0), boot0.Add(4*time.Hour)
	pw.cw = newCartWorker(rw, pw.boot)
	pw.cw.clock = pw.start
	pw.empty = string(pw.cw.srv.content)
	return pw
}

func (pw *preferenceWorld) stateOf(attemptID string) string {
	pw.t.Helper()
	a, err := pw.attempts.Get(context.Background(), pw.a1.OrgID, pw.a1.InstallationID, attemptID)
	if err != nil {
		pw.t.Fatal(err)
	}
	return a.State
}

// staged checks that exactly the order's attempt is in the file at the point, from that log line.
func (pw *preferenceWorld) staged(order int64, point [3]float64, offset int64, source string) string {
	t := pw.t
	t.Helper()
	attemptID := fmt.Sprintf("champion:d%d:a1", pw.deliveryID(order))
	lines := []nd.Line{{ClassName: "NailBox", Quantity: 2}, {ClassName: "Hammer", Quantity: 1}}
	want := string(nd.SpawnerFile{Objects: append(nd.LineEntries(attemptID, lines, point), nd.MarkerEntry(attemptID, repository.ShopDefaultMarkerClass, point))}.Render())
	if string(pw.cw.srv.content) != want {
		t.Fatalf("staged file:\n%s\nwant:\n%s", pw.cw.srv.content, want)
	}
	a, err := pw.attempts.Get(context.Background(), pw.a1.OrgID, pw.a1.InstallationID, attemptID)
	if err != nil {
		t.Fatal(err)
	}
	if a.PosX != point[0] || a.PosY != point[1] || a.PosZ != point[2] || a.DropSourceFile != pw.boot || a.DropSourceOffset != offset || len(a.Lines) != 2 {
		t.Fatalf("attempt: %+v", a)
	}
	if r := pw.restartOf(order); r["state"] != "PLACED" || r["positionSource"] != source || r["reason"] != nil {
		t.Fatalf("placed: %v", r)
	}
	if r := pw.refund(order); r.Status != http.StatusConflict {
		t.Fatalf("refund of a placed order: HTTP %d %s", r.Status, r.Body)
	}
	// Nothing is staged twice.
	if rep := pw.cw.pass(); len(rep.Staged) != 0 || attemptCount(pw.restartWorld, pw.deliveryID(order)) != 1 || pw.cw.srv.writes != 1 {
		t.Fatalf("a second pass: %+v writes=%d", rep, pw.cw.srv.writes)
	}
	return attemptID
}

// restartAndConfirm takes a staged order through the restart to the buyer's answer.
func (pw *preferenceWorld) restartAndConfirm(order int64, attemptID string, balance int64, source string) {
	t, f, cw := pw.t, pw.a1, pw.cw
	t.Helper()
	pw.pastBoot(pw.restart)
	cw.srv.boots = append(cw.srv.boots, pw.currentBoot(pw.restart))
	cw.clock = pw.restart.Add(9 * time.Minute)
	if rep := cw.pass(); len(rep.Unstaged) != 1 || string(cw.srv.content) != pw.empty || cw.srv.writes != 2 || pw.stateOf(attemptID) != repository.AttemptVerificationRequired {
		t.Fatalf("unstage pass: %+v state=%s", rep, pw.stateOf(attemptID))
	}
	pw.exec(`INSERT INTO live_sync_records(server_id, guild_id, event_id, family, source_file, source_offset, category, status, delivery, source_utc, detected_at, payload, parser)
VALUES($1,$2,$3,'RPT','DayZServer_x64.RPT',$4,'CENTRAL_ECONOMY','PARSED','LIVE',$5,$5,'{}'::jsonb,'test')`, pw.server, pw.guild, idemKeyFor("rec"), buySeq.Add(1), pw.restart.Add(time.Minute))
	if rep := cw.pass(); len(rep.Delivered) != 1 {
		t.Fatalf("deliver pass: %+v", rep)
	}
	if r := pw.restartOf(order); r["state"] != "AWAITING_CONFIRMATION" || r["positionSource"] != source {
		t.Fatalf("awaiting the buyer: %v", r)
	}
	pw.expect(pw.do(http.MethodPost, pw.shopPath(f, fmt.Sprintf("/me/purchases/%d/confirm-received", order)), pw.buyer, map[string]any{}), http.StatusOK, "confirm received")
	if rep := cw.pass(); len(rep.Fulfilled) != 1 || pw.stateOf(attemptID) != repository.AttemptFulfilled {
		t.Fatalf("fulfil pass: %+v state=%s", rep, pw.stateOf(attemptID))
	}
	if r := pw.restartOf(order); r["state"] != "DELIVERED" || r["positionSource"] != source {
		t.Fatalf("delivered: %v", r)
	}
	// One debit, one attempt, two verified writes, nothing left in the file, no ticket.
	if pw.balanceOf(f, pw.buyer) != balance-1850 {
		t.Fatal("the delivered order was not charged exactly once")
	}
	if n := pw.count(`SELECT COUNT(*) FROM point_transactions WHERE guild_id=$1 AND source_key=$2`, pw.guild, fmt.Sprintf("purchase:%d", order)); n != 1 {
		t.Fatalf("%d ledger rows for one delivered order", n)
	}
	if attemptCount(pw.restartWorld, pw.deliveryID(order)) != 1 || len(cw.tickets) != 0 || string(cw.srv.content) != pw.empty {
		t.Fatalf("attempts=%d tickets=%v file=%s", attemptCount(pw.restartWorld, pw.deliveryID(order)), cw.tickets, cw.srv.content)
	}
	if rep := cw.pass(); len(rep.Staged) != 0 || cw.srv.writes != 2 {
		t.Fatalf("a delivered order was looked at again: %+v", rep)
	}
	pw.allIntegrity(f)
}

// PURCHASE_POSITION end to end: the order is placed where the buyer stood when they paid, although
// they have since moved, died and logged out somewhere else.
func TestConstructionPurchasePositionEndToEnd(t *testing.T) {
	pw := newPreferenceWorld(t)
	cart := []conLine{{"construction-nails", 2}, {"construction-hammer", 1}} // 1850
	balance := pw.balanceOf(pw.a1, pw.buyer)
	seenAt := pw.start.Add(-2 * time.Minute)
	pw.logged(pw.boot, "PLAYER_LIST", 7000.5, 9000.5, 210.4, 5000, seenAt)
	pw.activity(true, pw.start.Add(-3*time.Hour))
	order := purchaseID(pw.expect(pw.orderWith(idemKeyFor("e2e-purchase"), "PURCHASE_POSITION", 1850, cart...), http.StatusCreated, "order").JSON(t))
	if r := pw.restartOf(order); r["state"] != "QUEUED" || r["preference"] != "PURCHASE_POSITION" || r["nextRestartAt"] != pw.restart.Format(time.RFC3339) {
		t.Fatalf("after checkout: %v", r)
	}
	// Afterwards: seen elsewhere, killed, and logged out at a third place.
	pw.logged(pw.boot, "PLAYER_LIST", 3000.5, 4000.5, 90.5, 5500, pw.start.Add(-90*time.Second))
	pw.logged(pw.boot, "DEATH", 3000.5, 4000.5, nil, 5600, pw.start.Add(-80*time.Second))
	pw.logged(pw.boot, "DISCONNECT", 3100.5, 4100.5, 95.5, 5700, pw.start.Add(-60*time.Second))
	pw.activity(false, pw.start.Add(-60*time.Second))

	// Its drop point is fixed, so it is staged before the window opens: any restart then delivers it,
	// also one nobody predicted.
	pw.cw.clock = pw.start.Add(-30 * time.Minute)
	rep := pw.cw.pass()
	if len(rep.Staged) != 1 || pw.cw.srv.writes != 1 {
		t.Fatalf("stage pass before the window: %+v", rep)
	}
	// Inside the window it is not staged a second time.
	pw.cw.clock = pw.start
	if rep := pw.cw.pass(); len(rep.Staged) != 0 || pw.cw.srv.writes != 1 {
		t.Fatalf("pass inside the window: %+v", rep)
	}
	attemptID := pw.staged(order, [3]float64{7000.5, 210.4, 9000.5}, 5000, "PURCHASE")
	position, _ := pw.restartOf(order)["position"].(map[string]any)
	noAltitude(t, "restartDelivery position", position, "x", "z", "observedAt")
	if position["x"] != 7000.5 || position["z"] != 9000.5 || position["observedAt"] != seenAt.Format(time.RFC3339) {
		t.Fatalf("position: %v", position)
	}
	pw.restartAndConfirm(order, attemptID, balance, "PURCHASE")
}

// LOGOUT_POSITION end to end: the buyer keeps playing after paying. A logout the log gives no
// position for holds the order; a logout with a position places it exactly there, however long ago
// that was.
func TestConstructionLogoutPositionEndToEnd(t *testing.T) {
	pw := newPreferenceWorld(t)
	ctx := context.Background()
	cart := []conLine{{"construction-nails", 2}, {"construction-hammer", 1}} // 1850
	balance := pw.balanceOf(pw.a1, pw.buyer)
	// No position is needed to order with this preference.
	order := purchaseID(pw.expect(pw.orderWith(idemKeyFor("e2e-logout"), "LOGOUT_POSITION", 1850, cart...), http.StatusCreated, "order").JSON(t))
	delivery := pw.deliveryID(order)
	held := func(what, reason string) {
		t.Helper()
		if rep := pw.cw.pass(); len(rep.Staged) != 0 || rep.CartWaiting[delivery] != reason || pw.cw.srv.writes != 0 {
			t.Fatalf("%s: %+v", what, rep)
		}
		if r := pw.restartOf(order); r["state"] != "WAITING_FOR_POSITION" || r["reason"] != reason || r["positionSource"] != nil || r["preference"] != "LOGOUT_POSITION" {
			t.Fatalf("%s: %v", what, r)
		}
		if attemptCount(pw.restartWorld, delivery) != 0 {
			t.Fatalf("%s: an attempt was created", what)
		}
		if got := cartCandidateIDs(t, pw.restartWorld); len(got) != 1 || got[0] != order {
			t.Fatalf("%s: the held order is no longer queued: %v", what, got)
		}
	}
	// Seen an hour ago, then a disconnect line WITHOUT a position five minutes later: only the
	// activity store knows they left. The earlier position is not used.
	pw.logged(pw.boot, "PLAYER_LIST", 7000.5, 9000.5, 210.4, 5000, pw.start.Add(-60*time.Minute))
	pw.activity(false, pw.start.Add(-55*time.Minute))
	pos, found, err := pw.a.ShopAuto.CartPosition(ctx, pw.server, pw.pid)
	if err != nil || !found || pos.EventType != "PLAYER_LIST" || !pos.ActivityKnown || pos.Connected || pos.ActivityLastSeen == nil || !pos.ActivityLastSeen.Equal(pw.start.Add(-55*time.Minute)) {
		t.Fatalf("position after a disconnect without a position: %+v found=%v %v", pos, found, err)
	}
	held("a logout without a position", repository.CartNoteLogoutUnverified)
	// A logout WITH a position, but they came back afterwards and nothing is logged since.
	pw.logged(pw.boot, "DISCONNECT", 7050.5, 9050.5, 208.0, 5500, pw.start.Add(-50*time.Minute))
	pw.activity(true, pw.start.Add(-45*time.Minute))
	pos, found, err = pw.a.ShopAuto.CartPosition(ctx, pw.server, pw.pid)
	if err != nil || !found || pos.EventType != "DISCONNECT" || pos.SourceOffset != 5500 || !pos.Connected || pos.LeftAfter || pos.ConnectedAfter || pos.DiedAfter {
		t.Fatalf("position after a reconnect: %+v found=%v %v", pos, found, err)
	}
	held("a reconnect after the logout", repository.CartNoteLogoutUnverified)
	// The held order is still refundable; this one is kept.
	// Their final logout, forty minutes ago, with a position: the order goes exactly there.
	pw.logged(pw.boot, "DISCONNECT", 7100.5, 9100.5, 205.25, 6000, pw.start.Add(-40*time.Minute))
	pw.activity(false, pw.start.Add(-40*time.Minute))
	rep := pw.cw.pass()
	if len(rep.Staged) != 1 || pw.cw.srv.writes != 1 {
		t.Fatalf("stage pass: %+v", rep)
	}
	attemptID := pw.staged(order, [3]float64{7100.5, 205.25, 9100.5}, 6000, "LOGOUT")
	if _, has := pw.restartOf(order)["position"]; has {
		t.Fatal("a LOGOUT_POSITION order shows a purchase position")
	}
	pw.restartAndConfirm(order, attemptID, balance, "LOGOUT")
}

// LOGOUT_POSITION for a buyer who is still online, and a held order's refund.
func TestConstructionLogoutPositionOnlineAndRefund(t *testing.T) {
	pw := newPreferenceWorld(t)
	cart := []conLine{{"construction-nails", 2}, {"construction-hammer", 1}} // 1850
	balance := pw.balanceOf(pw.a1, pw.buyer)
	nails := pw.stockLeft("construction-nails")
	// Held: they left without a position. The order is refunded in full, once.
	heldOrder := purchaseID(pw.expect(pw.orderWith(idemKeyFor("e2e-held"), "", 1850, cart...), http.StatusCreated, "order").JSON(t))
	pw.logged(pw.boot, "PLAYER_LIST", 7000.5, 9000.5, 210.4, 5000, pw.start.Add(-10*time.Minute))
	pw.activity(false, pw.start.Add(-5*time.Minute))
	if rep := pw.cw.pass(); len(rep.Staged) != 0 || rep.CartWaiting[pw.deliveryID(heldOrder)] != repository.CartNoteLogoutUnverified {
		t.Fatalf("held pass: %+v", rep)
	}
	pw.expect(pw.refund(heldOrder), http.StatusOK, "refund of a held order")
	if pw.balanceOf(pw.a1, pw.buyer) != balance || pw.stockLeft("construction-nails") != nails {
		t.Fatal("the refund of a held order did not return credits and stock once")
	}
	if rep := pw.cw.pass(); len(rep.Staged) != 0 || rep.CartQueued != 0 || pw.cw.srv.writes != 0 {
		t.Fatalf("a refunded order was looked at: %+v", rep)
	}
	// Back online and logged two minutes ago: placed there, as before preferences existed.
	order := purchaseID(pw.expect(pw.orderWith(idemKeyFor("e2e-online"), "", 1850, cart...), http.StatusCreated, "order").JSON(t))
	pw.activity(true, pw.start.Add(-4*time.Minute))
	pw.logged(pw.boot, "PLAYER_LIST", 7200.5, 9200.5, 200.5, 6500, pw.start.Add(-2*time.Minute))
	if rep := pw.cw.pass(); len(rep.Staged) != 1 || pw.cw.srv.writes != 1 {
		t.Fatalf("stage pass: %+v", rep)
	}
	pw.staged(order, [3]float64{7200.5, 200.5, 9200.5}, 6500, "LAST_SEEN")
	pw.allIntegrity(pw.a1)
}
