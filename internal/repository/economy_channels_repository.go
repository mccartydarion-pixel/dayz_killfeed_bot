package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Points between players and player-placed bounties (docs/CHANNEL_MODULES.md). Both move points
// through the one ledger (economy_repository.go), in one transaction per action, and both are safe
// to repeat: the request key a confirmation carries makes a second press return the first result.

const (
	TxTransferOut  = "POINT_TRANSFER_OUT"
	TxTransferIn   = "POINT_TRANSFER_IN"
	TxBountyPlaced = "BOUNTY_PLACED"
	TxBountyRefund = "BOUNTY_REFUND"
)

var (
	ErrTransferSelf       = errors.New("you cannot send points to yourself")
	ErrTransferPlayer     = errors.New("both players must belong to this Discord server")
	ErrTransferRange      = errors.New("the amount is outside the allowed range")
	ErrTransferDailyLimit = errors.New("the daily transfer limit is reached")
	ErrPlayerBountiesOff  = errors.New("players cannot place bounties here")
	ErrRequestMismatch    = errors.New("this confirmation was already used for something else")
)

// GuildEconomySettings are a Discord server's limits. A maximum or daily limit of 0 is none.
type GuildEconomySettings struct {
	TransferMin        int64 `json:"transferMin"`
	TransferMax        int64 `json:"transferMax"`
	TransferDailyLimit int64 `json:"transferDailyLimit"`
	PlayerBounties     bool  `json:"playerBounties"`
	BountyMin          int64 `json:"bountyMin"`
	BountyMax          int64 `json:"bountyMax"`
	BountyDays         int   `json:"bountyDays"`
	// PlayerTransfers lets players send points to each other.
	PlayerTransfers bool `json:"playerTransfers"`
	// The bank (bank_repository.go). BankName is the sign over the door; "" is "Champions Bank".
	BankName string `json:"bankName"`
	// BankDeposits: players can put points in. Taking them out always works.
	BankDeposits bool `json:"bankDeposits"`
	// BankMoveMax limits one deposit or withdrawal; 0 is no limit.
	BankMoveMax int64 `json:"bankMoveMax"`
	// BankShortcuts are the amounts offered as buttons, in rising order (at most 4).
	BankShortcuts []int64 `json:"bankShortcuts"`
}

func DefaultGuildEconomySettings() GuildEconomySettings {
	return GuildEconomySettings{TransferMin: 1, PlayerBounties: true, BountyMin: 100, BountyDays: 7, PlayerTransfers: true, BankDeposits: true, BankShortcuts: []int64{1000, 5000, 10000}}
}

// maxPlayerBounty is the most one bounty can be: bounties.reward_points is a 32-bit column.
const maxPlayerBounty int64 = 1<<31 - 1

func (s GuildEconomySettings) Validate() error {
	ok := func(min, max, ceil int64) bool {
		return min >= 1 && min <= ceil && max >= 0 && max <= ceil && (max == 0 || max >= min)
	}
	if !ok(s.TransferMin, s.TransferMax, MaxLedgerAmount) || !ok(s.BountyMin, s.BountyMax, maxPlayerBounty) ||
		s.TransferDailyLimit < 0 || s.TransferDailyLimit > MaxLedgerAmount || (s.TransferDailyLimit > 0 && s.TransferDailyLimit < s.TransferMin) || s.BountyDays < 1 || s.BountyDays > 90 || !s.validBank() {
		return errors.New("economy limits are out of range")
	}
	return nil
}

type EconomyChannelsRepository struct{ pool *pgxpool.Pool }

func NewEconomyChannelsRepository(pool *pgxpool.Pool) *EconomyChannelsRepository {
	return &EconomyChannelsRepository{pool: pool}
}

