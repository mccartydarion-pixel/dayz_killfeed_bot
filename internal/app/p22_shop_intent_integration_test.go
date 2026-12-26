//go:build integration

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Phase 2.2, SPEC 1: the buyer's open order is one purchase intent kept by the bot. These run the
// real routes, the real purchase transaction and a real PostgreSQL; nothing leaves the process
// (no Discord, no game server: the F5 world's fakes).

// p22Intent is one purchase-intent answer.
type p22Intent struct {
	Status     int
	Code       string
	Outcome    string
	Generation int64
	ID         int64
	State      string
	Key        string
	Quantity   int
	Sent       bool
	PurchaseID int64
	Present    bool
}

func (f *f5World) p22Parse(r *apiResult) p22Intent {
	f.t.Helper()
	out := p22Intent{Status: r.Status}
	if r.Status >= 400 {
		out.Code = planErrorCode(f.t, r)
		return out
	}
	m := r.JSON(f.t)
	if c, _ := m["contract"].(float64); c != 1 {
		f.t.Fatalf("purchase intent answer without contract 1: %s", r.Body)
	}
	out.Outcome, _ = m["outcome"].(string)
	g, _ := m["generation"].(float64)
	out.Generation = int64(g)
	i, ok := m["intent"].(map[string]any)
	if !ok {
		return out
	}
	out.Present = true
	out.ID = int64(i["id"].(float64))
	out.State, _ = i["state"].(string)
	out.Key, _ = i["idempotencyKey"].(string)
	out.Quantity = int(i["quantity"].(float64))
	out.Sent, _ = i["sendStarted"].(bool)
	if p, ok := i["purchase"].(map[string]any); ok {
		out.PurchaseID = int64(p["id"].(float64))
	}
	return out
}

func (f *f5World) p22Open(actor string, qty int, confirmed int64) p22Intent {
	f.t.Helper()
	return f.p22Parse(f.do(http.MethodPost, f.shopPath(f.a1, "/purchase-intents"), actor, map[string]any{"productId": f.item, "quantity": qty, "confirmedGeneration": confirmed}))
}

func (f *f5World) p22View(actor string) p22Intent {
	f.t.Helper()
	return f.p22Parse(f.do(http.MethodGet, f.shopPath(f.a1, fmt.Sprintf("/purchase-intents?productId=%d", f.item)), actor, nil))
}

func (f *f5World) p22Get(actor string, id int64) p22Intent {
	f.t.Helper()
	return f.p22Parse(f.do(http.MethodGet, f.shopPath(f.a1, fmt.Sprintf("/purchase-intents/%d", id)), actor, nil))
}

func (f *f5World) p22Cancel(actor string, id int64, key string) p22Intent {
	f.t.Helper()
	return f.p22Parse(f.do(http.MethodPost, f.shopPath(f.a1, fmt.Sprintf("/purchase-intents/%d/cancel", id)), actor, map[string]any{"idempotencyKey": key}))
}

// p22Send sends the intent's purchase: its key, its id and the given quantity.
func (f *f5World) p22Send(actor string, i p22Intent, qty int) *apiResult {
	f.t.Helper()
	return f.do(http.MethodPost, f.shopPath(f.a1, "/purchases"), actor, map[string]any{"productId": f.item, "quantity": qty, "idempotencyKey": i.Key, "intentId": i.ID})
}

func (f *f5World) p22Intents() int64 {
	f.t.Helper()
	return f.count(`SELECT COUNT(*) FROM shop_purchase_intents WHERE installation_id=$1`, f.a1.InstallationID)
}

func (f *f5World) p22WantNoEffect(what string, opening p21Ledger, openingState f5State) {
	f.t.Helper()
	closing, state := f.ledger(), f.state()
	if closing != opening || state.Purchases != openingState.Purchases || state.Stock != openingState.Stock || state.Deliveries != openingState.Deliveries || state.Items != openingState.Items || state.LedgerRows != openingState.LedgerRows || state.Announced != openingState.Announced {
		f.t.Fatalf("%s had an economic effect: ledger %+v -> %+v, state %+v -> %+v", what, opening, closing, openingState, state)
	}
}

