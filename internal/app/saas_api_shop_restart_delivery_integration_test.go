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
	"github.com/yourname/dayz-killfeed/internal/shop/construction"
	"github.com/yourname/dayz-killfeed/internal/shop/deliveryworker"
	nd "github.com/yourname/dayz-killfeed/internal/shop/nitradodelivery"
)

// Restart delivery of department cart orders (docs/SHOP_CONSTRUCTION_DELIVERY.md) against the real
// database and routes. The game server is the simulated one of the worker's end-to-end test.

// restartWorld is a department world on installation a1 with a linked, funded buyer, a finished
// setup (READY installation, numeric Nitrado service, learned server clock UTC-4, Chernarus) and
// three stocked products. Every switch is still off.
type restartWorld struct {
	*conWorld
	buyer         string
	pid           int64
	guild, server int64
	rptSeq        int
}

func newRestartWorld(t *testing.T) *restartWorld {
	t.Helper()
	c := newConWorld(t)
	rw := &restartWorld{conWorld: c, buyer: c.players[0]}
	rw.guild, rw.server = c.gameContext(c.a1)
	rw.pid = c.linkPlayer(c.a1, rw.buyer, "Base Builder")
	c.grant(c.a1, rw.pid, 50000)
	c.stock("construction-nails", 50)
	c.stock("construction-hammer", 50)
	c.stock("construction-shovel", 50)
	c.expect(c.setMap(c.a1, "chernarusplus"), http.StatusOK, "set map")
	rw.exec(`UPDATE installations SET status='READY' WHERE id=$1`, c.a1.InstallationID)
	rw.exec(`UPDATE game_servers SET provider_service_id=$2 WHERE id=$1`, rw.server, fmt.Sprint(900000000+rw.server))
	rw.exec(`INSERT INTO live_sync_server_clock(server_id, guild_id, utc_offset_minutes, learned_from) VALUES($1,$2,-240,'test') ON CONFLICT (server_id) DO NOTHING`, rw.server, rw.guild)
	return rw
}

func (rw *restartWorld) exec(sql string, args ...any) {
	rw.t.Helper()
	if _, err := rw.a.DB.Pool.Exec(context.Background(), sql, args...); err != nil {
		rw.t.Fatalf("%v\n%s", err, sql)
	}
}

// refused runs a statement the database must refuse.
func (rw *restartWorld) refused(what, sql string, args ...any) {
	rw.t.Helper()
	if _, err := rw.a.DB.Pool.Exec(context.Background(), sql, args...); err == nil {
		rw.t.Errorf("the database accepted %s", what)
	}
}

// localStamp is a UTC time as the UTC-4 server writes it.
func localStamp(utc time.Time) string {
	return utc.UTC().Add(-4 * time.Hour).Format("2006-01-02 15:04:05")
}

// pastBoot records an earlier boot of the server: the RPT file Live Sync watched for it.
func (rw *restartWorld) pastBoot(startUTC time.Time) {
	rw.t.Helper()
	rw.rptSeq++
	name := fmt.Sprintf("DayZServer_x64_%d.RPT", rw.rptSeq)
	rw.exec(`INSERT INTO live_sync_sources(server_id, guild_id, family, source_file, remote_path, file_local_start, active)
VALUES($1,$2,'RPT',$3,$4,$5::timestamp,FALSE)`, rw.server, rw.guild, name, "dayzps/config/"+name, localStamp(startUTC))
}

// currentBoot makes the boot that started at startUTC the server's current one and returns its ADM file.
func (rw *restartWorld) currentBoot(startUTC time.Time) string {
	rw.t.Helper()
	file := bootNamed(startUTC)
	rw.exec(`INSERT INTO server_adm_sessions(server_id, guild_id, adm_file, session_local_start) VALUES($1,$2,$3,$4::timestamp)
ON CONFLICT (server_id) DO UPDATE SET adm_file=EXCLUDED.adm_file, session_local_start=EXCLUDED.session_local_start, ended_at=NULL`,
		rw.server, rw.guild, file, localStamp(startUTC))
	return file
}

// logged records one line of the boot's ADM file about the buyer.
func (rw *restartWorld) logged(boot, eventType string, x, z float64, y any, offset int64, at time.Time) {
	rw.t.Helper()
	rw.exec(`INSERT INTO player_location_events(guild_id, server_id, player_id, gamertag, x, z, y, event_type, observed_at, source_file, source_offset)
VALUES($1,$2,$3,'P',$4,$5,$6,$7,$8,$9,$10)`, rw.guild, rw.server, rw.pid, x, z, y, eventType, at, boot, offset)
}

// switchOn turns every switch of restart delivery on, in the order an operator would.
func (rw *restartWorld) switchOn() {
	rw.t.Helper()
	rw.openWorkerLock(rw.a1, "enabled")
	rw.expect(rw.do(http.MethodPut, rw.shopPath(rw.a1, "/admin/auto-delivery"), rw.admin, map[string]any{"enabled": true}), http.StatusOK, "enable the installation")
	rw.expect(rw.do(http.MethodPut, rw.conAdmin(rw.a1, "/delivery"), rw.admin, map[string]any{"restartDelivery": true}), http.StatusOK, "department switch")
}

func (rw *restartWorld) adminDelivery() map[string]any {
	rw.t.Helper()
	return rw.getJSON(rw.conAdmin(rw.a1, "/delivery"), rw.admin)
}

func (rw *restartWorld) catalogDelivery() map[string]any {
	rw.t.Helper()
	d, _ := rw.getJSON(rw.con(rw.a1, ""), rw.buyer)["delivery"].(map[string]any)
	if d == nil {
		rw.t.Fatal("the catalog has no delivery block")
	}
	return d
}

