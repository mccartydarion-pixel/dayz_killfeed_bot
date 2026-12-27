package repository

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// CaseEvidenceBatchItem is one evidence line of a batch. LineStart is the offset of the line's
// first byte, so a line that cannot be stored leaves exactly its own bytes uncovered.
type CaseEvidenceBatchItem struct {
	Input     CaseEvidenceInput
	LineStart int64
}

// CaseEvidenceBatch is the evidence of one contiguous part of one ADM file, bytes FromOffset
// (inclusive) to ToOffset (exclusive). Every line in that part was read; Items are those that are
// evidence, in log order. A part without any evidence line is still worth storing: "nothing to
// record here" is a statement about the log that a missing part cannot make.
type CaseEvidenceBatch struct {
	GuildID, ServerID    int64
	SourceID             string
	FromOffset, ToOffset int64
	// BuildLines: build actions were being collected, so their absence means something.
	BuildLines bool
	// ParserVersion names the rules that decided which lines are evidence.
	ParserVersion int
	// ReadAt is when the part was downloaded; players in it were seen then, not when it is stored.
	ReadAt time.Time
	Items  []CaseEvidenceBatchItem
}

// CaseEvidenceRejection is a line that was not stored and never will be by retrying.
type CaseEvidenceRejection struct {
	LineStart, EndOffset int64
	EventType            string
	Err                  error
}

type CaseEvidenceBatchResult struct {
	Inserted, Replayed int
	Rejected           []CaseEvidenceRejection
	// Holes is how many uncovered parts lie between the covered parts of this source.
	Holes int
}

// CaseEvidenceRange is one covered part of an ADM file.
type CaseEvidenceRange struct {
	FromOffset, ToOffset int64
	BuildLines           bool
	ParserVersion        int
}

// ErrCaseEvidenceBatchInvalid: the batch can never be stored as it is.
var ErrCaseEvidenceBatchInvalid = errors.New("invalid C.A.S.E. evidence batch")

const caseEvidenceStatementGroup = 200

// CaseEvidencePermanent reports whether storing the same batch again would fail the same way.
func CaseEvidencePermanent(err error) bool {
	return errors.Is(err, ErrCaseEvidenceBatchInvalid) || caseEvidenceDataError(err)
}

// caseEvidenceDataError: PostgreSQL refused the values (classes 22 and 23), not the moment. A
// player removed between being looked up and being referenced is the exception: the next attempt
// looks it up again.
func caseEvidenceDataError(err error) bool {
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || len(pg.Code) != 5 {
		return false
	}
	if pg.Code == "23503" && strings.Contains(pg.ConstraintName, "player") {
		return false
	}
	return pg.Code[:2] == "22" || pg.Code[:2] == "23"
}

// RecordCaseEvidenceBatch stores a batch and the record of the bytes it covers in one transaction:
// coverage never claims more than was stored. Replays are confirmed, not duplicated. A line that
// cannot be stored (conflict with the stored evidence, values the table refuses) is returned in
// Rejected and left out of the coverage; the other lines are stored.
//
// The killfeed writes the same players rows. The players are therefore resolved before the
// transaction, one short statement at a time, so that no players row stays locked while the
// evidence is written: a slow evidence write must never make a kill wait.
func (r *CaseEvidenceRepository) RecordCaseEvidenceBatch(ctx context.Context, b CaseEvidenceBatch) (CaseEvidenceBatchResult, error) {
	if r == nil || r.pool == nil {
		return CaseEvidenceBatchResult{}, errors.New("C.A.S.E. repository unavailable")
	}
	if b.GuildID <= 0 || b.ServerID <= 0 || b.SourceID == "" || b.FromOffset < 0 || b.ToOffset <= b.FromOffset || b.ParserVersion <= 0 {
		return CaseEvidenceBatchResult{}, ErrCaseEvidenceBatchInvalid
	}
	at := b.FromOffset
	for _, it := range b.Items {
		in := it.Input
		if in.GuildID != b.GuildID || in.ServerID != b.ServerID || in.SourceID != b.SourceID ||
			it.LineStart < at || in.SourceEndOffset <= it.LineStart || in.SourceEndOffset > b.ToOffset {
			return CaseEvidenceBatchResult{}, fmt.Errorf("%w: line outside its batch", ErrCaseEvidenceBatchInvalid)
		}
		at = in.SourceEndOffset
	}
	players, refused, err := r.resolveCaseEvidencePlayers(ctx, b)
	if err != nil {
		return CaseEvidenceBatchResult{}, fmt.Errorf("resolve players: %w", err)
	}
	out, err := r.storeCaseEvidenceBatch(ctx, b, players, refused, false)
	if caseEvidenceDataError(err) {
		// One refused line fails the whole group: store line by line to find it.
		out, err = r.storeCaseEvidenceBatch(ctx, b, players, refused, true)
	}
	return out, err
}

