package database

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Lock-wait sampling (Phase 2.2). A client cannot see from a statement's duration whether the
// server was working or waiting for a lock another transaction holds. The sampler answers that for
// statements that are already slow: while at least one statement of this process has been running
// for lockSampleAfter, it asks pg_stat_activity - on one connection of its own, outside the pool,
// so a saturated pool cannot starve it - which of those backends are waiting on a lock.
//
// Bounds: one goroutine, one extra connection opened on first use and closed after
// lockProbeIdleClose without a probe, at most one small catalog query per lockSampleInterval and
// none at all while no statement is slow. The result is a sampled lower bound: a wait shorter than
// the interval can be missed, and each sighting counts as one interval.
// DB_LOCK_WAIT_SAMPLING=off turns it off.

const (
	lockSampleInterval = 250 * time.Millisecond
	lockSampleAfter    = 100 * time.Millisecond
	lockProbeTimeout   = 2 * time.Second
	lockProbeRetry     = 15 * time.Second
	lockProbeIdleClose = 5 * time.Minute
)

func lockSamplingEnabled() bool {
	return !strings.EqualFold(strings.TrimSpace(os.Getenv("DB_LOCK_WAIT_SAMPLING")), "off")
}

// lockProbe reports, for the given backend PIDs, the lock wait event of each one that is waiting
// on a lock right now.
type lockProbe func(ctx context.Context, pids []uint32) (map[uint32]string, error)

// slowInFlightPIDs lists the backends whose current statement started at least lockSampleAfter ago.
func (t *queryTracer) slowInFlightPIDs(now time.Time) []uint32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	var pids []uint32
	for _, cs := range t.conns {
		if cs.pid != 0 && !cs.stmtStart.IsZero() && now.Sub(cs.stmtStart) >= lockSampleAfter {
			pids = append(pids, cs.pid)
		}
	}
	return pids
}

// sampleLockWaits runs one sampling round. It reports whether a probe was sent.
func (t *queryTracer) sampleLockWaits(ctx context.Context, now time.Time, probe lockProbe) (probed bool, err error) {
	pids := t.slowInFlightPIDs(now)
	if len(pids) == 0 {
		return false, nil
	}
	t.lockProbes.Add(1)
	waiting, err := probe(ctx, pids)
	if err != nil {
		t.lockProbeErrors.Add(1)
		return true, err
	}
	if len(waiting) == 0 {
		return true, nil
	}
	t.mu.Lock()
	for _, cs := range t.conns {
		// Only a statement that was already running when the PIDs were collected: a statement
		// that started since then on the same backend is not the one that was seen waiting.
		if event, ok := waiting[cs.pid]; ok && !cs.stmtStart.IsZero() && now.Sub(cs.stmtStart) >= lockSampleAfter {
			cs.lockSamples++
			cs.lockEvent = event
		}
	}
	t.mu.Unlock()
	return true, nil
}

// runLockSampler samples until ctx ends. connect opens the sampler's own connection.
func (t *queryTracer) runLockSampler(ctx context.Context, connect func(context.Context) (*pgx.Conn, error)) {
	t.lockSampling.Store(true)
	defer t.lockSampling.Store(false)
	var (
		conn      *pgx.Conn
		retryAt   time.Time
		lastProbe time.Time
	)
	closeConn := func() {
		if conn != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			_ = conn.Close(closeCtx)
			cancel()
			conn = nil
		}
	}
	defer closeConn()
	probe := func(ctx context.Context, pids []uint32) (map[uint32]string, error) {
		if conn == nil {
			c, err := connect(ctx)
			if err != nil {
				return nil, err
			}
			conn = c
		}
		ids := make([]int32, len(pids))
		for i, p := range pids {
			ids[i] = int32(p)
		}
		rows, err := conn.Query(ctx, `SELECT pid, COALESCE(wait_event, '') FROM pg_stat_activity WHERE pid = ANY($1::int4[]) AND wait_event_type = 'Lock'`, ids)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[uint32]string{}
		for rows.Next() {
			var pid int32
			var event string
			if err := rows.Scan(&pid, &event); err != nil {
				return nil, err
			}
			out[uint32(pid)] = event
		}
		return out, rows.Err()
	}
	ticker := time.NewTicker(lockSampleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if now.Before(retryAt) {
				continue
			}
			probeCtx, cancel := context.WithTimeout(ctx, lockProbeTimeout)
			probed, err := t.sampleLockWaits(probeCtx, now, probe)
			cancel()
			switch {
			case err != nil:
				// The sampler is a diagnostic: a failure only pauses it. Statement timing goes on.
				closeConn()
				retryAt = now.Add(lockProbeRetry)
			case probed:
				lastProbe = now
			case conn != nil && now.Sub(lastProbe) >= lockProbeIdleClose:
				closeConn()
			}
		}
	}
}
