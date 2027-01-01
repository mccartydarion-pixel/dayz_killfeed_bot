//go:build integration

package database

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

const p22IntentMigration = "0151_p22_shop_purchase_intents"

const p22IntentColumns = "id bigint NO, organization_id bigint NO, installation_id bigint NO, game_server_id bigint YES, user_id bigint NO, player_id bigint NO, " +
	"product_id bigint NO, generation bigint NO, quantity integer NO, delivery_x double precision YES, delivery_z double precision YES, idempotency_key text NO, " +
	"state text NO, sends_started integer NO, sends_finished integer NO, first_send_at timestamp with time zone YES, purchase_id bigint YES, " +
	"created_at timestamp with time zone NO, updated_at timestamp with time zone NO, expires_at timestamp with time zone NO, closed_at timestamp with time zone YES"

func p22IntentShape(t *testing.T, ctx context.Context, db *DB) string {
	t.Helper()
	var cols string
	if err := db.Pool.QueryRow(ctx, `SELECT COALESCE(string_agg(column_name||' '||data_type||' '||is_nullable, ', ' ORDER BY ordinal_position), '')
FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='shop_purchase_intents'`).Scan(&cols); err != nil {
		t.Fatal(err)
	}
	return cols
}

// p22IntentBefore is a schema with every migration before 0151 applied and recorded.
func p22IntentBefore(t *testing.T, ctx context.Context, label string) *DB {
	t.Helper()
	db := isolatedDB(t, ctx, fmt.Sprintf("mig_p22_%s_%d", label, time.Now().UnixNano()))
	cut := indexOfMigration(p22IntentMigration)
	if cut < 0 {
		t.Fatalf("%s is not registered", p22IntentMigration)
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
	return db
}

// p22IntentPicture is everything that existed before the migration: each table's columns, indexes,
// constraints and storage file, for the tables named in tables (those from before the upgrade, so a
// table any later migration adds is not counted as a change). Left out are the two nullable columns
// migration 0152 adds to discord_feed_cards: Migrate applies it in the same run, and its own test
// (migrations_p22_feed_uncertain_integration_test.go) pins the rows around it. Migration 0159 extends
// the two ticket tables on purpose (migrations_support_tickets_integration_test.go), so only their
// storage files are compared: it must not rewrite them either.
// The three nullable columns 0161 (Account Link 2.0) adds to player_links and game_servers are left out too.
// Migration 0167 (the shop department, docs/SHOP_CONSTRUCTION.md) extends the four shop tables on
// purpose: like the ticket tables, only their storage files are compared here, and its own test
// (migrations_shop_construction_integration_test.go) pins every column, index, constraint and row
// that existed before it.
// Migration 0169 (restart delivery of department orders, docs/SHOP_CONSTRUCTION_DELIVERY.md) adds
// one column to shop_auto_delivery_settings and two to shop_deliveries on purpose: the same rule,
// pinned by migrations_shop_restart_delivery_integration_test.go. Migration 0170 (the delivery
// preference) adds eight nullable columns to shop_deliveries: the same rule and the same test.
func p22IntentPicture(t *testing.T, ctx context.Context, db *DB, tables []string) string {
	t.Helper()
	var picture string
	if err := db.Pool.QueryRow(ctx, `SELECT md5(
 COALESCE((SELECT string_agg(table_name||'.'||column_name||' '||data_type||' '||is_nullable||' '||COALESCE(column_default,''), E'\n' ORDER BY table_name, ordinal_position)
   FROM information_schema.columns WHERE table_schema=current_schema() AND table_name = ANY($1)
     AND table_name <> ALL($2)
     AND NOT (table_name='discord_feed_cards' AND column_name IN ('uncertain_at','uncertain_reason'))
     AND NOT (table_name='player_links' AND column_name IN ('verification_method','link_platform'))
     AND NOT (table_name='game_servers' AND column_name='emote_log_seen_at')),'') || '#' ||
 COALESCE((SELECT string_agg(indexdef, E'\n' ORDER BY indexname) FROM pg_indexes WHERE schemaname=current_schema() AND tablename = ANY($1) AND tablename <> ALL($2)),'') || '#' ||
 COALESCE((SELECT string_agg(c.conname||' '||pg_get_constraintdef(c.oid), E'\n' ORDER BY r.relname, c.conname) FROM pg_constraint c JOIN pg_class r ON r.oid=c.conrelid
   JOIN pg_namespace n ON n.oid=r.relnamespace WHERE n.nspname=current_schema() AND r.relname = ANY($1) AND r.relname <> ALL($2)),'') || '#' ||
 COALESCE((SELECT string_agg(r.relname||' '||r.relfilenode::text, E'\n' ORDER BY r.relname) FROM pg_class r JOIN pg_namespace n ON n.oid=r.relnamespace
   WHERE n.nspname=current_schema() AND r.relkind='r' AND r.relname = ANY($1)),''))`, tables, []string{"shop_order_tickets", "shop_ticket_discord_setup",
		"shop_categories", "shop_products", "shop_purchases", "shop_purchase_items", "shop_auto_delivery_settings", "shop_deliveries"}).Scan(&picture); err != nil {
		t.Fatal(err)
	}
	return picture
}

// p22Tables is every table there now, except the migration record itself.
func p22Tables(t *testing.T, ctx context.Context, db *DB) []string {
	t.Helper()
	var tables []string
	if err := db.Pool.QueryRow(ctx, `SELECT array_agg(tablename::text) FROM pg_tables WHERE schemaname=current_schema() AND tablename <> 'schema_migrations'`).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if len(tables) < 100 {
		t.Fatalf("only %d tables before the upgrade; the comparison would prove little", len(tables))
	}
	return tables
}

func p22Recorded(t *testing.T, ctx context.Context, db *DB) int {
	t.Helper()
	var applied int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE name=$1`, p22IntentMigration).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	return applied
}

// A clean installation: every migration from the first, and the table is there as designed, with
// the one-open-intent rule and the state rule enforced by the database.
func TestP22IntentMigrationOnAFreshDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := isolatedDB(t, ctx, fmt.Sprintf("mig_p22_fresh_%d", time.Now().UnixNano()))
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if got := p22IntentShape(t, ctx, db); got != p22IntentColumns {
		t.Fatalf("columns %s", got)
	}
	if p22Recorded(t, ctx, db) != 1 {
		t.Fatal("not recorded once")
	}
	var indexes, constraints string
	if err := db.Pool.QueryRow(ctx, `SELECT
 (SELECT string_agg(indexname, ',' ORDER BY indexname) FROM pg_indexes WHERE schemaname=current_schema() AND tablename='shop_purchase_intents'),
 (SELECT string_agg(conname, ',' ORDER BY conname) FROM pg_constraint WHERE conrelid='shop_purchase_intents'::regclass AND contype IN ('u','f'))`).Scan(&indexes, &constraints); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"uq_shop_purchase_intents_open", "idx_shop_purchase_intents_expiry", "idx_shop_purchase_intents_closed", "uq_shop_purchase_intents_key", "uq_shop_purchase_intents_generation"} {
		if !strings.Contains(indexes, want) {
			t.Fatalf("index %s is missing: %s", want, indexes)
		}
	}
	// No foreign key to the product or the game server: a new intent never waits behind a purchase's product lock.
	var toProduct int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM pg_constraint WHERE conrelid='shop_purchase_intents'::regclass AND contype='f' AND confrelid IN ('shop_products'::regclass, 'game_servers'::regclass)`).Scan(&toProduct); err != nil || toProduct != 0 {
		t.Fatalf("%d foreign keys to shop_products or game_servers (err %v): %s", toProduct, err, constraints)
	}
}

