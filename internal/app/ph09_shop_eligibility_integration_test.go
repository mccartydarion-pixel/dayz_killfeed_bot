//go:build integration

package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/entitlements"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// PH09 / PH10: the shop's "takes new orders" decision (shopOrderDecision), the route that shows it
// (GET .../shop/eligibility), the Discord trader's gate (TraderTakesOrders), and the two purchase
// paths they describe, over the real routes, the real trader backend and a real PostgreSQL.
// The world is F5's (f5_shop_billing_pause_integration_test.go).

type ph09Eligibility struct {
	CanPurchase bool
	State       string
	Reason      string // "" when the field is null
	Message     string
}

// eligibility reads GET .../shop/eligibility as actor and checks the body's shape: exactly the
// five documented fields, and nothing that describes the subscription.
func (f *f5World) eligibility(actor string) ph09Eligibility {
	f.t.Helper()
	r := f.expect(f.do(http.MethodGet, f.shopPath(f.a1, "/eligibility"), actor, nil), http.StatusOK, "GET eligibility")
	m := r.JSON(f.t)
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if got := strings.Join(keys, ","); got != "canPurchase,checkedAt,message,reason,state" {
		f.t.Fatalf("eligibility fields: %s", got)
	}
	lower := strings.ToLower(string(r.Body))
	for _, word := range []string{"past_due", "trial", "sub_", "stripe", "\"plan\"", "period", "customer", "invoice", "closed pool"} {
		if strings.Contains(lower, word) {
			f.t.Fatalf("eligibility says %q: %s", word, r.Body)
		}
	}
	if _, err := time.Parse(time.RFC3339, m["checkedAt"].(string)); err != nil {
		f.t.Fatalf("checkedAt: %v", m["checkedAt"])
	}
	out := ph09Eligibility{CanPurchase: m["canPurchase"].(bool), State: m["state"].(string)}
	out.Reason, _ = m["reason"].(string)
	out.Message, _ = m["message"].(string)
	if out.CanPurchase != (out.State == shopEligibilityAvailable) || out.CanPurchase != (m["reason"] == nil) || out.CanPurchase != (m["message"] == nil) {
		f.t.Fatalf("eligibility is not consistent with itself: %s", r.Body)
	}
	return out
}

func (f *f5World) takesOrders() error {
	return f.trader.TraderTakesOrders(context.Background(), f.a1.DiscordGuildID, f.a1.InstallationID)
}

// purchasesByKey is the acting user's purchases placed with key (GET .../shop/purchases?idempotencyKey=).
func (f *f5World) purchasesByKey(actor, key string) []any {
	f.t.Helper()
	r := f.expect(f.do(http.MethodGet, f.shopPath(f.a1, "/me/purchases?idempotencyKey="+key), actor, nil), http.StatusOK, "GET purchases by key")
	items, _ := r.JSON(f.t)["items"].([]any)
	return items
}

// Every state of servicePaused's own table: the eligibility route and the trader's gate say what
// the decision says (whose agreement with the two purchase paths is pinned by
// TestPH10ShopDecisionMatchesBothPurchasePaths), and looking changes nothing.
func TestPH09EligibilityAndTraderGateFollowTheDecision(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	for _, tc := range servicePausedCases(time.Now()) {
		t.Run(tc.name, func(t *testing.T) {
			f.setSub(tc.sub)
			before := f.state()
			state, err := f.decision()
			if err != nil {
				t.Fatal(err)
			}
			el := f.eligibility(f.player)
			gate := f.takesOrders()
			if tc.want {
				if state != shopOrdersBilling || el.CanPurchase || el.State != shopEligibilityUnavailable || el.Reason != codeBillingRequired || el.Message != shopBillingPausedMessage {
					t.Fatalf("paused: decision %q, eligibility %+v", state, el)
				}
				if !errors.Is(gate, discord.ErrTraderBilling) {
					t.Fatalf("paused: trader gate %v", gate)
				}
			} else if state != shopOrdersAvailable || !el.CanPurchase || gate != nil {
				t.Fatalf("entitled: decision %q, eligibility %+v, trader gate %v", state, el, gate)
			}
			if got := f.state(); got != before {
				t.Fatalf("looking changed something: %+v -> %+v", before, got)
			}
		})
	}
}

