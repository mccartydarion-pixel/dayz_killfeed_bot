package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/yourname/dayz-killfeed/internal/assetstore"
	"github.com/yourname/dayz-killfeed/internal/economy"
	"github.com/yourname/dayz-killfeed/internal/featureflags"
	"github.com/yourname/dayz-killfeed/internal/logoimage"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/shop"
	"github.com/yourname/dayz-killfeed/internal/shop/construction"
)

// Shop department "Construction & Base Supplies" (docs/SHOP_CONSTRUCTION.md): twelve fixed items a
// player buys as ONE cart order with Champion Points and staff hand over in game.
//
// Every route here is behind the per-installation feature flag construction_shop (default off):
// without it each one answers 404 SHOP_DEPARTMENT_UNAVAILABLE. The routes use the shop's own chain
// (service auth, acting user, tenant scope, plan gate), its purchase and admin rate limiters and
// its billing pause. The order is placed by repository.ShopRepository.CartPurchase and, once
// placed, is an ordinary shop purchase: history, detail, the buyer's confirmation, fulfilment and
// refund are the existing routes, unchanged. Nothing here writes to a game server.

const (
	codeShopDepartmentUnavailable = "SHOP_DEPARTMENT_UNAVAILABLE"
	codePriceChanged              = "PRICE_CHANGED"

	// shopImageKeyPrefix is the asset-store prefix of department product images. It is not the
	// faction-asset prefix, so the faction orphan sweep never sees these objects.
	shopImageKeyPrefix = "shop/products/"
)

func init() {
	httpStatusForCode[codeShopDepartmentUnavailable] = http.StatusNotFound
	httpStatusForCode[codePriceChanged] = http.StatusConflict
}

func (a *App) registerShopConstructionRoutes(base string) {
	h := a.HTTPServer.Handle
	const dept = "/departments/" + construction.Department
	// Player routes.
	h("GET "+base+dept, a.handleConstructionCatalog)
	h("GET "+base+dept+"/products/{productID}/image", a.handleConstructionImage)
	h("POST "+base+dept+"/quote", a.handleConstructionQuote)
	h("POST "+base+dept+"/orders", a.handleConstructionOrder)
	// Admin routes (organization OWNER/ADMIN).
	h("POST "+base+"/admin"+dept+"/seed", a.handleConstructionSeed)
	h("GET "+base+"/admin"+dept+"/products", a.handleConstructionAdminProducts)
	h("PUT "+base+"/admin"+dept+"/products/{productID}", a.handleConstructionUpdateProduct)
	h("GET "+base+"/admin"+dept+"/products/{productID}/image", a.handleConstructionAdminImage)
	h("POST "+base+"/admin"+dept+"/products/{productID}/image", a.handleConstructionUploadImage)
	h("DELETE "+base+"/admin"+dept+"/products/{productID}/image", a.handleConstructionDeleteImage)
	// Restart delivery of cart orders: the owner's department switch (saas_api_shop_restart_delivery.go).
	h("GET "+base+"/admin"+dept+"/delivery", a.handleConstructionDeliveryGet)
	h("PUT "+base+"/admin"+dept+"/delivery", a.handleConstructionDeliverySet)
}

// constructionShopEnabled is the feature flag for one installation: the platform owner's
// override, else off. There is no environment default and owner access does not switch it on.
func (a *App) constructionShopEnabled(installationID int64) bool {
	if a.FeatureFlags == nil {
		return false
	}
	return a.FeatureFlags.Enabled(installationID, featureflags.ConstructionShop, false)
}

// constructionContext is shopContext plus the department's feature flag. The flag is checked
// after authentication, tenant scope and (for admin routes) the role, so it says nothing to a
// caller who may not use the shop at all.
func (a *App) constructionContext(w http.ResponseWriter, r *http.Request, admin bool) (economyRequest, bool) {
	er, ok := a.shopContext(w, r, admin)
	if !ok {
		return er, false
	}
	if !a.constructionShopEnabled(er.scope.InstallationID) {
		writeSaaSError(w, codeShopDepartmentUnavailable, "this shop department is not available on this server")
		return economyRequest{}, false
	}
	if a.ShopConstruction == nil {
		writeSaaSError(w, codeInternalError, "shop unavailable")
		return economyRequest{}, false
	}
	return er, true
}

