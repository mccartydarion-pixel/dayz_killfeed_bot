//go:build integration

package database

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Migration 0147 (F9) on a database that already holds kills and deaths: every existing row is
// left exactly as it was (same content, same physical row version, same table file: nothing was
// rewritten or backfilled), the new column is NULL on all of them, no index or constraint is
// added or changed, the insert statements of the binary before the migration still work, and a
// second startup applies nothing.
func TestEventIdentityKeyMigrationOnExistingKills(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := isolatedDB(t, ctx, fmt.Sprintf("mig_eventkey_%d", time.Now().UnixNano()))
	cut := indexOfMigration("0147_event_identity_key")
	if cut < 0 {
		t.Fatal("0147 is not registered")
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
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	var guild, server int64
	if err := db.Pool.QueryRow(ctx, `INSERT INTO guilds(discord_guild_id) VALUES('g-mig147') RETURNING id`).Scan(&guild); err != nil {
		t.Fatal(err)
	}
	if err := db.Pool.QueryRow(ctx, `INSERT INTO game_servers(guild_id, provider, provider_service_id, game, platform, status) VALUES($1,'NITRADO','147','DAYZ','PLAYSTATION','ACTIVE') RETURNING id`, guild).Scan(&server); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO players(guild_id, dayz_player_id, display_name) SELECT $1, 'p'||i, 'P'||i FROM generate_series(1,50) i`, guild)

	// The inserts of the binary before the migration (repository at 97d68bf), word for word.
	const oldKill = `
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
	const oldDeath = `
	INSERT INTO deaths (guild_id, server_id, session_id, event_fingerprint, player_id, season_id, death_type, event_time, source_file, source_offset, source_local_time)
	VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`
	var firstPlayer int64
	if err := db.Pool.QueryRow(ctx, `SELECT MIN(id) FROM players WHERE guild_id=$1`, guild).Scan(&firstPlayer); err != nil {
		t.Fatal(err)
	}
	oldInsert := func(n int) error {
		at := time.Date(2026, 12, 1, 0, 0, n, 0, time.UTC)
		var id int64
		if err := db.Pool.QueryRow(ctx, oldKill, guild, server, "old", fmt.Sprintf("kill-%d", n), firstPlayer+int64(n%50), firstPlayer+int64((n+1)%50),
			nil, nil, nil, nil, "M4-A1", "M4-A1", 62.1978, false, false, "", at, false, 1, false, nil, "dayzps/config/X.ADM", int64(n), at).Scan(&id); err != nil {
			return err
		}
		_, err := db.Pool.Exec(ctx, oldDeath, guild, server, "old", fmt.Sprintf("death-%d", n), firstPlayer+int64(n%50), nil, "UNKNOWN", at, "dayzps/config/X.ADM", int64(n), at)
		return err
	}
	for n := 0; n < 500; n++ {
		if err := oldInsert(n); err != nil {
			t.Fatal(err)
		}
	}

	// What must not change: the content and the physical version of every row, the table files,
	// the indexes and the constraints. Migrate runs every later migration too, so the columns
	// later migrations add (0148: occurrence_epoch, covered the same way by
	// TestPH06OccurrenceMigrationOnExistingRows) are left out of the content like the key is.
	type picture struct {
		Rows, Indexes, Constraints string
		KillsFile, DeathsFile      uint32
	}
	take := func() picture {
		t.Helper()
		var p picture
		if err := db.Pool.QueryRow(ctx, `SELECT
 (SELECT md5(string_agg(k.ctid::text||k.xmin::text||(to_jsonb(k) - 'event_key_v2' - 'occurrence_epoch')::text, '|' ORDER BY k.id)) FROM kills k)
 || (SELECT md5(string_agg(d.ctid::text||d.xmin::text||(to_jsonb(d) - 'event_key_v2' - 'occurrence_epoch')::text, '|' ORDER BY d.id)) FROM deaths d),
 (SELECT string_agg(indexdef, E'\n' ORDER BY indexname) FROM pg_indexes WHERE schemaname=current_schema() AND tablename IN ('kills','deaths')),
 (SELECT string_agg(conname||' '||pg_get_constraintdef(oid), E'\n' ORDER BY conname) FROM pg_constraint WHERE conrelid IN ('kills'::regclass,'deaths'::regclass)),
 (SELECT relfilenode FROM pg_class WHERE oid='kills'::regclass), (SELECT relfilenode FROM pg_class WHERE oid='deaths'::regclass)`).
			Scan(&p.Rows, &p.Indexes, &p.Constraints, &p.KillsFile, &p.DeathsFile); err != nil {
			t.Fatal(err)
		}
		return p
	}
	before := take()

	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var applied int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE name='0147_event_identity_key'`).Scan(&applied); err != nil || applied != 1 {
		t.Fatalf("0147 recorded %d times (err %v), want 1", applied, err)
	}
	if after := take(); after != before {
		t.Fatalf("the migration changed existing rows, indexes, constraints or rewrote a table:\n before %+v\n after  %+v", before, after)
	}
	var columns, nullable, withDefault, keyed int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*), COUNT(*) FILTER (WHERE is_nullable='YES' AND data_type='text'), COUNT(*) FILTER (WHERE column_default IS NOT NULL)
FROM information_schema.columns WHERE table_schema=current_schema() AND table_name IN ('kills','deaths') AND column_name='event_key_v2'`).Scan(&columns, &nullable, &withDefault); err != nil {
		t.Fatal(err)
	}
	if columns != 2 || nullable != 2 || withDefault != 0 {
		t.Fatalf("event_key_v2: %d columns, %d nullable text, %d with a default; want 2, 2, 0", columns, nullable, withDefault)
	}
	if err := db.Pool.QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM kills WHERE event_key_v2 IS NOT NULL) + (SELECT COUNT(*) FROM deaths WHERE event_key_v2 IS NOT NULL)`).Scan(&keyed); err != nil || keyed != 0 {
		t.Fatalf("%d existing rows were given a key (err %v): the migration must not backfill", keyed, err)
	}

	// The binary from before the migration keeps writing: its statements do not name the new
	// column, which stays NULL, and its duplicate answer is the unchanged unique key.
	if err := oldInsert(500); err != nil {
		t.Fatalf("the previous binary's insert on the migrated schema: %v", err)
	}
	if err := oldInsert(500); err == nil {
		t.Fatal("the previous binary's insert of the same event twice must be refused by the unique key")
	}
	var total int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM kills WHERE event_key_v2 IS NULL`).Scan(&total); err != nil || total != 501 {
		t.Fatalf("%d kills without a key (err %v), want 501", total, err)
	}

	// A second startup applies nothing.
	var count int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var again int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&again); err != nil || again != count || count != len(migrations) {
		t.Fatalf("schema_migrations: %d then %d rows (err %v), %d registered", count, again, err, len(migrations))
	}
}
