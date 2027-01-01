//go:build integration

package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/assetstore"
	"github.com/yourname/dayz-killfeed/internal/config"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/featureflags"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/shop"
	"github.com/yourname/dayz-killfeed/internal/shop/construction"
)

// End-to-end tests of the shop department "Construction & Base Supplies" over the real routes and
// a real PostgreSQL (docs/SHOP_CONSTRUCTION.md): the feature flag, the idempotent seed, the cart
// order with its single Champion Points debit, validation, PRICE_CHANGED, idempotency and
// concurrency, refund and fulfilment through the existing routes, the separation from the ordinary
// shop (catalog, single purchase, intents, Discord trader, auto-delivery), immutability of what a
// product is, images, roles, tenant isolation and reconciliation.

// conFlags is a feature-flag store holding the construction_shop override per installation.
type conFlags struct{ on map[int64]bool }

func (s conFlags) ListOverrides(context.Context) ([]featureflags.Override, error) {
	out := make([]featureflags.Override, 0, len(s.on))
	for id, v := range s.on {
		out = append(out, featureflags.Override{InstallationID: id, Flag: featureflags.ConstructionShop, Enabled: v, UpdatedAt: time.Now()})
	}
	return out, nil
}

func (conFlags) ServerInstallations(context.Context) (map[int64]int64, error) {
	return map[int64]int64{}, nil
}

type conWorld struct {
	*factionWorld
	ids map[string]int64 // sku -> product id on installation a1 (after seed)
}

// setFlag switches the department on or off for the given installations (absent = no override).
func (c *conWorld) setFlag(on map[int64]bool) {
	c.t.Helper()
	c.a.FeatureFlags = featureflags.New(conFlags{on: on}, time.Hour)
	if err := c.a.FeatureFlags.Refresh(context.Background()); err != nil {
		c.t.Fatal(err)
	}
}

func (c *conWorld) con(f installationFixture, suffix string) string {
	return c.shopPath(f, "/departments/"+construction.Department+suffix)
}

func (c *conWorld) conAdmin(f installationFixture, suffix string) string {
	return c.shopPath(f, "/admin/departments/"+construction.Department+suffix)
}

// newConWorld wires the department into a faction world with the flag ON for both installations
// and seeds installation a1. The buyer confirmation and the automatic-delivery store are wired as
// the running application wires them (app.go), so the ordinary shop routes that a department order
// or product can be sent to answer as they do in production; the delivery worker's lock stays closed.
func newConWorld(t *testing.T) *conWorld {
	t.Helper()
	w := newFactionWorld(t)
	w.a.shopConfirmationRepo = repository.NewShopConfirmationRepository(w.a.DB.Pool)
	w.a.ShopConfirmations = shop.NewConfirmations(w.a.shopConfirmationRepo, w.a.EconomyAccounts)
	w.a.ShopAuto = repository.NewShopAutoDeliveryRepository(w.a.DB.Pool)
	w.a.shopAttempts = repository.NewShopAttemptRepository(w.a.DB.Pool)
	w.a.Config.ShopAutoDelivery = config.ShopAutoDelivery{}
	w.a.ShopConstruction = construction.NewService(repository.NewShopRepository(w.a.DB.Pool), w.a.EconomyAccounts, w.a.EconomyService)
	w.a.ShopAssets = w.store
	w.a.AdminAudit = repository.NewAuditRepository(w.a.DB.Pool)
	c := &conWorld{factionWorld: w}
	c.setFlag(map[int64]bool{w.a1.InstallationID: true, w.b1.InstallationID: true})
	c.ids = c.seed(w.a1)
	return c
}

// seed runs the seed as the installation's admin and returns sku -> product id.
func (c *conWorld) seed(f installationFixture) map[string]int64 {
	c.t.Helper()
	r := c.expect(c.do(http.MethodPost, c.conAdmin(f, "/seed"), c.adminFor(f), nil), http.StatusOK, "seed").JSON(c.t)
	ids := map[string]int64{}
	for _, raw := range r["products"].([]any) {
		p := raw.(map[string]any)
		ids[p["sku"].(string)] = int64(p["id"].(float64))
	}
	if len(ids) != 12 {
		c.t.Fatalf("seed lists %d products, want 12", len(ids))
	}
	return ids
}

// edit sends a partial update of one of a1's department products as the admin.
func (c *conWorld) edit(sku string, patch map[string]any) *apiResult {
	c.t.Helper()
	return c.do(http.MethodPut, c.conAdmin(c.a1, fmt.Sprintf("/products/%d", c.ids[sku])), c.admin, patch)
}

// stock switches a product on with the given stock.
func (c *conWorld) stock(sku string, qty int64) {
	c.t.Helper()
	c.expect(c.edit(sku, map[string]any{"isActive": true, "stockQuantity": qty}), http.StatusOK, "enable "+sku)
}

func (c *conWorld) adminProduct(sku string) map[string]any {
	c.t.Helper()
	for _, raw := range c.getJSON(c.conAdmin(c.a1, "/products"), c.admin)["products"].([]any) {
		if p := raw.(map[string]any); p["sku"] == sku {
			return p
		}
	}
	c.t.Fatalf("no department product %s", sku)
	return nil
}

func (c *conWorld) stockLeft(sku string) int64 {
	c.t.Helper()
	return int64(c.adminProduct(sku)["stockQuantity"].(float64))
}

type conLine struct {
	sku string
	qty any
}

func (c *conWorld) lines(ls ...conLine) []map[string]any {
	out := make([]map[string]any, 0, len(ls))
	for _, l := range ls {
		out = append(out, map[string]any{"productId": c.ids[l.sku], "quantity": l.qty})
	}
	return out
}

func (c *conWorld) order(actor, key string, expected int64, ls ...conLine) *apiResult {
	c.t.Helper()
	return c.do(http.MethodPost, c.con(c.a1, "/orders"), actor, map[string]any{"lines": c.lines(ls...), "idempotencyKey": key, "expectedTotalPoints": expected})
}

func (c *conWorld) orderOK(actor string, expected int64, ls ...conLine) int64 {
	c.t.Helper()
	return purchaseID(c.expect(c.order(actor, idemKeyFor("con"), expected, ls...), http.StatusCreated, "order").JSON(c.t))
}

// written is everything an order writes on installation a1.
type conWritten struct{ Purchases, Items, Deliveries, Ledger int64 }

func (c *conWorld) written() conWritten {
	c.t.Helper()
	inst := c.a1.InstallationID
	return conWritten{
		Purchases:  c.count(`SELECT COUNT(*) FROM shop_purchases WHERE installation_id=$1`, inst),
		Items:      c.count(`SELECT COUNT(*) FROM shop_purchase_items i JOIN shop_purchases p ON p.id=i.purchase_id WHERE p.installation_id=$1`, inst),
		Deliveries: c.count(`SELECT COUNT(*) FROM shop_deliveries WHERE installation_id=$1`, inst),
		Ledger:     c.count(`SELECT COUNT(*) FROM point_transactions WHERE guild_id=$1 AND reason_type IN ('SHOP_PURCHASE','SHOP_REFUND')`, c.guildOf(c.a1)),
	}
}

func (c *conWorld) auditRows(action string) int64 {
	c.t.Helper()
	return c.count(`SELECT COUNT(*) FROM admin_audit_log WHERE installation_id=$1 AND action=$2 AND result='ok'`, c.a1.InstallationID, action)
}

// upload sends a raw body with an explicit Content-Type to a path.
func (c *conWorld) send(method, path, actor, contentType string, body []byte) (*apiResult, http.Header) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.base+path, bytes.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer test-secret")
	if actor != "" {
		req.Header.Set(actingUserHeader, actor)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return &apiResult{Status: resp.StatusCode, ContentType: resp.Header.Get("Content-Type"), Body: raw}, resp.Header
}

func (c *conWorld) uploadImage(f installationFixture, product int64, actor, filename, declared string, data []byte) *apiResult {
	c.t.Helper()
	ct, body := multipartBody(c.t, mpPart{"file", filename, declared, data})
	r, _ := c.send(http.MethodPost, c.conAdmin(f, fmt.Sprintf("/products/%d/image", product)), actor, ct, body)
	return r
}

// --- the feature flag ---------------------------------------------------------------------------------

func TestConstructionFlagOffHidesEveryRoute(t *testing.T) {
	c := newConWorld(t)
	player := c.players[0]
	c.linkPlayer(c.a1, player, "Flagless")
	nails := c.ids["construction-nails"]
	c.stock("construction-nails", 5)

	routes := []struct {
		method, path string
		admin        bool
		body         any
	}{
		{http.MethodGet, c.con(c.a1, ""), false, nil},
		{http.MethodGet, c.con(c.a1, fmt.Sprintf("/products/%d/image", nails)), false, nil},
		{http.MethodPost, c.con(c.a1, "/quote"), false, map[string]any{"lines": c.lines(conLine{"construction-nails", 1})}},
		{http.MethodPost, c.con(c.a1, "/orders"), false, map[string]any{"lines": c.lines(conLine{"construction-nails", 1}), "idempotencyKey": idemKeyFor("off"), "expectedTotalPoints": 750}},
		{http.MethodPost, c.conAdmin(c.a1, "/seed"), true, nil},
		{http.MethodGet, c.conAdmin(c.a1, "/products"), true, nil},
		{http.MethodPut, c.conAdmin(c.a1, fmt.Sprintf("/products/%d", nails)), true, map[string]any{"pricePoints": 1}},
		{http.MethodGet, c.conAdmin(c.a1, fmt.Sprintf("/products/%d/image", nails)), true, nil},
		{http.MethodPost, c.conAdmin(c.a1, fmt.Sprintf("/products/%d/image", nails)), true, nil},
		{http.MethodDelete, c.conAdmin(c.a1, fmt.Sprintf("/products/%d/image", nails)), true, nil},
	}
	check := func(what string) {
		t.Helper()
		before := c.written()
		for _, rt := range routes {
			actor := player
			if rt.admin {
				actor = c.admin
			}
			r := c.do(rt.method, rt.path, actor, rt.body)
			if r.Status != http.StatusNotFound || r.errCode(t) != codeShopDepartmentUnavailable {
				t.Errorf("%s: %s %s: want 404 %s, got %d %s", what, rt.method, rt.path, codeShopDepartmentUnavailable, r.Status, r.Body)
			}
		}
		if after := c.written(); after != before {
			t.Fatalf("%s: a refused route wrote something: %+v -> %+v", what, before, after)
		}
		if got := int64(c.adminProductPrice(nails)); got != 750 {
			t.Fatalf("%s: a refused update changed the price: %d", what, got)
		}
	}
	// An explicit "off", no override at all (the default), and no resolver: all off.
	c.setFlag(map[int64]bool{c.a1.InstallationID: false})
	check("override off")
	c.setFlag(map[int64]bool{c.b1.InstallationID: true}) // another installation's override is not this one's
	check("no override")
	c.a.FeatureFlags = nil
	check("no resolver")

	// The role is checked before the flag: a player learns nothing from an admin route.
	if r := c.do(http.MethodGet, c.conAdmin(c.a1, "/products"), player, nil); r.Status != http.StatusForbidden || r.errCode(t) != "SHOP_FORBIDDEN" {
		t.Fatalf("a player on an admin route: %d %s", r.Status, r.Body)
	}
	// The ordinary shop keeps working with the department off.
	item := c.product(c.a1, "Ordinary Canteen", 100, nil)
	pid := c.linkPlayer(c.a1, c.players[1], "Ordinary Buyer")
	c.grant(c.a1, pid, 500)
	c.buyOK(c.a1, c.players[1], item, 1)
	c.allIntegrity(c.a1)
}

