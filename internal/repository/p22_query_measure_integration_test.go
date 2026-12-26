//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/livesync"
)

// Phase 2.2 section 6: a repeatable measurement of the repository calls that touch the five
// tables the production slow-query log named (player_server_activity, map_rotation_settings,
// shop_auto_delivery_settings, live_sync_records, discord_feed_cards).
//
// It is a measurement, not a load test: one caller, a small seeded fixture, a few dozen calls of
// each query. It says how many statements a call sends, how long they take and what the plan
// reads on that fixture. It says nothing about how many servers a deployment can carry.
//
// It only runs when asked, against a database seeded by the fixture script kept with the
// Phase 2.2 evidence (S6-seed.sql):
//
//	P22_MEASURE_DATABASE_URL=postgres://...   the seeded, disposable database
//	P22_MEASURE_OUT=/path/result.json         where to write the result
//	P22_MEASURE_LABEL=before|after            copied into the result
//
// The same file is dropped unchanged into a copy of the baseline commit, so both sides run the
// identical calls. It uses only the repository API, never a table definition of its own.

type measureCapture struct {
	mu         sync.Mutex
	statements []measuredStatement
	acquire    time.Duration
}

type measuredStatement struct {
	sql      string
	args     []any
	batch    int
	duration time.Duration
}

type measureKey struct{}
type measureAcqKey struct{}

func (c *measureCapture) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, measureKey{}, &measuredStatement{sql: d.SQL, args: d.Args, duration: -time.Duration(time.Now().UnixNano())})
}

func (c *measureCapture) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	c.finish(ctx)
}

func (c *measureCapture) TraceBatchStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceBatchStartData) context.Context {
	st := &measuredStatement{batch: d.Batch.Len(), duration: -time.Duration(time.Now().UnixNano())}
	if st.batch > 0 {
		st.sql, st.args = d.Batch.QueuedQueries[0].SQL, d.Batch.QueuedQueries[0].Arguments
	}
	return context.WithValue(ctx, measureKey{}, st)
}
func (c *measureCapture) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (c *measureCapture) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchEndData) {
	c.finish(ctx)
}

func (c *measureCapture) finish(ctx context.Context) {
	st, ok := ctx.Value(measureKey{}).(*measuredStatement)
	if !ok {
		return
	}
	st.duration += time.Duration(time.Now().UnixNano())
	c.mu.Lock()
	c.statements = append(c.statements, *st)
	c.mu.Unlock()
}

func (c *measureCapture) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	return context.WithValue(ctx, measureAcqKey{}, time.Now())
}

func (c *measureCapture) TraceAcquireEnd(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireEndData) {
	if at, ok := ctx.Value(measureAcqKey{}).(time.Time); ok {
		c.mu.Lock()
		c.acquire += time.Since(at)
		c.mu.Unlock()
	}
}

func (c *measureCapture) take() ([]measuredStatement, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, acq := c.statements, c.acquire
	c.statements, c.acquire = nil, 0
	return st, acq
}

type measureResult struct {
	Scenario   string  `json:"scenario"`
	Table      string  `json:"table"`
	Caller     string  `json:"caller"`
	Statements int     `json:"statementsPerCall"`
	Samples    int     `json:"warmSamples"`
	ColdMS     float64 `json:"coldMs"`
	MedianMS   float64 `json:"warmMedianMs"`
	P95MS      float64 `json:"warmP95Ms"`
	MaxMS      float64 `json:"warmMaxMs"`
	// StatementMS is the median of the time spent inside statements per call (the rest of a
	// call is pool acquire, encoding and the caller's own work).
	StatementMS float64 `json:"warmStatementMedianMs"`
	PoolWaitMS  float64 `json:"warmPoolWaitMaxMs"`
	// From EXPLAIN (ANALYZE, BUFFERS) of every statement of one call, summed.
	ServerExecMS  float64  `json:"serverExecMs"` // EXPLAIN ANALYZE "Execution Time": measured by the server, not by this machine's clock
	RowsExamined  int64    `json:"rowsExamined"`
	RowsReturned  int64    `json:"rowsReturned"`
	SharedBuffers int64    `json:"sharedBuffers"`
	Scans         []string `json:"scans"`
	Plans         []string `json:"plans"`
	Note          string   `json:"note,omitempty"`
}

