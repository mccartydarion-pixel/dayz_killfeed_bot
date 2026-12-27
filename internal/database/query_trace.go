package database

import (
	"context"
	"errors"
	"hash/fnv"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Phase 2.2 query instrumentation (docs/PERFORMANCE.md "What a slow-query warning measures").
//
// The tracer times five different things and keeps them apart, because a "slow query" line alone
// cannot say which one was slow:
//
//   - connection acquisition: the wait for a pooled connection (TraceAcquireStart/End). It covers
//     waiting for a free connection, opening a new one and the liveness ping of an idle one. It was
//     not measured at all before, so a saturated pool never produced a warning.
//   - pool saturation: an acquire that waited is reported with the pool's own counts (acquired,
//     idle, max) at the moment it got its connection.
//   - statement time: from the statement being sent until its result is fully read
//     (TraceQueryStart/End, and TraceBatchStart/End for a batch). For a Query this ends when the
//     rows are closed, so it includes the caller's own row handling. It also includes any time the
//     server spent waiting for a lock. For a batch it also includes encoding every argument of every
//     queued statement and sending them (pgx starts the callback before it encodes); the time to the
//     first result is kept apart for that reason.
//   - lock waits: a sampler (lock_sampler.go) asks pg_stat_activity which of this process's
//     statements that have been running for a while are waiting on a lock. The result is a sampled
//     lower bound, reported beside the statement time, never subtracted from it.
//   - transaction duration: from BEGIN until COMMIT/ROLLBACK, with the part spent inside
//     statements and the part the connection sat idle in the transaction (the application working,
//     or doing external I/O, while it holds the connection and its row locks). A slow statement
//     inside a slow transaction is the same delay seen twice: the transaction's line says how much
//     of its time its own statements' slow_query lines already reported.
//
// Statements are grouped by a normalized fingerprint (literals and placeholder lists removed) and a
// short operation label ("select live_sync_records"). The number of groups is bounded.
//
// Only SQL text is ever kept or logged, never an argument value, and literals written into the SQL
// are replaced before it is logged.

const (
	maxLoggedSQLLen = 300
	// maxQueryGroups bounds the fingerprint table; further fingerprints share one "other" group.
	maxQueryGroups = 256
	// maxRawSQLCache bounds the SQL-text-to-group cache. Beyond it a statement is normalized on
	// every call instead of being remembered.
	maxRawSQLCache = 2048
	// maxTrackedConns bounds the per-connection state for connections that did not come through
	// Acquire (a pool has at most MaxConns of the others).
	maxTrackedConns = 1024
)

type queryTracer struct {
	slowThreshold time.Duration

	total, slow   atomic.Int64
	totalDuration atomic.Int64 // nanoseconds; QueryStats derives the average from this

	acquireTotal, acquireSlow, acquireFailed atomic.Int64
	acquireWait, acquireMax                  atomic.Int64 // nanoseconds

	txTotal, txSlow, txAbandoned atomic.Int64
	txSlowOverlapping            atomic.Int64
	txDuration, txMax, txIdle    atomic.Int64 // nanoseconds

	lockWaitStatements, lockWaitSampled atomic.Int64 // statements seen waiting; sampled nanoseconds
	lockProbes, lockProbeErrors         atomic.Int64
	lockSampling                        atomic.Bool
	groupOverflow                       atomic.Int64

	mu     sync.Mutex
	conns  map[*pgx.Conn]*connTrace
	raw    map[rawSQLKey]*queryGroup
	groups map[uint64]*queryGroup
	other  *queryGroup
}

func newQueryTracer(thresholdMS int) *queryTracer {
	if thresholdMS <= 0 {
		thresholdMS = DefaultSlowQueryThresholdMS
	}
	return &queryTracer{
		slowThreshold: time.Duration(thresholdMS) * time.Millisecond,
		conns:         map[*pgx.Conn]*connTrace{},
		raw:           map[rawSQLKey]*queryGroup{},
		groups:        map[uint64]*queryGroup{},
	}
}

// connTrace is what the tracer knows about one connection. Guarded by queryTracer.mu.
type connTrace struct {
	pid         uint32
	acquireWait time.Duration // handed to the first statement after the acquire

	// The statement in flight (stmtStart zero = none).
	stmtStart   time.Time
	lockSamples int
	lockEvent   string

	// The open transaction (txStart zero = none).
	txStart        time.Time
	txStatements   int
	txStatementDur time.Duration
	txLockSamples  int
	txGroup        *queryGroup // the slowest statement between BEGIN and COMMIT/ROLLBACK
	txGroupDur     time.Duration
	txReported     time.Duration // time of its statements that each got their own slow_query line
}

type rawSQLKey struct {
	sql   string
	batch bool
}

// queryGroup is the running total for one fingerprint. Guarded by queryTracer.mu.
type queryGroup struct {
	fingerprint string
	op          string
	sql         string // normalized and bounded
	count, slow int64
	total, max  time.Duration
	acquireWait time.Duration
	lockSamples int64
}

type traceCtxKey struct{}

type traceStart struct {
	at          time.Time
	sql         string
	batch       int // statements in the batch; 0 for a single statement
	acquireWait time.Duration
	batched     *batchTrace // nil for a single statement
}

// batchTrace is what the callbacks between a batch's start and end add to it. pgx calls them from
// the goroutine that reads the results.
type batchTrace struct {
	firstResult time.Duration // encoding and sending every statement, and executing the first
	rows        int64
	ended       bool
}

type operationCtxKey struct{}

// WithOperation labels every statement run with ctx with a caller name ("livesync.retention").
// The name is written to slow-statement warnings as caller=. Use a fixed, low-cardinality name:
// never an ID or anything a user typed.
func WithOperation(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, operationCtxKey{}, name)
}

