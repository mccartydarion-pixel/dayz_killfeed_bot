// Package prev0147 is the kill and death insert of the binary BEFORE migration 0147 (event
// identity, F9), frozen: the statements, their arguments and their duplicate answer exactly as
// commit 97d68bf ran them. Nothing in the bot uses it. It exists so tests can let "the previous
// binary" write to, and read lines against, the schema after the migration: an old process that
// is still running during a deploy, and a rollback of the code without undoing the migration.
//
// Do not update these statements when the live ones change: they are a record, not a copy to
// keep in step.
package prev0147

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Store is the previous binary's persistence store: it has only the methods that binary's queue
// knew (no identified insert), and it ignores KillRecord.IdentityKey, which did not exist.
type Store struct {
	Pool    *pgxpool.Pool
	Players *repository.PlayerRepository
}

// NewStore returns the previous binary's store over pool.
func NewStore(pool *pgxpool.Pool) Store {
	return Store{Pool: pool, Players: repository.NewPlayerRepository(pool)}
}

func (s Store) UpsertPlayer(ctx context.Context, guildID int64, dayzID, displayName string, seenAt time.Time) (int64, error) {
	return s.Players.UpsertPlayer(ctx, guildID, dayzID, displayName, seenAt)
}

func (s Store) InsertKill(ctx context.Context, k repository.KillRecord) error {
	_, err := s.InsertKillReturning(ctx, k)
	return err
}

// InsertKillReturning is KillRepository.InsertKillReturning as of 97d68bf.
func (s Store) InsertKillReturning(ctx context.Context, k repository.KillRecord) (int64, error) {
	const q = `
	WITH k AS (
	INSERT INTO kills (guild_id, server_id, session_id, event_fingerprint, killer_player_id, victim_player_id,
	killer_hub_faction_id, victim_hub_faction_id, season_id, war_id, weapon_raw, weapon_display, distance, headshot, longshot, kill_style, event_time,
	killing_spree, killer_streak_after, streak_ended, ended_streak_count, source_file, source_offset, source_local_time)
	VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24)
	RETURNING id
	), victim_death AS (
	INSERT INTO deaths (guild_id, server_id, session_id, event_fingerprint, player_id, season_id, death_type, event_time,
	source_file, source_offset, source_local_time)
	SELECT $1, $2, $3, 'pvp:' || $4, $6, $9, 'PVP', $17, $22, $23, $24
	FROM k WHERE $6::bigint IS NOT NULL AND $5::bigint IS DISTINCT FROM $6::bigint
	ON CONFLICT (guild_id, event_fingerprint) DO NOTHING
	)
	SELECT id FROM k`

	var id int64
	err := s.Pool.QueryRow(ctx, q, k.GuildID, nilIfZero(k.ServerID), k.SessionID, k.Fingerprint,
		nilIfZero(k.KillerPlayerID), nilIfZero(k.VictimPlayerID), k.KillerFactionID, k.VictimFactionID, k.SeasonID, k.WarID,
		k.WeaponRaw, k.WeaponDisplay, k.Distance, k.Headshot, k.Longshot, k.KillStyle, k.EventTime,
		k.KillingSpree, k.KillerStreakAfter, k.StreakEnded, k.EndedStreakCount,
		nilIfEmpty(k.SourceFile), sourceOffsetArg(k.SourceFile, k.SourceOffset), k.SourceLocalTime).Scan(&id)
	if isUniqueViolation(err) {
		return 0, repository.ErrDuplicate
	}
	if err != nil {
		return 0, fmt.Errorf("insert kill: %w", err)
	}
	return id, nil
}

// InsertDeath is DeathRepository.InsertDeath as of 97d68bf.
func (s Store) InsertDeath(ctx context.Context, d repository.DeathRecord) error {
	const q = `
	INSERT INTO deaths (guild_id, server_id, session_id, event_fingerprint, player_id, season_id, death_type, event_time, source_file, source_offset, source_local_time)
	VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`

	_, err := s.Pool.Exec(ctx, q, d.GuildID, nilIfZero(d.ServerID), d.SessionID, d.Fingerprint, d.PlayerID, d.SeasonID, d.DeathType, d.EventTime,
		nilIfEmpty(d.SourceFile), sourceOffsetArg(d.SourceFile, d.SourceOffset), d.SourceLocalTime)
	if isUniqueViolation(err) {
		return repository.ErrDuplicate
	}
	if err != nil {
		return fmt.Errorf("insert death: %w", err)
	}
	return nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func nilIfEmpty(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func sourceOffsetArg(file string, offset int64) any {
	if file == "" {
		return nil
	}
	return offset
}

func nilIfZero(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}