func msOf(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func quantile(sorted []time.Duration, q float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[int(q*float64(len(sorted)-1)+0.5)]
}

// walkPlan sums what the scan nodes of a JSON plan read.
func walkPlan(node map[string]any, examined *int64, scans *[]string) {
	nodeType, _ := node["Node Type"].(string)
	name, _ := node["Index Name"].(string)
	if name == "" {
		name, _ = node["Relation Name"].(string)
	}
	if strings.Contains(nodeType, "Scan") && name != "" {
		loops, _ := node["Actual Loops"].(float64)
		rows, _ := node["Actual Rows"].(float64)
		removed, _ := node["Rows Removed by Filter"].(float64)
		recheck, _ := node["Rows Removed by Index Recheck"].(float64)
		if nodeType != "Bitmap Index Scan" { // its rows are counted again by the heap scan above it
			*examined += int64((rows + removed + recheck) * loops)
		}
		*scans = append(*scans, fmt.Sprintf("%s %s (rows=%d loops=%d removed=%d)", nodeType, name, int64(rows), int64(loops), int64(removed)))
	}
	if kids, ok := node["Plans"].([]any); ok {
		for _, k := range kids {
			if m, ok := k.(map[string]any); ok {
				walkPlan(m, examined, scans)
			}
		}
	}
}

// explainCall re-runs each statement of one call under EXPLAIN (ANALYZE, BUFFERS) inside a
// transaction that is rolled back, so a write is examined without being kept.
func explainCall(ctx context.Context, t *testing.T, pool *pgxpool.Pool, statements []measuredStatement, res *measureResult) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	seen := map[string]bool{}
	for _, st := range statements {
		verb := strings.ToLower(strings.TrimSpace(st.sql))
		if st.sql == "" || strings.HasPrefix(verb, "begin") || verb == "commit" || verb == "rollback" {
			continue
		}
		repeated := seen[st.sql] // every statement is counted; its plan text is kept once
		seen[st.sql] = true
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var raw []byte
		if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+st.sql, st.args...).Scan(&raw); err != nil {
			_ = tx.Rollback(ctx)
			res.Plans = append(res.Plans, "EXPLAIN failed: "+err.Error())
			continue
		}
		_ = tx.Rollback(ctx)
		var parsed []map[string]any
		if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed) == 0 {
			continue
		}
		plan, _ := parsed[0]["Plan"].(map[string]any)
		hit, _ := plan["Shared Hit Blocks"].(float64)
		read, _ := plan["Shared Read Blocks"].(float64)
		rows, _ := plan["Actual Rows"].(float64)
		exec, _ := parsed[0]["Execution Time"].(float64)
		res.ServerExecMS += exec
		res.SharedBuffers += int64(hit + read)
		res.RowsReturned += int64(rows)
		var scans []string
		walkPlan(plan, &res.RowsExamined, &scans)
		if repeated {
			continue
		}
		res.Scans = append(res.Scans, scans...)

		tx, err = conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		lines, err := tx.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF, TIMING OFF, SUMMARY OFF) "+st.sql, st.args...)
		if err == nil {
			var text []string
			for lines.Next() {
				var l string
				if lines.Scan(&l) == nil {
					text = append(text, l)
				}
			}
			lines.Close()
			res.Plans = append(res.Plans, strings.Join(strings.Fields(st.sql), " ")+"\n"+strings.Join(text, "\n"))
		}
		_ = tx.Rollback(ctx)
	}
}