// The other seller-side refusals stay apart from the billing one, on every surface: the plan, a
// suspended installation, an unreadable subscription, and a caller who may not be here at all.
func TestPH09EligibilityKeepsRefusalsDistinct(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	ctx := context.Background()
	pool := f.a.DB.Pool
	products := f.shopPath(f.a1, "/products")
	elig := f.shopPath(f.a1, "/eligibility")

	t.Run("plan", func(t *testing.T) {
		enforcePlanGating(t)
		f.setSub(&repository.Subscription{Status: repository.SubscriptionActive, ProviderSubscriptionID: "sub_ph09", Plan: entitlements.PlanSurvivor})
		el := f.eligibility(f.player)
		if el.CanPurchase || el.State != shopEligibilityUnavailable || el.Reason != codePlanFeatureRequired {
			t.Fatalf("eligibility: %+v", el)
		}
		before := f.state()
		web := f.buy(f.a1, f.player, f.item, 1, idemKeyFor("ph09-plan"))
		if web.Status != http.StatusForbidden || planErrorCode(t, web) != codePlanFeatureRequired {
			t.Fatalf("website purchase: %d %s", web.Status, web.Body)
		}
		_, buyErr := f.traderBuy(idemKeyFor("ph09-plan-trader"))
		if gate := f.takesOrders(); !errors.Is(gate, discord.ErrTraderPlan) || !errors.Is(buyErr, discord.ErrTraderPlan) {
			t.Fatalf("trader gate %v, trader purchase %v", gate, buyErr)
		}
		if got := f.state(); got != before {
			t.Fatalf("a refused purchase changed something: %+v -> %+v", before, got)
		}
		// A plan without the shop that is also unpaid is still the plan's refusal, as on purchase.
		f.setSub(&repository.Subscription{Status: repository.SubscriptionCanceled, ProviderSubscriptionID: "sub_ph09", Plan: entitlements.PlanSurvivor})
		if el := f.eligibility(f.player); el.Reason != codePlanFeatureRequired {
			t.Fatalf("plan and billing together: %+v", el)
		}
		if web := f.buy(f.a1, f.player, f.item, 1, idemKeyFor("ph09-plan2")); planErrorCode(t, web) != codePlanFeatureRequired {
			t.Fatalf("plan and billing together, purchase: %d %s", web.Status, web.Body)
		}
	})
	f.setSub(&repository.Subscription{Status: repository.SubscriptionActive, ProviderSubscriptionID: "sub_ph09"})

	t.Run("suspended installation", func(t *testing.T) {
		var prev string
		if err := pool.QueryRow(ctx, `SELECT status FROM installations WHERE id=$1`, f.a1.InstallationID).Scan(&prev); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE installations SET status='SUSPENDED' WHERE id=$1`, f.a1.InstallationID); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := pool.Exec(ctx, `UPDATE installations SET status=$2 WHERE id=$1`, f.a1.InstallationID, prev); err != nil {
				t.Fatal(err)
			}
		}()
		before := f.state()
		web := f.buy(f.a1, f.player, f.item, 1, idemKeyFor("ph09-susp"))
		_, buyErr := f.traderBuy(idemKeyFor("ph09-susp-trader"))
		if web.Status == http.StatusCreated || buyErr == nil || planErrorCode(t, web) == codeBillingRequired || errors.Is(buyErr, discord.ErrTraderBilling) {
			t.Fatalf("a suspended installation: website %d %s, trader %v", web.Status, web.Body, buyErr)
		}
		if got := f.state(); got != before {
			t.Fatalf("a refused purchase changed something: %+v -> %+v", before, got)
		}
		// The view is only asked when the route itself still answers for a suspended installation.
		r := f.do(http.MethodGet, elig, f.player, nil)
		t.Logf("suspended installation: website purchase %d %s, trader purchase %q, eligibility route %d", web.Status, planErrorCode(t, web), buyErr, r.Status)
		if r.Status == http.StatusOK {
			el := f.eligibility(f.player)
			if el.CanPurchase || el.Reason != string(shopOrdersSuspended) {
				t.Fatalf("eligibility: %+v", el)
			}
			if gate := f.takesOrders(); !errors.Is(gate, buyErr) {
				t.Fatalf("trader gate %v, trader purchase %v", gate, buyErr)
			}
		} else if p := f.do(http.MethodGet, products, f.player, nil); p.Status != r.Status {
			t.Fatalf("eligibility answers %d where the catalogue answers %d", r.Status, p.Status)
		}
	})

	t.Run("unreadable subscription", func(t *testing.T) {
		closed, err := pgxpool.New(ctx, os.Getenv("TEST_DATABASE_URL"))
		if err != nil {
			t.Fatal(err)
		}
		closed.Close()
		f.a.Servers = repository.NewServerRepository(closed)
		defer func() { f.a.Servers = repository.NewServerRepository(pool) }()
		el := f.eligibility(f.player)
		if el.CanPurchase || el.State != shopEligibilityUnknown || el.Reason != shopEligibilityCheckFailed {
			t.Fatalf("eligibility: %+v", el)
		}
		if gate := f.takesOrders(); gate == nil || errors.Is(gate, discord.ErrTraderBilling) {
			t.Fatalf("trader gate: %v", gate)
		}
		before := f.state()
		if web := f.buy(f.a1, f.player, f.item, 1, idemKeyFor("ph09-unread")); web.Status != http.StatusInternalServerError {
			t.Fatalf("website purchase: %d %s", web.Status, web.Body)
		}
		if got := f.state(); got != before {
			t.Fatalf("an unreadable subscription changed something: %+v -> %+v", before, got)
		}
	})

	t.Run("no permission", func(t *testing.T) {
		// Whoever the catalogue turns away, the eligibility route turns away the same way: it is
		// not a way to learn another organization's billing state.
		outsider := f.b1.OwnerDiscordID
		for _, actor := range []string{"", outsider, "000000000000000001"} {
			p := f.do(http.MethodGet, products, actor, nil)
			e := f.do(http.MethodGet, elig, actor, nil)
			if actor != f.player && (e.Status == http.StatusOK) != (p.Status == http.StatusOK) {
				t.Fatalf("actor %q: eligibility %d, catalogue %d", actor, e.Status, p.Status)
			}
			if p.Status != http.StatusOK && (e.Status != p.Status || planErrorCode(t, e) != planErrorCode(t, p)) {
				t.Fatalf("actor %q: eligibility %d %s, catalogue %d %s", actor, e.Status, e.Body, p.Status, p.Body)
			}
		}
		if r := f.do(http.MethodGet, elig, "", nil); r.Status == http.StatusOK {
			t.Fatalf("no acting user was answered: %s", r.Body)
		}
		req, _ := http.NewRequest(http.MethodGet, f.base+elig, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("no bearer token: %d", resp.StatusCode)
		}
	})
}

// The subscription changes between the view, the confirmation and the submit: the view never
// decides, the submit does, a refused submit takes nothing, and after restoration the same order
// key goes through once.
func TestPH09SubscriptionChangesBetweenViewAndSubmit(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	lapsed := &repository.Subscription{Status: repository.SubscriptionCanceled, ProviderSubscriptionID: "sub_ph09"}
	active := &repository.Subscription{Status: repository.SubscriptionActive, ProviderSubscriptionID: "sub_ph09"}
	key := idemKeyFor("ph09-view")

	if el := f.eligibility(f.player); !el.CanPurchase { // view
		t.Fatalf("view: %+v", el)
	}
	if err := f.takesOrders(); err != nil { // the trader's confirmation step
		t.Fatalf("confirm: %v", err)
	}
	f.setSub(lapsed)
	before := f.state()
	f.wantBillingRefusal(f.buy(f.a1, f.player, f.item, 1, key), "submit after the lapse")
	if _, err := f.traderBuy(idemKeyFor("ph09-view-trader")); !errors.Is(err, discord.ErrTraderBilling) {
		t.Fatalf("trader submit after the lapse: %v", err)
	}
	if got := f.state(); got != before {
		t.Fatalf("a refused submit changed something: %+v -> %+v", before, got)
	}
	if n := len(f.purchasesByKey(f.player, key)); n != 0 {
		t.Fatalf("a refused submit left %d orders under its key", n)
	}
	if el := f.eligibility(f.player); el.CanPurchase || el.Reason != codeBillingRequired {
		t.Fatalf("view after the lapse: %+v", el)
	}

	f.setSub(active) // restoration
	if el := f.eligibility(f.player); !el.CanPurchase {
		t.Fatalf("view after restoration: %+v", el)
	}
	f.expect(f.buy(f.a1, f.player, f.item, 1, key), http.StatusCreated, "submit after restoration, same key")
	r := f.expect(f.buy(f.a1, f.player, f.item, 1, key), http.StatusOK, "the same submit again")
	if r.JSON(t)["duplicate"] != true {
		t.Fatalf("replay: %s", r.Body)
	}
	want := before
	want.Balance -= f5Price
	want.LedgerRows++
	want.Purchases++
	want.Items++
	want.Stock--
	got := f.state()
	want.Deliveries, want.Announced = got.Deliveries, got.Announced
	if got != want {
		t.Fatalf("one order:\n got %+v\nwant %+v", got, want)
	}
	f.allIntegrity(f.a1)
}

// The answer to a purchase request is lost after the bot accepted it. The client asks for the
// order by its idempotency key instead of guessing: it finds the one order, for the buyer only,
// also while new orders are refused, and a key that bought nothing finds nothing.
func TestPH09LostAnswerIsReconciledByIdempotencyKey(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	other := f.players[1]
	f.linkPlayer(f.a1, other, "Other Olga")
	key := idemKeyFor("ph09-lost")

	if n := len(f.purchasesByKey(f.player, key)); n != 0 {
		t.Fatalf("before the request: %d orders", n)
	}
	before := f.state()
	accepted := f.expect(f.buy(f.a1, f.player, f.item, 1, key), http.StatusCreated, "purchase whose answer is lost")
	id := purchaseID(accepted.JSON(t)) // the client never saw this

	found := f.purchasesByKey(f.player, key)
	if len(found) != 1 || int64(found[0].(map[string]any)["id"].(float64)) != id {
		t.Fatalf("lookup by key: %v, want order %d", found, id)
	}
	if n := len(f.purchasesByKey(other, key)); n != 0 {
		t.Fatalf("another player found %d orders under the buyer's key", n)
	}
	if n := len(f.purchasesByKey(f.player, idemKeyFor("ph09-never"))); n != 0 {
		t.Fatalf("a key that bought nothing found %d orders", n)
	}
	if r := f.do(http.MethodGet, f.shopPath(f.a1, "/me/purchases?idempotencyKey=bad%20key"), f.player, nil); r.Status != http.StatusBadRequest {
		t.Fatalf("a malformed key: %d %s", r.Status, r.Body)
	}
	// Without the parameter the list is what it was.
	all := f.expect(f.do(http.MethodGet, f.shopPath(f.a1, "/me/purchases"), f.player, nil), http.StatusOK, "list").JSON(t)["items"].([]any)
	if len(all) != 1 {
		t.Fatalf("plain list: %d", len(all))
	}

	// The subscription lapses before the client retries: a client that POSTs again instead of
	// looking is answered with its order (Phase 2; it used to be refused as a new request), a new
	// request is refused, and the lookup still tells the client its order exists.
	f.setSub(&repository.Subscription{Status: repository.SubscriptionCanceled, ProviderSubscriptionID: "sub_ph09"})
	f.replayWeb("retry after the lapse", key, id)
	f.wantBillingRefusal(f.buy(f.a1, f.player, f.item, 1, idemKeyFor("ph09-lost-new")), "a new order after the lapse")
	if found := f.purchasesByKey(f.player, key); len(found) != 1 {
		t.Fatalf("lookup by key after the lapse: %v", found)
	}
	want := before
	want.Balance -= f5Price
	want.LedgerRows++
	want.Purchases++
	want.Items++
	want.Stock--
	got := f.state()
	want.Deliveries, want.Announced = got.Deliveries, got.Announced
	if got != want {
		t.Fatalf("exactly one order:\n got %+v\nwant %+v", got, want)
	}
	f.allIntegrity(f.a1)
}

// Identical requests at the same moment are one order and one debit, and the buyer's ledger adds
// up: opening + credits - debits = closing.
func TestPH09ConcurrentIdenticalRequestsAndLedger(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	guild := f.guildOf(f.a1)
	opening := f.state()
	lastRow := f.count(`SELECT COALESCE(MAX(id),0) FROM point_transactions WHERE guild_id=$1`, guild)

	const n = 12
	key := idemKeyFor("ph09-same")
	results := make([]*apiResult, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i] = f.buy(f.a1, f.player, f.item, 1, key)
		}(i)
	}
	close(start)
	wg.Wait()
	created, replayed := 0, 0
	ids := map[int64]bool{}
	for i, r := range results {
		switch r.Status {
		case http.StatusCreated:
			created++
		case http.StatusOK:
			replayed++
		default:
			t.Fatalf("request %d: %d %s", i, r.Status, r.Body)
		}
		ids[purchaseID(r.JSON(t))] = true
	}
	if created != 1 || replayed != n-1 || len(ids) != 1 {
		t.Fatalf("%d created, %d replayed, %d distinct orders", created, replayed, len(ids))
	}
	if found := f.purchasesByKey(f.player, key); len(found) != 1 {
		t.Fatalf("orders under the key: %d", len(found))
	}

	// The same through the trader, with its own key.
	tkey := idemKeyFor("ph09-same-trader")
	receipts := make([]discord.TraderReceipt, n)
	errs := make([]error, n)
	start = make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			receipts[i], errs[i] = f.traderBuy(tkey)
		}(i)
	}
	close(start)
	wg.Wait()
	first, orders := 0, map[int64]bool{}
	for i := range receipts {
		if errs[i] != nil {
			t.Fatalf("trader request %d: %v", i, errs[i])
		}
		if !receipts[i].Duplicate {
			first++
		}
		orders[receipts[i].OrderID] = true
	}
	if first != 1 || len(orders) != 1 {
		t.Fatalf("trader: %d first answers, %d distinct orders", first, len(orders))
	}

	// A refund, so the sum has a credit in it.
	refund := f.do(http.MethodPost, f.shopPath(f.a1, fmt.Sprintf("/purchases/%d/refund", purchaseID(results[0].JSON(t)))), f.admin, map[string]any{"reason": "ph09 reconciliation"})
	f.expect(refund, http.StatusOK, "refund")

	closing := f.state()
	credits := f.count(`SELECT COALESCE(SUM(amount),0) FROM point_transactions WHERE guild_id=$1 AND player_id=$2 AND id>$3 AND amount>0`, guild, f.playerID, lastRow)
	debits := f.count(`SELECT COALESCE(-SUM(amount),0) FROM point_transactions WHERE guild_id=$1 AND player_id=$2 AND id>$3 AND amount<0`, guild, f.playerID, lastRow)
	if credits != f5Price || debits != 2*f5Price {
		t.Fatalf("credits %d, debits %d; want %d and %d", credits, debits, f5Price, 2*f5Price)
	}
	if opening.Balance+credits-debits != closing.Balance {
		t.Fatalf("opening %d + credits %d - debits %d != closing %d", opening.Balance, credits, debits, closing.Balance)
	}
	if rows := closing.LedgerRows - opening.LedgerRows; rows != 3 {
		t.Fatalf("%d new ledger rows, want 3 (two purchases, one refund)", rows)
	}
	var account int64
	if err := f.a.DB.Pool.QueryRow(context.Background(), `SELECT balance FROM point_accounts WHERE guild_id=$1 AND player_id=$2`, guild, f.playerID).Scan(&account); err == nil && account != closing.Balance {
		t.Fatalf("the account says %d, its ledger %d", account, closing.Balance)
	}
	f.allIntegrity(f.a1)
}
