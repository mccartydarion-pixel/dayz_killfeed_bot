package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/shop"
)

// Shop purchase intents (Phase 2.2, docs/SHOP.md "Purchase intents"): the buyer's open website
// order, kept by the bot so that confirmations arriving together from several tabs are one order.
//
//	GET  .../shop/purchase-intents?productId=N        the buyer's checkout view for a product
//	POST .../shop/purchase-intents                    confirm an order: create its intent or resume the open one
//	GET  .../shop/purchase-intents/{intentID}         one of the buyer's own intents, with its order once placed
//	POST .../shop/purchase-intents/{intentID}/cancel  discard an intent that was never sent
//
// The order itself is still placed by POST .../shop/purchases, with the intent's key and request
// and its id as "intentId" (shopIntentForPurchase, beginShopIntentSend). Every check of that route
// applies unchanged.

const (
	codePurchaseIntentNotFound = "PURCHASE_INTENT_NOT_FOUND"
	codePurchaseIntentClosed   = "PURCHASE_INTENT_CLOSED"

	// shopIntentContract is the version of this contract a client can ask for by its presence.
	shopIntentContract = 1

	shopIntentNotFoundMessage = "that order is not open for this account - nothing was sent"
	shopIntentClosedMessage   = "that order is no longer open, so it was not sent - look in your orders before buying it again"
)

func init() {
	httpStatusForCode[codePurchaseIntentNotFound] = http.StatusNotFound
	httpStatusForCode[codePurchaseIntentClosed] = http.StatusConflict
}

// shopIntentLimiters holds one limiter per App for the intent routes: opening an intent is one
// extra request per purchase, so it does not share the purchase route's budget.
var shopIntentLimiters sync.Map

func (a *App) shopIntentLimiter() *saasRateLimiter {
	if l, ok := shopIntentLimiters.Load(a); ok {
		return l.(*saasRateLimiter)
	}
	l, _ := shopIntentLimiters.LoadOrStore(a, newSaaSRateLimiter(time.Minute, 30))
	return l.(*saasRateLimiter)
}

func (a *App) registerShopIntentRoutes(base string) {
	h := a.HTTPServer.Handle
	h("GET "+base+"/purchase-intents", a.handleShopIntentView)
	h("POST "+base+"/purchase-intents", a.handleShopIntentOpen)
	h("GET "+base+"/purchase-intents/{intentID}", a.handleShopIntent)
	h("POST "+base+"/purchase-intents/{intentID}/cancel", a.handleShopIntentCancel)
}

type shopIntentDTO struct {
	ID         int64 `json:"id"`
	Generation int64 `json:"generation"`
	// State is OPEN, SETTLED, REFUSED, CANCELLED, ABANDONED or UNRESOLVED.
	State          string            `json:"state"`
	ProductID      int64             `json:"productId"`
	Quantity       int               `json:"quantity"`
	Delivery       *shopDeliveryBody `json:"delivery"`
	IdempotencyKey string            `json:"idempotencyKey"`
	// SendStarted: a purchase request for this intent reached the shop at least once.
	SendStarted bool   `json:"sendStarted"`
	CreatedAt   string `json:"createdAt"`
	ExpiresAt   string `json:"expiresAt"`
	// Purchase is the order placed for the intent, once there is one.
	Purchase *shopPurchaseDTO `json:"purchase"`
}

type shopIntentResponse struct {
	Contract int `json:"contract"`
	// Outcome is CREATED, RESUMED, CONFLICT or STALE (open) and CANCELLED or KEPT (cancel); absent on reads.
	Outcome    string         `json:"outcome,omitempty"`
	Generation int64          `json:"generation"`
	Intent     *shopIntentDTO `json:"intent"`
}

// intentDTO is the intent as its own buyer sees it, with its order when one exists.
func (a *App) intentDTO(ctx context.Context, scope repository.EconomyScope, i *repository.ShopIntent) (*shopIntentDTO, error) {
	if i == nil {
		return nil, nil
	}
	d := &shopIntentDTO{ID: i.ID, Generation: i.Generation, State: i.State, ProductID: i.ProductID, Quantity: i.Quantity, IdempotencyKey: i.IdempotencyKey,
		SendStarted: i.SendsStarted > 0, CreatedAt: rfc3339(i.CreatedAt), ExpiresAt: rfc3339(i.ExpiresAt)}
	if i.Delivery != nil {
		x, z := i.Delivery.X, i.Delivery.Z
		d.Delivery = &shopDeliveryBody{X: &x, Z: &z}
	}
	p, err := a.Shop.IntentPurchase(ctx, scope, i)
	if err != nil {
		return nil, err
	}
	if p != nil {
		pd := purchaseDTO(*p)
		d.Purchase = &pd
	}
	return d, nil
}

