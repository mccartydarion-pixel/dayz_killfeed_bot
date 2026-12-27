//go:build integration

package database

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// traceTestDB connects with a two-connection pool and a 100 ms slow threshold, tagged with an
// application_name so the test can count exactly its own backends.
func traceTestDB(t *testing.T, appName string) (*DB, string) {
	t.Helper()
	url := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if url == "" {
		if os.Getenv("REQUIRE_INTEGRATION_DB") == "1" {
			t.Fatal("TEST_DATABASE_URL is required for integration suite")
		}
		t.Skip("TEST_DATABASE_URL is not set")
	}
	if os.Getenv("ALLOW_INTEGRATION_DB_TESTS") != "true" {
		t.Fatal("set ALLOW_INTEGRATION_DB_TESTS=true for an explicit non-production integration database")
	}
	t.Setenv("DATABASE_MAX_CONNS", "2")
	t.Setenv("DATABASE_MIN_CONNS", "1")
	t.Setenv("SLOW_QUERY_THRESHOLD_MS", "100")
	t.Setenv("DB_LOCK_WAIT_SAMPLING", "")
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	db, err := Connect(ctx, url+sep+"application_name="+appName)
	if err != nil {
		t.Fatal(err)
	}
	return db, url
}

func backendsNamed(t *testing.T, url, appName string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var n int
	if err := conn.QueryRow(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE application_name=$1`, appName).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// One incident, three different causes, each reported as itself: a transaction that holds a lock
// while it sits idle, a statement that waits for that lock, and a caller that waits for a pooled
// connection because both are in use.
func TestTracerSeparatesPoolWaitLockWaitAndTransactionTime(t *testing.T) {
	const appName = "p22_trace_separate"
	db, url := traceTestDB(t, appName)
	closed := false
	defer func() {
		if !closed {
			db.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const lockKey = int64(2202260601)
	const hold = 1200 * time.Millisecond

	out := captureLogs(t, slog.LevelInfo, func() {
		holding := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, 3)
		wg.Add(3)
		go func() { // A: takes the lock inside a transaction, then does nothing for a while.
			defer wg.Done()
			tx, err := db.Pool.Begin(WithOperation(ctx, "test.holder"))
			if err != nil {
				close(holding)
				errs <- err
				return
			}
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey); err != nil {
				close(holding)
				errs <- err
				return
			}
			close(holding)
			time.Sleep(hold)
			errs <- tx.Commit(ctx)
		}()
		go func() { // B: one statement, blocked on A's lock.
			defer wg.Done()
			<-holding
			tx, err := db.Pool.Begin(ctx)
			if err != nil {
				errs <- err
				return
			}
			defer func() { _ = tx.Rollback(ctx) }()
			_, err = tx.Exec(WithOperation(ctx, "test.waiter"), `SELECT pg_advisory_xact_lock($1)`, lockKey)
			errs <- err
		}()
		go func() { // C: needs a connection while A and B hold both.
			defer wg.Done()
			<-holding
			time.Sleep(200 * time.Millisecond)
			var one int
			errs <- db.Pool.QueryRow(WithOperation(ctx, "test.queued"), `SELECT 1`).Scan(&one)
		}()
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Errorf("worker: %v", err)
			}
		}
	})

	line := func(needles ...string) string {
		for _, l := range strings.Split(out, "\n") {
			ok := true
			for _, n := range needles {
				ok = ok && strings.Contains(l, n)
			}
			if ok {
				return l
			}
		}
		return ""
	}
	if l := line("event=slow_query", "caller=test.waiter"); l == "" || !strings.Contains(l, "lock_wait_sampled_ms=") || !strings.Contains(l, "lock_wait_event=advisory") || !strings.Contains(l, "in_tx=true") {
		t.Errorf("the blocked statement must be reported as a lock wait, got line %q in:\n%s", l, out)
	}
	if l := line("event=slow_acquire", "caller=test.queued"); l == "" || !strings.Contains(l, "pool_saturated=true") || !strings.Contains(l, "max_conns=2") {
		t.Errorf("the queued caller must be reported as a pool wait, got line %q in:\n%s", l, out)
	}
	if l := line("event=slow_query", "caller=test.queued"); l != "" {
		t.Errorf("SELECT 1 was fast once it had a connection; the pool wait must not be reported as a slow query: %s", l)
	}
	if l := line("event=slow_transaction", "outcome=commit"); l == "" || !strings.Contains(l, "statements=1") || !strings.Contains(l, "idle_in_tx_ms=") {
		t.Errorf("the holder must be reported as a slow transaction, got line %q in:\n%s", l, out)
	}

	st := db.TraceStats()
	if !st.LockSampling {
		t.Error("the sampler should be running")
	}
	if st.AcquireSlow < 1 || st.AcquireMaxMS < 300 {
		t.Errorf("acquire wait not measured: %+v", st)
	}
	if st.LockWaitStatements < 1 || st.LockWaitSampledMS < float64(lockSampleInterval.Milliseconds()) || st.LockProbes < 1 || st.LockProbeErrors != 0 {
		t.Errorf("lock wait not sampled: %+v", st)
	}
	// A's transaction was open for the hold and idle for nearly all of it.
	if st.TxSlow < 1 || st.TxMaxMS < float64(hold.Milliseconds()) || st.TxIdleMS < float64(hold.Milliseconds())*0.6 || st.TxAbandoned != 0 {
		t.Errorf("transaction time not measured: %+v", st)
	}
	var sawQueued bool
	for _, g := range db.QueryGroups(0) {
		if g.SQL == "SELECT ?" {
			sawQueued = true
			if g.Slow != 0 || g.AcquireWaitMS < 300 {
				t.Errorf("SELECT 1: expected no slow statement and the pool wait recorded beside it, got %+v", g)
			}
		}
	}
	if !sawQueued {
		t.Error("no group for SELECT 1")
	}
	if ext, ok := db.ExtendedPoolStats(); !ok || ext.AcquiredConns != 0 || ext.EmptyAcquireCount < 1 || ext.EmptyAcquireWaitTime <= 0 {
		t.Errorf("pool should be idle again with the empty acquire counted: %+v", ext)
	}

	// The sampler opened one connection of its own; Close ends the sampler and every backend.
	if n := backendsNamed(t, url, appName); n < 2 {
		t.Errorf("expected the pool's and the sampler's backends while open, got %d", n)
	}
	db.Close()
	closed = true
	if db.TraceStats().LockSampling {
		t.Error("Close must stop the sampler")
	}
	deadline := time.Now().Add(5 * time.Second)
	for backendsNamed(t, url, appName) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d backend(s) still connected after Close", backendsNamed(t, url, appName))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// One transaction: a fast statement, a slow batch, a slow statement, idle time, COMMIT. The parts
// are reported apart, the batch counts once, and the transaction's line says how much of its time
// the two slow_query lines already carry and does not blame one statement for all of it.
func TestP23TransactionLineSeparatesItsPartsFromReportedStatements(t *testing.T) {
	db, _ := traceTestDB(t, "p23_trace_parts")
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out := captureLogs(t, slog.LevelInfo, func() {
		tx, err := db.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		// Nothing here writes, so the speed of the disk is not part of the test.
		b := &pgx.Batch{}
		b.Queue(`SELECT g FROM generate_series(1,3) g`)
		b.Queue(`SELECT 4 FROM pg_sleep(0.3)`)
		if err := tx.SendBatch(ctx, b).Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT pg_sleep(0.15)`); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	})
	field := func(line, key string) int {
		_, rest, ok := strings.Cut(line, " "+key+"=")
		if !ok {
			t.Fatalf("no %s in %q", key, line)
		}
		v, _, _ := strings.Cut(rest, " ")
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			t.Fatalf("%s=%q in %q", key, v, line)
		}
		return n
	}
	var batch, txLine string
	slow := 0
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "event=slow_query") {
			slow++
			if strings.Contains(l, "batch_size=") {
				batch = l
			}
		}
		if strings.Contains(l, "event=slow_transaction") {
			txLine = l
		}
	}
	if slow != 2 || batch == "" || txLine == "" {
		t.Fatalf("expected two slow statements and one slow transaction:\n%s", out)
	}
	if field(batch, "batch_size") != 2 || field(batch, "rows") != 4 || field(batch, "first_result_ms") > field(batch, "duration_ms") {
		t.Errorf("batch line: %s", batch)
	}
	if !strings.Contains(txLine, `op="batch select generate_series"`) || field(txLine, "statements") != 2 {
		t.Errorf("the transaction is named after its slowest statement: %s", txLine)
	}
	total, op, reported, idle := field(txLine, "duration_ms"), field(txLine, "op_ms"), field(txLine, "in_slow_query_ms"), field(txLine, "idle_in_tx_ms")
	if op < 290 || op > total-190 || reported < op+140 || reported > total-40 || idle < 45 {
		t.Errorf("parts: total=%d op=%d reported=%d idle=%d", total, op, reported, idle)
	}
	// end_ms is left out while COMMIT takes less than a millisecond, as it does here on an idle disk.
	if strings.Contains(txLine, " end_ms=") && field(txLine, "end_ms") > total {
		t.Errorf("end_ms: %s", txLine)
	}
	if st := db.TraceStats(); st.TxSlow != 1 || st.TxSlowOverlapping != 1 {
		t.Errorf("outside its reported statements the transaction was fast: %+v", st)
	}
}

