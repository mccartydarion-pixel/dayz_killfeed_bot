//go:build integration

package repository

import (
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"
)

func (f *ecoFix) bank() *EconomyChannelsRepository { return NewEconomyChannelsRepository(f.pool) }

func (f *ecoFix) assertBank(players ...int64) {
	f.t.Helper()
	bad, err := f.bank().ReconcileBank(f.ctx, f.guildA)
	must(f.t, err)
	if len(bad) > 0 {
		f.t.Fatalf("the bank of players %v doesn't add up", bad)
	}
	left, err := f.repoEco().Reconcile(f.ctx, f.guildA, 10)
	must(f.t, err)
	if len(left) > 0 {
		f.t.Fatalf("the ledger doesn't add up: %+v", left)
	}
	for _, p := range players {
		f.assertLedgerMatchesBalance(p)
	}
}

func TestBankMovesPointsAndNeverMakesThem(t *testing.T) {
	f := newEcoFix(t)
	r := f.bank()
	f.credit(f.hunter, 1000, TxAdminCredit, false, "start")
	move := func(deposit bool, amount int64, key string) (BankMove, error) {
		return r.MoveBank(f.ctx, BankRequest{GuildID: f.guildA, PlayerID: f.hunter, Deposit: deposit, Amount: amount, Key: key})
	}
	in, err := move(true, 700, "k1")
	must(t, err)
	if in.Wallet != 300 || in.Bank != 700 || in.LedgerID == 0 || in.Duplicate {
		t.Fatalf("%+v", in)
	}
	again, err := move(true, 700, "k1")
	must(t, err)
	if !again.Duplicate || again.LedgerID != in.LedgerID || again.Wallet != 300 || again.Bank != 700 {
		t.Fatalf("a repeat gave %+v", again)
	}
	for _, c := range []struct {
		deposit bool
		amount  int64
		key     string
		want    error
	}{{true, 600, "k1", ErrRequestMismatch}, {false, 700, "k1", ErrRequestMismatch}, {true, 301, "k2", ErrInsufficientFunds}, {false, 701, "k3", ErrInsufficientBank},
		{true, 0, "k4", ErrBankLimit}, {true, -5, "k5", ErrBankLimit}, {false, MaxLedgerAmount + 1, "k6", ErrBankLimit}, {true, 5, "", ErrTransferPlayer}} {
		if _, err := move(c.deposit, c.amount, c.key); !errors.Is(err, c.want) {
			t.Errorf("%+v: %v", c, err)
		}
	}
	if _, err := r.MoveBank(f.ctx, BankRequest{GuildID: f.guildB, PlayerID: f.hunter, Deposit: true, Amount: 1, Key: "x"}); !errors.Is(err, ErrTransferPlayer) {
		t.Fatalf("another guild's player: %v", err)
	}
	if _, err := r.MoveBank(f.ctx, BankRequest{GuildID: f.guildA, PlayerID: f.hunter, Deposit: true, Amount: 1, Key: "never", CheckOnly: true}); !errors.Is(err, ErrRequestUnknown) {
		t.Fatalf("a look-up moved something: %v", err)
	}
	// Moving points around earns nothing and changes no leaderboard score.
	out, err := move(false, 200, "k7")
	must(t, err)
	if out.Wallet != 500 || out.Bank != 500 {
		t.Fatalf("%+v", out)
	}
	if _, lifetime, season := f.scores(f.hunter); lifetime != 0 || season != 0 {
		t.Fatal("a withdrawal counted as earned")
	}
	var dayz string
	must(t, f.pool.QueryRow(f.ctx, `SELECT dayz_player_id FROM players WHERE id=$1`, f.hunter).Scan(&dayz))
	if got, err := f.repoEco().EarnedSince(f.ctx, f.guildA, dayz, time.Now().Add(-time.Hour)); err != nil || got != 1000 {
		t.Fatalf("earned %d %v, want only the credit", got, err)
	}
	if _, err := f.pool.Exec(f.ctx, `UPDATE bank_movements SET amount=1`); err == nil {
		t.Fatal("a movement could be rewritten")
	}
	if _, err := f.pool.Exec(f.ctx, `DELETE FROM bank_movements`); err == nil {
		t.Fatal("a movement could be deleted")
	}
	f.assertBank(f.hunter)
	acc, err := r.BankAccount(f.ctx, f.guildA, f.hunter)
	must(t, err)
	if acc.NetWorth() != 1000 || acc.Position != 1 || acc.UpdatedAt == nil {
		t.Fatalf("%+v", acc)
	}
	// Removing the player removes all of it.
	_, err = f.pool.Exec(f.ctx, `DELETE FROM players WHERE id=$1`, f.hunter)
	must(t, err)
	f.assertBank()
}