func operationOf(ctx context.Context) string {
	name, _ := ctx.Value(operationCtxKey{}).(string)
	return name
}

// --- statements ----------------------------------------------------------------------------------

func (t *queryTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return t.statementStart(ctx, conn, data.SQL, 0)
}

func (t *queryTracer) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	t.statementEnd(ctx, conn, data.Err, data.CommandTag.RowsAffected())
}

// TraceBatchStart times a whole batch as one statement, grouped by its first query. Batches were
// invisible to the tracer before; the live sync record writer sends one per chunk of log lines.
func (t *queryTracer) TraceBatchStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	sql, n := "", 0
	if data.Batch != nil {
		n = data.Batch.Len()
		if n > 0 {
			sql = data.Batch.QueuedQueries[0].SQL
		}
	}
	if n == 0 {
		n = 1
	}
	return t.statementStart(ctx, conn, sql, n)
}

// TraceBatchQuery runs once per queued statement, when its result has been read.
func (t *queryTracer) TraceBatchQuery(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	start, ok := ctx.Value(traceCtxKey{}).(traceStart)
	if !ok || start.batched == nil {
		return
	}
	if start.batched.firstResult == 0 {
		start.batched.firstResult = time.Since(start.at)
	}
	start.batched.rows += data.CommandTag.RowsAffected()
}

// TraceBatchEnd runs when the batch is closed. pgx also calls it from SendBatch when encoding or
// sending failed, and then again when the caller closes the results: the batch counts once.
func (t *queryTracer) TraceBatchEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceBatchEndData) {
	rows := int64(-1)
	if start, ok := ctx.Value(traceCtxKey{}).(traceStart); ok && start.batched != nil {
		if start.batched.ended {
			return
		}
		start.batched.ended, rows = true, start.batched.rows
	}
	t.statementEnd(ctx, conn, data.Err, rows)
}

func (t *queryTracer) statementStart(ctx context.Context, conn *pgx.Conn, sql string, batch int) context.Context {
	start := traceStart{at: time.Now(), sql: sql, batch: batch}
	if batch > 0 {
		start.batched = &batchTrace{}
	}
	if conn != nil {
		t.mu.Lock()
		if cs := t.connStateLocked(conn); cs != nil {
			start.acquireWait, cs.acquireWait = cs.acquireWait, 0
			cs.stmtStart, cs.lockSamples, cs.lockEvent = start.at, 0, ""
		}
		t.mu.Unlock()
	}
	return context.WithValue(ctx, traceCtxKey{}, start)
}