// shopAdminAudit writes one admin_audit_log row for a department admin action, best-effort: the
// action has already happened. before/after are small snapshots of ids, numbers and switches -
// never a description, a reason or image bytes.
func (a *App) shopAdminAudit(ctx context.Context, er economyRequest, action, target string, before, after any) {
	if a.AdminAudit == nil {
		return
	}
	entry := repository.AuditEntry{OrganizationID: er.scope.OrganizationID, InstallationID: &er.scope.InstallationID, ActorUserID: &er.user.ID,
		ActorDiscordID: er.user.DiscordUserID, Action: action, Target: target, Result: "ok"}
	if before != nil {
		if b, err := json.Marshal(before); err == nil {
			entry.BeforeState = b
		}
	}
	if after != nil {
		if b, err := json.Marshal(after); err == nil {
			entry.AfterState = b
		}
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := a.AdminAudit.Record(writeCtx, entry); err != nil {
		slog.Warn("component=saas_api", "msg", "audit log write failed", "action", action, "err", err.Error())
	}
}

// constructionFailed maps the department's errors to the stable contract; anything else is a shop
// error (shopFailed).
func constructionFailed(w http.ResponseWriter, what string, err error) {
	var changed *repository.ShopPriceChangedError
	switch {
	case errors.As(err, &changed):
		writePriceChanged(w, changed.Quote)
	case errors.Is(err, construction.ErrCartEmpty):
		writeSaaSError(w, codeInvalidRequest, "lines must hold at least one product")
	case errors.Is(err, construction.ErrCartTooManyLines):
		writeSaaSError(w, codeInvalidRequest, "lines may hold at most 12 different products")
	case errors.Is(err, construction.ErrCartDuplicateLine):
		writeSaaSError(w, codeInvalidRequest, "a product may appear on one line only")
	case errors.Is(err, construction.ErrCartProduct):
		writeSaaSError(w, codeInvalidRequest, "productId must be a positive whole number")
	case errors.Is(err, construction.ErrCartQuantity):
		writeSaaSError(w, codeInvalidQuantity, "quantity must be a whole number from 1 to 100")
	case errors.Is(err, repository.ErrShopCartQuantity):
		writeSaaSError(w, codeInvalidQuantity, "a line asks for more units than one order of that product may hold")
	case errors.Is(err, construction.ErrExpectedTotal):
		writeSaaSError(w, codeInvalidRequest, "expectedTotalPoints must be the positive total the buyer confirmed")
	case errors.Is(err, construction.ErrDeliveryPreference):
		writeSaaSError(w, codeInvalidRequest, msgDeliveryPreference)
	default:
		shopFailed(w, what, err)
	}
}

// --- DTOs (docs/SHOP_CONSTRUCTION.md "Website contract") --------------------------------------------

type constructionCategoryDTO struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	Slug         string `json:"slug"`
	Description  string `json:"description"`
	SortOrder    int    `json:"sortOrder"`
	ProductCount int    `json:"productCount"`
}

type constructionProductDTO struct {
	ID          int64               `json:"id"`
	SKU         string              `json:"sku"`
	Name        string              `json:"name"`
	Description string              `json:"description"`
	UnitLabel   string              `json:"unitLabel"`
	Category    *shopCategoryRefDTO `json:"category"`
	PricePoints int64               `json:"pricePoints"`
	StockState  string              `json:"stockState"`
	// MaxOrderQuantity is the most units this buyer may put in one order (0 = none).
	MaxOrderQuantity int `json:"maxOrderQuantity"`
	// PurchaseLimit is the product's per-player limit in units, null when it has none.
	PurchaseLimit     *int    `json:"purchaseLimit"`
	HasImage          bool    `json:"hasImage"`
	ImageVersion      *string `json:"imageVersion"`
	ImageAlt          string  `json:"imageAlt"`
	Available         bool    `json:"available"`
	UnavailableReason *string `json:"unavailableReason"`
}

type adminConstructionProductDTO struct {
	ID                int64               `json:"id"`
	SKU               string              `json:"sku"`
	Name              string              `json:"name"`
	Description       string              `json:"description"`
	UnitLabel         string              `json:"unitLabel"`
	ClassName         string              `json:"className"`
	Category          *shopCategoryRefDTO `json:"category"`
	PricePoints       int64               `json:"pricePoints"`
	IsActive          bool                `json:"isActive"`
	StockMode         string              `json:"stockMode"`
	StockQuantity     *int64              `json:"stockQuantity"`
	StockState        string              `json:"stockState"`
	PurchaseLimit     *int                `json:"purchaseLimit"`
	MaxOrderQuantity  *int                `json:"maxOrderQuantity"`
	SortOrder         int                 `json:"sortOrder"`
	HasImage          bool                `json:"hasImage"`
	ImageVersion      *string             `json:"imageVersion"`
	ImageAlt          string              `json:"imageAlt"`
	UnavailableReason string              `json:"unavailableReason"`
	Available         bool                `json:"available"`
	CreatedAt         string              `json:"createdAt"`
	UpdatedAt         string              `json:"updatedAt"`
}

type constructionQuoteLineDTO struct {
	ProductID       int64  `json:"productId"`
	SKU             string `json:"sku"`
	Name            string `json:"name"`
	UnitLabel       string `json:"unitLabel"`
	UnitPricePoints int64  `json:"unitPricePoints"`
	Quantity        int    `json:"quantity"`
	LineTotalPoints int64  `json:"lineTotalPoints"`
}

type constructionProblemDTO struct {
	ProductID int64  `json:"productId"`
	Code      string `json:"code"`
	Message   string `json:"message"`
}

type constructionQuoteDTO struct {
	Currency     economy.Currency           `json:"currency"`
	Lines        []constructionQuoteLineDTO `json:"lines"`
	TotalPoints  int64                      `json:"totalPoints"`
	Balance      int64                      `json:"balance"`
	BalanceAfter int64                      `json:"balanceAfter"`
	Affordable   bool                       `json:"affordable"`
	Problems     []constructionProblemDTO   `json:"problems"`
	// OK: every line can be bought as asked and the balance covers the total.
	OK bool `json:"ok"`
	// DeliveryMode is how this cart would be delivered if it were ordered now: "RESTART" (placed
	// beside the buyer at the next restart) or "STAFF". Checkout never depends on it.
	DeliveryMode string `json:"deliveryMode"`
	// DeliveryPreference echoes the request's preference (LOGOUT_POSITION when it named none), and
	// PurchasePosition is where a PURCHASE_POSITION order placed now would go (as in the catalog).
	DeliveryPreference string               `json:"deliveryPreference"`
	PurchasePosition   *purchasePositionDTO `json:"purchasePosition"`
}

const msgDeliveryPreference = "deliveryPreference must be PURCHASE_POSITION or LOGOUT_POSITION"

// deliveryPreferenceOf validates a request's deliveryPreference: absent is LOGOUT_POSITION.
func deliveryPreferenceOf(raw *string) (string, bool) {
	if raw == nil {
		return repository.DeliveryPreferenceLogout, true
	}
	return *raw, repository.ValidDeliveryPreference(*raw)
}

