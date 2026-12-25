//go:build integration

package database

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

const ph06Migration = "0148_ph06_event_occurrence"

// ph06SchemaBefore builds an isolated schema with every migration before the occurrence
// migration applied and recorded, and rows in kills, deaths and adm_checkpoints written by the
// statements of the binary before it (repository at 9a66f4b), word for word.
func ph06SchemaBefore(t *testing.T, ctx context.Context, label string) (db *DB, oldInsert func(n int) error) {
	t.Helper()
	db = isolatedDB(t, ctx, fmt.Sprintf("mig_ph06_%s_%d", label, time.Now().UnixNano()))
	cut := indexOfMigration(ph06Migration)
	if cut < 0 {
		t.Fatalf("%s is not registered", ph06Migration)
	}
	if _, err := db.Pool.Exec(ctx, `CREATE TABLE schema_migrations (name TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW())`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:cut] {
		if _, err := db.Pool.Exec(ctx, m.SQL); err != nil {
			t.Fatalf("%s: %v", m.Name, err)
		}
		if _, err := db.Pool.Exec(ctx, `INSERT INTO schema_migrations(name) VALUES($1)`, m.Name); err != nil {
			t.Fatal(err)
		}
	}
	var guild, server, firstPlayer int64
	if err := db.Pool.QueryRow(ctx, `INSERT INTO guilds(discord_guild_id) VALUES('g-ph06') RETURNING id`).Scan(&guild); err != nil {
		t.Fatal(err)
	}
	if err := db.Pool.QueryRow(ctx, `INSERT INTO game_servers(guild_id, provider, provider_service_id, game, platform, status) VALUES($1,'NITRADO','ph06','DAYZ','PLAYSTATION','ACTIVE') RETURNING id`, guild).Scan(&server); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO players(guild_id, dayz_player_id, display_name) SELECT $1, 'p'||i, 'P'||i FROM generate_series(1,50) i`, guild); err != nil {
		t.Fatal(err)
	}
	if err := db.Pool.QueryRow(ctx, `SELECT MIN(id) FROM players WHERE guild_id=$1`, guild).Scan(&firstPlayer); err != nil {
		t.Fatal(err)
	}
	const oldKill = `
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
	const oldDeath = `
	INSERT INTO deaths (guild_id, server_id, session_id, event_fingerprint, player_id, season_id, death_type, event_time, source_file, source_offset, source_local_time, event_key_v2)
	VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`
	const oldCheckpoint = `
INSERT INTO adm_checkpoints (guild_id, server_id, session_id, adm_filename, byte_offset, remote_modified_at, remote_size, pending_partial_line)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
ON CONFLICT (guild_id, session_id) DO UPDATE SET
    server_id=EXCLUDED.server_id, adm_filename=EXCLUDED.adm_filename,
    byte_offset=EXCLUDED.byte_offset, remote_modified_at=EXCLUDED.remote_modified_at,
    remote_size=EXCLUDED.remote_size, pending_partial_line=EXCLUDED.pending_partial_line,
    updated_at=NOW()`
	oldInsert = func(n int) error {
		at := time.Date(2026, 12, 1, 0, 0, n, 0, time.UTC)
		var id int64
		if err := db.Pool.QueryRow(ctx, oldKill, guild, server, "old", fmt.Sprintf("kill-%d", n), firstPlayer+int64(n%50), firstPlayer+int64((n+1)%50),
			nil, nil, nil, nil, "M4-A1", "M4-A1", 62.1978, false, false, "", at, false, 1, false, nil, "dayzps/config/X.ADM", int64(n), at, fmt.Sprintf("key-%d", n)).Scan(&id); err != nil {
			return err
		}
		if _, err := db.Pool.Exec(ctx, oldDeath, guild, server, "old", fmt.Sprintf("death-%d", n), firstPlayer+int64(n%50), nil, "UNKNOWN", at, "dayzps/config/X.ADM", int64(n), at, fmt.Sprintf("dkey-%d", n)); err != nil {
			return err
		}
		_, err := db.Pool.Exec(ctx, oldCheckpoint, guild, server, "svc-ph06", "/games/x/noftp/dayzps/config/X.ADM", int64(n), at, int64(n), "")
		return err
	}
	for n := 0; n < 300; n++ {
		if err := oldInsert(n); err != nil {
			t.Fatal(err)
		}
	}
	return db, oldInsert
}