// connStateLocked returns conn's state, creating it for a connection that did not come through
// Acquire. nil when the table is full.
func (t *queryTracer) connStateLocked(conn *pgx.Conn) *connTrace {
	cs := t.conns[conn]
	if cs == nil {
		if len(t.conns) >= maxTrackedConns {
			return nil
		}
		cs = &connTrace{pid: connPID(conn)}
		t.conns[conn] = cs
	}
	return cs
}

func connPID(conn *pgx.Conn) uint32 {
	if conn == nil || conn.PgConn() == nil {
		return 0
	}
	return conn.PgConn().PID()
}

// connTxStatus is the connection's transaction status after its last statement: 'I' idle, 'T' in
// a transaction, 'E' in a failed transaction. 0 when it cannot be read.
func connTxStatus(conn *pgx.Conn) byte {
	if conn == nil || conn.PgConn() == nil || conn.IsClosed() {
		return 0
	}
	return conn.PgConn().TxStatus()
}

type finishedTx struct {
	duration, statementDur time.Duration
	groupDur, reported     time.Duration
	endDur                 time.Duration // the COMMIT/ROLLBACK itself; 0 when there was none
	statements, lockSmp    int
	group                  *queryGroup
	outcome                string
}

func (t *queryTracer) statementEnd(ctx context.Context, conn *pgx.Conn, err error, rows int64) {
	start, ok := ctx.Value(traceCtxKey{}).(traceStart)
	if !ok {
		return
	}
	now := time.Now()
	duration := now.Sub(start.at)
	t.total.Add(1)
	t.totalDuration.Add(int64(duration))
	isSlow := duration >= t.slowThreshold

	var (
		lockSamples int
		lockEvent   string
		inTx        bool
		done        *finishedTx
	)
	t.mu.Lock()
	g := t.groupLocked(start.sql, start.batch > 0)
	g.count++
	g.total += duration
	g.acquireWait += start.acquireWait
	if duration > g.max {
		g.max = duration
	}
	if isSlow {
		g.slow++
	}
	fingerprint, op, normalized := g.fingerprint, g.op, g.sql
	if cs := t.conns[conn]; conn != nil && cs != nil {
		lockSamples, lockEvent = cs.lockSamples, cs.lockEvent
		cs.stmtStart, cs.lockSamples, cs.lockEvent = time.Time{}, 0, ""
		g.lockSamples += int64(lockSamples)
		status := connTxStatus(conn)
		switch {
		case cs.txStart.IsZero() && (status == 'T' || status == 'E'):
			// This statement opened the transaction (BEGIN, however it was spelled).
			cs.txStart = start.at
			cs.txStatements, cs.txStatementDur, cs.txLockSamples = 0, duration, lockSamples
			cs.txGroup, cs.txGroupDur, cs.txReported = nil, 0, 0
			if isSlow {
				cs.txReported = duration
			}
			inTx = true
		case !cs.txStart.IsZero():
			inTx = true
			cs.txStatementDur += duration
			cs.txLockSamples += lockSamples
			if isSlow {
				cs.txReported += duration
			}
			if status == 'I' || status == 0 {
				outcome := txOutcome(normalized)
				if status == 0 {
					outcome = "connection_lost"
				}
				done = t.finishTxLocked(cs, now, outcome)
				done.endDur = duration
			} else {
				cs.txStatements++
				if cs.txGroup == nil || duration > cs.txGroupDur {
					cs.txGroup, cs.txGroupDur = g, duration
				}
			}
		}
	}
	t.mu.Unlock()

	lockWait := time.Duration(lockSamples) * lockSampleInterval
	if lockWait > duration {
		lockWait = duration
	}
	if lockSamples > 0 {
		t.lockWaitStatements.Add(1)
		t.lockWaitSampled.Add(int64(lockWait))
	}
	if done != nil {
		t.reportTx(ctx, done)
	}

	if isSlow {
		t.slow.Add(1)
		attrs := []any{"event", "slow_query", "duration_ms", duration.Milliseconds(),
			"threshold_ms", t.slowThreshold.Milliseconds(), "sql", normalized, "op", op, "fingerprint", fingerprint}
		if start.batch > 0 {
			attrs = append(attrs, "batch_size", start.batch)
			if rows >= 0 {
				attrs = append(attrs, "rows", rows)
			}
			if start.batched != nil && start.batched.firstResult > 0 {
				attrs = append(attrs, "first_result_ms", start.batched.firstResult.Milliseconds())
			}
		} else if rows >= 0 {
			attrs = append(attrs, "rows", rows)
		}
		if inTx {
			attrs = append(attrs, "in_tx", true)
		}
		if start.acquireWait >= time.Millisecond {
			attrs = append(attrs, "acquire_wait_ms", start.acquireWait.Milliseconds())
		}
		if lockSamples > 0 {
			attrs = append(attrs, "lock_wait_sampled_ms", lockWait.Milliseconds(), "lock_wait_event", lockEvent)
		}
		if caller := operationOf(ctx); caller != "" {
			attrs = append(attrs, "caller", caller)
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			attrs = append(attrs, "pg_code", pgErr.Code)
		}
		slog.Warn("component=database", attrs...)
		return
	}
	if slog.Default().Enabled(ctx, slog.LevelDebug) {
		slog.Debug("component=database", "event", "query", "duration_ms", duration.Milliseconds())
	}
}

