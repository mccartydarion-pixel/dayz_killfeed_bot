//go:build integration

package app

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// Phase 2.1, section 6: the concurrent mixed-retries case under controlled interleavings.
//
// TestPH09bConcurrentMixedRetriesNeverDoubleChargeOrOverdraw starts its requests together and lets
// the scheduler order them. One run of it failed in Phase 2 with its output lost. These tests make
// the worst ordering of that case certain instead of likely: every request is taken into its own
// transaction and held at the product lock before any of them may go on, so all of them have passed
// the first look for their key ("no order yet") and all of them race for the same points and the
// same keys the moment the barrier is released. The second test does it with more requests than
// the bot has database connections, which is the condition under which the Phase 2 run failed.
//
// Each test reconciles the buyer's ledger: opening + credits - debits = closing, one debit row per
// order, no order with two debits.

func (f *f5World) p21MixedBehindBarrier(keys, repeats int, affordable int64, heldWant func() int64) {
	f.t.Helper()
	bal := f.state().Balance
	f.expect(f.adjust(f.a1, "debit", f.playerID, f.admin, map[string]any{"amount": bal - affordable*f5Price, "reason": "p21: leave some orders' worth"}), http.StatusOK, "debit")
	opening, openingState := f.ledger(), f.state()
	if opening.Balance != affordable*f5Price {
		f.t.Fatalf("opening balance %d", opening.Balance)
	}
	barrier := f.holdProduct()
	names := make([]string, keys)
	type sent struct {
		key int
		ch  <-chan p21Answer
	}
	var all []sent
	for r := 0; r < repeats; r++ {
		for k := 0; k < keys; k++ {
			if r == 0 {
				names[k] = idemKeyFor(fmt.Sprintf("p21-mix-%d-%d-%d", keys, repeats, k))
			}
			all = append(all, sent{k, f.send(context.Background(), names[k], 1)})
		}
	}
	held := heldWant()
	barrier.waitFor(held)
	if got := f.state().Purchases - openingState.Purchases; got != 0 {
		f.t.Fatalf("%d orders exist while every request is held", got)
	}
	barrier.release()

	created, refused := map[int]int{}, map[int]int{}
	orderOf := map[int]int64{}
	for _, s := range all {
		res := f.answer(s.ch, fmt.Sprintf("key %d", s.key))
		switch res.Status {
		case http.StatusCreated, http.StatusOK:
			if res.Status == http.StatusCreated {
				created[s.key]++
			}
			id := purchaseID(res.JSON(f.t))
			if prev, ok := orderOf[s.key]; ok && prev != id {
				f.t.Fatalf("key %d answered with two orders: %d and %d", s.key, prev, id)
			}
			orderOf[s.key] = id
		case http.StatusConflict:
			if code := planErrorCode(f.t, res); code != codeInsufficientFunds {
				f.t.Fatalf("key %d: refused with %s", s.key, code)
			}
			refused[s.key]++
		default:
			f.t.Fatalf("key %d: unexpected answer %d %s", s.key, res.Status, res.Body)
		}
	}
	if int64(len(orderOf)) != affordable {
		f.t.Fatalf("%d keys were accepted, the buyer could afford %d", len(orderOf), affordable)
	}
	for k := 0; k < keys; k++ {
		_, accepted := orderOf[k]
		switch {
		case accepted && (created[k] != 1 || refused[k] != 0):
			f.t.Fatalf("key %d has an order: created %d times, refused %d times; want created once and never refused", k, created[k], refused[k])
		case !accepted && refused[k] != repeats:
			f.t.Fatalf("key %d has no order and was refused %d of %d times", k, refused[k], repeats)
		}
		want := int64(0)
		if accepted {
			want = 1
		}
		if n := f.underKey(names[k]); n != want {
			f.t.Fatalf("key %d: %d orders in the database, want %d", k, n, want)
		}
		if found := f.purchasesByKey(f.player, names[k]); int64(len(found)) != want {
			f.t.Fatalf("key %d: the lookup finds %d orders, want %d", k, len(found), want)
		}
	}
	if closing := f.ledger(); closing.Balance != 0 {
		f.t.Fatalf("closing balance %d, want 0", closing.Balance)
	}
	if min := f.count(`SELECT COALESCE(MIN(balance_after),0) FROM point_transactions WHERE guild_id=$1 AND player_id=$2`, f.guildOf(f.a1), f.playerID); min < 0 {
		f.t.Fatalf("the balance went to %d", min)
	}
	f.reconcile(fmt.Sprintf("%d keys x %d sends held at the lock (%d in transactions), %d affordable", keys, repeats, held, affordable), opening, openingState, affordable)
}

// 9 keys, each sent twice, all 18 in their transactions before any may go on; points for 5.
func TestP21InterleavedMixedRetriesAllHeldThenReleased(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	f.p21MixedBehindBarrier(9, 2, 5, func() int64 { return 18 })
}