// restartOf is the restartDelivery block of a purchase as the buyer and as staff see it; both must agree.
func (rw *restartWorld) restartOf(purchase int64) map[string]any {
	rw.t.Helper()
	mine, _ := rw.getJSON(rw.shopPath(rw.a1, fmt.Sprintf("/me/purchases/%d", purchase)), rw.buyer)["purchase"].(map[string]any)["restartDelivery"].(map[string]any)
	staff, _ := rw.getJSON(rw.shopPath(rw.a1, fmt.Sprintf("/admin/purchases/%d", purchase)), rw.admin)["purchase"].(map[string]any)["restartDelivery"].(map[string]any)
	if mine == nil || staff == nil {
		rw.t.Fatalf("purchase %d has no restartDelivery block: buyer=%v staff=%v", purchase, mine, staff)
	}
	if fmt.Sprint(mine) != fmt.Sprint(staff) {
		rw.t.Fatalf("the buyer and staff see different states: %v / %v", mine, staff)
	}
	for _, key := range []string{"state", "nextRestartAt", "reason"} {
		if _, ok := mine[key]; !ok {
			rw.t.Fatalf("restartDelivery has no %q: %v", key, mine)
		}
	}
	return mine
}

func (rw *restartWorld) refund(purchase int64) *apiResult {
	rw.t.Helper()
	return rw.do(http.MethodPost, rw.shopPath(rw.a1, fmt.Sprintf("/purchases/%d/refund", purchase)), rw.admin, map[string]any{"reason": "test"})
}

func (rw *restartWorld) deliveryID(purchase int64) int64 {
	rw.t.Helper()
	return rw.count(`SELECT id FROM shop_deliveries WHERE purchase_id=$1`, purchase)
}

