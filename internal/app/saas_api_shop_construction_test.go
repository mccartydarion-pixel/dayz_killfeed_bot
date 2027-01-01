package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/featureflags"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

type constructionFlagStore map[int64]bool

func (s constructionFlagStore) ListOverrides(context.Context) ([]featureflags.Override, error) {
	out := []featureflags.Override{}
	for id, v := range s {
		out = append(out, featureflags.Override{InstallationID: id, Flag: featureflags.ConstructionShop, Enabled: v})
	}
	return out, nil
}

func (constructionFlagStore) ServerInstallations(context.Context) (map[int64]int64, error) {
	return map[int64]int64{}, nil
}

// The department is off unless the platform owner switched it on for that very installation.
func TestConstructionShopFlagDefaultsOff(t *testing.T) {
	a := &App{}
	if a.constructionShopEnabled(7) {
		t.Fatal("no resolver: off")
	}
	a.FeatureFlags = featureflags.New(constructionFlagStore{7: true, 8: false}, time.Hour)
	if err := a.FeatureFlags.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Owner access to an installation does not switch the department on.
	a.FeatureFlags.SetOwnerInstallations(func(int64) bool { return true })
	for id, want := range map[int64]bool{7: true, 8: false, 9: false, 0: false} {
		if got := a.constructionShopEnabled(id); got != want {
			t.Errorf("installation %d: %v, want %v", id, got, want)
		}
	}
	if featureflags.OwnerDefaultOn(featureflags.ConstructionShop) || !featureflags.Known(featureflags.ConstructionShop) {
		t.Fatal("construction_shop is a known flag that owner access does not switch on")
	}
	if httpStatusForCode[codeShopDepartmentUnavailable] != http.StatusNotFound || httpStatusForCode[codePriceChanged] != http.StatusConflict {
		t.Fatal("status of the department's error codes")
	}
}

