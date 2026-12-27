package repository

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// General player support tickets (migration 0159, docs/SUPPORT_TICKETS.md). They are rows of
// shop_order_tickets with kind GENERAL, next to the Shop's order tickets, plus their replies in
// support_ticket_messages. The website and Discord write through the same functions.
//
// Every read and write carries organization and installation. A player's calls also carry the player
// and the Discord account that opened the ticket, so a re-linked gamertag never opens the previous
// account's conversation.

// Ticket kinds.
const (
	TicketKindOrder   = "ORDER"
	TicketKindGeneral = "GENERAL"
)

// Statuses of a general ticket (an order ticket keeps TicketOpen and TicketResolved).
const (
	SupportWaitingStaff  = "WAITING_STAFF"
	SupportWaitingPlayer = "WAITING_PLAYER"
	SupportClosed        = "CLOSED"
)

// Who wrote a message.
const (
	SupportAuthorPlayer = "PLAYER"
	SupportAuthorStaff  = "STAFF"
	SupportAuthorSystem = "SYSTEM"
)

// Abuse limits, counted in the database so a restart or a second bot instance does not reset them.
const (
	SupportMaxOpenPerPlayer      = 2
	SupportMaxNewPerDay          = 3
	SupportMaxPlayerPerMinute    = 5
	SupportMaxPlayerPerDay       = 60
	SupportMaxMessagesPerTicket  = 200
	SupportMaxChannelsPerGuild   = 40
	SupportChannelRetention      = 24 * time.Hour
	SupportMaxDiscordAttempts    = 12
	supportLease                 = 5 * time.Minute
	supportClosedByStaffText     = "Closed by staff."
	supportClosedByPlayerText    = "Closed by the player."
	supportPlayerAdvisoryLockKey = "support-ticket-player"
)

var (
	ErrSupportTicketNotFound = errors.New("support ticket not found")
	// ErrSupportTicketClosed: the ticket is closed and takes no more messages.
	ErrSupportTicketClosed = errors.New("support ticket is closed")
	// ErrSupportOrderTicket: an order ticket is read-only here; it is answered in its own channel.
	ErrSupportOrderTicket = errors.New("order tickets cannot be answered here")
	ErrSupportTooManyOpen = errors.New("too many open support tickets")
	ErrSupportTooManyNew  = errors.New("too many support tickets opened today")
	ErrSupportTooFast     = errors.New("too many support messages")
	ErrSupportTicketFull  = errors.New("support ticket has reached its message limit")
	ErrSupportSuspended   = errors.New("installation is suspended")
)

// SupportTicket is one ticket of either kind, as the support routes read it.
type SupportTicket struct {
	ID, OrganizationID, InstallationID, PlayerID int64
	PlayerName                                   string
	Kind                                         string
	PurchaseID                                   *int64
	Category, Subject                            *string
	OpenedByDiscordID, OpenedVia                 string
	OpeningMessage, Status                       string
	Resolution, DiscordChannelID                 *string
	OpenedAt                                     time.Time
	LastMessageAt, LastStaffMessageAt            *time.Time
	ClosedAt                                     *time.Time
}

// SupportMessage is one reply.
type SupportMessage struct {
	ID, TicketID                     int64
	AuthorRole, AuthorDiscordID, Via string
	Body                             string
	CreatedAt                        time.Time
}

// SupportScope is the tenant a call acts in.
type SupportScope struct{ OrganizationID, InstallationID int64 }

// SupportPlayer is the caller of a player route: their verified player and their Discord account.
// Both must match a ticket. The zero value is a staff read.
type SupportPlayer struct {
	PlayerID  int64
	DiscordID string
}

// SupportTicketRepository stores general support tickets.
type SupportTicketRepository struct{ pool pgxBeginner }

func NewSupportTicketRepository(pool pgxBeginner) *SupportTicketRepository {
	return &SupportTicketRepository{pool: pool}
}

const supportTicketCols = `t.id, t.organization_id, t.installation_id, t.player_id, COALESCE((SELECT p.display_name FROM players p WHERE p.id = t.player_id), ''),
 t.kind, t.purchase_id, t.category, t.subject, t.opened_by_discord_id, t.opened_via, t.reason, t.status, t.resolution, t.discord_channel_id,
 t.opened_at, t.last_message_at, t.last_staff_message_at, t.resolved_at`