// Twenty confirmations of one order arrive together, then twenty sends of it: one intent, one key,
// one order, one debit, one unit of stock, one delivery owed.
func TestP22ConcurrentConfirmationsAreOneIntentAndOneOrder(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	opening, openingState := f.ledger(), f.state()
	const n = 20
	answers := make([]p22Intent, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			answers[i] = f.p22Open(f.player, 1, 0)
		}(i)
	}
	close(start)
	wg.Wait()
	created, resumed := 0, 0
	for i, a := range answers {
		if a.Status >= 400 || !a.Present {
			t.Fatalf("confirmation %d: %+v", i, a)
		}
		switch a.Outcome {
		case repository.ShopIntentCreated:
			created++
		case repository.ShopIntentResumed:
			resumed++
		default:
			t.Fatalf("confirmation %d: outcome %q", i, a.Outcome)
		}
		if a.ID != answers[0].ID || a.Key != answers[0].Key || a.Generation != 1 {
			t.Fatalf("confirmation %d got another intent: %+v vs %+v", i, a, answers[0])
		}
	}
	if created != 1 || resumed != n-1 || f.p22Intents() != 1 {
		t.Fatalf("want 1 created and %d resumed and 1 row: created %d, resumed %d, rows %d", n-1, created, resumed, f.p22Intents())
	}
	f.p22WantNoEffect("confirming", opening, openingState)

	results := make([]*apiResult, n)
	start = make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i] = f.p22Send(f.player, answers[i], 1)
		}(i)
	}
	close(start)
	wg.Wait()
	fresh, replays := 0, 0
	var order int64
	for i, r := range results {
		switch r.Status {
		case http.StatusCreated:
			fresh++
		case http.StatusOK:
			replays++
		default:
			t.Fatalf("send %d: %d %s", i, r.Status, r.Body)
		}
		id := purchaseID(r.JSON(t))
		if order == 0 {
			order = id
		}
		if id != order {
			t.Fatalf("send %d was answered with order %d, another with %d", i, id, order)
		}
	}
	if fresh != 1 || replays != n-1 {
		t.Fatalf("want one new order and %d replays of it: %d new, %d replays", n-1, fresh, replays)
	}
	f.reconcile("20 confirmations and 20 sends of one order", opening, openingState, 1)
	if d := f.state().Deliveries - openingState.Deliveries; d > 1 {
		t.Fatalf("%d deliveries owed for one order", d)
	}
	got := f.p22Get(f.player, answers[0].ID)
	if got.State != repository.ShopIntentSettled || got.PurchaseID != order {
		t.Fatalf("intent after its order: %+v, order %d", got, order)
	}
	if v := f.p22View(f.player); v.Present || v.Generation != 1 {
		t.Fatalf("view after settlement: %+v", v)
	}
	t.Logf("P22 one order: confirmations %d (created %d, resumed %d), sends %d (new %d, replays %d), intent rows 1, keys 1, order #%d", n, created, resumed, n, fresh, replays, order)
}

// The first order commits; a confirmation from a page drawn before it is stale and buys nothing;
// a confirmation made after it is a new order with its own key and receipt.
func TestP22StaleConfirmationBuysNothingAndADeliberateRepurchaseIsASecondOrder(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	opening, openingState := f.ledger(), f.state()
	first := f.p22Open(f.player, 1, 0)
	r1 := f.expect(f.p22Send(f.player, first, 1), http.StatusCreated, "first order")
	firstOrder := purchaseID(r1.JSON(t))
	mid, midState := f.ledger(), f.state()

	stale := f.p22Open(f.player, 1, 0)
	if stale.Status != http.StatusOK || stale.Outcome != repository.ShopIntentStale || stale.Generation != 1 || stale.PurchaseID != firstOrder || stale.ID != first.ID {
		t.Fatalf("stale confirmation: %+v (first order %d)", stale, firstOrder)
	}
	if f.p22Intents() != 1 {
		t.Fatalf("a stale confirmation created an intent: %d rows", f.p22Intents())
	}
	f.p22WantNoEffect("a stale confirmation", mid, midState)
	// Its key is the first order's: sending it again is that order, not another.
	replay := f.expect(f.p22Send(f.player, stale, 1), http.StatusOK, "replay of the first order")
	if purchaseID(replay.JSON(t)) != firstOrder || replay.JSON(t)["duplicate"] != true {
		t.Fatalf("replay: %s", replay.Body)
	}
	f.p22WantNoEffect("a replay", mid, midState)

	again := f.p22Open(f.player, 1, stale.Generation)
	if again.Status != http.StatusCreated || again.Outcome != repository.ShopIntentCreated || again.Generation != 2 || again.Key == first.Key || again.ID == first.ID {
		t.Fatalf("deliberate repurchase: %+v", again)
	}
	r2 := f.expect(f.p22Send(f.player, again, 1), http.StatusCreated, "second order")
	secondOrder := purchaseID(r2.JSON(t))
	if secondOrder == firstOrder {
		t.Fatal("the deliberate repurchase was answered with the first order")
	}
	f.reconcile("deliberate repurchase", opening, openingState, 2)
	t.Logf("P22 repurchase: receipts #%d and #%d, keys 2, generation 1 -> 2", firstOrder, secondOrder)
}