// shopImageVersion is the version of a stored product image: the random id in its storage key.
// It changes with every upload, so a URL that carries it can be cached for good.
func shopImageVersion(key string) string {
	if key == "" {
		return ""
	}
	name := key[strings.LastIndexByte(key, '/')+1:]
	if i := strings.LastIndexByte(name, '.'); i > 0 {
		name = name[:i]
	}
	return name
}

func constructionCategoryRef(p repository.ShopProduct) *shopCategoryRefDTO {
	if p.CategoryID == nil {
		return nil
	}
	return &shopCategoryRefDTO{ID: *p.CategoryID, Name: p.CategoryName, Slug: p.CategorySlug}
}

func constructionProduct(p repository.ShopProduct, bought int64) constructionProductDTO {
	d := constructionProductDTO{ID: p.ID, SKU: p.SKU, Name: p.Name, Description: p.Description, UnitLabel: p.UnitLabel, Category: constructionCategoryRef(p),
		PricePoints: p.PricePoints, StockState: shop.StockState(p), MaxOrderQuantity: construction.EffectiveMaxOrderQuantity(p, bought), PurchaseLimit: p.PurchaseLimit,
		HasImage: p.ImageKey != "", ImageVersion: optStr(shopImageVersion(p.ImageKey)), ImageAlt: p.ImageAlt, Available: construction.Available(p)}
	switch {
	case p.UnavailableReason != "":
		d.UnavailableReason = optStr(p.UnavailableReason)
	case d.StockState == "OUT_OF_STOCK":
		d.UnavailableReason = optStr("Out of stock")
	case !d.Available:
		d.UnavailableReason = optStr("Not available")
	}
	if !d.Available {
		d.MaxOrderQuantity = 0
	}
	return d
}

func adminConstructionProduct(p repository.ShopProduct) adminConstructionProductDTO {
	return adminConstructionProductDTO{ID: p.ID, SKU: p.SKU, Name: p.Name, Description: p.Description, UnitLabel: p.UnitLabel, ClassName: p.ClassName,
		Category: constructionCategoryRef(p), PricePoints: p.PricePoints, IsActive: p.IsActive, StockMode: p.StockMode, StockQuantity: p.StockQuantity,
		StockState: shop.StockState(p), PurchaseLimit: p.PurchaseLimit, MaxOrderQuantity: p.MaxOrderQuantity, SortOrder: p.SortOrder,
		HasImage: p.ImageKey != "", ImageVersion: optStr(shopImageVersion(p.ImageKey)), ImageAlt: p.ImageAlt, UnavailableReason: p.UnavailableReason,
		Available: construction.Available(p), CreatedAt: p.CreatedAt.UTC().Format(time.RFC3339), UpdatedAt: p.UpdatedAt.UTC().Format(time.RFC3339)}
}

func cartProblemMessage(code string) string {
	switch code {
	case repository.CartProblemNotFound:
		return "product not found"
	case repository.CartProblemDisabled:
		return "this product is not available"
	case repository.CartProblemOutOfStock:
		return "not enough of this product in stock"
	case repository.CartProblemLimit:
		return "the purchase limit for this product has been reached"
	case repository.CartProblemMaxQuantity:
		return "more units than one order of this product may hold"
	}
	return "this line cannot be bought"
}

func constructionQuote(q repository.CartQuote) constructionQuoteDTO {
	d := constructionQuoteDTO{Currency: economy.ChampionPoints, Lines: make([]constructionQuoteLineDTO, 0, len(q.Lines)), TotalPoints: q.TotalPoints,
		Balance: q.Balance, BalanceAfter: q.Balance - q.TotalPoints, Affordable: q.Balance >= q.TotalPoints, Problems: make([]constructionProblemDTO, 0, len(q.Problems))}
	for _, l := range q.Lines {
		d.Lines = append(d.Lines, constructionQuoteLineDTO{ProductID: l.ProductID, SKU: l.SKU, Name: l.Name, UnitLabel: l.UnitLabel,
			UnitPricePoints: l.UnitPricePoints, Quantity: l.Quantity, LineTotalPoints: l.LineTotalPoints})
	}
	for _, p := range q.Problems {
		d.Problems = append(d.Problems, constructionProblemDTO{ProductID: p.ProductID, Code: p.Code, Message: cartProblemMessage(p.Code)})
	}
	d.OK = len(d.Problems) == 0 && d.Affordable && len(d.Lines) > 0
	d.DeliveryMode = restartModeStaff
	return d
}

// writePriceChanged answers 409 PRICE_CHANGED: the standard error envelope plus the cart as the
// shop prices it now, so the website can show the new total and ask again. Nothing was charged.
func writePriceChanged(w http.ResponseWriter, q repository.CartQuote) {
	writeSaaSJSON(w, http.StatusConflict, struct {
		Error apiError             `json:"error"`
		Quote constructionQuoteDTO `json:"quote"`
	}{apiError{Code: codePriceChanged, Message: "the total changed since it was shown - nothing was charged; confirm the new total"}, constructionQuote(q)})
}

// --- catalog (player) -------------------------------------------------------------------------------