// adminProductPrice reads a product's price straight from the table (the routes may be off).
func (c *conWorld) adminProductPrice(id int64) int64 {
	c.t.Helper()
	return c.count(`SELECT price_points FROM shop_products WHERE id=$1`, id)
}

// --- seed ---------------------------------------------------------------------------------------------

func TestConstructionSeedIsIdempotentAndKeepsEdits(t *testing.T) {
	c := newConWorld(t) // seeded once
	list := c.getJSON(c.conAdmin(c.a1, "/products"), c.admin)
	if list["currency"] == nil || list["department"] != construction.Department || len(list["products"].([]any)) != 12 {
		t.Fatalf("admin list: %v", list)
	}
	want := map[string]construction.Item{}
	for _, it := range construction.Items() {
		want[it.SKU] = it
	}
	for _, raw := range list["products"].([]any) {
		p := raw.(map[string]any)
		it, ok := want[p["sku"].(string)]
		if !ok || p["name"] != it.Name || p["className"] != it.ClassName || int64(p["pricePoints"].(float64)) != it.PricePoints || p["unitLabel"] != it.UnitLabel ||
			p["category"].(map[string]any)["name"] != it.Category {
			t.Errorf("seeded product differs from the definition: %v", p)
		}
		if p["isActive"] != false || p["stockMode"] != "FINITE" || p["stockQuantity"].(float64) != 0 || p["maxOrderQuantity"].(float64) != 20 || p["available"] != false || p["hasImage"] != false {
			t.Errorf("a seeded product is switched off with stock 0 and an order cap of 20: %v", p)
		}
	}
	inst := c.a1.InstallationID
	if n := c.count(`SELECT COUNT(*) FROM shop_categories WHERE installation_id=$1 AND department='construction'`, inst); n != 3 {
		t.Fatalf("department categories: %d", n)
	}
	if n := c.count(`SELECT COUNT(*) FROM shop_products WHERE installation_id=$1 AND department='construction' AND product_type='ITEM' AND delivery_policy='MANUAL_PICKUP' AND NOT auto_delivery`, inst); n != 12 {
		t.Fatalf("department products: %d", n)
	}
	// Nothing is visible to a player until staff switch a product on.
	if got := c.getJSON(c.con(c.a1, ""), c.players[0]); len(got["products"].([]any)) != 0 || len(got["categories"].([]any)) != 0 {
		t.Fatalf("a freshly seeded department is empty for players: %v", got)
	}

	// Staff edit a product; the next seed creates nothing and overwrites nothing.
	c.expect(c.edit("construction-nails", map[string]any{"pricePoints": 900, "isActive": true, "stockQuantity": 40, "description": "House nails", "maxOrderQuantity": 5, "sortOrder": 3}), http.StatusOK, "edit")
	r := c.expect(c.do(http.MethodPost, c.conAdmin(c.a1, "/seed"), c.admin, nil), http.StatusOK, "second seed").JSON(t)
	if r["categoriesCreated"].(float64) != 0 || r["productsCreated"].(float64) != 0 || len(r["products"].([]any)) != 12 {
		t.Fatalf("a second seed creates nothing: %v", r)
	}
	p := c.adminProduct("construction-nails")
	if p["pricePoints"].(float64) != 900 || p["isActive"] != true || p["stockQuantity"].(float64) != 40 || p["description"] != "House nails" || p["maxOrderQuantity"].(float64) != 5 || p["sortOrder"].(float64) != 3 {
		t.Fatalf("the seed overwrote staff's edits: %v", p)
	}
	if int64(p["id"].(float64)) != c.ids["construction-nails"] {
		t.Fatal("the seed replaced a product")
	}
	if c.auditRows("shop_department_seeded") != 2 || c.auditRows("shop_department_product_updated") != 1 {
		t.Fatalf("audit rows: seeded %d, updated %d", c.auditRows("shop_department_seeded"), c.auditRows("shop_department_product_updated"))
	}

	// Concurrent first seeds of another installation still create exactly one set.
	var wg sync.WaitGroup
	status := make([]int, 8)
	for i := range status {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			status[i] = c.do(http.MethodPost, c.conAdmin(c.b1, "/seed"), c.adminFor(c.b1), nil).Status
		}(i)
	}
	wg.Wait()
	for i, s := range status {
		if s != http.StatusOK {
			t.Errorf("concurrent seed %d: %d", i, s)
		}
	}
	if n := c.count(`SELECT COUNT(*) FROM shop_products WHERE installation_id=$1 AND department='construction'`, c.b1.InstallationID); n != 12 {
		t.Fatalf("concurrent seeds created %d products", n)
	}
	if n := c.count(`SELECT COUNT(*) FROM shop_categories WHERE installation_id=$1 AND department='construction'`, c.b1.InstallationID); n != 3 {
		t.Fatalf("concurrent seeds created %d categories", n)
	}
	// The seed of one installation touched nothing of the other.
	if n := c.count(`SELECT COUNT(*) FROM shop_products WHERE installation_id=$1 AND department='construction'`, inst); n != 12 {
		t.Fatalf("installation a1 now has %d products", n)
	}
}

// --- catalog, quote, order ----------------------------------------------------------------------------

func TestConstructionOrderDebitsOnceAndWritesOneLedgerRow(t *testing.T) {
	c := newConWorld(t)
	buyer := c.players[0]
	pid := c.linkPlayer(c.a1, buyer, "Base Builder")
	c.grant(c.a1, pid, 10000)
	rec := &ecoRecorder{}
	c.a.EconomyService.SetNotifier(rec)
	c.stock("construction-nails", 10)
	c.stock("construction-hammer", 5)
	c.stock("construction-digital-code-lock", 0) // on, but out of stock

	cat := c.getJSON(c.con(c.a1, ""), buyer)
	products := cat["products"].([]any)
	if cat["currency"] == nil || len(products) != 3 || len(cat["categories"].([]any)) != 3 {
		t.Fatalf("catalog: %v", cat)
	}
	for _, raw := range products {
		p := raw.(map[string]any)
		if _, leaks := p["stockQuantity"]; leaks {
			t.Fatalf("the exact stock is not for players: %v", p)
		}
		if _, leaks := p["className"]; leaks {
			t.Fatalf("the class name is not for players: %v", p)
		}
		switch p["sku"] {
		case "construction-digital-code-lock":
			if p["available"] != false || p["stockState"] != "OUT_OF_STOCK" || p["unavailableReason"] == nil || p["maxOrderQuantity"].(float64) != 0 {
				t.Fatalf("an out-of-stock product: %v", p)
			}
		default:
			if p["available"] != true || p["unavailableReason"] != nil || p["maxOrderQuantity"].(float64) != 20 || p["unitLabel"] == "" || p["pricePoints"].(float64) <= 0 {
				t.Fatalf("an available product: %v", p)
			}
		}
	}

	cart := []conLine{{"construction-hammer", 1}, {"construction-nails", 2}}
	q := c.expect(c.do(http.MethodPost, c.con(c.a1, "/quote"), buyer, map[string]any{"lines": c.lines(cart...)}), http.StatusOK, "quote").JSON(t)
	if q["totalPoints"].(float64) != 1850 || q["balance"].(float64) != 10000 || q["balanceAfter"].(float64) != 8150 || q["ok"] != true || q["affordable"] != true ||
		len(q["lines"].([]any)) != 2 || len(q["problems"].([]any)) != 0 {
		t.Fatalf("quote: %v", q)
	}
	before := c.written()
	if before.Purchases != 0 {
		t.Fatalf("a quote writes nothing: %+v", before)
	}

	key := idemKeyFor("con-order")
	r := c.expect(c.order(buyer, key, 1850, cart...), http.StatusCreated, "order").JSON(t)
	p := r["purchase"].(map[string]any)
	id := purchaseID(r)
	if r["duplicate"] != false || r["remainingBalance"].(float64) != 8150 || p["totalPoints"].(float64) != 1850 || p["status"] != "PENDING_FULFILLMENT" {
		t.Fatalf("order response: %v", r)
	}
	items := p["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("one order, two lines: %v", items)
	}
	seen := map[string]float64{}
	for _, raw := range items {
		it := raw.(map[string]any)
		seen[it["sku"].(string)] = it["lineTotalPoints"].(float64)
		if it["unitLabel"] == "" || it["productName"] == "" {
			t.Fatalf("line snapshot: %v", it)
		}
	}
	if seen["construction-nails"] != 1500 || seen["construction-hammer"] != 350 {
		t.Fatalf("line totals: %v", seen)
	}
	// ONE purchase, two items, one delivery record, ONE ledger debit of the whole total.
	after := c.written()
	if after.Purchases != 1 || after.Items != 2 || after.Deliveries != 1 || after.Ledger != 1 {
		t.Fatalf("written: %+v", after)
	}
	var amount, balanceAfter int64
	if err := c.a.DB.Pool.QueryRow(context.Background(), `SELECT amount, balance_after FROM point_transactions WHERE guild_id=$1 AND player_id=$2 AND reason_type='SHOP_PURCHASE' AND source_key=$3`,
		c.guildOf(c.a1), pid, fmt.Sprintf("purchase:%d", id)).Scan(&amount, &balanceAfter); err != nil {
		t.Fatal(err)
	}
	if amount != -1850 || balanceAfter != 8150 || c.balanceOf(c.a1, buyer) != 8150 {
		t.Fatalf("ledger row: %d -> %d, balance %d", amount, balanceAfter, c.balanceOf(c.a1, buyer))
	}
	if c.stockLeft("construction-nails") != 8 || c.stockLeft("construction-hammer") != 4 {
		t.Fatalf("stock: nails %d hammer %d", c.stockLeft("construction-nails"), c.stockLeft("construction-hammer"))
	}
	if n := c.count(`SELECT COUNT(*) FROM shop_purchases WHERE id=$1 AND department='construction' AND cart_sha256 ~ '^[0-9a-f]{64}$'`, id); n != 1 {
		t.Fatal("the order carries its department and cart digest")
	}
	if n := c.count(`SELECT COUNT(*) FROM shop_purchase_items WHERE purchase_id=$1 AND sku IS NOT NULL AND class_name IS NOT NULL`, id); n != 2 {
		t.Fatal("each line keeps its sku and class snapshot")
	}
	rec.mu.Lock()
	announced := len(rec.events)
	rec.mu.Unlock()
	if announced != 1 {
		t.Fatalf("one order is announced once, not once per line: %d", announced)
	}

	// The same request again is the same order: 200, duplicate, nothing more written or charged.
	again := c.expect(c.order(buyer, key, 1850, conLine{"construction-nails", 2}, conLine{"construction-hammer", 1}), http.StatusOK, "replay (lines in another order)").JSON(t)
	if again["duplicate"] != true || purchaseID(again) != id || again["remainingBalance"].(float64) != 8150 {
		t.Fatalf("replay: %v", again)
	}
	if c.written() != after || c.balanceOf(c.a1, buyer) != 8150 {
		t.Fatalf("a replay wrote something: %+v", c.written())
	}
	// The same key for another cart is refused.
	if r := c.order(buyer, key, 2600, conLine{"construction-nails", 3}, conLine{"construction-hammer", 1}); r.Status != http.StatusConflict || r.errCode(t) != "DUPLICATE_PURCHASE" {
		t.Fatalf("same key, another cart: %d %s", r.Status, r.Body)
	}
	if r := c.order(buyer, key, 1500, conLine{"construction-nails", 2}); r.Status != http.StatusConflict || r.errCode(t) != "DUPLICATE_PURCHASE" {
		t.Fatalf("same key, fewer lines: %d %s", r.Status, r.Body)
	}
	// ... and is not usable for an ordinary single purchase either, nor the other way round.
	ordinary := c.product(c.a1, "Ordinary Rope", 10, nil)
	if r := c.buy(c.a1, buyer, ordinary, 1, key); r.Status != http.StatusConflict || r.errCode(t) != "DUPLICATE_PURCHASE" {
		t.Fatalf("a cart order's key on the single-purchase route: %d %s", r.Status, r.Body)
	}
	if c.written() != after {
		t.Fatalf("a refused replay wrote something: %+v", c.written())
	}

	// The order is an ordinary purchase for the existing routes: history, detail, admin list.
	mine := c.getJSON(c.shopPath(c.a1, fmt.Sprintf("/me/purchases/%d", id)), buyer)["purchase"].(map[string]any)
	if len(mine["items"].([]any)) != 2 || mine["totalPoints"].(float64) != 1850 {
		t.Fatalf("detail: %v", mine)
	}
	if r := c.do(http.MethodGet, c.shopPath(c.a1, "/me/purchases"), buyer, nil); r.Status != http.StatusOK {
		t.Fatalf("history: %d %s", r.Status, r.Body)
	}
	if r := c.do(http.MethodGet, c.shopPath(c.a1, fmt.Sprintf("/admin/purchases/%d", id)), c.admin, nil); r.Status != http.StatusOK {
		t.Fatalf("admin detail: %d %s", r.Status, r.Body)
	}
	if r := c.do(http.MethodGet, c.shopPath(c.a1, fmt.Sprintf("/me/purchases/%d", id)), c.players[1], nil); r.Status != http.StatusNotFound && r.Status != http.StatusConflict {
		t.Fatalf("another player cannot read the order: %d", r.Status)
	}
	c.allIntegrity(c.a1)
}

