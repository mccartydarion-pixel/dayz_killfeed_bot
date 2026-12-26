package database

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestNormalizeSQLRemovesValuesAndCollapsesLists(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"whitespace and comment", "SELECT id -- the owner's row\n  FROM kills\n WHERE guild_id = $1", "SELECT id FROM kills WHERE guild_id = $?"},
		{"string literal", "SELECT 1 FROM app_users WHERE email = 'person@example.com' AND note = 'it''s'", "SELECT ? FROM app_users WHERE email = ? AND note = ?"},
		{"numeric literal keeps identifiers", "SELECT a1, float8(x) FROM t2 LIMIT 5000 OFFSET 12.5", "SELECT a1, float8(x) FROM t2 LIMIT ? OFFSET ?"},
		{"placeholder list", "SELECT * FROM t WHERE id IN ($1, $2,$3 , $4) AND g = $5", "SELECT * FROM t WHERE id IN ($?) AND g = $?"},
		{"literal list", "SELECT * FROM t WHERE c IN ('a', 'b', 'c')", "SELECT * FROM t WHERE c IN (?)"},
		{"casts are kept apart", "SELECT $1::timestamptz - interval '5 minutes', $2::int", "SELECT $?::timestamptz - interval ?, $?::int"},
	}
	for _, c := range cases {
		if got := normalizeSQL(c.in); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
	// A statement built with a different number of placeholders is the same statement.
	if a, b := normalizeSQL("DELETE FROM t WHERE id IN ($1,$2)"), normalizeSQL("DELETE FROM t WHERE id IN ($1,$2,$3,$4,$5)"); a != b {
		t.Fatalf("IN lists of different length must share a fingerprint: %q vs %q", a, b)
	}
}

func TestOperationLabelNamesVerbAndTable(t *testing.T) {
	cases := map[string]string{
		"SELECT COUNT(*), MAX(last_observed_at) FROM player_server_activity WHERE guild_id=$1":            "select player_server_activity",
		"UPDATE map_rotation_settings SET lease_owner=$2 WHERE installation_id=$1":                        "update map_rotation_settings",
		"INSERT INTO live_sync_records(server_id) VALUES($1)":                                             "insert live_sync_records",
		"DELETE FROM discord_feed_cards WHERE enqueued_at < $1":                                           "delete discord_feed_cards",
		"WITH claimed AS (UPDATE shop_auto_delivery_settings s SET lease_owner=$2) SELECT * FROM claimed": "update shop_auto_delivery_settings",
		"WITH c AS (SELECT 1 FROM live_sync_server_clock) SELECT COUNT(*) FROM c":                         "select live_sync_server_clock",
		"SELECT x FROM (SELECT y FROM installations) l":                                                   "select installations",
		"begin":  "begin",
		"commit": "commit",
		"":       "empty",
	}
	for sql, want := range cases {
		if got := operationLabel(normalizeSQL(sql)); got != want {
			t.Errorf("%q: got %q want %q", sql, got, want)
		}
	}
}

func traced(tracer *queryTracer, sql string, ago time.Duration) context.Context {
	return context.WithValue(context.Background(), traceCtxKey{}, traceStart{at: time.Now().Add(-ago), sql: sql})
}

func TestQueryTracerGroupsByFingerprintNotByValue(t *testing.T) {
	tracer := newQueryTracer(50)
	for i := 0; i < 5; i++ {
		// Same statement, a different embedded literal each time.
		tracer.TraceQueryEnd(traced(tracer, fmt.Sprintf("SELECT * FROM kills WHERE guild_id = %d AND weapon = 'w%d'", i, i), 0), nil, pgx.TraceQueryEndData{})
	}
	tracer.TraceQueryEnd(traced(tracer, "SELECT * FROM deaths WHERE guild_id = $1", 80*time.Millisecond), nil, pgx.TraceQueryEndData{})
	groups := tracer.queryGroups(0)
	if len(groups) != 2 {
		t.Fatalf("expected 2 groups, got %d: %+v", len(groups), groups)
	}
	// The group with a slow statement sorts first.
	if groups[0].Op != "select deaths" || groups[0].Count != 1 || groups[0].Slow != 1 || groups[0].MaxMS < 80 {
		t.Fatalf("unexpected slow group: %+v", groups[0])
	}
	if groups[1].Op != "select kills" || groups[1].Count != 5 || groups[1].Slow != 0 {
		t.Fatalf("unexpected fast group: %+v", groups[1])
	}
	if strings.Contains(groups[1].SQL, "w3") || strings.ContainsAny(groups[1].SQL, "01234") {
		t.Fatalf("a group's SQL must carry no value: %q", groups[1].SQL)
	}
}