func (a *App) writeShopIntent(w http.ResponseWriter, ctx context.Context, status int, scope repository.EconomyScope, outcome string, generation int64, i *repository.ShopIntent) {
	d, err := a.intentDTO(ctx, scope, i)
	if err != nil {
		shopFailed(w, "load purchase intent", err)
		return
	}
	writeSaaSJSON(w, status, shopIntentResponse{Contract: shopIntentContract, Outcome: outcome, Generation: generation, Intent: d})
}

// shopIntentContext is the chain of a read of the buyer's own intents: authentication, the acting
// user and the organization/installation scope, as on the other shop routes. It does not ask the
// plan or billing: an order that is open or placed stays readable after the shop closes.
func (a *App) shopIntentContext(w http.ResponseWriter, r *http.Request) (economyRequest, bool) {
	if a.Shop == nil {
		writeSaaSError(w, codeInternalError, "shop unavailable")
		return economyRequest{}, false
	}
	return a.scopedContext(w, r, "")
}

// handleShopIntentView is GET .../shop/purchase-intents?productId=N: the newest generation of the
// acting user's intents for the product and their open intent, if any. A product page reads it
// when it is drawn and sends the generation back with the buyer's confirmation.
func (a *App) handleShopIntentView(w http.ResponseWriter, r *http.Request) {
	er, ok := a.shopIntentContext(w, r)
	if !ok {
		return
	}
	q, ok := shopQuery(w, r)
	if !ok {
		return
	}
	productID, ok := optionalID(w, q, "productId")
	if !ok {
		return
	}
	if productID == 0 {
		writeSaaSError(w, codeInvalidRequest, "productId is required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), economyTimeout)
	defer cancel()
	generation, open, err := a.Shop.IntentView(ctx, er.scope, er.user.ID, productID)
	if err != nil {
		shopFailed(w, "read purchase intents", err)
		return
	}
	a.writeShopIntent(w, ctx, http.StatusOK, er.scope, "", generation, open)
}

type shopIntentOpenBody struct {
	ProductID           json.Number       `json:"productId"`
	Quantity            json.Number       `json:"quantity"`
	Delivery            *shopDeliveryBody `json:"delivery"`
	ConfirmedGeneration *json.Number      `json:"confirmedGeneration"`
}

// handleShopIntentOpen is POST .../shop/purchase-intents: the buyer confirmed an order. 201 with
// outcome CREATED and the new intent; 200 with RESUMED (the same order is already open: this is
// it), CONFLICT (a different order for the product is open: it is returned and left as it is) or
// STALE (an order was placed, or may have been, after the page that confirmed was drawn: nothing
// is created, the newer intent and its order are returned). It charges nothing and reserves
// nothing. A new intent is refused as a new order is (plan, billing pause, suspension, no game
// server, no verified link, unknown or disabled product).
func (a *App) handleShopIntentOpen(w http.ResponseWriter, r *http.Request) {
	er, ok := a.shopContext(w, r, false)
	if !ok || !enforceRateLimit(w, a.shopIntentLimiter(), rateLimitKey(r)) {
		return
	}
	if !a.requireShopBilling(w, r, er.scope) {
		return
	}
	var body shopIntentOpenBody
	if !decodeFactionBody(w, r, &body) {
		return
	}
	productID, err := strconv.ParseInt(body.ProductID.String(), 10, 64)
	if err != nil || productID <= 0 {
		writeSaaSError(w, codeInvalidRequest, "productId must be a positive whole number")
		return
	}
	qty, err := strconv.Atoi(body.Quantity.String())
	if err != nil {
		writeSaaSError(w, codeInvalidQuantity, "quantity must be a whole number from 1 to 100")
		return
	}
	if body.ConfirmedGeneration == nil {
		writeSaaSError(w, codeInvalidRequest, "confirmedGeneration is required")
		return
	}
	confirmed, err := strconv.ParseInt(body.ConfirmedGeneration.String(), 10, 64)
	if err != nil || confirmed < 0 {
		writeSaaSError(w, codeInvalidRequest, "confirmedGeneration must be a whole number, 0 or more")
		return
	}
	draft := shop.IntentDraft{ProductID: productID, Quantity: qty, ConfirmedGeneration: confirmed}
	if body.Delivery != nil {
		draft.Delivery = &shop.DeliveryInput{X: body.Delivery.X, Z: body.Delivery.Z}
	}
	ctx, cancel := context.WithTimeout(r.Context(), economyTimeout)
	defer cancel()
	res, err := a.Shop.OpenIntent(ctx, er.scope, er.user.ID, er.user.DiscordUserID, draft)
	if err != nil {
		if errors.Is(err, shop.ErrInvalidGeneration) {
			writeSaaSError(w, codeInvalidRequest, "confirmedGeneration must be a whole number, 0 or more")
			return
		}
		shopFailed(w, "open purchase intent", err)
		return
	}
	var intentID int64
	if res.Intent != nil {
		intentID = res.Intent.ID
	}
	shopAudit("shop_purchase_intent_"+res.Outcome, er, "intent_id", intentID, "product_id", productID, "quantity", qty, "generation", res.Generation)
	status := http.StatusOK
	if res.Outcome == repository.ShopIntentCreated {
		status = http.StatusCreated
	}
	a.writeShopIntent(w, ctx, status, er.scope, res.Outcome, res.Generation, res.Intent)
	if res.Outcome == repository.ShopIntentCreated {
		a.sweepShopIntents(r.Context())
	}
}

// sweepShopIntents runs one bounded cleanup pass after an intent was created. It is best effort:
// a failure is logged and changes nothing for the buyer.
func (a *App) sweepShopIntents(parent context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 2*time.Second)
	defer cancel()
	if _, err := a.Shop.SweepIntents(ctx); err != nil {
		slog.Warn("component=saas_api", "event", "shop_purchase_intent_sweep_failed", "err", err.Error())
	}
}

// handleShopIntent is GET .../shop/purchase-intents/{intentID}: one of the acting user's own
// intents as it stands, with its order once placed. Another buyer's intent is "not found".
func (a *App) handleShopIntent(w http.ResponseWriter, r *http.Request) {
	er, ok := a.shopIntentContext(w, r)
	if !ok {
		return
	}
	id, ok := pathInt64(w, r, "intentID")
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), economyTimeout)
	defer cancel()
	intent, generation, err := a.Shop.Intent(ctx, er.scope, er.user.ID, id)
	if err != nil {
		shopFailed(w, "read purchase intent", err)
		return
	}
	if intent == nil {
		writeSaaSError(w, codePurchaseIntentNotFound, shopIntentNotFoundMessage)
		return
	}
	a.writeShopIntent(w, ctx, http.StatusOK, er.scope, "", generation, intent)
}

