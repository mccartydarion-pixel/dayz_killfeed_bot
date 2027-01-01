package construction

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/yourname/dayz-killfeed/internal/economy"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/shop"
)

// The department is exactly these twelve SKUs, each standing for exactly this DayZ class.
func TestDefinitionIsTheTwelveFixedItems(t *testing.T) {
	want := []struct {
		sku, name, category, class string
		price                      int64
	}{
		{"construction-nails", "Box of Nails", "Materials", "NailBox", 750},
		{"construction-planks", "Wooden Planks", "Materials", "WoodenPlank", 400},
		{"construction-sheet-metal", "Metal Sheets", "Materials", "MetalPlate", 600},
		{"construction-wire", "Metal Wire", "Materials", "MetalWire", 350},
		{"construction-hatchet", "Hatchet", "Tools", "Hatchet", 450},
		{"construction-hammer", "Hammer", "Tools", "Hammer", 350},
		{"construction-pliers", "Pliers", "Tools", "Pliers", 400},
		{"construction-shovel", "Shovel", "Tools", "Shovel", 500},
		{"construction-hand-saw", "Hand Saw", "Tools", "HandSaw", 450},
		{"construction-hacksaw", "Hacksaw", "Tools", "Hacksaw", 450},
		{"construction-sharpening-stone", "Sharpening Stone", "Tools", "Whetstone", 300},
		{"construction-digital-code-lock", "Digital Code Lock", "Security", "DigitalCodeLock", 2500},
	}
	got := Items()
	if len(got) != 12 || len(got) != len(want) {
		t.Fatalf("the department has %d items, want 12", len(got))
	}
	// The same shapes the database checks (migration 0167 and 0101).
	skuRe := regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}$`)
	classRe := regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{1,63}$`)
	cats := map[string]bool{}
	for _, c := range Categories() {
		cats[c.Name] = true
	}
	if len(cats) != 3 || !cats[CategoryMaterials] || !cats[CategoryTools] || !cats[CategorySecurity] {
		t.Fatalf("categories: %v", cats)
	}
	seen := map[string]bool{}
	for i, w := range want {
		it := got[i]
		if it.SKU != w.sku || it.Name != w.name || it.Category != w.category || it.ClassName != w.class || it.PricePoints != w.price {
			t.Errorf("item %d = %+v, want %+v", i, it, w)
		}
		if seen[it.SKU] || !skuRe.MatchString(it.SKU) || !classRe.MatchString(it.ClassName) || !cats[it.Category] {
			t.Errorf("item %s: duplicate or malformed", it.SKU)
		}
		seen[it.SKU] = true
		if it.Description == "" || it.UnitLabel == "" || len(it.UnitLabel) > 60 || len(it.Name) > 80 || it.PricePoints < 1 || it.PricePoints > shop.MaxPricePoints {
			t.Errorf("item %s: texts or price out of range", it.SKU)
		}
	}
	// A caller cannot change the definition through the copies.
	got[0].ClassName = "M4A1"
	if c, _ := ClassFor("construction-nails"); c != "NailBox" {
		t.Fatal("Items must return a copy")
	}
	cs, ps := seeds()
	if len(cs) != 3 || len(ps) != 12 {
		t.Fatalf("seeds: %d categories, %d products", len(cs), len(ps))
	}
	for _, p := range ps {
		if p.MaxOrderQuantity != DefaultMaxOrderQuantity || !Allowed(p.SKU, p.ClassName) {
			t.Errorf("seed %s: %+v", p.SKU, p)
		}
	}
}