func TestQueryTracerSlowWarningCarriesGroupAndNoLiteral(t *testing.T) {
	tracer := newQueryTracer(50)
	ctx := WithOperation(traced(tracer, "SELECT * FROM app_users WHERE session_token = 'tok_live_abcdef' AND id = 42", time.Second), "test.caller")
	out := captureLogs(t, slog.LevelDebug, func() {
		tracer.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{})
	})
	for _, want := range []string{"level=WARN", "event=slow_query", `op="select app_users"`, "fingerprint=", "caller=test.caller", "threshold_ms=50"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in the warning, got: %s", want, out)
		}
	}
	if strings.Contains(out, "tok_live_abcdef") || strings.Contains(out, "id = 42") || !strings.Contains(out, "session_token = ? AND id = ?") {
		t.Fatalf("a literal written into the SQL must not be logged, got: %s", out)
	}
}

func TestQueryTracerGroupTableIsBounded(t *testing.T) {
	tracer := newQueryTracer(50)
	for i := 0; i < maxQueryGroups+40; i++ {
		tracer.TraceQueryEnd(traced(tracer, fmt.Sprintf("SELECT c FROM table_%c%c%c", 'a'+i%26, 'a'+(i/26)%26, 'a'+(i/676)%26), 0), nil, pgx.TraceQueryEndData{})
	}
	st := tracer.traceStats()
	if st.Groups != maxQueryGroups {
		t.Fatalf("expected the table capped at %d groups, got %d", maxQueryGroups, st.Groups)
	}
	if st.GroupOverflow != 40 {
		t.Fatalf("expected 40 statements counted as overflow, got %d", st.GroupOverflow)
	}
	groups := tracer.queryGroups(0)
	var other *QueryGroupStats
	for i := range groups {
		if groups[i].Fingerprint == "other" {
			other = &groups[i]
		}
	}
	if other == nil || other.Count != 40 {
		t.Fatalf("expected an \"other\" group holding the 40 overflow statements, got %+v", other)
	}
	if got := tracer.stats().Total; got != int64(maxQueryGroups+40) {
		t.Fatalf("every statement still counts in the total, got %d", got)
	}
	// The raw-text cache is bounded too.
	for i := 0; i < maxRawSQLCache+100; i++ {
		tracer.TraceQueryEnd(traced(tracer, fmt.Sprintf("SELECT c FROM kills WHERE id = %d", i), 0), nil, pgx.TraceQueryEndData{})
	}
	tracer.mu.Lock()
	raw := len(tracer.raw)
	tracer.mu.Unlock()
	if raw > maxRawSQLCache {
		t.Fatalf("raw SQL cache grew to %d, cap is %d", raw, maxRawSQLCache)
	}
}

func TestQueryTracerTimesABatchAsOneStatement(t *testing.T) {
	tracer := newQueryTracer(50)
	batch := &pgx.Batch{}
	for i := 0; i < 3; i++ {
		batch.Queue("INSERT INTO live_sync_records(server_id, event_id) VALUES($1, $2)", 1, "e")
	}
	ctx := tracer.TraceBatchStart(context.Background(), nil, pgx.TraceBatchStartData{Batch: batch})
	start := ctx.Value(traceCtxKey{}).(traceStart)
	start.at = start.at.Add(-200 * time.Millisecond)
	ctx = context.WithValue(ctx, traceCtxKey{}, start)
	out := captureLogs(t, slog.LevelDebug, func() {
		tracer.TraceBatchQuery(ctx, nil, pgx.TraceBatchQueryData{})
		tracer.TraceBatchEnd(ctx, nil, pgx.TraceBatchEndData{})
	})
	if !strings.Contains(out, "event=slow_query") || !strings.Contains(out, `op="batch insert live_sync_records"`) || !strings.Contains(out, "batch_size=3") {
		t.Fatalf("expected one slow batch warning, got: %s", out)
	}
	if st := tracer.stats(); st.Total != 1 || st.Slow != 1 {
		t.Fatalf("a batch counts once, got %+v", st)
	}
}

func TestAcquireTracerSeparatesPoolWaitFromStatementTime(t *testing.T) {
	tracer := newQueryTracer(50)
	fast := tracer.TraceAcquireStart(context.Background(), nil, pgxpool.TraceAcquireStartData{})
	slowWait := context.WithValue(WithOperation(context.Background(), "test.pool"), acquireCtxKey{}, time.Now().Add(-300*time.Millisecond))
	out := captureLogs(t, slog.LevelDebug, func() {
		tracer.TraceAcquireEnd(fast, nil, pgxpool.TraceAcquireEndData{})
		tracer.TraceAcquireEnd(slowWait, nil, pgxpool.TraceAcquireEndData{Err: context.DeadlineExceeded})
	})
	if strings.Count(out, "event=slow_acquire") != 1 || !strings.Contains(out, "outcome=deadline_exceeded") || !strings.Contains(out, "caller=test.pool") {
		t.Fatalf("expected exactly one slow_acquire warning for the acquire that waited, got: %s", out)
	}
	if strings.Contains(out, "slow_query") {
		t.Fatalf("a pool wait is not a slow query: %s", out)
	}
	st := tracer.traceStats()
	if st.AcquireTotal != 2 || st.AcquireSlow != 1 || st.AcquireFailed != 1 || st.AcquireMaxMS < 300 {
		t.Fatalf("unexpected acquire stats: %+v", st)
	}
	if qs := tracer.stats(); qs.Total != 0 || qs.Slow != 0 {
		t.Fatalf("acquires must not count as statements: %+v", qs)
	}
	// An end without a start is ignored.
	tracer.TraceAcquireEnd(context.Background(), nil, pgxpool.TraceAcquireEndData{})
	if got := tracer.traceStats().AcquireTotal; got != 2 {
		t.Fatalf("got %d", got)
	}
}

