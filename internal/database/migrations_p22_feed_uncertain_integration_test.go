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

const p22UncertainMigration = "0152_p22_feed_uncertain"

// The statements of the binary before this migration (9c9841b9, Phase 2.1), word for word.
const (
	p22OldCardInsert = `
INSERT INTO discord_feed_cards(feed_key, nonce, embed, detected_at, enqueued_at, attempt_aware)
VALUES ($1, $2, $3, $4, $5, TRUE)
ON CONFLICT (feed_key, nonce) DO NOTHING`
	p22OldCardOpen = `
SELECT nonce, embed, detected_at, enqueued_at, COALESCE(channel_id, ''), COALESCE(message_id, ''), posted_at,
       COALESCE(attempt_nonce, ''), COALESCE(attempt_pos, 0), COALESCE(attempt_size, 0), COALESCE(attempt_channel_id, ''),
       COALESCE(attempt_sender, ''), COALESCE(attempt_owner, ''), attempt_at, COALESCE(attempt_aware, FALSE)
FROM discord_feed_cards
WHERE feed_key=$1 AND removed_at IS NULL AND dropped_at IS NULL
ORDER BY id`
	p22OldRelease = `
UPDATE discord_feed_cards
SET attempt_nonce=NULL, attempt_pos=NULL, attempt_size=NULL, attempt_channel_id=NULL, attempt_sender=NULL, attempt_owner=NULL, attempt_at=NULL
WHERE feed_key=$1 AND attempt_nonce=$2 AND message_id IS NULL AND NOT (nonce = ANY($3))`
)

const p22UncertainColumns = "uncertain_at timestamp with time zone YES, uncertain_reason text YES"

func p22UncertainShape(t *testing.T, ctx context.Context, db *DB) string {
	t.Helper()
	var cols string
	if err := db.Pool.QueryRow(ctx, `SELECT COALESCE(string_agg(column_name||' '||data_type||' '||is_nullable, ', ' ORDER BY ordinal_position), '')
FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='discord_feed_cards' AND column_name LIKE 'uncertain_%'`).Scan(&cols); err != nil {
		t.Fatal(err)
	}
	return cols
}