func txOutcome(normalizedSQL string) string {
	switch first, _, _ := strings.Cut(strings.ToLower(normalizedSQL), " "); first {
	case "commit", "end":
		return "commit"
	case "rollback", "abort":
		return "rollback"
	}
	return "closed"
}

// finishTxLocked closes cs's transaction record and resets it.
func (t *queryTracer) finishTxLocked(cs *connTrace, now time.Time, outcome string) *finishedTx {
	done := &finishedTx{duration: now.Sub(cs.txStart), statementDur: cs.txStatementDur, statements: cs.txStatements,
		lockSmp: cs.txLockSamples, group: cs.txGroup, groupDur: cs.txGroupDur, reported: cs.txReported, outcome: outcome}
	cs.txStart, cs.txStatements, cs.txStatementDur, cs.txLockSamples = time.Time{}, 0, 0, 0
	cs.txGroup, cs.txGroupDur, cs.txReported = nil, 0, 0
	return done
}

func (t *queryTracer) reportTx(ctx context.Context, tx *finishedTx) {
	t.txTotal.Add(1)
	t.txDuration.Add(int64(tx.duration))
	storeMax(&t.txMax, int64(tx.duration))
	idle := tx.duration - tx.statementDur
	if idle < 0 {
		idle = 0
	}
	t.txIdle.Add(int64(idle))
	if tx.outcome == "abandoned" || tx.outcome == "connection_lost" {
		t.txAbandoned.Add(1)
	}
	if tx.duration < t.slowThreshold {
		return
	}
	t.txSlow.Add(1)
	if tx.duration-tx.reported < t.slowThreshold {
		t.txSlowOverlapping.Add(1)
	}
	attrs := []any{"event", "slow_transaction", "duration_ms", tx.duration.Milliseconds(),
		"threshold_ms", t.slowThreshold.Milliseconds(), "statements", tx.statements,
		"statement_ms", tx.statementDur.Milliseconds(), "idle_in_tx_ms", idle.Milliseconds(), "outcome", tx.outcome}
	if tx.group != nil {
		// A name for the transaction, not its cause: op_ms is that statement's own share.
		attrs = append(attrs, "op", tx.group.op, "op_ms", tx.groupDur.Milliseconds(), "fingerprint", tx.group.fingerprint)
	}
	if tx.endDur > 0 {
		attrs = append(attrs, "end_ms", tx.endDur.Milliseconds())
	}
	if tx.reported > 0 {
		attrs = append(attrs, "in_slow_query_ms", tx.reported.Milliseconds())
	}
	if tx.lockSmp > 0 {
		attrs = append(attrs, "lock_wait_sampled_ms", (time.Duration(tx.lockSmp) * lockSampleInterval).Milliseconds())
	}
	if ctx != nil {
		if caller := operationOf(ctx); caller != "" {
			attrs = append(attrs, "caller", caller)
		}
	}
	slog.Warn("component=database", attrs...)
}

func storeMax(a *atomic.Int64, v int64) {
	for {
		cur := a.Load()
		if v <= cur || a.CompareAndSwap(cur, v) {
			return
		}
	}
}

