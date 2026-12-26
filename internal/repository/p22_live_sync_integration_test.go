//go:build integration

package repository

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/livesync"
)

// Phase 2.2 section 6 regressions: the retention sweep reads only the range it deletes from and
// deletes exactly what the two retention rules say; the all-servers live sync figures equal the
// per-server ones and keep their guild scope.

// seedLiveSyncRows writes n records of one category for the world's server, detected_at spread
// evenly over [newest-span, newest]. Event ids are unique per call.
func seedLiveSyncRows(t *testing.T, w *locationWorld, tag, category string, n int, newest time.Time, span time.Duration) {
	t.Helper()
	_, err := w.db.Pool.Exec(context.Background(), `
INSERT INTO live_sync_records(server_id, guild_id, event_id, family, source_file, source_offset, category, status, delivery, detected_at, parser)
SELECT $1, $2, $3 || '-' || s, 'RPT', 'p22.RPT', s, $4, 'PARSED', 'LIVE', $5::timestamptz - (($6::float8 * s / $7) * interval '1 second'), 'cls-1.2'
FROM generate_series(1, $7::int) s`, w.serverID, w.guildID, fmt.Sprintf("p22-%s-%d", tag, time.Now().UnixNano()), category, newest, span.Seconds(), n)
	if err != nil {
		t.Fatal(err)
	}
}