func TestBankUnderFire(t *testing.T) {
	f := newEcoFix(t)
	r := f.bank()
	f.credit(f.hunter, 5000, TxAdminCredit, false, "a")
	f.credit(f.target, 5000, TxAdminCredit, false, "b")
	var wg sync.WaitGroup
	// Twenty deposits of everything at once: one wins.
	won := make(chan int, 20)
	for n := 0; n < 20; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := r.MoveBank(f.ctx, BankRequest{GuildID: f.guildA, PlayerID: f.target, Deposit: true, Amount: 5000, Key: fmt.Sprintf("all-%d", n)})
			if err == nil {
				won <- n
			} else if !errors.Is(err, ErrInsufficientFunds) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(won) != 1 {
		t.Fatalf("%d deposits of the whole wallet went through", len(won))
	}
	// Then everything together: deposits, withdrawals, transfers both ways, staff debits.
	for n := 0; n < 60; n++ {
		wg.Add(1)
		amount, kind := int64(1+rand.Intn(900)), n%5
		go func() {
			defer wg.Done()
			key := fmt.Sprintf("mix-%d", n)
			a, b := f.hunter, f.target
			if n%2 == 0 {
				a, b = b, a
			}
			var err error
			switch kind {
			case 0, 1:
				_, err = r.MoveBank(f.ctx, BankRequest{GuildID: f.guildA, PlayerID: a, Deposit: kind == 0, Amount: amount, Key: key})
			case 2, 3:
				_, err = r.Transfer(f.ctx, TransferRequest{GuildID: f.guildA, SenderID: a, RecipientID: b, Amount: amount, Key: key})
			default:
				_, err = f.repoEco().Debit(f.ctx, LedgerParams{GuildID: f.guildA, PlayerID: a, Type: TxAdminDebit, Amount: 10, ReferenceID: key, CreatedBy: "staff"})
			}
			if err != nil && !errors.Is(err, ErrInsufficientFunds) && !errors.Is(err, ErrInsufficientBank) {
				t.Errorf("kind %d: %v", kind, err)
			}
		}()
	}
	wg.Wait()
	f.assertBank(f.hunter, f.target)
	var total, debited int64
	must(t, f.pool.QueryRow(f.ctx, `SELECT (SELECT SUM(balance) FROM player_points WHERE guild_id=$1)+(SELECT SUM(balance) FROM bank_accounts WHERE guild_id=$1),(SELECT COALESCE(-SUM(amount),0) FROM point_transactions WHERE guild_id=$1 AND reason_type='ADMIN_DEBIT')`, f.guildA).Scan(&total, &debited))
	if total+debited != 10000 {
		t.Fatalf("%d points are left and staff took %d: points appeared or vanished", total, debited)
	}
}

func TestStaffDebitReachesTheBank(t *testing.T) {
	f := newEcoFix(t)
	f.credit(f.hunter, 1000, TxAdminCredit, false, "start")
	_, err := f.bank().MoveBank(f.ctx, BankRequest{GuildID: f.guildA, PlayerID: f.hunter, Deposit: true, Amount: 900, Key: "hide"})
	must(t, err)
	debit := func(amount int64, ref string) (LedgerEntry, error) {
		return f.repoEco().Debit(f.ctx, LedgerParams{GuildID: f.guildA, PlayerID: f.hunter, Type: TxAdminDebit, Amount: amount, ReferenceID: ref, CreatedBy: "staff"})
	}
	if _, err := debit(1001, "too-much"); !errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("more than they have: %v", err)
	}
	for n := 0; n < 2; n++ { // the same request twice takes the points once
		e, err := debit(600, "fine")
		must(t, err)
		if e.Amount != -600 || e.BalanceAfter != 0 || e.Duplicate != (n == 1) {
			t.Fatalf("%+v", e)
		}
	}
	acc, err := f.bank().BankAccount(f.ctx, f.guildA, f.hunter)
	must(t, err)
	if acc.Wallet != 0 || acc.Bank != 400 {
		t.Fatalf("%+v", acc)
	}
	f.assertBank(f.hunter)
}

func TestBankHistoryPages(t *testing.T) {
	f := newEcoFix(t)
	for n := 0; n < 7; n++ {
		f.credit(f.hunter, int64(n+1), TxSystemReward, true, fmt.Sprint("r", n))
	}
	f.credit(f.hunter, 50, "EVENT_FIRST_PLACE", true, "event")
	f.credit(f.hunter, 50, TxAdminCredit, false, "admin")
	r, all := f.bank(), TransactionFilter{}
	first, err := r.BankHistory(f.ctx, f.guildA, f.hunter, all, 0, 0, 4)
	must(t, err)
	if len(first.Items) != 4 || first.Newer || !first.Older {
		t.Fatalf("%+v", first)
	}
	second, err := r.BankHistory(f.ctx, f.guildA, f.hunter, all, first.Items[3].ID, 0, 4)
	must(t, err)
	third, err := r.BankHistory(f.ctx, f.guildA, f.hunter, all, second.Items[3].ID, 0, 4)
	must(t, err)
	if len(third.Items) != 1 || third.Older || !third.Newer {
		t.Fatalf("%+v", third)
	}
	back, err := r.BankHistory(f.ctx, f.guildA, f.hunter, all, 0, second.Items[0].ID, 4)
	must(t, err)
	if len(back.Items) != 4 || back.Items[0].ID != first.Items[0].ID || back.Newer || !back.Older {
		t.Fatalf("going back gave %+v", back)
	}
	rewards, err := r.BankHistory(f.ctx, f.guildA, f.hunter, TransactionFilter{Types: []string{TxSystemReward}, TypePrefix: "EVENT_"}, 0, 0, 20)
	must(t, err)
	if len(rewards.Items) != 8 {
		t.Fatalf("%d rewards and prizes, want 8", len(rewards.Items))
	}
}
