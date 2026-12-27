//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/livesync"
)

// Phase 2.3 section 4A: a repeatable measurement of the live sync write path
// (LiveSyncRepository.CommitSource) on a small fixed fixture. The same file runs unchanged before
// and after a change to the write path, so both sides get identical inputs, settings and indexes.
//
// It is a measurement, not a load test: one fixed synthetic RPT (p23RPT), a handful of calls per
// scenario. It says how many rows a call sends, how many statements it runs and where the time
// goes on this machine. It says nothing about production latency or capacity.
//
// It only runs when asked:
//
//	P23_MEASURE=1                 run it (uses TEST_DATABASE_URL like every integration test)
//	P23_MEASURE_OUT=/path/x.json  optional: also write the result as JSON
//	P23_MEASURE_LABEL=before      optional: copied into the result

// p23RPT builds a synthetic RPT of the shape a DayZ console server writes at boot: a short header
// and then one clocked line per record, cycling through the categories that make up the bulk of a
// real file. No real log line, name or address is used.
func p23RPT(lines int) []byte {
	var b strings.Builder
	b.WriteString("Exe timestamp: 2026/11/20 10:00:00\nCurrent time:  2026/12/27 04:15:07\n\nVersion 1.29.163709\n")
	for i := 0; i < lines; i++ {
		sec := 7 + i/40
		clock := fmt.Sprintf(" 4:%02d:%02d.%03d ", 15+sec/60, sec%60, (i*37)%1000)
		switch i % 6 {
		case 0:
			fmt.Fprintf(&b, "%sWarning: No components in dz\\structures\\fixture\\house_%04d.p3d:geometry\n", clock, i)
		case 1:
			fmt.Fprintf(&b, "%sENGINE       : FileSystem: Adding package dz\\fixture\\pkg_%04d.pbo\n", clock, i)
		case 2:
			fmt.Fprintf(&b, "%sUpdating base class Fixture_%04d->Fixture_Base, by a\\fixture\\config.cpp/CfgVehicles/Fixture_%04d/\n", clock, i, i)
		case 3:
			fmt.Fprintf(&b, "%sLocalization not present: STR_FIXTURE_%04d\n", clock, i)
		case 4:
			fmt.Fprintf(&b, "%s[CE][Hive] :: Fixture init sequence %04d\n", clock, i)
		default:
			fmt.Fprintf(&b, "%sWarning Message: Cannot open object dz\\fixture\\object_%04d.p3d\n", clock, i)
		}
	}
	return []byte(b.String())
}

// p23Parse turns the fixture into stored records exactly as the watcher does (parse, envelope).
func p23Parse(serverID int64, file string, content []byte, observed time.Time) []livesync.StoredRecord {
	start := time.Date(2026, 12, 27, 4, 15, 7, 0, time.UTC)
	res, _ := livesync.ParseRPT(content, 0, &start)
	recs := make([]livesync.StoredRecord, 0, len(res.Records))
	for _, r := range res.Records {
		recs = append(recs, livesync.StoredRecord{
			Envelope: r.Envelope(livesync.Scope{ServerID: serverID}, livesync.FamilyRPT, file, "2026-12-27T04:15:07", observed, observed),
			Delivery: livesync.DeliveryLive,
		})
	}
	return recs
}

func p23Source(file string, checkpoint int64, at time.Time) livesync.SourceState {
	start := time.Date(2026, 12, 27, 4, 15, 7, 0, time.UTC)
	return livesync.SourceState{Family: livesync.FamilyRPT, SourceFile: file, RemotePath: "/games/fixture/noftp/" + file,
		FileLocalStart: &start, Checkpoint: checkpoint, ReadSize: checkpoint, Active: true, AttachedAt: at, LastReadAt: &at, LastGrowthAt: &at}
}

// p23Pool is a second pool on the test database whose statements are captured.
func p23Pool(t *testing.T, src *pgxpool.Pool, maxConns int32) (*pgxpool.Pool, *measureCapture) {
	t.Helper()
	capture := &measureCapture{}
	cfg := src.Config().Copy()
	cfg.MaxConns, cfg.MinConns = maxConns, 0
	cfg.ConnConfig.Tracer = capture
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, capture
}