func TestConstructionOrderValidation(t *testing.T) {
	c := newConWorld(t)
	buyer, poor, unlinked := c.players[0], c.players[1], c.players[2]
	pid := c.linkPlayer(c.a1, buyer, "Careful Buyer")
	c.grant(c.a1, pid, 100000)
	poorID := c.linkPlayer(c.a1, poor, "Poor Buyer")
	c.grant(c.a1, poorID, 700)
	c.stock("construction-nails", 50)
	c.stock("construction-hammer", 2)
	c.expect(c.edit("construction-pliers", map[string]any{"stockQuantity": 9}), http.StatusOK, "stock a switched-off product")
	c.expect(c.edit("construction-shovel", map[string]any{"isActive": true, "stockQuantity": 9, "unavailableReason": "Back on Friday"}), http.StatusOK, "mark unavailable")
	c.expect(c.edit("construction-wire", map[string]any{"isActive": true, "stockQuantity": 50, "purchaseLimit": 3}), http.StatusOK, "limit")
	nails, hammer := c.ids["construction-nails"], c.ids["construction-hammer"]
	start := c.written()
	post := func(actor string, body any) *apiResult {
		return c.do(http.MethodPost, c.con(c.a1, "/orders"), actor, body)
	}
	line := func(id int64, qty any) map[string]any { return map[string]any{"productId": id, "quantity": qty} }
	thirteen := make([]map[string]any, 0, 13)
	for i := 0; i < 13; i++ {
		thirteen = append(thirteen, line(int64(1000000+i), 1))
	}
	for name, tc := range map[string]struct {
		body   any
		status int
		code   string
	}{
		"no lines":             {map[string]any{"lines": []any{}, "idempotencyKey": idemKeyFor("v"), "expectedTotalPoints": 750}, 400, "INVALID_REQUEST"},
		"lines missing":        {map[string]any{"idempotencyKey": idemKeyFor("v"), "expectedTotalPoints": 750}, 400, "INVALID_REQUEST"},
		"quantity zero":        {map[string]any{"lines": []any{line(nails, 0)}, "idempotencyKey": idemKeyFor("v"), "expectedTotalPoints": 750}, 400, "INVALID_QUANTITY"},
		"quantity negative":    {map[string]any{"lines": []any{line(nails, -2)}, "idempotencyKey": idemKeyFor("v"), "expectedTotalPoints": 750}, 400, "INVALID_QUANTITY"},
		"quantity fractional":  {fmt.Sprintf(`{"lines":[{"productId":%d,"quantity":1.5}],"idempotencyKey":"%s","expectedTotalPoints":750}`, nails, idemKeyFor("v")), 400, "INVALID_QUANTITY"},
		"quantity huge":        {fmt.Sprintf(`{"lines":[{"productId":%d,"quantity":99999999999999999999}],"idempotencyKey":"%s","expectedTotalPoints":750}`, nails, idemKeyFor("v")), 400, "INVALID_QUANTITY"},
		"quantity over 100":    {map[string]any{"lines": []any{line(nails, 101)}, "idempotencyKey": idemKeyFor("v"), "expectedTotalPoints": 75750}, 400, "INVALID_QUANTITY"},
		"over the product cap": {map[string]any{"lines": []any{line(nails, 21)}, "idempotencyKey": idemKeyFor("v"), "expectedTotalPoints": 15750}, 400, "INVALID_QUANTITY"},
		"duplicate lines":      {map[string]any{"lines": []any{line(nails, 1), line(hammer, 1), line(nails, 1)}, "idempotencyKey": idemKeyFor("v"), "expectedTotalPoints": 1850}, 400, "INVALID_REQUEST"},
		"thirteen lines":       {map[string]any{"lines": thirteen, "idempotencyKey": idemKeyFor("v"), "expectedTotalPoints": 750}, 400, "INVALID_REQUEST"},
		"product id zero":      {map[string]any{"lines": []any{line(0, 1)}, "idempotencyKey": idemKeyFor("v"), "expectedTotalPoints": 750}, 400, "INVALID_REQUEST"},
		"no expected total":    {map[string]any{"lines": []any{line(nails, 1)}, "idempotencyKey": idemKeyFor("v")}, 400, "INVALID_REQUEST"},
		"expected total zero":  {map[string]any{"lines": []any{line(nails, 1)}, "idempotencyKey": idemKeyFor("v"), "expectedTotalPoints": 0}, 400, "INVALID_REQUEST"},
		"bad key":              {map[string]any{"lines": []any{line(nails, 1)}, "idempotencyKey": "short", "expectedTotalPoints": 750}, 400, "INVALID_REQUEST"},
		"no key":               {map[string]any{"lines": []any{line(nails, 1)}, "expectedTotalPoints": 750}, 400, "INVALID_REQUEST"},
		"extra key":            {map[string]any{"lines": []any{line(nails, 1)}, "idempotencyKey": idemKeyFor("v"), "expectedTotalPoints": 750, "pricePoints": 1}, 400, "INVALID_REQUEST"},
		"extra key in a line":  {fmt.Sprintf(`{"lines":[{"productId":%d,"quantity":1,"unitPricePoints":1}],"idempotencyKey":"%s","expectedTotalPoints":1}`, nails, idemKeyFor("v")), 400, "INVALID_REQUEST"},
		"a client-sent player": {map[string]any{"lines": []any{line(nails, 1)}, "idempotencyKey": idemKeyFor("v"), "expectedTotalPoints": 750, "playerId": poorID}, 400, "INVALID_REQUEST"},
		"two json documents":   {fmt.Sprintf(`{"lines":[{"productId":%d,"quantity":1}],"idempotencyKey":"%s","expectedTotalPoints":750}{}`, nails, idemKeyFor("v")), 400, "INVALID_REQUEST"},
		"not json":             {`lines=1`, 400, "INVALID_REQUEST"},
		"unknown product":      {map[string]any{"lines": []any{line(999999999, 1)}, "idempotencyKey": idemKeyFor("v"), "expectedTotalPoints": 750}, 404, "SHOP_PRODUCT_NOT_FOUND"},
		"switched-off product": {map[string]any{"lines": []any{line(c.ids["construction-pliers"], 1)}, "idempotencyKey": idemKeyFor("v"), "expectedTotalPoints": 400}, 0, "SHOP_PRODUCT_DISABLED"},
		"marked unavailable":   {map[string]any{"lines": []any{line(c.ids["construction-shovel"], 1)}, "idempotencyKey": idemKeyFor("v"), "expectedTotalPoints": 500}, 0, "SHOP_PRODUCT_DISABLED"},
		"more than in stock":   {map[string]any{"lines": []any{line(nails, 1), line(hammer, 3)}, "idempotencyKey": idemKeyFor("v"), "expectedTotalPoints": 1800}, 0, "OUT_OF_STOCK"},
		"over purchase limit":  {map[string]any{"lines": []any{line(c.ids["construction-wire"], 4)}, "idempotencyKey": idemKeyFor("v"), "expectedTotalPoints": 1400}, 0, "PURCHASE_LIMIT_REACHED"},
		"an ordinary product":  {map[string]any{"lines": []any{line(c.product(c.a1, "Ordinary Tent", 50, nil), 1)}, "idempotencyKey": idemKeyFor("v"), "expectedTotalPoints": 50}, 404, "SHOP_PRODUCT_NOT_FOUND"},
	} {
		r := post(buyer, tc.body)
		if r.Status < 400 || r.Status >= 500 || (tc.status != 0 && r.Status != tc.status) || r.errCode(t) != tc.code {
			t.Errorf("%s: want %d %s, got %d %s", name, tc.status, tc.code, r.Status, r.Body)
		}
	}
	// Not enough points for the whole cart: nothing is bought, not even the lines that would fit.
	if r := c.order(poor, idemKeyFor("poor"), 1100, conLine{"construction-nails", 1}, conLine{"construction-hammer", 1}); r.errCode(t) != codeInsufficientFunds || r.Status < 400 {
		t.Fatalf("insufficient funds: %d %s", r.Status, r.Body)
	}
	// No verified DayZ link: no order and no quote.
	if r := c.order(unlinked, idemKeyFor("nolink"), 750, conLine{"construction-nails", 1}); r.Status < 400 || r.Status >= 500 {
		t.Fatalf("an unlinked user cannot order: %d %s", r.Status, r.Body)
	}
	if r := c.do(http.MethodPost, c.con(c.a1, "/quote"), unlinked, map[string]any{"lines": c.lines(conLine{"construction-nails", 1})}); r.Status < 400 || r.Status >= 500 {
		t.Fatalf("an unlinked user cannot quote: %d %s", r.Status, r.Body)
	}
	if got := c.written(); got != start {
		t.Fatalf("a refused order wrote something: %+v -> %+v", start, got)
	}
	if c.balanceOf(c.a1, buyer) != 100000 || c.balanceOf(c.a1, poor) != 700 || c.stockLeft("construction-nails") != 50 || c.stockLeft("construction-hammer") != 2 {
		t.Fatal("a refused order moved points or stock")
	}

	// The quote names what stops each line without failing.
	q := c.expect(c.do(http.MethodPost, c.con(c.a1, "/quote"), poor, map[string]any{"lines": []any{line(nails, 1), line(hammer, 3), line(c.ids["construction-shovel"], 1), line(999999999, 1)}}), http.StatusOK, "quote with problems").JSON(t)
	codes := map[string]bool{}
	for _, raw := range q["problems"].([]any) {
		codes[raw.(map[string]any)["code"].(string)] = true
	}
	if q["ok"] != false || q["affordable"] != false || !codes["OUT_OF_STOCK"] || !codes["SHOP_PRODUCT_DISABLED"] || !codes["SHOP_PRODUCT_NOT_FOUND"] {
		t.Fatalf("quote problems: %v", q)
	}
	for _, bad := range []any{map[string]any{"lines": []any{}}, map[string]any{"lines": []any{line(nails, 1)}, "extra": 1}, map[string]any{"lines": []any{line(nails, 0)}}, map[string]any{"lines": []any{line(nails, 1), line(nails, 2)}}} {
		if r := c.do(http.MethodPost, c.con(c.a1, "/quote"), buyer, bad); r.Status != http.StatusBadRequest {
			t.Errorf("quote %v: %d %s", bad, r.Status, r.Body)
		}
	}

	// The purchase limit counts units across orders, per product.
	c.orderOK(buyer, 700, conLine{"construction-wire", 2})
	if r := c.order(buyer, idemKeyFor("limit"), 700, conLine{"construction-wire", 2}); r.errCode(t) != "PURCHASE_LIMIT_REACHED" {
		t.Fatalf("2 + 2 of a limit of 3: %d %s", r.Status, r.Body)
	}
	for _, raw := range c.getJSON(c.con(c.a1, ""), buyer)["products"].([]any) {
		if p := raw.(map[string]any); p["sku"] == "construction-wire" && p["maxOrderQuantity"].(float64) != 1 {
			t.Fatalf("the catalog shows what the limit still allows: %v", p)
		}
	}
	c.orderOK(buyer, 350, conLine{"construction-wire", 1})
	c.allIntegrity(c.a1)
}

