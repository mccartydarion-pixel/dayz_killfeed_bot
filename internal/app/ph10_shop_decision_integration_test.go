//go:build integration

package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/entitlements"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// PH10: shopOrderDecision is the one statement of "this shop takes a new order", and it agrees
// with what the website purchase and the Discord trader purchase do, state by state. Over the
// real routes, the real trader backend and a real PostgreSQL; the world is F5's
// (f5_shop_billing_pause_integration_test.go).

func (f *f5World) decision() (shopOrderState, error) {
	f.t.Helper()
	scope, err := f.a.EconomyAccounts.Scope(context.Background(), f.a1.OrgID, f.a1.InstallationID)
	if err != nil {
		f.t.Fatal(err)
	}
	return f.a.shopOrderDecision(context.Background(), scope)
}

// Every state of servicePaused's own table (a payment retry inside and past the 3-day grace, a
// dunning retry that must not restart it, a trial running and expired, cancelled, suspended, no
// row, the platform owner's grant ...): the decision is BILLING_REQUIRED exactly when both
// purchase paths refuse for billing, and AVAILABLE exactly when both accept.
func TestPH10ShopDecisionMatchesBothPurchasePaths(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	if pastDueGrace != 3*24*time.Hour {
		t.Fatalf("past-due grace is %s, reviewed as 3 days", pastDueGrace)
	}
	cases := servicePausedCases(time.Now())
	if len(cases) < 12 {
		t.Fatalf("servicePaused table has %d cases", len(cases))
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f.setSub(tc.sub)
			state, err := f.decision()
			if err != nil {
				t.Fatal(err)
			}
			before := f.state()
			web := f.buy(f.a1, f.player, f.item, 1, idemKeyFor("ph10-web"))
			_, traderBuyErr := f.traderBuy(idemKeyFor("ph10-trader"))
			after := f.state()
			if tc.want {
				if state != shopOrdersBilling {
					t.Fatalf("paused: decision %q", state)
				}
				f.wantBillingRefusal(web, "website purchase")
				if !errors.Is(traderBuyErr, discord.ErrTraderBilling) {
					t.Fatalf("paused: trader purchase %v", traderBuyErr)
				}
				if after != before {
					t.Fatalf("a refused purchase changed something:\nbefore %+v\nafter  %+v", before, after)
				}
				return
			}
			if state != shopOrdersAvailable {
				t.Fatalf("entitled: decision %q", state)
			}
			if web.Status != http.StatusCreated || traderBuyErr != nil {
				t.Fatalf("entitled: website %d %s, trader %v", web.Status, web.Body, traderBuyErr)
			}
		})
	}
	f.allIntegrity(f.a1)
}

// Suspension, restoration and expiry in sequence on one organization, with one order key sent at
// every step: refused while paused, accepted once after restoration, never twice. The key is sent
// first while the shop is paused, so every paused step sees a request with no order behind it.
func TestPH10ShopDecisionThroughRetryExpiryAndRestoration(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	now := time.Now()
	ago := func(d time.Duration) *time.Time { v := now.Add(-d); return &v }
	key := idemKeyFor("ph10-seq")
	steps := []struct {
		name string
		sub  *repository.Subscription
		want shopOrderState
	}{
		{"retry on day 4 moved the period, not the first failure", &repository.Subscription{Status: repository.SubscriptionPastDue, ProviderSubscriptionID: "sub_ph10", PastDueSince: ago(4 * 24 * time.Hour), CurrentPeriodStart: ago(time.Hour)}, shopOrdersBilling},
		{"suspended", &repository.Subscription{Status: repository.SubscriptionSuspended, ProviderSubscriptionID: "sub_ph10"}, shopOrdersBilling},
		{"cancelled (expired)", &repository.Subscription{Status: repository.SubscriptionCanceled, ProviderSubscriptionID: "sub_ph10"}, shopOrdersBilling},
		{"trial expired", &repository.Subscription{Status: repository.SubscriptionTrial, TrialEndsAt: ago(time.Hour)}, shopOrdersBilling},
		{"restored", &repository.Subscription{Status: repository.SubscriptionActive, ProviderSubscriptionID: "sub_ph10"}, shopOrdersAvailable},
		{"second payment failure, day 1 of the grace", &repository.Subscription{Status: repository.SubscriptionPastDue, ProviderSubscriptionID: "sub_ph10", PastDueSince: ago(24 * time.Hour)}, shopOrdersAvailable},
		{"past the grace again: the key now names an accepted order", &repository.Subscription{Status: repository.SubscriptionPastDue, ProviderSubscriptionID: "sub_ph10", PastDueSince: ago(4 * 24 * time.Hour)}, shopOrdersBilling},
	}
	opening := f.state()
	accepted := 0
	for _, st := range steps {
		f.setSub(st.sub)
		stored, err := f.a.SaaSSubscriptions.GetForOrganization(context.Background(), f.a1.OrgID)
		if err != nil {
			t.Fatal(err)
		}
		if paused := servicePaused(f.a1.OrgID, stored, time.Now()); paused != (st.want == shopOrdersBilling) {
			t.Fatalf("%s: servicePaused = %v", st.name, paused)
		}
		state, err := f.decision()
		if err != nil || state != st.want {
			t.Fatalf("%s: decision %q %v, want %q", st.name, state, err, st.want)
		}
		before := f.state()
		web := f.buy(f.a1, f.player, f.item, 1, key)
		if st.want == shopOrdersBilling {
			if accepted == 0 {
				f.wantBillingRefusal(web, st.name)
			} else if web.Status != http.StatusOK || web.JSON(t)["duplicate"] != true {
				// The key's order was accepted in an earlier step: the repeat is that order.
				t.Fatalf("%s: a repeat of the accepted order: %d %s", st.name, web.Status, web.Body)
			}
			// A new request is refused in every paused step.
			f.wantBillingRefusal(f.buy(f.a1, f.player, f.item, 1, idemKeyFor("ph10-seq-new")), st.name+", a new order")
			if got := f.state(); got != before {
				t.Fatalf("%s: a refused purchase changed something: %+v -> %+v", st.name, before, got)
			}
			continue
		}
		if web.Status != http.StatusCreated && web.Status != http.StatusOK {
			t.Fatalf("%s: website purchase %d %s", st.name, web.Status, web.Body)
		}
		if web.Status == http.StatusCreated {
			accepted++
		}
	}
	closing := f.state()
	if accepted != 1 || closing.Purchases != opening.Purchases+1 || closing.Balance != opening.Balance-f5Price || closing.LedgerRows != opening.LedgerRows+1 {
		t.Fatalf("%d accepted; opening %+v closing %+v", accepted, opening, closing)
	}
	f.allIntegrity(f.a1)
}