type ph06Picture struct {
	Rows, Indexes, Constraints string
	Files                      string
}

func ph06Take(t *testing.T, ctx context.Context, db *DB) ph06Picture {
	t.Helper()
	var p ph06Picture
	if err := db.Pool.QueryRow(ctx, `SELECT
 (SELECT md5(string_agg(k.ctid::text||k.xmin::text||(to_jsonb(k) - 'occurrence_epoch')::text, '|' ORDER BY k.id)) FROM kills k)
 || (SELECT md5(string_agg(d.ctid::text||d.xmin::text||(to_jsonb(d) - 'occurrence_epoch')::text, '|' ORDER BY d.id)) FROM deaths d)
 || (SELECT md5(string_agg(c.ctid::text||c.xmin::text||(to_jsonb(c) - 'occurrence_state')::text, '|' ORDER BY c.guild_id, c.session_id)) FROM adm_checkpoints c),
 (SELECT string_agg(indexdef, E'\n' ORDER BY indexname) FROM pg_indexes WHERE schemaname=current_schema() AND tablename IN ('kills','deaths','adm_checkpoints')),
 (SELECT string_agg(conname||' '||pg_get_constraintdef(oid), E'\n' ORDER BY conname) FROM pg_constraint WHERE conrelid IN ('kills'::regclass,'deaths'::regclass,'adm_checkpoints'::regclass)),
 (SELECT string_agg(relfilenode::text, ',' ORDER BY relname) FROM pg_class WHERE oid IN ('kills'::regclass,'deaths'::regclass,'adm_checkpoints'::regclass))`).
		Scan(&p.Rows, &p.Indexes, &p.Constraints, &p.Files); err != nil {
		t.Fatal(err)
	}
	return p
}

