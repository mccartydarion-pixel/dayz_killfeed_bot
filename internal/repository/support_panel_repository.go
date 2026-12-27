package repository

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// The public support channel (migration 0160, docs/SUPPORT_TICKETS.md "The support channel"). A
// Discord server gets one when any of its game servers takes tickets, and keeps it afterwards.

// SupportPanelRecheck is how often a finished panel is looked at again, so a deleted one comes back.
const SupportPanelRecheck = 15 * time.Minute

// SupportPanelJob is one Discord server whose panel must be created or looked at.
type SupportPanelJob struct {
	GuildRowID     int64
	DiscordGuildID string
	// Open: at least one game server there takes tickets.
	Open     bool
	Attempts int
	// Lease identifies this attempt. A save during it moves the time, and the save then wins.
	Lease time.Time
}

// SupportPanel is what is known to be on Discord ("" = nothing).
type SupportPanel struct{ ChannelID, MessageID, Shown string }

// supportPanelBackoff is the wait after a failed attempt: like a channel's, then once a day.
func supportPanelBackoff(attempts int) time.Duration {
	if attempts >= SupportMaxDiscordAttempts {
		return 24 * time.Hour
	}
	return supportBackoff(attempts)
}

// ClaimPanel leases one Discord server that takes tickets or already has a panel, or returns nil.
func (r *SupportTicketRepository) ClaimPanel(ctx context.Context, now time.Time) (*SupportPanelJob, error) {
	var j SupportPanelJob
	err := r.pool.QueryRow(ctx, `
WITH takes AS (
    SELECT dc.guild_id FROM installations i
      JOIN discord_guild_connections dc ON dc.id = i.discord_guild_connection_id
      JOIN upgrade_settings u ON u.server_id = i.game_server_id
     WHERE u.settings->>'supportTickets' = 'true' GROUP BY dc.guild_id),
due AS (
    SELECT g.id, g.discord_guild_id, t.guild_id IS NOT NULL AS open
      FROM guilds g LEFT JOIN takes t ON t.guild_id = g.id LEFT JOIN support_panels p ON p.guild_id = g.id
     WHERE (t.guild_id IS NOT NULL OR p.channel_id IS NOT NULL) AND (p.guild_id IS NULL OR p.check_after <= $1)
     ORDER BY p.check_after NULLS FIRST, g.id LIMIT 1),
claimed AS (
    INSERT INTO support_panels(guild_id, attempts, check_after) SELECT id, 1, $2 FROM due
    ON CONFLICT (guild_id) DO UPDATE SET attempts = support_panels.attempts + 1, check_after = EXCLUDED.check_after
     WHERE support_panels.check_after <= $1
    RETURNING guild_id, attempts, check_after)
SELECT due.id, due.discord_guild_id, due.open, c.attempts, c.check_after FROM claimed c JOIN due ON due.id = c.guild_id`,
		now, now.Add(supportLease)).Scan(&j.GuildRowID, &j.DiscordGuildID, &j.Open, &j.Attempts, &j.Lease)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &j, nil
}

// Panel reads what is on Discord for a server.
func (r *SupportTicketRepository) Panel(ctx context.Context, guildRowID int64) (SupportPanel, error) {
	var p SupportPanel
	err := r.pool.QueryRow(ctx, `SELECT COALESCE(channel_id,''), COALESCE(message_id,''), shown FROM support_panels WHERE guild_id=$1`, guildRowID).
		Scan(&p.ChannelID, &p.MessageID, &p.Shown)
	if errors.Is(err, pgx.ErrNoRows) {
		return SupportPanel{}, nil
	}
	return p, err
}

// SavePanel records what is on Discord for a server.
func (r *SupportTicketRepository) SavePanel(ctx context.Context, guildRowID int64, p SupportPanel) error {
	return execShop(ctx, r.pool, `UPDATE support_panels SET channel_id=NULLIF($2,''), message_id=NULLIF($3,''), shown=$4 WHERE guild_id=$1`,
		guildRowID, p.ChannelID, p.MessageID, p.Shown)
}

// EndPanel schedules the next look at a panel: the next retry when the attempt failed.
func (r *SupportTicketRepository) EndPanel(ctx context.Context, j SupportPanelJob, failed bool, now time.Time) error {
	attempts, wait := 0, SupportPanelRecheck
	if failed {
		attempts, wait = j.Attempts, supportPanelBackoff(j.Attempts)
	}
	return execShop(ctx, r.pool, `UPDATE support_panels SET attempts=$3, check_after=$4 WHERE guild_id=$1 AND check_after=$2`,
		j.GuildRowID, j.Lease, attempts, now.Add(wait))
}

// QueuePanel asks for a look now at the panel of a game server's Discord server, with fresh retries.
func (r *SupportTicketRepository) QueuePanel(ctx context.Context, serverID int64) error {
	return execShop(ctx, r.pool, `UPDATE support_panels SET attempts=0, check_after=NOW() - INTERVAL '1 second'
 WHERE guild_id IN (SELECT dc.guild_id FROM installations i JOIN discord_guild_connections dc ON dc.id = i.discord_guild_connection_id WHERE i.game_server_id=$1)`, serverID)
}

// WithGuildLock runs fn while no other worker, in this process or another, creates support channels
// in the same Discord server.
func (r *SupportTicketRepository) WithGuildLock(ctx context.Context, guildRowID int64, fn func() error) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := execShop(ctx, tx, `SELECT pg_advisory_xact_lock(hashtextextended('support-discord-guild:' || $1::bigint, 0))`, guildRowID); err != nil {
		return err
	}
	if err := fn(); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
