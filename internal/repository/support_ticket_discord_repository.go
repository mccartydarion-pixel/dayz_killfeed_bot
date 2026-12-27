package repository

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// The Discord side of general support tickets (docs/SUPPORT_TICKETS.md "Discord sync"): creating a
// ticket's private channel, posting each reply into it, and removing it after the ticket closes.
// Work is leased by moving its next-attempt time forward (FOR UPDATE SKIP LOCKED), so several bot
// instances share it and a crashed attempt is retried.

// SupportChannelJob is one ticket that needs a Discord channel, or whose channel must be removed.
type SupportChannelJob struct {
	Ticket         SupportTicket
	GuildRowID     int64
	DiscordGuildID string
	Attempts       int
}

// SupportPostJob is one reply to post in its ticket's channel.
type SupportPostJob struct {
	Ticket         SupportTicket
	Message        SupportMessage
	GuildRowID     int64
	DiscordGuildID string
	Attempts       int
}

// supportBackoff is the wait before attempt n+1: 1, 2, 4 ... minutes, at most an hour.
func supportBackoff(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	if attempts > 6 {
		return time.Hour
	}
	return time.Minute << (attempts - 1)
}

const supportGuildJoin = `
  JOIN installations i ON i.id = t.installation_id
  JOIN discord_guild_connections dc ON dc.id = i.discord_guild_connection_id
  JOIN guilds g ON g.id = dc.guild_id`