// A different draft while one is open is a conflict: the open order is returned unchanged. Only
// its own id and key discard it, only while it was never sent, and an old page cannot clear a newer one.
func TestP22ConflictingDraftAndCancellation(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	opening, openingState := f.ledger(), f.state()
	first := f.p22Open(f.player, 1, 0)
	other := f.p22Open(f.player, 2, 0)
	if other.Status != http.StatusOK || other.Outcome != repository.ShopIntentConflict || other.ID != first.ID || other.Key != first.Key || other.Quantity != 1 || f.p22Intents() != 1 {
		t.Fatalf("conflicting draft: %+v (first %+v)", other, first)
	}
	// The bound request cannot be changed by a send either.
	for name, body := range map[string]map[string]any{
		"another quantity with the intent's id": {"productId": f.item, "quantity": 2, "idempotencyKey": first.Key, "intentId": first.ID},
		"another quantity under the key alone":  {"productId": f.item, "quantity": 2, "idempotencyKey": first.Key},
	} {
		r := f.do(http.MethodPost, f.shopPath(f.a1, "/purchases"), f.player, body)
		if r.Status != http.StatusConflict || planErrorCode(t, r) != codeDuplicatePurchase {
			t.Fatalf("%s: want 409 %s, got %d %s", name, codeDuplicatePurchase, r.Status, r.Body)
		}
	}
	if r := f.do(http.MethodPost, f.shopPath(f.a1, "/purchases"), f.player, map[string]any{"productId": f.item, "quantity": 1, "idempotencyKey": first.Key, "intentId": first.ID + 1000}); r.Status != http.StatusNotFound || planErrorCode(t, r) != codePurchaseIntentNotFound {
		t.Fatalf("a send naming another intent: %d %s", r.Status, r.Body)
	}
	if c := f.p22Cancel(f.player, first.ID, "shop-not-this-key-0001"); c.Status != http.StatusNotFound || c.Code != codePurchaseIntentNotFound {
		t.Fatalf("cancel with another key: %+v", c)
	}
	if got := f.p22Get(f.player, first.ID); got.State != repository.ShopIntentOpen || got.Sent {
		t.Fatalf("after refused sends and a refused cancel the intent must be open and unsent: %+v", got)
	}
	if c := f.p22Cancel(f.player, first.ID, first.Key); c.Outcome != "CANCELLED" || c.State != repository.ShopIntentCancelled {
		t.Fatalf("cancel: %+v", c)
	}
	// A cancelled order bought nothing: the page that confirmed before it is not stale.
	second := f.p22Open(f.player, 2, 0)
	if second.Outcome != repository.ShopIntentCreated || second.Generation != 2 || second.Quantity != 2 {
		t.Fatalf("after cancelling: %+v", second)
	}
	// The old page still holds the first order: it clears nothing of the newer one.
	if c := f.p22Cancel(f.player, first.ID, first.Key); c.Outcome != "KEPT" || c.State != repository.ShopIntentCancelled {
		t.Fatalf("second cancel of the old intent: %+v", c)
	}
	if c := f.p22Cancel(f.player, second.ID, first.Key); c.Status != http.StatusNotFound {
		t.Fatalf("the newer intent with the old key: %+v", c)
	}
	if r := f.p22Send(f.player, first, 1); r.Status != http.StatusConflict || planErrorCode(t, r) != codePurchaseIntentClosed {
		t.Fatalf("send of a cancelled intent: %d %s", r.Status, r.Body)
	}
	if v := f.p22View(f.player); !v.Present || v.ID != second.ID {
		t.Fatalf("the newer intent must still be open: %+v", v)
	}
	f.p22WantNoEffect("conflicts and cancellations", opening, openingState)
	// Once sent it is not discarded by a click.
	f.expect(f.p22Send(f.player, second, 2), http.StatusCreated, "send")
	if c := f.p22Cancel(f.player, second.ID, second.Key); c.Outcome != "KEPT" || c.State != repository.ShopIntentSettled || c.PurchaseID == 0 {
		t.Fatalf("cancel after the order was placed: %+v", c)
	}
}

