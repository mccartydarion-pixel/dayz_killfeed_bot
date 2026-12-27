package repository

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The bank (docs/BANKING.md). It is a second pocket of the one currency, not a second currency:
//
//   - the wallet is player_points.balance, what every purchase, transfer and bounty spends. It
//     stays exactly what it was before the bank existed, and still equals the sum of its ledger;
//   - the bank is bank_accounts.balance. Points enter and leave it only here, and every move is
//     one ledger row (the wallet's side) and one bank_movements row (the bank's side), written
//     together with both balances or not at all.
//
// So wallet + bank never changes by a deposit or a withdrawal. Both rows are locked wallet first,
// everywhere, which is the order transfers and bounties lock wallets in.

const (
	TxBankDeposit    = "BANK_DEPOSIT"
	TxBankWithdrawal = "BANK_WITHDRAWAL"
)

var (
	// ErrInsufficientBank: the bank balance is below the amount to withdraw.
	ErrInsufficientBank = errors.New("insufficient bank balance")
	// ErrBankLimit: over the server's limit for one deposit or withdrawal.
	ErrBankLimit = errors.New("the amount is over the limit for one deposit or withdrawal")
	// ErrDepositsOff: the server does not take deposits. Withdrawals always work.
	ErrDepositsOff = errors.New("deposits are switched off")
	// ErrTransfersOff: players can't send points to each other here.
	ErrTransfersOff = errors.New("transfers between players are switched off")
	// ErrRequestUnknown answers a CheckOnly request nothing was recorded for: with the player's
	// balance row held, that means the request did not go through.
	ErrRequestUnknown = errors.New("nothing was recorded for this request")
)

// BankRequest moves Amount from the wallet to the bank (Deposit) or back.
type BankRequest struct {
	GuildID, ServerID, PlayerID int64
	Deposit                     bool
	Amount                      int64
	// Key identifies the confirmation; the same key never moves points twice.
	Key string
	// CheckOnly reads what became of the request with this key and moves nothing.
	CheckOnly bool
}

// BankMove is one deposit or withdrawal. Wallet and Bank are the balances after it, or the
// current ones when the request had already been carried out (Duplicate).
type BankMove struct {
	LedgerID     int64 // the public reference: the same id the transaction history shows
	Deposit      bool
	Amount       int64
	Wallet, Bank int64
	CreatedAt    time.Time
	Duplicate    bool
}

func pockets(ctx context.Context, q querier, guildID, playerID int64) (wallet, bank int64, err error) {
	err = q.QueryRow(ctx, `SELECT COALESCE((SELECT balance FROM player_points WHERE guild_id=$1 AND player_id=$2),0),COALESCE((SELECT balance FROM bank_accounts WHERE guild_id=$1 AND player_id=$2),0)`, guildID, playerID).Scan(&wallet, &bank)
	return wallet, bank, err
}