// resolveCaseEvidencePlayers returns the row id of every player in the batch, creating the missing
// ones. refused holds the ids PostgreSQL cannot store. Outside any transaction on purpose
// (RecordCaseEvidenceBatch).
func (r *CaseEvidenceRepository) resolveCaseEvidencePlayers(ctx context.Context, b CaseEvidenceBatch) (map[string]int64, map[string]error, error) {
	names := map[string]string{}
	refused := map[string]error{}
	var ids []string
	for _, it := range b.Items {
		for _, p := range []CaseEvidencePerson{it.Input.Subject, it.Input.Actor, it.Input.Target} {
			if p.DayZID == "" {
				continue
			}
			if !utf8.ValidString(p.DayZID) || strings.ContainsRune(p.DayZID, 0) {
				refused[p.DayZID] = errors.New("player id is not storable text")
				continue
			}
			if _, seen := names[p.DayZID]; !seen {
				names[p.DayZID] = p.Name
				ids = append(ids, p.DayZID)
			}
		}
	}
	found := make(map[string]int64, len(ids))
	if len(ids) == 0 {
		return found, refused, nil
	}
	slices.Sort(ids)
	rows, err := r.pool.Query(ctx, `SELECT dayz_player_id,id FROM players WHERE guild_id=$1 AND dayz_player_id=ANY($2)`, b.GuildID, ids)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var dayz string
		var id int64
		if err = rows.Scan(&dayz, &id); err != nil {
			rows.Close()
			return nil, nil, err
		}
		found[dayz] = id
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, nil, err
	}
	seenAt := b.ReadAt.UTC()
	if b.ReadAt.IsZero() {
		seenAt = time.Now().UTC()
	}
	known := make([]int64, 0, len(found))
	for _, id := range found {
		known = append(known, id)
	}
	if len(known) > 0 {
		// SKIP LOCKED: a row another writer holds is being marked as seen by that writer. This
		// statement never waits for one, so it cannot be part of a deadlock with a kill.
		if _, err = r.pool.Exec(ctx, `
			UPDATE players SET last_seen_at=$2 WHERE id IN (
			  SELECT id FROM players WHERE id=ANY($1) AND (last_seen_at IS NULL OR last_seen_at<$2)
			  ORDER BY id FOR NO KEY UPDATE SKIP LOCKED)`, known, seenAt); err != nil {
			return nil, nil, err
		}
	}
	for _, dayz := range ids {
		if _, ok := found[dayz]; ok {
			continue
		}
		// One statement per new player: nothing is held while it waits for another writer that is
		// creating the same player.
		var id int64
		err = r.pool.QueryRow(ctx, `
			INSERT INTO players(guild_id,dayz_player_id,display_name,last_seen_at) VALUES($1,$2,$3,$4)
			ON CONFLICT(guild_id,dayz_player_id) DO UPDATE
			  SET last_seen_at=GREATEST(players.last_seen_at,EXCLUDED.last_seen_at)
			RETURNING id`, b.GuildID, dayz, caseBounded(names[dayz], 128), seenAt).Scan(&id)
		if caseEvidenceDataError(err) {
			refused[dayz] = err
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		found[dayz] = id
	}
	return found, refused, nil
}