func ph06Columns(t *testing.T, ctx context.Context, db *DB) (columns, nullable, withDefault int) {
	t.Helper()
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*), COUNT(*) FILTER (WHERE is_nullable='YES'), COUNT(*) FILTER (WHERE column_default IS NOT NULL)
FROM information_schema.columns WHERE table_schema=current_schema() AND
 ((table_name IN ('kills','deaths') AND column_name='occurrence_epoch' AND data_type='integer') OR (table_name='adm_checkpoints' AND column_name='occurrence_state' AND data_type='text'))`).
		Scan(&columns, &nullable, &withDefault); err != nil {
		t.Fatal(err)
	}
	return
}

// The occurrence migration on a database that already holds kills, deaths and checkpoints: every
// existing row is left exactly as it was (content, physical row version, table file), the new
// columns are NULL on all of them, no index or constraint changes, the statements of the binary
// before the migration still work and leave the new columns NULL, a second startup applies
// nothing, and applying it again after its record was removed (a re-upgrade) changes nothing.
func TestPH06OccurrenceMigrationOnExistingRows(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db, oldInsert := ph06SchemaBefore(t, ctx, "upgrade")
	before := ph06Take(t, ctx, db)

	started := time.Now()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("migrate (the occurrence migration only) took %s", time.Since(started))
	var applied int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE name=$1`, ph06Migration).Scan(&applied); err != nil || applied != 1 {
		t.Fatalf("recorded %d times (err %v), want 1", applied, err)
	}
	if after := ph06Take(t, ctx, db); after != before {
		t.Fatalf("the migration changed existing rows, indexes, constraints or rewrote a table:\n before %+v\n after  %+v", before, after)
	}
	if columns, nullable, withDefault := ph06Columns(t, ctx, db); columns != 3 || nullable != 3 || withDefault != 0 {
		t.Fatalf("new columns: %d, %d nullable, %d with a default; want 3, 3, 0", columns, nullable, withDefault)
	}
	var filled int
	if err := db.Pool.QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM kills WHERE occurrence_epoch IS NOT NULL) + (SELECT COUNT(*) FROM deaths WHERE occurrence_epoch IS NOT NULL)
 + (SELECT COUNT(*) FROM adm_checkpoints WHERE occurrence_state IS NOT NULL)`).Scan(&filled); err != nil || filled != 0 {
		t.Fatalf("%d existing rows were given a value (err %v): the migration must not backfill", filled, err)
	}

	// The binary from before the migration keeps writing; its duplicate answer is unchanged.
	if err := oldInsert(300); err != nil {
		t.Fatalf("the previous binary's statements on the migrated schema: %v", err)
	}
	if err := oldInsert(300); err == nil {
		t.Fatal("the previous binary's insert of the same event twice must be refused by the unique key")
	}
	// Its checkpoint save leaves a state written by this binary where it is (stale, and
	// recognised as such by the position it names).
	if _, err := db.Pool.Exec(ctx, `UPDATE adm_checkpoints SET occurrence_state='e1|300|0|5|dayzps/config/X.ADM'`); err != nil {
		t.Fatal(err)
	}
	if err := oldInsert(301); err != nil {
		t.Fatal(err)
	}
	var offset int64
	var state string
	if err := db.Pool.QueryRow(ctx, `SELECT byte_offset, occurrence_state FROM adm_checkpoints`).Scan(&offset, &state); err != nil || offset != 301 || state != "e1|300|0|5|dayzps/config/X.ADM" {
		t.Fatalf("after the previous binary's save: offset %d, state %q (err %v)", offset, state, err)
	}

	// A second startup applies nothing.
	var count, again int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&again); err != nil || again != count || count != len(migrations) {
		t.Fatalf("schema_migrations: %d then %d rows (err %v), %d registered", count, again, err, len(migrations))
	}

	// Re-upgrade: the record of the migration is removed (as restoring schema_migrations from
	// before it would) and the next startup applies it again over the existing columns.
	withValues := ph06Take(t, ctx, db)
	if _, err := db.Pool.Exec(ctx, `DELETE FROM schema_migrations WHERE name=$1`, ph06Migration); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("re-upgrade: %v", err)
	}
	if after := ph06Take(t, ctx, db); after != withValues {
		t.Fatal("applying the migration a second time changed rows, indexes, constraints or rewrote a table")
	}
	if err := db.Pool.QueryRow(ctx, `SELECT occurrence_state FROM adm_checkpoints`).Scan(&state); err != nil || state != "e1|300|0|5|dayzps/config/X.ADM" {
		t.Fatalf("the re-upgrade lost a stored state: %q (err %v)", state, err)
	}
}

// Lock contention, on this test's own isolated schema only: a transaction that still uses
// deaths holds the migration back. The startup's Migrate gives up at its deadline with nothing
// applied (the ALTER of kills it had already done is rolled back with the rest), other sessions'
// reads of the table it is queued on wait behind it for that long, and the next startup - after
// the transaction ended - applies the migration.
func TestPH06OccurrenceMigrationWaitsBehindAHeldLock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db, oldInsert := ph06SchemaBefore(t, ctx, "lock")

	holder, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(context.Background())
	var n int
	if err := holder.QueryRow(ctx, `SELECT COUNT(*) FROM deaths`).Scan(&n); err != nil { // ACCESS SHARE, held until the transaction ends
		t.Fatal(err)
	}

	// The startup: Migrate with a deadline (production's is 30 s, migrations.go).
	startupCtx, stop := context.WithTimeout(ctx, 3*time.Second)
	migrated := make(chan error, 1)
	started := time.Now()
	go func() { migrated <- db.Migrate(startupCtx) }()

	// Wait until the migration is queued for its lock on deaths.
	deadline := time.Now().Add(2 * time.Second)
	for {
		var waiting int
		if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM pg_locks l JOIN pg_class c ON c.oid=l.relation JOIN pg_namespace ns ON ns.oid=c.relnamespace
WHERE ns.nspname=current_schema() AND c.relname='deaths' AND l.mode='AccessExclusiveLock' AND NOT l.granted`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the migration never queued for its lock on deaths")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// While it waits, another session's read of deaths queues behind it, and so does a read of
	// kills (the migration's transaction already holds kills exclusively).
	for _, table := range []string{"deaths", "kills"} {
		readCtx, cancelRead := context.WithTimeout(ctx, 300*time.Millisecond)
		err := db.Pool.QueryRow(readCtx, `SELECT COUNT(*) FROM `+table).Scan(&n)
		cancelRead()
		if err == nil {
			t.Fatalf("a read of %s went through while the migration was queued for its lock", table)
		}
	}
	// The old binary's writes wait too - they are not refused and nothing is lost: this one
	// completes once the migration gives up.
	wrote := make(chan error, 1)
	go func() { wrote <- oldInsert(400) }()

	err = <-migrated
	stop()
	waited := time.Since(started)
	if err == nil {
		t.Fatal("Migrate succeeded while a transaction still held deaths")
	}
	if !errors.Is(err, context.DeadlineExceeded) && startupCtx.Err() == nil {
		t.Fatalf("Migrate failed for another reason than its deadline: %v", err)
	}
	if waited < 2500*time.Millisecond || waited > 10*time.Second {
		t.Fatalf("Migrate returned after %s, want about its 3 s deadline", waited)
	}
	t.Logf("Migrate gave up after %s: %v", waited.Round(10*time.Millisecond), err)
	if err := <-wrote; err != nil {
		t.Fatalf("the previous binary's write that waited behind the migration: %v", err)
	}

	// Nothing was applied: no record, no column (kills' ALTER was rolled back with the rest).
	var applied int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE name=$1`, ph06Migration).Scan(&applied); err != nil || applied != 0 {
		t.Fatalf("after the failed startup the migration is recorded %d times (err %v), want 0", applied, err)
	}
	if columns, _, _ := ph06Columns(t, ctx, db); columns != 0 {
		t.Fatalf("after the failed startup %d of the new columns exist, want 0", columns)
	}
	// The migration lock is free again: nothing is left holding it.
	var held int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM pg_locks WHERE locktype='advisory' AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`).Scan(&held); err != nil || held != 0 {
		t.Fatalf("%d advisory locks still held after the failed startup (err %v)", held, err)
	}

	// The startup is retried while the transaction is still open: the same again.
	retryCtx, stopRetry := context.WithTimeout(ctx, 1500*time.Millisecond)
	err = db.Migrate(retryCtx)
	stopRetry()
	if err == nil {
		t.Fatal("the retried startup succeeded while the lock was still held")
	}

	// The transaction ends; the next startup applies the migration and nothing else changed.
	if err := holder.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatal(err)
	}
	started = time.Now()
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("the startup after the lock was released: %v", err)
	}
	t.Logf("Migrate after the lock was released took %s", time.Since(started).Round(time.Millisecond))
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE name=$1`, ph06Migration).Scan(&applied); err != nil || applied != 1 {
		t.Fatalf("recorded %d times (err %v), want 1", applied, err)
	}
	if columns, nullable, _ := ph06Columns(t, ctx, db); columns != 3 || nullable != 3 {
		t.Fatalf("new columns after the retry: %d (%d nullable), want 3", columns, nullable)
	}
	// The write that waited behind the failed startup is there, once.
	var waitedRows int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM kills WHERE event_fingerprint='kill-400'`).Scan(&waitedRows); err != nil || waitedRows != 1 {
		t.Fatalf("the write that waited is stored %d times (err %v), want 1", waitedRows, err)
	}
}
