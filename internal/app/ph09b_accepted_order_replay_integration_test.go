//go:build integration

package app

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Phase 2, section 6 (PH09): the answer to an order is lost after the order was accepted, and
// before the buyer's client asks again the shop stops taking new orders (the subscription lapses,
// the installation is suspended, staff close the trader). The repeated request is that same order,
// so it is answered with that order: nothing new is bought, and the buyer is never told "nothing
// was bought and no points were taken" about points that were taken.
//
// A NEW request in the same states is refused exactly as before, with nothing written.

// replayWeb asserts the website's answer to a repeated request: the original order, marked duplicate.
func (f *f5World) replayWeb(what, key string, want int64) {
	f.t.Helper()
	r := f.buy(f.a1, f.player, f.item, 1, key)
	if r.Status != http.StatusOK {
		f.t.Fatalf("%s: a repeat of an accepted order answered %d %s, want 200 with the order", what, r.Status, r.Body)
	}
	body := r.JSON(f.t)
	if body["duplicate"] != true || purchaseID(body) != want {
		f.t.Fatalf("%s: a repeat of an accepted order answered %s, want order %d as a duplicate", what, r.Body, want)
	}
}

func TestPH09bRepeatOfAnAcceptedWebsiteOrderIsThatOrderWhateverClosedSince(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	key := idemKeyFor("ph09b-web-kept")
	id := purchaseID(f.expect(f.buy(f.a1, f.player, f.item, 1, key), http.StatusCreated, "the order whose answer is lost").JSON(t))
	paid := f.state()
	lapsed := &repository.Subscription{Status: repository.SubscriptionCanceled, ProviderSubscriptionID: "sub_ph09b"}
	active := &repository.Subscription{Status: repository.SubscriptionActive, ProviderSubscriptionID: "sub_ph09b"}

	unchanged := func(what string) {
		t.Helper()
		if got := f.state(); got != paid {
			t.Fatalf("%s: something changed:\n got %+v\nwant %+v", what, got, paid)
		}
	}

	// The subscription lapsed.
	f.setSub(lapsed)
	f.replayWeb("after the lapse", key, id)
	unchanged("repeat after the lapse")
	// A new request is still refused for billing, and so is the same key with a different request.
	f.wantBillingRefusal(f.buy(f.a1, f.player, f.item, 1, idemKeyFor("ph09b-web-new")), "a new order after the lapse")
	f.wantBillingRefusal(f.buy(f.a1, f.player, f.item, 2, key), "the key reused for a different request after the lapse")
	unchanged("refusals after the lapse")
	f.setSub(active)

	// The installation was suspended.
	f.setInstallationStatus("SUSPENDED")
	f.replayWeb("on a suspended installation", key, id)
	if r := f.buy(f.a1, f.player, f.item, 1, idemKeyFor("ph09b-web-susp")); r.Status != http.StatusConflict {
		t.Fatalf("a new order on a suspended installation: %d %s", r.Status, r.Body)
	}
	unchanged("suspended installation")

	// Suspended and unpaid at once.
	f.setSub(lapsed)
	f.replayWeb("suspended and unpaid", key, id)
	unchanged("suspended and unpaid")

	// Another buyer cannot read the order through its key: for them it is a new request.
	other := f.players[1]
	f.linkPlayer(f.a1, other, "Other Olga")
	f.wantBillingRefusal(f.buy(f.a1, other, f.item, 1, key), "another buyer with the same key")
	unchanged("another buyer")

	// The repeat is the buyer's own page asking: it is not a way around the acting-user checks.
	if r := f.do(http.MethodPost, f.shopPath(f.a1, "/purchases"), "", map[string]any{"productId": f.item, "quantity": 1, "idempotencyKey": key}); r.Status == http.StatusOK || r.Status == http.StatusCreated {
		t.Fatalf("a repeat without an acting user: %d %s", r.Status, r.Body)
	}
	// A body the purchase would reject is rejected as before, not answered with the order.
	if r := f.do(http.MethodPost, f.shopPath(f.a1, "/purchases"), f.player, map[string]any{"productId": f.item, "quantity": 1, "idempotencyKey": key, "price": 1}); r.Status == http.StatusOK || r.Status == http.StatusCreated {
		t.Fatalf("a repeat with an unknown field: %d %s", r.Status, r.Body)
	}
	unchanged("rejected repeats")
	f.allIntegrity(f.a1)
}

