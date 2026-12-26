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

const ph04OwedMigration = "0149_ph04_feed_owed_cards"

// ph04OwedSchemaBefore builds an isolated schema with every migration before the owed-card
// migration applied and recorded, and rows in guilds, kills, deaths and discord_feed_cards
// written by the statements of the binary before it (repository at f25b091), word for word.
func ph04OwedSchemaBefore(t *testing.T, ctx context.Context, label string) (db *DB, guild int64, oldInsert func(n int) error) {
	t.Helper()
	db = isolatedDB(t, ctx, fmt.Sprintf("mig_ph04b_%s_%d", label, time.Now().UnixNano()))
	cut := indexOfMigration(ph04OwedMigration)
	if cut < 0 {
		t.Fatalf("%s is not registered", ph04OwedMigration)
	}
	// Migrations after this one (0150 and 0152 add nullable columns to discord_feed_cards) run with it in
	// these tests: the picture below leaves their columns out, and still pins every row version.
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
	var server, firstPlayer int64
	if err := db.Pool.QueryRow(ctx, `INSERT INTO guilds(discord_guild_id) VALUES('g-ph04b') RETURNING id`).Scan(&guild); err != nil {
		t.Fatal(err)
	}
	if err := db.Pool.QueryRow(ctx, `INSERT INTO game_servers(guild_id, provider, provider_service_id, game, platform, status) VALUES($1,'NITRADO','ph04b','DAYZ','PLAYSTATION','ACTIVE') RETURNING id`, guild).Scan(&server); err != nil {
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
	killing_spree, killer_streak_after, streak_ended, ended_streak_count, source_file, source_offset, source_local_time, event_key_v2, occurrence_epoch)
	VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26)
	RETURNING id
	), victim_death AS (
	INSERT INTO deaths (guild_id, server_id, session_id, event_fingerprint, player_id, season_id, death_type, event_time,
	source_file, source_offset, source_local_time, event_key_v2, occurrence_epoch)
	SELECT $1, $2, $3, 'pvp:' || $4, $6, $9, 'PVP', $17, $22, $23, $24, $25, $26::integer
	FROM k WHERE $6::bigint IS NOT NULL AND $5::bigint IS DISTINCT FROM $6::bigint
	ON CONFLICT (guild_id, event_fingerprint) DO NOTHING
	)
	SELECT id FROM k`
	const oldDeath = `
	INSERT INTO deaths (guild_id, server_id, session_id, event_fingerprint, player_id, season_id, death_type, event_time, source_file, source_offset, source_local_time, event_key_v2, occurrence_epoch)
	VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`
	const oldCard = `