// p23Call is where one CommitSource call spent its time, as the pgx callbacks saw it.
type p23Call struct {
	total, acquire, begin, insert, checkpoint, commit time.Duration
	traced, serverStatements                          int
}

func p23Split(statements []measuredStatement, acquire, total time.Duration) p23Call {
	c := p23Call{total: total, acquire: acquire, traced: len(statements)}
	for _, st := range statements {
		n := 1
		if st.batch > 0 {
			n = st.batch
		}
		c.serverStatements += n
		sql := strings.ToLower(strings.TrimSpace(st.sql))
		switch {
		case strings.HasPrefix(sql, "begin"):
			c.begin += st.duration
		case strings.HasPrefix(sql, "commit"), strings.HasPrefix(sql, "rollback"):
			c.commit += st.duration
		case strings.Contains(sql, "live_sync_sources"):
			c.checkpoint += st.duration
		default:
			c.insert += st.duration
		}
	}
	return c
}

type p23Row struct {
	Scenario         string  `json:"scenario"`
	Samples          int     `json:"samples"`
	RowsSent         int     `json:"rowsSentPerCall"`
	RowsInserted     int     `json:"rowsInsertedPerCall"`
	Traced           int     `json:"tracedStatementsPerCall"` // what the tracer counts: a batch is one
	ServerStatements int     `json:"serverStatementsPerCall"` // statements the server executes
	MedianMS         float64 `json:"totalMedianMs"`
	WorstMS          float64 `json:"totalWorstMs"`
	AcquireMS        float64 `json:"poolAcquireMedianMs"`
	BeginMS          float64 `json:"beginMedianMs"`
	InsertMS         float64 `json:"recordInsertMedianMs"` // sent, executed and its results read
	CheckpointMS     float64 `json:"checkpointMedianMs"`
	CommitMS         float64 `json:"commitMedianMs"`
	OutsideSQLMS     float64 `json:"outsideSqlMedianMs"` // total minus acquire and every statement
	EncodeMS         float64 `json:"payloadEncodeMedianMs,omitempty"`
	Note             string  `json:"note,omitempty"`
}

func p23Median(d []time.Duration) time.Duration {
	if len(d) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[len(s)/2]
}

func p23Worst(d []time.Duration) time.Duration {
	var w time.Duration
	for _, v := range d {
		if v > w {
			w = v
		}
	}
	return w
}

func p23Summarize(name string, rowsSent, inserted int, calls []p23Call, note string) p23Row {
	pick := func(f func(p23Call) time.Duration) []time.Duration {
		out := make([]time.Duration, len(calls))
		for i, c := range calls {
			out[i] = f(c)
		}
		return out
	}
	row := p23Row{Scenario: name, Samples: len(calls), RowsSent: rowsSent, RowsInserted: inserted, Note: note}
	if len(calls) == 0 {
		return row
	}
	row.Traced, row.ServerStatements = calls[len(calls)-1].traced, calls[len(calls)-1].serverStatements
	totals := pick(func(c p23Call) time.Duration { return c.total })
	row.MedianMS, row.WorstMS = msOf(p23Median(totals)), msOf(p23Worst(totals))
	row.AcquireMS = msOf(p23Median(pick(func(c p23Call) time.Duration { return c.acquire })))
	row.BeginMS = msOf(p23Median(pick(func(c p23Call) time.Duration { return c.begin })))
	row.InsertMS = msOf(p23Median(pick(func(c p23Call) time.Duration { return c.insert })))
	row.CheckpointMS = msOf(p23Median(pick(func(c p23Call) time.Duration { return c.checkpoint })))
	row.CommitMS = msOf(p23Median(pick(func(c p23Call) time.Duration { return c.commit })))
	row.OutsideSQLMS = msOf(p23Median(pick(func(c p23Call) time.Duration {
		return c.total - c.acquire - c.begin - c.insert - c.checkpoint - c.commit
	})))
	return row
}