func TestConstructionRestartDeliverySwitchAndContract(t *testing.T) {
	rw := newRestartWorld(t)
	f := rw.a1
	ctx := context.Background()

	// Everything is off by default, and says so.
	d := rw.adminDelivery()
	if d["restartDelivery"] != false || d["workerMode"] != "off" || d["installationEnabled"] != false || d["paused"] != false || d["maxUnits"].(float64) != 10 {
		t.Fatalf("default: %v", d)
	}
	for _, key := range []string{"pauseReason", "nextRestartAt"} {
		if v, ok := d[key]; !ok || v != nil {
			t.Fatalf("default %s: %v (present=%v)", key, v, ok)
		}
	}
	cd := rw.catalogDelivery()
	if cd["mode"] != "STAFF" || cd["maxUnits"].(float64) != 10 || cd["positionFreshMinutes"].(float64) != 20 || cd["nextRestartAt"] != nil || cd["orderBy"] != nil {
		t.Fatalf("catalog default: %v", cd)
	}

	// Only the organization's OWNER/ADMIN reads or changes the switch.
	for _, actor := range []string{rw.buyer, rw.member, rw.b1.OwnerDiscordID} {
		if r := rw.do(http.MethodGet, rw.conAdmin(f, "/delivery"), actor, nil); r.Status != http.StatusForbidden && r.Status != http.StatusNotFound {
			t.Fatalf("%s read the switch: HTTP %d %s", actor, r.Status, r.Body)
		}
		if r := rw.do(http.MethodPut, rw.conAdmin(f, "/delivery"), actor, map[string]any{"restartDelivery": true}); r.Status != http.StatusForbidden && r.Status != http.StatusNotFound {
			t.Fatalf("%s changed the switch: HTTP %d %s", actor, r.Status, r.Body)
		}
	}
	if n := rw.count(`SELECT COUNT(*) FROM shop_auto_delivery_settings WHERE construction_restart_delivery AND installation_id = ANY($1)`, []int64{f.InstallationID, rw.b1.InstallationID}); n != 0 {
		t.Fatalf("a refused caller switched restart delivery on (%d rows)", n)
	}
	for _, body := range []any{map[string]any{}, map[string]any{"restartDelivery": "yes"}, map[string]any{"enabled": true}} {
		if r := rw.do(http.MethodPut, rw.conAdmin(f, "/delivery"), rw.admin, body); r.Status != http.StatusBadRequest {
			t.Fatalf("PUT %v: HTTP %d %s", body, r.Status, r.Body)
		}
	}
	// Without the department's feature flag the routes do not exist.
	rw.setFlag(map[int64]bool{f.InstallationID: false, rw.b1.InstallationID: true})
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		if r := rw.do(method, rw.conAdmin(f, "/delivery"), rw.admin, map[string]any{"restartDelivery": true}); r.Status != http.StatusNotFound || r.errCode(t) != "SHOP_DEPARTMENT_UNAVAILABLE" {
			t.Fatalf("%s with the flag off: HTTP %d %s", method, r.Status, r.Body)
		}
	}
	rw.setFlag(map[int64]bool{f.InstallationID: true, rw.b1.InstallationID: true})
	if n := rw.count(`SELECT COUNT(*) FROM shop_auto_delivery_settings WHERE construction_restart_delivery AND installation_id = ANY($1)`, []int64{f.InstallationID, rw.b1.InstallationID}); n != 0 {
		t.Fatal("a refused request switched restart delivery on")
	}

	// The switch is this installation's, and only the switch: it starts nothing by itself.
	on := rw.expect(rw.do(http.MethodPut, rw.conAdmin(f, "/delivery"), rw.admin, map[string]any{"restartDelivery": true}), http.StatusOK, "switch on").JSON(t)
	if on["restartDelivery"] != true || on["installationEnabled"] != false || on["workerMode"] != "off" {
		t.Fatalf("switched on: %v", on)
	}
	if n := rw.count(`SELECT COUNT(*) FROM shop_auto_delivery_settings WHERE installation_id=$1 AND construction_restart_delivery AND NOT enabled AND paused_at IS NULL`, f.InstallationID); n != 1 {
		t.Fatal("the switch did not store exactly the department switch")
	}
	if n := rw.count(`SELECT COUNT(*) FROM shop_auto_delivery_settings WHERE installation_id=$1 AND construction_restart_delivery`, rw.b1.InstallationID); n != 0 {
		t.Fatal("the switch reached another installation")
	}
	if n := rw.auditRows("shop_department_restart_delivery_switched"); n != 1 {
		t.Fatalf("%d audit rows for one switch", n)
	}
	if other := rw.getJSON(rw.conAdmin(rw.b1, "/delivery"), rw.adminFor(rw.b1)); other["restartDelivery"] != false {
		t.Fatalf("the other tenant's switch: %v", other)
	}
	if cd := rw.catalogDelivery(); cd["mode"] != "STAFF" {
		t.Fatalf("the department switch alone delivers nothing: %v", cd)
	}

	// An order placed now is a staff order, exactly as before.
	staffOrder := rw.orderOK(rw.buyer, 1100, conLine{"construction-nails", 1}, conLine{"construction-hammer", 1})
	if r := rw.restartOf(staffOrder); r["state"] != "STAFF" || r["reason"] != nil || r["nextRestartAt"] != nil {
		t.Fatalf("an order while restart delivery is off: %v", r)
	}
	cart := map[string]any{"lines": rw.lines(conLine{"construction-nails", 1}, conLine{"construction-hammer", 1})}
	if q := rw.expect(rw.do(http.MethodPost, rw.con(f, "/quote"), rw.buyer, cart), http.StatusOK, "quote").JSON(t); q["deliveryMode"] != "STAFF" || q["ok"] != true {
		t.Fatalf("quote while off: %v", q)
	}

	// Each further switch is needed: the installation's, the worker lock in "enabled", no pause.
	rw.expect(rw.do(http.MethodPut, rw.shopPath(f, "/admin/auto-delivery"), rw.admin, map[string]any{"enabled": true}), http.StatusOK, "enable the installation")
	if cd := rw.catalogDelivery(); cd["mode"] != "STAFF" {
		t.Fatalf("worker lock closed: %v", cd)
	}
	rw.openWorkerLock(f, "report")
	if cd, d := rw.catalogDelivery(), rw.adminDelivery(); cd["mode"] != "STAFF" || d["workerMode"] != "report" || d["installationEnabled"] != true {
		t.Fatalf("report mode must not promise delivery: %v %v", cd, d)
	}
	rw.openWorkerLock(f, "enabled")
	cd = rw.catalogDelivery()
	if cd["mode"] != "RESTART" || cd["nextRestartAt"] != nil || cd["orderBy"] != nil {
		t.Fatalf("every switch on, restart unknown: %v", cd)
	}
	rw.exec(`UPDATE shop_auto_delivery_settings SET paused_at=NOW(), paused_reason='the file on the server changed' WHERE installation_id=$1`, f.InstallationID)
	if cd, d := rw.catalogDelivery(), rw.adminDelivery(); cd["mode"] != "STAFF" || d["paused"] != true || d["pauseReason"] != "the file on the server changed" || d["restartDelivery"] != true {
		t.Fatalf("paused: %v %v", cd, d)
	}
	rw.exec(`UPDATE shop_auto_delivery_settings SET paused_at=NULL, paused_reason=NULL WHERE installation_id=$1`, f.InstallationID)
	rw.setFlag(map[int64]bool{f.InstallationID: false})
	if r := rw.do(http.MethodGet, rw.con(f, ""), rw.buyer, nil); r.Status != http.StatusNotFound {
		t.Fatalf("catalog with the flag off: HTTP %d", r.Status)
	}
	rw.setFlag(map[int64]bool{f.InstallationID: true, rw.b1.InstallationID: true})

	// A stored schedule gives the next restart and the time to order by.
	next := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	rw.exec(`INSERT INTO map_rotation_settings(installation_id, next_restart_at) VALUES($1,$2)
ON CONFLICT (installation_id) DO UPDATE SET next_restart_at=EXCLUDED.next_restart_at`, f.InstallationID, next)
	cd = rw.catalogDelivery()
	if cd["mode"] != "RESTART" || cd["nextRestartAt"] != next.Format(time.RFC3339) || cd["orderBy"] != next.Add(-6*time.Minute).Format(time.RFC3339) {
		t.Fatalf("catalog with a schedule: %v (next %s)", cd, next.Format(time.RFC3339))
	}
	if d := rw.adminDelivery(); d["nextRestartAt"] != next.Format(time.RFC3339) || d["workerMode"] != "enabled" {
		t.Fatalf("admin with a schedule: %v", d)
	}
	facts, err := rw.a.ShopAuto.RestartFacts(ctx, f.InstallationID, rw.server)
	if err != nil || facts.Scheduled == nil || !facts.Scheduled.Equal(next) || len(facts.Boots) != 0 {
		t.Fatalf("restart facts: %+v %v", facts, err)
	}
	if q := rw.expect(rw.do(http.MethodPost, rw.con(f, "/quote"), rw.buyer, cart), http.StatusOK, "quote").JSON(t); q["deliveryMode"] != "RESTART" {
		t.Fatalf("quote with every switch on: %v", q)
	}
	big := map[string]any{"lines": rw.lines(conLine{"construction-nails", 6}, conLine{"construction-hammer", 5})}
	if q := rw.expect(rw.do(http.MethodPost, rw.con(f, "/quote"), rw.buyer, big), http.StatusOK, "quote of eleven units").JSON(t); q["deliveryMode"] != "STAFF" || q["ok"] != true {
		t.Fatalf("quote of eleven units: %v", q)
	}

	// Orders: checkout is never refused for the lack of a position; the state says what happens next.
	balance := rw.balanceOf(f, rw.buyer)
	small := rw.orderOK(rw.buyer, 2350, conLine{"construction-nails", 2}, conLine{"construction-hammer", 1}, conLine{"construction-shovel", 1})
	large := rw.orderOK(rw.buyer, 6250, conLine{"construction-nails", 6}, conLine{"construction-hammer", 5})
	if got := rw.balanceOf(f, rw.buyer); got != balance-8600 {
		t.Fatalf("balance after two orders: %d, want %d", got, balance-8600)
	}
	if r := rw.restartOf(small); r["state"] != "QUEUED" || r["nextRestartAt"] != next.Format(time.RFC3339) || r["reason"] != nil {
		t.Fatalf("an eligible order: %v", r)
	}
	if r := rw.restartOf(large); r["state"] != "STAFF" || r["reason"] != "OVER_MAX_UNITS" || r["nextRestartAt"] != nil {
		t.Fatalf("an order of eleven units: %v", r)
	}
	if r := rw.restartOf(staffOrder); r["state"] != "QUEUED" {
		t.Fatalf("an order from before the switch, still open: %v", r)
	}
	// The lists carry the same block; an ordinary purchase has no such key anywhere.
	ordinary := rw.product(f, "Ordinary Compass", 100, nil)
	plain := rw.buyOK(f, rw.buyer, ordinary, 1)
	if _, has := plain["purchase"].(map[string]any)["restartDelivery"]; has {
		t.Fatalf("an ordinary purchase carries restartDelivery: %v", plain)
	}
	for what, path := range map[string]string{"buyer": "/me/purchases", "staff": "/admin/purchases"} {
		actor := rw.buyer
		if what == "staff" {
			actor = rw.admin
		}
		seen := map[int64]string{}
		for _, raw := range rw.getJSON(rw.shopPath(f, path), actor)["items"].([]any) {
			p := raw.(map[string]any)
			id := int64(p["id"].(float64))
			block, has := p["restartDelivery"].(map[string]any)
			if id == purchaseID(plain) {
				if has {
					t.Fatalf("%s list: an ordinary purchase carries restartDelivery", what)
				}
				continue
			}
			if !has {
				t.Fatalf("%s list: department order %d has no restartDelivery", what, id)
			}
			seen[id] = block["state"].(string)
		}
		if seen[small] != "QUEUED" || seen[large] != "STAFF" || seen[staffOrder] != "QUEUED" {
			t.Fatalf("%s list: %v", what, seen)
		}
	}

	// The candidate query: open orders of at most ten units on this server, this tenant only.
	candidates := func(org, inst, server int64, department string) map[int64]int {
		t.Helper()
		found, err := rw.a.ShopAuto.CartCandidates(ctx, org, inst, server, department, nd.MaxUnitsPerOrder, 50)
		if err != nil {
			t.Fatal(err)
		}
		out := map[int64]int{}
		for _, c := range found {
			out[c.PurchaseID] = c.Units
		}
		return out
	}
	got := candidates(f.OrgID, f.InstallationID, rw.server, construction.Department)
	if len(got) != 2 || got[small] != 4 || got[staffOrder] != 2 {
		t.Fatalf("candidates: %v (want the two orders of at most ten units)", got)
	}
	_, otherServer := rw.gameContext(rw.b1)
	for what, none := range map[string]map[int64]int{
		"another department":          candidates(f.OrgID, f.InstallationID, rw.server, "weapons"),
		"another organization":        candidates(rw.b1.OrgID, f.InstallationID, rw.server, construction.Department),
		"another installation":        candidates(rw.b1.OrgID, rw.b1.InstallationID, rw.server, construction.Department),
		"another tenant's own server": candidates(rw.b1.OrgID, rw.b1.InstallationID, otherServer, construction.Department),
		"another server":              candidates(f.OrgID, f.InstallationID, otherServer, construction.Department),
	} {
		if len(none) != 0 {
			t.Errorf("candidates for %s: %v", what, none)
		}
	}
	// The worker's note is stored on an open delivery only, and shown as a reason.
	smallDelivery := rw.deliveryID(small)
	if err := rw.a.ShopAuto.NoteCartDelivery(ctx, f.OrgID, f.InstallationID, smallDelivery, repository.CartNoteNoPosition); err != nil {
		t.Fatal(err)
	}
	if err := rw.a.ShopAuto.NoteCartDelivery(ctx, rw.b1.OrgID, rw.b1.InstallationID, smallDelivery, repository.CartNotePlayerDied); err != nil {
		t.Fatal(err)
	}
	if r := rw.restartOf(small); r["state"] != "WAITING_FOR_POSITION" || r["reason"] != "NO_POSITION" || r["nextRestartAt"] != next.Format(time.RFC3339) {
		t.Fatalf("an order waiting for a position: %v", r)
	}
	rw.refused("a note that is not a code", `UPDATE shop_deliveries SET restart_delivery_note='not a code' WHERE id=$1`, smallDelivery)

	// A refund before anything was staged: every line back once, credits back once, no candidate left.
	balance = rw.balanceOf(f, rw.buyer)
	nails, hammers, shovels := rw.stockLeft("construction-nails"), rw.stockLeft("construction-hammer"), rw.stockLeft("construction-shovel")
	rr := rw.expect(rw.refund(small), http.StatusOK, "refund before staging").JSON(t)
	if rr["purchase"].(map[string]any)["restartDelivery"].(map[string]any)["state"] != "CANCELLED" {
		t.Fatalf("refund response: %v", rr)
	}
	if rw.balanceOf(f, rw.buyer) != balance+2350 || rw.stockLeft("construction-nails") != nails+2 || rw.stockLeft("construction-hammer") != hammers+1 || rw.stockLeft("construction-shovel") != shovels+1 {
		t.Fatal("the refund did not return the credits and every line once")
	}
	if r := rw.restartOf(small); r["state"] != "CANCELLED" || r["reason"] != nil || r["nextRestartAt"] != nil {
		t.Fatalf("a refunded order: %v", r)
	}
	if got := candidates(f.OrgID, f.InstallationID, rw.server, construction.Department); len(got) != 1 || got[staffOrder] != 2 {
		t.Fatalf("candidates after the refund: %v", got)
	}
	if err := rw.a.ShopAuto.NoteCartDelivery(ctx, f.OrgID, f.InstallationID, smallDelivery, repository.CartNotePlayerDied); err != nil {
		t.Fatal(err)
	}
	if n := rw.count(`SELECT COUNT(*) FROM shop_deliveries WHERE id=$1 AND restart_delivery_note='NO_POSITION'`, smallDelivery); n != 1 {
		t.Fatal("a note was written to a closed delivery")
	}
	// Staff fulfilment is DELIVERED; the eleven-unit order was theirs all along.
	rw.expect(rw.do(http.MethodPost, rw.shopPath(f, fmt.Sprintf("/purchases/%d/fulfill", large)), rw.admin, nil), http.StatusOK, "staff fulfil")
	if r := rw.restartOf(large); r["state"] != "DELIVERED" {
		t.Fatalf("a staff-fulfilled order: %v", r)
	}
	// Switching off again returns open orders to staff.
	off := rw.expect(rw.do(http.MethodPut, rw.conAdmin(f, "/delivery"), rw.admin, map[string]any{"restartDelivery": false}), http.StatusOK, "switch off").JSON(t)
	if off["restartDelivery"] != false || off["installationEnabled"] != true {
		t.Fatalf("switched off: %v", off)
	}
	if r, cd := rw.restartOf(staffOrder), rw.catalogDelivery(); r["state"] != "STAFF" || cd["mode"] != "STAFF" || cd["nextRestartAt"] != nil {
		t.Fatalf("after switching off: %v %v", r, cd)
	}
	rw.allIntegrity(f)
}