// Refusals have no economic effect and leave the buyer free: insufficient points, the last item
// going to another buyer, a paused subscription.
func TestP22RefusedSendsBuyNothingAndFreeTheBuyer(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	second := f.players[1]
	secondID := f.linkPlayer(f.a1, second, "Second Sam")
	f.grant(f.a1, secondID, 1000)

	t.Run("insufficient points", func(t *testing.T) {
		bal := f.state().Balance
		f.expect(f.adjust(f.a1, "debit", f.playerID, f.admin, map[string]any{"amount": bal - 50, "reason": "p22: leave less than the price"}), http.StatusOK, "debit")
		opening, openingState := f.ledger(), f.state()
		i := f.p22Open(f.player, 1, 0)
		if i.Outcome != repository.ShopIntentCreated {
			t.Fatalf("open: %+v", i)
		}
		for n := 0; n < 2; n++ {
			r := f.p22Send(f.player, i, 1)
			if r.Status < 400 || r.Status >= 500 {
				t.Fatalf("send %d with 50 points for a 100 point item: %d %s", n, r.Status, r.Body)
			}
			if n == 0 && planErrorCode(t, r) != codeInsufficientFunds {
				t.Fatalf("want %s, got %s", codeInsufficientFunds, r.Body)
			}
			if n == 1 && planErrorCode(t, r) != codePurchaseIntentClosed {
				t.Fatalf("a refused intent takes no second send: %s", r.Body)
			}
		}
		if got := f.p22Get(f.player, i.ID); got.State != repository.ShopIntentRefused || got.PurchaseID != 0 {
			t.Fatalf("intent after its only send was refused: %+v", got)
		}
		f.p22WantNoEffect("refused sends", opening, openingState)
		if next := f.p22Open(f.player, 1, 0); next.Outcome != repository.ShopIntentCreated || next.Generation != i.Generation+1 {
			t.Fatalf("a refused order must not make the page stale: %+v", next)
		}
		f.grant(f.a1, f.playerID, 10000)
	})

	t.Run("last item, two buyers", func(t *testing.T) {
		if _, err := f.a.DB.Pool.Exec(context.Background(), `UPDATE shop_products SET stock_quantity=1 WHERE id=$1`, f.item); err != nil {
			t.Fatal(err)
		}
		mine, theirs := f.p22View(f.player), f.p22Open(second, 1, 0)
		if !mine.Present || theirs.Outcome != repository.ShopIntentCreated || theirs.ID == mine.ID || theirs.Key == mine.Key {
			t.Fatalf("each buyer has their own intent: %+v / %+v", mine, theirs)
		}
		purchases := f.state().Purchases
		var wg sync.WaitGroup
		res := make([]*apiResult, 2)
		for n, who := range []struct {
			actor string
			i     p22Intent
		}{{f.player, mine}, {second, theirs}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res[n] = f.p22Send(who.actor, who.i, 1)
			}()
		}
		wg.Wait()
		won, lost := 0, 0
		for _, r := range res {
			switch {
			case r.Status == http.StatusCreated:
				won++
			case r.Status == http.StatusConflict && planErrorCode(t, r) == codeOutOfStock:
				lost++
			default:
				t.Fatalf("last item: %d %s", r.Status, r.Body)
			}
		}
		state := f.state()
		if won != 1 || lost != 1 || state.Stock != 0 || state.Purchases-purchases != 1 {
			t.Fatalf("last item: %d bought, %d refused, stock %d, orders %d", won, lost, state.Stock, state.Purchases-purchases)
		}
		states := map[string]int{f.p22Get(f.player, mine.ID).State: 1}
		states[f.p22Get(second, theirs.ID).State]++
		if states[repository.ShopIntentSettled] != 1 || states[repository.ShopIntentRefused] != 1 {
			t.Fatalf("one intent settled and one refused: %v", states)
		}
		f.allIntegrity(f.a1)
		if _, err := f.a.DB.Pool.Exec(context.Background(), `UPDATE shop_products SET stock_quantity=$2 WHERE id=$1`, f.item, f5Stock); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("subscription lapses", func(t *testing.T) {
		gen := f.p22View(second).Generation
		open := f.p22Open(second, 1, gen)
		if open.Outcome != repository.ShopIntentCreated {
			t.Fatalf("open: %+v", open)
		}
		f.setSub(&repository.Subscription{Status: repository.SubscriptionCanceled, ProviderSubscriptionID: "sub_f5"})
		paused, err := f.a.shopBillingPaused(context.Background(), repository.EconomyScope{OrganizationID: f.a1.OrgID, InstallationID: f.a1.InstallationID, ServerID: f.serverID})
		if err != nil || !paused {
			t.Fatalf("a cancelled subscription must pause the shop in this world (paused %v, err %v)", paused, err)
		}
		opening, openingState := f.ledger(), f.state()
		f.wantBillingRefusal(f.p22Send(second, open, 1), "send of an open intent after the subscription lapsed")
		f.wantBillingRefusal(f.do(http.MethodPost, f.shopPath(f.a1, "/purchase-intents"), f.player, map[string]any{"productId": f.item, "quantity": 1, "confirmedGeneration": f.p22View(f.player).Generation}), "a new confirmation")
		f.p22WantNoEffect("refusals for billing", opening, openingState)
		// Reads keep working: the buyer can still see what is open.
		if v := f.p22Get(second, open.ID); v.Status != http.StatusOK {
			t.Fatalf("intent read while paused: %+v", v)
		}
		f.setSub(&repository.Subscription{Status: repository.SubscriptionActive, ProviderSubscriptionID: "sub_f5"})
	})
}

// The buyer's answer is lost (the client goes away while the purchase waits) and the order commits
// afterwards: the intent stays the one open order, a confirmation meanwhile resumes it, and a
// repeat is answered with the one receipt.
func TestP22LostAnswerAndCancelledClientStayOneOrder(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	opening, openingState := f.ledger(), f.state()
	i := f.p22Open(f.player, 1, 0)
	barrier := f.holdProduct()
	defer barrier.release()
	ctx, cancel := context.WithCancel(context.Background())
	raw := map[string]any{"productId": f.item, "quantity": 1, "idempotencyKey": i.Key, "intentId": i.ID}
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		f.p22SendCtx(ctx, raw)
	}()
	barrier.waitFor(1)
	// While it waits: the same order confirmed again is the same intent, a different one a conflict; neither is a new key.
	if again := f.p22Open(f.player, 1, 0); again.Outcome != repository.ShopIntentResumed || again.Key != i.Key || !again.Sent {
		t.Fatalf("confirmation while the send is in flight: %+v", again)
	}
	if other := f.p22Open(f.player, 3, 0); other.Outcome != repository.ShopIntentConflict || other.Key != i.Key {
		t.Fatalf("another draft while the send is in flight: %+v", other)
	}
	if c := f.p22Cancel(f.player, i.ID, i.Key); c.Outcome != "KEPT" || c.State != repository.ShopIntentOpen {
		t.Fatalf("an order with a send in flight must not be discarded: %+v", c)
	}
	cancel() // the client goes away
	<-sent
	barrier.release()
	deadline := time.Now().Add(15 * time.Second)
	var got p22Intent
	for time.Now().Before(deadline) {
		if got = f.p22Get(f.player, i.ID); got.State != repository.ShopIntentOpen {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	orders := f.state().Purchases - openingState.Purchases
	switch got.State {
	case repository.ShopIntentSettled:
		if orders != 1 || got.PurchaseID == 0 {
			t.Fatalf("settled intent: %+v, orders %d", got, orders)
		}
		replay := f.expect(f.p22Send(f.player, i, 1), http.StatusOK, "repeat after the lost answer")
		if purchaseID(replay.JSON(t)) != got.PurchaseID || replay.JSON(t)["duplicate"] != true {
			t.Fatalf("repeat: %s", replay.Body)
		}
		f.reconcile("lost answer, order committed afterwards", opening, openingState, 1)
	case repository.ShopIntentOpen:
		// The abandoned request wrote nothing: the intent is still the one open order, and sending it places it once.
		if orders != 0 {
			t.Fatalf("open intent with %d orders", orders)
		}
		f.expect(f.p22Send(f.player, i, 1), http.StatusCreated, "send after the abandoned one")
		f.reconcile("client went away, order placed by the repeat", opening, openingState, 1)
	default:
		t.Fatalf("an intent whose send had no answer must be open or settled, never %q", got.State)
	}
	// A stale page after all that: still no second order.
	if s := f.p22Open(f.player, 1, 0); s.Outcome != repository.ShopIntentStale {
		t.Fatalf("stale confirmation: %+v", s)
	}
	if n := f.state().Purchases - openingState.Purchases; n != 1 {
		t.Fatalf("%d orders", n)
	}
	t.Logf("P22 lost answer: intent ended %s with 1 order", got.State)
}

// Expiry and cleanup: an order that was never sent is abandoned; one whose send may have been in
// flight is unresolved and is never treated as "not bought"; the sweep deletes neither an open row
// nor the newest row of a buyer and product.
func TestP22ExpiryAbandonedDraftsAndBoundedCleanup(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	ctx := context.Background()
	pool := f.a.DB.Pool
	opening, openingState := f.ledger(), f.state()
	expire := func(id int64) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE shop_purchase_intents SET expires_at = NOW() - INTERVAL '1 minute' WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
	}
	draft := f.p22Open(f.player, 1, 0)
	expire(draft.ID)
	if got := f.p22Get(f.player, draft.ID); got.State != repository.ShopIntentAbandoned {
		t.Fatalf("an expired, never sent intent: %+v", got)
	}
	if v := f.p22View(f.player); v.Present || v.Generation != 1 {
		t.Fatalf("view of an abandoned draft: %+v", v)
	}
	if r := f.p22Send(f.player, draft, 1); r.Status != http.StatusConflict || planErrorCode(t, r) != codePurchaseIntentClosed {
		t.Fatalf("send of an expired intent: %d %s", r.Status, r.Body)
	}
	// Abandoned bought nothing: the old page may order.
	sent := f.p22Open(f.player, 1, 0)
	if sent.Outcome != repository.ShopIntentCreated || sent.Generation != 2 {
		t.Fatalf("after an abandoned draft: %+v", sent)
	}
	// A send that started and never finished, then expiry: unresolved.
	if _, err := pool.Exec(ctx, `UPDATE shop_purchase_intents SET sends_started = 1, first_send_at = NOW() WHERE id=$1`, sent.ID); err != nil {
		t.Fatal(err)
	}
	expire(sent.ID)
	if got := f.p22Get(f.player, sent.ID); got.State != repository.ShopIntentUnresolved {
		t.Fatalf("an expired intent with a send that may be in flight: %+v", got)
	}
	if c := f.p22Cancel(f.player, sent.ID, sent.Key); c.Outcome != "KEPT" {
		t.Fatalf("cancel of an unresolved intent: %+v", c)
	}
	stale := f.p22Open(f.player, 1, 1)
	if stale.Outcome != repository.ShopIntentStale || stale.ID != sent.ID || stale.State != repository.ShopIntentUnresolved || stale.PurchaseID != 0 {
		t.Fatalf("a page from before an unresolved order must not buy by itself: %+v", stale)
	}
	fresh := f.p22Open(f.player, 1, stale.Generation)
	if fresh.Outcome != repository.ShopIntentCreated || fresh.Generation != 3 {
		t.Fatalf("a confirmation made after seeing it: %+v", fresh)
	}
	f.p22WantNoEffect("expiry", opening, openingState)

	// Cleanup: age every closed row; the sweep deletes the old closed ones, not the open one, not the newest.
	if _, err := pool.Exec(ctx, `UPDATE shop_purchase_intents SET updated_at = NOW() - INTERVAL '40 days' WHERE installation_id=$1 AND state <> 'OPEN'`, f.a1.InstallationID); err != nil {
		t.Fatal(err)
	}
	deleted, err := f.a.Shop.SweepIntents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	left := f.count(`SELECT COUNT(*) FROM shop_purchase_intents WHERE installation_id=$1`, f.a1.InstallationID)
	if deleted != 2 || left != 1 || f.p22Get(f.player, fresh.ID).State != repository.ShopIntentOpen {
		t.Fatalf("sweep deleted %d and left %d rows; the open intent: %+v", deleted, left, f.p22Get(f.player, fresh.ID))
	}
	// The newest row of a scope is kept even when closed and old: it carries the generation.
	f.expect(f.p22Send(f.player, fresh, 1), http.StatusCreated, "send")
	if _, err := pool.Exec(ctx, `UPDATE shop_purchase_intents SET updated_at = NOW() - INTERVAL '40 days' WHERE id=$1`, fresh.ID); err != nil {
		t.Fatal(err)
	}
	if deleted, err = f.a.Shop.SweepIntents(ctx); err != nil || deleted != 0 {
		t.Fatalf("sweep of a scope's newest row: deleted %d, err %v", deleted, err)
	}
	if s := f.p22Open(f.player, 1, 0); s.Outcome != repository.ShopIntentStale || s.Generation != 3 {
		t.Fatalf("staleness after cleanup: %+v", s)
	}
	f.reconcile("expiry and cleanup", opening, openingState, 1)
}

// Another account, another organization and nobody at all read, send and cancel nothing of a
// buyer's intent; signing in again as the buyer finds it where it was.
func TestP22IntentBelongsToItsBuyerAndInstallation(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	other := f.players[1]
	otherID := f.linkPlayer(f.a1, other, "Other Olga")
	f.grant(f.a1, otherID, 1000)
	opening, openingState := f.ledger(), f.state()
	mine := f.p22Open(f.player, 1, 0)

	if v := f.p22View(other); v.Present || v.Generation != 0 {
		t.Fatalf("another account's view: %+v", v)
	}
	if g := f.p22Get(other, mine.ID); g.Status != http.StatusNotFound || g.Code != codePurchaseIntentNotFound {
		t.Fatalf("another account reading the intent: %+v", g)
	}
	if c := f.p22Cancel(other, mine.ID, mine.Key); c.Status != http.StatusNotFound {
		t.Fatalf("another account cancelling the intent: %+v", c)
	}
	if r := f.p22Send(other, mine, 1); r.Status != http.StatusNotFound || planErrorCode(t, r) != codePurchaseIntentNotFound {
		t.Fatalf("another account sending the intent: %d %s", r.Status, r.Body)
	}
	if r := f.do(http.MethodGet, f.shopPath(f.b1, fmt.Sprintf("/purchase-intents/%d", mine.ID)), f.b1.OwnerDiscordID, nil); r.Status == http.StatusOK {
		t.Fatalf("another organization read the intent: %s", r.Body)
	}
	if r := f.do(http.MethodGet, f.shopPath(f.a1, fmt.Sprintf("/purchase-intents/%d", mine.ID)), f.b1.OwnerDiscordID, nil); r.Status == http.StatusOK {
		t.Fatalf("a stranger to the organization read the intent: %s", r.Body)
	}
	f.p22WantNoEffect("other accounts", opening, openingState)
	// The other buyer's own order of the same product is their own intent.
	theirs := f.p22Open(other, 1, 0)
	if theirs.Outcome != repository.ShopIntentCreated || theirs.ID == mine.ID || theirs.Key == mine.Key || theirs.Generation != 1 {
		t.Fatalf("the other buyer's intent: %+v", theirs)
	}
	// Signed in again (a new request as the same user): the open order is where it was.
	if v := f.p22View(f.player); !v.Present || v.ID != mine.ID || v.Key != mine.Key {
		t.Fatalf("the buyer's view after the others: %+v", v)
	}
	f.expect(f.p22Send(f.player, mine, 1), http.StatusCreated, "the buyer's send")
	f.expect(f.p22Send(other, theirs, 1), http.StatusCreated, "the other buyer's send")
	if n := f.state().Purchases - openingState.Purchases; n != 2 {
		t.Fatalf("two buyers, two orders: %d", n)
	}
	f.allIntegrity(f.a1)
}

// Two workers and a restart: a second process (its own connection pool and repository) confirms
// the same order at the same time, and one started later finds the intent the first one made.
func TestP22TwoWorkersAndARestartShareOneIntent(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	ctx := context.Background()
	worker := func() (*repository.ShopRepository, func()) {
		t.Helper()
		pool, err := pgxpool.NewWithConfig(ctx, f.a.DB.Pool.Config().Copy())
		if err != nil {
			t.Fatal(err)
		}
		return repository.NewShopRepository(pool), pool.Close
	}
	var userID int64
	if err := f.a.DB.Pool.QueryRow(ctx, `SELECT id FROM app_users WHERE discord_user_id=$1`, f.player).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	params := repository.OpenIntentParams{
		ShopIntentScope: repository.ShopIntentScope{OrganizationID: f.a1.OrgID, InstallationID: f.a1.InstallationID, UserID: userID, ProductID: f.item},
		ServerID:        f.serverID, PlayerID: f.playerID, Quantity: 1}
	a, closeA := worker()
	b, closeB := worker()
	defer closeA()
	defer closeB()
	const each = 15
	results := make([]*repository.OpenIntentResult, 2*each)
	errs := make([]error, 2*each)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for n := 0; n < 2*each; n++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			repo := a
			if n%2 == 1 {
				repo = b
			}
			<-start
			results[n], errs[n] = repo.OpenIntent(ctx, params)
		}(n)
	}
	close(start)
	wg.Wait()
	created := 0
	for n, r := range results {
		if errs[n] != nil {
			t.Fatalf("worker call %d: %v", n, errs[n])
		}
		if r.Outcome == repository.ShopIntentCreated {
			created++
		} else if r.Outcome != repository.ShopIntentResumed {
			t.Fatalf("worker call %d: %s", n, r.Outcome)
		}
		if r.Intent.ID != results[0].Intent.ID || r.Intent.IdempotencyKey != results[0].Intent.IdempotencyKey {
			t.Fatalf("two workers made two intents: %+v / %+v", r.Intent, results[0].Intent)
		}
	}
	if created != 1 || f.p22Intents() != 1 {
		t.Fatalf("two workers: %d created, %d rows", created, f.p22Intents())
	}
	// "Restart": both workers are gone; a new one finds the same open order.
	closeA()
	closeB()
	c, closeC := worker()
	defer closeC()
	after, err := c.OpenIntent(ctx, params)
	if err != nil || after.Outcome != repository.ShopIntentResumed || after.Intent.IdempotencyKey != results[0].Intent.IdempotencyKey {
		t.Fatalf("after a restart: %+v, %v", after, err)
	}
	// And the running bot sees it too.
	if v := f.p22View(f.player); !v.Present || v.Key != results[0].Intent.IdempotencyKey {
		t.Fatalf("the bot's view: %+v", v)
	}
	t.Logf("P22 two workers: %d confirmations over 2 pools, 1 created, %d resumed, 1 row; after restart: resumed", 2*each, 2*each-1)
}