INSERT INTO discord_feed_cards(feed_key, nonce, embed, detected_at, enqueued_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (feed_key, nonce) DO NOTHING`
	oldInsert = func(n int) error {
		at := time.Date(2026, 12, 1, 0, 0, n, 0, time.UTC)
		var id int64
		if err := db.Pool.QueryRow(ctx, oldKill, guild, server, "old", fmt.Sprintf("kill-%d", n), firstPlayer+int64(n%50), firstPlayer+int64((n+1)%50),
			nil, nil, nil, nil, "M4-A1", "M4-A1", 62.1978, false, false, "", at, false, 1, false, nil, "dayzps/config/X.ADM", int64(n), at, fmt.Sprintf("key-%d", n), nil).Scan(&id); err != nil {
			return err
		}
		if _, err := db.Pool.Exec(ctx, oldDeath, guild, server, "old", fmt.Sprintf("death-%d", n), firstPlayer+int64(n%50), nil, "UNKNOWN", at, "dayzps/config/X.ADM", int64(n), at, fmt.Sprintf("dkey-%d", n), nil); err != nil {
			return err
		}
		_, err := db.Pool.Exec(ctx, oldCard, fmt.Sprintf("KILLFEED:%d", server), fmt.Sprintf("nonce-%d", n), []byte(`{"title":"old"}`), at, at)
		return err
	}
	for n := 0; n < 300; n++ {
		if err := oldInsert(n); err != nil {
			t.Fatal(err)
		}
	}
	return db, guild, oldInsert
}

// ph04OwedPicture is everything the migration must leave alone: every row of the tables around
// it (content and physical row version), their indexes and constraints, and their files.
func ph04OwedPicture(t *testing.T, ctx context.Context, db *DB) (p struct{ Rows, Indexes, Constraints, Files string }) {
	t.Helper()
	if err := db.Pool.QueryRow(ctx, `SELECT
 (SELECT md5(string_agg(k.ctid::text||k.xmin::text||to_jsonb(k)::text, '|' ORDER BY k.id)) FROM kills k)
 || (SELECT md5(string_agg(d.ctid::text||d.xmin::text||to_jsonb(d)::text, '|' ORDER BY d.id)) FROM deaths d)
 || (SELECT md5(string_agg(c.ctid::text||c.xmin::text||(to_jsonb(c) - ARRAY['attempt_nonce','attempt_pos','attempt_size','attempt_channel_id','attempt_sender','attempt_owner','attempt_at','attempt_aware','uncertain_at','uncertain_reason'])::text, '|' ORDER BY c.id)) FROM discord_feed_cards c)
 || (SELECT md5(string_agg(g.ctid::text||g.xmin::text||to_jsonb(g)::text, '|' ORDER BY g.id)) FROM guilds g),
 (SELECT string_agg(indexdef, E'\n' ORDER BY indexname) FROM pg_indexes WHERE schemaname=current_schema() AND tablename IN ('kills','deaths','discord_feed_cards','guilds')),
 (SELECT string_agg(conname||' '||pg_get_constraintdef(oid), E'\n' ORDER BY conname) FROM pg_constraint WHERE conrelid IN ('kills'::regclass,'deaths'::regclass,'discord_feed_cards'::regclass,'guilds'::regclass)),
 (SELECT string_agg(relfilenode::text, ',' ORDER BY relname) FROM pg_class WHERE oid IN ('kills'::regclass,'deaths'::regclass,'discord_feed_cards'::regclass,'guilds'::regclass))`).
		Scan(&p.Rows, &p.Indexes, &p.Constraints, &p.Files); err != nil {
		t.Fatal(err)
	}
	return p
}

// ph04OwedShape is the new table as the catalog describes it.
func ph04OwedShape(t *testing.T, ctx context.Context, db *DB) (columns, indexes, constraints string) {
	t.Helper()
	if err := db.Pool.QueryRow(ctx, `SELECT
 COALESCE((SELECT string_agg(column_name||' '||data_type||' '||is_nullable, ', ' ORDER BY ordinal_position) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='discord_feed_owed_cards'), ''),
 COALESCE((SELECT string_agg(indexname, ', ' ORDER BY indexname) FROM pg_indexes WHERE schemaname=current_schema() AND tablename='discord_feed_owed_cards'), ''),
 COALESCE((SELECT string_agg(pg_get_constraintdef(c.oid), '; ' ORDER BY c.conname) FROM pg_constraint c JOIN pg_class r ON r.oid=c.conrelid JOIN pg_namespace n ON n.oid=r.relnamespace WHERE n.nspname=current_schema() AND r.relname='discord_feed_owed_cards' AND c.contype IN ('p','u','f')), '')`).
		Scan(&columns, &indexes, &constraints); err != nil {
		t.Fatal(err)
	}
	return
}

const (
	ph04OwedColumns     = "id bigint NO, guild_id bigint NO, server_id bigint NO, event_kind text NO, event_ref text NO, card jsonb NO, created_at timestamp with time zone NO"
	ph04OwedIndexes     = "discord_feed_owed_cards_guild_id_event_kind_event_ref_key, discord_feed_owed_cards_pkey, idx_discord_feed_owed_cards_created, idx_discord_feed_owed_cards_server"
	ph04OwedConstraints = "UNIQUE (guild_id, event_kind, event_ref); FOREIGN KEY (guild_id) REFERENCES guilds(id) ON DELETE CASCADE; PRIMARY KEY (id)"
)

func ph04OwedWantShape(t *testing.T, ctx context.Context, db *DB) {
	t.Helper()
	columns, indexes, constraints := ph04OwedShape(t, ctx, db)
	if columns != ph04OwedColumns || indexes != ph04OwedIndexes || constraints != ph04OwedConstraints {
		t.Fatalf("discord_feed_owed_cards:\n columns     %s\n indexes     %s\n constraints %s", columns, indexes, constraints)
	}
}

// A fresh database: every migration from the first, and the table is there as designed.
func TestPH04OwedCardsMigrationOnAFreshDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := isolatedDB(t, ctx, fmt.Sprintf("mig_ph04b_fresh_%d", time.Now().UnixNano()))
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	ph04OwedWantShape(t, ctx, db)
	var applied, total int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FILTER (WHERE name=$1), COUNT(*) FROM schema_migrations`, ph04OwedMigration).Scan(&applied, &total); err != nil || applied != 1 || total != len(migrations) {
		t.Fatalf("recorded %d times of %d rows (err %v), %d registered", applied, total, err, len(migrations))
	}
	// A guild's owed rows go with the guild (the tenant boundary of an erase).
	var guild int64
	if err := db.Pool.QueryRow(ctx, `INSERT INTO guilds(discord_guild_id) VALUES('g-fresh') RETURNING id`).Scan(&guild); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO discord_feed_owed_cards(guild_id, server_id, event_kind, event_ref, card) VALUES($1, 5, 'KILL', 'fp', '{}')`, guild); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO discord_feed_owed_cards(guild_id, server_id, event_kind, event_ref, card) VALUES($1, 5, 'KILL', 'fp', '{}')`, guild); err == nil {
		t.Fatal("a second owed row for the same event was accepted")
	}
	if _, err := db.Pool.Exec(ctx, `DELETE FROM guilds WHERE id=$1`, guild); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM discord_feed_owed_cards`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d owed rows outlived their guild (err %v)", left, err)
	}
}

// The upgrade, on a database that already holds guilds, kills, deaths and journalled cards: the
// migration adds one empty table and touches nothing else (rows, row versions, indexes,
// constraints, table files), the statements of the binary before it keep working and write no
// owed row, a second startup applies nothing, and applying it again after its record was removed
// (a re-upgrade) keeps the rows the table holds.
func TestPH04OwedCardsMigrationOnExistingRows(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db, guild, oldInsert := ph04OwedSchemaBefore(t, ctx, "upgrade")
	before := ph04OwedPicture(t, ctx, db)
	if columns, _, _ := ph04OwedShape(t, ctx, db); columns != "" {
		t.Fatalf("the fixture is wrong: the table exists before its migration (%s)", columns)
	}

	started := time.Now()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("PH04b|migrate (the owed-card migration only, 300 kills / 600 deaths / 300 cards present) took %s", time.Since(started).Round(100*time.Microsecond))
	var applied int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE name=$1`, ph04OwedMigration).Scan(&applied); err != nil || applied != 1 {
		t.Fatalf("recorded %d times (err %v), want 1", applied, err)
	}
	if after := ph04OwedPicture(t, ctx, db); after != before {
		t.Fatalf("the migration changed existing rows, indexes, constraints or rewrote a table:\n before %+v\n after  %+v", before, after)
	}
	ph04OwedWantShape(t, ctx, db)
	var rows int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM discord_feed_owed_cards`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("the new table holds %d rows (err %v): the migration must not backfill", rows, err)
	}

	// The binary from before the migration keeps writing, its duplicate answer is unchanged,
	// and it writes no owed row (rollback: the previous release on the migrated schema).
	if err := oldInsert(300); err != nil {
		t.Fatalf("the previous binary's statements on the migrated schema: %v", err)
	}
	if err := oldInsert(300); err == nil {
		t.Fatal("the previous binary's insert of the same event twice must be refused by the unique key")
	}
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM discord_feed_owed_cards`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("the previous binary's statements wrote %d owed rows (err %v)", rows, err)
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

	// Re-upgrade: this binary has written an owed row; the record of the migration is removed
	// (as restoring schema_migrations from before it would) and the next startup applies it
	// again over the existing table.
	if _, err := db.Pool.Exec(ctx, `INSERT INTO discord_feed_owed_cards(guild_id, server_id, event_kind, event_ref, card) VALUES($1, 1, 'KILL', 'kill-300', '{"v":1}')`, guild); err != nil {
		t.Fatal(err)
	}
	withRow := ph04OwedPicture(t, ctx, db)
	var rowBefore, rowAfter string
	const owedRow = `SELECT ctid::text||xmin::text||to_jsonb(o)::text FROM discord_feed_owed_cards o`
	if err := db.Pool.QueryRow(ctx, owedRow).Scan(&rowBefore); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `DELETE FROM schema_migrations WHERE name=$1`, ph04OwedMigration); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("re-upgrade: %v", err)
	}
	if after := ph04OwedPicture(t, ctx, db); after != withRow {
		t.Fatal("applying the migration a second time changed rows, indexes, constraints or rewrote a table")
	}
	if err := db.Pool.QueryRow(ctx, owedRow).Scan(&rowAfter); err != nil || rowAfter != rowBefore {
		t.Fatalf("the re-upgrade changed the stored owed row (err %v):\n before %s\n after  %s", err, rowBefore, rowAfter)
	}
	ph04OwedWantShape(t, ctx, db)
}