func supportTicketDest(t *SupportTicket) []any {
	return []any{&t.ID, &t.OrganizationID, &t.InstallationID, &t.PlayerID, &t.PlayerName, &t.Kind, &t.PurchaseID, &t.Category, &t.Subject,
		&t.OpenedByDiscordID, &t.OpenedVia, &t.OpeningMessage, &t.Status, &t.Resolution, &t.DiscordChannelID,
		&t.OpenedAt, &t.LastMessageAt, &t.LastStaffMessageAt, &t.ClosedAt}
}

func scanSupportTicket(row pgx.Row) (SupportTicket, error) {
	var t SupportTicket
	err := row.Scan(supportTicketDest(&t)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrSupportTicketNotFound
	}
	return t, err
}

const supportMessageCols = `id, ticket_id, author_role, author_discord_id, via, body, created_at`

func scanSupportMessage(row pgx.Row) (SupportMessage, error) {
	var m SupportMessage
	err := row.Scan(&m.ID, &m.TicketID, &m.AuthorRole, &m.AuthorDiscordID, &m.Via, &m.Body, &m.CreatedAt)
	return m, err
}

// ListForPlayer lists the caller's own tickets of both kinds, newest first.
func (r *SupportTicketRepository) ListForPlayer(ctx context.Context, s SupportScope, p SupportPlayer, beforeID int64, limit int) ([]SupportTicket, error) {
	return r.list(ctx, `SELECT `+supportTicketCols+` FROM shop_order_tickets t
 WHERE t.organization_id=$1 AND t.installation_id=$2 AND t.player_id=$3 AND t.opened_by_discord_id=$4 AND ($5::bigint = 0 OR t.id < $5)
 ORDER BY t.id DESC LIMIT $6`, s.OrganizationID, s.InstallationID, p.PlayerID, p.DiscordID, beforeID, limit)
}

// ListForStaff lists an installation's general tickets, newest first. status "" lists all.
func (r *SupportTicketRepository) ListForStaff(ctx context.Context, s SupportScope, status string, beforeID int64, limit int) ([]SupportTicket, error) {
	return r.list(ctx, `SELECT `+supportTicketCols+` FROM shop_order_tickets t
 WHERE t.organization_id=$1 AND t.installation_id=$2 AND t.kind='GENERAL' AND ($3::text = '' OR t.status = $3) AND ($4::bigint = 0 OR t.id < $4)
 ORDER BY t.id DESC LIMIT $5`, s.OrganizationID, s.InstallationID, status, beforeID, limit)
}