// Fulfilment and refund callbacks repeated on an order placed through an intent: each acts once,
// and neither reopens the intent nor lets a stale page buy again.
func TestP22RepeatedFulfilAndRefundOfAnIntentOrder(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	opening := f.ledger()
	i := f.p22Open(f.player, 1, 0)
	order := purchaseID(f.expect(f.p22Send(f.player, i, 1), http.StatusCreated, "order").JSON(t))
	refund := func() *apiResult {
		return f.do(http.MethodPost, f.shopPath(f.a1, fmt.Sprintf("/purchases/%d/refund", order)), f.admin, map[string]any{"reason": "p22 refund replay"})
	}
	f.expect(refund(), http.StatusOK, "refund")
	afterFirst := f.ledger()
	second := refund()
	if afterSecond := f.ledger(); afterSecond != afterFirst {
		t.Fatalf("a repeated refund (%d) moved the ledger: %+v -> %+v", second.Status, afterFirst, afterSecond)
	}
	if afterFirst.Balance != opening.Balance {
		t.Fatalf("refund: balance %d, opening %d", afterFirst.Balance, opening.Balance)
	}
	if got := f.p22Get(f.player, i.ID); got.State != repository.ShopIntentSettled || got.PurchaseID != order {
		t.Fatalf("intent after refund: %+v", got)
	}
	if s := f.p22Open(f.player, 1, 0); s.Outcome != repository.ShopIntentStale {
		t.Fatalf("a stale page after a refund: %+v", s)
	}
	if r := f.expect(f.p22Send(f.player, i, 1), http.StatusOK, "replay after refund"); purchaseID(r.JSON(t)) != order {
		t.Fatalf("replay: %s", r.Body)
	}
	if n := f.count(`SELECT COUNT(*) FROM shop_purchases WHERE installation_id=$1`, f.a1.InstallationID); n != 1 {
		t.Fatalf("%d orders", n)
	}
	f.allIntegrity(f.a1)
}