func liveSyncCount(t *testing.T, w *locationWorld, where string, args ...any) int {
	t.Helper()
	var n int
	if err := w.db.Pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM live_sync_records WHERE server_id=$1 AND `+where, append([]any{w.serverID}, args...)...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func drainLiveSync(t *testing.T, repo *LiveSyncRepository, noiseBefore, allBefore time.Time, batch int) int64 {
	t.Helper()
	var total int64
	for i := 0; i < 500; i++ {
		n, err := repo.PruneRecords(context.Background(), noiseBefore, allBefore, batch)
		if err != nil {
			t.Fatal(err)
		}
		total += n
		if n == 0 {
			return total
		}
	}
	t.Fatal("still deleting after 500 batches")
	return 0
}

// The sweep deletes exactly: every record older than the general window, and noise older than
// the noise window. Nothing else, whatever the batch size.
func TestLiveSyncPruneDeletesExactlyTheTwoRules(t *testing.T) {
	w := newLocationWorld(t)
	repo := NewLiveSyncRepository(w.db.Pool)
	now := time.Now()
	day := 24 * time.Hour
	noiseBefore, allBefore := now.Add(-3*day), now.Add(-14*day)

	seedLiveSyncRows(t, w, "noise-fresh", livesync.CategoryEngineStartup, 40, now.Add(-time.Hour), 2*day)        // kept
	seedLiveSyncRows(t, w, "noise-mid", livesync.CategoryModelWarning, 40, now.Add(-3*day-time.Hour), 9*day)     // deleted by the noise rule
	seedLiveSyncRows(t, w, "noise-old", livesync.CategoryUnknown, 40, now.Add(-14*day-time.Hour), 5*day)         // deleted by either rule
	seedLiveSyncRows(t, w, "signal-fresh", livesync.CategoryShutdownComplete, 40, now.Add(-time.Hour), 2*day)    // kept
	seedLiveSyncRows(t, w, "signal-mid", livesync.CategoryScriptException, 40, now.Add(-3*day-time.Hour), 9*day) // kept: not noise
	seedLiveSyncRows(t, w, "signal-old", livesync.CategoryBootStarted, 40, now.Add(-14*day-time.Hour), 5*day)    // deleted by the general rule

	// A small batch, so both statements run across several calls.
	drainLiveSync(t, repo, noiseBefore, allBefore, 17)

	if got := liveSyncCount(t, w, `TRUE`); got != 120 {
		t.Fatalf("expected the 120 records inside their retention to remain, got %d", got)
	}
	if got := liveSyncCount(t, w, `detected_at < $2`, allBefore); got != 0 {
		t.Fatalf("%d record(s) older than the general window remain", got)
	}
	if got := liveSyncCount(t, w, `category = ANY($2) AND detected_at < $3`, LiveSyncNoiseCategories, noiseBefore); got != 0 {
		t.Fatalf("%d noise record(s) older than the noise window remain", got)
	}
	if got := liveSyncCount(t, w, `category = $2`, livesync.CategoryScriptException); got != 40 {
		t.Fatalf("signal between the two windows must be kept, %d of 40 remain", got)
	}

	// With the noise window no longer than the general one there is only one rule.
	seedLiveSyncRows(t, w, "short", livesync.CategoryEngineStartup, 10, now.Add(-2*day-time.Hour), time.Hour)
	drainLiveSync(t, NewLiveSyncRepository(w.db.Pool), now.Add(-5*day), now.Add(-2*day), 1000)
	if got := liveSyncCount(t, w, `detected_at < $2`, now.Add(-2*day)); got != 0 {
		t.Fatalf("%d record(s) older than the general window remain", got)
	}
}

// The remembered "noise is gone up to here" point only skips rows already proved absent: later
// sweeps still delete what crosses the noise window, signal past the general window is deleted
// whatever the point says, and the point expires.
func TestLiveSyncPruneProvenEmptyPointIsBoundedAndNeverSkipsDueRows(t *testing.T) {
	w := newLocationWorld(t)
	repo := NewLiveSyncRepository(w.db.Pool)
	clock := time.Now()
	repo.now = func() time.Time { return clock }
	day := 24 * time.Hour
	sweep := func() int64 {
		return drainLiveSync(t, repo, clock.Add(-3*day), clock.Add(-14*day), 5000)
	}

	sweep() // nothing of ours yet; establishes the point at (now - 3 days - margin)
	repo.pruneMu.Lock()
	cleared := repo.noiseCleared
	repo.pruneMu.Unlock()
	if cleared.IsZero() || cleared.After(clock.Add(-3*day)) {
		t.Fatalf("an empty sweep must record a proven-empty point behind the noise window, got %v", cleared)
	}

	// One hour later: noise that has just crossed the noise window, and signal past the general one.
	seedLiveSyncRows(t, w, "crossing", livesync.CategoryEngineStartup, 25, clock.Add(-3*day+30*time.Minute), 20*time.Minute)
	seedLiveSyncRows(t, w, "expired-signal", livesync.CategoryShutdownComplete, 25, clock.Add(-14*day+30*time.Minute), 20*time.Minute)
	clock = clock.Add(time.Hour)
	sweep()
	if got := liveSyncCount(t, w, `TRUE`); got != 0 {
		t.Fatalf("a later sweep must delete what has crossed either window since, %d remain", got)
	}

	// A noise record that turns up behind the point (it cannot through the watcher, whose
	// detected_at is the read time) is skipped while the point is fresh...
	seedLiveSyncRows(t, w, "late", livesync.CategoryEngineStartup, 5, clock.Add(-6*day), time.Minute)
	clock = clock.Add(time.Hour)
	sweep()
	if got := liveSyncCount(t, w, `TRUE`); got != 5 {
		t.Fatalf("expected the 5 late records still present while the point is fresh, got %d", got)
	}
	// ...and removed by the first sweep after the point has expired.
	clock = clock.Add(pruneClearedMaxAge)
	sweep()
	if got := liveSyncCount(t, w, `TRUE`); got != 0 {
		t.Fatalf("after the point expires the whole noise window is read again, %d late record(s) remain", got)
	}
	// A new repository (a new process) starts without the point.
	seedLiveSyncRows(t, w, "late-2", livesync.CategoryEngineStartup, 5, clock.Add(-6*day), time.Minute)
	drainLiveSync(t, NewLiveSyncRepository(w.db.Pool), clock.Add(-3*day), clock.Add(-14*day), 5000)
	if got := liveSyncCount(t, w, `TRUE`); got != 0 {
		t.Fatalf("a fresh repository reads the whole noise window, %d remain", got)
	}
}

// measuredPool is a second pool on the test database whose statements are captured, for reading
// the plan a repository call really used.
func measuredPool(t *testing.T, src *pgxpool.Pool) (*pgxpool.Pool, *measureCapture) {
	t.Helper()
	capture := &measureCapture{}
	cfg := src.Config().Copy()
	cfg.MaxConns, cfg.MinConns = 2, 0
	cfg.ConnConfig.Tracer = capture
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, capture
}

// With nothing to delete, a sweep must not read the table. Before Phase 2.2 the single OR
// statement read every row (a sequential scan of the highest-volume table, once per batch).
func TestLiveSyncPruneWithNothingExpiredReadsAlmostNothing(t *testing.T) {
	w := newLocationWorld(t)
	ctx := context.Background()
	now := time.Now()
	day := 24 * time.Hour
	t.Cleanup(func() {
		_, _ = w.db.Pool.Exec(context.Background(), `DELETE FROM live_sync_records WHERE server_id=$1`, w.serverID)
	})
	// 30,000 records, all inside their retention: noise within 3 days, signal within 14.
	seedLiveSyncRows(t, w, "noise", livesync.CategoryEngineStartup, 20000, now.Add(-time.Minute), 2*day+12*time.Hour)
	seedLiveSyncRows(t, w, "signal", livesync.CategoryScriptException, 10000, now.Add(-time.Minute), 13*day)
	// Clear what other tests left past its retention, then give the planner current statistics.
	drainLiveSync(t, NewLiveSyncRepository(w.db.Pool), now.Add(-3*day), now.Add(-14*day), 5000)
	if _, err := w.db.Pool.Exec(ctx, `VACUUM (ANALYZE) live_sync_records`); err != nil {
		t.Fatal(err)
	}
	var total int64
	if err := w.db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM live_sync_records`).Scan(&total); err != nil {
		t.Fatal(err)
	}

	pool, capture := measuredPool(t, w.db.Pool)
	repo := NewLiveSyncRepository(pool)
	for pass, name := range []string{"first sweep of a process", "sweep after the range was proved empty"} {
		capture.take()
		n, err := repo.PruneRecords(ctx, now.Add(-3*day), now.Add(-14*day), 5000)
		if err != nil || n != 0 {
			t.Fatalf("%s: deleted=%d err=%v", name, n, err)
		}
		statements, _ := capture.take()
		var res measureResult
		explainCall(ctx, t, pool, statements, &res)
		t.Logf("%s: table rows=%d, rows examined=%d, shared buffers=%d, scans=%v", name, total, res.RowsExamined, res.SharedBuffers, res.Scans)
		// The first sweep reads the signal rows between the two windows (10,000 x 10/13 here) and
		// no noise row; later sweeps read only the margin behind the noise window.
		limit := total / 3
		if pass == 1 {
			limit = total / 50
		}
		if res.RowsExamined > limit {
			t.Fatalf("%s examined %d of %d rows (limit %d): the sweep is reading rows it cannot delete\n%v", name, res.RowsExamined, total, limit, res.Plans)
		}
	}
}