// p22Before is a schema with every migration before 0152 applied and recorded, holding synthetic
// journal rows as the binaries before it leave them: rows of a build without attempt records,
// rows of the Phase 2.1 build with and without an attempt; waiting, posted, removed and dropped.
func p22Before(t *testing.T, ctx context.Context, label string) *DB {
	t.Helper()
	db := isolatedDB(t, ctx, fmt.Sprintf("mig_p22_%s_%d", label, time.Now().UnixNano()))
	cut := indexOfMigration(p22UncertainMigration)
	if cut < 0 {
		t.Fatalf("%s is not registered", p22UncertainMigration)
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
	at := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	for n := 0; n < 400; n++ {
		stmt := p22OldCardInsert
		if n%4 == 0 {
			stmt = p21OldCardInsert // a build without attempt records
		}
		if _, err := db.Pool.Exec(ctx, stmt, "KILLFEED:7", fmt.Sprintf("nonce-%03d", n), []byte(`{"title":"synthetic"}`), at, at.Add(time.Duration(n)*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
	}
	for _, stmt := range []string{
		`UPDATE discord_feed_cards SET channel_id='c', message_id='m'||(id/6), posted_at=$1 WHERE nonce < 'nonce-200'`,
		`UPDATE discord_feed_cards SET removed_at=$1 WHERE nonce < 'nonce-100'`,
		`UPDATE discord_feed_cards SET dropped_at=$1, drop_reason='OUTCOME_UNKNOWN' WHERE nonce >= 'nonce-380'`,
		`UPDATE discord_feed_cards SET attempt_nonce='nonce-301', attempt_pos=0, attempt_size=1, attempt_channel_id='c', attempt_sender='bot:1', attempt_owner='p/0x1', attempt_at=$1
		 WHERE nonce = 'nonce-301'`,
	} {
		if _, err := db.Pool.Exec(ctx, stmt, at); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func p22Picture(t *testing.T, ctx context.Context, db *DB) (rows, indexes, constraints, file string) {
	t.Helper()
	if err := db.Pool.QueryRow(ctx, `SELECT
 (SELECT md5(string_agg(c.ctid::text||c.xmin::text||(to_jsonb(c) - ARRAY['uncertain_at','uncertain_reason'])::text, '|' ORDER BY c.id)) FROM discord_feed_cards c),
 (SELECT string_agg(indexdef, E'\n' ORDER BY indexname) FROM pg_indexes WHERE schemaname=current_schema() AND tablename='discord_feed_cards'),
 (SELECT string_agg(conname||' '||pg_get_constraintdef(oid), E'\n' ORDER BY conname) FROM pg_constraint WHERE conrelid='discord_feed_cards'::regclass),
 (SELECT relfilenode::text FROM pg_class WHERE oid='discord_feed_cards'::regclass)`).Scan(&rows, &indexes, &constraints, &file); err != nil {
		t.Fatal(err)
	}
	return
}

// A clean installation: every migration from the first, and the columns are there as designed.
func TestP22UncertainMigrationOnAFreshDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := isolatedDB(t, ctx, fmt.Sprintf("mig_p22_fresh_%d", time.Now().UnixNano()))
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if got := p22UncertainShape(t, ctx, db); got != p22UncertainColumns {
		t.Fatalf("columns %s", got)
	}
	var applied int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE name=$1`, p22UncertainMigration).Scan(&applied); err != nil || applied != 1 {
		t.Fatalf("recorded %d times (err %v)", applied, err)
	}
}

// The upgrade on a database with journal rows of the binaries before it: no row is rewritten
// (same row versions, same file), no index or constraint changes, both new columns are NULL on
// every existing row, a repeated start changes nothing, and the Phase 2.1 binary's statements
// work unchanged on the upgraded schema - beside rows that carry the new mark (two versions
// running side by side during a rolling start).
func TestP22UncertainMigrationUpgradeKeepsRowsAndOldStatements(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := p22Before(t, ctx, "upgrade")
	if got := p22UncertainShape(t, ctx, db); got != "" {
		t.Fatalf("before the migration the columns must not exist: %s", got)
	}
	rows, indexes, constraints, file := p22Picture(t, ctx, db)
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if got := p22UncertainShape(t, ctx, db); got != p22UncertainColumns {
		t.Fatalf("columns %s", got)
	}
	r2, i2, c2, f2 := p22Picture(t, ctx, db)
	if r2 != rows || i2 != indexes || c2 != constraints || f2 != file {
		t.Fatalf("the migration changed existing rows, indexes, constraints or the table file:\n rows %v\n indexes %v\n constraints %v\n file %v", r2 == rows, i2 == indexes, c2 == constraints, f2 == file)
	}
	var total, marked int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*), COUNT(*) FILTER (WHERE uncertain_at IS NOT NULL OR uncertain_reason IS NOT NULL) FROM discord_feed_cards`).Scan(&total, &marked); err != nil || total != 400 || marked != 0 {
		t.Fatalf("%d rows, %d marked (err %v): want 400 and 0", total, marked, err)
	}
	for i := 0; i < 2; i++ { // repeated startup
		if err := db.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	r3, _, _, f3 := p22Picture(t, ctx, db)
	if r3 != rows || f3 != file {
		t.Fatal("a repeated start changed the rows")
	}
	// A row the new binary marked, then the Phase 2.1 binary on the same table.
	at := time.Now().UTC()
	if _, err := db.Pool.Exec(ctx, `UPDATE discord_feed_cards SET uncertain_at=$1, uncertain_reason='PRIOR_GROUP_UNPROVEN' WHERE nonce='nonce-302'`, at); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, p22OldCardInsert, "KILLFEED:7", "nonce-old-writer", []byte(`{"title":"old"}`), at, at); err != nil {
		t.Fatalf("old insert: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, p21OldMarkPosted, "KILLFEED:7", "nonce-300", "c", "m-old", at); err != nil {
		t.Fatalf("old mark posted: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, p22OldRelease, "KILLFEED:7", "nonce-301", []string{}); err != nil {
		t.Fatalf("old release: %v", err)
	}
	old, err := db.Pool.Query(ctx, p22OldCardOpen, "KILLFEED:7")
	if err != nil {
		t.Fatalf("old open: %v", err)
	}
	n := 0
	for old.Next() {
		n++
	}
	old.Close()
	if err := old.Err(); err != nil || n != 400-100-20+1 {
		t.Fatalf("old open read %d rows (err %v), want %d", n, err, 400-100-20+1)
	}
	var reason *string
	if err := db.Pool.QueryRow(ctx, `SELECT uncertain_reason FROM discord_feed_cards WHERE nonce='nonce-old-writer'`).Scan(&reason); err != nil || reason != nil {
		t.Fatalf("a row written by the older binary must carry no mark (err %v)", err)
	}
	if err := db.Pool.QueryRow(ctx, `SELECT uncertain_reason FROM discord_feed_cards WHERE nonce='nonce-302'`).Scan(&reason); err != nil || reason == nil {
		t.Fatalf("the older binary's statements removed a mark (err %v)", err)
	}
}

// Several instances start together on the database before the migration: all finish, the
// migration is applied once.
func TestP22UncertainMigrationConcurrentStarts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := p22Before(t, ctx, "concurrent")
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
	var applied int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE name=$1`, p22UncertainMigration).Scan(&applied); err != nil || applied != 1 {
		t.Fatalf("recorded %d times (err %v)", applied, err)
	}
	if got := p22UncertainShape(t, ctx, db); got != p22UncertainColumns {
		t.Fatalf("columns %s", got)
	}
}

// The lock budget: behind a long transaction the migration gives up after its lock_timeout,
// changes nothing, and is applied by the next start. Meanwhile the journal stays writable.
func TestP22UncertainMigrationLockBudget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := p22Before(t, ctx, "lock")
	holder, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	var n int
	if err := holder.QueryRow(ctx, `SELECT COUNT(*) FROM discord_feed_cards`).Scan(&n); err != nil { // ACCESS SHARE until it ends
		t.Fatal(err)
	}
	began := time.Now()
	done := make(chan error, 1)
	go func() { done <- db.Migrate(ctx) }()
	time.Sleep(500 * time.Millisecond)
	wbegan := time.Now()
	wctx, wcancel := context.WithTimeout(ctx, 20*time.Second)
	_, werr := db.Pool.Exec(wctx, p22OldCardInsert, "KILLFEED:7", "nonce-during-wait", []byte(`{"title":"w"}`), began, began)
	wcancel()
	waited := time.Since(wbegan)
	if werr != nil {
		t.Fatalf("a journal write behind the waiting migration failed after %s: %v", waited, werr)
	}
	merr := <-done
	took := time.Since(began)
	if merr == nil {
		t.Fatal("the migration went through a held lock")
	}
	if !strings.Contains(merr.Error(), "lock timeout") && !strings.Contains(merr.Error(), "55P03") {
		t.Fatalf("want a lock timeout, got: %v", merr)
	}
	if took < time.Second || took > 6*time.Second || waited > 2*time.Second {
		t.Fatalf("the migration gave up after %s, the write behind it waited %s: want about 1.5s and under 2s", took, waited)
	}
	t.Logf("migration gave up after %s; a write queued behind it waited %s", took.Round(time.Millisecond), waited.Round(time.Millisecond))
	if got := p22UncertainShape(t, ctx, db); got != "" {
		t.Fatalf("a failed migration left columns: %s", got)
	}
	var applied int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE name=$1`, p22UncertainMigration).Scan(&applied); err != nil || applied != 0 {
		t.Fatalf("a failed migration was recorded %d times (err %v)", applied, err)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("the next start: %v", err)
	}
	if got := p22UncertainShape(t, ctx, db); got != p22UncertainColumns {
		t.Fatalf("columns %s", got)
	}
}