func TestP23LiveSyncWritePathMeasurements(t *testing.T) {
	if os.Getenv("P23_MEASURE") == "" {
		t.Skip("P23_MEASURE is not set: the write path measurement runs only when asked")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	base := newLocationWorld(t)
	pool, capture := p23Pool(t, base.db.Pool, 4)
	repo := NewLiveSyncRepository(pool)
	now := time.Now().UTC()

	const firstRead, appendLines, appends = 3400, 50, 30
	content := p23RPT(firstRead + appendLines*appends)
	var rows []p23Row

	commit := func(w *locationWorld, src livesync.SourceState, recs []livesync.StoredRecord) (p23Call, int) {
		capture.take()
		start := time.Now()
		n, err := repo.CommitSource(ctx, w.guildID, w.serverID, src, recs)
		total := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		st, acq := capture.take()
		return p23Split(st, acq, total), n
	}

	// 1 + 2. A new file's first read (every row new), then the identical read again (every row
	// already stored). One fresh server per sample, so each first read meets the same indexes.
	var first, replay, app, idle []p23Call
	var encode []time.Duration
	firstRows := 0
	for i := 0; i < 9; i++ {
		w := newLocationWorld(t)
		file := "dayzps/config/DayZServer_PS4_x64_2026-12-27_04-15-07.RPT"
		all := p23Parse(w.serverID, file, content, now)
		recs := all[:firstRead]
		firstRows = len(recs)
		src := p23Source(file, recs[len(recs)-1].Offset, now)
		t0 := time.Now()
		for _, r := range recs {
			if _, err := json.Marshal(r.Payload); err != nil {
				t.Fatal(err)
			}
		}
		encode = append(encode, time.Since(t0))
		c, n := commit(w, src, recs)
		if n != len(recs) {
			t.Fatalf("first read inserted %d of %d", n, len(recs))
		}
		first = append(first, c)
		c, n = commit(w, src, recs)
		if n != 0 {
			t.Fatalf("replay inserted %d", n)
		}
		replay = append(replay, c)
		if i == 0 {
			// 3 + 4. Appended lines and idle probes on the first sample's source.
			for k := 0; k < appends; k++ {
				part := all[firstRead+k*appendLines : firstRead+(k+1)*appendLines]
				c, n := commit(w, p23Source(file, part[len(part)-1].Offset, now), part)
				if n != len(part) {
					t.Fatalf("append inserted %d of %d", n, len(part))
				}
				app = append(app, c)
			}
			end := all[len(all)-1].Offset
			for k := 0; k < 30; k++ {
				at := now.Add(time.Duration(k) * time.Second)
				c, _ := commit(w, p23Source(file, end, at), nil)
				idle = append(idle, c)
			}
		}
	}
	r := p23Summarize("first read of a new file (3,400 new rows)", firstRows, firstRows, first, "every row is new")
	r.EncodeMS = msOf(p23Median(encode))
	rows = append(rows, r, p23Summarize("the same 3,400 rows again (all stored)", firstRows, 0, replay, "a replay: every row conflicts and is discarded"),
		p23Summarize("appended lines (50 new rows)", appendLines, appendLines, app, "the common read with new lines"),
		p23Summarize("read with nothing new (0 rows)", 0, 0, idle, "the checkpoint write of a probe that found no new bytes"))

	// 5. Four independent servers writing 500 new rows each at the same moment.
	var conc []p23Call
	for round := 0; round < 5; round++ {
		worlds := make([]*locationWorld, 4)
		recsOf := make([][]livesync.StoredRecord, 4)
		for i := range worlds {
			worlds[i] = newLocationWorld(t)
			recsOf[i] = p23Parse(worlds[i].serverID, "dayzps/config/DayZServer_PS4_x64_2026-12-27_04-15-07.RPT", content, now)[:500]
		}
		capture.take()
		var wg sync.WaitGroup
		var mu sync.Mutex
		for i := range worlds {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				recs := recsOf[i]
				start := time.Now()
				n, err := repo.CommitSource(ctx, worlds[i].guildID, worlds[i].serverID, p23Source(recs[0].SourceID, recs[len(recs)-1].Offset, now), recs)
				d := time.Since(start)
				if err != nil || n != len(recs) {
					t.Errorf("concurrent commit: %d %v", n, err)
				}
				mu.Lock()
				conc = append(conc, p23Call{total: d})
				mu.Unlock()
			}(i)
		}
		wg.Wait()
		st, acq := capture.take()
		// Statement counts are per round of four calls; the pool wait is the round's total.
		split := p23Split(st, acq, 0)
		for i := len(conc) - 4; i < len(conc); i++ {
			conc[i].traced, conc[i].serverStatements, conc[i].acquire = split.traced/4, split.serverStatements/4, acq/4
		}
	}
	rows = append(rows, p23Summarize("4 independent servers at once (500 new rows each)", 500, 500, conc, "per call; pool of 4; pool acquire is the round's mean"))

	// 6. A first read while the retention sweep deletes 20,000 expired rows of another server.
	var overlap []p23Call
	var sweeps []time.Duration
	for i := 0; i < 5; i++ {
		old, w := newLocationWorld(t), newLocationWorld(t)
		if _, err := pool.Exec(ctx, `
INSERT INTO live_sync_records(server_id, guild_id, event_id, family, source_file, source_offset, category, status, delivery, detected_at, parser)
SELECT $1, $2, 'p23-old-' || s, 'RPT', 'p23-old.RPT', s, 'ENGINE_STARTUP', 'PARSED', 'LIVE', $3::timestamptz - (s * interval '1 second'), 'cls-1.2'
FROM generate_series(1, 20000) s`, old.serverID, old.guildID, now.Add(-30*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		recs := p23Parse(w.serverID, "dayzps/config/DayZServer_PS4_x64_2026-12-27_04-15-07.RPT", content, now)[:firstRead]
		capture.take()
		var wg sync.WaitGroup
		wg.Add(1)
		var sweep time.Duration
		go func() {
			defer wg.Done()
			sweeper := NewLiveSyncRepository(base.db.Pool) // its own pool, as a different worker would have
			start := time.Now()
			for k := 0; k < 50; k++ {
				n, err := sweeper.PruneRecords(ctx, now.Add(-3*24*time.Hour), now.Add(-14*24*time.Hour), 5000)
				if err != nil {
					t.Errorf("sweep: %v", err)
					return
				}
				if n == 0 {
					break
				}
			}
			sweep = time.Since(start)
		}()
		start := time.Now()
		n, err := repo.CommitSource(ctx, w.guildID, w.serverID, p23Source(recs[0].SourceID, recs[len(recs)-1].Offset, now), recs)
		total := time.Since(start)
		wg.Wait()
		if err != nil || n != len(recs) {
			t.Fatalf("commit during the sweep: %d %v", n, err)
		}
		st, acq := capture.take()
		var mine []measuredStatement
		for _, s := range st {
			if !strings.Contains(s.sql, "DELETE") && !strings.Contains(s.sql, "generate_series") {
				mine = append(mine, s)
			}
		}
		overlap = append(overlap, p23Split(mine, acq, total))
		sweeps = append(sweeps, sweep)
		var left int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM live_sync_records WHERE server_id=$1`, old.serverID).Scan(&left); err != nil || left != 0 {
			t.Fatalf("the sweep left %d expired rows (%v)", left, err)
		}
	}
	rows = append(rows, p23Summarize("first read (3,400 new rows) during a retention sweep of 20,000 rows", firstRead, firstRead, overlap,
		fmt.Sprintf("sweep median %.1f ms, worst %.1f ms", msOf(p23Median(sweeps)), msOf(p23Worst(sweeps)))))

	t.Cleanup(func() {
		for _, r := range rows {
			t.Logf("P23 %-70s n=%-2d sent=%-4d inserted=%-4d traced=%-2d server_stmts=%-4d median=%.2fms worst=%.2fms acquire=%.2f begin=%.2f insert=%.2f checkpoint=%.2f commit=%.2f outside_sql=%.2f encode=%.2f  %s",
				r.Scenario, r.Samples, r.RowsSent, r.RowsInserted, r.Traced, r.ServerStatements, r.MedianMS, r.WorstMS, r.AcquireMS, r.BeginMS, r.InsertMS, r.CheckpointMS, r.CommitMS, r.OutsideSQLMS, r.EncodeMS, r.Note)
		}
		if out := strings.TrimSpace(os.Getenv("P23_MEASURE_OUT")); out != "" {
			var version string
			_ = base.db.Pool.QueryRow(context.Background(), `SHOW server_version`).Scan(&version)
			body, _ := json.MarshalIndent(map[string]any{"label": os.Getenv("P23_MEASURE_LABEL"), "postgres": version, "rows": rows}, "", "  ")
			if err := os.WriteFile(out, body, 0o644); err != nil {
				t.Errorf("write result: %v", err)
			}
		}
	})
}