// The failure of Phase 2, made certain. 9 keys, each sent four times: 36 requests against a pool
// with fewer connections, for a buyer who can afford 5. As many transactions as the pool has
// connections queue at the product lock, each holding its connection; the other requests cannot
// get one, and the first thing a request does - look up who is acting, with five seconds to do it -
// runs out of time (a request that got past that waits for a connection for its purchase and runs
// out of its ten seconds instead). Those requests are answered 500 INTERNAL_ERROR with no purchase.
// (Without a barrier the same happens when the machine is slow enough for the queue at the lock to
// last five seconds: that is the one answer TestPH09bConcurrentMixedRetriesNeverDoubleChargeOrOverdraw
// does not accept, and why it failed under load.)
//
// What is asserted is what must hold whatever was answered: an answer is an order, a refusal for
// lack of points, or that error; no key has two orders; and once every key has been sent again,
// alone, under the same key, exactly the affordable orders exist and the ledger reconciles.
func TestP21InterleavedMixedRetriesMoreRequestsThanConnections(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	max := int64(f.a.DB.Pool.Config().MaxConns)
	const keys, repeats, affordable = 9, 4, 5
	if max >= keys*repeats {
		t.Skipf("the pool has %d connections: %d requests do not exhaust it", max, keys*repeats)
	}
	bal := f.state().Balance
	f.expect(f.adjust(f.a1, "debit", f.playerID, f.admin, map[string]any{"amount": bal - affordable*f5Price, "reason": "p21: leave five orders' worth"}), http.StatusOK, "debit")
	opening, openingState := f.ledger(), f.state()
	barrier := f.holdProduct()
	names := make([]string, keys)
	type answered struct {
		key int
		a   p21Answer
	}
	answers := make(chan answered, keys*repeats)
	for r := 0; r < repeats; r++ {
		for k := 0; k < keys; k++ {
			if r == 0 {
				names[k] = idemKeyFor(fmt.Sprintf("p21-starve-%d", k))
			}
			go func(k int, ch <-chan p21Answer) { answers <- answered{k, <-ch} }(k, f.send(context.Background(), names[k], 1))
		}
	}
	barrier.waitFor(max)
	// Every connection is now held by a purchase queued at the lock, and the barrier stays until
	// as many requests as were left without a connection have been answered. Whatever is answered
	// while it stands - a request that never got a connection, or one that ran out of its ten
	// seconds at the lock - cannot have bought anything, and is told so with the error.
	starved := 0
	timeout := time.After(30 * time.Second)
	for starved < keys*repeats-int(max) {
		select {
		case got := <-answers:
			if got.a.err != nil || got.a.res.Status != http.StatusInternalServerError || planErrorCode(t, got.a.res) != codeInternalError {
				t.Fatalf("key %d, answered while the barrier stood: %v %+v; want 500 %s", got.key, got.a.err, got.a.res, codeInternalError)
			}
			starved++
		case <-timeout:
			t.Fatalf("%d requests were answered while the barrier stood, want %d", starved, keys*repeats-int(max))
		}
	}
	if got := f.state().Purchases - openingState.Purchases; got != 0 {
		t.Fatalf("%d orders exist while the barrier stands", got)
	}
	barrier.release()

	orderOf := map[int]int64{}
	created := map[int]int{}
	failed := starved
	take := func(key int, res *apiResult, what string) {
		t.Helper()
		switch {
		case res.Status == http.StatusCreated || res.Status == http.StatusOK:
			if res.Status == http.StatusCreated {
				created[key]++
			}
			id := purchaseID(res.JSON(t))
			if prev, ok := orderOf[key]; ok && prev != id {
				t.Fatalf("key %d answered with two orders: %d and %d", key, prev, id)
			}
			orderOf[key] = id
		case res.Status == http.StatusConflict && planErrorCode(t, res) == codeInsufficientFunds:
		case res.Status == http.StatusInternalServerError && planErrorCode(t, res) == codeInternalError && what == "held":
			failed++ // it ran out of time at the lock: its transaction was rolled back
		default:
			t.Fatalf("key %d (%s): unexpected answer %d %s", key, what, res.Status, res.Body)
		}
	}
	for n := int64(0); n < max; n++ {
		select {
		case got := <-answers:
			if got.a.err != nil {
				t.Fatalf("key %d: %v", got.key, got.a.err)
			}
			take(got.key, got.a.res, "held")
		case <-time.After(20 * time.Second):
			t.Fatalf("%d of the %d held requests were answered after the release", n, max)
		}
	}
	// The buyer's page sends every order again, one at a time, under its own key.
	for k := 0; k < keys; k++ {
		take(k, f.buy(f.a1, f.player, f.item, 1, names[k]), "sent again")
	}
	for k, n := range created {
		if n > 1 {
			t.Fatalf("key %d was created %d times", k, n)
		}
	}
	if len(orderOf) != affordable {
		t.Fatalf("%d keys have an order, the buyer could afford %d", len(orderOf), affordable)
	}
	for k := 0; k < keys; k++ {
		want := int64(0)
		if _, ok := orderOf[k]; ok {
			want = 1
		}
		if n := f.underKey(names[k]); n != want {
			t.Fatalf("key %d: %d orders in the database, want %d", k, n, want)
		}
	}
	if min := f.count(`SELECT COALESCE(MIN(balance_after),0) FROM point_transactions WHERE guild_id=$1 AND player_id=$2`, f.guildOf(f.a1), f.playerID); min < 0 {
		t.Fatalf("the balance went to %d", min)
	}
	t.Logf("%d requests, %d connections: %d answered 500 with no purchase (%d of them while the barrier stood); every key sent again once", keys*repeats, max, failed, starved)
	f.reconcile(fmt.Sprintf("%d requests against %d connections, %d affordable", keys*repeats, max, affordable), opening, openingState, affordable)
}