func TestLockSamplerProbesOnlyWhileAStatementIsSlow(t *testing.T) {
	tracer := newQueryTracer(50)
	now := time.Now()
	connA, connB, connC := new(pgx.Conn), new(pgx.Conn), new(pgx.Conn)
	tracer.conns[connA] = &connTrace{pid: 11, stmtStart: now.Add(-time.Second)}      // slow and waiting on a lock
	tracer.conns[connB] = &connTrace{pid: 12, stmtStart: now.Add(-time.Second)}      // slow, working
	tracer.conns[connC] = &connTrace{pid: 13, stmtStart: now.Add(-time.Millisecond)} // just started
	tracer.conns[new(pgx.Conn)] = &connTrace{pid: 14}                                // idle
	var asked [][]uint32
	probe := func(_ context.Context, pids []uint32) (map[uint32]string, error) {
		asked = append(asked, pids)
		// 13 is reported waiting too, but it was not among the PIDs asked about: ignored.
		return map[uint32]string{11: "transactionid", 13: "tuple"}, nil
	}
	for i := 0; i < 3; i++ {
		if probed, err := tracer.sampleLockWaits(context.Background(), now, probe); !probed || err != nil {
			t.Fatalf("round %d: probed=%v err=%v", i, probed, err)
		}
	}
	if len(asked) != 3 || len(asked[0]) != 2 {
		t.Fatalf("expected 3 probes about the 2 slow statements, got %v", asked)
	}
	if got := tracer.conns[connA]; got.lockSamples != 3 || got.lockEvent != "transactionid" {
		t.Fatalf("waiting statement: %+v", got)
	}
	if tracer.conns[connB].lockSamples != 0 || tracer.conns[connC].lockSamples != 0 {
		t.Fatalf("only the statement seen waiting is marked: B=%+v C=%+v", tracer.conns[connB], tracer.conns[connC])
	}

	// Nothing slow in flight: no probe at all (the sampler costs nothing while the database is fast).
	idle := newQueryTracer(50)
	idle.conns[new(pgx.Conn)] = &connTrace{pid: 21, stmtStart: now.Add(-10 * time.Millisecond)}
	probed, err := idle.sampleLockWaits(context.Background(), now, func(context.Context, []uint32) (map[uint32]string, error) {
		t.Fatal("probe must not run")
		return nil, nil
	})
	if probed || err != nil || idle.traceStats().LockProbes != 0 {
		t.Fatalf("probed=%v err=%v", probed, err)
	}

	// A failing probe is counted and never marks anything.
	failing := newQueryTracer(50)
	failing.conns[connA] = &connTrace{pid: 31, stmtStart: now.Add(-time.Second)}
	if _, err := failing.sampleLockWaits(context.Background(), now, func(context.Context, []uint32) (map[uint32]string, error) {
		return nil, errors.New("connection refused")
	}); err == nil {
		t.Fatal("expected the probe error")
	}
	if st := failing.traceStats(); st.LockProbes != 1 || st.LockProbeErrors != 1 || failing.conns[connA].lockSamples != 0 {
		t.Fatalf("unexpected: %+v", st)
	}
}

func TestReleaseForgetsConnectionState(t *testing.T) {
	tracer := newQueryTracer(50)
	conn := new(pgx.Conn)
	tracer.conns[conn] = &connTrace{pid: 7}
	tracer.TraceRelease(nil, pgxpool.TraceReleaseData{Conn: conn})
	tracer.TraceRelease(nil, pgxpool.TraceReleaseData{}) // no connection: ignored
	if len(tracer.conns) != 0 {
		t.Fatalf("connection state must be dropped on release, have %d", len(tracer.conns))
	}
	// A transaction still open at release was never finished: counted as abandoned, and reported
	// once it has been open for the slow threshold.
	tracer.conns[conn] = &connTrace{pid: 7, txStart: time.Now().Add(-time.Second), txStatements: 2, txStatementDur: 100 * time.Millisecond}
	out := captureLogs(t, slog.LevelDebug, func() {
		tracer.TraceRelease(nil, pgxpool.TraceReleaseData{Conn: conn})
	})
	if !strings.Contains(out, "event=slow_transaction") || !strings.Contains(out, "outcome=abandoned") || !strings.Contains(out, "statements=2") {
		t.Fatalf("expected an abandoned slow_transaction warning, got: %s", out)
	}
	st := tracer.traceStats()
	if st.TxTotal != 1 || st.TxSlow != 1 || st.TxAbandoned != 1 || st.TxIdleMS < 800 {
		t.Fatalf("unexpected transaction stats: %+v", st)
	}
}