// cartWorker is the real worker against the simulated server, with the department's configuration.
type cartWorker struct {
	rw      *restartWorld
	srv     *simulatedServer
	worker  *deliveryworker.Worker
	clock   time.Time
	tickets []int64
}

func newCartWorker(rw *restartWorld, boots ...string) *cartWorker {
	pool := rw.a.DB.Pool
	cw := &cartWorker{rw: rw, srv: &simulatedServer{content: nd.SpawnerFile{Objects: []nd.SpawnerObject{}}.Render(), config: strings.Repeat("c", 64),
		mission: "dayzps_missions/dayzOffline.chernarusplus", boots: boots}}
	cw.worker = deliveryworker.New(deliveryworker.Config{Name: "cart-e2e", CartDepartment: construction.Department, CartClasses: construction.ClassNames()},
		repository.NewShopAttemptRepository(pool), rw.a.ShopAuto, repository.NewShopRepository(pool), rw.a.shopConfirmationRepo)
	cw.worker.SetClock(func() time.Time { return cw.clock })
	cw.worker.OnTicket = func(id int64) { cw.tickets = append(cw.tickets, id) }
	return cw
}

// pass claims the installation as the runner does and runs one pass.
func (cw *cartWorker) pass() deliveryworker.Report {
	rw := cw.rw
	rw.t.Helper()
	ctx := context.Background()
	claimed, err := rw.a.ShopAuto.ClaimInstallations(ctx, time.Now(), "worker:cart-e2e", 4*time.Minute, []int64{rw.a1.InstallationID})
	if err != nil || len(claimed) != 1 {
		rw.t.Fatalf("claim: %v %+v", err, claimed)
	}
	if !claimed[0].ConstructionRestart {
		rw.t.Fatal("the claimed installation does not carry the department switch")
	}
	rep, err := cw.worker.Pass(ctx, claimed[0], cw.srv)
	if err != nil {
		rw.t.Fatalf("pass: %v", err)
	}
	if err := rw.a.ShopAuto.ReleaseLease(ctx, rw.a1.InstallationID, "worker:cart-e2e"); err != nil {
		rw.t.Fatal(err)
	}
	return rep
}

