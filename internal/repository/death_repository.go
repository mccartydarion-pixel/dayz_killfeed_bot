package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yourname/dayz-killfeed/internal/deathstats"
)

// Death type classifications. Only values the real ADM data supports. PVP rows are written with
// the kill (KillRepository.InsertKillReturning); the others by InsertDeath (docs/DEATH_COUNTS.md).
//
// PVP is the only type that is a PvP death; every other type is a PvE death. That rule lives in
// internal/deathstats and nowhere else.
const (
	DeathTypePVP     = deathstats.TypePvP
	DeathTypeSuicide = "SUICIDE"
	DeathTypeUnknown = "UNKNOWN"
)

// DeathRepository persists deaths with durable dedupe.
type DeathRepository struct {
	pool *pgxpool.Pool
}

// NewDeathRepository creates a death repository.
func NewDeathRepository(pool *pgxpool.Pool) *DeathRepository {
	return &DeathRepository{pool: pool}
}

// DeathRecord is one normalized, persisted death.
type DeathRecord struct {
	GuildID     int64
	ServerID    int64
	SessionID   string
	Fingerprint string
	PlayerID    int64
	SeasonID    *int64
	DeathType   string
	EventTime   *time.Time
	// Physical ADM source of the death line (Live Sync phase 2); empty for legacy callers.
	SourceFile      string
	SourceOffset    int64
	SourceLocalTime *time.Time

	// IdentityKey is the event's version-2 identity (deaths.event_key_v2; event_identity.go), or "".
	IdentityKey string
	// Occurrence is the line's clock epoch within its ADM file, when the reader knows it
	// (deaths.occurrence_epoch; event_identity.go step 4). The zero value decides nothing.
	Occurrence EventOccurrence

	// OwedCard, when not empty, is the death card's snapshot: the insert then also writes the
	// death's row in discord_feed_owed_cards, in the same statement (see KillRecord.OwedCard).
	OwedCard []byte
}

// DeathCardContext is the player of a stored death, for its card's read-only lookups. found is
// false when no death of the guild carries the fingerprint.
func (r *DeathRepository) DeathCardContext(ctx context.Context, guildID int64, fingerprint string) (d DeathRecord, found bool, err error) {
	var serverID, playerID *int64
	d = DeathRecord{GuildID: guildID, Fingerprint: fingerprint}
	err = r.pool.QueryRow(ctx, `SELECT server_id, player_id, season_id, death_type, event_time FROM deaths WHERE guild_id=$1 AND event_fingerprint=$2`, guildID, fingerprint).
		Scan(&serverID, &playerID, &d.SeasonID, &d.DeathType, &d.EventTime)
	if errors.Is(err, pgx.ErrNoRows) {
		return DeathRecord{}, false, nil
	}
	if err != nil {
		return DeathRecord{}, false, fmt.Errorf("read death for its card: %w", err)
	}
	if serverID != nil {
		d.ServerID = *serverID
	}
	if playerID != nil {
		d.PlayerID = *playerID
	}
	return d, true, nil
}

// InsertDeath persists a death. Returns ErrDuplicate if the event is already stored
// (see InsertDeathIdentified).
func (r *DeathRepository) InsertDeath(ctx context.Context, d DeathRecord) error {
	_, err := r.InsertDeathIdentified(ctx, d)
	return err
}

// InsertDeathIdentified persists a death and returns the fingerprint its row carries. The rule is
// KillRepository.InsertKillIdentified's (event_identity.go).
func (r *DeathRepository) InsertDeathIdentified(ctx context.Context, d DeathRecord) (string, error) {
	stored, err := insertIdentified(ctx, r.pool, identifiedEvent{table: "deaths", guildID: d.GuildID, serverID: d.ServerID,
		fingerprint: d.Fingerprint, identityKey: d.IdentityKey, sourceFile: d.SourceFile, sourceOff: d.SourceOffset, occurrence: d.Occurrence},
		func(fingerprint string) error { return r.insertDeath(ctx, d, fingerprint) })
	if err != nil && stored == "" && !errors.Is(err, ErrDuplicate) {
		return "", fmt.Errorf("insert death: %w", err)
	}
	return stored, err
}

func (r *DeathRepository) insertDeath(ctx context.Context, d DeathRecord, fingerprint string) error {
	const q = `
	INSERT INTO deaths (guild_id, server_id, session_id, event_fingerprint, player_id, season_id, death_type, event_time, source_file, source_offset, source_local_time, event_key_v2, occurrence_epoch)
	VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`

	// The same insert with the card the death owes (migration 0149), in one statement.
	const withOwed = `
	WITH d AS (` + q + `
	RETURNING 1
	)
	INSERT INTO discord_feed_owed_cards (guild_id, server_id, event_kind, event_ref, card)
	SELECT $1, COALESCE($2::bigint, 0), '` + OwedCardDeath + `', $4, $14::jsonb FROM d
	ON CONFLICT (guild_id, event_kind, event_ref) DO NOTHING`
	args := []any{d.GuildID, nilIfZero(d.ServerID), d.SessionID, fingerprint, d.PlayerID, d.SeasonID, d.DeathType, d.EventTime,
		nilIfEmpty(d.SourceFile), sourceOffsetArg(d.SourceFile, d.SourceOffset), d.SourceLocalTime, nilIfEmpty(d.IdentityKey), d.Occurrence.epochArg()}
	statement := q
	if len(d.OwedCard) > 0 {
		statement = withOwed
		args = append(args, string(d.OwedCard))
	}
	_, err := r.pool.Exec(ctx, statement, args...)
	if isUniqueViolation(err) {
		return ErrDuplicate
	}
	if err != nil {
		return fmt.Errorf("insert death: %w", err)
	}
	return nil
}
