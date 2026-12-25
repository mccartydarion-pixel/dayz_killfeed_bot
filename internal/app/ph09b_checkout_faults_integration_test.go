//go:build integration

package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/shop"
)

// Phase 2, section 6 (PH09): what happens to one order between the buyer's preview and a known
// outcome when something changes or is lost on the way. Over the real routes, the real trader
// backend and a real PostgreSQL; the world is F5's (f5_shop_billing_pause_integration_test.go).
//
// The pass condition these tests hold: one debit and one order for an accepted purchase, nothing at
// all for a denial, and a request that was accepted is never answered as if it had not been.

// setInstallationStatus sets the installation's status and puts the old one back at the end.
func (f *f5World) setInstallationStatus(status string) {
	f.t.Helper()
	ctx := context.Background()
	var old string
	if err := f.a.DB.Pool.QueryRow(ctx, `SELECT status FROM installations WHERE id=$1`, f.a1.InstallationID).Scan(&old); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.a.DB.Pool.Exec(ctx, `UPDATE installations SET status=$2 WHERE id=$1`, f.a1.InstallationID, status); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() {
		_, _ = f.a.DB.Pool.Exec(context.Background(), `UPDATE installations SET status=$2 WHERE id=$1`, f.a1.InstallationID, old)
	})
}

// setTraderOpen opens or closes the Discord trader as its staff would.
func (f *f5World) setTraderOpen(open bool) {
	f.t.Helper()
	if _, _, err := f.a.Traders.SetOpen(context.Background(), f.a1.InstallationID, open, f.a1.OwnerDiscordID, "ph09b"); err != nil {
		f.t.Fatal(err)
	}
}