func TestConstructionPriceChangedNeedsANewConfirmation(t *testing.T) {
	c := newConWorld(t)
	buyer := c.players[0]
	pid := c.linkPlayer(c.a1, buyer, "Price Watcher")
	c.grant(c.a1, pid, 5000)
	c.stock("construction-nails", 10)
	start := c.written()
	for _, expected := range []int64{1499, 1501, 1, 750} {
		r := c.order(buyer, idemKeyFor("pc"), expected, conLine{"construction-nails", 2})
		if r.Status != http.StatusConflict || r.errCode(t) != codePriceChanged {
			t.Fatalf("expected total %d: %d %s", expected, r.Status, r.Body)
		}
		q, _ := r.JSON(t)["quote"].(map[string]any)
		if q == nil || q["totalPoints"].(float64) != 1500 || q["balance"].(float64) != 5000 || len(q["lines"].([]any)) != 1 {
			t.Fatalf("PRICE_CHANGED carries a fresh quote: %s", r.Body)
		}
	}
	// The buyer saw 1500; staff raise the price before the order arrives.
	key := idemKeyFor("pc-raised")
	c.expect(c.edit("construction-nails", map[string]any{"pricePoints": 800}), http.StatusOK, "raise")
	r := c.order(buyer, key, 1500, conLine{"construction-nails", 2})
	if r.Status != http.StatusConflict || r.errCode(t) != codePriceChanged || r.JSON(t)["quote"].(map[string]any)["totalPoints"].(float64) != 1600 {
		t.Fatalf("a raised price: %d %s", r.Status, r.Body)
	}
	if c.written() != start || c.balanceOf(c.a1, buyer) != 5000 || c.stockLeft("construction-nails") != 10 {
		t.Fatalf("PRICE_CHANGED charged or reserved something: %+v", c.written())
	}
	// A refusal does not burn the key: the same key with the confirmed new total goes through.
	ok := c.expect(c.order(buyer, key, 1600, conLine{"construction-nails", 2}), http.StatusCreated, "confirmed new total").JSON(t)
	if ok["remainingBalance"].(float64) != 3400 {
		t.Fatalf("charged the server's price: %v", ok)
	}
	// A later price change never alters the placed order, and its replay is still the same order.
	c.expect(c.edit("construction-nails", map[string]any{"pricePoints": 5}), http.StatusOK, "drop")
	again := c.expect(c.order(buyer, key, 1600, conLine{"construction-nails", 2}), http.StatusOK, "replay after a price change").JSON(t)
	if again["duplicate"] != true || again["purchase"].(map[string]any)["totalPoints"].(float64) != 1600 || c.balanceOf(c.a1, buyer) != 3400 {
		t.Fatalf("replay: %v", again)
	}
	c.allIntegrity(c.a1)
}

// --- concurrency --------------------------------------------------------------------------------------

func TestConstructionConcurrentOrders(t *testing.T) {
	c := newConWorld(t)
	buyer, saver, twin := c.players[0], c.players[1], c.players[2]
	c.grant(c.a1, c.linkPlayer(c.a1, buyer, "Last Unit"), 100000)
	c.grant(c.a1, c.linkPlayer(c.a1, saver, "Thin Wallet"), 1000)
	c.grant(c.a1, c.linkPlayer(c.a1, twin, "Double Clicker"), 100000)
	run := func(n int, fn func(i int) *apiResult) []*apiResult {
		out := make([]*apiResult, n)
		var wg sync.WaitGroup
		startGate := make(chan struct{})
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-startGate
				out[i] = fn(i)
			}(i)
		}
		close(startGate)
		wg.Wait()
		return out
	}
	tally := func(rs []*apiResult) map[string]int {
		got := map[string]int{}
		for _, r := range rs {
			switch r.Status {
			case http.StatusCreated:
				got["created"]++
			case http.StatusOK:
				got["replayed"]++
			default:
				got[r.errCode(t)]++
			}
		}
		return got
	}

	t.Run("the last unit in stock is sold once", func(t *testing.T) {
		c.stock("construction-hatchet", 1)
		c.stock("construction-hacksaw", 50)
		// Carts overlap in opposite line order: products are locked in ascending id, so no deadlock.
		got := tally(run(12, func(i int) *apiResult {
			if i%2 == 0 {
				return c.order(buyer, idemKeyFor("last"), 900, conLine{"construction-hatchet", 1}, conLine{"construction-hacksaw", 1})
			}
			return c.order(buyer, idemKeyFor("last"), 900, conLine{"construction-hacksaw", 1}, conLine{"construction-hatchet", 1})
		}))
		if got["created"] != 1 || got["OUT_OF_STOCK"] != 11 {
			t.Fatalf("one winner, eleven OUT_OF_STOCK: %v", got)
		}
		if c.stockLeft("construction-hatchet") != 0 || c.stockLeft("construction-hacksaw") != 49 || c.balanceOf(c.a1, buyer) != 100000-900 {
			t.Fatalf("stock %d/%d balance %d", c.stockLeft("construction-hatchet"), c.stockLeft("construction-hacksaw"), c.balanceOf(c.a1, buyer))
		}
	})

	t.Run("a limited balance is never overspent", func(t *testing.T) {
		c.stock("construction-hammer", 100)
		got := tally(run(12, func(int) *apiResult {
			return c.order(saver, idemKeyFor("thin"), 350, conLine{"construction-hammer", 1})
		}))
		if got["created"] != 2 || got[codeInsufficientFunds] != 10 {
			t.Fatalf("1000 points buy two hammers at 350: %v", got)
		}
		if c.balanceOf(c.a1, saver) != 300 || c.stockLeft("construction-hammer") != 98 {
			t.Fatalf("balance %d stock %d", c.balanceOf(c.a1, saver), c.stockLeft("construction-hammer"))
		}
		if n := c.count(`SELECT COUNT(*) FROM player_points WHERE guild_id=$1 AND balance < 0`, c.guildOf(c.a1)); n != 0 {
			t.Fatal("a balance went negative")
		}
	})

	t.Run("twenty identical requests are one order", func(t *testing.T) {
		c.stock("construction-planks", 100)
		c.stock("construction-wire", 100)
		before := c.written()
		key := idemKeyFor("twenty")
		rs := run(20, func(int) *apiResult {
			return c.order(twin, key, 1150, conLine{"construction-planks", 2}, conLine{"construction-wire", 1})
		})
		got := tally(rs)
		if got["created"] != 1 || got["replayed"] != 19 {
			t.Fatalf("one 201 and nineteen 200: %v", got)
		}
		ids := map[int64]bool{}
		for _, r := range rs {
			ids[purchaseID(r.JSON(t))] = true
			if r.Status == http.StatusOK && r.JSON(t)["duplicate"] != true {
				t.Fatalf("a replay says duplicate: %s", r.Body)
			}
		}
		after := c.written()
		if len(ids) != 1 || after.Purchases != before.Purchases+1 || after.Items != before.Items+2 || after.Ledger != before.Ledger+1 || after.Deliveries != before.Deliveries+1 {
			t.Fatalf("one order: ids %v, %+v -> %+v", ids, before, after)
		}
		if c.balanceOf(c.a1, twin) != 100000-1150 || c.stockLeft("construction-planks") != 98 || c.stockLeft("construction-wire") != 99 {
			t.Fatalf("charged or took stock more than once: balance %d", c.balanceOf(c.a1, twin))
		}
		// The key raced by two DIFFERENT carts: one order, the other refused.
		key2 := idemKeyFor("raced")
		got = tally(run(10, func(i int) *apiResult {
			return c.order(twin, key2, int64(400*(1+i%2)), conLine{"construction-planks", 1 + i%2})
		}))
		if got["created"] != 1 || got["created"]+got["replayed"]+got["DUPLICATE_PURCHASE"] != 10 || got["DUPLICATE_PURCHASE"] != 5 {
			t.Fatalf("one key, two carts: %v", got)
		}
	})
	c.allIntegrity(c.a1)
}

// --- refund and fulfilment through the existing routes -----------------------------------------------

