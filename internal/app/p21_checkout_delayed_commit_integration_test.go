//go:build integration

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Phase 2.1, section 6: an order whose answer was lost while its transaction was still running.
//
// The barrier is a real PostgreSQL row lock on the product, held by the test. A purchase is one
// transaction that starts by locking its product (repository.ShopRepository.purchaseOnce), so a
// purchase sent while the barrier is held is a real request, in a real transaction, that has not
// committed: exactly the "in flight" the buyer's page cannot see. Nothing here sleeps to create an
// interleaving; each step waits until PostgreSQL itself reports the requests as waiting on the lock.
//
// What these tests hold: one order and one debit for an accepted intent however often its key is
// sent while the first transaction is in flight; nothing at all for a denial; and what a look by the
// key says while the transaction is in flight ("no order") is not the outcome.

// p21Barrier holds the product's row lock until release is called.
type p21Barrier struct {
	f    *f5World
	conn *pgx.Conn
	tx   pgx.Tx
	done bool
}

func (f *f5World) holdProduct() *p21Barrier {
	f.t.Helper()
	ctx := context.Background()
	conn, err := pgx.ConnectConfig(ctx, f.a.DB.Pool.Config().ConnConfig.Copy())
	if err != nil {
		f.t.Fatal(err)
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	var id int64
	if err := tx.QueryRow(ctx, `SELECT id FROM shop_products WHERE id=$1 FOR UPDATE`, f.item).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	b := &p21Barrier{f: f, conn: conn, tx: tx}
	f.t.Cleanup(b.release)
	return b
}

func (b *p21Barrier) release() {
	if b.done {
		return
	}
	b.done = true
	_ = b.tx.Rollback(context.Background())
	_ = b.conn.Close(context.Background())
}

// waiting is how many sessions PostgreSQL reports as blocked on a lock. The barrier's product row
// is the only lock held across a step of these tests, and a purchase takes it first, so these are
// the purchase transactions in flight. While the barrier stands it asks on the barrier's own connection,
// so it still answers when the waiting purchases hold every connection of the bot's pool.
func (b *p21Barrier) waiting() int64 {
	const q = `SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid()
AND state='active' AND wait_event_type='Lock' AND query LIKE '%FOR UPDATE OF p%'`
	if b.done {
		return b.f.count(q)
	}
	// Inside one transaction PostgreSQL answers pg_stat_activity from the copy it made at the first
	// look; the copy is dropped before each look so the count is the present one.
	if _, err := b.tx.Exec(context.Background(), `SELECT pg_stat_clear_snapshot()`); err != nil {
		b.f.t.Fatal(err)
	}
	var n int64
	if err := b.tx.QueryRow(context.Background(), q).Scan(&n); err != nil {
		b.f.t.Fatal(err)
	}
	return n
}

// waitFor returns once exactly n purchases are in flight behind the barrier.
func (b *p21Barrier) waitFor(n int64) {
	b.f.t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if b.waiting() == n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	b.f.t.Fatalf("%d purchases in flight behind the barrier, want %d\nwhat the database's sessions are doing:\n%s", b.waiting(), n, b.sessions())
}

// sessions lists what every other session of this database is doing (state, what it waits on, the
// start of its statement), for the message of a barrier that did not fill.
func (b *p21Barrier) sessions() string {
	if b.done {
		return "(barrier released)"
	}
	if _, err := b.tx.Exec(context.Background(), `SELECT pg_stat_clear_snapshot()`); err != nil {
		return err.Error()
	}
	rows, err := b.tx.Query(context.Background(), `SELECT COUNT(*), state, COALESCE(wait_event_type,'-'), COALESCE(wait_event,'-'), LEFT(regexp_replace(query, '\s+', ' ', 'g'), 90)
FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() GROUP BY 2,3,4,5 ORDER BY 1 DESC`)
	if err != nil {
		return err.Error()
	}
	defer rows.Close()
	out := ""
	for rows.Next() {
		var n int64
		var state, wtype, wevent, query string
		if err := rows.Scan(&n, &state, &wtype, &wevent, &query); err != nil {
			return err.Error()
		}
		out += fmt.Sprintf("  %2d x %s, waiting on %s/%s: %s\n", n, state, wtype, wevent, query)
	}
	return out
}

// p21Answer is what one purchase request was answered, or that its caller gave up.
type p21Answer struct {
	res *apiResult
	err error
}

// send posts one purchase without waiting for its answer (the caller may never see it). ctx is the
// caller's own patience: cancelling it closes the connection, as a closed tab does.
func (f *f5World) send(ctx context.Context, key string, qty int) <-chan p21Answer {
	out := make(chan p21Answer, 1)
	raw, _ := json.Marshal(map[string]any{"productId": f.item, "quantity": qty, "idempotencyKey": key})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.base+f.shopPath(f.a1, "/purchases"), bytes.NewReader(raw))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer test-secret")
	req.Header.Set(actingUserHeader, f.player)
	req.Header.Set("Content-Type", "application/json")
	go func() {
		resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
		if err != nil {
			out <- p21Answer{err: err}
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		out <- p21Answer{res: &apiResult{Status: resp.StatusCode, Body: body}}
	}()
	return out
}

func (f *f5World) answer(ch <-chan p21Answer, what string) *apiResult {
	f.t.Helper()
	select {
	case a := <-ch:
		if a.err != nil {
			f.t.Fatalf("%s: %v", what, a.err)
		}
		return a.res
	case <-time.After(20 * time.Second):
		f.t.Fatalf("%s: no answer", what)
		return nil
	}
}

// p21Ledger is the buyer's account as the ledger has it.
type p21Ledger struct{ Balance, Credits, Debits, Rows, ShopDebits, ShopDebitRows int64 }

func (f *f5World) ledger() p21Ledger {
	f.t.Helper()
	guild := f.guildOf(f.a1)
	return p21Ledger{
		Balance:       f.count(`SELECT COALESCE((SELECT balance FROM player_points WHERE guild_id=$1 AND player_id=$2),0)`, guild, f.playerID),
		Credits:       f.count(`SELECT COALESCE(SUM(amount) FILTER (WHERE amount>0),0) FROM point_transactions WHERE guild_id=$1 AND player_id=$2`, guild, f.playerID),
		Debits:        f.count(`SELECT COALESCE(-SUM(amount) FILTER (WHERE amount<0),0) FROM point_transactions WHERE guild_id=$1 AND player_id=$2`, guild, f.playerID),
		Rows:          f.count(`SELECT COUNT(*) FROM point_transactions WHERE guild_id=$1 AND player_id=$2`, guild, f.playerID),
		ShopDebits:    f.count(`SELECT COALESCE(-SUM(amount),0) FROM point_transactions WHERE guild_id=$1 AND player_id=$2 AND reason_type=$3`, guild, f.playerID, repository.TxShopPurchase),
		ShopDebitRows: f.count(`SELECT COUNT(*) FROM point_transactions WHERE guild_id=$1 AND player_id=$2 AND reason_type=$3`, guild, f.playerID, repository.TxShopPurchase),
	}
}

// reconcile requires opening balance + credits - debits = closing balance over the test, the stated
// number of shop debits and orders, and one debit row per order; it logs the figures (the ledger
// proof kept in the evidence folder is this output).
func (f *f5World) reconcile(what string, opening p21Ledger, openingState f5State, wantOrders int64) {
	f.t.Helper()
	closing, state := f.ledger(), f.state()
	credits, debits := closing.Credits-opening.Credits, closing.Debits-opening.Debits
	orders := state.Purchases - openingState.Purchases
	shopRows := closing.ShopDebitRows - opening.ShopDebitRows
	shopDebits := closing.ShopDebits - opening.ShopDebits
	f.t.Logf("LEDGER %s: opening %d + credits %d - debits %d = %d; closing %d; orders %d; shop debit rows %d (%d points); stock %d -> %d",
		what, opening.Balance, credits, debits, opening.Balance+credits-debits, closing.Balance, orders, shopRows, shopDebits, openingState.Stock, state.Stock)
	if opening.Balance+credits-debits != closing.Balance {
		f.t.Fatalf("%s: opening %d + credits %d - debits %d != closing %d", what, opening.Balance, credits, debits, closing.Balance)
	}
	if orders != wantOrders || shopRows != wantOrders || shopDebits != wantOrders*f5Price || state.Items-openingState.Items != wantOrders || openingState.Stock-state.Stock != wantOrders {
		f.t.Fatalf("%s: want %d orders, each with one debit of %d, one item line and one unit of stock: orders %d, debit rows %d (%d points), item lines %d, stock taken %d",
			what, wantOrders, f5Price, orders, shopRows, shopDebits, state.Items-openingState.Items, openingState.Stock-state.Stock)
	}
	// No order has two debits, and no debit is without its order.
	if n := f.count(`SELECT COUNT(*) FROM (SELECT source_id FROM point_transactions WHERE guild_id=$1 AND reason_type=$2 GROUP BY source_id HAVING COUNT(*)<>1) x`, f.guildOf(f.a1), repository.TxShopPurchase); n != 0 {
		f.t.Fatalf("%s: %d orders have more than one debit", what, n)
	}
	f.allIntegrity(f.a1)
}

func (f *f5World) underKey(key string) int64 {
	f.t.Helper()
	return f.count(`SELECT COUNT(*) FROM shop_purchases WHERE installation_id=$1 AND idempotency_key=$2`, f.a1.InstallationID, key)
}

// The case of the brief. Order K is sent and its answer is lost while its transaction is in flight.
// The first look by the key says "no order". The page is refreshed and the same order is sent again
// (and once more from a second tab) while the first transaction is still in flight. The barrier is
// released. One order, one debit; every sender is answered with that same order.
func TestP21DelayedCommitRetryWhileInFlightIsOneOrderOneDebit(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	ctx := context.Background()
	opening, openingState := f.ledger(), f.state()
	key := idemKeyFor("p21-late")

	barrier := f.holdProduct()
	first := f.send(ctx, key, 1)
	barrier.waitFor(1)
	// The answer is lost: the buyer's side stops waiting and looks the order up by its key.
	if found := f.purchasesByKey(f.player, key); len(found) != 0 {
		t.Fatalf("a look while the transaction is in flight finds %v", found)
	}
	if got := f.state(); got != openingState {
		t.Fatalf("an order in flight is already visible: %+v -> %+v", openingState, got)
	}
	// Refresh, remount, second tab: the same request under the same key, twice, while K is in flight.
	retry := f.send(ctx, key, 1)
	tab := f.send(ctx, key, 1)
	barrier.waitFor(3)
	if found := f.purchasesByKey(f.player, key); len(found) != 0 || f.underKey(key) != 0 {
		t.Fatalf("still in flight, but a look finds %v", found)
	}
	barrier.release()

	created, replayed := 0, 0
	var order int64
	for what, ch := range map[string]<-chan p21Answer{"the first request": first, "the retry": retry, "the second tab": tab} {
		r := f.answer(ch, what)
		switch r.Status {
		case http.StatusCreated:
			created++
		case http.StatusOK:
			replayed++
			if r.JSON(t)["duplicate"] != true {
				t.Fatalf("%s: 200 without duplicate: %s", what, r.Body)
			}
		default:
			t.Fatalf("%s: %d %s", what, r.Status, r.Body)
		}
		if id := purchaseID(r.JSON(t)); order != 0 && id != order {
			t.Fatalf("%s was answered with order %d, another with %d", what, id, order)
		} else {
			order = id
		}
	}
	if created != 1 || replayed != 2 {
		t.Fatalf("%d created, %d replayed; want 1 and 2", created, replayed)
	}
	// The final receipt: the lookup and one more repeat both say that one order.
	found := f.purchasesByKey(f.player, key)
	if len(found) != 1 || int64(found[0].(map[string]any)["id"].(float64)) != order || f.underKey(key) != 1 {
		t.Fatalf("the key finds %v, want order %d", found, order)
	}
	again := f.expect(f.buy(f.a1, f.player, f.item, 1, key), http.StatusOK, "a repeat after the commit").JSON(t)
	if again["duplicate"] != true || purchaseID(again) != order || int64(again["remainingBalance"].(float64)) != opening.Balance-f5Price {
		t.Fatalf("a repeat after the commit: %v", again)
	}
	if want := openingState.Announced + 1; f.state().Announced != want {
		t.Fatalf("announced %d times, want %d", f.state().Announced-openingState.Announced, 1)
	}
	f.reconcile("retry while in flight", opening, openingState, 1)
}

// Why the buyer's page must keep the key: the server cannot tell a retry under a NEW key from a
// deliberate second purchase. The page of the audited revision forgot the key after the empty look
// (a remounted panel made a new one), and this is what that sequence does on the server: two
// orders, two debits. It is the server's correct answer to two keys, pinned here; the fix is on the
// website, which must send the same key (the test above).
func TestP21DelayedCommitNewKeyAfterEmptyLookupIsASecondOrder(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	ctx := context.Background()
	opening, openingState := f.ledger(), f.state()
	key, fresh := idemKeyFor("p21-forgot"), idemKeyFor("p21-forgot-new")

	barrier := f.holdProduct()
	first := f.send(ctx, key, 1)
	barrier.waitFor(1)
	if found := f.purchasesByKey(f.player, key); len(found) != 0 {
		t.Fatalf("a look while in flight finds %v", found)
	}
	second := f.send(ctx, fresh, 1)
	barrier.waitFor(2)
	barrier.release()
	a := f.expect(f.answer(first, "the first request"), http.StatusCreated, "the first request").JSON(t)
	b := f.expect(f.answer(second, "the new key"), http.StatusCreated, "the new key").JSON(t)
	if purchaseID(a) == purchaseID(b) {
		t.Fatalf("two keys were answered with one order %d", purchaseID(a))
	}
	f.reconcile("a new key after the empty look", opening, openingState, 2)
}

// A repeat that changes the request (another quantity) under the key of an order in flight is
// refused once that order stands, and buys nothing more.
func TestP21DelayedCommitAlteredPayloadUnderTheSameKey(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	ctx := context.Background()
	opening, openingState := f.ledger(), f.state()
	key := idemKeyFor("p21-altered")

	barrier := f.holdProduct()
	first := f.send(ctx, key, 1)
	barrier.waitFor(1)
	altered := f.send(ctx, key, 2)
	barrier.waitFor(2)
	barrier.release()
	order := purchaseID(f.expect(f.answer(first, "the first request"), http.StatusCreated, "the first request").JSON(t))
	r := f.answer(altered, "the altered repeat")
	if r.Status != http.StatusConflict || planErrorCode(t, r) != codeDuplicatePurchase {
		t.Fatalf("the altered repeat: %d %s", r.Status, r.Body)
	}
	if found := f.purchasesByKey(f.player, key); len(found) != 1 || int64(found[0].(map[string]any)["id"].(float64)) != order {
		t.Fatalf("the key finds %v, want order %d", found, order)
	}
	f.reconcile("altered payload under the same key", opening, openingState, 1)
}

// The shop closes (the subscription lapses) while order K is in flight. A repeat of K sent then is
// refused as a new order would be - and K commits afterwards. So a refusal of a REPEAT is not proof
// that the first attempt failed: only the order itself, found by its key, settles it. Once it
// stands, the repeat is answered with it even though the shop is closed. One order, one debit.
func TestP21DelayedCommitShopClosesWhileInFlight(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	ctx := context.Background()
	opening, openingState := f.ledger(), f.state()
	key := idemKeyFor("p21-closing")

	barrier := f.holdProduct()
	first := f.send(ctx, key, 1)
	barrier.waitFor(1)
	f.setSub(&repository.Subscription{Status: repository.SubscriptionCanceled, ProviderSubscriptionID: "sub_f5"})
	f.wantBillingRefusal(f.buy(f.a1, f.player, f.item, 1, key), "a repeat while K is in flight and the shop has closed")
	if found := f.purchasesByKey(f.player, key); len(found) != 0 {
		t.Fatalf("a look while in flight finds %v", found)
	}
	barrier.release()
	order := purchaseID(f.expect(f.answer(first, "the first request"), http.StatusCreated, "the first request").JSON(t))
	if found := f.purchasesByKey(f.player, key); len(found) != 1 || int64(found[0].(map[string]any)["id"].(float64)) != order {
		t.Fatalf("the key finds %v, want order %d", found, order)
	}
	// The same repeat now: the order, not a refusal, and nothing more is charged.
	replay := f.expect(f.buy(f.a1, f.player, f.item, 1, key), http.StatusOK, "the repeat once K stands").JSON(t)
	if replay["duplicate"] != true || purchaseID(replay) != order {
		t.Fatalf("the repeat once K stands: %v", replay)
	}
	// A new order is still refused while the shop is closed.
	f.wantBillingRefusal(f.buy(f.a1, f.player, f.item, 1, idemKeyFor("p21-closing-new")), "a new order while closed")
	f.reconcile("shop closes while in flight", opening, openingState, 1)
}

// A denial has no effects, in flight or not: the buyer's points are taken away by an admin while K
// and its repeat wait, so both are refused for insufficient funds and nothing is written. The key
// is not used up by a denial: the same request under the same key buys once the buyer can pay.
func TestP21DelayedCommitDenialHasNoEffectsAndTheKeyStaysUsable(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	ctx := context.Background()
	key := idemKeyFor("p21-denied")
	balance := f.state().Balance

	barrier := f.holdProduct()
	first := f.send(ctx, key, 1)
	barrier.waitFor(1)
	retry := f.send(ctx, key, 1)
	barrier.waitFor(2)
	f.expect(f.adjust(f.a1, "debit", f.playerID, f.admin, map[string]any{"amount": balance - f5Price/2, "reason": "p21: less than one order's worth"}), http.StatusOK, "debit")
	opening, openingState := f.ledger(), f.state()
	barrier.release()
	for what, ch := range map[string]<-chan p21Answer{"the first request": first, "the retry": retry} {
		if r := f.answer(ch, what); r.Status != http.StatusConflict || planErrorCode(t, r) != codeInsufficientFunds {
			t.Fatalf("%s: %d %s", what, r.Status, r.Body)
		}
	}
	if found := f.purchasesByKey(f.player, key); len(found) != 0 || f.underKey(key) != 0 {
		t.Fatalf("a denied order left %v under its key", found)
	}
	if got := f.state(); got != openingState {
		t.Fatalf("a denial changed something: %+v -> %+v", openingState, got)
	}
	f.reconcile("denied in flight", opening, openingState, 0)

	f.grant(f.a1, f.playerID, f5Price)
	opening, openingState = f.ledger(), f.state()
	order := purchaseID(f.expect(f.buy(f.a1, f.player, f.item, 1, key), http.StatusCreated, "the same key once the buyer can pay").JSON(t))
	if found := f.purchasesByKey(f.player, key); len(found) != 1 || int64(found[0].(map[string]any)["id"].(float64)) != order {
		t.Fatalf("the key finds %v, want order %d", found, order)
	}
	f.reconcile("the same key after a denial", opening, openingState, 1)
}

// An abandoned session: the buyer's side closes the connection while K is in flight. The server
// stops that transaction (nothing is written), a repeat under the key then buys the order once, and
// a buyer who never comes back is left with nothing bought and nothing taken.
func TestP21DelayedCommitAbandonedConnectionWhileInFlight(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	ctx := context.Background()
	opening, openingState := f.ledger(), f.state()
	key, never := idemKeyFor("p21-gone"), idemKeyFor("p21-never-back")

	barrier := f.holdProduct()
	gone, hangUp := context.WithCancel(ctx)
	first := f.send(gone, key, 1)
	walked, walkAway := context.WithCancel(ctx)
	second := f.send(walked, never, 1)
	barrier.waitFor(2)
	hangUp()
	walkAway()
	for what, ch := range map[string]<-chan p21Answer{"the abandoned request": first, "the request of a buyer who never returns": second} {
		if a := <-ch; a.err == nil {
			t.Fatalf("%s was answered %d although its caller hung up", what, a.res.Status)
		}
	}
	// The server notices the closed connections and stops both transactions.
	barrier.waitFor(0)
	retry := f.send(ctx, key, 1)
	barrier.waitFor(1)
	barrier.release()
	order := purchaseID(f.expect(f.answer(retry, "the repeat"), http.StatusCreated, "the repeat").JSON(t))
	if found := f.purchasesByKey(f.player, key); len(found) != 1 || int64(found[0].(map[string]any)["id"].(float64)) != order {
		t.Fatalf("the key finds %v, want order %d", found, order)
	}
	if found := f.purchasesByKey(f.player, never); len(found) != 0 || f.underKey(never) != 0 {
		t.Fatalf("an abandoned request that was never repeated left %v", found)
	}
	f.reconcile("abandoned connection", opening, openingState, 1)
}

// After settlement the same item can be bought again on purpose: a new key is a new order with its
// own debit, and the settled order's key still answers with the settled order only.
func TestP21DeliberateRepeatPurchaseAfterSettlement(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	opening, openingState := f.ledger(), f.state()
	key := idemKeyFor("p21-settled")
	first := purchaseID(f.expect(f.buy(f.a1, f.player, f.item, 1, key), http.StatusCreated, "the first order").JSON(t))
	second := purchaseID(f.expect(f.buy(f.a1, f.player, f.item, 1, idemKeyFor("p21-on-purpose")), http.StatusCreated, "the same item again, on purpose").JSON(t))
	if first == second {
		t.Fatal("a deliberate second purchase was answered with the first order")
	}
	if replay := f.expect(f.buy(f.a1, f.player, f.item, 1, key), http.StatusOK, "the settled key").JSON(t); purchaseID(replay) != first || replay["duplicate"] != true {
		t.Fatalf("the settled key: %v", replay)
	}
	// Another buyer cannot read or reuse this buyer's key: it is scoped to the buyer.
	other := f.players[1]
	f.linkPlayer(f.a1, other, "P21 Other")
	if r := f.do(http.MethodGet, f.shopPath(f.a1, "/me/purchases?idempotencyKey="+key), other, nil); r.Status != http.StatusOK || len(r.JSON(t)["items"].([]any)) != 0 {
		t.Fatalf("another buyer's look by this key: %d %s", r.Status, r.Body)
	}
	if r := f.buy(f.a1, other, f.item, 1, key); r.Status == http.StatusOK || r.Status == http.StatusCreated {
		t.Fatalf("another buyer was answered under this buyer's key: %d %s", r.Status, fmt.Sprint(string(r.Body)))
	}
	f.reconcile("deliberate repeat purchase", opening, openingState, 2)
}