// --- pool acquisition ----------------------------------------------------------------------------

type acquireCtxKey struct{}

func (t *queryTracer) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	return context.WithValue(ctx, acquireCtxKey{}, time.Now())
}

func (t *queryTracer) TraceAcquireEnd(ctx context.Context, pool *pgxpool.Pool, data pgxpool.TraceAcquireEndData) {
	started, ok := ctx.Value(acquireCtxKey{}).(time.Time)
	if !ok {
		return
	}
	wait := time.Since(started)
	t.acquireTotal.Add(1)
	t.acquireWait.Add(int64(wait))
	storeMax(&t.acquireMax, int64(wait))
	if data.Err != nil {
		t.acquireFailed.Add(1)
	}
	if data.Conn != nil {
		t.mu.Lock()
		cs := t.conns[data.Conn]
		if cs == nil {
			cs = &connTrace{}
			t.conns[data.Conn] = cs
		}
		cs.pid, cs.acquireWait = connPID(data.Conn), wait
		t.mu.Unlock()
	}
	if wait < t.slowThreshold {
		return
	}
	t.acquireSlow.Add(1)
	attrs := []any{"event", "slow_acquire", "wait_ms", wait.Milliseconds(), "threshold_ms", t.slowThreshold.Milliseconds()}
	if pool != nil {
		s := pool.Stat()
		attrs = append(attrs, "acquired_conns", s.AcquiredConns(), "idle_conns", s.IdleConns(),
			"constructing_conns", s.ConstructingConns(), "max_conns", s.MaxConns(),
			"pool_saturated", s.AcquiredConns()+s.ConstructingConns() >= s.MaxConns())
	}
	if data.Err != nil {
		attrs = append(attrs, "outcome", acquireErrorClass(data.Err))
	}
	if caller := operationOf(ctx); caller != "" {
		attrs = append(attrs, "caller", caller)
	}
	slog.Warn("component=database", attrs...)
}

func acquireErrorClass(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	return "error"
}

// TraceRelease forgets the connection's state. A transaction still open here was never committed
// or rolled back (pgxpool destroys such a connection); it is counted as abandoned.
func (t *queryTracer) TraceRelease(_ *pgxpool.Pool, data pgxpool.TraceReleaseData) {
	if data.Conn == nil {
		return
	}
	var done *finishedTx
	t.mu.Lock()
	if cs := t.conns[data.Conn]; cs != nil {
		if !cs.txStart.IsZero() {
			done = t.finishTxLocked(cs, time.Now(), "abandoned")
		}
		delete(t.conns, data.Conn)
	}
	t.mu.Unlock()
	if done != nil {
		t.reportTx(context.Background(), done)
	}
}

// --- grouping ------------------------------------------------------------------------------------

// groupLocked returns the group for a statement's SQL text.
func (t *queryTracer) groupLocked(sql string, batch bool) *queryGroup {
	key := rawSQLKey{sql: sql, batch: batch}
	if g := t.raw[key]; g != nil {
		return g
	}
	normalized := normalizeSQL(sql)
	op := operationLabel(normalized)
	if batch {
		op = "batch " + op
	}
	h := fnv.New64a()
	if batch {
		_, _ = h.Write([]byte("batch\x00"))
	}
	_, _ = h.Write([]byte(normalized))
	id := h.Sum64()
	g := t.groups[id]
	if g == nil {
		if len(t.groups) >= maxQueryGroups {
			t.groupOverflow.Add(1)
			if t.other == nil {
				t.other = &queryGroup{fingerprint: "other", op: "other", sql: "(more than " + strconv.Itoa(maxQueryGroups) + " distinct statements)"}
			}
			return t.other // not cached: the statement keeps counting as overflow
		}
		g = &queryGroup{fingerprint: strconv.FormatUint(id, 16), op: op, sql: boundSQL(normalized)}
		t.groups[id] = g
	}
	if len(t.raw) < maxRawSQLCache {
		t.raw[key] = g
	}
	return g
}

func boundSQL(sql string) string {
	if len(sql) > maxLoggedSQLLen {
		return sql[:maxLoggedSQLLen] + "…"
	}
	return sql
}

