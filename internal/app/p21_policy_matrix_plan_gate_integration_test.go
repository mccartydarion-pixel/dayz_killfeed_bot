//go:build integration

package app

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/economy"
	"github.com/yourname/dayz-killfeed/internal/entitlements"
	"github.com/yourname/dayz-killfeed/internal/perkstore"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Phase 2.1, section 6: the row the Phase 2 policy matrix left without a test - plan gating
// switched on and the organization on a plan without the paid features - for the perk store (a new
// purchase, the scheduled renewal of a perk bought earlier, the staff refund), the UAV and the
// battle pass premium. The shop's and the trader's plan refusal is covered by
// TestF5ShopBillingPauseAndPlanGating and the Phase 1 PH10 tests.
//
// This pins what the code does today and changes none of it. Whether a renewal, a UAV or a battle
// pass should stop on a plan without the feature is an owner decision (matrix item 5).

func TestP21PolicyMatrixPlanGatePerkStore(t *testing.T) {
	const oneTime, monthly = 40, 25
	w := newPerkWorld(t)
	ctx := context.Background()
	once := w.offer(perkstore.Offer{PricePoints: oneTime, Billing: perkstore.BillingOneTime, DurationDays: 90, VIPTierID: &w.tierID})
	sub := w.offer(perkstore.Offer{PricePoints: monthly, Billing: perkstore.BillingMonthly, VIPTierID: &w.tierID})
	active := p2SellerStates()[0]
	w.enterSellerState(active)

	// Bought while the plan had the perk store: one perk of each kind.
	holder, holderID := w.player("P21PlanHolder", 500)
	var onceID, subID int64
	if rr := w.buy(holder, once.ID, 0, ""); rr.Code != http.StatusCreated {
		t.Fatalf("one-time perk on the Champion plan: %s", p2Answer(rr))
	} else {
		onceID = decodeBody[perkBuyResponse](t, rr).Purchase.ID
	}
	if rr := w.buy(holder, sub.ID, 0, ""); rr.Code != http.StatusCreated {
		t.Fatalf("monthly perk on the Champion plan: %s", p2Answer(rr))
	} else {
		subID = decodeBody[perkBuyResponse](t, rr).Purchase.ID
	}

	// The organization moves to the plan without the paid features, and plan gating is on.
	enforcePlanGating(t)
	setOrgPlan(t, w.a, w.f.OrgID, entitlements.PlanSurvivor)

	// A new purchase is refused by the plan gate, with no effect on any account.
	buyer, buyerID := w.player("P21PlanBuyer", 500)
	buyerOpening, ownerOpening := w.balance(buyerID), w.balance(w.ownerID)
	for _, offer := range []int64{once.ID, sub.ID} {
		rr := w.buy(buyer, offer, 0, "")
		if rr.Code != http.StatusForbidden || decodeBody[map[string]map[string]string](t, rr)["error"]["code"] != codePlanFeatureRequired {
			t.Fatalf("perk purchase on a plan without the perk store: %s; want 403 %s", p2Answer(rr), codePlanFeatureRequired)
		}
	}
	if _, rows := w.ledgerSum(buyerID); w.balance(buyerID) != buyerOpening || rows != 1 || w.balance(w.ownerID) != ownerOpening {
		t.Fatalf("a refused perk purchase had effects: buyer %d -> %d (%d ledger rows), owner %d -> %d", buyerOpening, w.balance(buyerID), rows, ownerOpening, w.balance(w.ownerID))
	}

	// The scheduled renewal of the perk bought earlier does not ask the plan: it charges as before.
	holderBefore, ownerBefore := w.balance(holderID), w.balance(w.ownerID)
	p := w.purchase(subID)
	w.a.runPerkStore(ctx, w.guildID, p.ExpiresAt.Add(time.Minute))
	got := w.purchase(subID)
	if got.Renewals != 1 || got.Status != repository.PerkActive || w.balance(holderID) != holderBefore-monthly || w.balance(w.ownerID) != ownerBefore+monthly {
		t.Fatalf("scheduled renewal on a plan without the perk store: status %s, renewals %d, reason %s; holder %d -> %d, owner %d -> %d; today it renews and charges %d",
			got.Status, got.Renewals, got.EndReason, holderBefore, w.balance(holderID), ownerBefore, w.balance(w.ownerID), monthly)
	}

	// The staff refund of the one-time perk: recorded as it answers today.
	holderBefore, ownerBefore = w.balance(holderID), w.balance(w.ownerID)
	refund := w.call(w.a.handleRefundPerkPurchase, http.MethodPost, w.path(fmt.Sprintf("/perks/purchases/%d/refund", onceID)), w.f.OwnerDiscordID, nil, map[string]string{"purchaseID": fmt.Sprint(onceID)})
	t.Logf("plan without the perk store, gating on: perk purchase=403 %s (zero effects); scheduled renewal=ACCEPTED (-%d); staff refund=%s (holder %+d, owner %+d)",
		codePlanFeatureRequired, monthly, p2Answer(refund), w.balance(holderID)-holderBefore, w.balance(w.ownerID)-ownerBefore)
	if refund.Code != http.StatusForbidden || w.balance(holderID) != holderBefore || w.balance(w.ownerID) != ownerBefore {
		t.Fatalf("staff refund on a plan without the perk store: %s, holder %+d; today it is refused by the plan gate with no effect", p2Answer(refund), w.balance(holderID)-holderBefore)
	}
	// Every account is what its ledger adds up to.
	for name, id := range map[string]int64{"holder": holderID, "buyer": buyerID, "owner": w.ownerID} {
		if sum, _ := w.ledgerSum(id); sum != w.balance(id) {
			t.Fatalf("%s: ledger adds up to %d, the account holds %d", name, sum, w.balance(id))
		}
	}
}