// MoveBank carries out one deposit or withdrawal.
func (r *EconomyChannelsRepository) MoveBank(ctx context.Context, q BankRequest) (BankMove, error) {
	switch {
	case q.GuildID <= 0 || q.PlayerID <= 0 || q.Key == "":
		return BankMove{}, ErrTransferPlayer
	case q.Amount <= 0 || q.Amount > MaxLedgerAmount:
		return BankMove{}, ErrBankLimit
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return BankMove{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var member bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM players WHERE guild_id=$1 AND id=$2)`, q.GuildID, q.PlayerID).Scan(&member); err != nil {
		return BankMove{}, err
	}
	if !member {
		return BankMove{}, ErrTransferPlayer
	}
	// Holding the wallet row makes the repeat check exact: a second press waits here and then
	// finds what the first one recorded.
	if err := lockBalances(ctx, tx, q.GuildID, q.PlayerID); err != nil {
		return BankMove{}, err
	}
	prev := BankMove{Duplicate: true}
	var signed int64
	err = tx.QueryRow(ctx, `SELECT ledger_id,amount,created_at FROM bank_movements WHERE guild_id=$1 AND player_id=$2 AND request_key=$3`, q.GuildID, q.PlayerID, q.Key).Scan(&prev.LedgerID, &signed, &prev.CreatedAt)
	switch {
	case err == nil:
		prev.Deposit, prev.Amount = signed > 0, max(signed, -signed)
		if prev.Deposit != q.Deposit || prev.Amount != q.Amount {
			return BankMove{}, ErrRequestMismatch
		}
		prev.Wallet, prev.Bank, err = pockets(ctx, tx, q.GuildID, q.PlayerID)
		return prev, err
	case !errors.Is(err, pgx.ErrNoRows):
		return BankMove{}, err
	case q.CheckOnly:
		return BankMove{}, ErrRequestUnknown
	}
	s, err := guildEconomySettings(ctx, tx, q.GuildID)
	if err != nil {
		return BankMove{}, err
	}
	if q.Deposit && !s.BankDeposits {
		return BankMove{}, ErrDepositsOff
	}
	if s.BankMoveMax > 0 && q.Amount > s.BankMoveMax {
		return BankMove{}, ErrBankLimit
	}
	out, err := moveBank(ctx, tx, q, "SYSTEM")
	if err != nil {
		return BankMove{}, err
	}
	return out, tx.Commit(ctx)
}

// moveBank writes one move inside the caller's transaction. The caller holds the player's wallet
// row (lockBalances) and has checked that the key is new.
func moveBank(ctx context.Context, tx pgx.Tx, q BankRequest, by string) (BankMove, error) {
	out := BankMove{Deposit: q.Deposit, Amount: q.Amount}
	signed, typ, text := q.Amount, TxBankDeposit, "Wallet to bank"
	if !q.Deposit {
		signed, typ, text = -q.Amount, TxBankWithdrawal, "Bank to wallet"
	}
	err := tx.QueryRow(ctx, `INSERT INTO bank_accounts(guild_id,player_id) VALUES($1,$2) ON CONFLICT (guild_id,player_id) DO UPDATE SET updated_at=NOW() RETURNING balance`, q.GuildID, q.PlayerID).Scan(&out.Bank)
	if err != nil {
		return BankMove{}, fmt.Errorf("bank account: %w", err)
	}
	if out.Bank+signed < 0 {
		return BankMove{}, ErrInsufficientBank
	}
	entry, err := applyLedger(ctx, tx, LedgerParams{GuildID: q.GuildID, PlayerID: q.PlayerID, ServerID: q.ServerID, Type: typ, Amount: q.Amount, ReferenceID: "bank:" + q.Key, Description: text, CreatedBy: by}, q.Deposit)
	if err != nil {
		return BankMove{}, err
	}
	if entry.Duplicate { // cannot happen while the wallet row is held; never move the bank alone
		return BankMove{}, ErrRequestMismatch
	}
	if err := tx.QueryRow(ctx, `UPDATE bank_accounts SET balance=balance+$3,updated_at=NOW() WHERE guild_id=$1 AND player_id=$2 RETURNING balance`, q.GuildID, q.PlayerID, signed).Scan(&out.Bank); err != nil {
		return BankMove{}, fmt.Errorf("bank balance: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO bank_movements(guild_id,player_id,ledger_id,amount,bank_after,request_key) VALUES($1,$2,$3,$4,$5,$6)`, q.GuildID, q.PlayerID, entry.ID, signed, out.Bank, q.Key); err != nil {
		return BankMove{}, fmt.Errorf("bank movement: %w", err)
	}
	out.LedgerID, out.Wallet, out.CreatedAt = entry.ID, entry.BalanceAfter, entry.CreatedAt
	return out, nil
}