// Lock behaviour, on this test's own isolated schema only. The migration creates one table with
// a foreign key to guilds, so the only lock it takes on an existing table is SHARE ROW EXCLUSIVE
// on guilds (kills, deaths and discord_feed_cards are not touched at all):
//
//   - open transactions that only READ guilds, kills, deaths and the journal do not hold it
//     back: it applies at once;
//   - an open transaction that has WRITTEN a guilds row does. Migrate then waits up to its
//     deadline and gives up with nothing applied. While it waits, reads of every table go
//     through and so do the writers of kills, deaths and the journal (their foreign-key check
//     takes ROW SHARE on guilds, which does not conflict); only another write to guilds queues
//     behind it, and completes when it gives up;
//   - the next startup, after that transaction ended, applies it.
func TestPH04OwedCardsMigrationLocks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db, guild, oldInsert := ph04OwedSchemaBefore(t, ctx, "lock")

	// 1. A writer of guilds holds the migration back.
	writer, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(context.Background())
	if _, err := writer.Exec(ctx, `UPDATE guilds SET discord_guild_id=discord_guild_id WHERE id=$1`, guild); err != nil { // ROW EXCLUSIVE, held until the transaction ends
		t.Fatal(err)
	}
	startupCtx, stop := context.WithTimeout(ctx, 3*time.Second) // production's deadline is 30 s (migrations.go)
	migrated := make(chan error, 1)
	started := time.Now()
	go func() { migrated <- db.Migrate(startupCtx) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		var waiting int
		var mode string
		if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*), COALESCE(MAX(l.mode), '') FROM pg_locks l JOIN pg_class c ON c.oid=l.relation JOIN pg_namespace ns ON ns.oid=c.relnamespace
