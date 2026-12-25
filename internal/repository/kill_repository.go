package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// KillRepository persists authoritative PvP kills with durable dedupe.
type KillRepository struct {
	pool *pgxpool.Pool
}

// NewKillRepository creates a kill repository.
func NewKillRepository(pool *pgxpool.Pool) *KillRepository {
	return &KillRepository{pool: pool}
}

// KillRecord is one normalized, persisted PvP kill. No coordinates, raw ADM
// lines, tokens, or credentials are stored.
type KillRecord struct {
	GuildID         int64
	ServerID        int64
	SessionID       string
	Fingerprint     string
	KillerPlayerID  int64
	VictimPlayerID  int64
	KillerFactionID *int64 // Faction Hub faction at kill time (kills.killer_hub_faction_id)
	VictimFactionID *int64 // Faction Hub faction at kill time (kills.victim_hub_faction_id)
	SeasonID        *int64
	WarID           *int64
	WeaponRaw       string
	WeaponDisplay   string
	Distance        *float64
	Headshot        bool
	Longshot        bool
	KillStyle       string
	EventTime       *time.Time
	// Physical ADM source of the kill line (Live Sync phase 2); empty for legacy callers.
	SourceFile      string
	SourceOffset    int64
	SourceLocalTime *time.Time

	// IdentityKey is the event's version-2 identity (kills.event_key_v2; event_identity.go), or
	// "" when the caller cannot name the server and ADM boot: then the fingerprint alone decides.
	IdentityKey string
	// Occurrence is the line's clock epoch within its ADM file, when the reader knows it
	// (kills.occurrence_epoch; event_identity.go step 4). The zero value decides nothing.
	Occurrence EventOccurrence

	// Streak event context, classified once at kill-persistence time from the
	// killer/victim streak snapshots taken immediately before combat stats are
	// mutated (see internal/killfeed/persistence.go). Never recomputed later
	// from current player_combat_stats - that would misreport historical kills
	// once a streak has since reset. KillerStreakAfter/EndedStreakCount are
	// nullable because they are only meaningful when the corresponding player
	// ID resolved.
	KillingSpree      bool
	KillerStreakAfter *int
	StreakEnded       bool
	EndedStreakCount  *int
}

// InsertKill persists a kill. Returns ErrDuplicate if the event is already stored — the durable
// dedupe that prevents reposts after restart (see InsertKillIdentified).
func (r *KillRepository) InsertKill(ctx context.Context, k KillRecord) error {
	_, err := r.InsertKillReturning(ctx, k)
	return err
}

// InsertKillReturning is InsertKillIdentified without the stored fingerprint.
func (r *KillRepository) InsertKillReturning(ctx context.Context, k KillRecord) (int64, error) {
	id, _, err := r.InsertKillIdentified(ctx, k)
	return id, err
}

// InsertKillIdentified persists a kill and returns its id and the fingerprint its row carries.
// ErrDuplicate means the event is already stored (event_identity.go has the rule): the row that
// holds the fingerprint is this event, or cannot be shown to be another one. A kill with the
// same details on another server or in another ADM boot is stored under IdentityFingerprint.
func (r *KillRepository) InsertKillIdentified(ctx context.Context, k KillRecord) (int64, string, error) {
	var id int64
	stored, err := insertIdentified(ctx, r.pool, identifiedEvent{table: "kills", guildID: k.GuildID, serverID: k.ServerID,
		fingerprint: k.Fingerprint, identityKey: k.IdentityKey, sourceFile: k.SourceFile, sourceOff: k.SourceOffset, occurrence: k.Occurrence},
		func(fingerprint string) error {
			var insertErr error
			id, insertErr = r.insertKill(ctx, k, fingerprint)
			return insertErr
		})
	if errors.Is(err, ErrDuplicate) {
		return 0, "", ErrDuplicate
	}
	if err != nil {
		if stored == "" {
			return 0, "", fmt.Errorf("insert kill: %w", err)
		}
		return 0, stored, err
	}
	return id, stored, nil
}

// PvPDeathFingerprintPrefix marks the deaths row written for the victim of a kill: its fingerprint
// is this prefix plus the kill's own fingerprint, so one kill can only ever produce one death row.
const PvPDeathFingerprintPrefix = "pvp:"

// insertKill persists a kill under fingerprint and, in the same statement, the victim's death.
//
// DayZ logs a death exactly once (PluginAdminLog.PlayerKilled): "killed by Player ..." when
// another player did it, "died. Stats> ..." when nothing else did. Only the second kind reaches
// the persistence worker as a death, so the kill row is the only record that a PvP victim died.
// The PVP deaths row written here is what makes every `COUNT(*) FROM deaths` figure - K/D, faction
// stats, the player API - include PvP deaths. A self-kill is not a PvP death and writes none. The
// row is not published: death-feed publishing stays with the persistence worker's death path.
func (r *KillRepository) insertKill(ctx context.Context, k KillRecord, fingerprint string) (int64, error) {
	const q = `
	WITH k AS (
	INSERT INTO kills (guild_id, server_id, session_id, event_fingerprint, killer_player_id, victim_player_id,
	killer_hub_faction_id, victim_hub_faction_id, season_id, war_id, weapon_raw, weapon_display, distance, headshot, longshot, kill_style, event_time,
	killing_spree, killer_streak_after, streak_ended, ended_streak_count, source_file, source_offset, source_local_time, event_key_v2, occurrence_epoch)
	VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26)
	RETURNING id
	), victim_death AS (
	INSERT INTO deaths (guild_id, server_id, session_id, event_fingerprint, player_id, season_id, death_type, event_time,
	source_file, source_offset, source_local_time, event_key_v2, occurrence_epoch)
	SELECT $1, $2, $3, '` + PvPDeathFingerprintPrefix + `' || $4, $6, $9, '` + DeathTypePVP + `', $17, $22, $23, $24, $25, $26::integer
	FROM k WHERE $6::bigint IS NOT NULL AND $5::bigint IS DISTINCT FROM $6::bigint
	ON CONFLICT (guild_id, event_fingerprint) DO NOTHING
	)
	SELECT id FROM k`

	var id int64
	err := r.pool.QueryRow(ctx, q, k.GuildID, nilIfZero(k.ServerID), k.SessionID, fingerprint,
		nilIfZero(k.KillerPlayerID), nilIfZero(k.VictimPlayerID), k.KillerFactionID, k.VictimFactionID, k.SeasonID, k.WarID,
		k.WeaponRaw, k.WeaponDisplay, k.Distance, k.Headshot, k.Longshot, k.KillStyle, k.EventTime,
		k.KillingSpree, k.KillerStreakAfter, k.StreakEnded, k.EndedStreakCount,
		nilIfEmpty(k.SourceFile), sourceOffsetArg(k.SourceFile, k.SourceOffset), k.SourceLocalTime, nilIfEmpty(k.IdentityKey), k.Occurrence.epochArg()).Scan(&id)
	if isUniqueViolation(err) {
		return 0, ErrDuplicate
	}
	if err != nil {
		return 0, fmt.Errorf("insert kill: %w", err)
	}
	return id, nil
}

// nilIfEmpty stores "" as NULL.
func nilIfEmpty(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// sourceOffsetArg is the offset when a source file is set, NULL otherwise (the pair is all or nothing).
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