type shopIntentCancelBody struct {
	IdempotencyKey string `json:"idempotencyKey"`
}

// handleShopIntentCancel is POST .../shop/purchase-intents/{intentID}/cancel: discard an intent
// that is open and was never sent (outcome CANCELLED). An intent with a send that may be in
// flight, and one that is already closed, is returned as it stands (outcome KEPT). The body names
// the intent's key: an id with another key - a page that still holds an older order - is "not
// found" and cancels nothing.
func (a *App) handleShopIntentCancel(w http.ResponseWriter, r *http.Request) {
	er, ok := a.shopIntentContext(w, r)
	if !ok || !enforceRateLimit(w, a.shopIntentLimiter(), rateLimitKey(r)) {
		return
	}
	id, ok := pathInt64(w, r, "intentID")
	if !ok {
		return
	}
	var body shopIntentCancelBody
	if !decodeFactionBody(w, r, &body) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), economyTimeout)
	defer cancel()
	intent, cancelled, generation, err := a.Shop.CancelIntent(ctx, er.scope, er.user.ID, id, body.IdempotencyKey)
	if err != nil {
		shopFailed(w, "cancel purchase intent", err)
		return
	}
	if intent == nil {
		writeSaaSError(w, codePurchaseIntentNotFound, shopIntentNotFoundMessage)
		return
	}
	outcome := "KEPT"
	if cancelled {
		outcome = "CANCELLED"
		shopAudit("shop_purchase_intent_cancelled", er, "intent_id", intent.ID, "product_id", intent.ProductID)
	}
	a.writeShopIntent(w, ctx, http.StatusOK, er.scope, outcome, generation, intent)
}

// peekShopPurchaseBody reads the purchase request's body and hands it back whole, so the purchase
// decodes it itself with its own limits and errors. ok is false for a body the purchase would
// reject the shape of.
func peekShopPurchaseBody(r *http.Request) (req shop.PurchaseRequest, intentID int64, hasIntentID, ok bool) {
	raw, readErr := io.ReadAll(io.LimitReader(r.Body, maxFactionBody+1))
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(raw), r.Body), r.Body}
	if readErr != nil || len(raw) > maxFactionBody {
		return req, 0, false, false
	}
	var body shopPurchaseBody
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		return req, 0, false, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return req, 0, false, false
	}
	productID, err := strconv.ParseInt(body.ProductID.String(), 10, 64)
	if err != nil || productID <= 0 {
		return req, 0, false, false
	}
	qty, err := strconv.Atoi(body.Quantity.String())
	if err != nil {
		return req, 0, false, false
	}
	req = shop.PurchaseRequest{ProductID: productID, Quantity: qty, IdempotencyKey: body.IdempotencyKey}
	if body.Delivery != nil {
		req.Delivery = &shop.DeliveryInput{X: body.Delivery.X, Z: body.Delivery.Z}
	}
	if body.IntentID != nil {
		id, err := strconv.ParseInt(body.IntentID.String(), 10, 64)
		if err != nil || id <= 0 {
			return req, 0, true, false
		}
		return req, id, true, true
	}
	return req, 0, false, true
}