// familyStatsBatch calls FamilyStatsForServers when this build's repository has it, and reports
// whether it did. It is looked up by name so the same file compiles against the baseline commit.
func familyStatsBatch(ctx context.Context, r *LiveSyncRepository, scopes [][2]int64, since time.Time) bool {
	m := reflect.ValueOf(r).MethodByName("FamilyStatsForServers")
	if !m.IsValid() {
		return false
	}
	arg := reflect.MakeSlice(m.Type().In(1), len(scopes), len(scopes))
	for i, sc := range scopes {
		arg.Index(i).Field(0).SetInt(sc[0])
		arg.Index(i).Field(1).SetInt(sc[1])
	}
	out := m.Call([]reflect.Value{reflect.ValueOf(ctx), arg, reflect.ValueOf(since)})
	return out[1].IsNil()
}

func TestP22QueryMeasurements(t *testing.T) {
	url := strings.TrimSpace(os.Getenv("P22_MEASURE_DATABASE_URL"))
	out := strings.TrimSpace(os.Getenv("P22_MEASURE_OUT"))
	if url == "" || out == "" {
		t.Skip("P22_MEASURE_DATABASE_URL and P22_MEASURE_OUT are not set: the query measurement runs only when asked")
	}
	if os.Getenv("ALLOW_INTEGRATION_DB_TESTS") != "true" {
		t.Fatal("set ALLOW_INTEGRATION_DB_TESTS=true for an explicit non-production measurement database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	capture := &measureCapture{}
	newPool := func() *pgxpool.Pool {
		cfg, err := pgxpool.ParseConfig(url)
		if err != nil {
			t.Fatal(err)
		}
		cfg.MaxConns, cfg.MinConns = 4, 0
		cfg.ConnConfig.Tracer = capture
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return pool
	}
	pool := newPool()
	defer func() { pool.Close() }()

	// The fixture's tenants, in a fixed order.
	type tenant struct{ guild, server, installation, org int64 }
	var tenants []tenant
	rows, err := pool.Query(ctx, `SELECT gs.guild_id, gs.id, i.id, i.organization_id FROM game_servers gs JOIN installations i ON i.game_server_id=gs.id
WHERE gs.provider_service_id LIKE 'p22perf-svc-%' ORDER BY gs.id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var tn tenant
		if err := rows.Scan(&tn.guild, &tn.server, &tn.installation, &tn.org); err != nil {
			t.Fatal(err)
		}
		tenants = append(tenants, tn)
	}
	rows.Close()
	if len(tenants) != 24 {
		t.Fatalf("the measurement needs the seeded fixture (24 tenants), found %d", len(tenants))
	}
	one := tenants[6]
	allowed := make([]int64, len(tenants))
	for i, tn := range tenants {
		allowed[i] = tn.installation
	}
	var feedKey string
	if err := pool.QueryRow(ctx, `SELECT feed_key FROM discord_feed_cards WHERE feed_key LIKE 'p22perf:7:%' ORDER BY feed_key LIMIT 1`).Scan(&feedKey); err != nil {
		t.Fatal(err)
	}
	tenantScopes := make([][2]int64, len(tenants))
	for i, tn := range tenants {
		tenantScopes[i] = [2]int64{tn.guild, tn.server}
	}
	capture.take()

	type scenario struct {
		name, table, caller, note string
		samples                   int
		run                       func(*pgxpool.Pool, int) error
	}
	now := time.Now()
	// One live sync repository per pool, as the bot keeps one per process: the cold call and the
	// warm calls of a scenario share it.
	liveSyncRepos := map[*pgxpool.Pool]*LiveSyncRepository{}
	liveSync := func(p *pgxpool.Pool) *LiveSyncRepository {
		if liveSyncRepos[p] == nil {
			liveSyncRepos[p] = NewLiveSyncRepository(p)
		}
		return liveSyncRepos[p]
	}
	scenarios := []scenario{
		{name: "ActivityRepository.CheckpointConnected", table: "player_server_activity", caller: "presence checkpoint, every 30 s per server (write)", samples: 30,
			run: func(p *pgxpool.Pool, i int) error {
				return NewActivityRepository(p).CheckpointConnected(ctx, one.guild, one.server, now.Add(time.Duration(i)*time.Second))
			}},
		{name: "NetworkRepository.Servers", table: "player_server_activity", caller: "public network page (cached) and the upgrade spotlight worker; 12 listed servers", samples: 30,
			run: func(p *pgxpool.Pool, _ int) error {
				got, err := NewNetworkRepository(p).Servers(ctx, now, "", 200)
				if err == nil && len(got) != 12 {
					err = fmt.Errorf("expected 12 listed servers, got %d", len(got))
				}
				return err
			}},
		{name: "PlatformOpsRepository.FleetFacts(stats)", table: "player_server_activity", caller: "platform admin fleet view; 24 installations", samples: 30,
			run: func(p *pgxpool.Pool, _ int) error {
				_, err := NewPlatformOpsRepository(p).FleetFacts(ctx, now, true)
				return err
			}},
		{name: "ActivityRepository.Diagnostic", table: "player_server_activity", caller: "link diagnostics, on demand", samples: 30,
			run: func(p *pgxpool.Pool, _ int) error {
				_, _, err := NewActivityRepository(p).Diagnostic(ctx, one.guild, one.server)
				return err
			}},
		{name: "MapRotationRepository.ActiveInstallations", table: "map_rotation_settings", caller: "map rotation worker, every minute", samples: 30,
			run: func(p *pgxpool.Pool, _ int) error {
				got, err := NewMapRotationRepository(p).ActiveInstallations(ctx)
				if err == nil && len(got) < 12 {
					err = fmt.Errorf("expected the 12 enabled installations, got %d", len(got))
				}
				return err
			}},
		{name: "MapRotationRepository Claim+Load+Release", table: "map_rotation_settings", caller: "map rotation worker, every minute per enabled installation", samples: 30,
			run: func(p *pgxpool.Pool, _ int) error {
				r := NewMapRotationRepository(p)
				inst := tenants[1].installation
				if ok, err := r.Claim(ctx, inst, "p22-measure", now, now.Add(time.Minute)); err != nil || !ok {
					return fmt.Errorf("claim: ok=%v err=%v", ok, err)
				}
				if _, err := r.Load(ctx, inst); err != nil {
					return err
				}
				return r.Release(ctx, inst, "p22-measure")
			}},
		{name: "ShopAutoDeliveryRepository.ClaimInstallations", table: "shop_auto_delivery_settings", caller: "auto-delivery worker, every minute (write)", samples: 30,
			run: func(p *pgxpool.Pool, _ int) error {
				got, err := NewShopAutoDeliveryRepository(p).ClaimInstallations(ctx, now, "p22-measure", time.Minute, allowed)
				if err == nil && len(got) != 12 {
					err = fmt.Errorf("expected the 12 enabled installations, got %d", len(got))
				}
				return err
			}},
		{name: "ShopAutoDeliveryRepository.Settings", table: "shop_auto_delivery_settings", caller: "dashboard and worker settings read", samples: 30,
			run: func(p *pgxpool.Pool, _ int) error {
				_, err := NewShopAutoDeliveryRepository(p).Settings(ctx, one.org, one.installation)
				return err
			}},
		{name: "LiveSyncRepository.CommitSource(50 records)", table: "live_sync_records", caller: "live sync watcher, per read with new lines (write; one batch)", samples: 30,
			run: func(p *pgxpool.Pool, i int) error {
				at := time.Now()
				recs := make([]livesync.StoredRecord, 50)
				for k := range recs {
					recs[k] = livesync.StoredRecord{Delivery: "LIVE", Envelope: livesync.Envelope{
						EventID: fmt.Sprintf("p22-measure-%d-%d-%d", at.UnixNano(), i, k), Family: livesync.FamilyRPT, SourceID: "measure.RPT",
						ObservedAt: at, Offset: int64(i*100 + k + 1), Category: livesync.CategoryEngineStartup, Parser: "cls-1.2",
						Evidence: "synthetic measurement line", Status: "PARSED"}}
				}
				n, err := liveSync(p).CommitSource(ctx, one.guild, one.server,
					livesync.SourceState{Family: livesync.FamilyRPT, SourceFile: "measure.RPT", RemotePath: "measure.RPT", Checkpoint: int64(i*100 + 50), Active: true}, recs)
				if err == nil && n != 50 {
					err = fmt.Errorf("expected 50 inserted, got %d", n)
				}
				return err
			}},
		{name: "LiveSyncRepository.FamilyStats(6h)", table: "live_sync_records", caller: "platform admin live sync view, once per server", samples: 30,
			run: func(p *pgxpool.Pool, _ int) error {
				_, err := liveSync(p).FamilyStats(ctx, one.guild, one.server, now.Add(-6*time.Hour))
				return err
			}},
		{name: "admin live sync view (24 servers)", table: "live_sync_records", caller: "platform admin live sync view, whole page: FamilyStats + ADMLatency + CommandLineHeaderRecords per server", samples: 15,
			run: func(p *pgxpool.Pool, _ int) error {
				r := liveSync(p)
				// The handler's own sequence at each commit: where the repository can answer for
				// every server at once (Phase 2.2), the page asks once; before, once per server.
				batched := familyStatsBatch(ctx, r, tenantScopes, now.Add(-6*time.Hour))
				for _, tn := range tenants {
					if !batched {
						if _, err := r.FamilyStats(ctx, tn.guild, tn.server, now.Add(-6*time.Hour)); err != nil {
							return err
						}
					}
					if _, err := r.ADMLatency(ctx, tn.guild, tn.server, now.Add(-6*time.Hour)); err != nil {
						return err
					}
					if _, err := r.CommandLineHeaderRecords(ctx, tn.guild, tn.server); err != nil {
						return err
					}
				}
				return nil
			}},
		{name: "LiveSyncRepository.RecentRecords(all families)", table: "live_sync_records", caller: "diagnostics API, on demand", samples: 30,
			run: func(p *pgxpool.Pool, _ int) error {
				_, err := liveSync(p).RecentRecords(ctx, one.guild, one.server, "", 100)
				return err
			}},
		{name: "ShopAutoDeliveryRepository.BootLog", table: "live_sync_records", caller: "auto-delivery worker, per pass while an order waits for its restart", samples: 30,
			run: func(p *pgxpool.Pool, _ int) error {
				_, err := NewShopAutoDeliveryRepository(p).BootLog(ctx, one.server, now.Add(-10*time.Minute), time.Time{})
				return err
			}},
		{name: "FeedCardRepository.Open", table: "discord_feed_cards", caller: "feed start and recovery paths, per feed", samples: 30,
			run: func(p *pgxpool.Pool, _ int) error {
				got, err := NewFeedCardRepository(p).Open(ctx, feedKey)
				if err == nil && len(got) != 5 {
					err = fmt.Errorf("expected 5 open cards, got %d", len(got))
				}
				return err
			}},
		// Last: these delete rows. The retention windows are the worker's own (3 days of noise, 14 days of the rest).
		{name: "live sync retention sweep (one hour of expired rows)", table: "live_sync_records", caller: "retention worker, hourly: PruneRecords in batches of 5000 until none is left", samples: 0,
			note: "single run: it deletes the fixture's expired rows",
			run: func(p *pgxpool.Pool, _ int) error {
				r := liveSync(p)
				for i := 0; i < 200; i++ {
					n, err := r.PruneRecords(ctx, now.Add(-3*24*time.Hour), now.Add(-14*24*time.Hour), 5000)
					if err != nil || n == 0 {
						return err
					}
				}
				return nil
			}},
		{name: "live sync retention sweep (nothing expired)", table: "live_sync_records", caller: "retention worker, hourly: the last batch of every sweep, and a sweep on a quiet deployment", samples: 30,
			run: func(p *pgxpool.Pool, _ int) error {
				n, err := liveSync(p).PruneRecords(ctx, now.Add(-3*24*time.Hour), now.Add(-14*24*time.Hour), 5000)
				if err == nil && n != 0 {
					err = fmt.Errorf("expected nothing left to delete, deleted %d", n)
				}
				return err
			}},
	}

	results := make([]measureResult, 0, len(scenarios))
	for _, sc := range scenarios {
		res := measureResult{Scenario: sc.name, Table: sc.table, Caller: sc.caller, Note: sc.note}
		// Cold: the first call on a new pool - new connections, no prepared statement, no cached
		// plan. The server's own buffer cache is not cold: the server is shared and is not restarted.
		pool.Close()
		pool = newPool()
		capture.take()
		start := time.Now()
		if err := sc.run(pool, 0); err != nil {
			t.Fatalf("%s (cold): %v", sc.name, err)
		}
		res.ColdMS = msOf(time.Since(start))
		first, _ := capture.take()
		for _, st := range first {
			verb := strings.ToLower(strings.TrimSpace(st.sql))
			if !strings.HasPrefix(verb, "begin") && verb != "commit" && verb != "rollback" {
				res.Statements++
			}
		}
		if sc.samples > 0 {
			for i := 1; i <= 3; i++ { // warm-up, not recorded
				if err := sc.run(pool, i); err != nil {
					t.Fatalf("%s (warm-up): %v", sc.name, err)
				}
			}
			capture.take()
			var last []measuredStatement
			calls := make([]time.Duration, 0, sc.samples)
			inStatements := make([]time.Duration, 0, sc.samples)
			var poolWait time.Duration
			for i := 0; i < sc.samples; i++ {
				start := time.Now()
				if err := sc.run(pool, 10+i); err != nil {
					t.Fatalf("%s (warm %d): %v", sc.name, i, err)
				}
				calls = append(calls, time.Since(start))
				sts, acq := capture.take()
				last = sts
				var sum time.Duration
				for _, st := range sts {
					sum += st.duration
				}
				inStatements = append(inStatements, sum)
				if acq > poolWait {
					poolWait = acq
				}
			}
			sort.Slice(calls, func(i, j int) bool { return calls[i] < calls[j] })
			sort.Slice(inStatements, func(i, j int) bool { return inStatements[i] < inStatements[j] })
			res.Samples = len(calls)
			res.MedianMS, res.P95MS, res.MaxMS = msOf(quantile(calls, 0.5)), msOf(quantile(calls, 0.95)), msOf(calls[len(calls)-1])
			res.StatementMS, res.PoolWaitMS = msOf(quantile(inStatements, 0.5)), msOf(poolWait)
			// The plan figures describe a warm call (the steady state), not the first one.
			first, res.Statements = last, 0
			for _, st := range last {
				verb := strings.ToLower(strings.TrimSpace(st.sql))
				if !strings.HasPrefix(verb, "begin") && verb != "commit" && verb != "rollback" {
					res.Statements++
				}
			}
		}
		explainCall(ctx, t, pool, first, &res)
		capture.take()
		results = append(results, res)
		t.Logf("%-55s statements=%d cold=%.2fms median=%.2fms p95=%.2fms max=%.2fms serverExec=%.3fms examined=%d buffers=%d",
			sc.name, res.Statements, res.ColdMS, res.MedianMS, res.P95MS, res.MaxMS, res.ServerExecMS, res.RowsExamined, res.SharedBuffers)
	}

	var version string
	_ = pool.QueryRow(ctx, `SHOW server_version`).Scan(&version)
	doc := map[string]any{"label": os.Getenv("P22_MEASURE_LABEL"), "postgres": version, "generatedAt": time.Now().UTC().Format(time.RFC3339), "results": results}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}
