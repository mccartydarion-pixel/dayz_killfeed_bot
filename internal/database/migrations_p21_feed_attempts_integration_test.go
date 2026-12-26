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

const p21AttemptMigration = "0150_p21_feed_attempts"

// The statements of the binaries before this migration (22142df, 9a66f4b), word for word.
const (
	p21OldCardInsert = `
INSERT INTO discord_feed_cards(feed_key, nonce, embed, detected_at, enqueued_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (feed_key, nonce) DO NOTHING`
	p21OldCardOpen = `
SELECT nonce, embed, detected_at, enqueued_at, COALESCE(channel_id, ''), COALESCE(message_id, ''), posted_at
FROM discord_feed_cards
WHERE feed_key=$1 AND removed_at IS NULL AND dropped_at IS NULL
ORDER BY id`
	p21OldMarkPosted = `
UPDATE discord_feed_cards SET channel_id=$3, message_id=$4, posted_at=$5
WHERE feed_key=$1 AND nonce=$2`
)

const p21AttemptColumns = "attempt_nonce text YES, attempt_pos smallint YES, attempt_size smallint YES, attempt_channel_id text YES, " +
	"attempt_sender text YES, attempt_owner text YES, attempt_at timestamp with time zone YES, attempt_aware boolean YES"

func p21AttemptShape(t *testing.T, ctx context.Context, db *DB) string {
	t.Helper()
	var cols string
	if err := db.Pool.QueryRow(ctx, `SELECT COALESCE(string_agg(column_name||' '||data_type||' '||is_nullable, ', ' ORDER BY ordinal_position), '')
FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='discord_feed_cards' AND column_name LIKE 'attempt_%'`).Scan(&cols); err != nil {
		t.Fatal(err)
	}
	return cols
}

