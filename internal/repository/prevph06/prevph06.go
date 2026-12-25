// Package prevph06 is the kill and death insert of the binary BEFORE the PH06 occurrence
// migration (0148_ph06_event_occurrence), frozen: the statements, their arguments and their
// duplicate rule exactly as commit 9a66f4b ran them (event identity key version 2, migration
// 0147). Nothing in the bot uses it. It exists so tests can let "the previous binary" write to,
// and read lines against, the schema after the migration: an old process that is still running
// during a deploy, and a rollback of the code without undoing the migration.
//
// Do not update these statements when the live ones change: they are a record, not a copy to
// keep in step. (Package prev0147 is the same record for the binary before 0147.)
package prevph06

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Store is the previous binary's persistence store. It ignores KillRecord.Occurrence and
// DeathRecord.Occurrence, which did not exist.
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

func (s Store) InsertKillReturning(ctx context.Context, k repository.KillRecord) (int64, error) {
	id, _, err := s.InsertKillIdentified(ctx, k)
	return id, err
}

// InsertKillIdentified is KillRepository.InsertKillIdentified as of 9a66f4b.
func (s Store) InsertKillIdentified(ctx context.Context, k repository.KillRecord) (int64, string, error) {
	id, err := s.insertKill(ctx, k, k.Fingerprint)
	if !errors.Is(err, repository.ErrDuplicate) || k.IdentityKey == "" {
		return id, k.Fingerprint, err
	}
	distinct, err := s.storedEventIsAnother(ctx, "kills", k.GuildID, k.Fingerprint, k.IdentityKey, k.ServerID, k.SourceFile)
	if err != nil {
		return 0, "", fmt.Errorf("insert kill: %w", err)
	}
	if !distinct {
		return 0, "", repository.ErrDuplicate
	}
	stored := repository.IdentityFingerprint(k.IdentityKey)
	id, err = s.insertKill(ctx, k, stored)
	return id, stored, err
}

func (s Store) insertKill(ctx context.Context, k repository.KillRecord, fingerprint string) (int64, error) {
	const q = `
	WITH k AS (
	INSERT INTO kills (guild_id, server_id, session_id, event_fingerprint, killer_player_id, victim_player_id,
	killer_hub_faction_id, victim_hub_faction_id, season_id, war_id, weapon_raw, weapon_display, distance, headshot, longshot, kill_style, event_time,
	killing_spree, killer_streak_after, streak_ended, ended_streak_count, source_file, source_offset, source_local_time, event_key_v2)
	VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25)
	RETURNING id
	), victim_death AS (
	INSERT INTO deaths (guild_id, server_id, session_id, event_fingerprint, player_id, season_id, death_type, event_time,
	source_file, source_offset, source_local_time, event_key_v2)
	SELECT $1, $2, $3, 'pvp:' || $4, $6, $9, 'PVP', $17, $22, $23, $24, $25
	FROM k WHERE $6::bigint IS NOT NULL AND $5::bigint IS DISTINCT FROM $6::bigint
	ON CONFLICT (guild_id, event_fingerprint) DO NOTHING
	)
	SELECT id FROM k`

	var id int64
	err := s.Pool.QueryRow(ctx, q, k.GuildID, nilIfZero(k.ServerID), k.SessionID, fingerprint,
		nilIfZero(k.KillerPlayerID), nilIfZero(k.VictimPlayerID), k.KillerFactionID, k.VictimFactionID, k.SeasonID, k.WarID,
		k.WeaponRaw, k.WeaponDisplay, k.Distance, k.Headshot, k.Longshot, k.KillStyle, k.EventTime,
		k.KillingSpree, k.KillerStreakAfter, k.StreakEnded, k.EndedStreakCount,
		nilIfEmpty(k.SourceFile), sourceOffsetArg(k.SourceFile, k.SourceOffset), k.SourceLocalTime, nilIfEmpty(k.IdentityKey)).Scan(&id)
	if isUniqueViolation(err) {
		return 0, repository.ErrDuplicate
	}
	if err != nil {
		return 0, fmt.Errorf("insert kill: %w", err)
	}
	return id, nil
}

func (s Store) InsertDeath(ctx context.Context, d repository.DeathRecord) error {
	_, err := s.InsertDeathIdentified(ctx, d)
	return err
}

// InsertDeathIdentified is DeathRepository.InsertDeathIdentified as of 9a66f4b.
func (s Store) InsertDeathIdentified(ctx context.Context, d repository.DeathRecord) (string, error) {
	err := s.insertDeath(ctx, d, d.Fingerprint)
	if !errors.Is(err, repository.ErrDuplicate) || d.IdentityKey == "" {
		return d.Fingerprint, err
	}
	distinct, err := s.storedEventIsAnother(ctx, "deaths", d.GuildID, d.Fingerprint, d.IdentityKey, d.ServerID, d.SourceFile)
	if err != nil {
		return "", fmt.Errorf("insert death: %w", err)
	}
	if !distinct {
		return "", repository.ErrDuplicate
	}
	stored := repository.IdentityFingerprint(d.IdentityKey)
	return stored, s.insertDeath(ctx, d, stored)
}

func (s Store) insertDeath(ctx context.Context, d repository.DeathRecord, fingerprint string) error {
	const q = `
	INSERT INTO deaths (guild_id, server_id, session_id, event_fingerprint, player_id, season_id, death_type, event_time, source_file, source_offset, source_local_time, event_key_v2)
	VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`

	_, err := s.Pool.Exec(ctx, q, d.GuildID, nilIfZero(d.ServerID), d.SessionID, fingerprint, d.PlayerID, d.SeasonID, d.DeathType, d.EventTime,
		nilIfEmpty(d.SourceFile), sourceOffsetArg(d.SourceFile, d.SourceOffset), d.SourceLocalTime, nilIfEmpty(d.IdentityKey))
	if isUniqueViolation(err) {
		return repository.ErrDuplicate
	}
	if err != nil {
		return fmt.Errorf("insert death: %w", err)
	}
	return nil
}

// storedEventIsAnother is repository.storedEventIsAnother as of 9a66f4b.
func (s Store) storedEventIsAnother(ctx context.Context, table string, guildID int64, fingerprint, identityKey string, serverID int64, sourceFile string) (bool, error) {
	var storedServer *int64
	var storedFile, storedKey *string
	err := s.Pool.QueryRow(ctx, `SELECT server_id, source_file, event_key_v2 FROM `+table+` WHERE guild_id=$1 AND event_fingerprint=$2`,
		guildID, fingerprint).Scan(&storedServer, &storedFile, &storedKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, errors.New("the row holding the event fingerprint is gone")
	}
	if err != nil {
		return false, fmt.Errorf("read the row holding the event fingerprint: %w", err)
	}
	if storedKey != nil && *storedKey != "" {
		return *storedKey != identityKey, nil
	}
	if storedServer != nil && serverID > 0 && *storedServer != serverID {
		return true, nil
	}
	if storedFile != nil && *storedFile != "" && sourceFile != "" && repository.ADMBoot(*storedFile) != repository.ADMBoot(sourceFile) {
		return true, nil
	}
	return false, nil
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