// The all-servers statement returns, for each server, exactly what the per-server statement does,
// and keeps the guild scope: a server asked for under another guild yields nothing.
func TestLiveSyncFamilyStatsForServersMatchesPerServerAndKeepsScope(t *testing.T) {
	a, b := newLocationWorld(t), newLocationWorld(t)
	repo := NewLiveSyncRepository(a.db.Pool)
	ctx := context.Background()
	now := time.Now()
	const file = "dayzps/config/DayZServer_PS4_x64_2026-09-24_04-15-07.RPT"
	commit := func(w *locationWorld, family string, recs ...livesync.StoredRecord) {
		t.Helper()
		for i := range recs {
			recs[i].Family = family
		}
		src := livesync.SourceState{Family: family, SourceFile: file + family, RemotePath: file, Checkpoint: 1000, AttachedAt: now}
		if _, err := repo.CommitSource(ctx, w.guildID, w.serverID, src, recs); err != nil {
			t.Fatal(err)
		}
	}
	commit(a, livesync.FamilyRPT,
		lsRecord(a.serverID, file, 10, livesync.CategoryModelWarning, livesync.StatusParsed, livesync.DeliveryLive, now.Add(-10*time.Minute)),
		lsRecord(a.serverID, file, 20, livesync.CategoryShutdownComplete, livesync.StatusParsed, livesync.DeliveryBackfill, now.Add(-20*time.Minute)),
		lsRecord(a.serverID, file, 30, livesync.CategoryUnknown, livesync.StatusUnknown, livesync.DeliveryLive, now.Add(-30*time.Minute)),
		lsRecord(a.serverID, file, 40, livesync.CategoryUnknown, livesync.StatusUnknown, livesync.DeliveryLive, now.Add(-8*time.Hour))) // outside the window
	commit(a, livesync.FamilyScript,
		lsRecord(a.serverID, file, 50, livesync.CategoryScriptException, livesync.StatusParsed, livesync.DeliveryLive, now.Add(-5*time.Minute)))
	commit(b, livesync.FamilyRPT,
		lsRecord(b.serverID, file, 10, livesync.CategoryModelWarning, livesync.StatusParsed, livesync.DeliveryLive, now.Add(-15*time.Minute)),
		lsRecord(b.serverID, file, 20, livesync.CategoryModelWarning, livesync.StatusParsed, livesync.DeliveryLive, now.Add(-16*time.Minute)))

	since := now.Add(-6 * time.Hour)
	// The same server twice must not double its counts.
	got, err := repo.FamilyStatsForServers(ctx, []LiveSyncServerScope{{a.guildID, a.serverID}, {b.guildID, b.serverID}, {a.guildID, a.serverID}}, since)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []*locationWorld{a, b} {
		want, err := repo.FamilyStats(ctx, w.guildID, w.serverID, since)
		if err != nil {
			t.Fatal(err)
		}
		if len(want) == 0 {
			t.Fatal("fixture: the per-server statement returned nothing")
		}
		if !reflect.DeepEqual(got[w.serverID], want) {
			t.Fatalf("server %d:\n batched %+v\n single  %+v", w.serverID, got[w.serverID], want)
		}
	}
	if len(got) != 2 {
		keys := make([]int64, 0, len(got))
		for k := range got {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		t.Fatalf("expected exactly the two servers asked for, got %v", keys)
	}
	if rpt := got[a.serverID][0]; rpt.Family != livesync.FamilyRPT || rpt.Records != 3 || rpt.Backfill != 1 || rpt.Unknown != 1 {
		t.Fatalf("server A RPT figures: %+v", rpt)
	}

	// Server A named under guild B's id: no record is read for it.
	crossed, err := repo.FamilyStatsForServers(ctx, []LiveSyncServerScope{{b.guildID, a.serverID}}, since)
	if err != nil {
		t.Fatal(err)
	}
	if len(crossed) != 0 {
		t.Fatalf("a server under the wrong guild must return nothing, got %+v", crossed)
	}
	if none, err := repo.FamilyStatsForServers(ctx, nil, since); err != nil || len(none) != 0 {
		t.Fatalf("no servers asked for: %v %v", none, err)
	}
}