func (r *SupportTicketRepository) list(ctx context.Context, sql string, args ...any) ([]SupportTicket, error) {
	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SupportTicket
	for rows.Next() {
		t, err := scanSupportTicket(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Get reads one ticket. A nil player is the staff read, which sees general tickets only.
func (r *SupportTicketRepository) Get(ctx context.Context, s SupportScope, p *SupportPlayer, id int64) (SupportTicket, error) {
	return getSupportTicket(ctx, r.pool, s, p, id, false)
}

func getSupportTicket(ctx context.Context, q shopQuerier, s SupportScope, p *SupportPlayer, id int64, lock bool) (SupportTicket, error) {
	sql := `SELECT ` + supportTicketCols + ` FROM shop_order_tickets t WHERE t.id=$3 AND t.organization_id=$1 AND t.installation_id=$2`
	args := []any{s.OrganizationID, s.InstallationID, id}
	if p != nil {
		sql += ` AND t.player_id=$4 AND t.opened_by_discord_id=$5`
		args = append(args, p.PlayerID, p.DiscordID)
	} else {
		sql += ` AND t.kind='GENERAL'`
	}
	if lock {
		sql += ` FOR UPDATE OF t`
	}
	return scanSupportTicket(q.QueryRow(ctx, sql, args...))
}

// Messages reads a ticket's replies after afterID, oldest first. The caller has already proved
// access to the ticket with Get.
func (r *SupportTicketRepository) Messages(ctx context.Context, s SupportScope, ticketID, afterID int64, limit int) ([]SupportMessage, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+supportMessageCols+` FROM support_ticket_messages
 WHERE organization_id=$1 AND installation_id=$2 AND ticket_id=$3 AND id > $4 ORDER BY id LIMIT $5`, s.OrganizationID, s.InstallationID, ticketID, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SupportMessage
	for rows.Next() {
		m, err := scanSupportMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// NewSupportTicket is a player opening a general ticket.
type NewSupportTicket struct {
	Scope                                      SupportScope
	Player                                     SupportPlayer
	Category, Subject, Message, Via, ClientKey string
}

// supportSuspended refuses writes on a suspended installation.
func supportSuspended(ctx context.Context, q shopQuerier, s SupportScope) error {
	var status string
	err := q.QueryRow(ctx, `SELECT status FROM installations WHERE id=$2 AND organization_id=$1`, s.OrganizationID, s.InstallationID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSupportTicketNotFound
	}
	if err == nil && status == "SUSPENDED" {
		return ErrSupportSuspended
	}
	return err
}

// lockSupportPlayer makes one player's writes in an installation take turns, so concurrent requests
// cannot pass a limit together.
func lockSupportPlayer(ctx context.Context, q shopQuerier, s SupportScope, p SupportPlayer) error {
	return execShop(ctx, q, `SELECT pg_advisory_xact_lock(hashtextextended($1::text || ':' || $2::bigint || ':' || $3::bigint, 0))`,
		supportPlayerAdvisoryLockKey, s.InstallationID, p.PlayerID)
}

// Open creates a general ticket. The same client key from the same account returns the ticket it
// already created, with created=false.
func (r *SupportTicketRepository) Open(ctx context.Context, in NewSupportTicket) (t SupportTicket, created bool, err error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return t, false, err
	}
	defer tx.Rollback(ctx)
	s, p := in.Scope, in.Player
	if err := supportSuspended(ctx, tx, s); err != nil {
		return t, false, err
	}
	if err := lockSupportPlayer(ctx, tx, s, p); err != nil {
		return t, false, err
	}
	t, err = scanSupportTicket(tx.QueryRow(ctx, `SELECT `+supportTicketCols+` FROM shop_order_tickets t
 WHERE t.organization_id=$1 AND t.installation_id=$2 AND t.player_id=$3 AND t.opened_by_discord_id=$4 AND t.client_key=$5`,
		s.OrganizationID, s.InstallationID, p.PlayerID, p.DiscordID, in.ClientKey))
	if err == nil || !errors.Is(err, ErrSupportTicketNotFound) {
		return t, false, err
	}
	var open, today int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FILTER (WHERE status <> 'CLOSED'), COUNT(*) FILTER (WHERE opened_at > NOW() - INTERVAL '24 hours')
  FROM shop_order_tickets WHERE installation_id=$1 AND player_id=$2 AND kind='GENERAL'`, s.InstallationID, p.PlayerID).Scan(&open, &today); err != nil {
		return t, false, err
	}
	if open >= SupportMaxOpenPerPlayer {
		return t, false, ErrSupportTooManyOpen
	}
	if today >= SupportMaxNewPerDay {
		return t, false, ErrSupportTooManyNew
	}
	t, err = scanSupportTicket(tx.QueryRow(ctx, `INSERT INTO shop_order_tickets AS t
 (organization_id, installation_id, player_id, opened_by_discord_id, opened_via, reason, kind, status, category, subject, client_key, last_message_at)
 VALUES($1,$2,$3,$4,$5,$6,'GENERAL','WAITING_STAFF',$7,$8,$9,NOW()) RETURNING `+supportTicketCols,
		s.OrganizationID, s.InstallationID, p.PlayerID, p.DiscordID, in.Via, in.Message, in.Category, in.Subject, in.ClientKey))
	if err != nil {
		return t, false, err
	}
	return t, true, tx.Commit(ctx)
}

// SupportReply is one new message on a ticket. Player is nil for staff.
type SupportReply struct {
	Scope           SupportScope
	Player          *SupportPlayer
	TicketID        int64
	AuthorDiscordID string
	Via, Body       string
	ClientKey       string
}

// Reply adds a message and hands the ticket to the other side. The same client key from the same
// author returns the message it already stored, with created=false.
func (r *SupportTicketRepository) Reply(ctx context.Context, in SupportReply) (t SupportTicket, m SupportMessage, created bool, err error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return t, m, false, err
	}
	defer tx.Rollback(ctx)
	if err := supportSuspended(ctx, tx, in.Scope); err != nil {
		return t, m, false, err
	}
	if in.Player != nil {
		if err := lockSupportPlayer(ctx, tx, in.Scope, *in.Player); err != nil {
			return t, m, false, err
		}
	}
	t, err = getSupportTicket(ctx, tx, in.Scope, in.Player, in.TicketID, true)
	if err != nil {
		return t, m, false, err
	}
	if t.Kind != TicketKindGeneral {
		return t, m, false, ErrSupportOrderTicket
	}
	m, err = scanSupportMessage(tx.QueryRow(ctx, `SELECT `+supportMessageCols+` FROM support_ticket_messages
 WHERE ticket_id=$1 AND author_discord_id=$2 AND client_key=$3`, t.ID, in.AuthorDiscordID, in.ClientKey))
	if err == nil {
		return t, m, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return t, m, false, err
	}
	if t.Status == SupportClosed {
		return t, m, false, ErrSupportTicketClosed
	}
	role, status := SupportAuthorStaff, SupportWaitingPlayer
	if in.Player != nil {
		role, status = SupportAuthorPlayer, SupportWaitingStaff
		var minute, day int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FILTER (WHERE created_at > NOW() - INTERVAL '1 minute'), COUNT(*)
  FROM support_ticket_messages WHERE installation_id=$1 AND author_discord_id=$2 AND author_role='PLAYER' AND created_at > NOW() - INTERVAL '24 hours'`,
			in.Scope.InstallationID, in.AuthorDiscordID).Scan(&minute, &day); err != nil {
			return t, m, false, err
		}
		if minute >= SupportMaxPlayerPerMinute || day >= SupportMaxPlayerPerDay {
			return t, m, false, ErrSupportTooFast
		}
	}
	var total int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM support_ticket_messages WHERE ticket_id=$1`, t.ID).Scan(&total); err != nil {
		return t, m, false, err
	}
	if total >= SupportMaxMessagesPerTicket {
		return t, m, false, ErrSupportTicketFull
	}
	if m, err = insertSupportMessage(ctx, tx, t, role, in.AuthorDiscordID, in.Via, in.Body, in.ClientKey); err != nil {
		return t, m, false, err
	}
	t, err = scanSupportTicket(tx.QueryRow(ctx, `UPDATE shop_order_tickets t
   SET status=$2, last_message_at=NOW(), last_staff_message_at=CASE WHEN $3 THEN NOW() ELSE t.last_staff_message_at END, updated_at=NOW()
 WHERE t.id=$1 RETURNING `+supportTicketCols, t.ID, status, role == SupportAuthorStaff))
	if err != nil {
		return t, m, false, err
	}
	return t, m, true, tx.Commit(ctx)
}

func insertSupportMessage(ctx context.Context, q shopQuerier, t SupportTicket, role, author, via, body, clientKey string) (SupportMessage, error) {
	return scanSupportMessage(q.QueryRow(ctx, `INSERT INTO support_ticket_messages(ticket_id, organization_id, installation_id, author_role, author_discord_id, via, body, client_key)
 VALUES($1,$2,$3,$4,$5,$6,$7,NULLIF($8,'')) RETURNING `+supportMessageCols, t.ID, t.OrganizationID, t.InstallationID, role, author, via, body, clientKey))
}

// Close ends a ticket and records who closed it. player is nil for staff. Closing works on a
// suspended installation too: it only ends a conversation.
func (r *SupportTicketRepository) Close(ctx context.Context, s SupportScope, player *SupportPlayer, ticketID int64, actorDiscordID, via string) (SupportTicket, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return SupportTicket{}, err
	}
	defer tx.Rollback(ctx)
	t, err := getSupportTicket(ctx, tx, s, player, ticketID, true)
	if err != nil {
		return t, err
	}
	if t.Kind != TicketKindGeneral {
		return t, ErrSupportOrderTicket
	}
	if t.Status == SupportClosed {
		return t, ErrSupportTicketClosed
	}
	text := supportClosedByStaffText
	if player != nil {
		text = supportClosedByPlayerText
	}
	if _, err := insertSupportMessage(ctx, tx, t, SupportAuthorSystem, actorDiscordID, via, text, ""); err != nil {
		return t, err
	}
	t, err = scanSupportTicket(tx.QueryRow(ctx, `UPDATE shop_order_tickets t
   SET status='CLOSED', resolved_at=NOW(), last_message_at=NOW(), channel_delete_after=NOW() + make_interval(secs => $2),
       resolved_by_user_id=(SELECT u.id FROM app_users u WHERE u.discord_user_id=$3), updated_at=NOW()
 WHERE t.id=$1 RETURNING `+supportTicketCols, t.ID, SupportChannelRetention.Seconds(), actorDiscordID))
	if err != nil {
		return t, err
	}
	return t, tx.Commit(ctx)
}
