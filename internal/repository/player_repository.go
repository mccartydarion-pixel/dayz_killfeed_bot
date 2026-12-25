package repository

import (
	"context"
	"fmt"
	"github.com/yourname/dayz-killfeed/internal/deathstats"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PlayerRepository persists players keyed by (guild, DayZ player ID).
type PlayerRepository struct {
	pool *pgxpool.Pool
}

// NewPlayerRepository creates a player repository.
func NewPlayerRepository(pool *pgxpool.Pool) *PlayerRepository {
	return &PlayerRepository{pool: pool}
}

// UpsertPlayer inserts or updates a player by (guild, DayZ ID), updating the
// display name and last_seen_at. first_seen_at is set only on first insert.
// Returns the player row ID.
func (r *PlayerRepository) UpsertPlayer(ctx context.Context, guildID int64, dayzID, displayName string, seenAt time.Time) (int64, error) {
	if dayzID == "" {
		return 0, fmt.Errorf("dayz_player_id is required")
	}
	const q = `
INSERT INTO players (guild_id, dayz_player_id, display_name, first_seen_at, last_seen_at)
VALUES ($1,$2,$3,$4,$4)
ON CONFLICT (guild_id, dayz_player_id) DO UPDATE SET
    display_name = EXCLUDED.display_name,
    last_seen_at = EXCLUDED.last_seen_at,
    updated_at = NOW()
RETURNING id`

	var id int64
	err := r.pool.QueryRow(ctx, q, guildID, dayzID, displayName, seenAt).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("upsert player: %w", err)
	}
	return id, nil
}

func (r *PlayerRepository) FindByDisplayName(ctx context.Context, guildID int64, displayName string) (int64, error) {
	var id int64
	err := r.pool.QueryRow(ctx, `SELECT id FROM players WHERE guild_id=$1 AND LOWER(display_name)=LOWER($2) ORDER BY last_seen_at DESC LIMIT 1`, guildID, displayName).Scan(&id)
	return id, err
}

// PlayerNameMatch is one of a guild's players that carries a display name.
type PlayerNameMatch struct {
	ID          int64
	DisplayName string
	LastSeenAt  *time.Time
	// LinkedDiscordUserID is the member with a VERIFIED link to the player; "" when there is none.
	LinkedDiscordUserID string
}

// MaxPlayerNameMatches bounds FindAllByDisplayName. It is one more than a Discord select menu
// holds, so a caller can tell "too many to offer" from "all of them".
const MaxPlayerNameMatches = 26

// FindAllByDisplayName returns every player of the guild with that display name (ignoring case),
// most recently seen first and the lowest id first among those seen at the same instant: the
// first row is the one FindByDisplayName returns. A display name is not unique in a guild (a
// rename can take a name another player row still carries), so anything that cannot be undone
// must use this and refuse to pick when there is more than one. Only this guild's players are
// matched: the same name in another guild is never returned.
func (r *PlayerRepository) FindAllByDisplayName(ctx context.Context, guildID int64, displayName string) ([]PlayerNameMatch, error) {
	rows, err := r.pool.Query(ctx, `SELECT p.id, p.display_name, p.last_seen_at, COALESCE(l.discord_user_id,'')
FROM players p
LEFT JOIN player_links l ON l.guild_id=p.guild_id AND l.player_id=p.id AND l.status='VERIFIED'
WHERE p.guild_id=$1 AND LOWER(p.display_name)=LOWER($2)
ORDER BY p.last_seen_at DESC NULLS LAST, p.id ASC
LIMIT $3`, guildID, displayName, MaxPlayerNameMatches)
	if err != nil {
		return nil, fmt.Errorf("find players by name: %w", err)
	}
	defer rows.Close()
	var out []PlayerNameMatch
	for rows.Next() {
		var m PlayerNameMatch
		if err := rows.Scan(&m.ID, &m.DisplayName, &m.LastSeenAt, &m.LinkedDiscordUserID); err != nil {
			return nil, fmt.Errorf("find players by name: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// CountForGuild is a lightweight read used for diagnostics only.
func (r *PlayerRepository) CountForGuild(ctx context.Context, guildID int64) (int64, error) {
	var count int64
	err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM players WHERE guild_id=$1`, guildID).Scan(&count)
	return count, err
}

// PlayerProfile is a player's persistent stats snapshot.
type PlayerProfile struct {
	DisplayName string
	Kills       int64
	// Deaths is every death; PvPDeaths are the ones caused by another player (internal/deathstats).
	Deaths      int64
	PvPDeaths   int64
	LongestKill *float64
	LastSeen    time.Time
	// SameNameOthers is how many OTHER players of the guild share this display name (ignoring
	// case). Set by the by-name lookup only; the by-id lookup leaves it 0.
	SameNameOthers int
}

// KD returns kills/deaths (the overall K/D). If deaths is zero, returns kills (no divide-by-zero).
func (p PlayerProfile) KD() float64 {
	if p.Deaths == 0 {
		return float64(p.Kills)
	}
	return float64(p.Kills) / float64(p.Deaths)
}

// PvEDeaths are the deaths not caused by another player.
func (p PlayerProfile) PvEDeaths() int64 { return deathstats.PvE(p.Deaths, p.PvPDeaths) }

// PvPKD is kills per PvP death, by the same zero rule as KD.
func (p PlayerProfile) PvPKD() float64 { return deathstats.KD(p.Kills, p.PvPDeaths) }

// DisplayNamesByID resolves player row IDs to display names in one query.
// IDs with no player row are absent from the map; zero IDs are skipped.
func (r *PlayerRepository) DisplayNamesByID(ctx context.Context, guildID int64, ids []int64) (map[int64]string, error) {
	out := make(map[int64]string, len(ids))
	want := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id != 0 {
			want = append(want, id)
		}
	}
	if len(want) == 0 {
		return out, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT id,display_name FROM players WHERE guild_id=$1 AND id=ANY($2)`, guildID, want)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}