WHERE ns.nspname=current_schema() AND c.relname='guilds' AND NOT l.granted`).Scan(&waiting, &mode); err != nil {
			t.Fatal(err)
		}
		if waiting == 1 {
			if mode != "ShareRowExclusiveLock" {
				t.Fatalf("the migration is queued on guilds for %s, want ShareRowExclusiveLock", mode)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the migration never queued for its lock on guilds")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// It waits on nothing else: no lock request of any kind on kills, deaths or the journal.
	var others int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM pg_locks l JOIN pg_class c ON c.oid=l.relation JOIN pg_namespace ns ON ns.oid=c.relnamespace
WHERE ns.nspname=current_schema() AND c.relname IN ('kills','deaths','discord_feed_cards') AND l.mode NOT IN ('AccessShareLock','RowShareLock','RowExclusiveLock')`).Scan(&others); err != nil || others != 0 {
		t.Fatalf("%d strong locks on kills, deaths or the journal while the migration runs (err %v)", others, err)
	}
	// While it waits: reads go through ...
	var n int
	for _, table := range []string{"guilds", "kills", "deaths", "discord_feed_cards"} {
		readCtx, cancelRead := context.WithTimeout(ctx, 500*time.Millisecond)
		readStarted := time.Now()
		err := db.Pool.QueryRow(readCtx, `SELECT COUNT(*) FROM `+table).Scan(&n)
		cancelRead()
		if err != nil {
			t.Fatalf("a read of %s did not go through while the migration was queued: %v", table, err)
		}
		t.Logf("PH04b|read of %s while the migration is queued: %s", table, time.Since(readStarted).Round(10*time.Microsecond))
	}
	// ... and so do the kill, death and journal writers.
	writeCtx, cancelWrite := context.WithTimeout(ctx, 500*time.Millisecond)
	writeStarted := time.Now()
	werr := func() error {
		done := make(chan error, 1)
		go func() { done <- oldInsert(400) }()
		select {
		case err := <-done:
			return err
		case <-writeCtx.Done():
			return writeCtx.Err()
		}
	}()
	cancelWrite()
	if werr != nil {
		t.Fatalf("a kill, death and card write did not go through while the migration was queued: %v", werr)
	}
	t.Logf("PH04b|kill + death + card write while the migration is queued: %s", time.Since(writeStarted).Round(10*time.Microsecond))
	// Only another write to guilds queues behind it.
	guildWrite := make(chan error, 1)
	go func() {
		_, err := db.Pool.Exec(ctx, `INSERT INTO guilds(discord_guild_id) VALUES('g-ph04b-second')`)
		guildWrite <- err
	}()
	select {
	case err := <-guildWrite:
		t.Fatalf("a write to guilds went through while the migration was queued (err %v)", err)
	case <-time.After(300 * time.Millisecond):
	}

	err = <-migrated
	stop()
	waited := time.Since(started)
	if err == nil {
		t.Fatal("Migrate succeeded while a transaction still held a write lock on guilds")
	}
	if !errors.Is(err, context.DeadlineExceeded) && startupCtx.Err() == nil {
		t.Fatalf("Migrate failed for another reason than its deadline: %v", err)
	}
	if waited < 2500*time.Millisecond || waited > 10*time.Second {
		t.Fatalf("Migrate returned after %s, want about its 3 s deadline", waited)
	}
	t.Logf("PH04b|Migrate gave up after %s: %v", waited.Round(10*time.Millisecond), err)
	if err := <-guildWrite; err != nil {
		t.Fatalf("the guilds write that waited behind the migration: %v", err)
	}
	var applied int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE name=$1`, ph04OwedMigration).Scan(&applied); err != nil || applied != 0 {
		t.Fatalf("after the failed startup the migration is recorded %d times (err %v), want 0", applied, err)
	}
	if columns, _, _ := ph04OwedShape(t, ctx, db); columns != "" {
		t.Fatalf("after the failed startup the table exists (%s)", columns)
	}
	var held int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM pg_locks WHERE locktype='advisory' AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`).Scan(&held); err != nil || held != 0 {
		t.Fatalf("%d advisory locks still held after the failed startup (err %v)", held, err)
	}
	if err := writer.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatal(err)
	}

	// 2. Readers do not hold it back: a transaction that has read all four tables stays open
	// while the next startup applies the migration.
	reader, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Rollback(context.Background())
	// (Not the journal table: this startup also applies 0150, which alters discord_feed_cards and
	// does wait for a reader of it - within its own lock budget, TestP21AttemptMigrationLockBudget.)
	for _, table := range []string{"guilds", "kills", "deaths"} {
		if err := reader.QueryRow(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil { // ACCESS SHARE, held until the transaction ends
			t.Fatal(err)
		}
	}
	quickCtx, cancelQuick := context.WithTimeout(ctx, 3*time.Second)
	started = time.Now()
	err = db.Migrate(quickCtx)
	cancelQuick()
	took := time.Since(started)
	if err != nil {
		t.Fatalf("the startup with open readers: %v", err)
	}
	if took > 2*time.Second {
		t.Fatalf("the migration took %s with open readers: it waited for one", took)
	}
	t.Logf("PH04b|Migrate with open readers of guilds, kills and deaths took %s", took.Round(100*time.Microsecond))
	if err := reader.QueryRow(ctx, `SELECT COUNT(*) FROM kills`).Scan(&n); err != nil {
		t.Fatalf("the reader's transaction after the migration: %v", err)
	}
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE name=$1`, ph04OwedMigration).Scan(&applied); err != nil || applied != 1 {
		t.Fatalf("recorded %d times (err %v), want 1", applied, err)
	}
	ph04OwedWantShape(t, ctx, db)
	// The writes that went through during the failed startup are there, once.
	var kept int
	if err := db.Pool.QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM kills WHERE event_fingerprint='kill-400') + (SELECT COUNT(*) FROM guilds WHERE discord_guild_id='g-ph04b-second')`).Scan(&kept); err != nil || kept != 2 {
		t.Fatalf("%d of the 2 writes made during the failed startup are stored (err %v)", kept, err)
	}
}