func guildEconomySettings(ctx context.Context, q querier, guildID int64) (GuildEconomySettings, error) {
	s := DefaultGuildEconomySettings()
	err := q.QueryRow(ctx, `SELECT transfer_min,transfer_max,transfer_daily_limit,player_bounties,bounty_min,bounty_max,bounty_days,player_transfers,bank_name,bank_deposits,bank_move_max,bank_shortcuts FROM guild_economy_settings WHERE guild_id=$1`, guildID).
		Scan(&s.TransferMin, &s.TransferMax, &s.TransferDailyLimit, &s.PlayerBounties, &s.BountyMin, &s.BountyMax, &s.BountyDays, &s.PlayerTransfers, &s.BankName, &s.BankDeposits, &s.BankMoveMax, &s.BankShortcuts)
	if errors.Is(err, pgx.ErrNoRows) {
		return DefaultGuildEconomySettings(), nil
	}
	return s, err
}

func (r *EconomyChannelsRepository) Settings(ctx context.Context, guildID int64) (GuildEconomySettings, error) {
	return guildEconomySettings(ctx, r.pool, guildID)
}

func (r *EconomyChannelsRepository) SaveSettings(ctx context.Context, guildID int64, s GuildEconomySettings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	_, err := r.pool.Exec(ctx, `INSERT INTO guild_economy_settings(guild_id,transfer_min,transfer_max,transfer_daily_limit,player_bounties,bounty_min,bounty_max,bounty_days,player_transfers,bank_name,bank_deposits,bank_move_max,bank_shortcuts)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) ON CONFLICT (guild_id) DO UPDATE SET transfer_min=EXCLUDED.transfer_min,transfer_max=EXCLUDED.transfer_max,transfer_daily_limit=EXCLUDED.transfer_daily_limit,
player_bounties=EXCLUDED.player_bounties,bounty_min=EXCLUDED.bounty_min,bounty_max=EXCLUDED.bounty_max,bounty_days=EXCLUDED.bounty_days,player_transfers=EXCLUDED.player_transfers,bank_name=EXCLUDED.bank_name,bank_deposits=EXCLUDED.bank_deposits,bank_move_max=EXCLUDED.bank_move_max,bank_shortcuts=EXCLUDED.bank_shortcuts,updated_at=NOW()`,
		guildID, s.TransferMin, s.TransferMax, s.TransferDailyLimit, s.PlayerBounties, s.BountyMin, s.BountyMax, s.BountyDays, s.PlayerTransfers, s.BankName, s.BankDeposits, s.BankMoveMax, append([]int64{}, s.BankShortcuts...))
	return err
}