// ClaimChannel leases the oldest open general ticket without a channel, or returns nil. A Discord
// server that already has SupportMaxChannelsPerGuild general channels waits without using attempts.
func (r *SupportTicketRepository) ClaimChannel(ctx context.Context, now time.Time) (*SupportChannelJob, error) {
	var j SupportChannelJob
	dest := append(supportTicketDest(&j.Ticket), &j.Attempts, &j.GuildRowID, &j.DiscordGuildID)
	err := r.pool.QueryRow(ctx, `
WITH due AS (
    SELECT t.id, g.id AS guild_id, g.discord_guild_id
      FROM shop_order_tickets t`+supportGuildJoin+`
     WHERE t.kind='GENERAL' AND t.status<>'CLOSED' AND t.discord_channel_id IS NULL
       AND t.general_channel_attempts < $3 AND t.general_channel_after <= $1
       AND (SELECT COUNT(*) FROM shop_order_tickets o
              JOIN installations oi ON oi.id = o.installation_id
              JOIN discord_guild_connections odc ON odc.id = oi.discord_guild_connection_id
             WHERE odc.guild_id = g.id AND o.kind='GENERAL' AND o.discord_channel_id IS NOT NULL) < $4
     ORDER BY t.id LIMIT 1 FOR UPDATE OF t SKIP LOCKED)
UPDATE shop_order_tickets t
   SET general_channel_attempts = t.general_channel_attempts + 1, general_channel_after = $2
  FROM due WHERE t.id = due.id
RETURNING `+supportTicketCols+`, t.general_channel_attempts, due.guild_id, due.discord_guild_id`,
		now, now.Add(supportLease), SupportMaxDiscordAttempts, SupportMaxChannelsPerGuild).Scan(dest...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &j, nil
}

// ReleaseChannel schedules the next attempt at creating a channel.
func (r *SupportTicketRepository) ReleaseChannel(ctx context.Context, ticketID int64, attempts int, now time.Time) error {
	return execShop(ctx, r.pool, `UPDATE shop_order_tickets SET general_channel_after=$2
 WHERE id=$1 AND kind='GENERAL' AND discord_channel_id IS NULL`, ticketID, now.Add(supportBackoff(attempts)))
}

// SetChannel records the channel created for a general ticket. ok is false when the ticket already
// has one, so the caller can remove the extra channel.
func (r *SupportTicketRepository) SetChannel(ctx context.Context, ticketID int64, channelID string) (ok bool, err error) {
	err = r.pool.QueryRow(ctx, `UPDATE shop_order_tickets SET discord_channel_id=$2, updated_at=NOW()
 WHERE id=$1 AND kind='GENERAL' AND discord_channel_id IS NULL RETURNING TRUE`, ticketID, channelID).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return ok, err
}

// ForgetChannel drops a channel that no longer exists on Discord (somebody deleted it, or cleanup
// did). An open ticket then gets a new one while it has attempts left.
func (r *SupportTicketRepository) ForgetChannel(ctx context.Context, ticketID int64, channelID string) error {
	return execShop(ctx, r.pool, `UPDATE shop_order_tickets SET discord_channel_id=NULL, channel_delete_after=NULL, general_channel_after=NOW(), updated_at=NOW()
 WHERE id=$1 AND kind='GENERAL' AND discord_channel_id=$2`, ticketID, channelID)
}

// ClaimPost leases the oldest unposted reply of a ticket that has a channel, or returns nil. Replies
// of one ticket are posted in order: a later one waits for an earlier one that is still pending.
func (r *SupportTicketRepository) ClaimPost(ctx context.Context, now time.Time) (*SupportPostJob, error) {
	var j SupportPostJob
	m := &j.Message
	dest := append([]any{&m.ID, &m.TicketID, &m.AuthorRole, &m.AuthorDiscordID, &m.Via, &m.Body, &m.CreatedAt, &j.Attempts, &j.GuildRowID, &j.DiscordGuildID},
		supportTicketDest(&j.Ticket)...)
	err := r.pool.QueryRow(ctx, `
WITH due AS (
    SELECT m.id FROM support_ticket_messages m
      JOIN shop_order_tickets t ON t.id = m.ticket_id AND t.discord_channel_id IS NOT NULL
     WHERE m.post_state='PENDING' AND m.post_after <= $1
       AND NOT EXISTS (SELECT 1 FROM support_ticket_messages e WHERE e.ticket_id = m.ticket_id AND e.post_state='PENDING' AND e.id < m.id)
     ORDER BY m.id LIMIT 1 FOR UPDATE OF m SKIP LOCKED),
claimed AS (
    UPDATE support_ticket_messages m SET post_attempts = m.post_attempts + 1, post_after = $2
      FROM due WHERE m.id = due.id AND m.post_state='PENDING'
    RETURNING m.*)
SELECT c.id, c.ticket_id, c.author_role, c.author_discord_id, c.via, c.body, c.created_at, c.post_attempts, g.id, g.discord_guild_id, `+supportTicketCols+`
  FROM claimed c JOIN shop_order_tickets t ON t.id = c.ticket_id`+supportGuildJoin, now, now.Add(supportLease)).Scan(dest...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &j, nil
}

// MarkPosted records the Discord message of a reply.
func (r *SupportTicketRepository) MarkPosted(ctx context.Context, messageID int64, discordMessageID string) error {
	return execShop(ctx, r.pool, `UPDATE support_ticket_messages SET post_state='POSTED', discord_message_id=NULLIF($2,'')
 WHERE id=$1 AND post_state='PENDING'`, messageID, discordMessageID)
}

// ReleasePost schedules the next attempt at posting a reply; after the last one it ends as FAILED.
// The reply itself stays readable on the website.
func (r *SupportTicketRepository) ReleasePost(ctx context.Context, messageID int64, attempts int, now time.Time) error {
	return execShop(ctx, r.pool, `UPDATE support_ticket_messages
   SET post_state=CASE WHEN post_attempts >= $2 THEN 'FAILED' ELSE post_state END, post_after=$3
 WHERE id=$1 AND post_state='PENDING'`, messageID, SupportMaxDiscordAttempts, now.Add(supportBackoff(attempts)))
}

// ClaimExpiredChannel leases a closed general ticket whose channel is due for removal, or returns nil.
func (r *SupportTicketRepository) ClaimExpiredChannel(ctx context.Context, now time.Time) (*SupportChannelJob, error) {
	var j SupportChannelJob
	err := r.pool.QueryRow(ctx, `UPDATE shop_order_tickets t SET channel_delete_after=$2
 WHERE t.id = (SELECT d.id FROM shop_order_tickets d
                WHERE d.kind='GENERAL' AND d.status='CLOSED' AND d.discord_channel_id IS NOT NULL AND d.channel_delete_after <= $1
                ORDER BY d.channel_delete_after LIMIT 1 FOR UPDATE SKIP LOCKED)
RETURNING `+supportTicketCols, now, now.Add(time.Hour)).Scan(supportTicketDest(&j.Ticket)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &j, nil
}

// SupportDiscordTicket is what a button press resolves to.
type SupportDiscordTicket struct {
	Ticket         SupportTicket
	GuildRowID     int64
	DiscordGuildID string
	// OpenerLinked: the account that opened the ticket still holds the VERIFIED link to its player.
	OpenerLinked bool
}

// TicketInGuild resolves a general ticket for a press in the Discord server discordGuildID. A ticket
// of any other server is not found, so a forged id reaches nothing.
func (r *SupportTicketRepository) TicketInGuild(ctx context.Context, ticketID int64, discordGuildID string) (SupportDiscordTicket, error) {
	var d SupportDiscordTicket
	dest := append(supportTicketDest(&d.Ticket), &d.GuildRowID, &d.DiscordGuildID, &d.OpenerLinked)
	err := r.pool.QueryRow(ctx, `SELECT `+supportTicketCols+`, g.id, g.discord_guild_id,
       EXISTS(SELECT 1 FROM player_links pl WHERE pl.guild_id=g.id AND pl.player_id=t.player_id AND pl.discord_user_id=t.opened_by_discord_id AND pl.status='VERIFIED')
  FROM shop_order_tickets t`+supportGuildJoin+`
 WHERE t.id=$1 AND t.kind='GENERAL' AND g.discord_guild_id=$2`, ticketID, discordGuildID).Scan(dest...)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, ErrSupportTicketNotFound
	}
	return d, err
}

// SupportCategory reads a server's support category id ("" = none yet).
func (r *SupportTicketRepository) SupportCategory(ctx context.Context, guildRowID int64) (string, error) {
	var id string
	err := r.pool.QueryRow(ctx, `SELECT COALESCE(support_category_id,'') FROM shop_ticket_discord_setup WHERE guild_id=$1`, guildRowID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// SaveSupportCategory stores a server's support category id.
func (r *SupportTicketRepository) SaveSupportCategory(ctx context.Context, guildRowID int64, categoryID string) error {
	return execShop(ctx, r.pool, `INSERT INTO shop_ticket_discord_setup(guild_id, support_category_id) VALUES($1, NULLIF($2,''))
ON CONFLICT (guild_id) DO UPDATE SET support_category_id=EXCLUDED.support_category_id, updated_at=NOW()`, guildRowID, categoryID)
}

// SupportGuild is what /ticket needs to know about the Discord server it was used in.
type SupportGuild struct {
	GuildRowID int64
	// ServerIDs are the game servers of all its installations.
	ServerIDs []int64
	// Linked: the user has a VERIFIED link there.
	Linked bool
}

// GuildForPlayer reads that for a user. An unknown Discord server has no game servers.
func (r *SupportTicketRepository) GuildForPlayer(ctx context.Context, discordGuildID, discordUserID string) (SupportGuild, error) {
	var g SupportGuild
	err := r.pool.QueryRow(ctx, `SELECT g.id,
       ARRAY(SELECT i.game_server_id FROM installations i JOIN discord_guild_connections dc ON dc.id = i.discord_guild_connection_id
              WHERE dc.guild_id = g.id AND i.game_server_id IS NOT NULL ORDER BY i.id),
       EXISTS(SELECT 1 FROM player_links pl WHERE pl.guild_id = g.id AND pl.discord_user_id = $2 AND pl.status = 'VERIFIED')
  FROM guilds g WHERE g.discord_guild_id = $1`, discordGuildID, discordUserID).Scan(&g.GuildRowID, &g.ServerIDs, &g.Linked)
	if errors.Is(err, pgx.ErrNoRows) {
		return SupportGuild{}, nil
	}
	return g, err
}