// p21Before is a schema with every migration before 0150 applied and recorded, holding
// real-shaped synthetic journal rows as the older binaries leave them: waiting, posted, removed
// and dropped.
func p21Before(t *testing.T, ctx context.Context, label string) *DB {
	t.Helper()
	db := isolatedDB(t, ctx, fmt.Sprintf("mig_p21_%s_%d", label, time.Now().UnixNano()))
	cut := indexOfMigration(p21AttemptMigration)
	if cut < 0 {
		t.Fatalf("%s is not registered", p21AttemptMigration)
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
	at := time.Date(2026, 12, 25, 22, 53, 0, 0, time.UTC)
	for n := 0; n < 400; n++ {
		if _, err := db.Pool.Exec(ctx, p21OldCardInsert, "KILLFEED:7", fmt.Sprintf("nonce-%03d", n), []byte(`{"title":"synthetic"}`), at, at.Add(time.Duration(n)*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Pool.Exec(ctx, `UPDATE discord_feed_cards SET channel_id='c', message_id='m'||(id/6), posted_at=$1 WHERE nonce < 'nonce-200'`, at); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `UPDATE discord_feed_cards SET removed_at=$1 WHERE nonce < 'nonce-100'`, at); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `UPDATE discord_feed_cards SET dropped_at=$1, drop_reason='OUTCOME_UNKNOWN' WHERE nonce >= 'nonce-380'`, at); err != nil {
		t.Fatal(err)
	}
	return db
}

func p21Picture(t *testing.T, ctx context.Context, db *DB) (rows, indexes, constraints, file string) {
	t.Helper()
	// The columns of this migration, and those of the migrations after it that Migrate applies in
	// the same run (0152: two more nullable columns; its own test compares the rows around it).
	drop := `ARRAY['attempt_nonce','attempt_pos','attempt_size','attempt_channel_id','attempt_sender','attempt_owner','attempt_at','attempt_aware','uncertain_at','uncertain_reason']`
	if err := db.Pool.QueryRow(ctx, `SELECT
 (SELECT md5(string_agg(c.ctid::text||c.xmin::text||(to_jsonb(c) - `+drop+`)::text, '|' ORDER BY c.id)) FROM discord_feed_cards c),
 (SELECT string_agg(indexdef, E'\n' ORDER BY indexname) FROM pg_indexes WHERE schemaname=current_schema() AND tablename='discord_feed_cards'),
 (SELECT string_agg(conname||' '||pg_get_constraintdef(oid), E'\n' ORDER BY conname) FROM pg_constraint WHERE conrelid='discord_feed_cards'::regclass),
 (SELECT relfilenode::text FROM pg_class WHERE oid='discord_feed_cards'::regclass)`).Scan(&rows, &indexes, &constraints, &file); err != nil {
		t.Fatal(err)
	}
	return
}

// A clean installation: every migration from the first, and the columns are there as designed.
func TestP21AttemptMigrationOnAFreshDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := isolatedDB(t, ctx, fmt.Sprintf("mig_p21_fresh_%d", time.Now().UnixNano()))
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if got := p21AttemptShape(t, ctx, db); got != p21AttemptColumns {
		t.Fatalf("columns %s", got)
	}
	var applied int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE name=$1`, p21AttemptMigration).Scan(&applied); err != nil || applied != 1 {
		t.Fatalf("recorded %d times (err %v)", applied, err)
	}
}

// The upgrade on a database with journal rows of the older binaries: no row is rewritten (same
// row versions, same file), no index or constraint changes, every new column is NULL on every
// old row, a second start changes nothing, and the older binaries' statements work unchanged on
// the upgraded schema (the rollback case: old readers and writers).
func TestP21AttemptMigrationUpgradeKeepsRowsAndOldStatements(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := p21Before(t, ctx, "upgrade")
	if got := p21AttemptShape(t, ctx, db); got != "" {
		t.Fatalf("before the migration the columns must not exist: %s", got)
	}
	rows, indexes, constraints, file := p21Picture(t, ctx, db)
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if got := p21AttemptShape(t, ctx, db); got != p21AttemptColumns {
		t.Fatalf("columns %s", got)
	}
	r2, i2, c2, f2 := p21Picture(t, ctx, db)
	if r2 != rows || i2 != indexes || c2 != constraints || f2 != file {
		t.Fatalf("the migration changed existing rows, indexes, constraints or the table file:\n rows %v\n indexes %v\n constraints %v\n file %v", r2 == rows, i2 == indexes, c2 == constraints, f2 == file)
	}
	var total, withAttempt int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*), COUNT(*) FILTER (WHERE attempt_nonce IS NOT NULL OR attempt_aware IS NOT NULL OR attempt_at IS NOT NULL) FROM discord_feed_cards`).Scan(&total, &withAttempt); err != nil || total != 400 || withAttempt != 0 {
		t.Fatalf("%d rows, %d with attempt data (err %v): want 400 and 0", total, withAttempt, err)
	}
	// Repeated startup.
	for i := 0; i < 2; i++ {
		if err := db.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	r3, _, _, f3 := p21Picture(t, ctx, db)
	if r3 != rows || f3 != file {
		t.Fatal("a repeated start changed the rows")
	}
	// The older binaries on the upgraded schema.
	at := time.Now().UTC()
	if _, err := db.Pool.Exec(ctx, p21OldCardInsert, "KILLFEED:7", "nonce-old-writer", []byte(`{"title":"old"}`), at, at); err != nil {
		t.Fatalf("old insert: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, p21OldMarkPosted, "KILLFEED:7", "nonce-300", "c", "m-old", at); err != nil {
		t.Fatalf("old mark posted: %v", err)
	}
	old, err := db.Pool.Query(ctx, p21OldCardOpen, "KILLFEED:7")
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
	var aware *bool
	if err := db.Pool.QueryRow(ctx, `SELECT attempt_aware FROM discord_feed_cards WHERE nonce='nonce-old-writer'`).Scan(&aware); err != nil || aware != nil {
		t.Fatalf("a row written by an older binary must carry NULL attempt_aware (err %v)", err)
	}
}

// Two instances start together on the database before the migration: both finish, the migration
// is applied once.
func TestP21AttemptMigrationConcurrentStarts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := p21Before(t, ctx, "concurrent")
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
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE name=$1`, p21AttemptMigration).Scan(&applied); err != nil || applied != 1 {
		t.Fatalf("recorded %d times (err %v)", applied, err)
	}
	if got := p21AttemptShape(t, ctx, db); got != p21AttemptColumns {
		t.Fatalf("columns %s", got)
	}
}

// The lock budget. While a long transaction holds the table, the migration does not queue behind
// it for ever (which would hold back every reader and writer of the journal): it gives up after
// its lock_timeout, changes nothing, and is applied by the next start once the table is free.
// Meanwhile the journal stays readable and writable.
func TestP21AttemptMigrationLockBudget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := p21Before(t, ctx, "lock")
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
	// While the migration waits, an older binary's write and read still go through within the budget.
	time.Sleep(500 * time.Millisecond)
	wbegan := time.Now()
	wctx, wcancel := context.WithTimeout(ctx, 20*time.Second)
	_, werr := db.Pool.Exec(wctx, p21OldCardInsert, "KILLFEED:7", "nonce-during-wait", []byte(`{"title":"w"}`), began, began)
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
	if got := p21AttemptShape(t, ctx, db); got != "" {
		t.Fatalf("a failed migration left columns: %s", got)
	}
	var applied int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE name=$1`, p21AttemptMigration).Scan(&applied); err != nil || applied != 0 {
		t.Fatalf("a failed migration was recorded %d times (err %v)", applied, err)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("the next start: %v", err)
	}
	if got := p21AttemptShape(t, ctx, db); got != p21AttemptColumns {
		t.Fatalf("columns %s", got)
	}
}