// handleConstructionCatalog is GET .../shop/departments/construction: the department's switched-on
// products with their categories. No DayZ link is needed to browse.
func (a *App) handleConstructionCatalog(w http.ResponseWriter, r *http.Request) {
	er, ok := a.constructionContext(w, r, false)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), economyTimeout)
	defer cancel()
	products, bought, err := a.ShopConstruction.Catalog(ctx, er.scope, er.user.DiscordUserID)
	if err != nil {
		shopFailed(w, "list construction products", err)
		return
	}
	out := struct {
		Currency   economy.Currency          `json:"currency"`
		Department string                    `json:"department"`
		Categories []constructionCategoryDTO `json:"categories"`
		Products   []constructionProductDTO  `json:"products"`
		Delivery   constructionDeliveryDTO   `json:"delivery"`
	}{Currency: economy.ChampionPoints, Department: construction.Department, Categories: []constructionCategoryDTO{}, Products: make([]constructionProductDTO, 0, len(products))}
	restart := a.cartRestartFor(ctx, er.scope)
	out.Delivery = constructionDelivery(restart, time.Now(), a.shownPurchasePosition(ctx, er, restart))
	index := map[int64]int{}
	for _, p := range products {
		out.Products = append(out.Products, constructionProduct(p, bought[p.ID]))
		if p.CategoryID == nil {
			continue
		}
		i, seen := index[*p.CategoryID]
		if !seen {
			i = len(out.Categories)
			index[*p.CategoryID] = i
			out.Categories = append(out.Categories, constructionCategoryDTO{ID: *p.CategoryID, Name: p.CategoryName, Slug: p.CategorySlug,
				Description: p.CategoryDescription, SortOrder: p.CategorySortOrder})
		}
		out.Categories[i].ProductCount++
	}
	writeSaaSJSON(w, http.StatusOK, out)
}

// --- quote and order (player) -----------------------------------------------------------------------

type constructionLineBody struct {
	ProductID json.Number `json:"productId"`
	Quantity  json.Number `json:"quantity"`
}

type constructionQuoteBody struct {
	Lines              []constructionLineBody `json:"lines"`
	DeliveryPreference *string                `json:"deliveryPreference"`
}

type constructionOrderBody struct {
	Lines               []constructionLineBody `json:"lines"`
	IdempotencyKey      string                 `json:"idempotencyKey"`
	ExpectedTotalPoints json.Number            `json:"expectedTotalPoints"`
	// DeliveryPreference is PURCHASE_POSITION or LOGOUT_POSITION (absent: LOGOUT_POSITION). No
	// position is ever accepted from the client.
	DeliveryPreference *string `json:"deliveryPreference"`
}

// maxConstructionBodyLines bounds the lines array before any of it is looked at; the real limit
// (12) is enforced by construction.CanonicalCart with its own error.
const maxConstructionBodyLines = 64

// constructionLines turns the request's lines into cart lines. A quantity that is not a whole
// number is INVALID_QUANTITY; a product id that is not one is INVALID_REQUEST.
func constructionLines(w http.ResponseWriter, body []constructionLineBody) ([]construction.Line, bool) {
	if len(body) > maxConstructionBodyLines {
		writeSaaSError(w, codeInvalidRequest, "lines may hold at most 12 different products")
		return nil, false
	}
	lines, code, msg := parseConstructionLines(body)
	if code != "" {
		writeSaaSError(w, code, msg)
		return nil, false
	}
	return lines, true
}

func parseConstructionLines(body []constructionLineBody) (lines []construction.Line, code, msg string) {
	lines = make([]construction.Line, 0, len(body))
	for _, l := range body {
		id, err := strconv.ParseInt(l.ProductID.String(), 10, 64)
		if err != nil || id <= 0 {
			return nil, codeInvalidRequest, "productId must be a positive whole number"
		}
		qty, err := strconv.Atoi(l.Quantity.String())
		if err != nil {
			return nil, codeInvalidQuantity, "quantity must be a whole number from 1 to 100"
		}
		lines = append(lines, construction.Line{ProductID: id, Quantity: qty})
	}
	return lines, "", ""
}

// handleConstructionQuote is POST .../shop/departments/construction/quote: the cart priced by the
// server, the buyer's balance, and what (if anything) stops each line. A pure read.
func (a *App) handleConstructionQuote(w http.ResponseWriter, r *http.Request) {
	er, ok := a.constructionContext(w, r, false)
	if !ok {
		return
	}
	var body constructionQuoteBody
	if !decodeFactionBody(w, r, &body) {
		return
	}
	lines, ok := constructionLines(w, body.Lines)
	if !ok {
		return
	}
	preference, ok := deliveryPreferenceOf(body.DeliveryPreference)
	if !ok {
		writeSaaSError(w, codeInvalidRequest, msgDeliveryPreference)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), economyTimeout)
	defer cancel()
	quote, err := a.ShopConstruction.Quote(ctx, er.scope, er.user.ID, er.user.DiscordUserID, lines)
	if err != nil {
		constructionFailed(w, "construction quote", err)
		return
	}
	out := constructionQuote(*quote)
	units := 0
	for _, l := range quote.Lines {
		units += l.Quantity
	}
	restart := a.cartRestartFor(ctx, er.scope)
	if len(quote.Problems) == 0 {
		out.DeliveryMode = quoteDeliveryMode(restart, units)
	}
	out.DeliveryPreference, out.PurchasePosition = preference, a.shownPurchasePosition(ctx, er, restart)
	writeSaaSJSON(w, http.StatusOK, out)
}

// decodeConstructionOrder decodes exactly one order object with no unknown keys from raw.
func decodeConstructionOrder(raw []byte) (construction.OrderRequest, string, string) {
	var body constructionOrderBody
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		return construction.OrderRequest{}, codeInvalidRequest, "invalid request body"
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return construction.OrderRequest{}, codeInvalidRequest, "invalid request body"
	}
	if len(body.Lines) > maxConstructionBodyLines {
		return construction.OrderRequest{}, codeInvalidRequest, "lines may hold at most 12 different products"
	}
	lines, code, msg := parseConstructionLines(body.Lines)
	if code != "" {
		return construction.OrderRequest{}, code, msg
	}
	expected, err := strconv.ParseInt(body.ExpectedTotalPoints.String(), 10, 64)
	if err != nil || expected <= 0 {
		return construction.OrderRequest{}, codeInvalidRequest, "expectedTotalPoints must be the positive total the buyer confirmed"
	}
	preference, ok := deliveryPreferenceOf(body.DeliveryPreference)
	if !ok {
		return construction.OrderRequest{}, codeInvalidRequest, msgDeliveryPreference
	}
	return construction.OrderRequest{Lines: lines, IdempotencyKey: body.IdempotencyKey, ExpectedTotalPoints: expected, DeliveryPreference: preference}, "", ""
}

