//go:build integration

package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/entitlements"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/shop"
	"github.com/yourname/dayz-killfeed/internal/shop/deliveryworker"
	nd "github.com/yourname/dayz-killfeed/internal/shop/nitradodelivery"
)

// F5: a shop purchase is refused while the organization's service is paused for billing - the
// rule that stops its server worker (servicePaused / App.serverBillingPaused), and nothing else.
// Over the real routes, the real trader backend and a real PostgreSQL.

// f5World is a faction world whose organization A owns its game server (as website onboarding
// leaves it), with an open Discord trader, a linked buyer with points and a product in finite stock.
type f5World struct {
	*factionWorld
	trader   *traderBackend
	buyer    discord.TraderCaller
	player   string
	playerID int64
	serverID int64
	item     int64
	rec      *ecoRecorder
}

const (
	f5Price = 100
	f5Stock = 1000
)

func newF5World(t *testing.T, w *factionWorld) *f5World {
	t.Helper()
	ctx := context.Background()
	pool := w.a.DB.Pool
	w.a.Servers = repository.NewServerRepository(pool)
	w.a.ServerPanels = repository.NewServerPanelRepository(pool)
	w.a.Traders = repository.NewTraderRepository(pool)
	w.a.AdminAudit = repository.NewAuditRepository(pool)
	f := &f5World{factionWorld: w, trader: newTraderBackend(w.a), player: w.players[0], rec: &ecoRecorder{}}
	_, f.serverID = w.gameContext(w.a1)
	f.claimServer(true)
	f.setSub(&repository.Subscription{Status: repository.SubscriptionActive, ProviderSubscriptionID: "sub_f5"})

	guild := w.a1.DiscordGuildID
	if _, err := f.trader.TraderSaveHub(ctx, discord.PanelCaller{DiscordGuildID: guild, DiscordUserID: w.a1.OwnerDiscordID},
		discord.TraderHub{InstallationID: w.a1.InstallationID, CategoryID: "cat", VoiceChannelID: "voice", TraderChannelID: "trader", DealsChannelID: "deals",
			PanelChannelID: "panel", OrdersChannelID: "orders", TraderRoleID: "role-trader"}); err != nil {
		t.Fatalf("trader setup: %v", err)
	}
	f.buyer = discord.TraderCaller{PanelCaller: discord.PanelCaller{DiscordGuildID: guild, DiscordUserID: f.player}, Username: "f5-buyer"}
	f.playerID = w.linkPlayer(w.a1, f.player, "Lapsed Larry")
	f.item = w.product(w.a1, "F5 Canteen", f5Price, map[string]any{"stockMode": "FINITE", "stockQuantity": f5Stock})
	w.grant(w.a1, f.playerID, 100000)
	w.a.EconomyService.SetNotifier(f.rec)
	return f
}

// claimServer makes organization A the owner of its game server, or leaves the server unclaimed.
func (f *f5World) claimServer(claimed bool) {
	f.t.Helper()
	var org any
	if claimed {
		org = f.a1.OrgID
	}
	if _, err := f.a.DB.Pool.Exec(context.Background(), `UPDATE game_servers SET organization_id=$1 WHERE id=$2`, org, f.serverID); err != nil {
		f.t.Fatal(err)
	}
}