func TestAllowlistRefusesEverythingButTheExactClass(t *testing.T) {
	for _, it := range Items() {
		if !Allowed(it.SKU, it.ClassName) {
			t.Errorf("%s must allow its own class", it.SKU)
		}
	}
	for _, c := range []struct{ sku, class string }{
		{"construction-nails", "M4A1"},               // a weapon
		{"construction-nails", "AKM"},                //
		{"construction-nails", "nailbox"},            // case matters
		{"construction-nails", "NailBox "},           // no trimming
		{"construction-nails", ""},                   //
		{"construction-nails", "Hammer"},             // another department item's class
		{"construction-hammer", "NailBox"},           //
		{"construction-m4", "M4A1"},                  // a SKU outside the department
		{"", "NailBox"},                              //
		{"CONSTRUCTION-NAILS", "NailBox"},            //
		{"construction-digital-code-lock", "M4A1"},   //
		{"construction-nails", "NailBox;DROP TABLE"}, //
	} {
		if Allowed(c.sku, c.class) {
			t.Errorf("Allowed(%q, %q) must be false", c.sku, c.class)
		}
	}
	if _, ok := ClassFor("construction-m4"); ok {
		t.Fatal("an unknown SKU has no class")
	}
}

func TestCanonicalCartValidatesAndSorts(t *testing.T) {
	got, err := CanonicalCart([]Line{{9, 2}, {3, 1}, {7, 100}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != (repository.CartLine{ProductID: 3, Quantity: 1}) || got[1].ProductID != 7 || got[2].ProductID != 9 {
		t.Fatalf("canonical order is ascending product id: %+v", got)
	}
	twelve, thirteen := []Line{}, []Line{}
	for i := 1; i <= 13; i++ {
		if i <= 12 {
			twelve = append(twelve, Line{int64(i), 1})
		}
		thirteen = append(thirteen, Line{int64(i), 1})
	}
	if _, err := CanonicalCart(twelve); err != nil {
		t.Fatalf("twelve lines are allowed: %v", err)
	}
	for _, c := range []struct {
		name  string
		lines []Line
		want  error
	}{
		{"nil", nil, ErrCartEmpty},
		{"empty", []Line{}, ErrCartEmpty},
		{"thirteen", thirteen, ErrCartTooManyLines},
		{"duplicate", []Line{{1, 1}, {2, 1}, {1, 3}}, ErrCartDuplicateLine},
		{"zero quantity", []Line{{1, 0}}, ErrCartQuantity},
		{"negative quantity", []Line{{1, -1}}, ErrCartQuantity},
		{"oversized quantity", []Line{{1, 101}}, ErrCartQuantity},
		{"huge quantity", []Line{{1, 1 << 30}}, ErrCartQuantity},
		{"zero product", []Line{{0, 1}}, ErrCartProduct},
		{"negative product", []Line{{-4, 1}}, ErrCartProduct},
	} {
		if _, err := CanonicalCart(c.lines); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
}

func TestCartHashIsTheCanonicalCart(t *testing.T) {
	a, _ := CanonicalCart([]Line{{9, 2}, {3, 1}})
	b, _ := CanonicalCart([]Line{{3, 1}, {9, 2}})
	ha, hb := CartHash(Department, a), CartHash(Department, b)
	if ha != hb {
		t.Fatal("the order lines arrive in must not matter")
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(ha) {
		t.Fatalf("not a sha256 hex digest: %q", ha)
	}
	// Pinned: the digest is stored with every order, so its input must never change.
	// sha256("cart.v1|construction|3:1|9:2")
	if want := "76e77f9c76d4f83256c180a08b1e09f90150696b412d418d84e15025158aa86d"; ha != want {
		t.Fatalf("the digest of a stored cart changed: %s, want %s", ha, want)
	}
	for name, other := range map[string][]Line{
		"another quantity":          {{3, 1}, {9, 3}},
		"another product":           {{3, 1}, {8, 2}},
		"one line fewer":            {{3, 1}},
		"one line more":             {{3, 1}, {9, 2}, {10, 1}},
		"quantities swapped":        {{3, 2}, {9, 1}},
		"digits moved across lines": {{39, 1}, {2, 1}},
	} {
		c, err := CanonicalCart(other)
		if err != nil {
			t.Fatal(err)
		}
		if CartHash(Department, c) == ha {
			t.Errorf("%s must be a different cart", name)
		}
	}
	if CartHash("other", a) == ha {
		t.Fatal("the department is part of the digest")
	}
	// 1:23 and 12:3 must not collide.
	x, _ := CanonicalCart([]Line{{1, 23}})
	y, _ := CanonicalCart([]Line{{12, 3}})
	if CartHash(Department, x) == CartHash(Department, y) {
		t.Fatal("line encoding is ambiguous")
	}
}

func validProduct() repository.ShopProduct {
	stock, max := int64(5), 20
	return repository.ShopProduct{ID: 1, Name: "Hammer", PricePoints: 350, ProductType: shop.TypeItem, DeliveryType: shop.DeliveryManual, DeliveryPolicy: shop.PolicyManualPickup,
		StockMode: shop.StockFinite, StockQuantity: &stock, MaxOrderQuantity: &max, Department: Department, SKU: "construction-hammer", ClassName: "Hammer", IsActive: true, CategoryActive: true}
}

func TestValidateProduct(t *testing.T) {
	if err := ValidateProduct(validProduct()); err != nil {
		t.Fatalf("a seeded product is valid: %v", err)
	}
	intp := func(v int) *int { return &v }
	i64 := func(v int64) *int64 { return &v }
	for name, c := range map[string]struct {
		mutate func(p *repository.ShopProduct)
		field  string
	}{
		"price zero":             {func(p *repository.ShopProduct) { p.PricePoints = 0 }, "pricePoints"},
		"price negative":         {func(p *repository.ShopProduct) { p.PricePoints = -5 }, "pricePoints"},
		"price too high":         {func(p *repository.ShopProduct) { p.PricePoints = shop.MaxPricePoints + 1 }, "pricePoints"},
		"max order zero":         {func(p *repository.ShopProduct) { p.MaxOrderQuantity = intp(0) }, "maxOrderQuantity"},
		"max order too high":     {func(p *repository.ShopProduct) { p.MaxOrderQuantity = intp(101) }, "maxOrderQuantity"},
		"purchase limit zero":    {func(p *repository.ShopProduct) { p.PurchaseLimit = intp(0) }, "purchaseLimit"},
		"negative stock":         {func(p *repository.ShopProduct) { p.StockQuantity = i64(-1) }, "stockQuantity"},
		"finite without stock":   {func(p *repository.ShopProduct) { p.StockQuantity = nil }, "stockQuantity"},
		"unknown stock mode":     {func(p *repository.ShopProduct) { p.StockMode = "SOME" }, "stockMode"},
		"long alt text":          {func(p *repository.ShopProduct) { p.ImageAlt = strings.Repeat("a", 201) }, "imageAlt"},
		"long unavailable text":  {func(p *repository.ShopProduct) { p.UnavailableReason = strings.Repeat("a", 201) }, "unavailableReason"},
		"long description":       {func(p *repository.ShopProduct) { p.Description = strings.Repeat("a", 1001) }, "description"},
		"sort order":             {func(p *repository.ShopProduct) { p.SortOrder = 10001 }, "sortOrder"},
		"a weapon class":         {func(p *repository.ShopProduct) { p.ClassName = "M4A1" }, "product"},
		"another item's class":   {func(p *repository.ShopProduct) { p.ClassName = "NailBox" }, "product"},
		"not the department":     {func(p *repository.ShopProduct) { p.Department = "" }, "product"},
		"not an item":            {func(p *repository.ShopProduct) { p.ProductType = shop.TypeVehicle }, "product"},
		"a coordinate delivery":  {func(p *repository.ShopProduct) { p.DeliveryPolicy = shop.PolicyManualCoordinate }, "product"},
		"a sku outside the list": {func(p *repository.ShopProduct) { p.SKU = "construction-m4" }, "product"},
	} {
		p := validProduct()
		c.mutate(&p)
		var ve *shop.ValidationError
		if err := ValidateProduct(p); !errors.As(err, &ve) || ve.Issues[c.field] == "" {
			t.Errorf("%s: want an issue on %s, got %v", name, c.field, err)
		}
	}
	unlimited := validProduct()
	unlimited.StockMode, unlimited.StockQuantity, unlimited.MaxOrderQuantity = shop.StockUnlimited, nil, nil
	if err := ValidateProduct(unlimited); err != nil {
		t.Fatalf("unlimited stock without an order cap is valid: %v", err)
	}
}

func TestAvailabilityAndEffectiveMaxOrderQuantity(t *testing.T) {
	p := validProduct()
	if !Available(p) || EffectiveMaxOrderQuantity(p, 0) != 20 {
		t.Fatalf("available, cap 20: %v %d", Available(p), EffectiveMaxOrderQuantity(p, 0))
	}
	limit := 5
	p.PurchaseLimit = &limit
	for bought, want := range map[int64]int{0: 5, 3: 2, 5: 0, 9: 0} {
		if got := EffectiveMaxOrderQuantity(p, bought); got != want {
			t.Errorf("limit 5, bought %d: %d, want %d", bought, got, want)
		}
	}
	p.PurchaseLimit, p.MaxOrderQuantity = nil, nil
	if got := EffectiveMaxOrderQuantity(p, 0); got != MaxLineQuantity {
		t.Fatalf("no cap of its own: %d", got)
	}
	// The cap never reflects the stock level (players do not see it).
	one := int64(1)
	p.StockQuantity = &one
	if got := EffectiveMaxOrderQuantity(p, 0); got != MaxLineQuantity {
		t.Fatalf("stock must not leak through the cap: %d", got)
	}
	for name, mutate := range map[string]func(p *repository.ShopProduct){
		"switched off":       func(p *repository.ShopProduct) { p.IsActive = false },
		"category off":       func(p *repository.ShopProduct) { p.CategoryActive = false },
		"marked unavailable": func(p *repository.ShopProduct) { p.UnavailableReason = "Back on Friday" },
		"out of stock":       func(p *repository.ShopProduct) { z := int64(0); p.StockQuantity = &z },
		"tampered class":     func(p *repository.ShopProduct) { p.ClassName = "M4A1" },
	} {
		q := validProduct()
		mutate(&q)
		if Available(q) {
			t.Errorf("%s must not be available", name)
		}
	}
}

// --- service ----------------------------------------------------------------------------------------

type fakeStore struct {
	Store
	bought, quoted *repository.CartParams
	result         *repository.PurchaseResult
	err            error
	patch          *repository.DepartmentProductPatch
}

func (f *fakeStore) CartPurchase(_ context.Context, p repository.CartParams) (*repository.PurchaseResult, error) {
	f.bought = &p
	return f.result, f.err
}

func (f *fakeStore) CartQuote(_ context.Context, p repository.CartParams) (*repository.CartQuote, error) {
	f.quoted = &p
	return &repository.CartQuote{}, f.err
}

func (f *fakeStore) AcceptedCartOrder(_ context.Context, p repository.CartParams) (*repository.PurchaseResult, error) {
	f.bought = &p
	return f.result, f.err
}

func (f *fakeStore) UpdateDepartmentProduct(_ context.Context, _, _ int64, _ string, _ int64, p repository.DepartmentProductPatch, _ func(repository.ShopProduct) error) (*repository.ShopProduct, *repository.ShopProduct, error) {
	f.patch = &p
	return &repository.ShopProduct{}, &repository.ShopProduct{}, nil
}

type fakeIdentity struct {
	account economy.Account
	err     error
	calls   int
}

func (f *fakeIdentity) Me(context.Context, repository.EconomyScope, string) (economy.Account, error) {
	f.calls++
	return f.account, f.err
}

type fakeAnnouncer struct{ events []economy.Event }

func (f *fakeAnnouncer) Announce(e economy.Event) { f.events = append(f.events, e) }

var okScope = repository.EconomyScope{OrganizationID: 1, InstallationID: 2, GuildID: 3, ServerID: 4, Status: "READY"}

func TestOrderValidatesBeforeAnythingIsBought(t *testing.T) {
	good := OrderRequest{Lines: []Line{{5, 2}}, IdempotencyKey: "order-key-1", ExpectedTotalPoints: 700}
	for name, c := range map[string]struct {
		mutate func(r *OrderRequest, s *repository.EconomyScope)
		want   error
	}{
		"empty cart":        {func(r *OrderRequest, _ *repository.EconomyScope) { r.Lines = nil }, ErrCartEmpty},
		"duplicate line":    {func(r *OrderRequest, _ *repository.EconomyScope) { r.Lines = []Line{{5, 1}, {5, 1}} }, ErrCartDuplicateLine},
		"zero quantity":     {func(r *OrderRequest, _ *repository.EconomyScope) { r.Lines = []Line{{5, 0}} }, ErrCartQuantity},
		"short key":         {func(r *OrderRequest, _ *repository.EconomyScope) { r.IdempotencyKey = "short" }, shop.ErrInvalidKey},
		"key with a space":  {func(r *OrderRequest, _ *repository.EconomyScope) { r.IdempotencyKey = "order key 1" }, shop.ErrInvalidKey},
		"no expected total": {func(r *OrderRequest, _ *repository.EconomyScope) { r.ExpectedTotalPoints = 0 }, ErrExpectedTotal},
		"negative total":    {func(r *OrderRequest, _ *repository.EconomyScope) { r.ExpectedTotalPoints = -700 }, ErrExpectedTotal},
		"absurd total": {func(r *OrderRequest, _ *repository.EconomyScope) {
			r.ExpectedTotalPoints = repository.MaxLedgerAmount + 1
		}, ErrExpectedTotal},
		"suspended":      {func(_ *OrderRequest, s *repository.EconomyScope) { s.Status = "SUSPENDED" }, economy.ErrSuspended},
		"no game server": {func(_ *OrderRequest, s *repository.EconomyScope) { s.ServerID = 0 }, economy.ErrNoServer},
	} {
		store, id := &fakeStore{}, &fakeIdentity{account: economy.Account{AccountID: 77}}
		req, scope := good, okScope
		c.mutate(&req, &scope)
		if _, err := NewService(store, id, nil).Order(context.Background(), scope, 9, "discord-1", req); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
		if store.bought != nil || id.calls != 0 {
			t.Errorf("%s: nothing may be read or bought for a request that is refused on its shape", name)
		}
	}
	// No verified link: the identity error, nothing bought.
	store, id := &fakeStore{}, &fakeIdentity{err: economy.ErrIdentityRequired}
	if _, err := NewService(store, id, nil).Order(context.Background(), okScope, 9, "discord-1", good); !errors.Is(err, economy.ErrIdentityRequired) || store.bought != nil {
		t.Fatalf("an order needs a verified link: %v", err)
	}
}

func TestOrderSendsTheCanonicalCartAndAnnouncesOnce(t *testing.T) {
	store := &fakeStore{result: &repository.PurchaseResult{Purchase: repository.ShopPurchase{ID: 40, TotalPoints: 1550}, BalanceAfter: 450, PlayerName: "Builder", ItemName: "Hammer +1 more"}}
	id, ann := &fakeIdentity{account: economy.Account{AccountID: 77}}, &fakeAnnouncer{}
	svc := NewService(store, id, ann)
	req := OrderRequest{Lines: []Line{{9, 2}, {3, 1}}, IdempotencyKey: "  order-key-1  ", ExpectedTotalPoints: 1550}
	if _, err := svc.Order(context.Background(), okScope, 9, "discord-1", req); err != nil {
		t.Fatal(err)
	}
	p := store.bought
	canonical, _ := CanonicalCart(req.Lines)
	if p == nil || len(p.Lines) != 2 || p.Lines[0].ProductID != 3 || p.Lines[1].ProductID != 9 || p.CartSHA256 != CartHash(Department, canonical) {
		t.Fatalf("the repository gets the canonical cart and its digest: %+v", p)
	}
	if p.Department != Department || p.IdempotencyKey != "order-key-1" || p.ExpectedTotalPoints != 1550 || p.PlayerID != 77 || p.UserID != 9 || p.ActorDiscordID != "discord-1" ||
		p.OrganizationID != 1 || p.InstallationID != 2 || p.GuildID != 3 || p.ServerID != 4 || p.DefaultMaxOrderQuantity != MaxLineQuantity {
		t.Fatalf("cart params: %+v", p)
	}
	if p.AllowClass == nil || !p.AllowClass("construction-hammer", "Hammer") || p.AllowClass("construction-hammer", "M4A1") {
		t.Fatal("the order carries the allowlist")
	}
	if len(ann.events) != 1 || ann.events[0].Type != economy.TypeShopPurchase || ann.events[0].Credit || ann.events[0].Amount != 1550 || ann.events[0].BalanceAfter != 450 || ann.events[0].Item != "Hammer +1 more" {
		t.Fatalf("one announcement after the commit: %+v", ann.events)
	}
	// A replay is not announced.
	store.result.Duplicate = true
	if _, err := svc.Order(context.Background(), okScope, 9, "discord-1", req); err != nil || len(ann.events) != 1 {
		t.Fatalf("a replay must not be announced: %v %d", err, len(ann.events))
	}
	// A refused order is not announced either.
	store.err = repository.ErrInsufficientFunds
	if _, err := svc.Order(context.Background(), okScope, 9, "discord-1", req); !errors.Is(err, repository.ErrInsufficientFunds) || len(ann.events) != 1 {
		t.Fatalf("a refused order must not be announced: %v %d", err, len(ann.events))
	}
}

// The delivery preference is bound into the digest an order is replayed under: the default keeps
// the cart's own digest (so every order placed before preferences existed still replays), and
// PURCHASE_POSITION is a different order.
func TestOrderHashBindsTheDeliveryPreference(t *testing.T) {
	canonical, _ := CanonicalCart([]Line{{9, 2}, {3, 1}})
	cart := CartHash(Department, canonical)
	if OrderHash(Department, canonical, "") != cart || OrderHash(Department, canonical, repository.DeliveryPreferenceLogout) != cart {
		t.Fatal("the default preference must keep the cart digest")
	}
	purchase := OrderHash(Department, canonical, repository.DeliveryPreferencePurchase)
	if purchase == cart || len(purchase) != 64 {
		t.Fatalf("PURCHASE_POSITION must be another digest: %s", purchase)
	}
	other, _ := CanonicalCart([]Line{{9, 2}, {3, 2}})
	if OrderHash(Department, other, repository.DeliveryPreferencePurchase) == purchase {
		t.Fatal("the digest no longer depends on the cart")
	}

	store, id := &fakeStore{result: &repository.PurchaseResult{}}, &fakeIdentity{account: economy.Account{AccountID: 77}}
	svc := NewService(store, id, nil)
	fixed := &repository.ShopPurchasePosition{X: 1, Z: 2, AltitudeY: 3, SourceFile: "a.ADM", SourceOffset: 4}
	req := OrderRequest{Lines: []Line{{9, 2}, {3, 1}}, IdempotencyKey: "order-key-1", ExpectedTotalPoints: 1550, DeliveryPreference: repository.DeliveryPreferencePurchase, PurchasePosition: fixed}
	if _, err := svc.Order(context.Background(), okScope, 9, "d", req); err != nil || store.bought.CartSHA256 != purchase ||
		store.bought.DeliveryPreference != repository.DeliveryPreferencePurchase || store.bought.PurchasePosition != fixed {
		t.Fatalf("PURCHASE_POSITION order: %v %+v", err, store.bought)
	}
	// A position is stored with PURCHASE_POSITION only, and no preference is LOGOUT_POSITION.
	for _, preference := range []string{"", repository.DeliveryPreferenceLogout} {
		req.DeliveryPreference = preference
		if _, err := svc.Order(context.Background(), okScope, 9, "d", req); err != nil || store.bought.CartSHA256 != cart ||
			store.bought.DeliveryPreference != repository.DeliveryPreferenceLogout || store.bought.PurchasePosition != nil {
			t.Fatalf("preference %q: %v %+v", preference, err, store.bought)
		}
	}
	store.bought = nil
	req.DeliveryPreference = "NEAREST_ROAD"
	if _, err := svc.Order(context.Background(), okScope, 9, "d", req); !errors.Is(err, ErrDeliveryPreference) || store.bought != nil {
		t.Fatalf("an unknown preference: %v", err)
	}
	if res, err := svc.AcceptedOrder(context.Background(), okScope, 9, "d", req); res != nil || err != nil {
		t.Fatalf("an unknown preference is no accepted order: %v %v", res, err)
	}
}

func TestQuoteAndAcceptedOrder(t *testing.T) {
	store, id := &fakeStore{}, &fakeIdentity{account: economy.Account{AccountID: 77}}
	svc := NewService(store, id, nil)
	if _, err := svc.Quote(context.Background(), okScope, 9, "d", []Line{{4, 1}, {2, 3}}); err != nil || store.quoted == nil || store.quoted.Lines[0].ProductID != 2 || store.quoted.AllowClass == nil {
		t.Fatalf("quote: %v %+v", err, store.quoted)
	}
	if _, err := svc.Quote(context.Background(), okScope, 9, "d", []Line{{4, 1}, {4, 3}}); !errors.Is(err, ErrCartDuplicateLine) {
		t.Fatalf("a quote validates the cart: %v", err)
	}
	// A suspended installation can still be quoted (a read); only the order is refused.
	suspended := okScope
	suspended.Status = "SUSPENDED"
	if _, err := svc.Quote(context.Background(), suspended, 9, "d", []Line{{4, 1}}); err != nil {
		t.Fatalf("a quote is a read: %v", err)
	}
	// AcceptedOrder: nil, without an error, for anything that is not a well-formed repeat.
	store.bought = nil
	for name, req := range map[string]OrderRequest{
		"bad key":   {Lines: []Line{{4, 1}}, IdempotencyKey: "x", ExpectedTotalPoints: 5},
		"bad cart":  {Lines: []Line{{4, 0}}, IdempotencyKey: "order-key-1", ExpectedTotalPoints: 5},
		"bad total": {Lines: []Line{{4, 1}}, IdempotencyKey: "order-key-1"},
	} {
		if res, err := svc.AcceptedOrder(context.Background(), okScope, 9, "d", req); res != nil || err != nil || store.bought != nil {
			t.Errorf("%s: %v %v", name, res, err)
		}
	}
	unlinked := NewService(store, &fakeIdentity{err: economy.ErrIdentityRequired}, nil)
	if res, err := unlinked.AcceptedOrder(context.Background(), okScope, 9, "d", OrderRequest{Lines: []Line{{4, 1}}, IdempotencyKey: "order-key-1", ExpectedTotalPoints: 5}); res != nil || err != nil {
		t.Fatalf("no link: no accepted order, no error: %v %v", res, err)
	}
	store.result = &repository.PurchaseResult{Duplicate: true}
	if res, err := svc.AcceptedOrder(context.Background(), suspended, 9, "d", OrderRequest{Lines: []Line{{4, 1}}, IdempotencyKey: "order-key-1", ExpectedTotalPoints: 5}); err != nil || res == nil {
		t.Fatalf("an accepted order is found even when new orders are refused: %v %v", res, err)
	}
}

func TestUpdateProductCleansTextAndMapsNull(t *testing.T) {
	store := &fakeStore{}
	svc := NewService(store, &fakeIdentity{}, nil)
	desc, alt, reason, mode := "  Line one\x00\nLine two  ", " A  hammer\ton a bench ", " Back\nFriday ", " finite "
	in := Update{Description: &desc, ImageAlt: &alt, UnavailableReason: &reason, StockMode: &mode}
	in.PurchaseLimit.Set, in.PurchaseLimit.Null = true, true
	in.MaxOrderQuantity.Set, in.MaxOrderQuantity.Value = true, 7
	if _, _, err := svc.UpdateProduct(context.Background(), okScope, 5, in); err != nil {
		t.Fatal(err)
	}
	p := store.patch
	if *p.Description != "Line one\nLine two" || *p.ImageAlt != "A hammer on a bench" || *p.UnavailableReason != "Back Friday" || *p.StockMode != "FINITE" {
		t.Fatalf("cleaned texts: %q %q %q %q", *p.Description, *p.ImageAlt, *p.UnavailableReason, *p.StockMode)
	}
	if !p.ClearPurchaseLimit || p.PurchaseLimit != nil || p.ClearMaxOrderQuantity || p.MaxOrderQuantity == nil || *p.MaxOrderQuantity != 7 {
		t.Fatalf("null clears, a value sets: %+v", p)
	}
	if p.PricePoints != nil || p.IsActive != nil || p.SortOrder != nil || p.StockQuantity != nil {
		t.Fatalf("absent fields stay absent: %+v", p)
	}
}