// handleConstructionOrder is POST .../shop/departments/construction/orders: buy the whole cart
// with Champion Points in one transaction. 201 for a new order, 200 for an idempotent replay (the
// original order, nothing charged), 409 PRICE_CHANGED with a fresh quote when the total is not the
// one the buyer confirmed. It keeps the order of POST .../shop/purchases: rate limit, the replay
// of an accepted order, the billing pause (402 BILLING_REQUIRED), then the body and the order.
func (a *App) handleConstructionOrder(w http.ResponseWriter, r *http.Request) {
	er, ok := a.constructionContext(w, r, false)
	if !ok || !enforceRateLimit(w, a.saasShopPurchaseLimiter, rateLimitKey(r)) {
		return
	}
	raw, readErr := io.ReadAll(io.LimitReader(r.Body, maxFactionBody+1))
	tooLarge := len(raw) > maxFactionBody
	var req construction.OrderRequest
	code, msg := codeInvalidRequest, "invalid request body"
	if readErr == nil && !tooLarge {
		req, code, msg = decodeConstructionOrder(raw)
	}
	ctx, cancel := context.WithTimeout(r.Context(), economyTimeout)
	defer cancel()
	// A repeat of a checkout that was already accepted is that order, not a new one: it is
	// answered before the seller-side refusals below, which are about new orders.
	if code == "" {
		res, err := a.ShopConstruction.AcceptedOrder(ctx, er.scope, er.user.ID, er.user.DiscordUserID, req)
		if err != nil {
			slog.Warn("component=saas_api", "event", "shop_accepted_order_check_failed", "organization_id", er.scope.OrganizationID, "installation_id", er.scope.InstallationID, "err", err.Error())
			writeSaaSError(w, codeInternalError, "could not check this order - look in your orders before trying again")
			return
		}
		if res != nil {
			a.writeConstructionOrder(ctx, w, er, res)
			return
		}
	}
	// A new order is refused while the organization's service is paused for billing, before
	// anything is charged.
	if !a.requireShopBilling(w, r, er.scope) {
		return
	}
	switch {
	case tooLarge:
		writeSaaSError(w, codePayloadTooLarge, "request body is too large")
		return
	case code != "":
		writeSaaSError(w, code, msg)
		return
	}
	// A PURCHASE_POSITION order that will be placed at a restart is fixed at the buyer's position
	// as the server logged it, read here and now. Without a usable one the order is refused before
	// anything is charged or written; the buyer may choose LOGOUT_POSITION instead.
	if req.DeliveryPreference == repository.DeliveryPreferencePurchase {
		position, refusal, err := a.orderPurchasePosition(ctx, er, req)
		if err != nil {
			shopFailed(w, "construction order position", err)
			return
		}
		if refusal != "" {
			writeSaaSError(w, codeDeliveryPositionRequired, refusal)
			return
		}
		req.PurchasePosition = position
	}
	res, err := a.ShopConstruction.Order(ctx, er.scope, er.user.ID, er.user.DiscordUserID, req)
	if err != nil {
		constructionFailed(w, "construction order", err)
		return
	}
	a.writeConstructionOrder(ctx, w, er, res)
}

// orderPurchasePosition reads the position a PURCHASE_POSITION order is fixed at. It answers
// (nil, "", nil) when the order is not one the worker would place - restart delivery is off, the
// cart is over the unit limit, or the request is one the order itself refuses (its own error is
// the answer then): such an order keeps its preference and is handed over by staff. refusal is the
// message of the 409 when the order would be placed but the buyer has no usable position.
func (a *App) orderPurchasePosition(ctx context.Context, er economyRequest, req construction.OrderRequest) (position *repository.ShopPurchasePosition, refusal string, err error) {
	canonical, cartErr := construction.CanonicalCart(req.Lines)
	if cartErr != nil {
		return nil, "", nil
	}
	units := 0
	for _, l := range canonical {
		units += l.Quantity
	}
	if quoteDeliveryMode(a.cartRestartFor(ctx, er.scope), units) != restartModeRestart {
		return nil, "", nil
	}
	p, found, err := a.buyerPurchasePosition(ctx, er)
	switch {
	case errors.Is(err, economy.ErrIdentityRequired), errors.Is(err, economy.ErrAccountNotFound):
		return nil, "", nil // the order answers with its own error
	case err != nil:
		return nil, "", err
	case !found:
		return nil, "the server has not logged your position since it started: join the server and wait a few minutes, or choose delivery to your logout location", nil
	case !purchasePositionUsable(p, time.Now()):
		return nil, "your last logged position is too old: stay in game a few minutes and try again, or choose delivery to your logout location", nil
	}
	return &p, "", nil
}

func (a *App) writeConstructionOrder(ctx context.Context, w http.ResponseWriter, er economyRequest, res *repository.PurchaseResult) {
	units := 0
	for _, it := range res.Purchase.Items {
		units += it.Quantity
	}
	shopAudit("shop_purchase_created", er, "purchase_id", res.Purchase.ID, "department", construction.Department, "lines", len(res.Purchase.Items), "units", units,
		"total_points", res.Purchase.TotalPoints, "duplicate", res.Duplicate, "delivery_policy", deliveryPolicyOf(res.Purchase))
	status := http.StatusCreated
	if res.Duplicate {
		status = http.StatusOK
	}
	writeSaaSJSON(w, status, shopPurchaseResponse[shopPurchaseDTO]{Currency: economy.ChampionPoints, Purchase: a.purchaseView(ctx, er.scope, res.Purchase), RemainingBalance: res.BalanceAfter, Duplicate: res.Duplicate})
}

