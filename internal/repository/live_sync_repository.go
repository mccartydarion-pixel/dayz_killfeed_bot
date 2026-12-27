package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/livesync"
)

// LiveSyncRepository backs Champion Live Sync phase 2 (docs/CHAMPION_LIVE_SYNC.md): durable
// per-source checkpoints and the records read from RPT, script, crash and restart logs. It
// implements livesync.Store.
type LiveSyncRepository struct {
	pool *pgxpool.Pool

	// What the retention sweep has already proved empty (see PruneRecords).
	pruneMu      sync.Mutex
	noiseCleared time.Time // no noise record is older than this
	noiseProved  time.Time // when that was established
	now          func() time.Time
}

func NewLiveSyncRepository(pool *pgxpool.Pool) *LiveSyncRepository {
	return &LiveSyncRepository{pool: pool, now: time.Now}
}

// LoadSources returns every stored source of one server.
func (r *LiveSyncRepository) LoadSources(ctx context.Context, guildID, serverID int64) ([]livesync.SourceState, error) {
	rows, err := r.pool.Query(ctx, `
SELECT family, source_file, remote_path, file_local_start, checkpoint_offset, backfill_until, read_size, active,
       attached_at, last_read_at, last_growth_at, records
FROM live_sync_sources WHERE guild_id=$1 AND server_id=$2 ORDER BY family, source_file`, guildID, serverID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []livesync.SourceState
	for rows.Next() {
		var s livesync.SourceState
		if err := rows.Scan(&s.Family, &s.SourceFile, &s.RemotePath, &s.FileLocalStart, &s.Checkpoint, &s.BackfillUntil, &s.ReadSize,
			&s.Active, &s.AttachedAt, &s.LastReadAt, &s.LastGrowthAt, &s.Records); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// liveSyncInsertChunk is how many records one INSERT statement carries.
const liveSyncInsertChunk = 500

// The rows of one chunk arrive as one array per column. ORDER BY ord keeps ids in line order.
const liveSyncInsertSQL = `
INSERT INTO live_sync_records(server_id, guild_id, event_id, family, source_file, source_offset, category, status, delivery, boot_id,
    source_local_time, source_utc, visible_after, detected_at, payload, evidence, parser)
SELECT $1, $2, r.event_id, r.family, r.source_file, r.source_offset, r.category, r.status, r.delivery, r.boot_id,
    r.source_local_time, r.source_utc, r.visible_after, r.detected_at, r.payload::jsonb, r.evidence, r.parser
FROM unnest($3::text[], $4::text[], $5::text[], $6::bigint[], $7::text[], $8::text[], $9::text[], $10::text[],
    $11::timestamp[], $12::timestamptz[], $13::timestamptz[], $14::timestamptz[], $15::text[], $16::text[], $17::text[])
    WITH ORDINALITY AS r(event_id, family, source_file, source_offset, category, status, delivery, boot_id,
    source_local_time, source_utc, visible_after, detected_at, payload, evidence, parser, ord)
ORDER BY r.ord
ON CONFLICT (server_id, event_id) DO NOTHING`

// storableText makes a log line's text acceptable to PostgreSQL: text and jsonb hold neither a NUL
// nor an invalid UTF-8 sequence, and one such byte would fail the whole commit on every retry, so its
// source would never advance again. Each becomes U+FFFD.
func storableText(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "\uFFFD")
}

func storablePayload(p map[string]string) (string, error) {
	if len(p) == 0 {
		return "{}", nil
	}
	clean := make(map[string]string, len(p))
	for k, v := range p {
		clean[storableText(k)] = storableText(v)
	}
	b, err := json.Marshal(clean)
	return string(b), err
}

// liveSyncInsertBatch encodes recs as one INSERT per chunk.
func liveSyncInsertBatch(guildID, serverID int64, recs []livesync.StoredRecord) (*pgx.Batch, error) {
	batch := &pgx.Batch{}
	for len(recs) > 0 {
		chunk := recs[:min(len(recs), liveSyncInsertChunk)]
		recs = recs[len(chunk):]
		n := len(chunk)
		eventIDs, families, files := make([]string, n), make([]string, n), make([]string, n)
		offsets := make([]int64, n)
		categories, statuses, deliveries, boots := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
		locals, utcs, visible := make([]*time.Time, n), make([]*time.Time, n), make([]*time.Time, n)
		detected := make([]time.Time, n)
		payloads, evidence, parsers := make([]string, n), make([]string, n), make([]string, n)
		for i, rec := range chunk {
			payload, err := storablePayload(rec.Payload)
			if err != nil {
				return nil, fmt.Errorf("encode payload: %w", err)
			}
			eventIDs[i], families[i], files[i], offsets[i] = rec.EventID, rec.Family, rec.SourceID, rec.Offset
			categories[i], statuses[i], deliveries[i], boots[i] = rec.Category, rec.Status, rec.Delivery, rec.BootID
			locals[i], utcs[i], visible[i], detected[i] = rec.SourceLocalTime, rec.SourceUTC, rec.VisibleAfter, rec.ObservedAt
			payloads[i], evidence[i], parsers[i] = payload, storableText(rec.Evidence), rec.Parser
		}
		batch.Queue(liveSyncInsertSQL, serverID, guildID, eventIDs, families, files, offsets, categories, statuses, deliveries, boots,
			locals, utcs, visible, detected, payloads, evidence, parsers)
	}
	return batch, nil
}

// CommitSource inserts the records (replays are no-ops by event id) and writes the source's
// checkpoint in ONE transaction, so the checkpoint never passes a record that is not durable. The
// stored record count grows by what was actually inserted. With src.Prior set it writes nothing and
// returns livesync.ErrCheckpointMoved when the durable checkpoint is not src.Prior.
//
// The records are encoded before a connection is taken, and one statement carries up to
// liveSyncInsertChunk of them: a new boot's RPT is about 3,400 lines in its first read, and one
// statement per line spent most of its time on starting and ending statements.
func (r *LiveSyncRepository) CommitSource(ctx context.Context, guildID, serverID int64, src livesync.SourceState, recs []livesync.StoredRecord) (int, error) {
	batch, err := liveSyncInsertBatch(guildID, serverID, recs)
	if err != nil {
		return 0, err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	inserted := 0
	if batch.Len() > 0 {
		br := tx.SendBatch(ctx, batch)
		for i := 0; i < batch.Len(); i++ {
			tag, err := br.Exec()
			if err != nil {
				_ = br.Close()
				return 0, fmt.Errorf("insert live sync records: %w", err)
			}
			inserted += int(tag.RowsAffected())
		}
		if err := br.Close(); err != nil {
			return 0, err
		}
	}
	tag, err := tx.Exec(ctx, `
INSERT INTO live_sync_sources(server_id, guild_id, family, source_file, remote_path, file_local_start, checkpoint_offset, backfill_until,
    read_size, active, attached_at, last_read_at, last_growth_at, records, updated_at)
VALUES($1,$2,$3,$4,$5,$6::timestamp,$7,$8,$9,$10,$11,$12,$13,$14,NOW())
ON CONFLICT (server_id, family, source_file) DO UPDATE SET
    guild_id=EXCLUDED.guild_id, remote_path=EXCLUDED.remote_path, checkpoint_offset=EXCLUDED.checkpoint_offset,
    backfill_until=EXCLUDED.backfill_until, read_size=EXCLUDED.read_size, active=EXCLUDED.active,
    last_read_at=EXCLUDED.last_read_at, last_growth_at=EXCLUDED.last_growth_at,
    records=live_sync_sources.records+$15, updated_at=NOW()
WHERE $16::bigint IS NULL OR live_sync_sources.checkpoint_offset=$16`,
		serverID, guildID, src.Family, src.SourceFile, src.RemotePath, src.FileLocalStart, src.Checkpoint, src.BackfillUntil,
		src.ReadSize, src.Active, attachedAt(src.AttachedAt), src.LastReadAt, src.LastGrowthAt, int64(inserted), int64(inserted), src.Prior)
	if err != nil {
		return 0, fmt.Errorf("write live sync checkpoint: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return 0, livesync.ErrCheckpointMoved
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return inserted, nil
}

func attachedAt(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now()
	}
	return t
}

// SetServerUTCOffset records the server's UTC offset as stated by restart.log.
func (r *LiveSyncRepository) SetServerUTCOffset(ctx context.Context, guildID, serverID int64, minutes int, learnedFrom string) error {
	_, err := r.pool.Exec(ctx, `
INSERT INTO live_sync_server_clock(server_id, guild_id, utc_offset_minutes, learned_from, learned_at) VALUES($1,$2,$3,$4,NOW())
ON CONFLICT (server_id) DO UPDATE SET guild_id=EXCLUDED.guild_id, utc_offset_minutes=EXCLUDED.utc_offset_minutes,
    learned_from=EXCLUDED.learned_from, learned_at=NOW()`, serverID, guildID, minutes, learnedFrom)
	return err
}

// LiveSyncRecord is one stored record, for diagnostics and tests.
type LiveSyncRecord struct {
	ID              int64
	EventID         string
	Family          string
	SourceFile      string
	SourceOffset    int64
	Category        string
	Status          string
	Delivery        string
	BootID          string
	SourceLocalTime *time.Time
	SourceUTC       *time.Time
	VisibleAfter    *time.Time
	DetectedAt      time.Time
	PersistedAt     time.Time
	Payload         map[string]string
	Evidence        string
}

// RecentRecords returns a server's newest records, optionally for one family.
func (r *LiveSyncRepository) RecentRecords(ctx context.Context, guildID, serverID int64, family string, limit int) ([]LiveSyncRecord, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := r.pool.Query(ctx, `
SELECT id, event_id, family, source_file, source_offset, category, status, delivery, boot_id, source_local_time, source_utc,
       visible_after, detected_at, persisted_at, payload, evidence
FROM live_sync_records WHERE guild_id=$1 AND server_id=$2 AND ($3='' OR family=$3)
ORDER BY id DESC LIMIT $4`, guildID, serverID, family, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LiveSyncRecord
	for rows.Next() {
		var rec LiveSyncRecord
		var payload []byte
		if err := rows.Scan(&rec.ID, &rec.EventID, &rec.Family, &rec.SourceFile, &rec.SourceOffset, &rec.Category, &rec.Status, &rec.Delivery,
			&rec.BootID, &rec.SourceLocalTime, &rec.SourceUTC, &rec.VisibleAfter, &rec.DetectedAt, &rec.PersistedAt, &payload, &rec.Evidence); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(payload, &rec.Payload)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// LiveSyncFamilyStats aggregates one family's stored records.
type LiveSyncFamilyStats struct {
	Family   string
	Records  int64
	Live     int64
	Backfill int64
	Unknown  int64
	// Latency over LIVE records with a known source UTC time, and persistence latency over all.
	EventToDetectP50Sec   *float64
	EventToDetectP95Sec   *float64
	EventSamples          int64
	DetectToPersistP50Ms  *float64
	DetectToPersistP95Ms  *float64
	VisibleWindowP50Sec   *float64
	VisibleWindowSamples  int64
	LastDetectedAt        *time.Time
	LastSourceLocalRecord *time.Time
}

const liveSyncFamilyStatsColumns = `family, COUNT(*),
       COUNT(*) FILTER (WHERE delivery='LIVE'), COUNT(*) FILTER (WHERE delivery='BACKFILL'), COUNT(*) FILTER (WHERE status='UNKNOWN'),
       percentile_cont(0.5) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM detected_at - source_utc)) FILTER (WHERE delivery='LIVE' AND source_utc IS NOT NULL),
       percentile_cont(0.95) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM detected_at - source_utc)) FILTER (WHERE delivery='LIVE' AND source_utc IS NOT NULL),
       COUNT(*) FILTER (WHERE delivery='LIVE' AND source_utc IS NOT NULL),
       percentile_cont(0.5) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM persisted_at - detected_at) * 1000),
       percentile_cont(0.95) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM persisted_at - detected_at) * 1000),
       percentile_cont(0.5) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM detected_at - visible_after)) FILTER (WHERE visible_after IS NOT NULL),
       COUNT(*) FILTER (WHERE visible_after IS NOT NULL),
       MAX(detected_at), MAX(source_local_time)`

func (s *LiveSyncFamilyStats) scanTargets() []any {
	return []any{&s.Family, &s.Records, &s.Live, &s.Backfill, &s.Unknown, &s.EventToDetectP50Sec, &s.EventToDetectP95Sec, &s.EventSamples,
		&s.DetectToPersistP50Ms, &s.DetectToPersistP95Ms, &s.VisibleWindowP50Sec, &s.VisibleWindowSamples, &s.LastDetectedAt, &s.LastSourceLocalRecord}
}

// FamilyStats aggregates stored records per family since a point in time (diagnostics).
func (r *LiveSyncRepository) FamilyStats(ctx context.Context, guildID, serverID int64, since time.Time) ([]LiveSyncFamilyStats, error) {
	rows, err := r.pool.Query(ctx, `
SELECT `+liveSyncFamilyStatsColumns+`
FROM live_sync_records WHERE guild_id=$1 AND server_id=$2 AND detected_at >= $3
GROUP BY family ORDER BY family`, guildID, serverID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LiveSyncFamilyStats
	for rows.Next() {
		var s LiveSyncFamilyStats
		if err := rows.Scan(s.scanTargets()...); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// LiveSyncServerScope names one server together with the guild it belongs to. A record is only
// ever read for a server under its own guild.
type LiveSyncServerScope struct{ GuildID, ServerID int64 }

// FamilyStatsForServers is FamilyStats for several servers in one statement: the same figures per
// family, keyed by server. The all-servers diagnostics view asked once per server, and each of
// those statements read the time window of every server; this reads the window once.
//
// Every pair is matched on guild and server together, exactly as FamilyStats does, so a server
// listed under a guild it does not belong to returns nothing. A server with no record in the
// window has no entry.
func (r *LiveSyncRepository) FamilyStatsForServers(ctx context.Context, scopes []LiveSyncServerScope, since time.Time) (map[int64][]LiveSyncFamilyStats, error) {
	out := map[int64][]LiveSyncFamilyStats{}
	if len(scopes) == 0 {
		return out, nil
	}
	guilds, servers := make([]int64, len(scopes)), make([]int64, len(scopes))
	for i, sc := range scopes {
		guilds[i], servers[i] = sc.GuildID, sc.ServerID
	}
	rows, err := r.pool.Query(ctx, `
SELECT r.server_id, `+liveSyncFamilyStatsColumns+`
FROM live_sync_records r
JOIN (SELECT DISTINCT guild_id, server_id FROM unnest($1::bigint[], $2::bigint[]) AS u(guild_id, server_id)) s
  ON s.guild_id = r.guild_id AND s.server_id = r.server_id
WHERE r.detected_at >= $3
GROUP BY r.server_id, family ORDER BY r.server_id, family`, guilds, servers, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var serverID int64
		var s LiveSyncFamilyStats
		if err := rows.Scan(append([]any{&serverID}, s.scanTargets()...)...); err != nil {
			return nil, err
		}
		out[serverID] = append(out[serverID], s)
	}
	return out, rows.Err()
}

// ADMLatencyStats measures the ADM path from stored location rows that carry a source time:
// DayZ time (source_local_time converted with the restart.log offset) -> Champion detection
// (observed_at, the ingestion time) -> persistence (created_at).
type ADMLatencyStats struct {
	Samples              int64
	EventToDetectP50Sec  *float64
	EventToDetectP95Sec  *float64
	EventToDetectMaxSec  *float64
	DetectToPersistP50Ms *float64
	DetectToPersistP95Ms *float64
}

func (r *LiveSyncRepository) ADMLatency(ctx context.Context, guildID, serverID int64, since time.Time) (ADMLatencyStats, error) {
	var s ADMLatencyStats
	err := r.pool.QueryRow(ctx, `
WITH c AS (SELECT utc_offset_minutes FROM live_sync_server_clock WHERE server_id=$2),
     l AS (SELECT e.observed_at, e.created_at,
                  (e.source_local_time - make_interval(mins => c.utc_offset_minutes)) AT TIME ZONE 'UTC' AS src
           FROM player_location_events e CROSS JOIN c
           WHERE e.guild_id=$1 AND e.server_id=$2 AND e.observed_at >= $3 AND e.source_local_time IS NOT NULL)
SELECT COUNT(*),
       percentile_cont(0.5) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM observed_at - src)),
       percentile_cont(0.95) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM observed_at - src)),
       MAX(EXTRACT(EPOCH FROM observed_at - src))::float8,
       percentile_cont(0.5) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM created_at - observed_at) * 1000),
       percentile_cont(0.95) WITHIN GROUP (ORDER BY EXTRACT(EPOCH FROM created_at - observed_at) * 1000)
FROM l`, guildID, serverID, since).Scan(&s.Samples, &s.EventToDetectP50Sec, &s.EventToDetectP95Sec, &s.EventToDetectMaxSec,
		&s.DetectToPersistP50Ms, &s.DetectToPersistP95Ms)
	return s, err
}

// LiveSyncNoiseCategories are high-volume, low-value categories (engine start-up chatter, model
// warnings, unparsed lines) kept for a short window; every other record is kept longer.
var LiveSyncNoiseCategories = []string{
	livesync.CategoryUnknown, livesync.CategoryModelWarning, livesync.CategoryEngineStartup, livesync.CategoryLocalization,
	livesync.CategoryMissingModel, livesync.CategoryQuery, livesync.CategoryConfigWarning, livesync.CategoryLogHeader,
	livesync.CategoryScriptModule, livesync.CategorySpawnerConfig, livesync.CategoryCentralEconomy,
}

const (
	// pruneClearedMargin is how far behind the proven-empty point the next sweep starts again. A
	// record's detected_at is the moment its bytes were read, and it is committed seconds later,
	// so an hour covers a record that was read before a sweep and committed after it.
	pruneClearedMargin = time.Hour
	// pruneClearedMaxAge bounds how long the proven-empty point is trusted. After it, one sweep
	// reads the whole noise window again, so a record that did arrive behind the point is removed
	// at most this much later than its retention says.
	pruneClearedMaxAge = 6 * time.Hour
)

// PruneRecords deletes at most batch records older than their category's retention: noise
// categories before noiseBefore, everything else before allBefore. Returns the rows deleted.
//
// It is two index range reads on detected_at, never a scan of the table (the ids are collected
// first and the rows then deleted by primary key, so the plan cannot turn into a join that scans
// the table to find them):
//
//  1. every record before allBefore;
//  2. noise records in [from, noiseBefore), where from is allBefore - or, once a call has found
//     nothing left to delete, the point up to which noise is known to be gone (less a margin).
//     That point is one timestamp kept in memory. It is only ever used to skip rows already
//     proved absent, it expires after pruneClearedMaxAge, and a new process starts without it.
//
// Before this, one statement carried both rules joined by OR, which no index can serve: every
// batch - and the last, empty batch of every sweep - read the whole table.
func (r *LiveSyncRepository) PruneRecords(ctx context.Context, noiseBefore, allBefore time.Time, batch int) (int64, error) {
	if batch <= 0 {
		return 0, nil
	}
	tag, err := r.pool.Exec(ctx, `
DELETE FROM live_sync_records WHERE id = ANY(ARRAY(
    SELECT id FROM live_sync_records WHERE detected_at < $1 ORDER BY detected_at LIMIT $2))`, allBefore, batch)
	if err != nil {
		return 0, err
	}
	deleted := tag.RowsAffected()
	if !noiseBefore.After(allBefore) {
		return deleted, nil // the general rule already covers everything the noise rule would
	}
	if deleted >= int64(batch) {
		return deleted, nil // the batch is spent; the caller asks again
	}
	from := r.noiseScanFrom(allBefore)
	tag, err = r.pool.Exec(ctx, `
DELETE FROM live_sync_records WHERE id = ANY(ARRAY(
    SELECT id FROM live_sync_records
    WHERE detected_at >= $2 AND detected_at < $3 AND category = ANY($1)
    ORDER BY detected_at LIMIT $4))`, LiveSyncNoiseCategories, from, noiseBefore, int64(batch)-deleted)
	if err != nil {
		return deleted, err
	}
	deleted += tag.RowsAffected()
	if deleted == 0 {
		r.noteNoiseCleared(noiseBefore.Add(-pruneClearedMargin))
	}
	return deleted, nil
}

// noiseScanFrom is where the noise rule starts reading: the proven-empty point when there is a
// fresh one after allBefore, else allBefore.
func (r *LiveSyncRepository) noiseScanFrom(allBefore time.Time) time.Time {
	r.pruneMu.Lock()
	defer r.pruneMu.Unlock()
	if r.noiseCleared.IsZero() || r.clock().Sub(r.noiseProved) > pruneClearedMaxAge || !r.noiseCleared.After(allBefore) {
		r.noiseCleared, r.noiseProved = time.Time{}, time.Time{}
		return allBefore
	}
	return r.noiseCleared
}

// noteNoiseCleared records that no noise record is older than through. It never moves the point
// back, and it does not renew the age of an existing point: the full window is read again
// pruneClearedMaxAge after the point was first established.
func (r *LiveSyncRepository) noteNoiseCleared(through time.Time) {
	r.pruneMu.Lock()
	defer r.pruneMu.Unlock()
	if r.noiseCleared.IsZero() {
		r.noiseCleared, r.noiseProved = through, r.clock()
		return
	}
	if through.After(r.noiseCleared) {
		r.noiseCleared = through
	}
}

func (r *LiveSyncRepository) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// CommandLineHeaderRecords counts stored RPT header records that still carry command-line evidence
// (diagnostics: must be 0 once migration 0052 has run and parser cls-1.2 is live).
func (r *LiveSyncRepository) CommandLineHeaderRecords(ctx context.Context, guildID, serverID int64) (int64, error) {
	var n int64
	err := r.pool.QueryRow(ctx, `
SELECT COUNT(*) FROM live_sync_records
WHERE guild_id=$1 AND server_id=$2 AND family='RPT' AND category='LOG_HEADER'
  AND (evidence LIKE '%-port=%' OR evidence LIKE '%-config=%' OR evidence LIKE '%-profiles=%' OR evidence LIKE '%.exe%')`, guildID, serverID).Scan(&n)
	return n, err
}