// A client that does not use intents (the Discord trader, a direct API client, a website from
// before Phase 2.2) buys as before under its own key. Its residual exposure is unchanged and is
// stated here: two different keys are two orders.
func TestP22ClientsWithoutIntentsKeepWorking(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	opening, openingState := f.ledger(), f.state()
	one := f.expect(f.answer(f.send(context.Background(), "p22-plain-key-0001", 1), "plain purchase"), http.StatusCreated, "plain purchase")
	again := f.expect(f.answer(f.send(context.Background(), "p22-plain-key-0001", 1), "same key"), http.StatusOK, "same key")
	if purchaseID(one.JSON(t)) != purchaseID(again.JSON(t)) {
		t.Fatal("the same key was two orders")
	}
	f.expect(f.answer(f.send(context.Background(), "p22-plain-key-0002", 1), "another key"), http.StatusCreated, "another key")
	if _, err := f.traderBuy("p22-trader-key-0001"); err != nil {
		t.Fatalf("trader purchase: %v", err)
	}
	if f.p22Intents() != 0 {
		t.Fatalf("plain purchases made %d intents", f.p22Intents())
	}
	// A plain purchase does not open or close anything for the website either.
	if v := f.p22View(f.player); v.Present || v.Generation != 0 {
		t.Fatalf("view after plain purchases: %+v", v)
	}
	f.reconcile("clients without intents: two keys and a trader purchase", opening, openingState, 3)
}

// p22SendCtx posts a purchase body as the buyer and waits for the answer or for ctx (a client that
// goes away). The answer is not needed by its callers.
func (f *f5World) p22SendCtx(ctx context.Context, body map[string]any) {
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.base+f.shopPath(f.a1, "/purchases"), bytes.NewReader(raw))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer test-secret")
	req.Header.Set(actingUserHeader, f.player)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}