// adminDebit is a staff debit. It takes from the wallet and, when that is not enough, first moves
// the missing part back from the bank: putting points in the bank must not be a way around staff.
func (r *EconomyRepository) adminDebit(ctx context.Context, p LedgerParams) (LedgerEntry, error) {
	if p.Amount <= 0 || p.Amount > MaxLedgerAmount || p.GuildID <= 0 || p.PlayerID <= 0 {
		return r.inTx(ctx, p, true) // refused there
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return LedgerEntry{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := lockBalances(ctx, tx, p.GuildID, p.PlayerID); err != nil {
		return LedgerEntry{}, err
	}
	repeated := false
	if p.ReferenceID != "" {
		if _, repeated, err = findLedgerEntry(ctx, tx, p); err != nil {
			return LedgerEntry{}, err
		}
	}
	if !repeated {
		wallet, bank, err := pockets(ctx, tx, p.GuildID, p.PlayerID)
		if err != nil {
			return LedgerEntry{}, err
		}
		if missing := p.Amount - wallet; missing > 0 && missing <= bank {
			key := "debit:" + p.ReferenceID
			if p.ReferenceID == "" {
				key = fmt.Sprintf("debit:at:%d", time.Now().UnixNano())
			}
			if _, err := moveBank(ctx, tx, BankRequest{GuildID: p.GuildID, ServerID: p.ServerID, PlayerID: p.PlayerID, Amount: missing, Key: key}, p.CreatedBy); err != nil {
				return LedgerEntry{}, err
			}
		}
	}
	e, err := applyLedger(ctx, tx, p, true)
	if err != nil {
		return LedgerEntry{}, err
	}
	return e, tx.Commit(ctx)
}

// BankBalance is what the player has in the bank.
func (r *EconomyRepository) BankBalance(ctx context.Context, guildID, playerID int64) (int64, error) {
	_, bank, err := pockets(ctx, r.pool, guildID, playerID)
	return bank, err
}

// PlayersLike finds players of the guild whose gamertag contains q, closest names first.
func (r *EconomyRepository) PlayersLike(ctx context.Context, guildID int64, q string, limit int) ([]NamedPlayer, error) {
	rows, err := r.pool.Query(ctx, `SELECT id,display_name FROM players WHERE guild_id=$1 AND display_name ILIKE $2 ORDER BY (display_name ILIKE $3) DESC,LENGTH(display_name),LOWER(display_name),id LIMIT $4`,
		guildID, "%"+escapeLike(q)+"%", escapeLike(q)+"%", limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (NamedPlayer, error) {
		var p NamedPlayer
		return p, row.Scan(&p.PlayerID, &p.Name)
	})
}

// BankAccount is what a player's own bank screen shows.
type BankAccount struct {
	PlayerID     int64
	Name         string
	Wallet, Bank int64
	UpdatedAt    *time.Time // last change of either pocket; nil = no activity yet
	// Position is the player's place on the rich list; 0 when they are not on it (Hidden, or
	// nothing to their name).
	Position int64
	Hidden   bool
}

func (b BankAccount) NetWorth() int64 { return b.Wallet + b.Bank }

// BankAccount reads the player's account. pgx.ErrNoRows: not a player of this guild.
func (r *EconomyChannelsRepository) BankAccount(ctx context.Context, guildID, playerID int64) (BankAccount, error) {
	b := BankAccount{PlayerID: playerID}
	err := r.pool.QueryRow(ctx, `SELECT p.display_name,COALESCE(pp.balance,0),COALESCE(ba.balance,0),GREATEST(pp.updated_at,ba.updated_at),
 EXISTS(SELECT 1 FROM rich_list_optouts o WHERE o.guild_id=p.guild_id AND o.player_id=p.id),
 COALESCE((SELECT pos FROM (`+richListSQL+`) x WHERE x.id=$2),0)
FROM players p LEFT JOIN player_points pp ON pp.guild_id=p.guild_id AND pp.player_id=p.id LEFT JOIN bank_accounts ba ON ba.guild_id=p.guild_id AND ba.player_id=p.id
WHERE p.guild_id=$1 AND p.id=$2`, guildID, playerID).Scan(&b.Name, &b.Wallet, &b.Bank, &b.UpdatedAt, &b.Hidden, &b.Position)
	return b, err
}

// BankHistoryPage is one page of a player's transactions, newest first.
type BankHistoryPage struct {
	Items        []LedgerEntry
	Newer, Older bool // whether there is a page in that direction
}

// BankHistory reads a page of the ledger: the newest one, the one before an id, or the one after
// an id. It reads at most limit+1 rows.
func (r *EconomyChannelsRepository) BankHistory(ctx context.Context, guildID, playerID int64, f TransactionFilter, before, after int64, limit int) (BankHistoryPage, error) {
	limit = min(max(limit, 1), MaxHistoryLimit)
	order, cond := "DESC", "($3::bigint=0 OR id<$3)"
	cursor := before
	if after > 0 {
		order, cond, cursor = "ASC", "id>$3::bigint", after
	}
	rows, err := r.pool.Query(ctx, `SELECT `+ledgerCols+` FROM point_transactions WHERE guild_id=$1 AND player_id=$2 AND `+cond+`
 AND ((cardinality($5::text[])=0 AND $6::text='') OR reason_type=ANY($5::text[]) OR ($6::text<>'' AND reason_type LIKE $6||'%')) ORDER BY id `+order+` LIMIT $4`,
		guildID, playerID, cursor, limit+1, append([]string{}, f.Types...), escapeLike(f.TypePrefix))
	if err != nil {
		return BankHistoryPage{}, err
	}
	defer rows.Close()
	var p BankHistoryPage
	for rows.Next() {
		e, err := scanLedger(rows)
		if err != nil {
			return BankHistoryPage{}, err
		}
		p.Items = append(p.Items, e)
	}
	if err := rows.Err(); err != nil {
		return BankHistoryPage{}, err
	}
	more := len(p.Items) > limit
	if more {
		p.Items = p.Items[:limit]
	}
	if after > 0 {
		slices.Reverse(p.Items)
		p.Newer, p.Older = more, true
	} else {
		p.Newer, p.Older = before > 0, more
	}
	return p, nil
}

// ReconcileBank verifies, read-only, that every bank balance of the guild equals the sum of its
// movements, and that every movement has the opposite ledger row on the wallet's side (and no
// bank ledger row is without one). It returns the players that don't add up; empty = consistent.
func (r *EconomyChannelsRepository) ReconcileBank(ctx context.Context, guildID int64) ([]int64, error) {
	rows, err := r.pool.Query(ctx, `
SELECT COALESCE(a.player_id,m.player_id) FROM (SELECT player_id,balance FROM bank_accounts WHERE guild_id=$1) a
 FULL JOIN (SELECT player_id,SUM(amount) AS total,(ARRAY_AGG(bank_after ORDER BY id DESC))[1] AS newest FROM bank_movements WHERE guild_id=$1 GROUP BY player_id) m ON m.player_id=a.player_id
 WHERE COALESCE(a.balance,0)<>COALESCE(m.total,0) OR COALESCE(a.balance,0)<>COALESCE(m.newest,0)
UNION
SELECT COALESCE(t.player_id,m.player_id) FROM (SELECT id,player_id,amount FROM point_transactions WHERE guild_id=$1 AND reason_type IN ('`+TxBankDeposit+`','`+TxBankWithdrawal+`')) t
 FULL JOIN (SELECT ledger_id,player_id,amount FROM bank_movements WHERE guild_id=$1) m ON m.ledger_id=t.id
 WHERE t.id IS NULL OR m.ledger_id IS NULL OR t.player_id<>m.player_id OR t.amount<>-m.amount
ORDER BY 1`, guildID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// validBank checks the bank's part of the settings.
func (s GuildEconomySettings) validBank() bool {
	if len([]rune(s.BankName)) > 40 || strings.ContainsFunc(s.BankName, func(c rune) bool { return c < 0x20 || c == 0x7f }) || s.BankMoveMax < 0 || s.BankMoveMax > MaxLedgerAmount || len(s.BankShortcuts) > 4 {
		return false
	}
	last := int64(0)
	for _, v := range s.BankShortcuts {
		if v <= last || v > MaxLedgerAmount {
			return false
		}
		last = v
	}
	return true
}
