package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// KillSummaryRepository counts one server's persisted kills per hour over a rolling window
// (docs/KILL_SUMMARY.md). Read-only; one aggregate statement served by
// idx_kills_server_event_window.
type KillSummaryRepository struct{ pool *pgxpool.Pool }

func NewKillSummaryRepository(pool *pgxpool.Pool) *KillSummaryRepository {
	return &KillSummaryRepository{pool: pool}
}

// MaxKillSummaryHours bounds the window a caller may ask for.
const MaxKillSummaryHours = 48

// KillsPerHour returns `hours` counts, oldest first, of the kills rows of one guild + server whose
// time lies in (end - hours, end]. Bucket i covers (end-(hours-i)h, end-(hours-1-i)h]: a bucket's
// start is exclusive and its end inclusive, so the buckets never overlap, a kill exactly at `end`
// is in the last bucket and a kill exactly `hours` before `end` is outside the window.
//
// The rows and the time are the ones the recent-kills read lists (handleAntiCheatOverview): every
// kills row of the guild + server, timed by COALESCE(event_time, created_at). A replayed log line
// cannot count twice: kills is UNIQUE(guild_id, event_fingerprint) at write time.
func (r *KillSummaryRepository) KillsPerHour(ctx context.Context, guildID, serverID int64, end time.Time, hours int) ([]int64, error) {
	if hours < 1 || hours > MaxKillSummaryHours {
		return nil, fmt.Errorf("kill summary: hours %d out of range", hours)
	}
	rows, err := r.pool.Query(ctx, `
SELECT ($4::int - 1 - floor(extract(epoch FROM ($3::timestamptz - k.t)) / 3600))::int AS bucket, COUNT(*)
FROM (SELECT COALESCE(event_time, created_at) AS t FROM kills
      WHERE guild_id=$1 AND server_id=$2
        AND COALESCE(event_time, created_at) > $3::timestamptz - make_interval(hours => $4::int)
        AND COALESCE(event_time, created_at) <= $3::timestamptz) k
GROUP BY 1`, guildID, serverID, end.UTC(), hours)
	if err != nil {
		return nil, fmt.Errorf("kill summary: %w", err)
	}
	defer rows.Close()
	out := make([]int64, hours)
	for rows.Next() {
		var bucket int
		var n int64
		if err := rows.Scan(&bucket, &n); err != nil {
			return nil, fmt.Errorf("kill summary scan: %w", err)
		}
		if bucket < 0 || bucket >= hours {
			return nil, fmt.Errorf("kill summary: bucket %d outside 0..%d", bucket, hours-1)
		}
		out[bucket] += n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("kill summary rows: %w", err)
	}
	return out, nil
}