// orderStatus is the stored status of one order.
func (f *f5World) orderStatus(id int64) string {
	f.t.Helper()
	var s string
	if err := f.a.DB.Pool.QueryRow(context.Background(), `SELECT status FROM shop_purchases WHERE id=$1`, id).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

// The buyer's permission changes between the preview and the confirmation: the account is banned,
// the game link is removed, the product is withdrawn, the trader is closed, a staff member loses
// the admin role before confirming a refund. Each confirmation is refused with its own answer
// (never a billing one), and a refusal takes nothing, orders nothing and announces nothing.
func TestPH09bPermissionChangesBetweenPreviewAndConfirm(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	ctx := context.Background()
	pool := f.a.DB.Pool
	guild := f.guildOf(f.a1)

	preview := func() {
		t.Helper()
		if el := f.eligibility(f.player); !el.CanPurchase {
			t.Fatalf("preview: %+v", el)
		}
		if err := f.takesOrders(); err != nil {
			t.Fatalf("trader confirmation step: %v", err)
		}
	}
	// refused runs both confirmations and requires that neither changed anything.
	refused := func(what string, webStatus int, webCode string, traderWant error) {
		t.Helper()
		before := f.state()
		web := f.buy(f.a1, f.player, f.item, 1, idemKeyFor("ph09b-perm"))
		if web.Status != webStatus || planErrorCode(t, web) != webCode {
			t.Fatalf("%s: website confirmation %d %s, want %d %s", what, web.Status, web.Body, webStatus, webCode)
		}
		if planErrorCode(t, web) == codeBillingRequired {
			t.Fatalf("%s: answered as a billing refusal: %s", what, web.Body)
		}
		if _, err := f.traderBuy(idemKeyFor("ph09b-perm-trader")); !errors.Is(err, traderWant) {
			t.Fatalf("%s: trader confirmation %v, want %v", what, err, traderWant)
		}
		if got := f.state(); got != before {
			t.Fatalf("%s: a refused confirmation changed something:\nbefore %+v\nafter  %+v", what, before, got)
		}
	}

	// The platform bans the account.
	preview()
	if _, err := pool.Exec(ctx, `UPDATE app_users SET banned_at=NOW(), ban_reason='ph09b' WHERE discord_user_id=$1`, f.player); err != nil {
		t.Fatal(err)
	}
	refused("banned account", http.StatusForbidden, codeForbidden, discord.ErrTraderBanned)
	// The preview route refuses a banned account as itself; it is not an eligibility answer.
	if r := f.do(http.MethodGet, f.shopPath(f.a1, "/eligibility"), f.player, nil); r.Status != http.StatusForbidden {
		t.Fatalf("eligibility for a banned account: %d %s", r.Status, r.Body)
	}
	if _, err := pool.Exec(ctx, `UPDATE app_users SET banned_at=NULL, ban_reason=NULL WHERE discord_user_id=$1`, f.player); err != nil {
		t.Fatal(err)
	}

	// The buyer's verified game link is removed.
	preview()
	if _, err := pool.Exec(ctx, `UPDATE player_links SET status='REVOKED' WHERE guild_id=$1 AND player_id=$2`, guild, f.playerID); err != nil {
		// Not every schema version has a REVOKED status: removing the row is the same loss of permission.
		if _, err := pool.Exec(ctx, `DELETE FROM player_links WHERE guild_id=$1 AND player_id=$2`, guild, f.playerID); err != nil {
			t.Fatal(err)
		}
	}
	refused("link removed", http.StatusConflict, codePlayerIdentityRequired, discord.ErrTraderNotLinked)
	if _, err := pool.Exec(ctx, `DELETE FROM player_links WHERE guild_id=$1 AND player_id=$2`, guild, f.playerID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO player_links(guild_id, player_id, discord_user_id, status) VALUES($1,$2,$3,'VERIFIED')`, guild, f.playerID, f.player); err != nil {
		t.Fatal(err)
	}

	// The product is withdrawn from sale.
	preview()
	f.expect(f.do(http.MethodPut, f.shopPath(f.a1, fmt.Sprintf("/products/%d", f.item)), f.admin, map[string]any{"isActive": false}), http.StatusOK, "withdraw the product")
	refused("product withdrawn", http.StatusConflict, codeShopProductDisabled, discord.ErrTraderUnavailable)
	f.expect(f.do(http.MethodPut, f.shopPath(f.a1, fmt.Sprintf("/products/%d", f.item)), f.admin, map[string]any{"isActive": true}), http.StatusOK, "put the product back")

	// Staff close the Discord trader after the buyer saw the confirmation: the trader refuses, and
	// the website shop is a separate counter that the trader's switch does not close (current rule).
	preview()
	f.setTraderOpen(false)
	before := f.state()
	if _, err := f.traderBuy(idemKeyFor("ph09b-closed")); !errors.Is(err, discord.ErrTraderClosed) {
		t.Fatalf("closed trader: %v", err)
	}
	if got := f.state(); got != before {
		t.Fatalf("a closed trader changed something: %+v -> %+v", before, got)
	}
	f.setTraderOpen(true)

	// A staff member previews a refund, loses the admin role, then confirms: refused, no credit.
	order := purchaseID(f.expect(f.buy(f.a1, f.player, f.item, 1, idemKeyFor("ph09b-refund")), http.StatusCreated, "an order to refund").JSON(t))
	f.expect(f.do(http.MethodGet, f.shopPath(f.a1, fmt.Sprintf("/admin/purchases/%d", order)), f.admin, nil), http.StatusOK, "refund preview")
	if _, err := pool.Exec(ctx, `UPDATE organization_members SET role='MEMBER' WHERE organization_id=$1 AND user_id=$2`, f.a1.OrgID, mustAppUserID(t, f.a, f.admin)); err != nil {
		t.Fatal(err)
	}
	before = f.state()
	r := f.do(http.MethodPost, f.shopPath(f.a1, fmt.Sprintf("/purchases/%d/refund", order)), f.admin, map[string]any{"reason": "ph09b"})
	if r.Status != http.StatusForbidden {
		t.Fatalf("refund by a demoted admin: %d %s", r.Status, r.Body)
	}
	if got := f.state(); got != before || f.orderStatus(order) == repository.ShopStatusRefunded {
		t.Fatalf("a refused refund changed something: %+v -> %+v (%s)", before, got, f.orderStatus(order))
	}
	if _, err := pool.Exec(ctx, `UPDATE organization_members SET role='ADMIN' WHERE organization_id=$1 AND user_id=$2`, f.a1.OrgID, mustAppUserID(t, f.a, f.admin)); err != nil {
		t.Fatal(err)
	}
	f.allIntegrity(f.a1)
}

// A stale client: the page shows a price, the owner changes it, the buyer confirms. The request
// carries no price, so the order is charged at the price in force when it is accepted and the
// answer says the amount; a reused key with a different request is refused and buys nothing.
// Current behaviour, pinned so that a change is a decision (SHOP-policy-matrix.md, owner choices).
func TestPH09bStaleClientPriceAndReusedKey(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	opening := f.state()

	// Shown at 100, raised to 150 before the confirmation.
	f.expect(f.do(http.MethodPut, f.shopPath(f.a1, fmt.Sprintf("/products/%d", f.item)), f.admin, map[string]any{"pricePoints": 150}), http.StatusOK, "raise the price")
	key := idemKeyFor("ph09b-stale")
	got := f.expect(f.buy(f.a1, f.player, f.item, 1, key), http.StatusCreated, "confirm after the price changed").JSON(t)
	if total := int64(got["purchase"].(map[string]any)["totalPoints"].(float64)); total != 150 {
		t.Fatalf("charged %d, want the price in force (150)", total)
	}
	if remaining := int64(got["remainingBalance"].(float64)); remaining != opening.Balance-150 {
		t.Fatalf("remaining balance %d, want %d", remaining, opening.Balance-150)
	}
	// The same key with another quantity is a different request: refused, nothing bought.
	before := f.state()
	r := f.buy(f.a1, f.player, f.item, 2, key)
	if r.Status != http.StatusConflict || planErrorCode(t, r) != codeDuplicatePurchase {
		t.Fatalf("reused key, different request: %d %s", r.Status, r.Body)
	}
	if after := f.state(); after != before {
		t.Fatalf("a reused key changed something: %+v -> %+v", before, after)
	}
	// A later price change never touches the accepted order: its replay still says 150.
	f.expect(f.do(http.MethodPut, f.shopPath(f.a1, fmt.Sprintf("/products/%d", f.item)), f.admin, map[string]any{"pricePoints": 999}), http.StatusOK, "raise the price again")
	replay := f.expect(f.buy(f.a1, f.player, f.item, 1, key), http.StatusOK, "replay").JSON(t)
	if replay["duplicate"] != true || int64(replay["purchase"].(map[string]any)["totalPoints"].(float64)) != 150 {
		t.Fatalf("replay: %v", replay)
	}
	closing := f.state()
	if closing.Purchases != opening.Purchases+1 || closing.Balance != opening.Balance-150 || closing.LedgerRows != opening.LedgerRows+1 {
		t.Fatalf("one order at 150: opening %+v closing %+v", opening, closing)
	}
	f.allIntegrity(f.a1)
}

// An order that was accepted and then handed over or refunded: a late retry of its request (a
// client that never saw the answer) gets that same order back in its present state. It is never
// charged again, never delivered again and never refunded again; buying again needs a new key.
func TestPH09bRetryAfterFulfilmentAndRefund(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	opening := f.state()

	key := idemKeyFor("ph09b-done")
	id := purchaseID(f.expect(f.buy(f.a1, f.player, f.item, 1, key), http.StatusCreated, "purchase").JSON(t))
	f.expect(f.do(http.MethodPost, f.shopPath(f.a1, fmt.Sprintf("/purchases/%d/fulfill", id)), f.admin, map[string]any{}), http.StatusOK, "fulfil")
	fulfilled := f.state()
	replay := f.expect(f.buy(f.a1, f.player, f.item, 1, key), http.StatusOK, "retry after fulfilment").JSON(t)
	if replay["duplicate"] != true || purchaseID(replay) != id || replay["purchase"].(map[string]any)["status"] != repository.ShopStatusFulfilled {
		t.Fatalf("retry after fulfilment: %v", replay)
	}
	if got := f.state(); got != fulfilled {
		t.Fatalf("a retry after fulfilment changed something: %+v -> %+v", fulfilled, got)
	}
	// Fulfilling twice is refused and changes nothing.
	if r := f.do(http.MethodPost, f.shopPath(f.a1, fmt.Sprintf("/purchases/%d/fulfill", id)), f.admin, map[string]any{}); r.Status != http.StatusConflict {
		t.Fatalf("second fulfilment: %d %s", r.Status, r.Body)
	}

	f.expect(f.do(http.MethodPost, f.shopPath(f.a1, fmt.Sprintf("/purchases/%d/refund", id)), f.admin, map[string]any{"reason": "ph09b refund"}), http.StatusOK, "refund")
	refunded := f.state()
	if refunded.Balance != opening.Balance {
		t.Fatalf("refund: balance %d, want the opening %d", refunded.Balance, opening.Balance)
	}
	replay = f.expect(f.buy(f.a1, f.player, f.item, 1, key), http.StatusOK, "retry after the refund").JSON(t)
	if replay["duplicate"] != true || purchaseID(replay) != id || replay["purchase"].(map[string]any)["status"] != repository.ShopStatusRefunded {
		t.Fatalf("retry after the refund: %v", replay)
	}
	if int64(replay["remainingBalance"].(float64)) != opening.Balance {
		t.Fatalf("retry after the refund reports balance %v, want %d", replay["remainingBalance"], opening.Balance)
	}
	// The trader's refund of the same order is refused too: one credit per order.
	staff := discord.TraderCaller{PanelCaller: discord.PanelCaller{DiscordGuildID: f.a1.DiscordGuildID, DiscordUserID: f.a1.OwnerDiscordID, RoleIDs: []string{"role-trader"}}, Username: "owner"}
	if _, err := f.trader.TraderRefund(context.Background(), staff, f.a1.InstallationID, id, "again"); !errors.Is(err, discord.ErrTraderOrderDone) {
		t.Fatalf("a second refund through the trader: %v, want %v", err, discord.ErrTraderOrderDone)
	}
	if got := f.state(); got != refunded {
		t.Fatalf("retries after the refund changed something: %+v -> %+v", refunded, got)
	}
	if found := f.purchasesByKey(f.player, key); len(found) != 1 || found[0].(map[string]any)["status"] != repository.ShopStatusRefunded {
		t.Fatalf("lookup by key after the refund: %v", found)
	}

	// Buying again is a new request with a new key: a second order, a second debit.
	f.expect(f.buy(f.a1, f.player, f.item, 1, idemKeyFor("ph09b-again")), http.StatusCreated, "a new order")
	closing := f.state()
	guild := f.guildOf(f.a1)
	debits := f.count(`SELECT COALESCE(-SUM(amount),0) FROM point_transactions WHERE guild_id=$1 AND player_id=$2 AND reason_type=$3`, guild, f.playerID, repository.TxShopPurchase)
	credits := f.count(`SELECT COALESCE(SUM(amount),0) FROM point_transactions WHERE guild_id=$1 AND player_id=$2 AND reason_type=$3`, guild, f.playerID, repository.TxShopRefund)
	if debits != 2*f5Price || credits != f5Price || closing.Purchases != opening.Purchases+2 || closing.Balance != opening.Balance-f5Price {
		t.Fatalf("debits %d credits %d; opening %+v closing %+v", debits, credits, opening, closing)
	}
	f.allIntegrity(f.a1)
}

// A request that the caller gave up on (a timeout, a closed tab) at any moment of its processing
// never leaves half an order, and asking again with the same key ends with exactly one order and
// one debit for it - whether the abandoned attempt had been accepted or not, and whatever the
// caller was told.
//
// What the caller sees right after giving up is NOT yet the truth: the store may still be
// committing the abandoned attempt (the test counts how often an immediate look says "no order"
// and the retry then finds one). The retry waits behind that commit, so it is the retry with the
// same key, or a lookup once the request's own deadline has passed, that settles the order.
func TestPH09bAbandonedRequestIsAllOrNothingAndRetrySettlesIt(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	ctx := context.Background()
	guild := f.guildOf(f.a1)
	scope, err := f.a.EconomyAccounts.Scope(ctx, f.a1.OrgID, f.a1.InstallationID)
	if err != nil {
		t.Fatal(err)
	}
	userID := mustAppUserID(t, f.a, f.player)
	opening := f.state()
	underKey := func(key string) int64 {
		return f.count(`SELECT COUNT(*) FROM shop_purchases WHERE installation_id=$1 AND user_id=$2 AND idempotency_key=$3`, f.a1.InstallationID, userID, key)
	}

	// The moments at which the caller walks away, from "before anything" to "after the answer".
	delays := []time.Duration{0, 200 * time.Microsecond, 500 * time.Microsecond, time.Millisecond, 2 * time.Millisecond,
		3 * time.Millisecond, 5 * time.Millisecond, 8 * time.Millisecond, 12 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond, time.Second}
	abandoned, lostAnswers, lateCommits := 0, 0, 0
	for i, d := range delays {
		key := idemKeyFor(fmt.Sprintf("ph09b-gone-%d", i))
		req := shop.PurchaseRequest{ProductID: f.item, Quantity: 1, IdempotencyKey: key}
		before := f.state()
		attempt, cancel := context.WithTimeout(ctx, d)
		_, gaveUp := f.a.Shop.Purchase(attempt, scope, userID, f.player, req)
		cancel()
		seen := underKey(key) // what a look at this very moment says; the abandoned attempt may still be committing
		if seen > 1 {
			t.Fatalf("delay %s: %d orders under one key", d, seen)
		}

		// The caller asks again with the same key and the same request.
		res, err := f.a.Shop.Purchase(ctx, scope, userID, f.player, req)
		if err != nil {
			t.Fatalf("delay %s: the retry: %v", d, err)
		}
		if gaveUp != nil {
			abandoned++
			if res.Duplicate {
				lostAnswers++ // the caller was told it failed; the order stood
			}
		} else if !res.Duplicate {
			t.Fatalf("delay %s: the first attempt answered success and the retry bought again", d)
		}
		if seen == 0 && res.Duplicate {
			lateCommits++
		}
		if seen == 1 && !res.Duplicate {
			t.Fatalf("delay %s: an order stood under the key and the retry bought another", d)
		}
		// Exactly one whole order for the key, with its one debit, item line and unit of stock.
		settled := f.state()
		want := before
		want.Balance -= f5Price
		want.LedgerRows++
		want.Purchases++
		want.Items++
		want.Stock--
		want.Deliveries, want.Announced = settled.Deliveries, settled.Announced
		if settled != want || underKey(key) != 1 {
			t.Fatalf("delay %s: not exactly one whole order after the retry (%d under the key):\n got %+v\nwant %+v", d, underKey(key), settled, want)
		}
		found := f.purchasesByKey(f.player, key)
		if len(found) != 1 || int64(found[0].(map[string]any)["id"].(float64)) != res.Purchase.ID {
			t.Fatalf("delay %s: the key lookup finds %v, want order %d", d, found, res.Purchase.ID)
		}
	}
	if abandoned == 0 {
		t.Fatal("no attempt was abandoned: the delays no longer exercise a lost request")
	}
	closing := f.state()
	n := int64(len(delays))
	debits := f.count(`SELECT COALESCE(-SUM(amount),0) FROM point_transactions WHERE guild_id=$1 AND player_id=$2 AND reason_type=$3`, guild, f.playerID, repository.TxShopPurchase)
	if closing.Purchases != opening.Purchases+n || debits != n*f5Price || closing.Balance != opening.Balance-n*f5Price {
		t.Fatalf("%d keys: %d orders, %d debited; opening %+v closing %+v", n, closing.Purchases-opening.Purchases, debits, opening, closing)
	}
	t.Logf("%d attempts: %d abandoned by the caller; %d of those had been accepted anyway (answer lost); %d were still committing when the caller first looked",
		len(delays), abandoned, lostAnswers, lateCommits)
	f.allIntegrity(f.a1)
}

// Many requests at once for the same buyer, with only enough points for some of them, half of
// them repeated under the same key: every key ends as one order or as a refusal, the balance never
// goes below zero, and the accepted orders are exactly the debits.
func TestPH09bConcurrentMixedRetriesNeverDoubleChargeOrOverdraw(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	ctx := context.Background()
	guild := f.guildOf(f.a1)
	// Leave the buyer exactly enough for 5 orders.
	bal := f.state().Balance
	f.expect(f.adjust(f.a1, "debit", f.playerID, f.admin, map[string]any{"amount": bal - 5*f5Price, "reason": "ph09b: leave five orders' worth"}), http.StatusOK, "debit")
	opening := f.state()
	if opening.Balance != 5*f5Price {
		t.Fatalf("opening balance %d", opening.Balance)
	}

	const keys, repeats = 9, 4
	type answer struct {
		key    int
		status int
		code   string
		id     int64
	}
	out := make(chan answer, keys*repeats)
	start := make(chan struct{})
	var wg sync.WaitGroup
	names := make([]string, keys)
	for k := 0; k < keys; k++ {
		names[k] = idemKeyFor(fmt.Sprintf("ph09b-mix-%d", k))
		for r := 0; r < repeats; r++ {
			wg.Add(1)
			go func(k int) {
				defer wg.Done()
				<-start
				res := f.buy(f.a1, f.player, f.item, 1, names[k])
				a := answer{key: k, status: res.Status}
				if res.Status == http.StatusCreated || res.Status == http.StatusOK {
					a.id = purchaseID(res.JSON(t))
				} else {
					a.code = planErrorCode(t, res)
				}
				out <- a
			}(k)
		}
	}
	close(start)
	wg.Wait()
	close(out)
	created := map[int]int{}
	orderOf := map[int]int64{}
	for a := range out {
		switch a.status {
		case http.StatusCreated:
			created[a.key]++
			fallthrough
		case http.StatusOK:
			if prev, ok := orderOf[a.key]; ok && prev != a.id {
				t.Fatalf("key %d answered with two orders: %d and %d", a.key, prev, a.id)
			}
			orderOf[a.key] = a.id
		default:
			if a.status != http.StatusConflict || a.code != codeInsufficientFunds {
				t.Fatalf("key %d: unexpected answer %d %s", a.key, a.status, a.code)
			}
		}
	}
	for k, n := range created {
		if n != 1 {
			t.Fatalf("key %d was created %d times", k, n)
		}
	}
	closing := f.state()
	if len(orderOf) != 5 || closing.Purchases != opening.Purchases+5 || closing.Balance != 0 {
		t.Fatalf("%d keys accepted; opening %+v closing %+v", len(orderOf), opening, closing)
	}
	var minBalance int64
	if err := f.a.DB.Pool.QueryRow(ctx, `SELECT COALESCE(MIN(balance_after),0) FROM point_transactions WHERE guild_id=$1 AND player_id=$2`, guild, f.playerID).Scan(&minBalance); err != nil {
		t.Fatal(err)
	}
	if minBalance < 0 {
		t.Fatalf("the balance went to %d", minBalance)
	}
	for k := 0; k < keys; k++ {
		want := 0
		if _, ok := orderOf[k]; ok {
			want = 1
		}
		if found := f.purchasesByKey(f.player, names[k]); len(found) != want {
			t.Fatalf("key %d: lookup finds %d orders, want %d", k, len(found), want)
		}
	}
	f.allIntegrity(f.a1)
}
