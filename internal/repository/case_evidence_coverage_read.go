package repository

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yourname/dayz-killfeed/internal/caseintel"
)

const (
	// caseCoverageSettle: evidence is stored seconds after the killfeed has read it. While the
	// writer is keeping up, the newest part of the log is not missing, only not stored yet.
	caseCoverageSettle  = 2 * time.Minute
	caseCoverageMaxRows = 5_000
)

// CaseCoverageRequest names the part of a server's evidence a caller is about to judge.
type CaseCoverageRequest struct {
	GuildID, ServerID int64
	// Since is when the oldest evidence of the period was stored. Sources are the logs that
	// evidence came from; they are read whatever their age.
	Since   time.Time
	Sources []string
	// Collecting: evidence collection is on for this server, so what the killfeed has read must have
	// a record. Off, the newest part of the log never gets one.
	Collecting bool
	// SourceID turns a stored log path into the source id its evidence is stored under.
	SourceID func(path string) string
	Now      time.Time
}

// EvidenceCoverage reads what is recorded about the logs of a period and decides which parts were
// lost. Read the evidence first: this must not be older than what it is asked about.
//
// A part without a record was lost only if nothing else explains it. Evidence rows inside it mean
// they were stored before coverage was recorded (by the writer that waited for each line, removed
// since; rows and their record are now stored together), and before
// the first record of a server there was no record to miss. Both are left as not proven.
func (r *CaseEvidenceRepository) EvidenceCoverage(ctx context.Context, in CaseCoverageRequest) (*caseintel.EvidenceCoverage, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("C.A.S.E. repository unavailable")
	}
	if in.GuildID <= 0 || in.ServerID <= 0 || in.SourceID == nil || in.Now.IsZero() {
		return nil, errors.New("invalid C.A.S.E. coverage scope")
	}
	// The position before the records: a part stored in between then only covers more than needed.
	position, err := NewCheckpointRepository(r.pool).LoadADMCheckpoint(ctx, in.GuildID, in.ServerID)
	if err != nil {
		return nil, err
	}
	current := ""
	if position != nil && position.Filename != "" && position.ProcessedOffset > 0 {
		current = in.SourceID(position.Filename)
	}
	var first, last *time.Time
	if err = r.pool.QueryRow(ctx, `SELECT MIN(created_at),MAX(updated_at) FROM case_evidence_coverage WHERE guild_id=$1 AND server_id=$2`,
		in.GuildID, in.ServerID).Scan(&first, &last); err != nil {
		return nil, fmt.Errorf("read C.A.S.E. coverage: %w", err)
	}
	sources := append(slices.Clone(in.Sources), current)
	rows, err := r.pool.Query(ctx, `
		SELECT source_id,from_offset,to_offset,build_lines,created_at,updated_at FROM case_evidence_coverage
		WHERE guild_id=$1 AND server_id=$2 AND (source_id=ANY($3) OR source_id IN (
		  SELECT source_id FROM case_evidence_coverage WHERE guild_id=$1 AND server_id=$2 AND updated_at>=$4))
		ORDER BY source_id,from_offset,to_offset LIMIT $5`, in.GuildID, in.ServerID, sources, in.Since, caseCoverageMaxRows+1)
	if err != nil {
		return nil, fmt.Errorf("read C.A.S.E. coverage: %w", err)
	}
	defer rows.Close()
	out := &caseintel.EvidenceCoverage{Sources: map[string]caseintel.SourceCoverage{}}
	n := 0
	for rows.Next() {
		var source string
		var part caseintel.CoveredRange
		var created, updated time.Time
		if err = rows.Scan(&source, &part.From, &part.To, &part.BuildLines, &created, &updated); err != nil {
			return nil, err
		}
		s := out.Sources[source]
		s.Ranges = append(s.Ranges, part)
		if s.FirstStoredAt.IsZero() || created.Before(s.FirstStoredAt) {
			s.FirstStoredAt = created
		}
		if updated.After(s.LastStoredAt) {
			s.LastStoredAt = updated
		}
		out.Sources[source] = s
		n++
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if n > caseCoverageMaxRows {
		return nil, errors.New("too many C.A.S.E. coverage records for one read")
	}

	settling := last != nil && in.Now.Sub(*last) < caseCoverageSettle
	if current != "" && in.Collecting && first != nil && !settling {
		s := out.Sources[current]
		s.ReadTo = position.ProcessedOffset
		out.Sources[current] = s
	}

	type part struct {
		source   string
		from, to int64
	}
	var missing []part
	for source, s := range out.Sources {
		at := int64(0)
		for i, c := range s.Ranges {
			// The first log ever recorded was usually open when recording began.
			if c.From > at && (i > 0 || s.FirstStoredAt.After(*first)) {
				missing = append(missing, part{source, at, c.From})
			}
			at = max(at, c.To)
		}
		if s.ReadTo > at {
			missing = append(missing, part{source, at, s.ReadTo})
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	names, from, to := make([]string, len(missing)), make([]int64, len(missing)), make([]int64, len(missing))
	for i, m := range missing {
		names[i], from[i], to[i] = m.source, m.from, m.to
	}
	found, err := r.pool.Query(ctx, `
		SELECT h.i FROM unnest($3::text[],$4::bigint[],$5::bigint[]) WITH ORDINALITY AS h(source,from_offset,to_offset,i)
		WHERE NOT EXISTS (SELECT 1 FROM case_evidence_events e WHERE e.guild_id=$1 AND e.server_id=$2 AND e.source_id=h.source
		  AND e.source_end_offset>h.from_offset AND e.source_end_offset<=h.to_offset) ORDER BY h.i`,
		in.GuildID, in.ServerID, names, from, to)
	if err != nil {
		return nil, fmt.Errorf("read C.A.S.E. coverage: %w", err)
	}
	lost, err := pgx.CollectRows(found, pgx.RowTo[int64])
	if err != nil {
		return nil, err
	}
	for _, i := range lost {
		m := missing[i-1]
		s := out.Sources[m.source]
		s.Lost = append(s.Lost, caseintel.CoveredRange{From: m.from, To: m.to})
		out.Sources[m.source] = s
	}
	return out, nil
}