// setSub replaces organization A's subscription row with sub (nil: no row at all).
func (f *f5World) setSub(sub *repository.Subscription) {
	f.t.Helper()
	ctx := context.Background()
	pool := f.a.DB.Pool
	if _, err := pool.Exec(ctx, `DELETE FROM subscriptions WHERE organization_id=$1`, f.a1.OrgID); err != nil {
		f.t.Fatal(err)
	}
	if sub == nil {
		return
	}
	plan := sub.Plan
	if plan == "" {
		plan = "CHAMPION"
	}
	updated := sub.UpdatedAt
	if updated.IsZero() {
		updated = time.Now()
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO subscriptions(organization_id, plan, status, provider_subscription_id, trial_ends_at, current_period_start, cancel_at_period_end, owner_grant_until, past_due_since, updated_at)
VALUES($1,$2,$3,NULLIF($4,''),$5,$6,$7,$8,$9,$10)`, f.a1.OrgID, plan, sub.Status, sub.ProviderSubscriptionID, sub.TrialEndsAt, sub.CurrentPeriodStart,
		sub.CancelAtPeriodEnd, sub.OwnerGrantUntil, sub.PastDueSince, updated); err != nil {
		f.t.Fatal(err)
	}
}

// f5State is everything a purchase writes or announces.
type f5State struct {
	Balance, LedgerRows, Purchases, Items, Deliveries, Stock int64
	Announced                                                int
}

func (f *f5World) state() f5State {
	f.t.Helper()
	guild := f.guildOf(f.a1)
	inst := f.a1.InstallationID
	f.rec.mu.Lock()
	announced := len(f.rec.events)
	f.rec.mu.Unlock()
	return f5State{
		Balance:    f.count(`SELECT COALESCE((SELECT balance_after FROM point_transactions WHERE guild_id=$1 AND player_id=$2 ORDER BY id DESC LIMIT 1),0)`, guild, f.playerID),
		LedgerRows: f.count(`SELECT COUNT(*) FROM point_transactions WHERE guild_id=$1`, guild),
		Purchases:  f.count(`SELECT COUNT(*) FROM shop_purchases WHERE installation_id=$1`, inst),
		Items:      f.count(`SELECT COUNT(*) FROM shop_purchase_items i JOIN shop_purchases p ON p.id=i.purchase_id WHERE p.installation_id=$1`, inst),
		Deliveries: f.count(`SELECT COUNT(*) FROM shop_deliveries WHERE installation_id=$1`, inst),
		Stock:      f.count(`SELECT stock_quantity FROM shop_products WHERE id=$1`, f.item),
		Announced:  announced,
	}
}

func (f *f5World) traderBuy(key string) (discord.TraderReceipt, error) {
	return f.trader.TraderBuy(context.Background(), f.buyer, f.a1.InstallationID, discord.TraderBuy{ProductID: f.item, Quantity: 1, Key: key})
}

// wantBillingRefusal asserts the website's refusal contract: 402 BILLING_REQUIRED and the message.
func (f *f5World) wantBillingRefusal(r *apiResult, what string) {
	f.t.Helper()
	if r.Status != http.StatusPaymentRequired || planErrorCode(f.t, r) != codeBillingRequired {
		f.t.Fatalf("%s: want 402 %s, got %d %s", what, codeBillingRequired, r.Status, r.Body)
	}
	e, _ := r.JSON(f.t)["error"].(map[string]any)
	if e["message"] != shopBillingPausedMessage {
		f.t.Fatalf("%s: message %q", what, e["message"])
	}
}

// Every state of servicePaused's own table: the shop refuses exactly the paused ones, on the
// website and in the Discord trader, and a refusal writes and announces nothing.
func TestF5ShopSpendFollowsServicePaused(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	ctx := context.Background()
	if entitlements.Enforced() {
		t.Fatal("plan gating must be off here: the billing refusal does not depend on it")
	}
	cases := servicePausedCases(time.Now())
	if len(cases) < 12 {
		t.Fatalf("servicePaused table has %d cases", len(cases))
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f.setSub(tc.sub)
			stored, err := f.a.SaaSSubscriptions.GetForOrganization(ctx, f.a1.OrgID)
			if err != nil {
				t.Fatal(err)
			}
			if got := servicePaused(f.a1.OrgID, stored, time.Now()); got != tc.want {
				t.Fatalf("the stored row is not the table's state: servicePaused = %v, want %v (%+v)", got, tc.want, stored)
			}
			before := f.state()
			web := f.buy(f.a1, f.player, f.item, 1, idemKeyFor("f5-web"))
			afterWeb := f.state()
			receipt, traderErr := f.traderBuy(idemKeyFor("f5-trader"))
			after := f.state()

			if tc.want {
				f.wantBillingRefusal(web, "website purchase")
				if !errors.Is(traderErr, discord.ErrTraderBilling) || receipt.OrderID != 0 {
					t.Fatalf("trader purchase: %+v %v", receipt, traderErr)
				}
				if afterWeb != before || after != before {
					t.Fatalf("a refused purchase changed something:\nbefore %+v\n web   %+v\n both  %+v", before, afterWeb, after)
				}
				return
			}
			if web.Status != http.StatusCreated {
				t.Fatalf("website purchase: want 201, got %d %s", web.Status, web.Body)
			}
			if traderErr != nil || receipt.OrderID == 0 || receipt.Total != f5Price {
				t.Fatalf("trader purchase: %+v %v", receipt, traderErr)
			}
			want := before
			want.Balance -= 2 * f5Price
			want.LedgerRows += 2
			want.Purchases += 2
			want.Items += 2
			want.Stock -= 2
			want.Deliveries = after.Deliveries // a pickup order's delivery record is the shop's own business
			want.Announced++                   // the website order; the trader's is quiet
			if after != want {
				t.Fatalf("an entitled purchase:\n got %+v\nwant %+v", after, want)
			}
		})
	}
	f.allIntegrity(f.a1)
}

// A lapse refuses new orders only: browsing, balances, earning, the buyer's own orders, and staff
// fulfilling or refunding an order that was already accepted all work as before. A repeat of a
// request whose order was already accepted is that order (Phase 2, PH09: it used to be refused
// with "nothing was bought and no points were taken", which was untrue of it); a new request is
// refused, and neither touches the original.
func TestF5ShopLapseLeavesBrowsingEarningAndAcceptedOrders(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	ctx := context.Background()
	inst := f.a1.InstallationID

	key := idemKeyFor("f5-kept")
	first := purchaseID(f.expect(f.buy(f.a1, f.player, f.item, 1, key), http.StatusCreated, "purchase while active").JSON(t))
	second := purchaseID(f.buyOK(f.a1, f.player, f.item, 1))
	traderKey := idemKeyFor("f5-trader-kept")
	third, err := f.traderBuy(traderKey)
	if err != nil {
		t.Fatal(err)
	}
	paid := f.state()

	f.setSub(&repository.Subscription{Status: repository.SubscriptionCanceled, ProviderSubscriptionID: "sub_f5"})

	// A repeat of a committed purchase is answered with that purchase and buys nothing; a new
	// request is refused. The original order and the balance stay exactly as they were.
	f.replayWeb("repeat of a committed purchase", key, first)
	if r, err := f.traderBuy(traderKey); err != nil || !r.Duplicate || r.OrderID != third.OrderID {
		t.Fatalf("trader repeat of a committed purchase: %+v %v", r, err)
	}
	f.wantBillingRefusal(f.buy(f.a1, f.player, f.item, 1, idemKeyFor("f5-new")), "a new purchase after the lapse")
	if r, err := f.traderBuy(idemKeyFor("f5-trader-new")); !errors.Is(err, discord.ErrTraderBilling) || r.OrderID != 0 {
		t.Fatalf("a new trader purchase after the lapse: %+v %v", r, err)
	}
	if got := f.state(); got != paid {
		t.Fatalf("a repeat or a refused request changed something:\n got %+v\nwant %+v", got, paid)
	}

	// Browsing and the buyer's own pages: no GET answers a billing refusal.
	for _, path := range []string{
		f.shopPath(f.a1, "/categories"), f.shopPath(f.a1, "/products"), f.shopPath(f.a1, fmt.Sprintf("/products/%d", f.item)),
		f.shopPath(f.a1, "/me/purchases"), f.shopPath(f.a1, fmt.Sprintf("/me/purchases/%d", first)), f.eco(f.a1, "/me"),
	} {
		f.expect(f.do(http.MethodGet, path, f.player, nil), http.StatusOK, "GET "+path+" while paused")
	}
	for _, path := range []string{f.shopPath(f.a1, "/admin/products"), f.shopPath(f.a1, "/admin/purchases"), f.shopPath(f.a1, "/admin/categories")} {
		f.expect(f.do(http.MethodGet, path, f.admin, nil), http.StatusOK, "GET "+path+" while paused")
	}
	if f.balanceOf(f.a1, f.player) != paid.Balance {
		t.Fatalf("balance while paused: %d, want %d", f.balanceOf(f.a1, f.player), paid.Balance)
	}
	guild := f.a1.DiscordGuildID
	if cat, err := f.trader.TraderCatalog(ctx, guild, inst); err != nil || cat.OrdersWaiting != 3 {
		t.Fatalf("trader catalog while paused: %+v %v", cat, err)
	}
	if ps, err := f.trader.TraderProducts(ctx, guild, inst, 0); err != nil || len(ps) != 1 {
		t.Fatalf("trader products while paused: %+v %v", ps, err)
	}
	if p, err := f.trader.TraderProduct(ctx, guild, inst, f.item); err != nil || p.ID != f.item {
		t.Fatalf("trader product while paused: %+v %v", p, err)
	}
	if wallet, err := f.trader.TraderWallet(ctx, f.buyer, inst); err != nil || wallet.Balance != paid.Balance {
		t.Fatalf("trader wallet while paused: %+v %v", wallet, err)
	}
	if orders, err := f.trader.TraderOrders(ctx, f.buyer, inst); err != nil || len(orders) != 3 {
		t.Fatalf("trader orders while paused: %+v %v", orders, err)
	}

	// Earning is untouched: a credit lands while paused.
	f.grant(f.a1, f.playerID, 250)
	if got := f.balanceOf(f.a1, f.player); got != paid.Balance+250 {
		t.Fatalf("balance after earning while paused: %d, want %d", got, paid.Balance+250)
	}

	// Accepted orders: staff fulfil one and refund another after the lapse.
	fulfilled := f.expect(f.do(http.MethodPost, f.shopPath(f.a1, fmt.Sprintf("/purchases/%d/fulfill", first)), f.admin, map[string]any{}), http.StatusOK, "fulfil after the lapse").JSON(t)
	if s := fulfilled["purchase"].(map[string]any)["status"]; s != "FULFILLED" {
		t.Fatalf("fulfilled order status: %v", s)
	}
	refunded := f.expect(f.do(http.MethodPost, f.shopPath(f.a1, fmt.Sprintf("/purchases/%d/refund", second)), f.admin, map[string]any{"reason": "lapsed"}), http.StatusOK, "refund after the lapse").JSON(t)
	if s := refunded["purchase"].(map[string]any)["status"]; s != "REFUNDED" {
		t.Fatalf("refunded order status: %v", s)
	}
	if got := f.balanceOf(f.a1, f.player); got != paid.Balance+250+f5Price {
		t.Fatalf("balance after the refund: %d, want %d", got, paid.Balance+250+f5Price)
	}
	f.expect(f.do(http.MethodPost, f.shopPath(f.a1, fmt.Sprintf("/purchases/%d/fulfill", third.OrderID)), f.admin, map[string]any{}), http.StatusOK, "fulfil the trader order after the lapse")

	// Paying again takes orders again.
	f.setSub(&repository.Subscription{Status: repository.SubscriptionActive, ProviderSubscriptionID: "sub_f5"})
	f.buyOK(f.a1, f.player, f.item, 1)
	if _, err := f.traderBuy(idemKeyFor("f5-trader-back")); err != nil {
		t.Fatalf("trader purchase after paying again: %v", err)
	}
	f.allIntegrity(f.a1)
}

// The refusal is servicePaused's and nothing else's: a platform owner's organization and a server
// no organization has claimed are never refused, and the plan gate neither causes nor hides it.
func TestF5ShopBillingRefusalScope(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	f.setSub(nil) // no subscription row: paused for a customer organization that owns its server

	f.wantBillingRefusal(f.buy(f.a1, f.player, f.item, 1, idemKeyFor("f5-claimed")), "claimed server, no subscription")

	// A server no organization has claimed is never paused (serverBillingPaused).
	f.claimServer(false)
	if paused, err := f.a.serverBillingPaused(context.Background(), f.serverID); err != nil || paused {
		t.Fatalf("an unclaimed server: paused=%v err=%v", paused, err)
	}
	f.buyOK(f.a1, f.player, f.item, 1)
	if _, err := f.traderBuy(idemKeyFor("f5-unclaimed")); err != nil {
		t.Fatalf("trader purchase on an unclaimed server: %v", err)
	}
	f.claimServer(true)
	f.wantBillingRefusal(f.buy(f.a1, f.player, f.item, 1, idemKeyFor("f5-reclaimed")), "claimed again")

	// A platform owner's own organization is never paused.
	owned := f.a1.OrgID
	entitlements.SetOwnerOrganizations(func(id int64) bool { return id == owned })
	t.Cleanup(func() { entitlements.SetOwnerOrganizations(nil) })
	if servicePaused(owned, nil, time.Now()) {
		t.Fatal("servicePaused paused a platform owner's organization")
	}
	f.buyOK(f.a1, f.player, f.item, 1)
	if _, err := f.traderBuy(idemKeyFor("f5-owner")); err != nil {
		t.Fatalf("trader purchase in a platform owner's organization: %v", err)
	}
	entitlements.SetOwnerOrganizations(nil)
	f.wantBillingRefusal(f.buy(f.a1, f.player, f.item, 1, idemKeyFor("f5-customer")), "a customer organization again")

	// Plan gating ON: a Champion plan that has lapsed is refused for billing, on the purchase only.
	enforcePlanGating(t)
	f.setSub(&repository.Subscription{Plan: "CHAMPION", Status: repository.SubscriptionCanceled, ProviderSubscriptionID: "sub_f5"})
	f.wantBillingRefusal(f.buy(f.a1, f.player, f.item, 1, idemKeyFor("f5-gated")), "gating on, Champion, canceled")
	f.expect(f.do(http.MethodGet, f.shopPath(f.a1, "/categories"), f.player, nil), http.StatusOK, "GET categories, gating on, Champion, canceled")
	if _, err := f.traderBuy(idemKeyFor("f5-gated-trader")); !errors.Is(err, discord.ErrTraderBilling) {
		t.Fatalf("trader, gating on, Champion, canceled: %v", err)
	}
	// A plan without the shop answers the plan gate first, as before, paid up or lapsed.
	for _, status := range []string{repository.SubscriptionActive, repository.SubscriptionCanceled} {
		f.setSub(&repository.Subscription{Plan: entitlements.PlanSurvivor, Status: status, ProviderSubscriptionID: "sub_f5"})
		for what, r := range map[string]*apiResult{
			"purchase":   f.buy(f.a1, f.player, f.item, 1, idemKeyFor("f5-survivor")),
			"categories": f.do(http.MethodGet, f.shopPath(f.a1, "/categories"), f.player, nil),
		} {
			if r.Status != http.StatusForbidden || planErrorCode(t, r) != codePlanFeatureRequired {
				t.Fatalf("Survivor %s %s: want 403 %s, got %d %s", status, what, codePlanFeatureRequired, r.Status, r.Body)
			}
		}
		if _, err := f.traderBuy(idemKeyFor("f5-survivor-trader")); !errors.Is(err, discord.ErrTraderPlan) {
			t.Fatalf("trader, Survivor %s: %v", status, err)
		}
	}
}

// A billing state that cannot be read refuses the purchase (fail closed): nothing is deducted.
func TestF5ShopBillingLookupErrorFailsClosed(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	closed, err := pgxpool.New(context.Background(), os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	before := f.state()
	f.a.Servers = repository.NewServerRepository(closed) // every billing lookup now fails

	r := f.buy(f.a1, f.player, f.item, 1, idemKeyFor("f5-err"))
	if r.Status != http.StatusInternalServerError || planErrorCode(t, r) != codeInternalError {
		t.Fatalf("website purchase with an unreadable billing state: want 500 %s, got %d %s", codeInternalError, r.Status, r.Body)
	}
	if strings.Contains(string(r.Body), "closed pool") {
		t.Fatalf("the refusal leaked the lookup error: %s", r.Body)
	}
	receipt, traderErr := f.traderBuy(idemKeyFor("f5-err-trader"))
	if traderErr == nil || errors.Is(traderErr, discord.ErrTraderBilling) || receipt.OrderID != 0 {
		t.Fatalf("trader purchase with an unreadable billing state: %+v %v", receipt, traderErr)
	}
	if got := f.state(); got != before {
		t.Fatalf("an unreadable billing state changed something:\n got %+v\nwant %+v", got, before)
	}
	// Browsing does not read the billing state.
	f.expect(f.do(http.MethodGet, f.shopPath(f.a1, "/products"), f.player, nil), http.StatusOK, "GET products with an unreadable billing state")

	f.a.Servers = repository.NewServerRepository(f.a.DB.Pool)
	f.buyOK(f.a1, f.player, f.item, 1)
}

// An order accepted before the lapse is still delivered by the worker, and its buyer can still
// confirm it, after the subscription lapses (the delivery worker and the confirmation carry no
// billing check). Only the game server is simulated, as in TestShopDeliveryWorkerEndToEnd.
func TestF5AcceptedAutomaticOrderIsDeliveredAndConfirmedAfterLapse(t *testing.T) {
	w := newAutoWorld(t)
	ctx := context.Background()
	pool := w.a.DB.Pool
	w.a.shopConfirmationRepo = repository.NewShopConfirmationRepository(pool)
	w.a.ShopConfirmations = shop.NewConfirmations(w.a.shopConfirmationRepo, w.a.EconomyAccounts)
	f := newF5World(t, w)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	fx := w.a1
	guild, server := w.gameContext(fx)
	player, pid := f.player, f.playerID
	w.expect(w.setMap(fx, "chernarusplus"), http.StatusOK, "set map")
	item := w.product(fx, "F5 Bandage", 5, map[string]any{"deliveryPolicy": "MANUAL_COORDINATE"})
	w.expect(w.setProductAuto(fx, item, map[string]any{"autoDelivery": true, "className": "BandageDressing"}), http.StatusOK, "auto on")
	w.openWorkerLock(fx, "enabled")
	w.expect(w.do(http.MethodPut, w.shopPath(fx, "/admin/auto-delivery"), w.admin, map[string]any{"enabled": true}), http.StatusOK, "enable")
	exec(`UPDATE installations SET status='READY' WHERE id=$1`, fx.InstallationID)
	exec(`UPDATE game_servers SET provider_service_id=$2 WHERE id=$1`, server, fmt.Sprint(900000000+server))
	exec(`INSERT INTO live_sync_server_clock(server_id, guild_id, utc_offset_minutes, learned_from) VALUES($1,$2,-240,'test') ON CONFLICT (server_id) DO NOTHING`, server, guild)

	start := time.Now().UTC().Truncate(time.Second)
	srv := &simulatedServer{content: nd.SpawnerFile{Objects: []nd.SpawnerObject{}}.Render(), config: strings.Repeat("c", 64),
		mission: "dayzps_missions/dayzOffline.chernarusplus", boots: []string{bootNamed(start.Add(-40 * time.Minute))}}
	attempts := repository.NewShopAttemptRepository(pool)
	worker := deliveryworker.New(deliveryworker.Config{Name: "f5"}, attempts, w.a.ShopAuto, repository.NewShopRepository(pool), w.a.shopConfirmationRepo)
	clock := start
	worker.SetClock(func() time.Time { return clock })
	pass := func() deliveryworker.Report {
		t.Helper()
		claimed, err := w.a.ShopAuto.ClaimInstallations(ctx, time.Now(), "worker:f5", 4*time.Minute, []int64{fx.InstallationID})
		if err != nil || len(claimed) != 1 {
			t.Fatalf("claim: %v %+v", err, claimed)
		}
		rep, err := worker.Pass(ctx, claimed[0], srv)
		if err != nil {
			t.Fatalf("pass: %v", err)
		}
		if err := w.a.ShopAuto.ReleaseLease(ctx, fx.InstallationID, "worker:f5"); err != nil {
			t.Fatal(err)
		}
		return rep
	}
	purchaseStatus := func(id int64) string {
		t.Helper()
		return w.getJSON(w.shopPath(fx, fmt.Sprintf("/me/purchases/%d", id)), player)["purchase"].(map[string]any)["status"].(string)
	}

	// Accepted while the subscription is active.
	w.logPosition(fx, pid, 7000.5, 9000.5, 210.4, 853, 2*time.Minute)
	bought := w.expect(w.buyAt(fx, player, item, 2, idemKeyFor("f5-auto"), map[string]any{"x": 7000.5, "z": 9000.5}), http.StatusCreated, "purchase while active").JSON(t)
	purchase := purchaseID(bought)
	attemptID := fmt.Sprintf("champion:d%d:a1", int64(deliveryOf(t, bought["purchase"].(map[string]any))["id"].(float64)))

	// The subscription lapses before anything is delivered.
	f.setSub(&repository.Subscription{Status: repository.SubscriptionCanceled, ProviderSubscriptionID: "sub_f5"})
	if paused, err := w.a.serverBillingPaused(ctx, server); err != nil || !paused {
		t.Fatalf("the lapse did not pause the server: paused=%v err=%v", paused, err)
	}
	f.wantBillingRefusal(w.buyAt(fx, player, item, 1, idemKeyFor("f5-auto-late"), map[string]any{"x": 7000.5, "z": 9000.5}), "a new automatic order after the lapse")

	if rep := pass(); len(rep.Staged) != 1 || rep.Staged[0] != attemptID || srv.writes != 1 {
		t.Fatalf("stage pass after the lapse: %+v", rep)
	}
	restart := start.Add(10 * time.Minute)
	srv.boots = append(srv.boots, bootNamed(restart))
	clock = start.Add(19 * time.Minute)
	if rep := pass(); len(rep.Unstaged) != 1 || srv.writes != 2 {
		t.Fatalf("unstage pass after the lapse: %+v", rep)
	}
	exec(`INSERT INTO live_sync_records(server_id, guild_id, event_id, family, source_file, source_offset, category, status, delivery, source_utc, detected_at, payload, parser)
VALUES($1,$2,$3,'RPT','DayZServer_x64.RPT',$4,'CENTRAL_ECONOMY','PARSED','LIVE',$5,$5,'{}'::jsonb,'test')`, server, guild, idemKeyFor("rec"), buySeq.Add(1), restart.Add(time.Minute))
	if rep := pass(); len(rep.Delivered) != 1 {
		t.Fatalf("deliver pass after the lapse: %+v", rep)
	}
	c := w.getJSON(w.shopPath(fx, fmt.Sprintf("/me/purchases/%d/confirmation", purchase)), player)["confirmation"].(map[string]any)
	if c["state"] != "AWAITING_BUYER" || c["canConfirmReceived"] != true {
		t.Fatalf("confirmation after the lapse: %v", c)
	}
	w.expect(w.do(http.MethodPost, w.shopPath(fx, fmt.Sprintf("/me/purchases/%d/confirm-received", purchase)), player, map[string]any{}), http.StatusOK, "confirm received after the lapse")
	if rep := pass(); len(rep.Fulfilled) != 1 || purchaseStatus(purchase) != "FULFILLED" {
		t.Fatalf("fulfil pass after the lapse: %+v purchase=%s", rep, purchaseStatus(purchase))
	}
	w.allIntegrity(fx)
}