func TestConstructionRefundRestocksEveryLineAndCreditsOnce(t *testing.T) {
	c := newConWorld(t)
	buyer := c.players[0]
	pid := c.linkPlayer(c.a1, buyer, "Refund Me")
	c.grant(c.a1, pid, 10000)
	c.stock("construction-nails", 10)
	c.stock("construction-hammer", 5)
	c.stock("construction-shovel", 5)
	refund := func(id int64, actor string) *apiResult {
		return c.do(http.MethodPost, c.shopPath(c.a1, fmt.Sprintf("/purchases/%d/refund", id)), actor, map[string]any{"reason": "Changed my mind"})
	}
	fulfil := func(id int64, actor string) *apiResult {
		return c.do(http.MethodPost, c.shopPath(c.a1, fmt.Sprintf("/purchases/%d/fulfill", id)), actor, nil)
	}
	source := func(id int64) string { return fmt.Sprintf("purchase:%d", id) }

	id := c.orderOK(buyer, 3100, conLine{"construction-nails", 3}, conLine{"construction-hammer", 1}, conLine{"construction-shovel", 1})
	if c.balanceOf(c.a1, buyer) != 6900 || c.stockLeft("construction-nails") != 7 || c.stockLeft("construction-hammer") != 4 || c.stockLeft("construction-shovel") != 4 {
		t.Fatal("after the order")
	}
	if r := refund(id, buyer); r.Status != http.StatusForbidden {
		t.Fatalf("a player cannot refund: %d", r.Status)
	}
	rr := c.expect(refund(id, c.admin), http.StatusOK, "refund").JSON(t)
	if rr["purchase"].(map[string]any)["status"] != "REFUNDED" || rr["remainingBalance"].(float64) != 10000 {
		t.Fatalf("refund: %v", rr)
	}
	if c.stockLeft("construction-nails") != 10 || c.stockLeft("construction-hammer") != 5 || c.stockLeft("construction-shovel") != 5 {
		t.Fatalf("every line is restocked: %d %d %d", c.stockLeft("construction-nails"), c.stockLeft("construction-hammer"), c.stockLeft("construction-shovel"))
	}
	// Refunding again (also concurrently) credits nothing more.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r := refund(id, c.admin); r.Status == http.StatusOK && r.JSON(t)["remainingBalance"].(float64) != 10000 {
				t.Errorf("a second refund credited again: %s", r.Body)
			}
		}()
	}
	wg.Wait()
	guild := c.guildOf(c.a1)
	if n := c.count(`SELECT COUNT(*) FROM point_transactions WHERE guild_id=$1 AND reason_type='SHOP_REFUND' AND source_key=$2`, guild, source(id)); n != 1 {
		t.Fatalf("exactly one compensating credit: %d", n)
	}
	if n := c.count(`SELECT COALESCE(SUM(amount),0) FROM point_transactions WHERE guild_id=$1 AND source_key=$2`, guild, source(id)); n != 0 {
		t.Fatalf("debit and credit cancel: %d", n)
	}
	if c.balanceOf(c.a1, buyer) != 10000 || c.stockLeft("construction-nails") != 10 {
		t.Fatalf("repeat refunds moved points or stock: %d", c.balanceOf(c.a1, buyer))
	}
	// A refunded order no longer counts against a purchase limit and cannot be fulfilled.
	if r := fulfil(id, c.admin); r.Status != http.StatusConflict {
		t.Fatalf("fulfil a refunded order: %d %s", r.Status, r.Body)
	}

	// Fulfilment: staff hand the whole order over; it is one order, fulfilled once.
	id2 := c.orderOK(buyer, 1100, conLine{"construction-nails", 1}, conLine{"construction-hammer", 1})
	if r := fulfil(id2, buyer); r.Status != http.StatusForbidden {
		t.Fatalf("a player cannot fulfil: %d", r.Status)
	}
	f := c.expect(fulfil(id2, c.admin), http.StatusOK, "fulfil").JSON(t)["purchase"].(map[string]any)
	if f["status"] != "FULFILLED" || len(f["items"].([]any)) != 2 {
		t.Fatalf("fulfilled: %v", f)
	}
	if r := fulfil(id2, c.admin); r.Status != http.StatusConflict {
		t.Fatalf("fulfil twice: %d %s", r.Status, r.Body)
	}
	// The buyer's confirmation is opened for a cart order as for any order: one per order, awaiting
	// the buyer, whatever the number of lines. Staff read the same one.
	for what, r := range map[string]*apiResult{
		"buyer": c.do(http.MethodGet, c.shopPath(c.a1, fmt.Sprintf("/me/purchases/%d/confirmation", id2)), buyer, nil),
		"staff": c.do(http.MethodGet, c.shopPath(c.a1, fmt.Sprintf("/admin/purchases/%d/confirmation", id2)), c.admin, nil),
	} {
		conf, _ := c.expect(r, http.StatusOK, what+" confirmation view").JSON(t)["confirmation"].(map[string]any)
		if conf["purchaseId"] != float64(id2) || conf["state"] != "AWAITING_BUYER" || conf["canConfirmReceived"] != true || conf["canReportIssue"] != true || conf["respondedAt"] != nil {
			t.Fatalf("%s confirmation of a fulfilled cart order: %s", what, r.Body)
		}
	}
	if n := c.count(`SELECT COUNT(*) FROM shop_order_confirmations WHERE purchase_id=$1`, id2); n != 1 {
		t.Fatalf("one confirmation per cart order: %d", n)
	}
	// The order that was refunded before any handover has nothing to confirm.
	if r := c.do(http.MethodGet, c.shopPath(c.a1, fmt.Sprintf("/me/purchases/%d/confirmation", id)), buyer, nil); r.Status != http.StatusNotFound || r.errCode(t) != "ORDER_CONFIRMATION_NOT_FOUND" {
		t.Fatalf("confirmation of an order never handed over: %d %s", r.Status, r.Body)
	}
	if c.balanceOf(c.a1, buyer) != 8900 || c.stockLeft("construction-nails") != 9 || c.stockLeft("construction-hammer") != 4 {
		t.Fatal("fulfilment moves neither points nor stock")
	}
	c.allIntegrity(c.a1)
}

// --- the department is not the ordinary shop -------------------------------------------------------