// --- admin: seed, list, edit ------------------------------------------------------------------------

type adminConstructionList struct {
	Currency   economy.Currency              `json:"currency"`
	Department string                        `json:"department"`
	Products   []adminConstructionProductDTO `json:"products"`
}

func (a *App) adminConstructionProducts(ctx context.Context, er economyRequest) (adminConstructionList, error) {
	products, err := a.ShopConstruction.Products(ctx, er.scope, true)
	if err != nil {
		return adminConstructionList{}, err
	}
	out := adminConstructionList{Currency: economy.ChampionPoints, Department: construction.Department, Products: make([]adminConstructionProductDTO, 0, len(products))}
	for _, p := range products {
		out.Products = append(out.Products, adminConstructionProduct(p))
	}
	return out, nil
}

// handleConstructionSeed is POST .../shop/admin/departments/construction/seed: create the
// department's categories and products on this installation if they are missing (all switched
// off, stock 0). Running it again creates nothing and changes nothing.
func (a *App) handleConstructionSeed(w http.ResponseWriter, r *http.Request) {
	er, ok := a.constructionContext(w, r, true)
	if !ok || !enforceRateLimit(w, a.saasShopAdminLimiter, rateLimitKey(r)) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), economyTimeout)
	defer cancel()
	res, err := a.ShopConstruction.Seed(ctx, er.scope)
	if err != nil {
		shopFailed(w, "seed construction department", err)
		return
	}
	shopAudit("shop_department_seeded", er, "department", construction.Department, "categories_created", res.CategoriesCreated, "products_created", res.ProductsCreated)
	a.shopAdminAudit(ctx, er, "shop_department_seeded", "department:"+construction.Department, nil,
		map[string]any{"categoriesCreated": res.CategoriesCreated, "productsCreated": res.ProductsCreated})
	list, err := a.adminConstructionProducts(ctx, er)
	if err != nil {
		shopFailed(w, "list construction products", err)
		return
	}
	writeSaaSJSON(w, http.StatusOK, struct {
		adminConstructionList
		CategoriesCreated int `json:"categoriesCreated"`
		ProductsCreated   int `json:"productsCreated"`
	}{list, res.CategoriesCreated, res.ProductsCreated})
}

// handleConstructionAdminProducts is GET .../shop/admin/departments/construction/products: every
// product of the department, switched off ones included, with the exact stock.
func (a *App) handleConstructionAdminProducts(w http.ResponseWriter, r *http.Request) {
	er, ok := a.constructionContext(w, r, true)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), economyTimeout)
	defer cancel()
	list, err := a.adminConstructionProducts(ctx, er)
	if err != nil {
		shopFailed(w, "list construction products", err)
		return
	}
	writeSaaSJSON(w, http.StatusOK, list)
}

// constructionUpdateBody is everything an administrator may change. There is no key for the
// name, unit label, category, sku, class name, product type, delivery or department: a request
// that sends one is refused as an unknown key (400), so a product can never be turned into
// another item or moved in or out of the department.
type constructionUpdateBody struct {
	Description       *string            `json:"description"`
	ImageAlt          *string            `json:"imageAlt"`
	UnavailableReason *string            `json:"unavailableReason"`
	PricePoints       *int64             `json:"pricePoints"`
	SortOrder         *int               `json:"sortOrder"`
	IsActive          *bool              `json:"isActive"`
	StockMode         *string            `json:"stockMode"`
	StockQuantity     *int64             `json:"stockQuantity"`
	PurchaseLimit     shop.Optional[int] `json:"purchaseLimit"`
	MaxOrderQuantity  shop.Optional[int] `json:"maxOrderQuantity"`
}

// constructionAuditState is the audit snapshot of a department product: numbers and switches.
// Texts are recorded as "changed" only.
func constructionAuditState(p repository.ShopProduct) map[string]any {
	return map[string]any{"productId": p.ID, "sku": p.SKU, "pricePoints": p.PricePoints, "isActive": p.IsActive, "stockMode": p.StockMode, "stockQuantity": p.StockQuantity,
		"purchaseLimit": p.PurchaseLimit, "maxOrderQuantity": p.MaxOrderQuantity, "sortOrder": p.SortOrder, "hasImage": p.ImageKey != "", "markedUnavailable": p.UnavailableReason != ""}
}

// handleConstructionUpdateProduct is PUT .../shop/admin/departments/construction/products/{productID}:
// a partial update of the editable fields (absent = unchanged; purchaseLimit and maxOrderQuantity
// accept null to clear).
func (a *App) handleConstructionUpdateProduct(w http.ResponseWriter, r *http.Request) {
	er, ok := a.constructionContext(w, r, true)
	if !ok || !enforceRateLimit(w, a.saasShopAdminLimiter, rateLimitKey(r)) {
		return
	}
	id, ok := pathInt64(w, r, "productID")
	if !ok {
		return
	}
	var b constructionUpdateBody
	if !decodeFactionBody(w, r, &b) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), economyTimeout)
	defer cancel()
	updated, before, err := a.ShopConstruction.UpdateProduct(ctx, er.scope, id, construction.Update{Description: b.Description, ImageAlt: b.ImageAlt,
		UnavailableReason: b.UnavailableReason, PricePoints: b.PricePoints, SortOrder: b.SortOrder, IsActive: b.IsActive, StockMode: b.StockMode,
		StockQuantity: b.StockQuantity, PurchaseLimit: b.PurchaseLimit, MaxOrderQuantity: b.MaxOrderQuantity})
	if err != nil {
		shopFailed(w, "update construction product", err)
		return
	}
	event := "shop_product_updated"
	if before.IsActive && !updated.IsActive {
		event = "shop_product_disabled"
	}
	shopAudit(event, er, "product_id", updated.ID, "department", construction.Department, "price_points", updated.PricePoints, "is_active", updated.IsActive)
	after := constructionAuditState(*updated)
	after["descriptionChanged"] = before.Description != updated.Description
	after["imageAltChanged"] = before.ImageAlt != updated.ImageAlt
	after["unavailableReasonChanged"] = before.UnavailableReason != updated.UnavailableReason
	a.shopAdminAudit(ctx, er, "shop_department_product_updated", fmt.Sprintf("product:%d", updated.ID), constructionAuditState(*before), after)
	writeSaaSJSON(w, http.StatusOK, struct {
		Product adminConstructionProductDTO `json:"product"`
	}{adminConstructionProduct(*updated)})
}