// lockBalances creates (when missing) and locks the players' balance rows, always in the same
// order, so two people sending to each other at once wait instead of deadlocking.
func lockBalances(ctx context.Context, tx pgx.Tx, guildID int64, players ...int64) error {
	if _, err := tx.Exec(ctx, `INSERT INTO player_points(guild_id,player_id) SELECT $1,p FROM unnest($2::bigint[]) p ORDER BY p ON CONFLICT DO NOTHING`, guildID, players); err != nil {
		return fmt.Errorf("balance rows: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT player_id FROM player_points WHERE guild_id=$1 AND player_id=ANY($2) ORDER BY player_id FOR UPDATE`, guildID, players)
	if err != nil {
		return fmt.Errorf("lock balances: %w", err)
	}
	rows.Close()
	return rows.Err()
}

// PointTransfer is one completed transfer.
type PointTransfer struct {
	ID, SenderID, RecipientID int64
	SenderName, RecipientName string
	Amount                    int64
	SenderBalance             int64 // after the transfer (Transfer only)
	CreatedAt                 time.Time
	Duplicate                 bool  // this confirmation had already been carried out
	LedgerID                  int64 // the sender's ledger row, the reference both the receipt and the history show (Transfer only)
}

type TransferRequest struct {
	GuildID, ServerID     int64
	SenderID, RecipientID int64
	Amount                int64
	// Key identifies the confirmation; the same key never moves points twice.
	Key string
	// CheckOnly reads what became of the request with this key and moves nothing.
	CheckOnly bool
}

// Transfer moves points between two players of the guild: both ledger rows and the record, or
// nothing.
func (r *EconomyChannelsRepository) Transfer(ctx context.Context, q TransferRequest) (PointTransfer, error) {
	switch {
	case q.SenderID <= 0 || q.RecipientID <= 0 || q.Key == "":
		return PointTransfer{}, ErrTransferPlayer
	case q.SenderID == q.RecipientID:
		return PointTransfer{}, ErrTransferSelf
	case q.Amount <= 0 || q.Amount > MaxLedgerAmount:
		return PointTransfer{}, ErrTransferRange
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return PointTransfer{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	out := PointTransfer{SenderID: q.SenderID, RecipientID: q.RecipientID, Amount: q.Amount}
	err = tx.QueryRow(ctx, `SELECT a.display_name,b.display_name FROM players a JOIN players b ON b.guild_id=a.guild_id WHERE a.guild_id=$1 AND a.id=$2 AND b.id=$3`, q.GuildID, q.SenderID, q.RecipientID).Scan(&out.SenderName, &out.RecipientName)
	if errors.Is(err, pgx.ErrNoRows) {
		return PointTransfer{}, ErrTransferPlayer
	}
	if err != nil {
		return PointTransfer{}, err
	}
	// Holding the sender's balance row is also what makes the repeat check and the daily limit
	// exact: a second press waits here and then finds the first one's record.
	if err := lockBalances(ctx, tx, q.GuildID, q.SenderID, q.RecipientID); err != nil {
		return PointTransfer{}, err
	}
	var prevTo, prevAmount int64
	err = tx.QueryRow(ctx, `SELECT id,recipient_player_id,amount,created_at FROM point_transfers WHERE guild_id=$1 AND sender_player_id=$2 AND request_key=$3`, q.GuildID, q.SenderID, q.Key).Scan(&out.ID, &prevTo, &prevAmount, &out.CreatedAt)
	switch {
	case err == nil:
		if prevTo != q.RecipientID || prevAmount != q.Amount {
			return PointTransfer{}, ErrRequestMismatch
		}
		out.Duplicate = true
		err = tx.QueryRow(ctx, `SELECT pp.balance,COALESCE(t.id,0) FROM player_points pp LEFT JOIN point_transactions t ON t.guild_id=pp.guild_id AND t.player_id=pp.player_id AND t.reason_type=$3 AND t.source_key=$4 WHERE pp.guild_id=$1 AND pp.player_id=$2`,
			q.GuildID, q.SenderID, TxTransferOut, fmt.Sprintf("transfer:%d", out.ID)).Scan(&out.SenderBalance, &out.LedgerID)
		return out, err
	case !errors.Is(err, pgx.ErrNoRows):
		return PointTransfer{}, err
	case q.CheckOnly:
		return PointTransfer{}, ErrRequestUnknown
	}
	s, err := guildEconomySettings(ctx, tx, q.GuildID)
	if err != nil {
		return PointTransfer{}, err
	}
	if !s.PlayerTransfers {
		return PointTransfer{}, ErrTransfersOff
	}
	if q.Amount < s.TransferMin || (s.TransferMax > 0 && q.Amount > s.TransferMax) {
		return PointTransfer{}, ErrTransferRange
	}
	if s.TransferDailyLimit > 0 {
		var today int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount),0)::bigint FROM point_transfers WHERE guild_id=$1 AND sender_player_id=$2 AND created_at >= date_trunc('day', NOW() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'`, q.GuildID, q.SenderID).Scan(&today); err != nil {
			return PointTransfer{}, err
		}
		if q.Amount > s.TransferDailyLimit-today {
			return PointTransfer{}, ErrTransferDailyLimit
		}
	}
	if err := tx.QueryRow(ctx, `INSERT INTO point_transfers(guild_id,server_id,sender_player_id,recipient_player_id,amount,request_key) VALUES($1,NULLIF($2,0),$3,$4,$5,$6) RETURNING id,created_at`,
		q.GuildID, q.ServerID, q.SenderID, q.RecipientID, q.Amount, q.Key).Scan(&out.ID, &out.CreatedAt); err != nil {
		return PointTransfer{}, err
	}
	ref := fmt.Sprintf("transfer:%d", out.ID)
	sent, err := applyLedger(ctx, tx, LedgerParams{GuildID: q.GuildID, PlayerID: q.SenderID, ServerID: q.ServerID, Type: TxTransferOut, Amount: q.Amount, ReferenceID: ref, SourceID: out.ID, Description: "Sent to " + out.RecipientName, CreatedBy: "SYSTEM"}, true)
	if err != nil {
		return PointTransfer{}, err
	}
	// Not "earned": passing points around must not raise the leaderboard score.
	if _, err := applyLedger(ctx, tx, LedgerParams{GuildID: q.GuildID, PlayerID: q.RecipientID, ServerID: q.ServerID, Type: TxTransferIn, Amount: q.Amount, ReferenceID: ref, SourceID: out.ID, Description: "Received from " + out.SenderName, CreatedBy: "SYSTEM"}, false); err != nil {
		return PointTransfer{}, err
	}
	out.SenderBalance, out.LedgerID = sent.BalanceAfter, sent.ID
	return out, tx.Commit(ctx)
}

// Transfers lists a player's transfers, both ways, newest first.
func (r *EconomyChannelsRepository) Transfers(ctx context.Context, guildID, playerID int64, limit int) ([]PointTransfer, error) {
	rows, err := r.pool.Query(ctx, `SELECT t.id,t.sender_player_id,t.recipient_player_id,s.display_name,p.display_name,t.amount,t.created_at
FROM point_transfers t JOIN players s ON s.id=t.sender_player_id JOIN players p ON p.id=t.recipient_player_id
WHERE t.guild_id=$1 AND (t.sender_player_id=$2 OR t.recipient_player_id=$2) ORDER BY t.id DESC LIMIT $3`, guildID, playerID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PointTransfer
	for rows.Next() {
		var t PointTransfer
		if err := rows.Scan(&t.ID, &t.SenderID, &t.RecipientID, &t.SenderName, &t.RecipientName, &t.Amount, &t.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// PlayerBounty is a bounty a player pays for.
type PlayerBounty struct {
	GuildID, ServerID  int64
	PlacerID, TargetID int64
	PlacerDiscordID    string
	Amount             int64
	Reason, Key        string
	// CheckOnly reads what became of the request with this key and places nothing.
	CheckOnly bool
}

// PlaceBounty takes the reward from the placer and opens the bounty, together. The points stay
// held (bounty_funding) until the bounty is claimed, or are paid back when it is not.
func (r *EconomyChannelsRepository) PlaceBounty(ctx context.Context, q PlayerBounty) (b Bounty, balance int64, duplicate bool, err error) {
	switch {
	case q.PlacerID <= 0 || q.TargetID <= 0 || q.Key == "":
		return b, 0, false, ErrTransferPlayer
	case q.PlacerID == q.TargetID:
		return b, 0, false, ErrTransferSelf
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return b, 0, false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var name string
	err = tx.QueryRow(ctx, `SELECT t.display_name FROM players p JOIN players t ON t.guild_id=p.guild_id WHERE p.guild_id=$1 AND p.id=$2 AND t.id=$3`, q.GuildID, q.PlacerID, q.TargetID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return b, 0, false, ErrTransferPlayer
	}
	if err != nil {
		return b, 0, false, err
	}
	if err := lockBalances(ctx, tx, q.GuildID, q.PlacerID); err != nil {
		return b, 0, false, err
	}
	var prevID int64
	err = tx.QueryRow(ctx, `SELECT bounty_id FROM bounty_funding WHERE guild_id=$1 AND player_id=$2 AND request_key=$3`, q.GuildID, q.PlacerID, q.Key).Scan(&prevID)
	if err == nil {
		prev, err := scanBounty(tx.QueryRow(ctx, `SELECT `+bountyCols+` FROM bounties WHERE id=$1`, prevID))
		if err != nil {
			return b, 0, false, err
		}
		if prev.TargetPlayerID != q.TargetID || prev.RewardPoints != q.Amount {
			return b, 0, false, ErrRequestMismatch
		}
		prev.TargetName = name
		err = tx.QueryRow(ctx, `SELECT balance FROM player_points WHERE guild_id=$1 AND player_id=$2`, q.GuildID, q.PlacerID).Scan(&balance)
		return *prev, balance, true, err
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return b, 0, false, err
	} else if q.CheckOnly {
		return b, 0, false, ErrRequestUnknown
	}
	s, err := guildEconomySettings(ctx, tx, q.GuildID)
	if err != nil {
		return b, 0, false, err
	}
	if !s.PlayerBounties {
		return b, 0, false, ErrPlayerBountiesOff
	}
	if q.Amount < s.BountyMin || q.Amount > maxPlayerBounty || (s.BountyMax > 0 && q.Amount > s.BountyMax) {
		return b, 0, false, ErrTransferRange
	}
	now := time.Now().UTC()
	created, err := scanBounty(tx.QueryRow(ctx, `INSERT INTO bounties(guild_id,server_id,target_player_id,created_by_type,created_by_discord_user_id,status,reward_points,reason,starts_at,expires_at)
VALUES($1,NULLIF($2,0),$3,$4,NULLIF($5,''),$6,$7,$8,$9,$10) RETURNING `+bountyCols, q.GuildID, q.ServerID, q.TargetID, BountyPlayer, q.PlacerDiscordID, BountyActive, q.Amount, q.Reason, now, now.AddDate(0, 0, s.BountyDays)))
	if err != nil {
		return b, 0, false, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO bounty_funding(bounty_id,guild_id,player_id,amount,request_key) VALUES($1,$2,$3,$4,$5)`, created.ID, q.GuildID, q.PlacerID, q.Amount, q.Key); err != nil {
		return b, 0, false, err
	}
	entry, err := applyLedger(ctx, tx, LedgerParams{GuildID: q.GuildID, PlayerID: q.PlacerID, ServerID: q.ServerID, Type: TxBountyPlaced, Amount: q.Amount, ReferenceID: fmt.Sprintf("bounty:%d", created.ID), SourceID: created.ID, Description: "Bounty on " + name, CreatedBy: "SYSTEM"}, true)
	if err != nil {
		return b, 0, false, err
	}
	created.TargetName = name
	return *created, entry.BalanceAfter, false, tx.Commit(ctx)
}

// RefundBounties pays back every player-funded bounty that ended without a claim. Each is paid
// back once: the funding row is locked and marked, and the ledger reference is the bounty.
func (r *EconomyChannelsRepository) RefundBounties(ctx context.Context) (int, error) {
	refunded := 0
	for {
		n, err := r.refundOne(ctx)
		if err != nil || n == 0 {
			return refunded, err
		}
		refunded++
	}
}

func (r *EconomyChannelsRepository) refundOne(ctx context.Context) (int, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var bountyID, guildID, playerID, amount, serverID int64
	err = tx.QueryRow(ctx, `SELECT f.bounty_id,f.guild_id,f.player_id,f.amount,COALESCE(b.server_id,0) FROM bounty_funding f JOIN bounties b ON b.id=f.bounty_id
WHERE f.refunded_at IS NULL AND b.status IN ('EXPIRED','CANCELLED') ORDER BY f.bounty_id LIMIT 1 FOR UPDATE OF f SKIP LOCKED`).Scan(&bountyID, &guildID, &playerID, &amount, &serverID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if _, err := applyLedger(ctx, tx, LedgerParams{GuildID: guildID, PlayerID: playerID, ServerID: serverID, Type: TxBountyRefund, Amount: amount, ReferenceID: fmt.Sprintf("bounty:%d", bountyID), SourceID: bountyID, Description: "Unclaimed bounty", CreatedBy: "SYSTEM"}, false); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bounty_funding SET refunded_at=NOW() WHERE bounty_id=$1`, bountyID); err != nil {
		return 0, err
	}
	return 1, tx.Commit(ctx)
}

// PlacedBounty is a bounty a player paid for.
type PlacedBounty struct {
	Target, Status string
	Amount         int64
	ExpiresAt      *time.Time
	ClaimedBy      string
	Refunded       bool
}

func (r *EconomyChannelsRepository) PlacedBounties(ctx context.Context, guildID, playerID int64, limit int) ([]PlacedBounty, error) {
	rows, err := r.pool.Query(ctx, `SELECT t.display_name,b.status,f.amount,b.expires_at,COALESCE(c.display_name,''),f.refunded_at IS NOT NULL
FROM bounty_funding f JOIN bounties b ON b.id=f.bounty_id JOIN players t ON t.id=b.target_player_id LEFT JOIN players c ON c.id=b.claimed_by_player_id
WHERE f.guild_id=$1 AND f.player_id=$2 ORDER BY b.id DESC LIMIT $3`, guildID, playerID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PlacedBounty
	for rows.Next() {
		var p PlacedBounty
		if err := rows.Scan(&p.Target, &p.Status, &p.Amount, &p.ExpiresAt, &p.ClaimedBy, &p.Refunded); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// RichEntry is one place on the rich list.
type RichEntry struct {
	Position int64
	Name     string
	Balance  int64 // net worth: wallet and bank together
}

// Every bank account has a player_points row (a deposit takes from it), so that table lists everyone.
const richListSQL = `SELECT RANK() OVER (ORDER BY pp.balance+COALESCE(ba.balance,0) DESC) AS pos, p.id, p.display_name, pp.balance+COALESCE(ba.balance,0) AS balance FROM player_points pp JOIN players p ON p.id=pp.player_id AND p.guild_id=pp.guild_id
LEFT JOIN bank_accounts ba ON ba.guild_id=pp.guild_id AND ba.player_id=pp.player_id
WHERE pp.guild_id=$1 AND pp.balance+COALESCE(ba.balance,0)>0 AND NOT EXISTS (SELECT 1 FROM rich_list_optouts o WHERE o.guild_id=pp.guild_id AND o.player_id=pp.player_id)`

// RichList lists the highest net worths of the guild, leaving out players who hid themselves.
func (r *EconomyChannelsRepository) RichList(ctx context.Context, guildID int64, limit int) ([]RichEntry, error) {
	rows, err := r.pool.Query(ctx, `SELECT pos,display_name,balance FROM (`+richListSQL+`) x ORDER BY pos,display_name,id LIMIT $2`, guildID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RichEntry
	for rows.Next() {
		var e RichEntry
		if err := rows.Scan(&e.Position, &e.Name, &e.Balance); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// RichListStanding is one player's own place; Position is 0 when they are not on the list.
func (r *EconomyChannelsRepository) RichListStanding(ctx context.Context, guildID, playerID int64) (e RichEntry, hidden bool, err error) {
	if err = r.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM rich_list_optouts WHERE guild_id=$1 AND player_id=$2)`, guildID, playerID).Scan(&hidden); err != nil {
		return e, false, err
	}
	err = r.pool.QueryRow(ctx, `SELECT pos,display_name,balance FROM (`+richListSQL+`) x WHERE id=$2`, guildID, playerID).Scan(&e.Position, &e.Name, &e.Balance)
	if errors.Is(err, pgx.ErrNoRows) {
		return RichEntry{}, hidden, nil
	}
	return e, hidden, err
}

// HideFromRichList takes a player off the list, or puts them back.
func (r *EconomyChannelsRepository) HideFromRichList(ctx context.Context, guildID, playerID int64, hide bool) error {
	q := `DELETE FROM rich_list_optouts WHERE guild_id=$1 AND player_id=$2`
	if hide {
		q = `INSERT INTO rich_list_optouts(guild_id,player_id) VALUES($1,$2) ON CONFLICT DO NOTHING`
	}
	_, err := r.pool.Exec(ctx, q, guildID, playerID)
	return err
}

// Rewards lists the player's latest rewards (daily play, challenges), newest first.
func (r *EconomyChannelsRepository) Rewards(ctx context.Context, guildID, playerID int64, limit int) ([]LedgerEntry, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+ledgerCols+` FROM point_transactions WHERE guild_id=$1 AND player_id=$2 AND reason_type=$3 AND source_key LIKE 'reward:daily:%' ORDER BY id DESC LIMIT $4`, guildID, playerID, TxSystemReward, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LedgerEntry
	for rows.Next() {
		e, err := scanLedger(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// HasReward reports whether the player's reward with this ledger reference was paid.
func (r *EconomyChannelsRepository) HasReward(ctx context.Context, guildID, playerID int64, reference string) (bool, error) {
	var ok bool
	err := r.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM point_transactions WHERE guild_id=$1 AND player_id=$2 AND reason_type=$3 AND source_key=$4)`, guildID, playerID, TxSystemReward, reference).Scan(&ok)
	return ok, err
}
