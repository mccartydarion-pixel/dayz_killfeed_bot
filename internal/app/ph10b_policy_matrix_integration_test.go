//go:build integration

package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/economy"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Phase 2, section 6 (PH10): the policy matrix as it runs today, pinned.
//
// Every operation that moves Champion Points (and the ones that close an accepted order) is run in
// every subscription state of servicePaused's table, on a server no organization owns, after a
// restoration, on a suspended installation and with a subscription that cannot be read. The test
// states what each path answers in each state - it decides nothing. Where the answer is a policy
// choice the owner has not made (hardening-phase2/evidence/SHOP-policy-matrix.md) the current
// answer is pinned as it is, so that changing it is a decision and not an accident.
//
// The pass condition it holds on the way: a denied action writes no ledger row, no order, no
// payment, no fulfilment and no announcement; and for the buyer's account
// opening balance + credits - debits = closing balance, with the credits and debits being exactly
// the accepted operations.

const (
	p2RentPrice      = 30
	p2AlarmPrice     = 70
	p2WebGrant       = 11
	p2WebDebit       = 7
	p2DiscordCredit  = 5
	p2DiscordDebit   = 3
	p2Accepted       = "ACCEPTED"
	p2CheckFailed    = "CHECK_FAILED" // the path answered "could not tell", not a refusal reason
	p2InstallationNo = "INSTALLATION_SUSPENDED"
)

// ph10bWorld is F5's world with base rent switched on for one of the buyer's bases and the raid alarm
// for sale, so every debit path that lives in this world can run.
type ph10bWorld struct {
	*f5World
	guild    int64
	baseID   int64
	staff    discord.TraderCaller
	rentPath string
	secPath  string
	pool     []int64 // accepted orders waiting to be refunded or handed over
}

