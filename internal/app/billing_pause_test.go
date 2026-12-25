package app

import (
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// servicePausedCase is one subscription state and what servicePaused says about it for a
// customer organization (one no platform owner owns).
type servicePausedCase struct {
	name string
	sub  *repository.Subscription
	want bool
}

// servicePausedCases is the table of TestServicePaused, with every date relative to now. The
// shop's billing refusal is pinned against the same table (f5_shop_billing_pause_integration_test.go),
// so the two cannot drift apart.
func servicePausedCases(now time.Time) []servicePausedCase {
	ago := func(d time.Duration) *time.Time { t := now.Add(-d); return &t }
	in := func(d time.Duration) *time.Time { t := now.Add(d); return &t }
	return []servicePausedCase{
		{"no subscription row", nil, true},
		{"trial running", &repository.Subscription{Status: repository.SubscriptionTrial, TrialEndsAt: in(48 * time.Hour)}, false},
		{"trial expired", &repository.Subscription{Status: repository.SubscriptionTrial, TrialEndsAt: ago(time.Hour)}, true},
		{"paid and active", &repository.Subscription{Status: repository.SubscriptionActive, ProviderSubscriptionID: "sub_1"}, false},
		{"payment failed within grace", &repository.Subscription{Status: repository.SubscriptionPastDue, ProviderSubscriptionID: "sub_1", CurrentPeriodStart: ago(2 * 24 * time.Hour)}, false},
		{"payment failed past grace", &repository.Subscription{Status: repository.SubscriptionPastDue, ProviderSubscriptionID: "sub_1", CurrentPeriodStart: ago(4 * 24 * time.Hour)}, true},
		// Stripe's dunning retries move current_period_start and updated_at; the first failure wins.
		{"dunning retry does not restart the grace", &repository.Subscription{Status: repository.SubscriptionPastDue, ProviderSubscriptionID: "sub_1", PastDueSince: ago(4 * 24 * time.Hour), CurrentPeriodStart: ago(time.Hour), UpdatedAt: now.Add(-time.Hour)}, true},
		{"first failure within grace", &repository.Subscription{Status: repository.SubscriptionPastDue, ProviderSubscriptionID: "sub_1", PastDueSince: ago(2 * 24 * time.Hour), CurrentPeriodStart: ago(30 * 24 * time.Hour)}, false},
		{"canceled", &repository.Subscription{Status: repository.SubscriptionCanceled, ProviderSubscriptionID: "sub_1"}, true},
		{"suspended", &repository.Subscription{Status: repository.SubscriptionSuspended, ProviderSubscriptionID: "sub_1"}, true},
		{"owner grant open-ended", &repository.Subscription{Status: repository.SubscriptionActive}, false},
		{"owner grant lapsed", &repository.Subscription{Status: repository.SubscriptionActive, OwnerGrantUntil: ago(time.Hour)}, true},
		{"owner grant not yet lapsed", &repository.Subscription{Status: repository.SubscriptionActive, OwnerGrantUntil: in(time.Hour)}, false},
		{"paid, cancel scheduled", &repository.Subscription{Status: repository.SubscriptionActive, ProviderSubscriptionID: "sub_1", CancelAtPeriodEnd: true}, false},
		{"inactive, never trialed", &repository.Subscription{Status: repository.SubscriptionInactive}, true},
		{"inactive after a trial", &repository.Subscription{Status: repository.SubscriptionInactive, TrialEndsAt: ago(24 * time.Hour)}, true},
	}
}

func TestServicePaused(t *testing.T) {
	now := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	const org = 987654321

	for _, tc := range servicePausedCases(now) {
		t.Run(tc.name, func(t *testing.T) {
			if got := servicePaused(org, tc.sub, now); got != tc.want {
				t.Fatalf("servicePaused = %v, want %v", got, tc.want)
			}
		})
	}
}