// The upgrade on a database from before the migration: nothing that existed changes (no column,
// index, constraint or storage file of any table), a repeated start changes nothing, and the
// migration is recorded once.
func TestP22IntentMigrationUpgradeChangesNothingThatExisted(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := p22IntentBefore(t, ctx, "upgrade")
	if got := p22IntentShape(t, ctx, db); got != "" {
		t.Fatalf("before the migration the table must not exist: %s", got)
	}
	tables := p22Tables(t, ctx, db)
	before := p22IntentPicture(t, ctx, db, tables)
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if got := p22IntentShape(t, ctx, db); got != p22IntentColumns {
		t.Fatalf("columns %s", got)
	}
	if after := p22IntentPicture(t, ctx, db, tables); after != before {
		t.Fatal("the migration changed a table, index, constraint or storage file that existed before it")
	}
	for i := 0; i < 2; i++ {
		if err := db.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if after := p22IntentPicture(t, ctx, db, tables); after != before || p22Recorded(t, ctx, db) != 1 {
		t.Fatal("a repeated start changed something")
	}
	var rows int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM shop_purchase_intents`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("the migration must backfill nothing: %d rows (err %v)", rows, err)
	}
}

// Two and more instances start together on the database before the migration: all finish, the
// migration is applied once.
func TestP22IntentMigrationConcurrentStarts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := p22IntentBefore(t, ctx, "concurrent")
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(i int) { defer wg.Done(); errs[i] = db.Migrate(ctx) }(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
	}
	if p22Recorded(t, ctx, db) != 1 {
		t.Fatal("not recorded once")
	}
	if got := p22IntentShape(t, ctx, db); got != p22IntentColumns {
		t.Fatalf("columns %s", got)
	}
}

// The lock wait is bounded: while another session holds a table the migration must reference, the
// migration gives up within its lock timeout, changes nothing and is not recorded; the next start
// applies it.
func TestP22IntentMigrationLockWaitIsBounded(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := p22IntentBefore(t, ctx, "lock")
	tables := p22Tables(t, ctx, db)
	before := p22IntentPicture(t, ctx, db, tables)
	holder, err := db.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := holder.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE players IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	err = db.Migrate(ctx)
	waited := time.Since(started)
	if err == nil {
		t.Fatal("the migration went through a table another session holds exclusively")
	}
	if waited > 20*time.Second {
		t.Fatalf("the migration waited %s for a lock: the wait must be bounded", waited)
	}
	if p22Recorded(t, ctx, db) != 0 || p22IntentShape(t, ctx, db) != "" {
		t.Fatal("a migration that gave up left something behind")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	holder.Release()
	if after := p22IntentPicture(t, ctx, db, tables); after != before {
		t.Fatal("the failed attempt changed something")
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("the next start: %v", err)
	}
	if p22Recorded(t, ctx, db) != 1 || p22IntentShape(t, ctx, db) != p22IntentColumns {
		t.Fatal("the next start did not apply the migration")
	}
	t.Logf("P22 migration lock wait: gave up after %s (%v), next start applied it", waited.Round(time.Millisecond), err)
}