func newPH10bWorld(t *testing.T, orders int) *ph10bWorld {
	t.Helper()
	f := newF5World(t, newFactionWorld(t))
	ctx := context.Background()
	pool := f.a.DB.Pool
	guild, server := f.gameContext(f.a1)
	w := &ph10bWorld{f5World: f, guild: guild}
	s := repository.SecurityScope{InstallationID: f.a1.InstallationID, GuildID: guild, ServerID: server}
	reqs := repository.NewCaseBaseRequestRepository(pool)
	q, err := reqs.Create(ctx, repository.BaseRequestScope(s), repository.BaseRequestInput{PlayerID: f.playerID, Name: "P2 Hut", CenterX: 1, CenterZ: 1, Radius: 30, PositionSeenAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	d, err := reqs.Approve(ctx, repository.BaseRequestScope(s), q.ID, "chernarusplus", "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	w.baseID = *d.Request.BaseID
	if _, err := repository.NewBaseRentRepository(pool).SetSettings(ctx, s, true, p2RentPrice, 7, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = repository.NewBaseRentRepository(pool).SetSettings(context.Background(), s, false, p2RentPrice, 7, nil)
	})
	if _, err := repository.NewSecurityServiceRepository(pool).SetOffer(ctx, s, repository.ServiceBaseRaidAlarm, true, p2AlarmPrice, 14, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.NewBaseRaidAlarmRepository(pool).SetSettings(ctx, s.InstallationID, guild, server, true, 600, nil); err != nil {
		t.Fatal(err)
	}
	w.staff = discord.TraderCaller{PanelCaller: discord.PanelCaller{DiscordGuildID: f.a1.DiscordGuildID, DiscordUserID: f.a1.OwnerDiscordID, RoleIDs: []string{"role-trader"}}, Username: "p2-staff"}
	w.rentPath = fmt.Sprintf("/api/saas/organizations/%d/installations/%d/security-marketplace/base-rent", f.a1.OrgID, f.a1.InstallationID)
	w.secPath = fmt.Sprintf("/api/saas/organizations/%d/installations/%d/security-marketplace/purchases", f.a1.OrgID, f.a1.InstallationID)
	for i := 0; i < orders; i++ {
		w.pool = append(w.pool, purchaseID(f.buyOK(f.a1, f.player, f.item, 1)))
	}
	return w
}

// p2State is everything the operations of this world write, award, fulfil or announce.
type p2State struct {
	f5State
	RentPayments, SecurityPurchases, Fulfilled, Refunded, OtherAccountsLedger int64
}

func (w *ph10bWorld) snapshot() p2State {
	w.t.Helper()
	inst := w.a1.InstallationID
	return p2State{
		f5State:             w.state(),
		RentPayments:        w.count(`SELECT COUNT(*) FROM base_rent_payments WHERE installation_id=$1`, inst),
		SecurityPurchases:   w.count(`SELECT COUNT(*) FROM security_service_purchases WHERE installation_id=$1`, inst),
		Fulfilled:           w.count(`SELECT COUNT(*) FROM shop_purchases WHERE installation_id=$1 AND status='FULFILLED'`, inst),
		Refunded:            w.count(`SELECT COUNT(*) FROM shop_purchases WHERE installation_id=$1 AND status='REFUNDED'`, inst),
		OtherAccountsLedger: w.count(`SELECT COUNT(*) FROM point_transactions WHERE guild_id=$1 AND player_id<>$2`, w.guild, w.playerID),
	}
}

func (w *ph10bWorld) nextOrder() int64 {
	w.t.Helper()
	if len(w.pool) == 0 {
		w.t.Fatal("the pool of accepted orders ran out")
	}
	id := w.pool[0]
	w.pool = w.pool[1:]
	return id
}

// webOutcome reads an HTTP answer as the matrix writes it.
func (w *ph10bWorld) webOutcome(r *apiResult, okStatus ...int) string {
	w.t.Helper()
	for _, s := range okStatus {
		if r.Status == s {
			return p2Accepted
		}
	}
	code := planErrorCode(w.t, r)
	switch {
	case code == codeInternalError:
		return p2CheckFailed
	case code == codeConflict && strings.Contains(string(r.Body), "suspended"):
		return p2InstallationNo
	case code == "":
		return fmt.Sprintf("HTTP %d", r.Status)
	}
	return code
}

// traderOutcome reads a trader backend answer as the matrix writes it.
func traderOutcome(err error) string {
	switch {
	case err == nil:
		return p2Accepted
	case errors.Is(err, discord.ErrTraderBilling):
		return codeBillingRequired
	case errors.Is(err, discord.ErrTraderPlan):
		return codePlanFeatureRequired
	case errors.Is(err, discord.ErrTraderSuspended):
		return p2InstallationNo
	case errors.Is(err, discord.ErrTraderClosed):
		return "TRADER_CLOSED"
	}
	return p2CheckFailed // a plain error: the trader says "could not reach the trader"
}

// p2Op is one operation of the matrix: what it is called, what an accepted run does to the buyer's
// balance, and how to run it once with a fresh request.
type p2Op struct {
	name  string
	delta int64
	run   func() string
}

func (w *ph10bWorld) ops() []p2Op {
	ctx := context.Background()
	inst := w.a1.InstallationID
	return []p2Op{
		{"shop purchase (website)", -f5Price, func() string {
			return w.webOutcome(w.buy(w.a1, w.player, w.item, 1, idemKeyFor("p2-shop")), http.StatusCreated)
		}},
		{"trader purchase (Discord)", -f5Price, func() string {
			_, err := w.traderBuy(idemKeyFor("p2-trader"))
			return traderOutcome(err)
		}},
		{"base rent (website)", -p2RentPrice, func() string {
			return w.webOutcome(w.do(http.MethodPost, w.rentPath, w.player, map[string]any{"baseId": w.baseID, "idempotencyKey": idemKeyFor("p2-rent")}), http.StatusCreated)
		}},
		{"base rent (Discord /mybase)", -p2RentPrice, func() string {
			_, err := w.a.baseCommandRentPay(ctx, w.guild, w.serverID, w.playerID, w.baseID, idemKeyFor("p2-rent-dc"))
			if err != nil {
				return "ERROR: " + err.Error()
			}
			return p2Accepted
		}},
		{"security service (website)", -p2AlarmPrice, func() string {
			return w.webOutcome(w.do(http.MethodPost, w.secPath, w.player, map[string]any{"serviceId": "BASE_RAID_ALARM", "idempotencyKey": idemKeyFor("p2-alarm")}), http.StatusCreated)
		}},
		{"admin grant (website)", p2WebGrant, func() string {
			return w.webOutcome(w.adjust(w.a1, "grant", w.playerID, w.admin, map[string]any{"amount": p2WebGrant, "reason": "p2 matrix", "idempotencyKey": idemKeyFor("p2-grant")}), http.StatusOK)
		}},
		{"admin debit (website)", -p2WebDebit, func() string {
			return w.webOutcome(w.adjust(w.a1, "debit", w.playerID, w.admin, map[string]any{"amount": p2WebDebit, "reason": "p2 matrix", "idempotencyKey": idemKeyFor("p2-debit")}), http.StatusOK)
		}},
		// What /economy credit and /economy debit do after Discord's own permission check
		// (discord.EconomyCommandHandler.applyAdjust): the economy service, with no scope.
		{"admin credit (Discord /economy)", p2DiscordCredit, func() string {
			if _, err := w.a.EconomyService.AdminCredit(ctx, economy.Request{GuildID: w.guild, PlayerID: w.playerID, Amount: p2DiscordCredit, Description: "p2 matrix", Actor: w.a1.OwnerDiscordID}); err != nil {
				return "ERROR: " + err.Error()
			}
			return p2Accepted
		}},
		{"admin debit (Discord /economy)", -p2DiscordDebit, func() string {
			if _, err := w.a.EconomyService.AdminDebit(ctx, economy.Request{GuildID: w.guild, PlayerID: w.playerID, Amount: p2DiscordDebit, Description: "p2 matrix", Actor: w.a1.OwnerDiscordID}); err != nil {
				return "ERROR: " + err.Error()
			}
			return p2Accepted
		}},
		{"shop refund (website)", f5Price, func() string {
			id := w.nextOrder()
			return w.webOutcome(w.do(http.MethodPost, w.shopPath(w.a1, fmt.Sprintf("/purchases/%d/refund", id)), w.admin, map[string]any{"reason": "p2 matrix"}), http.StatusOK)
		}},
		{"shop refund (Discord trader)", f5Price, func() string {
			_, err := w.trader.TraderRefund(ctx, w.staff, inst, w.nextOrder(), "p2 matrix")
			return traderOutcome(err)
		}},
		{"shop hand-over (website)", 0, func() string {
			id := w.nextOrder()
			return w.webOutcome(w.do(http.MethodPost, w.shopPath(w.a1, fmt.Sprintf("/purchases/%d/fulfill", id)), w.admin, map[string]any{}), http.StatusOK)
		}},
		{"shop hand-over (Discord trader)", 0, func() string {
			_, err := w.trader.TraderDeliver(ctx, w.staff, inst, w.nextOrder())
			return traderOutcome(err)
		}},
	}
}

// p2Row is one state of the matrix: how to enter it and what every operation answers in it.
// want lists only the operations that are NOT accepted; every other one must be accepted.
type p2Row struct {
	name  string
	enter func()
	want  map[string]string
}

func TestPH10bPolicyMatrixShopWorld(t *testing.T) {
	const extraRows = 5
	cases := servicePausedCases(time.Now())
	w := newPH10bWorld(t, 4*(len(cases)+extraRows))
	ops := w.ops()
	active := &repository.Subscription{Status: repository.SubscriptionActive, ProviderSubscriptionID: "sub_p2"}

	// The only operations a billing pause refuses today: taking a new shop order, on either counter.
	billingRefuses := map[string]string{"shop purchase (website)": codeBillingRequired, "trader purchase (Discord)": codeBillingRequired}

	var rows []p2Row
	for _, tc := range cases {
		row := p2Row{name: tc.name, enter: func() { w.claimServer(true); w.setSub(tc.sub) }}
		if tc.want {
			row.name += " [service paused]"
			row.want = billingRefuses
		}
		rows = append(rows, row)
	}
	rows = append(rows,
		p2Row{name: "restored: paid and active again after the lapse", enter: func() { w.claimServer(true); w.setSub(active) }},
		p2Row{name: "server not claimed by any organization, no subscription row", enter: func() { w.claimServer(false); w.setSub(nil) }},
		// A suspended installation stops what goes through the shop service and the website's
		// economy adjustment. Base rent, the security services and Discord's /economy do not ask.
		p2Row{name: "installation suspended, subscription active", enter: func() {
			w.claimServer(true)
			w.setSub(active)
			w.setInstallationStatus("SUSPENDED")
		}, want: map[string]string{
			"shop purchase (website)":         p2InstallationNo,
			"trader purchase (Discord)":       p2InstallationNo,
			"admin grant (website)":           p2InstallationNo,
			"admin debit (website)":           p2InstallationNo,
			"shop refund (website)":           p2InstallationNo,
			"shop refund (Discord trader)":    p2InstallationNo,
			"shop hand-over (website)":        p2InstallationNo,
			"shop hand-over (Discord trader)": p2InstallationNo,
		}},
		p2Row{name: "installation suspended and service paused", enter: func() {
			w.setSub(&repository.Subscription{Status: repository.SubscriptionCanceled, ProviderSubscriptionID: "sub_p2"})
		}, want: map[string]string{
			"shop purchase (website)":         codeBillingRequired, // billing is asked before the installation
			"trader purchase (Discord)":       codeBillingRequired,
			"admin grant (website)":           p2InstallationNo,
			"admin debit (website)":           p2InstallationNo,
			"shop refund (website)":           p2InstallationNo,
			"shop refund (Discord trader)":    p2InstallationNo,
			"shop hand-over (website)":        p2InstallationNo,
			"shop hand-over (Discord trader)": p2InstallationNo,
		}},
	)

	var originalStatus string
	if err := w.a.DB.Pool.QueryRow(context.Background(), `SELECT status FROM installations WHERE id=$1`, w.a1.InstallationID).Scan(&originalStatus); err != nil {
		t.Fatal(err)
	}
	opening := w.snapshot()
	lastRow := w.count(`SELECT COALESCE(MAX(id),0) FROM point_transactions WHERE guild_id=$1`, w.guild)
	var wantCredits, wantDebits int64
	accepted, denied := 0, 0
	var table []string

	runRow := func(row p2Row) {
		t.Helper()
		row.enter()
		var cells []string
		for _, op := range ops {
			before := w.snapshot()
			got := op.run()
			after := w.snapshot()
			want := p2Accepted
			if v, ok := row.want[op.name]; ok {
				want = v
			}
			if got != want {
				t.Fatalf("%s / %s: answered %s, the matrix says %s", row.name, op.name, got, want)
			}
			cells = append(cells, fmt.Sprintf("%s=%s", op.name, got))
			if got != p2Accepted {
				denied++
				// Zero effects: no ledger row, order, payment, fulfilment, refund or announcement.
				if after != before {
					t.Fatalf("%s / %s: denied (%s) but something changed:\nbefore %+v\nafter  %+v", row.name, op.name, got, before, after)
				}
				continue
			}
			accepted++
			if after.Balance != before.Balance+op.delta {
				t.Fatalf("%s / %s: balance %d -> %d, want a change of %d", row.name, op.name, before.Balance, after.Balance, op.delta)
			}
			wantRows := int64(1)
			if op.delta == 0 {
				wantRows = 0
			}
			if after.LedgerRows != before.LedgerRows+wantRows || after.OtherAccountsLedger != before.OtherAccountsLedger {
				t.Fatalf("%s / %s: %d new ledger rows (%d on other accounts), want %d on the buyer only", row.name, op.name,
					after.LedgerRows-before.LedgerRows, after.OtherAccountsLedger-before.OtherAccountsLedger, wantRows)
			}
			if op.delta > 0 {
				wantCredits += op.delta
			} else {
				wantDebits += -op.delta
			}
		}
		table = append(table, row.name+": "+strings.Join(cells, "; "))
	}
	for _, row := range rows {
		runRow(row)
	}

	// The subscription cannot be read (the lookup's database is gone). The two paths that ask the
	// billing question answer "could not tell" and take nothing; it is never called a billing
	// refusal. Run last: the repository stays broken.
	w.setInstallationStatus(originalStatus)
	w.claimServer(true)
	w.setSub(active)
	closed, err := pgxpool.New(context.Background(), os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	w.a.Servers = repository.NewServerRepository(closed)
	for _, op := range ops[:2] {
		before := w.snapshot()
		if got := op.run(); got != p2CheckFailed {
			t.Fatalf("subscription unreadable / %s: answered %s, want %s", op.name, got, p2CheckFailed)
		}
		if after := w.snapshot(); after != before {
			t.Fatalf("subscription unreadable / %s: something changed:\nbefore %+v\nafter  %+v", op.name, before, after)
		}
		denied++
	}
	if el := w.eligibility(w.player); el.CanPurchase || el.State != shopEligibilityUnknown || el.Reason != shopEligibilityCheckFailed {
		t.Fatalf("subscription unreadable: the page is told %+v", el)
	}
	table = append(table, "subscription unreadable: shop purchase (website)=CHECK_FAILED; trader purchase (Discord)=CHECK_FAILED; eligibility=UNKNOWN/CHECK_FAILED")

	// Reconciliation of the buyer's account over the whole run.
	closing := w.snapshot()
	credits := w.count(`SELECT COALESCE(SUM(amount),0) FROM point_transactions WHERE guild_id=$1 AND player_id=$2 AND id>$3 AND amount>0`, w.guild, w.playerID, lastRow)
	debits := w.count(`SELECT COALESCE(-SUM(amount),0) FROM point_transactions WHERE guild_id=$1 AND player_id=$2 AND id>$3 AND amount<0`, w.guild, w.playerID, lastRow)
	if credits != wantCredits || debits != wantDebits {
		t.Fatalf("ledger credits %d and debits %d; the accepted operations add up to %d and %d", credits, debits, wantCredits, wantDebits)
	}
	if opening.Balance+credits-debits != closing.Balance {
		t.Fatalf("opening %d + credits %d - debits %d != closing %d", opening.Balance, credits, debits, closing.Balance)
	}
	if closing.OtherAccountsLedger != opening.OtherAccountsLedger {
		t.Fatalf("%d ledger rows were written to other accounts", closing.OtherAccountsLedger-opening.OtherAccountsLedger)
	}
	var account int64
	if err := w.a.DB.Pool.QueryRow(context.Background(), `SELECT balance FROM player_points WHERE guild_id=$1 AND player_id=$2`, w.guild, w.playerID).Scan(&account); err != nil || account != closing.Balance {
		t.Fatalf("the account holds %d (%v), its ledger ends at %d", account, err, closing.Balance)
	}
	byType := map[string]int64{}
	typeRows, err := w.a.DB.Pool.Query(context.Background(), `SELECT reason_type, SUM(amount) FROM point_transactions WHERE guild_id=$1 AND player_id=$2 AND id>$3 GROUP BY reason_type`, w.guild, w.playerID, lastRow)
	if err != nil {
		t.Fatal(err)
	}
	for typeRows.Next() {
		var k string
		var v int64
		if err := typeRows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		byType[k] = v
	}
	typeRows.Close()
	var kinds []string
	for k, v := range byType {
		kinds = append(kinds, fmt.Sprintf("%s %+d", k, v))
	}
	sort.Strings(kinds)
	w.ledgerIntegrity(w.a1)
	if m := w.shopReconcile(w.a1); len(m) != 0 {
		t.Fatalf("shop reconciliation: %+v", m)
	}

	for _, line := range table {
		t.Log(line)
	}
	t.Logf("reconciliation: opening %d + credits %d - debits %d = closing %d; %d accepted, %d denied with zero effects; by type: %s",
		opening.Balance, credits, debits, closing.Balance, accepted, denied, strings.Join(kinds, ", "))
}