func TestConstructionRestartDeliveryEndToEnd(t *testing.T) {
	rw := newRestartWorld(t)
	f := rw.a1
	ctx := context.Background()
	pool := rw.a.DB.Pool
	attempts := repository.NewShopAttemptRepository(pool)
	rw.switchOn()

	// The server restarts every four hours; its current boot began 3h45m ago, so the next restart
	// is expected in fifteen minutes and the staging window (25 to 6 minutes before it) is open.
	start := time.Now().UTC().Truncate(time.Second)
	boot0 := start.Add(-3*time.Hour - 45*time.Minute)
	for i := 0; i <= 3; i++ {
		rw.pastBoot(boot0.Add(-time.Duration(i) * 4 * time.Hour))
	}
	bootFile := rw.currentBoot(boot0)
	restart1 := boot0.Add(4 * time.Hour)
	facts, err := rw.a.ShopAuto.RestartFacts(ctx, f.InstallationID, rw.server)
	if err != nil || facts.Scheduled != nil || len(facts.Boots) != 4 || !facts.Boots[0].Equal(boot0) || !facts.Boots[3].Equal(boot0.Add(-12*time.Hour)) {
		t.Fatalf("restart facts: %+v %v (want four boots, newest %s)", facts, err, boot0)
	}
	if cd := rw.catalogDelivery(); cd["mode"] != "RESTART" || cd["nextRestartAt"] != restart1.Format(time.RFC3339) || cd["orderBy"] != restart1.Add(-6*time.Minute).Format(time.RFC3339) {
		t.Fatalf("catalog: %v (want the restart at %s)", cd, restart1.Format(time.RFC3339))
	}
	cw := newCartWorker(rw, bootFile)
	empty := string(cw.srv.content)
	stateOf := func(attemptID string) string {
		t.Helper()
		a, err := attempts.Get(ctx, f.OrgID, f.InstallationID, attemptID)
		if err != nil {
			t.Fatal(err)
		}
		return a.State
	}
	purchaseStatus := func(id int64) string {
		t.Helper()
		return rw.getJSON(rw.shopPath(f, fmt.Sprintf("/me/purchases/%d", id)), rw.buyer)["purchase"].(map[string]any)["status"].(string)
	}
	bootFinished := func(at time.Time) {
		t.Helper()
		rw.exec(`INSERT INTO live_sync_records(server_id, guild_id, event_id, family, source_file, source_offset, category, status, delivery, source_utc, detected_at, payload, parser)
VALUES($1,$2,$3,'RPT','DayZServer_x64.RPT',$4,'CENTRAL_ECONOMY','PARSED','LIVE',$5,$5,'{}'::jsonb,'test')`, rw.server, rw.guild, idemKeyFor("rec"), buySeq.Add(1), at)
	}

	// --- order 1: bought without any position, placed once one is logged, confirmed by the buyer ---
	balance := rw.balanceOf(f, rw.buyer)
	nails, hammers := rw.stockLeft("construction-nails"), rw.stockLeft("construction-hammer")
	order1 := rw.orderOK(rw.buyer, 1850, conLine{"construction-nails", 2}, conLine{"construction-hammer", 1})
	delivery1 := rw.deliveryID(order1)
	attempt1 := fmt.Sprintf("champion:d%d:a1", delivery1)
	if r := rw.restartOf(order1); r["state"] != "QUEUED" || r["nextRestartAt"] != restart1.Format(time.RFC3339) {
		t.Fatalf("after checkout: %v", r)
	}

	// Before the window opens the worker leaves the order alone and does not even look at the server.
	cw.clock = start.Add(-30 * time.Minute)
	if rep := cw.pass(); rep.CartQueued != 1 || !strings.Contains(rep.CartSkipped, "outside the staging window") || rep.Inspected || cw.srv.writes != 0 {
		t.Fatalf("pass before the window: %+v", rep)
	}
	// Inside the window, but the server has logged no position for the buyer: no attempt.
	cw.clock = start
	if rep := cw.pass(); len(rep.Staged) != 0 || rep.CartWaiting[delivery1] != repository.CartNoteNoPosition || cw.srv.writes != 0 {
		t.Fatalf("pass without a position: %+v", rep)
	}
	if r := rw.restartOf(order1); r["state"] != "WAITING_FOR_POSITION" || r["reason"] != "NO_POSITION" {
		t.Fatalf("waiting for a position: %v", r)
	}
	if n := rw.count(`SELECT COUNT(*) FROM shop_delivery_attempts WHERE delivery_id=$1`, delivery1); n != 0 {
		t.Fatal("an attempt was created without a position")
	}
	// A position, then a death logged after it: still nothing.
	rw.logged(bootFile, "PLAYER_LIST", 7000.5, 9000.5, 210.4, 5000, start.Add(-4*time.Minute))
	rw.logged(bootFile, "DEATH", 7000.5, 9000.5, nil, 5200, start.Add(-3*time.Minute))
	pos, found, err := rw.a.ShopAuto.CartPosition(ctx, rw.server, rw.pid)
	if err != nil || !found || !pos.DiedAfter || pos.LeftAfter || pos.SourceOffset != 5000 {
		t.Fatalf("position with a death after it: %+v found=%v %v", pos, found, err)
	}
	if rep := cw.pass(); len(rep.Staged) != 0 || rep.CartWaiting[delivery1] != repository.CartNotePlayerDied || cw.srv.writes != 0 {
		t.Fatalf("pass after a death: %+v", rep)
	}
	if r := rw.restartOf(order1); r["state"] != "WAITING_FOR_POSITION" || r["reason"] != "PLAYER_DIED" {
		t.Fatalf("after a death: %v", r)
	}
	// Seen again after respawning, then the server logs them leaving: still nothing.
	rw.logged(bootFile, "PLAYER_LIST", 7050.5, 9050.5, 208.0, 5500, start.Add(-150*time.Second))
	rw.logged(bootFile, "DISCONNECT", 7050.5, 9050.5, nil, 5600, start.Add(-140*time.Second))
	if rep := cw.pass(); len(rep.Staged) != 0 || rep.CartWaiting[delivery1] != repository.CartNotePlayerOffline || cw.srv.writes != 0 {
		t.Fatalf("pass after a disconnect: %+v", rep)
	}
	if r := rw.restartOf(order1); r["state"] != "WAITING_FOR_POSITION" || r["reason"] != "PLAYER_OFFLINE" {
		t.Fatalf("after a disconnect: %v", r)
	}
	if got := cartCandidateIDs(t, rw); len(got) != 1 || got[0] != order1 {
		t.Fatalf("an order waiting for a position is still a candidate: %v", got)
	}
	// The buyer is seen again, elsewhere and later in the log: that position is the one used.
	rw.logged(bootFile, "PLAYER_LIST", 7100.5, 9100.5, 205.25, 6000, start.Add(-1*time.Minute))
	pos, found, err = rw.a.ShopAuto.CartPosition(ctx, rw.server, rw.pid)
	if err != nil || !found || pos.DiedAfter || pos.LeftAfter || pos.X != 7100.5 || pos.Z != 9100.5 || pos.AltitudeY != 205.25 || pos.SourceOffset != 6000 || pos.SourceFile != bootFile {
		t.Fatalf("newest position: %+v found=%v %v", pos, found, err)
	}
	if _, found, _ := rw.a.ShopAuto.CartPosition(ctx, rw.server, rw.pid+1000000); found {
		t.Fatal("a position for a player the server never logged")
	}
	rep := cw.pass()
	if len(rep.Staged) != 1 || rep.Staged[0] != attempt1 || cw.srv.writes != 1 {
		t.Fatalf("stage pass: %+v", rep)
	}
	point := [3]float64{7100.5, 205.25, 9100.5}
	lines := []nd.Line{{ClassName: "NailBox", Quantity: 2}, {ClassName: "Hammer", Quantity: 1}}
	wantFile := string(nd.SpawnerFile{Objects: append(nd.LineEntries(attempt1, lines, point), nd.MarkerEntry(attempt1, repository.ShopDefaultMarkerClass, point))}.Render())
	if string(cw.srv.content) != wantFile {
		t.Fatalf("staged file:\n%s\nwant:\n%s", cw.srv.content, wantFile)
	}
	staged, err := attempts.Get(ctx, f.OrgID, f.InstallationID, attempt1)
	if err != nil {
		t.Fatal(err)
	}
	if staged.ClassName != "NailBox" || staged.Quantity != 3 || len(staged.Lines) != 2 || staged.Lines[0] != (repository.ShopAttemptLine{ClassName: "NailBox", Quantity: 2}) ||
		staged.Lines[1] != (repository.ShopAttemptLine{ClassName: "Hammer", Quantity: 1}) || staged.PosX != 7100.5 || staged.PosY != 205.25 || staged.PosZ != 9100.5 ||
		staged.DropSourceOffset != 6000 || staged.FulfilmentMode != repository.ShopFulfilmentBuyer {
		t.Fatalf("attempt: %+v", staged)
	}
	// The lines are the attempt's for good.
	rw.refused("a changed line", `UPDATE shop_delivery_attempt_lines SET quantity=5 WHERE attempt_row_id=$1 AND line_no=1`, staged.ID)
	rw.refused("a changed class", `UPDATE shop_delivery_attempt_lines SET class_name='M4A1' WHERE attempt_row_id=$1 AND line_no=2`, staged.ID)
	rw.refused("a removed line", `DELETE FROM shop_delivery_attempt_lines WHERE attempt_row_id=$1 AND line_no=2`, staged.ID)
	rw.refused("a line added after planning", `INSERT INTO shop_delivery_attempt_lines(attempt_row_id, line_no, class_name, quantity) VALUES($1,3,'Shovel',1)`, staged.ID)
	if n := rw.count(`SELECT COUNT(*) FROM shop_delivery_attempt_lines WHERE attempt_row_id=$1`, staged.ID); n != 2 {
		t.Fatalf("%d lines", n)
	}
	// While the items may be on the server the order cannot be refunded or handed over by staff.
	if r := rw.restartOf(order1); r["state"] != "PLACED" || r["nextRestartAt"] != restart1.Format(time.RFC3339) || r["reason"] != nil {
		t.Fatalf("placed: %v", r)
	}
	if r := rw.refund(order1); r.Status != http.StatusConflict {
		t.Fatalf("refund of a placed order: HTTP %d %s", r.Status, r.Body)
	}
	if r := rw.do(http.MethodPost, rw.shopPath(f, fmt.Sprintf("/purchases/%d/fulfill", order1)), rw.admin, nil); r.Status != http.StatusConflict {
		t.Fatalf("staff fulfilment of a placed order: HTTP %d %s", r.Status, r.Body)
	}
	if got := cartCandidateIDs(t, rw); len(got) != 0 {
		t.Fatalf("a placed order is still a candidate: %v", got)
	}
	cw.clock = start.Add(5 * time.Minute)
	if rep := cw.pass(); cw.srv.writes != 1 || stateOf(attempt1) != repository.AttemptAwaitingRestart {
		t.Fatalf("waiting pass: %+v state=%s", rep, stateOf(attempt1))
	}

	// The restart, on schedule.
	rw.pastBoot(restart1)
	boot1File := rw.currentBoot(restart1)
	cw.srv.boots = append(cw.srv.boots, boot1File)
	cw.clock = restart1.Add(9 * time.Minute)
	rep = cw.pass()
	if len(rep.Unstaged) != 1 || string(cw.srv.content) != empty || cw.srv.writes != 2 || stateOf(attempt1) != repository.AttemptVerificationRequired {
		t.Fatalf("unstage pass: %+v state=%s", rep, stateOf(attempt1))
	}
	if rep := cw.pass(); len(rep.Delivered) != 0 {
		t.Fatalf("the buyer was asked before the log showed the boot: %+v", rep)
	}
	bootFinished(restart1.Add(time.Minute))
	if rep := cw.pass(); len(rep.Delivered) != 1 {
		t.Fatalf("deliver pass: %+v", rep)
	}
	confirmation := rw.getJSON(rw.shopPath(f, fmt.Sprintf("/me/purchases/%d/confirmation", order1)), rw.buyer)["confirmation"].(map[string]any)
	if confirmation["state"] != "AWAITING_BUYER" || purchaseStatus(order1) != "PENDING_FULFILLMENT" {
		t.Fatalf("after the restart: confirmation=%v purchase=%s", confirmation, purchaseStatus(order1))
	}
	if r := rw.restartOf(order1); r["state"] != "AWAITING_CONFIRMATION" || r["nextRestartAt"] != nil {
		t.Fatalf("awaiting the buyer: %v", r)
	}
	if r := rw.refund(order1); r.Status != http.StatusConflict {
		t.Fatalf("refund while the buyer is asked: HTTP %d %s", r.Status, r.Body)
	}
	if rep := cw.pass(); len(rep.Fulfilled) != 0 || purchaseStatus(order1) != "PENDING_FULFILLMENT" {
		t.Fatalf("fulfilled without the buyer's answer: %+v", rep)
	}
	rw.expect(rw.do(http.MethodPost, rw.shopPath(f, fmt.Sprintf("/me/purchases/%d/confirm-received", order1)), rw.buyer, map[string]any{}), http.StatusOK, "confirm received")
	rep = cw.pass()
	if len(rep.Fulfilled) != 1 || stateOf(attempt1) != repository.AttemptFulfilled || purchaseStatus(order1) != "FULFILLED" {
		t.Fatalf("fulfil pass: %+v state=%s purchase=%s", rep, stateOf(attempt1), purchaseStatus(order1))
	}
	if r := rw.restartOf(order1); r["state"] != "DELIVERED" || r["nextRestartAt"] != nil || r["reason"] != nil {
		t.Fatalf("delivered: %v", r)
	}
	// One debit, stock taken once, two verified writes, no ticket, nothing left in the file.
	if rw.balanceOf(f, rw.buyer) != balance-1850 || rw.stockLeft("construction-nails") != nails-2 || rw.stockLeft("construction-hammer") != hammers-1 {
		t.Fatal("the delivered order moved credits or stock more than once")
	}
	if n := rw.count(`SELECT COUNT(*) FROM point_transactions WHERE guild_id=$1 AND source_key=$2`, rw.guild, fmt.Sprintf("purchase:%d", order1)); n != 1 {
		t.Fatalf("%d ledger rows for one delivered order", n)
	}
	if n := rw.count(`SELECT COUNT(*) FROM shop_delivery_writes WHERE installation_id=$1 AND outcome='WRITTEN_VERIFIED' AND finished_at IS NOT NULL`, f.InstallationID); n != 2 {
		t.Fatalf("%d verified journal rows, want the stage and the unstage", n)
	}
	if len(cw.tickets) != 0 || string(cw.srv.content) != empty {
		t.Fatalf("tickets=%v file=%s", cw.tickets, cw.srv.content)
	}

	// --- order 2: two restarts before the removal -> review -> staff: not spawned -> refund --------
	// (The worker runs on the test's clock from here on; the routes keep the real one.)
	restart2 := restart1.Add(4 * time.Hour)
	balance = rw.balanceOf(f, rw.buyer)
	nails, hammers = rw.stockLeft("construction-nails"), rw.stockLeft("construction-hammer")
	shovels := rw.stockLeft("construction-shovel")
	order2 := rw.orderOK(rw.buyer, 2350, conLine{"construction-nails", 2}, conLine{"construction-hammer", 1}, conLine{"construction-shovel", 1})
	delivery2 := rw.deliveryID(order2)
	attempt2 := fmt.Sprintf("champion:d%d:a1", delivery2)
	// The position of the earlier boot is not used for the new one.
	cw.clock = restart2.Add(-20 * time.Minute)
	if rep := cw.pass(); len(rep.Staged) != 0 || rep.CartWaiting[delivery2] != repository.CartNoteNoPosition {
		t.Fatalf("a position from the previous boot was used: %+v", rep)
	}
	rw.logged(boot1File, "PLAYER_LIST", 6200.5, 7300.5, 180.5, 900, cw.clock.Add(-2*time.Minute))
	if rep := cw.pass(); len(rep.Staged) != 1 || rep.Staged[0] != attempt2 {
		t.Fatalf("second stage pass: %+v", rep)
	}
	cw.srv.boots = append(cw.srv.boots, bootNamed(restart2), bootNamed(restart2.Add(50*time.Minute)))
	cw.clock = restart2.Add(60 * time.Minute)
	rep = cw.pass()
	if len(rep.Failed) != 1 || rep.Paused != "" || string(cw.srv.content) != empty || stateOf(attempt2) != repository.AttemptFailedReview {
		t.Fatalf("double restart pass: %+v state=%s", rep, stateOf(attempt2))
	}
	if len(cw.tickets) != 1 {
		t.Fatalf("tickets = %v, want one", cw.tickets)
	}
	if r := rw.restartOf(order2); r["state"] != "REVIEW" || r["nextRestartAt"] != nil {
		t.Fatalf("under review: %v", r)
	}
	if r := rw.refund(order2); r.Status != http.StatusConflict {
		t.Fatalf("refund before the review was resolved: HTTP %d %s", r.Status, r.Body)
	}
	if r := rw.do(http.MethodGet, rw.shopPath(f, fmt.Sprintf("/me/purchases/%d/confirmation", order2)), rw.buyer, nil); r.Status != http.StatusNotFound {
		t.Fatalf("the buyer was asked to confirm an order under review: HTTP %d", r.Status)
	}
	// It is never placed again, whatever the worker sees later.
	writes := cw.srv.writes
	rw.logged(boot1File, "PLAYER_LIST", 6300.5, 7400.5, 181.5, 1900, cw.clock.Add(-time.Minute))
	if rep := cw.pass(); len(rep.Staged) != 0 || cw.srv.writes != writes || rep.CartQueued != 0 {
		t.Fatalf("an order under review was looked at again: %+v", rep)
	}
	rw.expect(rw.do(http.MethodPost, rw.shopPath(f, "/admin/delivery-attempts/"+attempt2+"/review"), rw.admin,
		map[string]any{"outcome": "NOT_SPAWNED", "observer": "ceiyxe", "detail": "Nothing at the drop point after either restart."}), http.StatusOK, "review")
	if r := rw.restartOf(order2); r["state"] != "STAFF" || r["reason"] != "REVIEWED_NOT_SPAWNED" {
		t.Fatalf("after the review: %v", r)
	}
	if rep := cw.pass(); len(rep.Staged) != 0 || cw.srv.writes != writes || attemptCount(rw, delivery2) != 1 {
		t.Fatalf("a reviewed order was placed again: %+v", rep)
	}
	rr := rw.expect(rw.refund(order2), http.StatusOK, "refund after the review").JSON(t)
	if rr["purchase"].(map[string]any)["restartDelivery"].(map[string]any)["state"] != "CANCELLED" {
		t.Fatalf("refund response: %v", rr)
	}
	if got := rw.balanceOf(f, rw.buyer); got != balance {
		t.Fatalf("balance after the refund = %d, want %d", got, balance)
	}
	if rw.stockLeft("construction-nails") != nails || rw.stockLeft("construction-hammer") != hammers || rw.stockLeft("construction-shovel") != shovels {
		t.Fatalf("stock after the refund: %d %d %d, want %d %d %d", rw.stockLeft("construction-nails"), rw.stockLeft("construction-hammer"), rw.stockLeft("construction-shovel"), nails, hammers, shovels)
	}
	// A second refund returns nothing more.
	if r := rw.refund(order2); r.Status == http.StatusOK && r.JSON(t)["remainingBalance"].(float64) != float64(balance) {
		t.Fatalf("a second refund credited again: %s", r.Body)
	}
	if rw.balanceOf(f, rw.buyer) != balance || rw.stockLeft("construction-nails") != nails {
		t.Fatal("a second refund moved credits or stock")
	}
	if n := rw.count(`SELECT COUNT(*) FROM point_transactions WHERE guild_id=$1 AND reason_type='SHOP_REFUND' AND source_key=$2`, rw.guild, fmt.Sprintf("purchase:%d", order2)); n != 1 {
		t.Fatalf("%d compensating credits", n)
	}
	if n := rw.count(`SELECT COALESCE(SUM(amount),0) FROM point_transactions WHERE guild_id=$1 AND source_key=$2`, rw.guild, fmt.Sprintf("purchase:%d", order2)); n != 0 {
		t.Fatalf("debit and credit do not cancel: %d", n)
	}
	if d := rw.adminDelivery(); d["paused"] != false || d["restartDelivery"] != true {
		t.Fatalf("installation at the end: %v", d)
	}
	rw.allIntegrity(f)
}

// attemptCount is the number of delivery attempts of a delivery.
func attemptCount(rw *restartWorld, delivery int64) int64 {
	rw.t.Helper()
	return rw.count(`SELECT COUNT(*) FROM shop_delivery_attempts WHERE delivery_id=$1`, delivery)
}

func cartCandidateIDs(t *testing.T, rw *restartWorld) []int64 {
	t.Helper()
	found, err := rw.a.ShopAuto.CartCandidates(context.Background(), rw.a1.OrgID, rw.a1.InstallationID, rw.server, construction.Department, nd.MaxUnitsPerOrder, 50)
	if err != nil {
		t.Fatal(err)
	}
	var out []int64
	for _, c := range found {
		out = append(out, c.PurchaseID)
	}
	return out
}