// --- images -----------------------------------------------------------------------------------------

func newShopImageID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// declaredImageType reduces a part's declared Content-Type to a bare media type; "" and the
// generic application/octet-stream mean "not declared".
func declaredImageType(declared string) string {
	t := strings.ToLower(strings.TrimSpace(declared))
	if i := strings.IndexByte(t, ';'); i >= 0 {
		t = strings.TrimSpace(t[:i])
	}
	switch t {
	case "application/octet-stream", "binary/octet-stream":
		return ""
	case "image/jpg", "image/pjpeg":
		return logoimage.JPEG
	}
	return t
}

// deleteShopImageIfUnused removes a replaced or reset image from the asset store unless a product
// still points at it. Best-effort: a stored object nobody references costs space, nothing else.
func (a *App) deleteShopImageIfUnused(ctx context.Context, key string) {
	if key == "" || a.ShopAssets == nil || !strings.HasPrefix(key, shopImageKeyPrefix) {
		return
	}
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	used, err := a.ShopConstruction.ImageReferenced(cleanCtx, key)
	if err != nil || used {
		return
	}
	if err := a.ShopAssets.Delete(cleanCtx, key); err != nil {
		slog.Warn("component=saas_api", "msg", "shop image delete failed", "err", err.Error())
	}
}

// handleConstructionUploadImage is POST .../shop/admin/departments/construction/products/{productID}/image:
// multipart/form-data with exactly one part named "file". The image is validated from its bytes
// (internal/logoimage: PNG, JPEG or WebP only, at most 5 MiB, 128-2048 px a side, fully decoded;
// SVG, GIF, HTML and everything else are refused) and stored as uploaded under a key the server
// makes - nothing of the request, not the file name either, becomes part of a path. The role, the
// flag and the product are checked BEFORE the body is read.
func (a *App) handleConstructionUploadImage(w http.ResponseWriter, r *http.Request) {
	er, ok := a.constructionContext(w, r, true)
	if !ok || !enforceRateLimit(w, a.saasShopAdminLimiter, rateLimitKey(r)) {
		return
	}
	id, ok := pathInt64(w, r, "productID")
	if !ok {
		return
	}
	if a.ShopAssets == nil {
		writeSaaSError(w, codeInternalError, "image storage unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*logoUploadReadWindow)
	defer cancel()
	if _, err := a.ShopConstruction.Product(ctx, er.scope, id, true); err != nil {
		shopFailed(w, "upload construction image", err)
		return
	}
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		writeSaaSError(w, codeUnsupportedMediaType, "send the image as multipart/form-data with a single field named file")
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(logoUploadReadWindow))
	file, err := readLogoPart(w, r, params["boundary"])
	if err != nil {
		var tooBig *http.MaxBytesError
		var bad *logoFormError
		switch {
		case errors.As(err, &tooBig), errors.Is(err, logoimage.ErrTooLarge):
			writeSaaSError(w, codePayloadTooLarge, "the image must be at most 5 MiB")
		case errors.As(err, &bad):
			writeSaaSError(w, codeInvalidRequest, bad.msg)
		default:
			writeSaaSError(w, codeInvalidRequest, "could not read the upload")
		}
		return
	}
	info, err := logoimage.Inspect(file.data)
	if err == nil {
		if declared := declaredImageType(file.declaredType); declared != "" && declared != info.ContentType {
			writeSaaSError(w, codeUnsupportedMediaType, "the declared content type does not match the image; only PNG, JPEG and WebP are accepted")
			return
		}
	}
	switch {
	case err == nil:
	case errors.Is(err, logoimage.ErrEmpty):
		writeSaaSError(w, codeInvalidRequest, "the file is empty")
		return
	case errors.Is(err, logoimage.ErrTooLarge):
		writeSaaSError(w, codePayloadTooLarge, "the image must be at most 5 MiB")
		return
	case errors.Is(err, logoimage.ErrUnsupported):
		writeSaaSError(w, codeUnsupportedMediaType, "only PNG, JPEG and WebP images are accepted")
		return
	case errors.Is(err, logoimage.ErrDimensions):
		writeSaaSError(w, codeInvalidRequest, fmt.Sprintf("the image must be between %dx%d and %dx%d pixels", logoimage.MinDimension, logoimage.MinDimension, logoimage.MaxDimension, logoimage.MaxDimension))
		return
	default:
		writeSaaSError(w, codeInvalidRequest, "the image is corrupt or not a valid PNG, JPEG or WebP")
		return
	}
	imageID, err := newShopImageID()
	if err != nil {
		writeSaaSError(w, codeInternalError, "could not store the image")
		return
	}
	key := fmt.Sprintf("%s%d/%d/%d/%s.%s", shopImageKeyPrefix, er.scope.OrganizationID, er.scope.InstallationID, id, imageID, info.Ext)
	if err := a.ShopAssets.Put(ctx, key, info.ContentType, file.data); err != nil {
		slog.Warn("component=saas_api", "msg", "shop image store failed", "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not store the image")
		return
	}
	oldKey, err := a.ShopConstruction.SetImage(ctx, er.scope, id, key)
	if err != nil {
		a.deleteShopImageIfUnused(ctx, key) // the product never pointed at it
		shopFailed(w, "upload construction image", err)
		return
	}
	a.deleteShopImageIfUnused(ctx, oldKey)
	shopAudit("shop_product_image_uploaded", er, "product_id", id, "department", construction.Department, "content_type", info.ContentType, "size_bytes", len(file.data), "replaced", oldKey != "")
	a.shopAdminAudit(ctx, er, "shop_department_product_image_set", fmt.Sprintf("product:%d", id),
		map[string]any{"hasImage": oldKey != "", "imageVersion": shopImageVersion(oldKey)},
		map[string]any{"hasImage": true, "imageVersion": imageID, "contentType": info.ContentType, "sizeBytes": len(file.data), "width": info.Width, "height": info.Height})
	p, err := a.ShopConstruction.Product(ctx, er.scope, id, true)
	if err != nil {
		shopFailed(w, "upload construction image", err)
		return
	}
	status := http.StatusCreated
	if oldKey != "" {
		status = http.StatusOK
	}
	writeSaaSJSON(w, status, struct {
		Product  adminConstructionProductDTO `json:"product"`
		Replaced bool                        `json:"replaced"`
	}{adminConstructionProduct(*p), oldKey != ""})
}

// handleConstructionDeleteImage is DELETE .../shop/admin/departments/construction/products/{productID}/image:
// back to no image. Idempotent: 200 whether or not there was one ("deleted" says which).
func (a *App) handleConstructionDeleteImage(w http.ResponseWriter, r *http.Request) {
	er, ok := a.constructionContext(w, r, true)
	if !ok || !enforceRateLimit(w, a.saasShopAdminLimiter, rateLimitKey(r)) {
		return
	}
	id, ok := pathInt64(w, r, "productID")
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), economyTimeout)
	defer cancel()
	oldKey, err := a.ShopConstruction.SetImage(ctx, er.scope, id, "")
	if err != nil {
		shopFailed(w, "delete construction image", err)
		return
	}
	if oldKey != "" {
		a.deleteShopImageIfUnused(ctx, oldKey)
		shopAudit("shop_product_image_deleted", er, "product_id", id, "department", construction.Department)
		a.shopAdminAudit(ctx, er, "shop_department_product_image_removed", fmt.Sprintf("product:%d", id),
			map[string]any{"hasImage": true, "imageVersion": shopImageVersion(oldKey)}, map[string]any{"hasImage": false})
	}
	p, err := a.ShopConstruction.Product(ctx, er.scope, id, true)
	if err != nil {
		shopFailed(w, "delete construction image", err)
		return
	}
	writeSaaSJSON(w, http.StatusOK, struct {
		Product adminConstructionProductDTO `json:"product"`
		Deleted bool                        `json:"deleted"`
	}{adminConstructionProduct(*p), oldKey != ""})
}