func (r *CaseEvidenceRepository) storeCaseEvidenceBatch(ctx context.Context, b CaseEvidenceBatch, players map[string]int64, refused map[string]error, lineByLine bool) (CaseEvidenceBatchResult, error) {
	var out CaseEvidenceBatchResult
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	// One writer per source at a time (two processes overlap during a deploy): the ranges below
	// are read, joined and written back, and both writers insert the same evidence keys.
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`,
		"case_evidence_coverage:"+strconv.FormatInt(b.GuildID, 10)+":"+strconv.FormatInt(b.ServerID, 10)+":"+b.SourceID); err != nil {
		return out, err
	}

	reject := func(it CaseEvidenceBatchItem, err error) {
		out.Rejected = append(out.Rejected, CaseEvidenceRejection{LineStart: it.LineStart, EndOffset: it.Input.SourceEndOffset, EventType: it.Input.EventType, Err: err})
	}
	type prepared struct {
		item CaseEvidenceBatchItem
		args []any
	}
	lines := make([]prepared, 0, len(b.Items))
	for _, it := range b.Items {
		if err := validateCaseEvidence(it.Input); err != nil {
			reject(it, err)
			continue
		}
		var bad error
		ref := func(p CaseEvidencePerson) *int64 {
			if p.DayZID == "" {
				return nil
			}
			if id, ok := players[p.DayZID]; ok {
				return &id
			}
			bad = refused[p.DayZID]
			return nil
		}
		subject, actor, target := ref(it.Input.Subject), ref(it.Input.Actor), ref(it.Input.Target)
		if bad != nil {
			reject(it, bad)
			continue
		}
		lines = append(lines, prepared{it, caseEvidenceArgs(it.Input, subject, actor, target)})
	}

	var replays []CaseEvidenceBatchItem
	count := func(it CaseEvidenceBatchItem, err error) error {
		if errors.Is(err, pgx.ErrNoRows) {
			replays = append(replays, it)
			return nil
		}
		if err == nil {
			out.Inserted++
		}
		return err
	}
	if lineByLine {
		for _, l := range lines {
			var id int64
			sp, err := tx.Begin(ctx) // savepoint
			if err != nil {
				return out, err
			}
			err = count(l.item, sp.QueryRow(ctx, insertCaseEvidenceSQL, l.args...).Scan(&id))
			if err != nil {
				if rb := sp.Rollback(ctx); rb != nil {
					return out, rb
				}
				if !caseEvidenceDataError(err) {
					return out, err
				}
				reject(l.item, err)
				continue
			}
			if err = sp.Commit(ctx); err != nil {
				return out, err
			}
		}
	} else {
		for group := range slices.Chunk(lines, caseEvidenceStatementGroup) {
			q := &pgx.Batch{}
			for _, l := range group {
				q.Queue(insertCaseEvidenceSQL, l.args...)
			}
			res := tx.SendBatch(ctx, q)
			for _, l := range group {
				var id int64
				if err = count(l.item, res.QueryRow().Scan(&id)); err != nil {
					_ = res.Close()
					return out, fmt.Errorf("persist C.A.S.E. evidence: %w", err)
				}
			}
			if err = res.Close(); err != nil {
				return out, fmt.Errorf("persist C.A.S.E. evidence: %w", err)
			}
		}
	}
	if err = verifyCaseEvidenceReplays(ctx, tx, b, replays, &out, reject); err != nil {
		return out, err
	}

	slices.SortFunc(out.Rejected, func(x, y CaseEvidenceRejection) int { return int(x.LineStart - y.LineStart) })
	from := b.FromOffset
	for _, rej := range out.Rejected {
		if err = extendCaseEvidenceCoverage(ctx, tx, b, from, rej.LineStart); err != nil {
			return out, err
		}
		from = rej.EndOffset
	}
	if err = extendCaseEvidenceCoverage(ctx, tx, b, from, b.ToOffset); err != nil {
		return out, err
	}
	ranges, err := caseEvidenceCoverage(ctx, tx, b.GuildID, b.ServerID, b.SourceID)
	if err != nil {
		return out, err
	}
	out.Holes = caseEvidenceInnerHoles(ranges)
	return out, tx.Commit(ctx)
}

// verifyCaseEvidenceReplays compares every line that was already stored with the evidence at its
// position, in one read.
func verifyCaseEvidenceReplays(ctx context.Context, tx pgx.Tx, b CaseEvidenceBatch, replays []CaseEvidenceBatchItem, out *CaseEvidenceBatchResult, reject func(CaseEvidenceBatchItem, error)) error {
	if len(replays) == 0 {
		return nil
	}
	offsets := make([]int64, len(replays))
	for i, it := range replays {
		offsets[i] = it.Input.SourceEndOffset
	}
	rows, err := tx.Query(ctx, `SELECT source_end_offset,line_sha256,event_type,build_action,build_object,build_target,build_tool
	  FROM case_evidence_events WHERE guild_id=$1 AND server_id=$2 AND source_id=$3 AND source_end_offset=ANY($4)`,
		b.GuildID, b.ServerID, b.SourceID, offsets)
	if err != nil {
		return fmt.Errorf("verify replay: %w", err)
	}
	defer rows.Close()
	prior := make(map[int64]caseEvidencePrior, len(replays))
	for rows.Next() {
		var offset int64
		var p caseEvidencePrior
		if err = rows.Scan(&offset, &p.hash, &p.eventType, &p.build.Action, &p.build.Object, &p.build.Target, &p.build.Tool); err != nil {
			return fmt.Errorf("verify replay: %w", err)
		}
		prior[offset] = p
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("verify replay: %w", err)
	}
	for _, it := range replays {
		p, ok := prior[it.Input.SourceEndOffset]
		if !ok {
			return errors.New("verify replay: stored evidence not found")
		}
		if err := p.matches(it.Input); err != nil {
			reject(it, err)
			continue
		}
		out.Replayed++
	}
	return nil
}

// extendCaseEvidenceCoverage records [from,to), joined with every recorded part it touches, so a
// log read without interruption stays one row.
func extendCaseEvidenceCoverage(ctx context.Context, tx pgx.Tx, b CaseEvidenceBatch, from, to int64) error {
	if to <= from {
		return nil
	}
	_, err := tx.Exec(ctx, `
		WITH touched AS (
		  DELETE FROM case_evidence_coverage
		  WHERE guild_id=$1 AND server_id=$2 AND source_id=$3 AND build_lines=$4 AND parser_version=$5
		    AND from_offset<=$7 AND to_offset>=$6
		  RETURNING from_offset,to_offset,created_at)
		INSERT INTO case_evidence_coverage(guild_id,server_id,source_id,build_lines,parser_version,from_offset,to_offset,created_at)
		SELECT $1,$2,$3,$4,$5,LEAST($6::bigint,MIN(from_offset)),GREATEST($7::bigint,MAX(to_offset)),COALESCE(MIN(created_at),NOW()) FROM touched`,
		b.GuildID, b.ServerID, b.SourceID, b.BuildLines, b.ParserVersion, from, to)
	if err != nil {
		return fmt.Errorf("record C.A.S.E. coverage: %w", err)
	}
	return nil
}

type caseEvidenceQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func caseEvidenceCoverage(ctx context.Context, q caseEvidenceQuerier, guildID, serverID int64, sourceID string) ([]CaseEvidenceRange, error) {
	rows, err := q.Query(ctx, `SELECT from_offset,to_offset,build_lines,parser_version FROM case_evidence_coverage
	  WHERE guild_id=$1 AND server_id=$2 AND source_id=$3 ORDER BY from_offset,to_offset`, guildID, serverID, sourceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[CaseEvidenceRange])
}

// Coverage returns the covered parts of one ADM file, by offset. None means "not proven": the
// evidence was written before coverage was recorded, or not collected at all.
func (r *CaseEvidenceRepository) Coverage(ctx context.Context, guildID, serverID int64, sourceID string) ([]CaseEvidenceRange, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("C.A.S.E. repository unavailable")
	}
	return caseEvidenceCoverage(ctx, r.pool, guildID, serverID, sourceID)
}

// CaseEvidenceGaps returns the parts of [from,through) that ranges (ordered by FromOffset) do not
// cover. With buildLines, only parts where build actions were collected count as covered.
func CaseEvidenceGaps(ranges []CaseEvidenceRange, from, through int64, buildLines bool) []CaseEvidenceRange {
	var gaps []CaseEvidenceRange
	at := from
	for _, c := range ranges {
		if buildLines && !c.BuildLines || c.ToOffset <= at {
			continue
		}
		if c.FromOffset >= through {
			break
		}
		if c.FromOffset > at {
			gaps = append(gaps, CaseEvidenceRange{FromOffset: at, ToOffset: c.FromOffset})
		}
		at = c.ToOffset
	}
	if at < through {
		gaps = append(gaps, CaseEvidenceRange{FromOffset: at, ToOffset: through})
	}
	return gaps
}

func caseEvidenceInnerHoles(ranges []CaseEvidenceRange) int {
	if len(ranges) == 0 {
		return 0
	}
	last := ranges[0].ToOffset
	for _, c := range ranges {
		last = max(last, c.ToOffset)
	}
	return len(CaseEvidenceGaps(ranges, ranges[0].FromOffset, last, false))
}
