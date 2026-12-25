//go:build integration

package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/economy"
	"github.com/yourname/dayz-killfeed/internal/perkstore"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Phase 2, section 6 (PH10): the rest of the policy matrix - the perk store (purchase, the
// scheduled monthly renewal, the staff refund), the UAV and the battle pass premium - in the
// subscription and installation states that close the shop.
//
// None of these paths asks the billing question or the installation's status today. That is an
// owner decision that has not been made (hardening-phase2/evidence/SHOP-policy-matrix.md), so the
// test pins what happens now and changes nothing: an obligation a player already holds keeps
// renewing, and nothing is evicted.

type p2SellerState struct {
	name      string
	sub       *repository.Subscription
	claimed   bool
	suspended bool
}

func p2SellerStates() []p2SellerState {
	hour := func(d time.Duration) *time.Time { t := time.Now().Add(d); return &t }
	active := &repository.Subscription{Status: repository.SubscriptionActive, ProviderSubscriptionID: "sub_p2"}
	return []p2SellerState{
		{"paid and active", active, true, false},
		{"trial running", &repository.Subscription{Status: repository.SubscriptionTrial, TrialEndsAt: hour(48 * time.Hour)}, true, false},
		{"trial expired [service paused]", &repository.Subscription{Status: repository.SubscriptionTrial, TrialEndsAt: hour(-time.Hour)}, true, false},
		{"payment failed within grace", &repository.Subscription{Status: repository.SubscriptionPastDue, ProviderSubscriptionID: "sub_p2", PastDueSince: hour(-48 * time.Hour)}, true, false},
		{"payment failed past grace [service paused]", &repository.Subscription{Status: repository.SubscriptionPastDue, ProviderSubscriptionID: "sub_p2", PastDueSince: hour(-96 * time.Hour)}, true, false},
		{"canceled [service paused]", &repository.Subscription{Status: repository.SubscriptionCanceled, ProviderSubscriptionID: "sub_p2"}, true, false},
		{"owner grant lapsed [service paused]", &repository.Subscription{Status: repository.SubscriptionActive, OwnerGrantUntil: hour(-time.Hour)}, true, false},
		{"no subscription row [service paused]", nil, true, false},
		{"restored: paid and active again", active, true, false},
		{"server not claimed by any organization", nil, false, false},
		{"installation suspended, subscription active", active, true, true},
	}
}

// enterSellerState puts the world's organization, game server and installation in state s.
func (w *clientAdminWorld) enterSellerState(s p2SellerState) {
	w.t.Helper()
	ctx := context.Background()
	pool := w.a.DB.Pool
	var org any
	if s.claimed {
		org = w.f.OrgID
	}
	if _, err := pool.Exec(ctx, `UPDATE game_servers SET organization_id=$1 WHERE id=$2`, org, w.serverID); err != nil {
		w.t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM subscriptions WHERE organization_id=$1`, w.f.OrgID); err != nil {
		w.t.Fatal(err)
	}
	if s.sub != nil {
		if _, err := pool.Exec(ctx, `
INSERT INTO subscriptions(organization_id, plan, status, provider_subscription_id, trial_ends_at, current_period_start, cancel_at_period_end, owner_grant_until, past_due_since, updated_at)
VALUES($1,'CHAMPION',$2,NULLIF($3,''),$4,$5,$6,$7,$8,NOW())`, w.f.OrgID, s.sub.Status, s.sub.ProviderSubscriptionID, s.sub.TrialEndsAt, s.sub.CurrentPeriodStart,
			s.sub.CancelAtPeriodEnd, s.sub.OwnerGrantUntil, s.sub.PastDueSince); err != nil {
			w.t.Fatal(err)
		}
	}
	var old string
	if err := pool.QueryRow(ctx, `SELECT status FROM installations WHERE id=$1`, w.f.InstallationID).Scan(&old); err != nil {
		w.t.Fatal(err)
	}
	if s.suspended && old != "SUSPENDED" {
		if _, err := pool.Exec(ctx, `UPDATE installations SET status='SUSPENDED' WHERE id=$1`, w.f.InstallationID); err != nil {
			w.t.Fatal(err)
		}
		w.t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `UPDATE installations SET status=$2 WHERE id=$1`, w.f.InstallationID, old)
		})
	}
}

func (w *clientAdminWorld) ledgerSum(playerID int64) (sum, rows int64) {
	w.t.Helper()
	if err := w.a.DB.Pool.QueryRow(context.Background(), `SELECT COALESCE(SUM(amount),0), COUNT(*) FROM point_transactions WHERE guild_id=$1 AND player_id=$2`, w.guildID, playerID).Scan(&sum, &rows); err != nil {
		w.t.Fatal(err)
	}
	return sum, rows
}

func p2Answer(rr *httptest.ResponseRecorder) string {
	if rr.Code == http.StatusOK || rr.Code == http.StatusCreated {
		return p2Accepted
	}
	return fmt.Sprintf("HTTP %d %s", rr.Code, strings.TrimSpace(rr.Body.String()))
}

func TestPH10bPolicyMatrixPerkStore(t *testing.T) {
	const oneTime, monthly = 40, 25
	w := newPerkWorld(t)
	ctx := context.Background()
	once := w.offer(perkstore.Offer{PricePoints: oneTime, Billing: perkstore.BillingOneTime, DurationDays: 90, VIPTierID: &w.tierID})
	sub := w.offer(perkstore.Offer{PricePoints: monthly, Billing: perkstore.BillingMonthly, VIPTierID: &w.tierID})
	ownerOpening := w.balance(w.ownerID)
	var paidNet int64

	for i, s := range p2SellerStates() {
		// A new buyer per state: a player holds an offer once.
		buyer, buyerID := w.player(fmt.Sprintf("MatrixBuyer%d", i), 500)
		opening := w.balance(buyerID)
		var debits, credits int64
		w.enterSellerState(s)
		step := func(what string, delta int64, run func() string) {
			t.Helper()
			before, ownerBefore := w.balance(buyerID), w.balance(w.ownerID)
			if got := run(); got != p2Accepted {
				t.Fatalf("%s / %s: %s - the matrix says it is accepted", s.name, what, got)
			}
			after, ownerAfter := w.balance(buyerID), w.balance(w.ownerID)
			if after-before != delta || ownerAfter-ownerBefore != -delta {
				t.Fatalf("%s / %s: buyer %+d, owner %+d; want %+d and %+d", s.name, what, after-before, ownerAfter-ownerBefore, delta, -delta)
			}
			if delta < 0 {
				debits += -delta
			} else {
				credits += delta
			}
		}
		var onceID, subID int64
		step("perk purchase (website)", -oneTime, func() string {
			rr := w.buy(buyer, once.ID, 0, "")
			if rr.Code == http.StatusCreated {
				onceID = decodeBody[perkBuyResponse](t, rr).Purchase.ID
			}
			return p2Answer(rr)
		})
		step("perk refund (staff, website)", oneTime, func() string {
			return p2Answer(w.call(w.a.handleRefundPerkPurchase, http.MethodPost, w.path(fmt.Sprintf("/perks/purchases/%d/refund", onceID)), w.f.OwnerDiscordID, nil,
				map[string]string{"purchaseID": fmt.Sprint(onceID)}))
		})
		step("monthly perk purchase (website)", -monthly, func() string {
			rr := w.buy(buyer, sub.ID, 0, "")
			if rr.Code == http.StatusCreated {
				subID = decodeBody[perkBuyResponse](t, rr).Purchase.ID
			}
			return p2Answer(rr)
		})
		// The scheduled renewal (runPerkStore, one guild's share of the scheduler tick).
		step("monthly perk renewal (scheduled)", -monthly, func() string {
			p := w.purchase(subID)
			w.a.runPerkStore(ctx, w.guildID, p.ExpiresAt.Add(time.Minute))
			if got := w.purchase(subID); got.Renewals != 1 || got.Status != repository.PerkActive {
				return fmt.Sprintf("not renewed: status %s, renewals %d, reason %s", got.Status, got.Renewals, got.EndReason)
			}
			return p2Accepted
		})
		// Earlier states' subscriptions were renewed for another month, so this run touches
		// only this state's purchase (the balance check above would catch a second charge).
		closing := w.balance(buyerID)
		if opening+credits-debits != closing {
			t.Fatalf("%s: buyer opening %d + credits %d - debits %d != closing %d", s.name, opening, credits, debits, closing)
		}
		// Seed, purchase, refund, monthly purchase, renewal: five rows and no more.
		if sum, rows := w.ledgerSum(buyerID); sum != closing || rows != 5 {
			t.Fatalf("%s: buyer ledger adds up to %d in %d rows, the account holds %d and five rows are due", s.name, sum, rows, closing)
		}
		paidNet += debits - credits
		t.Logf("%s: perk purchase=ACCEPTED; perk refund=ACCEPTED; monthly purchase=ACCEPTED; scheduled renewal=ACCEPTED; opening %d + credits %d - debits %d = closing %d",
			s.name, opening, credits, debits, closing)
	}

	// What the buyers paid net is what the owner's character received, to the point.
	if got := w.balance(w.ownerID) - ownerOpening; got != paidNet {
		t.Fatalf("owner received %d, the buyers paid %d net", got, paidNet)
	}
	if sum, _ := w.ledgerSum(w.ownerID); sum != w.balance(w.ownerID) {
		t.Fatalf("owner: ledger adds up to %d, the account holds %d", sum, w.balance(w.ownerID))
	}
	t.Logf("reconciliation: the buyers paid %d net, the owner's character received %d", paidNet, w.balance(w.ownerID)-ownerOpening)
}

func TestPH10bPolicyMatrixUAVAndBattlePass(t *testing.T) {
	const uavPrice, premium = 100, 300
	pw := newProgressionWorld(t)
	ctx := context.Background()
	pool := pw.a.DB.Pool
	pw.a.UAV = repository.NewUAVRepository(pool)
	path := pw.playerPath()
	if code, body := pw.put(pw.a.handleSaveUAV, "/map/uav", pw.f.OwnerDiscordID, repository.UAVSettings{Enabled: true, BlockMinutes: 15, BasicPrice: uavPrice, PrecisionEnabled: true, PrecisionPrice: 300, GhostPrice: 200, MaxBlocks: 4, ShareFaction: true}); code != http.StatusOK {
		t.Fatalf("UAV settings: %d %v", code, body)
	}
	season := repository.BattlePassSeason{Name: "P2 matrix season", Levels: 5, XPPerLevel: 100, PremiumPrice: premium, EndsAt: time.Now().UTC().AddDate(0, 0, 30)}
	if rr := pw.call(pw.a.handleCreateBattlePass, http.MethodPost, pw.path("/battle-pass"), pw.f.OwnerDiscordID, season, nil); rr.Code != http.StatusOK {
		t.Fatalf("season: %d %s", rr.Code, rr.Body.String())
	}

	for i, s := range p2SellerStates() {
		// A new linked player per state: the premium track is bought once per player.
		user := syncUser(t, pw.a, fmt.Sprintf("p2-matrix-%d-%d", i, standoutSeq.Add(1)), fmt.Sprintf("Matrix%d", i))
		player := pw.player(fmt.Sprintf("Matrix%d", i))
		if _, err := pool.Exec(ctx, `INSERT INTO player_links(guild_id, player_id, discord_user_id, status) VALUES($1,$2,$3,'VERIFIED')`, pw.guildID, player, user.DiscordUserID); err != nil {
			t.Fatal(err)
		}
		pw.connectPlayer(player, time.Now().UTC().Add(-10*time.Minute)) // seen on this installation's server
		if _, err := pw.a.EconomyService.Credit(ctx, economy.Request{GuildID: pw.guildID, PlayerID: player, Amount: 1000, Type: economy.TypeSystemReward, ReferenceID: "p2-matrix-" + strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
		pw.enterSellerState(s)
		opening := pw.balance(t, player)

		if got := p2Answer(pw.call(pw.a.handleBuyUAV, http.MethodPost, "/api/saas/player/servers/x/map/uav", user.DiscordUserID,
			buyUAVBody{Tier: "BASIC", Blocks: 1, IdempotencyKey: idemKeyFor("p2-uav")}, path)); got != p2Accepted {
			t.Fatalf("%s / UAV purchase: %s - the matrix says it is accepted", s.name, got)
		}
		if b := pw.balance(t, player); b != opening-uavPrice {
			t.Fatalf("%s / UAV purchase: balance %d, want %d", s.name, b, opening-uavPrice)
		}
		if got := p2Answer(pw.call(pw.a.handleBuyBattlePassPremium, http.MethodPost, "/api/saas/player/servers/x/battle-pass/premium", user.DiscordUserID, map[string]any{}, path)); got != p2Accepted {
			t.Fatalf("%s / battle pass premium: %s - the matrix says it is accepted", s.name, got)
		}
		closing := pw.balance(t, player)
		if closing != opening-uavPrice-premium {
			t.Fatalf("%s / battle pass premium: balance %d, want %d", s.name, closing, opening-uavPrice-premium)
		}
		// One debit each, and the account is what its ledger adds up to.
		if sum, rows := pw.ledgerSum(player); sum != closing || rows != 3 {
			t.Fatalf("%s: ledger adds up to %d in %d rows; the account holds %d and three rows are due (seed, UAV, premium)", s.name, sum, rows, closing)
		}
		t.Logf("%s: UAV purchase=ACCEPTED; battle pass premium=ACCEPTED; opening %d - debits %d = closing %d", s.name, opening, uavPrice+premium, closing)
	}
}
