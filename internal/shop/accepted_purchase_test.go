package shop

import (
	"context"
	"errors"
	"testing"

	"github.com/yourname/dayz-killfeed/internal/economy"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// acceptedFake is a store that knows one accepted order; any other call panics on the nil Store.
type acceptedFake struct {
	Store
	asked []repository.PurchaseParams
	found *repository.PurchaseResult
	err   error
}

func (f *acceptedFake) AcceptedPurchase(_ context.Context, p repository.PurchaseParams) (*repository.PurchaseResult, error) {
	f.asked = append(f.asked, p)
	return f.found, f.err
}

// AcceptedPurchase only ever reads, announces nothing, asks the store for exactly the request the
// purchase would send, and treats a request the purchase would reject - or a buyer without a
// verified link - as "no accepted order" without asking the store at all.
func TestAcceptedPurchaseOnlyReadsAndOnlyForAWellFormedRequest(t *testing.T) {
	order := &repository.PurchaseResult{Purchase: repository.ShopPurchase{ID: 9, TotalPoints: 750}, BalanceAfter: 250, Duplicate: true}
	store := &acceptedFake{found: order}
	id := &fakeIdentity{account: economy.Account{AccountID: 77}}
	rec := &recorder{}
	svc := NewService(store, id, rec)
	ctx := context.Background()
	x, z := 4621.0, 10318.5
	good := PurchaseRequest{ProductID: 5, Quantity: 2, IdempotencyKey: "  key-12345678 ", Delivery: &DeliveryInput{X: &x, Z: &z}}

	res, err := svc.AcceptedPurchase(ctx, scope, 11, "discord-1", good)
	if err != nil || res != order {
		t.Fatalf("accepted order: %+v %v", res, err)
	}
	if len(store.asked) != 1 {
		t.Fatalf("store asked %d times", len(store.asked))
	}
	p := store.asked[0]
	if p.OrganizationID != scope.OrganizationID || p.InstallationID != scope.InstallationID || p.GuildID != scope.GuildID || p.UserID != 11 ||
		p.PlayerID != 77 || p.ProductID != 5 || p.Quantity != 2 || p.IdempotencyKey != "key-12345678" || p.Delivery == nil || p.Delivery.X != x || p.Delivery.Z != z {
		t.Fatalf("the store was asked for a different request: %+v", p)
	}
	if len(rec.events) != 0 {
		t.Fatalf("a read announced something: %+v", rec.events)
	}

	// A suspended installation or one without a game server does not hide an accepted order.
	for _, sc := range []repository.EconomyScope{{OrganizationID: 1, InstallationID: 2, GuildID: 3, ServerID: 4, Status: "SUSPENDED"}, {OrganizationID: 1, InstallationID: 2, GuildID: 3, Status: "READY"}} {
		if res, err := svc.AcceptedPurchase(ctx, sc, 11, "discord-1", good); err != nil || res != order {
			t.Fatalf("scope %+v: %+v %v", sc, res, err)
		}
	}

	asked := len(store.asked)
	nan := 0.0
	nan = nan / nan
	for name, bad := range map[string]PurchaseRequest{
		"quantity 0":            {ProductID: 5, Quantity: 0, IdempotencyKey: "key-12345678"},
		"quantity too high":     {ProductID: 5, Quantity: MaxQuantity + 1, IdempotencyKey: "key-12345678"},
		"short key":             {ProductID: 5, Quantity: 1, IdempotencyKey: "short"},
		"key with a space":      {ProductID: 5, Quantity: 1, IdempotencyKey: "key 12345678"},
		"no product":            {ProductID: 0, Quantity: 1, IdempotencyKey: "key-12345678"},
		"half a position":       {ProductID: 5, Quantity: 1, IdempotencyKey: "key-12345678", Delivery: &DeliveryInput{X: &x}},
		"position not a number": {ProductID: 5, Quantity: 1, IdempotencyKey: "key-12345678", Delivery: &DeliveryInput{X: &nan, Z: &z}},
	} {
		if res, err := svc.AcceptedPurchase(ctx, scope, 11, "discord-1", bad); err != nil || res != nil {
			t.Fatalf("%s: %+v %v, want no accepted order", name, res, err)
		}
	}
	id.err = economy.ErrIdentityRequired
	if res, err := svc.AcceptedPurchase(ctx, scope, 11, "discord-1", good); err != nil || res != nil {
		t.Fatalf("no verified link: %+v %v, want no accepted order", res, err)
	}
	if len(store.asked) != asked {
		t.Fatalf("the store was asked for a request that cannot name an order (%d more times)", len(store.asked)-asked)
	}

	// A lookup that fails is an error, never "no order": the caller must not go on to say nothing was bought.
	boom := errors.New("database unavailable")
	id.err = boom
	if res, err := svc.AcceptedPurchase(ctx, scope, 11, "discord-1", good); !errors.Is(err, boom) || res != nil {
		t.Fatalf("identity lookup failed: %+v %v", res, err)
	}
	id.err = nil
	store.found, store.err = nil, boom
	if res, err := svc.AcceptedPurchase(ctx, scope, 11, "discord-1", good); !errors.Is(err, boom) || res != nil {
		t.Fatalf("store lookup failed: %+v %v", res, err)
	}

	// A store that cannot be asked (an older or a test store) means "no accepted order known".
	plain, _, _, _ := newSvc()
	if res, err := plain.AcceptedPurchase(ctx, scope, 11, "discord-1", good); err != nil || res != nil {
		t.Fatalf("store without the lookup: %+v %v", res, err)
	}
}