// truncateSQL collapses whitespace and bounds the length (the pre-2.2 log form, kept for callers
// that log a statement they wrote themselves).
func truncateSQL(sql string) string {
	return boundSQL(strings.Join(strings.Fields(sql), " "))
}

func isIdentByte(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// normalizeSQL reduces a statement to its shape: whitespace collapsed, "--" comments dropped,
// quoted strings and numeric literals replaced by "?", every "$n" by "$?", and a comma-separated
// run of placeholders by one. Two statements that differ only in values or in the length of an
// IN list get the same result. No value written into the SQL survives.
func normalizeSQL(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	lastToken := "" // the placeholder last written, for collapsing runs
	pendingSpace := false
	emit := func(s string, placeholder bool) {
		if placeholder && lastToken == s {
			// "$?, $?" -> "$?": drop this one when only a comma (and spaces) separates it from the last.
			out := b.String()
			trimmed := strings.TrimRight(out, " ")
			if strings.HasSuffix(trimmed, ",") && strings.HasSuffix(strings.TrimRight(trimmed[:len(trimmed)-1], " "), s) {
				keep := strings.TrimRight(trimmed[:len(trimmed)-1], " ")
				b.Reset()
				b.WriteString(keep)
				pendingSpace = false
				return
			}
		}
		if pendingSpace && b.Len() > 0 {
			b.WriteByte(' ')
		}
		pendingSpace = false
		b.WriteString(s)
		if placeholder {
			lastToken = s
		} else if s != "," {
			lastToken = ""
		}
	}
	for i := 0; i < len(sql); {
		c := sql[i]
		switch {
		case c == ' ' || c == '\n' || c == '\t' || c == '\r':
			pendingSpace = true
			i++
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
			pendingSpace = true
		case c == '\'':
			i++
			for i < len(sql) {
				if sql[i] == '\'' {
					if i+1 < len(sql) && sql[i+1] == '\'' {
						i += 2
						continue
					}
					break
				}
				i++
			}
			i++
			emit("?", true)
		case c == '$' && i+1 < len(sql) && sql[i+1] >= '0' && sql[i+1] <= '9':
			i++
			for i < len(sql) && sql[i] >= '0' && sql[i] <= '9' {
				i++
			}
			emit("$?", true)
		case c >= '0' && c <= '9' && (i == 0 || !isIdentByte(sql[i-1])):
			for i < len(sql) && (sql[i] >= '0' && sql[i] <= '9' || sql[i] == '.') {
				i++
			}
			emit("?", true)
		case isIdentByte(c):
			j := i
			for j < len(sql) && isIdentByte(sql[j]) {
				j++
			}
			emit(sql[i:j], false)
			i = j
		default:
			emit(sql[i:i+1], false)
			i++
		}
	}
	return b.String()
}

// operationLabel is a short low-cardinality name for a normalized statement: its verb and the
// first table it names ("select live_sync_records", "update map_rotation_settings", "begin").
func operationLabel(normalized string) string {
	words := strings.FieldsFunc(strings.ToLower(normalized), func(r rune) bool {
		return !(r == '_' || r == '.' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z')
	})
	if len(words) == 0 {
		return "empty"
	}
	verb := words[0]
	if verb == "with" {
		verb = "select"
		for _, w := range words[1:] {
			if w == "insert" || w == "update" || w == "delete" {
				verb = w
				break
			}
		}
	}
	var before string
	switch verb {
	case "select":
		before = "from"
	case "insert":
		before = "into"
	case "update":
		before = "update"
	case "delete":
		before = "from"
	default:
		return verb
	}
	for i, w := range words {
		if w != before || i+1 >= len(words) {
			continue
		}
		next := words[i+1]
		if next == "select" || next == "only" || next == "lateral" {
			continue // a subquery: the table comes at a later FROM
		}
		return verb + " " + next
	}
	return verb
}

// --- snapshots -----------------------------------------------------------------------------------

func (t *queryTracer) stats() QueryStats {
	total := t.total.Load()
	qs := QueryStats{Total: total, Slow: t.slow.Load()}
	if total > 0 {
		qs.AvgDurationMS = float64(t.totalDuration.Load()) / float64(total) / float64(time.Millisecond)
	}
	return qs
}

// TraceStats is what the tracer has measured besides statement time since the pool was created.
// Counts are cumulative. Durations are milliseconds.
type TraceStats struct {
	AcquireTotal  int64
	AcquireSlow   int64 // acquires that waited at least the slow threshold
	AcquireFailed int64 // acquires that ended in an error (a cancelled or expired context)
	AcquireWaitMS float64
	AcquireMaxMS  float64

	TxTotal int64
	TxSlow  int64 // transactions open at least the slow threshold
	// TxSlowOverlapping: slow transactions that are not a delay of their own - without the
	// statements that each got a slow_query line they were under the threshold.
	TxSlowOverlapping int64
	TxAbandoned       int64 // released without COMMIT/ROLLBACK, or the connection was lost
	TxTotalMS         float64
	TxMaxMS           float64
	TxIdleMS          float64 // time transactions were open but not running a statement

	// Lock waits are sampled (see lock_sampler.go): a lower bound, and zero when sampling is off.
	LockSampling       bool
	LockWaitStatements int64
	LockWaitSampledMS  float64
	LockProbes         int64
	LockProbeErrors    int64

	Groups        int
	GroupOverflow int64 // statements counted under "other" because the group table was full
}

func nsToMS(ns int64) float64 { return float64(ns) / float64(time.Millisecond) }

func (t *queryTracer) traceStats() TraceStats {
	t.mu.Lock()
	groups := len(t.groups)
	t.mu.Unlock()
	return TraceStats{
		AcquireTotal: t.acquireTotal.Load(), AcquireSlow: t.acquireSlow.Load(), AcquireFailed: t.acquireFailed.Load(),
		AcquireWaitMS: nsToMS(t.acquireWait.Load()), AcquireMaxMS: nsToMS(t.acquireMax.Load()),
		TxTotal: t.txTotal.Load(), TxSlow: t.txSlow.Load(), TxAbandoned: t.txAbandoned.Load(),
		TxSlowOverlapping: t.txSlowOverlapping.Load(),
		TxTotalMS:         nsToMS(t.txDuration.Load()), TxMaxMS: nsToMS(t.txMax.Load()), TxIdleMS: nsToMS(t.txIdle.Load()),
		LockSampling: t.lockSampling.Load(), LockWaitStatements: t.lockWaitStatements.Load(),
		LockWaitSampledMS: nsToMS(t.lockWaitSampled.Load()), LockProbes: t.lockProbes.Load(), LockProbeErrors: t.lockProbeErrors.Load(),
		Groups: groups, GroupOverflow: t.groupOverflow.Load(),
	}
}

// QueryGroupStats is one statement fingerprint's running total.
type QueryGroupStats struct {
	Fingerprint       string
	Op                string
	SQL               string // normalized, bounded; carries no value
	Count             int64
	Slow              int64
	TotalMS           float64
	MaxMS             float64
	AcquireWaitMS     float64 // pool wait of the acquires these statements ran first on
	LockWaitSampledMS float64
}

// queryGroups returns the groups with the most slow statements, then the most total time.
func (t *queryTracer) queryGroups(limit int) []QueryGroupStats {
	t.mu.Lock()
	out := make([]QueryGroupStats, 0, len(t.groups)+1)
	add := func(g *queryGroup) {
		out = append(out, QueryGroupStats{Fingerprint: g.fingerprint, Op: g.op, SQL: g.sql, Count: g.count, Slow: g.slow,
			TotalMS: nsToMS(int64(g.total)), MaxMS: nsToMS(int64(g.max)), AcquireWaitMS: nsToMS(int64(g.acquireWait)),
			LockWaitSampledMS: nsToMS(g.lockSamples * int64(lockSampleInterval))})
	}
	for _, g := range t.groups {
		add(g)
	}
	if t.other != nil {
		add(t.other)
	}
	t.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Slow != out[j].Slow {
			return out[i].Slow > out[j].Slow
		}
		if out[i].TotalMS != out[j].TotalMS {
			return out[i].TotalMS > out[j].TotalMS
		}
		return out[i].Fingerprint < out[j].Fingerprint
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}
