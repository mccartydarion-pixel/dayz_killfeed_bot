package app

import (
	"context"

	"github.com/yourname/dayz-killfeed/internal/entitlements"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Whether a shop takes new orders: one decision, read by every surface.
//
// A new shop order (website checkout, Discord trader) is refused by the seller's side for four
// reasons that have nothing to do with the buyer or the product, checked in this order by both
// purchase paths:
//
//	PLAN_FEATURE_REQUIRED   the organization's plan does not include the shop
//	                        (requirePlanFeature in shopContext; traderBackend.planAllows)
//	BILLING_REQUIRED        the organization's service is paused for billing
//	                        (shopBillingPaused: requireShopBilling; TraderBuy)
//	INSTALLATION_SUSPENDED  the installation is suspended (shop.Service.Purchase)
//	NO_GAME_SERVER          the installation has no game server selected (shop.Service.Purchase)
//
// shopOrderDecision is those four checks as one answer, built from the same functions the
// purchase paths call, so a page or a panel can say "unavailable" before the buyer reaches
// checkout. It decides nothing by itself: the purchase paths keep their own checks and run them
// again on every order, because the answer can change between the view and the click.
//
// It covers the shop and the Discord trader only. Perks, base rent, the battle pass, the UAV,
// the security services and admin adjustments do not ask the billing question today, and this
// file does not make them (hardening/evidence/PH10-debit-matrix.md).

// shopOrderState is the seller-side answer for one installation.
type shopOrderState string

const (
	shopOrdersAvailable    shopOrderState = "AVAILABLE"
	shopOrdersPlanRequired shopOrderState = codePlanFeatureRequired
	shopOrdersBilling      shopOrderState = codeBillingRequired
	shopOrdersSuspended    shopOrderState = "INSTALLATION_SUSPENDED"
	shopOrdersNoGameServer shopOrderState = "NO_GAME_SERVER"
)

// shopOrderDecision answers whether scope's shop takes a new order right now. An error means the
// answer could not be read (the plan or the subscription lookup failed): the purchase paths refuse
// on that too, without calling it a billing refusal, and so must the caller.
func (a *App) shopOrderDecision(ctx context.Context, scope repository.EconomyScope) (shopOrderState, error) {
	if entitlements.Enforced() {
		plan, err := a.organizationPlan(ctx, scope.OrganizationID)
		if err != nil {
			return "", err
		}
		if !entitlements.Has(plan, entitlements.Economy) {
			return shopOrdersPlanRequired, nil
		}
	}
	paused, err := a.shopBillingPaused(ctx, scope)
	if err != nil {
		return "", err
	}
	switch {
	case paused:
		return shopOrdersBilling, nil
	case scope.Status == "SUSPENDED":
		return shopOrdersSuspended, nil
	case scope.ServerID == 0:
		return shopOrdersNoGameServer, nil
	}
	return shopOrdersAvailable, nil
}
