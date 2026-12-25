package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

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

	_, err := r.pool.Exec(ctx, q, d.GuildID, nilIfZero(d.ServerID), d.SessionID, fingerprint, d.PlayerID, d.SeasonID, d.DeathType, d.EventTime,
		nilIfEmpty(d.SourceFile), sourceOffsetArg(d.SourceFile, d.SourceOffset), d.SourceLocalTime, nilIfEmpty(d.IdentityKey), d.Occurrence.epochArg())
	if isUniqueViolation(err) {
		return ErrDuplicate
	}
	if err != nil {
		return fmt.Errorf("insert death: %w", err)
	}
	return nil
}