func TestConstructionProductsAreOutsideTheOrdinaryShopAndAutoDelivery(t *testing.T) {
	c := newConWorld(t)
	f := newF5World(t, c.factionWorld) // links players[0], funds them, sets the Discord trader up
	buyer := f.player
	c.stock("construction-nails", 50)
	c.stock("construction-hammer", 50)
	nails := c.ids["construction-nails"]
	ordinary := c.product(c.a1, "Ordinary Compass", 100, map[string]any{"stockMode": "FINITE", "stockQuantity": 5})

	// The ordinary catalog and admin lists never show a department row.
	for _, path := range []string{"/products", "/categories", "/admin/products", "/admin/categories"} {
		actor := buyer
		if strings.HasPrefix(path, "/admin") {
			actor = c.admin
		}
		r := c.do(http.MethodGet, c.shopPath(c.a1, path), actor, nil)
		if r.Status != http.StatusOK || bytes.Contains(r.Body, []byte("Box of Nails")) || bytes.Contains(r.Body, []byte(`"Materials"`)) || bytes.Contains(r.Body, []byte("construction-")) {
			t.Errorf("GET %s shows the department: %d %s", path, r.Status, r.Body)
		}
	}
	if r := c.do(http.MethodGet, c.shopPath(c.a1, "/products"), buyer, nil); !bytes.Contains(r.Body, []byte("Ordinary Compass")) {
		t.Fatalf("the ordinary catalog still lists ordinary products: %s", r.Body)
	}
	for _, rt := range []struct {
		method, path string
		actor        string
		body         any
	}{
		{http.MethodGet, fmt.Sprintf("/products/%d", nails), buyer, nil},
		{http.MethodGet, fmt.Sprintf("/admin/products/%d", nails), c.admin, nil},
		{http.MethodPut, fmt.Sprintf("/products/%d", nails), c.admin, map[string]any{"pricePoints": 1}},
		{http.MethodPut, fmt.Sprintf("/products/%d", nails), c.admin, map[string]any{"className": "M4A1", "productType": "WEAPON"}},
		{http.MethodGet, fmt.Sprintf("/admin/products/%d/auto-delivery", nails), c.admin, nil},
		{http.MethodPut, fmt.Sprintf("/admin/products/%d/auto-delivery", nails), c.admin, map[string]any{"enabled": true}},
	} {
		if r := c.do(rt.method, c.shopPath(c.a1, rt.path), rt.actor, rt.body); r.Status < 400 || r.Status >= 500 {
			t.Errorf("%s %s must not reach a department product: %d %s", rt.method, rt.path, r.Status, r.Body)
		}
	}
	// The automatic-delivery switch answers for a department product as for an unknown one, also
	// with a body that would be valid for an ordinary product.
	for _, rt := range []struct {
		method string
		body   any
	}{{http.MethodGet, nil}, {http.MethodPut, map[string]any{"autoDelivery": true, "className": "M4A1"}}, {http.MethodPut, map[string]any{"autoDelivery": false}}} {
		if r := c.do(rt.method, c.shopPath(c.a1, fmt.Sprintf("/admin/products/%d/auto-delivery", nails)), c.admin, rt.body); r.Status != http.StatusNotFound || r.errCode(t) != "SHOP_PRODUCT_NOT_FOUND" {
			t.Errorf("%s auto-delivery of a department product: %d %s", rt.method, r.Status, r.Body)
		}
	}
	if r := c.do(http.MethodGet, c.shopPath(c.a1, fmt.Sprintf("/admin/products/%d/auto-delivery", ordinary)), c.admin, nil); r.Status != http.StatusOK {
		t.Errorf("auto-delivery of an ordinary product: %d %s", r.Status, r.Body)
	}
	if c.adminProductPrice(nails) != 750 || c.count(`SELECT COUNT(*) FROM shop_products WHERE id=$1 AND class_name='NailBox' AND product_type='ITEM' AND NOT auto_delivery`, nails) != 1 {
		t.Fatal("an ordinary admin route changed a department product")
	}
	// An ordinary product cannot be filed under a department category, nor a category renamed there.
	var deptCategory int64
	if err := c.a.DB.Pool.QueryRow(context.Background(), `SELECT category_id FROM shop_products WHERE id=$1`, nails).Scan(&deptCategory); err != nil {
		t.Fatal(err)
	}
	if r := c.do(http.MethodPost, c.shopPath(c.a1, "/products"), c.admin, map[string]any{"name": "Smuggled Rifle", "pricePoints": 1, "productType": "ITEM", "categoryId": deptCategory}); r.Status < 400 || r.Status >= 500 {
		t.Fatalf("a product in a department category: %d %s", r.Status, r.Body)
	}
	if r := c.do(http.MethodPut, c.shopPath(c.a1, fmt.Sprintf("/products/%d", ordinary)), c.admin, map[string]any{"categoryId": deptCategory}); r.Status < 400 || r.Status >= 500 {
		t.Fatalf("moving a product into a department category: %d %s", r.Status, r.Body)
	}
	if r := c.do(http.MethodPut, c.shopPath(c.a1, fmt.Sprintf("/categories/%d", deptCategory)), c.admin, map[string]any{"name": "Weapons"}); r.Status < 400 || r.Status >= 500 {
		t.Fatalf("editing a department category: %d %s", r.Status, r.Body)
	}

	// Not purchasable through the single-product purchase, a purchase intent, or the Discord trader.
	before, balance := c.written(), c.balanceOf(c.a1, buyer)
	if r := c.buy(c.a1, buyer, nails, 1, idemKeyFor("single")); r.Status != http.StatusNotFound || r.errCode(t) != "SHOP_PRODUCT_NOT_FOUND" {
		t.Fatalf("single purchase of a department product: %d %s", r.Status, r.Body)
	}
	if r := c.do(http.MethodPost, c.shopPath(c.a1, "/purchase-intents"), buyer, map[string]any{"productId": nails, "quantity": 1, "confirmedGeneration": 0}); r.Status < 400 || r.Status >= 500 {
		t.Fatalf("a purchase intent for a department product: %d %s", r.Status, r.Body)
	}
	receipt, err := f.trader.TraderBuy(context.Background(), f.buyer, c.a1.InstallationID, discord.TraderBuy{ProductID: nails, Quantity: 1, Key: idemKeyFor("trader")})
	if err == nil || receipt.OrderID != 0 {
		t.Fatalf("the Discord trader sold a department product: %+v", receipt)
	}
	if c.written() != before || c.balanceOf(c.a1, buyer) != balance || c.stockLeft("construction-nails") != 50 {
		t.Fatalf("a refused purchase wrote something: %+v -> %+v", before, c.written())
	}
	// The trader and the single purchase still sell ordinary products.
	if _, err := f.trader.TraderBuy(context.Background(), f.buyer, c.a1.InstallationID, discord.TraderBuy{ProductID: ordinary, Quantity: 1, Key: idemKeyFor("trader-ok")}); err != nil {
		t.Fatalf("the trader still sells ordinary products: %v", err)
	}
	c.buyOK(c.a1, buyer, ordinary, 1)

	// A cart order - of several lines or of one - is never a candidate for automatic delivery,
	// and a department product can never be marked for it.
	multi := c.orderOK(buyer, 1100, conLine{"construction-nails", 1}, conLine{"construction-hammer", 1})
	single := c.orderOK(buyer, 750, conLine{"construction-nails", 1})
	auto := repository.NewShopAutoDeliveryRepository(c.a.DB.Pool)
	_, server := c.gameContext(c.a1)
	candidates, err := auto.Candidates(context.Background(), c.a1.OrgID, c.a1.InstallationID, server, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, cand := range candidates {
		if cand.PurchaseID == multi || cand.PurchaseID == single {
			t.Fatalf("a department order is an auto-delivery candidate: %+v", cand)
		}
	}
	if n := c.count(`SELECT COUNT(*) FROM shop_deliveries WHERE purchase_id = ANY($1) AND delivery_policy='MANUAL_PICKUP'`, []int64{multi, single}); n != 2 {
		t.Fatalf("department orders wait in the manual pickup queue: %d", n)
	}
	for name, sql := range map[string]string{
		"auto delivery on":       `UPDATE shop_products SET auto_delivery=TRUE WHERE id=$1`,
		"coordinate delivery":    `UPDATE shop_products SET delivery_policy='MANUAL_COORDINATE' WHERE id=$1`,
		"a weapon class":         `UPDATE shop_products SET class_name='M4A1' WHERE id=$1`,
		"no class":               `UPDATE shop_products SET class_name=NULL WHERE id=$1`,
		"another product type":   `UPDATE shop_products SET product_type='VEHICLE' WHERE id=$1`,
		"out of the department":  `UPDATE shop_products SET department=NULL, sku=NULL WHERE id=$1`,
		"another sku":            `UPDATE shop_products SET sku='construction-m4' WHERE id=$1`,
		"another installation":   fmt.Sprintf(`UPDATE shop_products SET installation_id=%d, organization_id=%d WHERE id=$1`, c.b1.InstallationID, c.b1.OrgID),
		"an unknown department":  `UPDATE shop_products SET department='weapons' WHERE id=$1`,
		"order cap out of range": `UPDATE shop_products SET max_order_quantity=101 WHERE id=$1`,
	} {
		if _, err := c.a.DB.Pool.Exec(context.Background(), sql, nails); err == nil {
			t.Errorf("the database accepted %s on a department product", name)
		}
	}
	if _, err := c.a.DB.Pool.Exec(context.Background(), `UPDATE shop_products SET department='construction', sku='construction-smuggled' WHERE id=$1`, ordinary); err == nil {
		t.Error("the database let an ordinary product into the department")
	}
	if _, err := c.a.DB.Pool.Exec(context.Background(), `INSERT INTO shop_products(organization_id, installation_id, name, slug, price_points, product_type, department, sku, class_name)
SELECT organization_id, installation_id, 'Dup Nails', 'dup-nails', 1, 'ITEM', 'construction', 'construction-nails', 'NailBox' FROM shop_products WHERE id=$1`, nails); err == nil {
		t.Error("the database accepted a second product with the same sku on one installation")
	}
	c.allIntegrity(c.a1)
}

// --- admin edits --------------------------------------------------------------------------------------

func TestConstructionAdminEditsOnlyTheEditableFields(t *testing.T) {
	c := newConWorld(t)
	player, member := c.players[0], c.member
	c.linkPlayer(c.a1, player, "Not Staff")
	nails := c.ids["construction-nails"]

	// What a product IS cannot be changed: there is no such key.
	for _, body := range []string{
		`{"className":"M4A1"}`, `{"class_name":"M4A1"}`, `{"productType":"WEAPON"}`, `{"department":null}`, `{"department":"weapons"}`, `{"sku":"construction-m4"}`,
		`{"name":"M4A1"}`, `{"unitLabel":"1 rifle"}`, `{"categoryId":null}`, `{"deliveryPolicy":"MANUAL_COORDINATE"}`, `{"deliveryType":"AUTO"}`, `{"autoDelivery":true}`,
		`{"imageKey":"shop/products/1/1/1/x.png"}`, `{"pricePoints":5,"className":"AKM"}`, `{"id":1}`, `[]`, `{"pricePoints":"free"}`, `{"pricePoints":1.5}`,
	} {
		if r := c.do(http.MethodPut, c.conAdmin(c.a1, fmt.Sprintf("/products/%d", nails)), c.admin, body); r.Status != http.StatusBadRequest {
			t.Errorf("%s: want 400, got %d %s", body, r.Status, r.Body)
		}
	}
	// Values out of range.
	for _, body := range []map[string]any{
		{"pricePoints": 0}, {"pricePoints": -10}, {"pricePoints": 1000000001}, {"stockQuantity": -1}, {"stockMode": "PLENTY"},
		{"maxOrderQuantity": 0}, {"maxOrderQuantity": 101}, {"purchaseLimit": 0}, {"purchaseLimit": 1001}, {"sortOrder": 10001},
		{"description": strings.Repeat("d", 1001)}, {"imageAlt": strings.Repeat("a", 201)}, {"unavailableReason": strings.Repeat("r", 201)},
	} {
		if r := c.edit("construction-nails", body); r.Status != http.StatusBadRequest || r.errCode(t) != "INVALID_REQUEST" {
			t.Errorf("%v: want 400 INVALID_REQUEST, got %d %s", body, r.Status, r.Body)
		}
	}
	p := c.adminProduct("construction-nails")
	if p["className"] != "NailBox" || p["name"] != "Box of Nails" || p["pricePoints"].(float64) != 750 || p["isActive"] != false || c.auditRows("shop_department_product_updated") != 0 {
		t.Fatalf("a refused edit changed or audited something: %v", p)
	}

	// Everything editable, in one partial update; then cleared.
	up := c.expect(c.edit("construction-nails", map[string]any{"pricePoints": 820, "stockQuantity": 33, "isActive": true, "description": "  A box of nails.  ", "imageAlt": "A box of nails",
		"unavailableReason": "", "sortOrder": 7, "purchaseLimit": 40, "maxOrderQuantity": 10}), http.StatusOK, "edit").JSON(t)["product"].(map[string]any)
	if up["pricePoints"].(float64) != 820 || up["stockQuantity"].(float64) != 33 || up["isActive"] != true || up["description"] != "A box of nails." || up["imageAlt"] != "A box of nails" ||
		up["sortOrder"].(float64) != 7 || up["purchaseLimit"].(float64) != 40 || up["maxOrderQuantity"].(float64) != 10 || up["available"] != true || up["className"] != "NailBox" || up["sku"] != "construction-nails" {
		t.Fatalf("edit: %v", up)
	}
	up = c.expect(c.edit("construction-nails", map[string]any{"purchaseLimit": nil, "maxOrderQuantity": nil, "stockMode": "UNLIMITED", "stockQuantity": nil, "unavailableReason": "Restocking"}), http.StatusOK, "clear").JSON(t)["product"].(map[string]any)
	if up["purchaseLimit"] != nil || up["maxOrderQuantity"] != nil || up["stockMode"] != "UNLIMITED" || up["stockQuantity"] != nil || up["available"] != false || up["pricePoints"].(float64) != 820 {
		t.Fatalf("clear: %v", up)
	}
	if up := c.expect(c.edit("construction-nails", map[string]any{}), http.StatusOK, "empty update").JSON(t)["product"].(map[string]any); up["pricePoints"].(float64) != 820 {
		t.Fatalf("an empty update changes nothing: %v", up)
	}
	if n := c.auditRows("shop_department_product_updated"); n != 3 {
		t.Fatalf("every accepted edit is audited: %d", n)
	}
	var beforePrice, afterPrice int64
	if err := c.a.DB.Pool.QueryRow(context.Background(), `SELECT (before_state->>'pricePoints')::bigint, (after_state->>'pricePoints')::bigint FROM admin_audit_log
WHERE installation_id=$1 AND action='shop_department_product_updated' AND target=$2 AND actor_discord_id=$3 ORDER BY id LIMIT 1`, c.a1.InstallationID, fmt.Sprintf("product:%d", nails), c.admin).Scan(&beforePrice, &afterPrice); err != nil {
		t.Fatal(err)
	}
	if beforePrice != 750 || afterPrice != 820 {
		t.Fatalf("the audit row records before and after: %d -> %d", beforePrice, afterPrice)
	}
	if n := c.count(`SELECT COUNT(*) FROM admin_audit_log WHERE installation_id=$1 AND (before_state::text LIKE '%A box of nails%' OR after_state::text LIKE '%Restocking%')`, c.a1.InstallationID); n != 0 {
		t.Fatal("free text does not belong in the audit snapshot")
	}

	// Only the organization's OWNER/ADMIN may use the admin routes.
	png := testPNG(t, 256, 256)
	for _, actor := range []string{player, member, c.b1.OwnerDiscordID, ""} {
		for _, rt := range []struct {
			method, path string
			body         any
		}{
			{http.MethodPost, "/seed", nil}, {http.MethodGet, "/products", nil}, {http.MethodPut, fmt.Sprintf("/products/%d", nails), map[string]any{"pricePoints": 1}},
			{http.MethodGet, fmt.Sprintf("/products/%d/image", nails), nil}, {http.MethodDelete, fmt.Sprintf("/products/%d/image", nails), nil},
		} {
			if r := c.do(rt.method, c.conAdmin(c.a1, rt.path), actor, rt.body); r.Status != http.StatusForbidden && r.Status != http.StatusUnauthorized && r.Status != http.StatusNotFound {
				t.Errorf("actor %q: %s %s: %d %s", actor, rt.method, rt.path, r.Status, r.Body)
			}
		}
		if r := c.uploadImage(c.a1, nails, actor, "nails.png", "image/png", png); r.Status != http.StatusForbidden && r.Status != http.StatusUnauthorized && r.Status != http.StatusNotFound {
			t.Errorf("actor %q uploaded an image: %d %s", actor, r.Status, r.Body)
		}
	}
	if r := c.do(http.MethodPut, c.conAdmin(c.a1, fmt.Sprintf("/products/%d", nails)), player, map[string]any{"pricePoints": 1}); r.Status != http.StatusForbidden || r.errCode(t) != "SHOP_FORBIDDEN" {
		t.Fatalf("a player on an admin route: %d %s", r.Status, r.Body)
	}
	if c.adminProductPrice(nails) != 820 || c.store.Len() != 0 {
		t.Fatalf("a non-admin changed something: price %d, %d stored objects", c.adminProductPrice(nails), c.store.Len())
	}
	// Unknown and ordinary product ids are 404 on the department's admin routes.
	ordinary := c.product(c.a1, "Ordinary Lamp", 10, nil)
	for _, id := range []int64{999999999, ordinary} {
		if r := c.do(http.MethodPut, c.conAdmin(c.a1, fmt.Sprintf("/products/%d", id)), c.admin, map[string]any{"pricePoints": 2}); r.Status != http.StatusNotFound {
			t.Errorf("product %d: %d %s", id, r.Status, r.Body)
		}
	}
}

// --- tenant isolation ---------------------------------------------------------------------------------

func TestConstructionTenantIsolation(t *testing.T) {
	c := newConWorld(t)
	bIDs := c.seed(c.b1)
	bAdmin := c.adminFor(c.b1)
	buyer := c.players[0]
	c.grant(c.a1, c.linkPlayer(c.a1, buyer, "Tenant A Buyer"), 5000)
	// Installation B belongs to another organization: its own admin funds its player.
	c.expect(c.adjust(c.b1, "grant", c.linkPlayer(c.b1, buyer, "Tenant B Buyer"), bAdmin, map[string]any{"amount": 5000, "reason": "test funds"}), http.StatusOK, "grant on B")
	c.stock("construction-nails", 10)
	aNails, bNails := c.ids["construction-nails"], bIDs["construction-nails"]
	if aNails == bNails {
		t.Fatal("each installation has its own products")
	}
	// The same SKU exists once per installation (the unique index is per installation).
	if n := c.count(`SELECT COUNT(*) FROM shop_products WHERE sku='construction-nails' AND installation_id IN ($1,$2)`, c.a1.InstallationID, c.b1.InstallationID); n != 2 {
		t.Fatalf("sku per installation: %d", n)
	}
	c.expect(c.uploadImage(c.a1, aNails, c.admin, "nails.png", "image/png", testPNG(t, 256, 256)), http.StatusCreated, "upload on a1")

	// Installation B's admin and players cannot read, edit, picture or buy installation A's product
	// through their own installation's routes.
	for _, rt := range []struct {
		method, path, actor string
		body                any
	}{
		{http.MethodPut, c.conAdmin(c.b1, fmt.Sprintf("/products/%d", aNails)), bAdmin, map[string]any{"pricePoints": 1, "isActive": true}},
		{http.MethodGet, c.conAdmin(c.b1, fmt.Sprintf("/products/%d/image", aNails)), bAdmin, nil},
		{http.MethodDelete, c.conAdmin(c.b1, fmt.Sprintf("/products/%d/image", aNails)), bAdmin, nil},
		{http.MethodGet, c.con(c.b1, fmt.Sprintf("/products/%d/image", aNails)), buyer, nil},
		{http.MethodPost, c.con(c.b1, "/orders"), buyer, map[string]any{"lines": []any{map[string]any{"productId": aNails, "quantity": 1}}, "idempotencyKey": idemKeyFor("x-tenant"), "expectedTotalPoints": 750}},
	} {
		if r := c.do(rt.method, rt.path, rt.actor, rt.body); r.Status != http.StatusNotFound {
			t.Errorf("%s %s: want 404, got %d %s", rt.method, rt.path, r.Status, r.Body)
		}
	}
	if r := c.uploadImage(c.b1, aNails, bAdmin, "x.png", "image/png", testPNG(t, 256, 256)); r.Status != http.StatusNotFound {
		t.Fatalf("an image for another tenant's product: %d %s", r.Status, r.Body)
	}
	// ... and not through installation A's routes either.
	for _, rt := range []struct{ method, path string }{
		{http.MethodGet, c.conAdmin(c.a1, "/products")}, {http.MethodPost, c.conAdmin(c.a1, "/seed")}, {http.MethodGet, c.conAdmin(c.a1, fmt.Sprintf("/products/%d/image", aNails))},
	} {
		if r := c.do(rt.method, rt.path, bAdmin, nil); r.Status < 400 || r.Status >= 500 {
			t.Errorf("tenant B's admin on tenant A's %s %s: %d", rt.method, rt.path, r.Status)
		}
	}
	q := c.expect(c.do(http.MethodPost, c.con(c.b1, "/quote"), buyer, map[string]any{"lines": []any{map[string]any{"productId": aNails, "quantity": 1}}}), http.StatusOK, "quote").JSON(t)
	if q["ok"] != false || len(q["lines"].([]any)) != 0 || q["totalPoints"].(float64) != 0 {
		t.Fatalf("another tenant's product is unknown to a quote: %v", q)
	}
	if c.adminProductPrice(aNails) != 750 || c.adminProduct("construction-nails")["hasImage"] != true || c.balanceOf(c.b1, buyer) != 5000 || c.stockLeft("construction-nails") != 10 {
		t.Fatal("tenant B changed something of tenant A")
	}
	// A's catalog is A's: B's player view lists only B's (none switched on).
	if got := c.getJSON(c.con(c.b1, ""), buyer); len(got["products"].([]any)) != 0 {
		t.Fatalf("tenant B's catalog: %v", got)
	}
	// An order on A debits A's balance only.
	c.orderOK(buyer, 750, conLine{"construction-nails", 1})
	if c.balanceOf(c.a1, buyer) != 4250 || c.balanceOf(c.b1, buyer) != 5000 {
		t.Fatalf("balances: %d / %d", c.balanceOf(c.a1, buyer), c.balanceOf(c.b1, buyer))
	}
	if n := c.count(`SELECT COUNT(*) FROM shop_purchases WHERE installation_id=$1`, c.b1.InstallationID); n != 0 {
		t.Fatalf("tenant B has %d purchases", n)
	}
	c.allIntegrity(c.a1)
	c.allIntegrity(c.b1)
}

// --- images -------------------------------------------------------------------------------------------

func TestConstructionProductImages(t *testing.T) {
	c := newConWorld(t)
	player := c.players[0]
	hammer, pliers := c.ids["construction-hammer"], c.ids["construction-pliers"]
	c.stock("construction-hammer", 1)
	png, jpg := testPNG(t, 256, 256), testJPEG(t, 300, 200)
	keyOf := func(id int64) string {
		var k string
		if err := c.a.DB.Pool.QueryRow(context.Background(), `SELECT COALESCE(image_key,'') FROM shop_products WHERE id=$1`, id).Scan(&k); err != nil {
			t.Fatal(err)
		}
		return k
	}

	// Refused uploads: nothing is stored and the product keeps no image.
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="256" height="256"><script>alert(1)</script></svg>`)
	gif := append([]byte("GIF89a"), make([]byte, 64)...)
	big := append(append([]byte{}, png...), make([]byte, 5<<20)...)
	for name, tc := range map[string]struct {
		filename, declared string
		data               []byte
		status             int
	}{
		"svg":                   {"x.svg", "image/svg+xml", svg, http.StatusUnsupportedMediaType},
		"svg declared as png":   {"x.png", "image/png", svg, http.StatusUnsupportedMediaType},
		"gif":                   {"x.gif", "image/gif", gif, http.StatusUnsupportedMediaType},
		"html":                  {"x.png", "image/png", []byte("<!doctype html><html><body>hi</body></html>"), http.StatusUnsupportedMediaType},
		"jpeg declared as png":  {"x.png", "image/png", jpg, http.StatusUnsupportedMediaType},
		"truncated png":         {"x.png", "image/png", png[:len(png)/2], http.StatusBadRequest},
		"corrupt png":           {"x.png", "image/png", append(append([]byte{}, png[:40]...), bytes.Repeat([]byte{0xAB}, 400)...), http.StatusBadRequest},
		"too small":             {"x.png", "image/png", testPNG(t, 64, 64), http.StatusBadRequest},
		"too large in pixels":   {"x.png", "image/png", testPNG(t, 2100, 130), http.StatusBadRequest},
		"empty":                 {"x.png", "image/png", nil, http.StatusBadRequest},
		"over five mebibytes":   {"x.png", "image/png", big, http.StatusRequestEntityTooLarge},
		"path in the file name": {"../../../../etc/passwd", "image/png", svg, http.StatusUnsupportedMediaType},
	} {
		if r := c.uploadImage(c.a1, hammer, c.admin, tc.filename, tc.declared, tc.data); r.Status != tc.status {
			t.Errorf("%s: want %d, got %d %s", name, tc.status, r.Status, r.Body)
		}
	}
	ct, twoParts := multipartBody(t, mpPart{"file", "a.png", "image/png", png}, mpPart{"file", "b.png", "image/png", png})
	if r, _ := c.send(http.MethodPost, c.conAdmin(c.a1, fmt.Sprintf("/products/%d/image", hammer)), c.admin, ct, twoParts); r.Status != http.StatusBadRequest {
		t.Errorf("two files: %d %s", r.Status, r.Body)
	}
	ct, wrongField := multipartBody(t, mpPart{"image", "a.png", "image/png", png})
	if r, _ := c.send(http.MethodPost, c.conAdmin(c.a1, fmt.Sprintf("/products/%d/image", hammer)), c.admin, ct, wrongField); r.Status != http.StatusBadRequest {
		t.Errorf("wrong field: %d %s", r.Status, r.Body)
	}
	if r, _ := c.send(http.MethodPost, c.conAdmin(c.a1, fmt.Sprintf("/products/%d/image", hammer)), c.admin, "image/png", png); r.Status != http.StatusUnsupportedMediaType {
		t.Errorf("a raw body: %d %s", r.Status, r.Body)
	}
	if r := c.uploadImage(c.a1, 999999999, c.admin, "x.png", "image/png", png); r.Status != http.StatusNotFound {
		t.Errorf("unknown product: %d %s", r.Status, r.Body)
	}
	if c.store.Len() != 0 || keyOf(hammer) != "" || c.auditRows("shop_department_product_image_set") != 0 {
		t.Fatalf("a refused upload stored %d objects", c.store.Len())
	}
	if r := c.do(http.MethodGet, c.con(c.a1, fmt.Sprintf("/products/%d/image", hammer)), player, nil); r.Status != http.StatusNotFound {
		t.Fatalf("no image yet: %d", r.Status)
	}

	// First upload: 201, stored under a server-made key, served with safe headers.
	up := c.expect(c.uploadImage(c.a1, hammer, c.admin, "../evil name.PNG", "image/png", png), http.StatusCreated, "upload").JSON(t)
	prod := up["product"].(map[string]any)
	version, _ := prod["imageVersion"].(string)
	if up["replaced"] != false || prod["hasImage"] != true || len(version) != 32 {
		t.Fatalf("upload: %v", up)
	}
	key1 := keyOf(hammer)
	wantPrefix := fmt.Sprintf("shop/products/%d/%d/%d/", c.a1.OrgID, c.a1.InstallationID, hammer)
	if !strings.HasPrefix(key1, wantPrefix) || key1 != wantPrefix+version+".png" || !assetstore.ValidKey(key1) || strings.Contains(key1, "evil") {
		t.Fatalf("storage key %q", key1)
	}
	stored, storedType, err := c.store.Get(context.Background(), key1)
	if err != nil || storedType != "image/png" || !bytes.Equal(stored, png) {
		t.Fatalf("the image is stored as uploaded: %v %s", err, storedType)
	}
	imagePath := c.con(c.a1, fmt.Sprintf("/products/%d/image", hammer))
	r, h := c.send(http.MethodGet, imagePath, player, "", nil)
	if r.Status != http.StatusOK || r.ContentType != "image/png" || !bytes.Equal(r.Body, png) || h.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(h.Get("Content-Security-Policy"), "sandbox") || h.Get("ETag") != `"`+version+`"` || strings.Contains(h.Get("Cache-Control"), "immutable") {
		t.Fatalf("serve: %d %s %v", r.Status, r.ContentType, h)
	}
	if _, h := c.send(http.MethodGet, imagePath+"?v="+version, player, "", nil); !strings.Contains(h.Get("Cache-Control"), "immutable") {
		t.Fatalf("a versioned URL is cacheable for good: %v", h)
	}
	if _, h := c.send(http.MethodGet, imagePath+"?v=00000000000000000000000000000000", player, "", nil); strings.Contains(h.Get("Cache-Control"), "immutable") {
		t.Fatal("a stale version must not be cached for good")
	}
	// The player's catalog carries the version and the alt text.
	c.expect(c.edit("construction-hammer", map[string]any{"imageAlt": "A claw hammer"}), http.StatusOK, "alt")
	for _, raw := range c.getJSON(c.con(c.a1, ""), player)["products"].([]any) {
		if p := raw.(map[string]any); p["sku"] == "construction-hammer" && (p["hasImage"] != true || p["imageVersion"] != version || p["imageAlt"] != "A claw hammer") {
			t.Fatalf("catalog image fields: %v", p)
		}
	}

	// A switched-off product's image is for staff only.
	c.expect(c.uploadImage(c.a1, pliers, c.admin, "p.jpg", "image/jpeg", jpg), http.StatusCreated, "upload for a switched-off product")
	if r := c.do(http.MethodGet, c.con(c.a1, fmt.Sprintf("/products/%d/image", pliers)), player, nil); r.Status != http.StatusNotFound {
		t.Fatalf("a player reads a switched-off product's image: %d", r.Status)
	}
	if r := c.do(http.MethodGet, c.conAdmin(c.a1, fmt.Sprintf("/products/%d/image", pliers)), c.admin, nil); r.Status != http.StatusOK || r.ContentType != "image/jpeg" {
		t.Fatalf("staff preview: %d %s", r.Status, r.ContentType)
	}
	// Another tenant cannot read it, whatever route they use.
	if r := c.do(http.MethodGet, c.con(c.b1, fmt.Sprintf("/products/%d/image", hammer)), player, nil); r.Status != http.StatusNotFound {
		t.Fatalf("another installation's route serves the image: %d", r.Status)
	}
	// Player routes of the shop need a synced user, not membership of the organization
	// (docs/SHOP.md section 7): a user who is no member reads this installation's catalog, and so
	// the picture of an active product, exactly as a player does - and nothing more than a player.
	outsider := c.b1.OwnerDiscordID
	if r := c.do(http.MethodGet, imagePath, outsider, nil); r.Status != http.StatusOK || r.ContentType != "image/png" || !bytes.Equal(r.Body, png) {
		t.Fatalf("a synced user outside the organization reads an active product's image as a player: %d %s", r.Status, r.ContentType)
	}
	if r := c.do(http.MethodGet, c.con(c.a1, fmt.Sprintf("/products/%d/image", pliers)), outsider, nil); r.Status != http.StatusNotFound {
		t.Fatalf("a user outside the organization read a switched-off product's image: %d", r.Status)
	}
	for _, id := range []int64{hammer, pliers} {
		if r := c.do(http.MethodGet, c.conAdmin(c.a1, fmt.Sprintf("/products/%d/image", id)), outsider, nil); r.Status != http.StatusForbidden {
			t.Fatalf("another organization's owner used the staff preview of product %d: %d", id, r.Status)
		}
	}
	if r := c.do(http.MethodGet, imagePath, "", nil); r.Status == http.StatusOK {
		t.Fatalf("a request without an acting user read the image: %d", r.Status)
	}

	// Replacement: 200, the old object is gone, the new one is served.
	rep := c.expect(c.uploadImage(c.a1, hammer, c.admin, "h.jpg", "", jpg), http.StatusOK, "replace").JSON(t)
	key2 := keyOf(hammer)
	if rep["replaced"] != true || key2 == key1 || !strings.HasSuffix(key2, ".jpg") {
		t.Fatalf("replace: %v %s", rep, key2)
	}
	if _, _, err := c.store.Get(context.Background(), key1); !errors.Is(err, assetstore.ErrNotFound) {
		t.Fatalf("the replaced object is deleted: %v", err)
	}
	if r := c.do(http.MethodGet, imagePath, player, nil); r.Status != http.StatusOK || r.ContentType != "image/jpeg" || !bytes.Equal(r.Body, jpg) {
		t.Fatalf("the new image is served: %d %s", r.Status, r.ContentType)
	}
	// An object another product still points at is never deleted.
	if _, err := c.a.DB.Pool.Exec(context.Background(), `UPDATE shop_products SET image_key=$1 WHERE id=$2`, key2, c.ids["construction-shovel"]); err != nil {
		t.Fatal(err)
	}
	del := c.expect(c.do(http.MethodDelete, c.conAdmin(c.a1, fmt.Sprintf("/products/%d/image", hammer)), c.admin, nil), http.StatusOK, "delete").JSON(t)
	if del["deleted"] != true || del["product"].(map[string]any)["hasImage"] != false || keyOf(hammer) != "" {
		t.Fatalf("delete: %v", del)
	}
	if _, _, err := c.store.Get(context.Background(), key2); err != nil {
		t.Fatalf("an object still referenced was deleted: %v", err)
	}
	if r := c.do(http.MethodGet, imagePath, player, nil); r.Status != http.StatusNotFound {
		t.Fatalf("after delete: %d", r.Status)
	}
	again := c.expect(c.do(http.MethodDelete, c.conAdmin(c.a1, fmt.Sprintf("/products/%d/image", hammer)), c.admin, nil), http.StatusOK, "delete again").JSON(t)
	if again["deleted"] != false {
		t.Fatalf("deleting nothing: %v", again)
	}
	// Once the last reference goes, so does the object.
	c.expect(c.do(http.MethodDelete, c.conAdmin(c.a1, fmt.Sprintf("/products/%d/image", c.ids["construction-shovel"])), c.admin, nil), http.StatusOK, "delete the last reference")
	if _, _, err := c.store.Get(context.Background(), key2); !errors.Is(err, assetstore.ErrNotFound) {
		t.Fatalf("an unreferenced object stays: %v", err)
	}
	if c.auditRows("shop_department_product_image_set") != 3 || c.auditRows("shop_department_product_image_removed") != 2 {
		t.Fatalf("image audit rows: set %d, removed %d", c.auditRows("shop_department_product_image_set"), c.auditRows("shop_department_product_image_removed"))
	}
	// Images do not touch the order flow: the product is still what it was.
	if p := c.adminProduct("construction-hammer"); p["className"] != "Hammer" || p["pricePoints"].(float64) != 350 || p["stockQuantity"].(float64) != 1 {
		t.Fatalf("an image change altered the product: %v", p)
	}
}

// --- billing pause and reconciliation -----------------------------------------------------------------

func TestConstructionOrderRespectsTheBillingPause(t *testing.T) {
	c := newConWorld(t)
	f := newF5World(t, c.factionWorld)
	buyer := f.player
	c.stock("construction-nails", 10)
	var paused *repository.Subscription
	found := false
	for _, tc := range servicePausedCases(time.Now()) {
		if tc.want {
			paused, found = tc.sub, true
			break
		}
	}
	if !found {
		t.Fatal("no paused state in the servicePaused table")
	}
	// An order placed while the service runs ...
	key := idemKeyFor("paid-up")
	id := purchaseID(c.expect(c.order(buyer, key, 750, conLine{"construction-nails", 1}), http.StatusCreated, "order").JSON(t))
	f.setSub(paused)
	before, balance := c.written(), c.balanceOf(c.a1, buyer)
	// ... is refused as a NEW order while the service is paused, exactly like POST /shop/purchases,
	f.wantBillingRefusal(c.order(buyer, idemKeyFor("paused"), 750, conLine{"construction-nails", 1}), "a new cart order while paused")
	f.wantBillingRefusal(c.do(http.MethodPost, c.con(c.a1, "/orders"), buyer, `{"nonsense":true}`), "a malformed order while paused")
	if c.written() != before || c.balanceOf(c.a1, buyer) != balance || c.stockLeft("construction-nails") != 9 {
		t.Fatalf("a refused order wrote something: %+v", c.written())
	}
	// ... while the repeat of the accepted one is still answered with that order, and reads work.
	again := c.expect(c.order(buyer, key, 750, conLine{"construction-nails", 1}), http.StatusOK, "replay while paused").JSON(t)
	if again["duplicate"] != true || purchaseID(again) != id {
		t.Fatalf("replay while paused: %v", again)
	}
	if r := c.do(http.MethodGet, c.con(c.a1, ""), buyer, nil); r.Status != http.StatusOK {
		t.Fatalf("the catalog while paused: %d %s", r.Status, r.Body)
	}
	f.setSub(&repository.Subscription{Status: repository.SubscriptionActive, ProviderSubscriptionID: "sub_f5"})
	c.orderOK(buyer, 750, conLine{"construction-nails", 1})
	c.allIntegrity(c.a1)
}

func TestConstructionReconciliationBalancesAndDetectsDrift(t *testing.T) {
	c := newConWorld(t)
	buyer, other := c.players[0], c.players[1]
	c.grant(c.a1, c.linkPlayer(c.a1, buyer, "Ledger One"), 20000)
	c.grant(c.a1, c.linkPlayer(c.a1, other, "Ledger Two"), 20000)
	for _, sku := range []string{"construction-nails", "construction-planks", "construction-sheet-metal", "construction-wire", "construction-hammer", "construction-digital-code-lock"} {
		c.stock(sku, 30)
	}
	ordinary := c.product(c.a1, "Ordinary Map", 120, nil)
	o1 := c.orderOK(buyer, 750*4+400*6+600*2+350, conLine{"construction-nails", 4}, conLine{"construction-planks", 6}, conLine{"construction-sheet-metal", 2}, conLine{"construction-wire", 1})
	o2 := c.orderOK(other, 2500+350, conLine{"construction-digital-code-lock", 1}, conLine{"construction-hammer", 1})
	c.buyOK(c.a1, buyer, ordinary, 2)
	o3 := c.orderOK(buyer, 400, conLine{"construction-planks", 1})
	c.expect(c.do(http.MethodPost, c.shopPath(c.a1, fmt.Sprintf("/purchases/%d/refund", o2)), c.admin, map[string]any{"reason": "test"}), http.StatusOK, "refund")
	c.expect(c.do(http.MethodPost, c.shopPath(c.a1, fmt.Sprintf("/purchases/%d/fulfill", o3)), c.admin, nil), http.StatusOK, "fulfil")

	// Every order's total is the sum of its lines and the size of its one ledger debit.
	if n := c.count(`SELECT COUNT(*) FROM shop_purchases sp WHERE sp.installation_id=$1 AND sp.total_points <> (SELECT COALESCE(SUM(line_total_points),0) FROM shop_purchase_items WHERE purchase_id=sp.id)`, c.a1.InstallationID); n != 0 {
		t.Fatalf("%d orders whose total is not the sum of their lines", n)
	}
	if n := c.count(`SELECT COUNT(*) FROM shop_purchases sp WHERE sp.installation_id=$1 AND (SELECT COUNT(*) FROM point_transactions pt WHERE pt.reason_type='SHOP_PURCHASE' AND pt.source_key='purchase:'||sp.id AND pt.amount=-sp.total_points) <> 1`, c.a1.InstallationID); n != 0 {
		t.Fatalf("%d orders without exactly one matching debit", n)
	}
	if c.balanceOf(c.a1, buyer) != 20000-6950-240-400 || c.balanceOf(c.a1, other) != 20000 {
		t.Fatalf("balances: %d / %d", c.balanceOf(c.a1, buyer), c.balanceOf(c.a1, other))
	}
	if c.stockLeft("construction-planks") != 23 || c.stockLeft("construction-digital-code-lock") != 30 || c.stockLeft("construction-hammer") != 30 {
		t.Fatal("stock after orders and a refund")
	}
	c.allIntegrity(c.a1)

	// The existing reconciliation notices a cart order whose ledger debit is gone.
	if _, err := c.a.DB.Pool.Exec(context.Background(), `DELETE FROM point_transactions WHERE reason_type='SHOP_PURCHASE' AND source_key=$1`, fmt.Sprintf("purchase:%d", o1)); err != nil {
		t.Skipf("the ledger is append-only here, so the drift cannot be staged: %v", err)
	}
	if m := c.shopReconcile(c.a1); len(m) == 0 {
		t.Fatal("reconciliation must report a cart order without its debit")
	}
}
