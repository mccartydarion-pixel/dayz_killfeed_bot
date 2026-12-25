package app

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
)

// The shop's "takes new orders" decision (shop_order_decision.go), shown before checkout: to the
// website as GET .../shop/eligibility and to the Discord trader as TraderTakesOrders. Neither
// charges or reserves anything, and neither replaces the purchase paths' own checks.

// shopEligibilityResponse is GET .../shop/eligibility. It carries the decision and nothing about
// the subscription behind it: no plan, no status, no dates, no amounts.
type shopEligibilityResponse struct {
	// CanPurchase is true only when State is AVAILABLE.
	CanPurchase bool `json:"canPurchase"`
	// State is AVAILABLE, UNAVAILABLE or UNKNOWN (the decision could not be read right now).
	State string `json:"state"`
	// Reason is null when available; otherwise the code a purchase would be refused with
	// (PLAN_FEATURE_REQUIRED, BILLING_REQUIRED, INSTALLATION_SUSPENDED, NO_GAME_SERVER) or
	// CHECK_FAILED for UNKNOWN.
	Reason *string `json:"reason"`
	// Message is text a buyer can be shown; null when available.
	Message   *string `json:"message"`
	CheckedAt string  `json:"checkedAt"`
}

const (
	shopEligibilityAvailable   = "AVAILABLE"
	shopEligibilityUnavailable = "UNAVAILABLE"
	shopEligibilityUnknown     = "UNKNOWN"
	shopEligibilityCheckFailed = "CHECK_FAILED"

	shopSuspendedMessage   = "the shop is paused for this server right now - nothing can be bought"
	shopNoServerMessage    = "this server has no game server selected yet, so the shop is not taking orders"
	shopPlanMessage        = "the shop is not part of this server's Champion plan"
	shopCheckFailedMessage = "the shop could not be checked right now - try again in a moment"
)

func shopEligibilityOf(state shopOrderState, err error, now time.Time) shopEligibilityResponse {
	out := shopEligibilityResponse{State: shopEligibilityUnavailable, CheckedAt: rfc3339(now)}
	set := func(reason, message string) {
		out.Reason, out.Message = &reason, &message
	}
	switch {
	case err != nil:
		out.State = shopEligibilityUnknown
		set(shopEligibilityCheckFailed, shopCheckFailedMessage)
	case state == shopOrdersAvailable:
		out.CanPurchase, out.State = true, shopEligibilityAvailable
	case state == shopOrdersPlanRequired:
		set(string(state), shopPlanMessage)
	case state == shopOrdersBilling:
		set(string(state), shopBillingPausedMessage)
	case state == shopOrdersSuspended:
		set(string(state), shopSuspendedMessage)
	case state == shopOrdersNoGameServer:
		set(string(state), shopNoServerMessage)
	default:
		out.State = shopEligibilityUnknown
		set(shopEligibilityCheckFailed, shopCheckFailedMessage)
	}
	return out
}

// handleShopEligibility is GET .../shop/eligibility: whether this installation's shop takes a new
// order right now, for the acting user's page. Authentication, the acting user and the
// organization/installation scope are checked exactly as on the other shop routes and fail with
// their usual errors (401, 403, 404); a plan or billing refusal is not an error here, it is the
// answer. It reads nothing about the buyer or any product, and it never charges: the purchase
// route decides again when the order is placed.
func (a *App) handleShopEligibility(w http.ResponseWriter, r *http.Request) {
	if a.Shop == nil {
		writeSaaSError(w, codeInternalError, "shop unavailable")
		return
	}
	er, ok := a.scopedContext(w, r, "")
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	state, err := a.shopOrderDecision(ctx, er.scope)
	if err != nil {
		slog.Warn("component=saas_api", "event", "shop_eligibility_check_failed", "organization_id", er.scope.OrganizationID, "installation_id", er.scope.InstallationID, "err", err.Error())
	}
	writeSaaSJSON(w, http.StatusOK, shopEligibilityOf(state, err, time.Now()))
}

// TraderTakesOrders is discord.TraderOrderGate: nil when installationID's trader takes a new order
// right now, or the refusal TraderBuy would answer with before it looks at the buyer or the item.
// A state that cannot be read is returned as the lookup's own error (never as a billing refusal).
func (b *traderBackend) TraderTakesOrders(ctx context.Context, discordGuildID string, installationID int64) error {
	scope, err := b.scope(ctx, discordGuildID, installationID) // the plan check is in here, as for TraderBuy
	if err != nil {
		return traderErr(err)
	}
	state, err := b.a.shopOrderDecision(ctx, scope)
	if err != nil {
		return err
	}
	switch state {
	case shopOrdersPlanRequired:
		return discord.ErrTraderPlan
	case shopOrdersBilling:
		return discord.ErrTraderBilling
	case shopOrdersSuspended:
		return discord.ErrTraderSuspended
	case shopOrdersNoGameServer:
		return discord.ErrTraderNoServer
	}
	return nil
}