func (a *App) handleConstructionImage(w http.ResponseWriter, r *http.Request) {
	a.serveConstructionImage(w, r, false)
}

func (a *App) handleConstructionAdminImage(w http.ResponseWriter, r *http.Request) {
	a.serveConstructionImage(w, r, true)
}

// serveConstructionImage is GET .../products/{productID}/image: the product's picture. The product
// is looked up inside the caller's organization and installation, so another tenant's product id
// (or, for a player, a switched-off product) is 404 and the storage key never comes from the
// request. The response is non-sniffable and sandboxed so a stored image can never be read as a
// document. With ?v=<imageVersion> naming the current image it may be cached for good; without it
// the client must revalidate (the ETag is the version).
func (a *App) serveConstructionImage(w http.ResponseWriter, r *http.Request, admin bool) {
	er, ok := a.constructionContext(w, r, admin)
	if !ok {
		return
	}
	id, ok := pathInt64(w, r, "productID")
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), economyTimeout)
	defer cancel()
	p, err := a.ShopConstruction.Product(ctx, er.scope, id, admin)
	if err != nil {
		shopFailed(w, "load construction image", err)
		return
	}
	if p.ImageKey == "" || a.ShopAssets == nil || !strings.HasPrefix(p.ImageKey, fmt.Sprintf("%s%d/%d/%d/", shopImageKeyPrefix, er.scope.OrganizationID, er.scope.InstallationID, id)) {
		writeSaaSError(w, codeNotFound, "this product has no image")
		return
	}
	version := shopImageVersion(p.ImageKey)
	etag := `"` + version + `"`
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("ETag", etag)
	if v := r.URL.Query().Get("v"); v != "" && v == version {
		h.Set("Cache-Control", "private, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "private, no-cache")
	}
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	data, contentType, err := a.ShopAssets.Get(ctx, p.ImageKey)
	if errors.Is(err, assetstore.ErrNotFound) {
		h.Del("ETag")
		h.Del("Cache-Control")
		writeSaaSError(w, codeNotFound, "this product has no image")
		return
	}
	if err != nil || logoimage.ExtFor(contentType) == "" {
		if err != nil {
			slog.Warn("component=saas_api", "msg", "serve shop image failed", "err", err.Error())
		}
		h.Del("ETag")
		h.Del("Cache-Control")
		writeSaaSError(w, codeInternalError, "image unavailable")
		return
	}
	h.Set("Content-Type", contentType)
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