// The decision's other answers, each as the purchase paths give it: the plan before billing, a
// suspended installation after it, an unreadable subscription as an error and never as a billing
// refusal, an unclaimed server as not paused.
func TestPH10ShopDecisionOtherAnswers(t *testing.T) {
	f := newF5World(t, newFactionWorld(t))
	ctx := context.Background()
	pool := f.a.DB.Pool

	f.claimServer(false) // no organization is billed for this server: never paused (shopBillingPaused)
	f.setSub(nil)
	if state, err := f.decision(); err != nil || state != shopOrdersAvailable {
		t.Fatalf("unclaimed server: %q %v", state, err)
	}
	f.expect(f.buy(f.a1, f.player, f.item, 1, idemKeyFor("ph10-unclaimed")), http.StatusCreated, "unclaimed server purchase")
	f.claimServer(true)
	if state, err := f.decision(); err != nil || state != shopOrdersBilling {
		t.Fatalf("claimed server without a subscription: %q %v", state, err)
	}

	func() {
		enforcePlanGating(t)
		defer entitlements.SetEnforced(false)
		f.setSub(&repository.Subscription{Status: repository.SubscriptionCanceled, ProviderSubscriptionID: "sub_ph10", Plan: entitlements.PlanSurvivor})
		if state, err := f.decision(); err != nil || state != shopOrdersPlanRequired {
			t.Fatalf("plan without the shop, unpaid: %q %v", state, err)
		}
		web := f.buy(f.a1, f.player, f.item, 1, idemKeyFor("ph10-plan"))
		if web.Status != http.StatusForbidden || planErrorCode(t, web) != codePlanFeatureRequired {
			t.Fatalf("website purchase: %d %s", web.Status, web.Body)
		}
		if _, err := f.traderBuy(idemKeyFor("ph10-plan-trader")); !errors.Is(err, discord.ErrTraderPlan) {
			t.Fatalf("trader purchase: %v", err)
		}
	}()

	if _, err := pool.Exec(ctx, `UPDATE installations SET status='SUSPENDED' WHERE id=$1`, f.a1.InstallationID); err != nil {
		t.Fatal(err)
	}
	f.setSub(&repository.Subscription{Status: repository.SubscriptionActive, ProviderSubscriptionID: "sub_ph10"})
	if state, err := f.decision(); err != nil || state != shopOrdersSuspended {
		t.Fatalf("suspended installation: %q %v", state, err)
	}
	if web := f.buy(f.a1, f.player, f.item, 1, idemKeyFor("ph10-susp")); web.Status != http.StatusConflict {
		t.Fatalf("suspended installation, website purchase: %d %s", web.Status, web.Body)
	}
	if _, err := f.traderBuy(idemKeyFor("ph10-susp-trader")); !errors.Is(err, discord.ErrTraderSuspended) {
		t.Fatalf("suspended installation, trader purchase: %v", err)
	}
	f.setSub(&repository.Subscription{Status: repository.SubscriptionCanceled, ProviderSubscriptionID: "sub_ph10"})
	if state, err := f.decision(); err != nil || state != shopOrdersBilling {
		t.Fatalf("suspended and unpaid: %q %v", state, err)
	}
	f.wantBillingRefusal(f.buy(f.a1, f.player, f.item, 1, idemKeyFor("ph10-susp2")), "suspended and unpaid")

	closed, err := pgxpool.New(ctx, os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	f.a.Servers = repository.NewServerRepository(closed)
	if state, err := f.decision(); err == nil || state != "" {
		t.Fatalf("unreadable subscription: %q %v", state, err)
	}
}