// shopIntentForPurchase finds the intent a purchase request belongs to: the acting user's intent
// whose key the request carries. A request without "intentId" whose key no intent carries is a
// plain purchase (nil, true): the Discord trader's, a direct API client's, an older website's.
//
// It writes the refusal and returns false when the request names an intent that is not this
// buyer's intent of that key (404 PURCHASE_INTENT_NOT_FOUND), and when the request is not the one
// the intent was confirmed with (409 DUPLICATE_PURCHASE): a key never buys anything but the order
// it was made for. Neither refusal writes or charges anything.
func (a *App) shopIntentForPurchase(w http.ResponseWriter, r *http.Request, er economyRequest) (*repository.ShopIntent, bool) {
	req, intentID, hasIntentID, ok := peekShopPurchaseBody(r)
	if !ok {
		if hasIntentID {
			writeSaaSError(w, codeInvalidRequest, "intentId must be a positive whole number")
			return nil, false
		}
		return nil, true // the purchase itself rejects the body, as before
	}
	ctx, cancel := context.WithTimeout(r.Context(), economyTimeout)
	defer cancel()
	intent, err := a.Shop.IntentForKey(ctx, er.scope, er.user.ID, req.IdempotencyKey)
	if err != nil {
		slog.Warn("component=saas_api", "event", "shop_purchase_intent_check_failed", "organization_id", er.scope.OrganizationID, "installation_id", er.scope.InstallationID, "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not check this order - look in your orders before trying again")
		return nil, false
	}
	if intent == nil || (hasIntentID && intent.ID != intentID) {
		if hasIntentID {
			writeSaaSError(w, codePurchaseIntentNotFound, shopIntentNotFoundMessage)
			return nil, false
		}
		return nil, true
	}
	var coords *repository.DeliveryCoordinates
	if req.Delivery != nil && req.Delivery.X != nil && req.Delivery.Z != nil {
		coords = &repository.DeliveryCoordinates{X: *req.Delivery.X, Z: *req.Delivery.Z}
	}
	if intent.ProductID != req.ProductID || !intent.SameDraft(req.Quantity, coords) || (req.Delivery != nil && coords == nil) {
		writeSaaSError(w, codeDuplicatePurchase, "this idempotency key was already used for a different purchase")
		return nil, false
	}
	return intent, true
}

// beginShopIntentSend records the send of an intent's purchase before the purchase runs. It
// writes 409 PURCHASE_INTENT_CLOSED and returns false when the intent is not open for this buyer
// any more (settled without an order to replay, refused, cancelled, expired, or the buyer's link
// or the game server changed): nothing is sent for it.
func (a *App) beginShopIntentSend(w http.ResponseWriter, r *http.Request, er economyRequest, intent *repository.ShopIntent) bool {
	ctx, cancel := context.WithTimeout(r.Context(), economyTimeout)
	defer cancel()
	ok, err := a.Shop.BeginIntentSend(ctx, er.scope, er.user.ID, er.user.DiscordUserID, intent)
	if err != nil {
		shopFailed(w, "begin purchase intent send", err)
		return false
	}
	if !ok {
		// Another send of this intent may have been accepted since this request was looked up: then
		// this one is a repeat of that order and is answered with it.
		if a.answerAcceptedShopPurchase(w, r, er) {
			return false
		}
		writeSaaSError(w, codePurchaseIntentClosed, shopIntentClosedMessage)
		return false
	}
	return true
}

// shopIntentSendWriter remembers the status a purchase of an intent was answered with.
type shopIntentSendWriter struct {
	http.ResponseWriter
	status int
}

func (s *shopIntentSendWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

// finishShopIntentSend closes the books on one send of an intent. A refusal (4xx) wrote nothing,
// so that send is over; when no other send of the intent can still be in flight the intent is
// REFUSED and the buyer is free to order again. Any other ending - an accepted order (settled by
// the purchase's own transaction), a failure without an answer (5xx), a caller that went away -
// leaves the send unresolved.
func (a *App) finishShopIntentSend(parent context.Context, intentID int64, status int) {
	if status < 400 || status >= 500 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
	defer cancel()
	if err := a.Shop.FinishIntentSend(ctx, intentID); err != nil {
		slog.Warn("component=saas_api", "event", "shop_purchase_intent_finish_failed", "intent_id", intentID, "err", err.Error())
	}
}