func TestP21PolicyMatrixPlanGateUAVAndBattlePass(t *testing.T) {
	const uavPrice, premium = 100, 300
	pw := newProgressionWorld(t)
	ctx := context.Background()
	pool := pw.a.DB.Pool
	pw.a.UAV = repository.NewUAVRepository(pool)
	path := pw.playerPath()
	if code, body := pw.put(pw.a.handleSaveUAV, "/map/uav", pw.f.OwnerDiscordID, repository.UAVSettings{Enabled: true, BlockMinutes: 15, BasicPrice: uavPrice, PrecisionEnabled: true, PrecisionPrice: 300, GhostPrice: 200, MaxBlocks: 4, ShareFaction: true}); code != http.StatusOK {
		t.Fatalf("UAV settings: %d %v", code, body)
	}
	season := repository.BattlePassSeason{Name: "P21 plan season", Levels: 5, XPPerLevel: 100, PremiumPrice: premium, EndsAt: time.Now().UTC().AddDate(0, 0, 30)}
	if rr := pw.call(pw.a.handleCreateBattlePass, http.MethodPost, pw.path("/battle-pass"), pw.f.OwnerDiscordID, season, nil); rr.Code != http.StatusOK {
		t.Fatalf("season: %d %s", rr.Code, rr.Body.String())
	}
	user := syncUser(t, pw.a, fmt.Sprintf("p21-plan-%d", standoutSeq.Add(1)), "P21Plan")
	player := pw.player("P21Plan")
	if _, err := pool.Exec(ctx, `INSERT INTO player_links(guild_id, player_id, discord_user_id, status) VALUES($1,$2,$3,'VERIFIED')`, pw.guildID, player, user.DiscordUserID); err != nil {
		t.Fatal(err)
	}
	pw.connectPlayer(player, time.Now().UTC().Add(-10*time.Minute))
	if _, err := pw.a.EconomyService.Credit(ctx, economy.Request{GuildID: pw.guildID, PlayerID: player, Amount: 1000, Type: economy.TypeSystemReward, ReferenceID: "p21-plan-" + strconv.FormatInt(player, 10)}); err != nil {
		t.Fatal(err)
	}
	pw.enterSellerState(p2SellerStates()[0])
	enforcePlanGating(t)
	setOrgPlan(t, pw.a, pw.f.OrgID, entitlements.PlanSurvivor)
	opening := pw.balance(t, player)

	uav := p2Answer(pw.call(pw.a.handleBuyUAV, http.MethodPost, "/api/saas/player/servers/x/map/uav", user.DiscordUserID, buyUAVBody{Tier: "BASIC", Blocks: 1, IdempotencyKey: idemKeyFor("p21-uav")}, path))
	afterUAV := pw.balance(t, player)
	pass := p2Answer(pw.call(pw.a.handleBuyBattlePassPremium, http.MethodPost, "/api/saas/player/servers/x/battle-pass/premium", user.DiscordUserID, map[string]any{}, path))
	closing := pw.balance(t, player)
	sum, rows := pw.ledgerSum(player)
	t.Logf("plan without the paid features, gating on: UAV purchase=%s (%+d); battle pass premium=%s (%+d); opening %d, closing %d, ledger %d in %d rows",
		uav, afterUAV-opening, pass, closing-afterUAV, opening, closing, sum, rows)
	if sum != closing {
		t.Fatalf("ledger adds up to %d, the account holds %d", sum, closing)
	}
	// PIN: filled in from the first run of this test (see the log line above).
	wantUAV, wantPass := p21PlanGateUAV, p21PlanGatePass
	if (uav == p2Accepted) != wantUAV || (pass == p2Accepted) != wantPass {
		t.Fatalf("UAV accepted=%v (pinned %v), battle pass premium accepted=%v (pinned %v): the behaviour on a plan without the paid features changed", uav == p2Accepted, wantUAV, pass == p2Accepted, wantPass)
	}
	wantClosing := opening
	if wantUAV {
		wantClosing -= uavPrice
	}
	if wantPass {
		wantClosing -= premium
	}
	if closing != wantClosing {
		t.Fatalf("closing balance %d, want %d: an accepted purchase debits once and a refused one not at all", closing, wantClosing)
	}
}

// What the code does today on a plan without the paid features with gating on.
const p21PlanGateUAV, p21PlanGatePass = true, true