func TestDecodeConstructionOrder(t *testing.T) {
	req, code, _ := decodeConstructionOrder([]byte(`{"lines":[{"productId":9,"quantity":2},{"productId":3,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":1850}`))
	if code != "" || len(req.Lines) != 2 || req.Lines[0].ProductID != 9 || req.Lines[0].Quantity != 2 || req.IdempotencyKey != "order-key-1" || req.ExpectedTotalPoints != 1850 {
		t.Fatalf("a well-formed order: %+v %s", req, code)
	}
	if req.DeliveryPreference != repository.DeliveryPreferenceLogout || req.PurchasePosition != nil {
		t.Fatalf("an order without a preference is LOGOUT_POSITION: %+v", req)
	}
	for body, want := range map[string]string{
		`{"lines":[{"productId":1,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5,"deliveryPreference":"PURCHASE_POSITION"}`: repository.DeliveryPreferencePurchase,
		`{"lines":[{"productId":1,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5,"deliveryPreference":"LOGOUT_POSITION"}`:   repository.DeliveryPreferenceLogout,
		`{"lines":[{"productId":1,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5,"deliveryPreference":null}`:                repository.DeliveryPreferenceLogout,
	} {
		if req, code, _ := decodeConstructionOrder([]byte(body)); code != "" || req.DeliveryPreference != want || req.PurchasePosition != nil {
			t.Errorf("%s: %+v %s", body, req, code)
		}
	}
	many := make([]string, 0, maxConstructionBodyLines+1)
	for i := 0; i <= maxConstructionBodyLines; i++ {
		many = append(many, fmt.Sprintf(`{"productId":%d,"quantity":1}`, i+1))
	}
	for name, tc := range map[string]struct{ body, code string }{
		"unknown key":             {`{"lines":[{"productId":1,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5,"pricePoints":1}`, codeInvalidRequest},
		"unknown key in a line":   {`{"lines":[{"productId":1,"quantity":1,"unitPricePoints":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5}`, codeInvalidRequest},
		"a client-sent total":     {`{"lines":[{"productId":1,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5,"totalPoints":1}`, codeInvalidRequest},
		"a client-sent player":    {`{"lines":[{"productId":1,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5,"playerId":2}`, codeInvalidRequest},
		"trailing document":       {`{"lines":[{"productId":1,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5}{}`, codeInvalidRequest},
		"an array":                {`[]`, codeInvalidRequest},
		"not json":                {`lines=1`, codeInvalidRequest},
		"empty":                   {``, codeInvalidRequest},
		"fractional quantity":     {`{"lines":[{"productId":1,"quantity":1.5}],"idempotencyKey":"order-key-1","expectedTotalPoints":5}`, codeInvalidQuantity},
		"exponent quantity":       {`{"lines":[{"productId":1,"quantity":1e2}],"idempotencyKey":"order-key-1","expectedTotalPoints":5}`, codeInvalidQuantity},
		"overflowing quantity":    {`{"lines":[{"productId":1,"quantity":99999999999999999999}],"idempotencyKey":"order-key-1","expectedTotalPoints":5}`, codeInvalidQuantity},
		"missing quantity":        {`{"lines":[{"productId":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5}`, codeInvalidQuantity},
		"product id zero":         {`{"lines":[{"productId":0,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5}`, codeInvalidRequest},
		"product id negative":     {`{"lines":[{"productId":-3,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5}`, codeInvalidRequest},
		"product id fractional":   {`{"lines":[{"productId":1.2,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5}`, codeInvalidRequest},
		"missing expected total":  {`{"lines":[{"productId":1,"quantity":1}],"idempotencyKey":"order-key-1"}`, codeInvalidRequest},
		"expected total zero":     {`{"lines":[{"productId":1,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":0}`, codeInvalidRequest},
		"expected total float":    {`{"lines":[{"productId":1,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5.5}`, codeInvalidRequest},
		"unknown preference":      {`{"lines":[{"productId":1,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5,"deliveryPreference":"NEAREST_ROAD"}`, codeInvalidRequest},
		"empty preference":        {`{"lines":[{"productId":1,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5,"deliveryPreference":""}`, codeInvalidRequest},
		"lower-case preference":   {`{"lines":[{"productId":1,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5,"deliveryPreference":"purchase_position"}`, codeInvalidRequest},
		"numeric preference":      {`{"lines":[{"productId":1,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5,"deliveryPreference":1}`, codeInvalidRequest},
		"a client-sent position":  {`{"lines":[{"productId":1,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5,"deliveryPreference":"PURCHASE_POSITION","purchasePosition":{"x":1,"z":2}}`, codeInvalidRequest},
		"client-sent coordinates": {`{"lines":[{"productId":1,"quantity":1}],"idempotencyKey":"order-key-1","expectedTotalPoints":5,"deliveryPreference":"PURCHASE_POSITION","x":1,"z":2,"y":3}`, codeInvalidRequest},
		"far too many lines":      {`{"lines":[` + strings.Join(many, ",") + `],"idempotencyKey":"order-key-1","expectedTotalPoints":5}`, codeInvalidRequest},
	} {
		if _, code, msg := decodeConstructionOrder([]byte(tc.body)); code != tc.code || msg == "" {
			t.Errorf("%s: code %q (%s), want %q", name, code, msg, tc.code)
		}
	}
	// Quantities out of range but whole are left to the cart validation (one place, one message).
	if req, code, _ := decodeConstructionOrder([]byte(`{"lines":[{"productId":1,"quantity":0}],"idempotencyKey":"k","expectedTotalPoints":5}`)); code != "" || req.Lines[0].Quantity != 0 {
		t.Fatalf("whole numbers decode: %+v %s", req, code)
	}
}

func TestConstructionFailedMapsPriceChangedWithAQuote(t *testing.T) {
	rec := httptest.NewRecorder()
	constructionFailed(rec, "order", &repository.ShopPriceChangedError{Quote: repository.CartQuote{
		Lines:       []repository.CartQuoteLine{{ProductID: 4, SKU: "construction-nails", Name: "Box of Nails", ClassName: "NailBox", UnitPricePoints: 800, Quantity: 2, LineTotalPoints: 1600}},
		TotalPoints: 1600, Balance: 5000}})
	body := rec.Body.String()
	if rec.Code != http.StatusConflict || !strings.Contains(body, `"code":"PRICE_CHANGED"`) || !strings.Contains(body, `"totalPoints":1600`) || !strings.Contains(body, `"balanceAfter":3400`) {
		t.Fatalf("PRICE_CHANGED: %d %s", rec.Code, body)
	}
	if strings.Contains(body, "NailBox") || strings.Contains(body, "className") {
		t.Fatalf("a quote does not expose the class name: %s", body)
	}
	rec = httptest.NewRecorder()
	constructionFailed(rec, "order", repository.ErrShopCartQuantity)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), codeInvalidQuantity) {
		t.Fatalf("over the order cap: %d %s", rec.Code, rec.Body.String())
	}
	if v := shopImageVersion("shop/products/1/2/3/0123456789abcdef0123456789abcdef.png"); v != "0123456789abcdef0123456789abcdef" || shopImageVersion("") != "" {
		t.Fatalf("image version: %q", v)
	}
}