func TestPH09bRepeatOfAnAcceptedTraderOrderIsThatOrderWhateverClosedSince(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	key := idemKeyFor("ph09b-trader-kept")
	first, err := f.traderBuy(key)
	if err != nil || first.OrderID == 0 || first.Duplicate {
		t.Fatalf("the order whose answer is lost: %+v %v", first, err)
	}
	paid := f.state()
	lapsed := &repository.Subscription{Status: repository.SubscriptionCanceled, ProviderSubscriptionID: "sub_ph09b"}
	active := &repository.Subscription{Status: repository.SubscriptionActive, ProviderSubscriptionID: "sub_ph09b"}

	repeat := func(what string) {
		t.Helper()
		r, err := f.traderBuy(key)
		if err != nil {
			t.Fatalf("%s: a repeat of an accepted order answered %v, want the order", what, err)
		}
		if !r.Duplicate || r.OrderID != first.OrderID || r.Total != first.Total {
			t.Fatalf("%s: a repeat of an accepted order answered %+v, want order %d as a duplicate", what, r, first.OrderID)
		}
		if got := f.state(); got != paid {
			t.Fatalf("%s: something changed:\n got %+v\nwant %+v", what, got, paid)
		}
	}
	refusedNew := func(what string, want error) {
		t.Helper()
		if r, err := f.traderBuy(idemKeyFor("ph09b-trader-new")); !errors.Is(err, want) || r.OrderID != 0 {
			t.Fatalf("%s: a new order answered %+v %v, want %v", what, r, err, want)
		}
		if got := f.state(); got != paid {
			t.Fatalf("%s: a refused new order changed something:\n got %+v\nwant %+v", what, got, paid)
		}
	}

	// Staff closed the trader.
	f.setTraderOpen(false)
	repeat("after the trader closed")
	refusedNew("closed trader", discord.ErrTraderClosed)
	f.setTraderOpen(true)

	// The subscription lapsed.
	f.setSub(lapsed)
	repeat("after the lapse")
	refusedNew("lapsed subscription", discord.ErrTraderBilling)
	f.setSub(active)

	// The installation was suspended.
	f.setInstallationStatus("SUSPENDED")
	repeat("on a suspended installation")
	refusedNew("suspended installation", discord.ErrTraderSuspended)

	// The same key for a different request is not the accepted order: it is refused as a new one.
	f.setSub(lapsed)
	if r, err := f.trader.TraderBuy(t.Context(), f.buyer, f.a1.InstallationID, discord.TraderBuy{ProductID: f.item, Quantity: 2, Key: key}); !errors.Is(err, discord.ErrTraderBilling) || r.OrderID != 0 {
		t.Fatalf("the key reused for a different request: %+v %v", r, err)
	}
	// Another buyer with the same key is a new request too.
	other := f.players[1]
	f.linkPlayer(f.a1, other, "Other Olga")
	stranger := discord.TraderCaller{PanelCaller: discord.PanelCaller{DiscordGuildID: f.a1.DiscordGuildID, DiscordUserID: other}, Username: "ph09b-other"}
	if r, err := f.trader.TraderBuy(t.Context(), stranger, f.a1.InstallationID, discord.TraderBuy{ProductID: f.item, Quantity: 1, Key: key}); !errors.Is(err, discord.ErrTraderBilling) || r.OrderID != 0 {
		t.Fatalf("another buyer with the same key: %+v %v", r, err)
	}
	if got := f.state(); got != paid {
		t.Fatalf("refused requests changed something:\n got %+v\nwant %+v", got, paid)
	}
	if n := f.count(`SELECT COUNT(*) FROM shop_purchases WHERE installation_id=$1`, f.a1.InstallationID); n != 1 {
		t.Fatal(fmt.Sprintf("%d orders, want the one accepted order", n))
	}
	f.allIntegrity(f.a1)
}