// A batch whose arguments cannot be encoded fails inside SendBatch, and pgx ends its trace twice.
func TestP23BatchThatFailsToEncodeCountsOnce(t *testing.T) {
	db, _ := traceTestDB(t, "p23_trace_encode")
	defer db.Close()
	ctx := context.Background()
	before := db.QueryStats().Total
	b := &pgx.Batch{}
	b.Queue(`SELECT $1::int`, "not a number")
	if err := db.Pool.SendBatch(ctx, b).Close(); err == nil {
		t.Fatal("expected an encoding error")
	}
	if n := db.QueryStats().Total - before; n != 1 {
		t.Fatalf("one batch was counted %d times", n)
	}
}

// A caller whose context ends while it waits for a connection gets its error, is counted as a
// failed acquire, and leaves the pool usable with nothing checked out.
func TestTracerCountsACancelledAcquireAndThePoolRecovers(t *testing.T) {
	db, _ := traceTestDB(t, "p22_trace_cancel")
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	a, err := db.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, err := db.Pool.Acquire(ctx)
	if err != nil {
		a.Release()
		t.Fatal(err)
	}
	out := captureLogs(t, slog.LevelInfo, func() {
		waitCtx, stop := context.WithTimeout(WithOperation(ctx, "test.cancelled"), 300*time.Millisecond)
		defer stop()
		var one int
		err := db.Pool.QueryRow(waitCtx, `SELECT 1`).Scan(&one)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("expected the caller's deadline, got %v", err)
		}
	})
	a.Release()
	b.Release()
	if !strings.Contains(out, "event=slow_acquire") || !strings.Contains(out, "outcome=deadline_exceeded") || !strings.Contains(out, "pool_saturated=true") {
		t.Errorf("expected a slow_acquire warning with the deadline outcome, got:\n%s", out)
	}
	if strings.Contains(out, "event=slow_query") {
		t.Errorf("no statement ran, so none may be reported slow:\n%s", out)
	}
	st := db.TraceStats()
	if st.AcquireFailed != 1 {
		t.Errorf("expected one failed acquire, got %+v", st)
	}
	var one int
	if err := db.Pool.QueryRow(ctx, `SELECT 1`).Scan(&one); err != nil || one != 1 {
		t.Fatalf("pool must still work after the cancelled acquire: %v", err)
	}
	if ext, _ := db.ExtendedPoolStats(); ext.AcquiredConns != 0 || ext.CanceledAcquireCount < 1 {
		t.Errorf("nothing may stay checked out, and the cancelled acquire is counted: %+v", ext)
	}
	db.tracer.mu.Lock()
	tracked := len(db.tracer.conns)
	db.tracer.mu.Unlock()
	if tracked != 0 {
		t.Errorf("no connection is checked out, so none may be tracked: %d", tracked)
	}
}

// DB_LOCK_WAIT_SAMPLING=off: no sampler goroutine, no extra connection, timing unaffected.
func TestLockSamplingCanBeTurnedOff(t *testing.T) {
	const appName = "p22_trace_off"
	url := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	db, _ := traceTestDB(t, appName)
	db.Close()
	t.Setenv("DB_LOCK_WAIT_SAMPLING", "off")
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	off, err := Connect(ctx, url+sep+"application_name="+appName)
	if err != nil {
		t.Fatal(err)
	}
	defer off.Close()
	if off.stopSampler != nil || off.TraceStats().LockSampling {
		t.Fatal("sampling is off: no sampler may be started")
	}
	var one int
	if err := off.Pool.QueryRow(ctx, `SELECT 1`).Scan(&one); err != nil {
		t.Fatal(err)
	}
	if st := off.QueryStats(); st.Total < 1 {
		t.Fatalf("statements are still timed: %+v", st)
	}
}
