//go:build integration

package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/database"
)

type evidenceBatchWorld struct {
	*testing.T
	ctx         context.Context
	db          *database.DB
	repo        *CaseEvidenceRepository
	guild       int64
	server, two int64
}

func newEvidenceBatchWorld(t *testing.T) evidenceBatchWorld {
	t.Helper()
	db, _ := newLocationTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	w := evidenceBatchWorld{T: t, ctx: ctx, db: db, repo: NewCaseEvidenceRepository(db.Pool)}
	n := time.Now().UnixNano()
	var err error
	if w.guild, err = NewGuildRepository(db.Pool).UpsertGuild(ctx, GuildRecord{DiscordGuildID: fmt.Sprintf("evb-%d", n)}); err != nil {
		t.Fatal(err)
	}
	for i, id := range []*int64{&w.server, &w.two} {
		s, err := NewServerRepository(db.Pool).UpsertGameServer(ctx, GameServer{GuildID: w.guild, Provider: "fixture",
			ProviderServiceID: fmt.Sprintf("evb-%d-%d", n, i), Game: "dayz", Platform: "PLAYSTATION", Status: "CONNECTED", Active: true})
		if err != nil {
			t.Fatal(err)
		}
		*id = s.ID
	}
	return w
}

func f64(v float64) *float64 { return &v }

// batch is lines of 100 bytes from offset from; every third is a build line, the others hits.
func (w evidenceBatchWorld) batch(server int64, source string, from int64, lines int) CaseEvidenceBatch {
	b := CaseEvidenceBatch{GuildID: w.guild, ServerID: server, SourceID: source, FromOffset: from, ToOffset: from + int64(lines)*100,
		BuildLines: true, ParserVersion: 1, ReadAt: time.Now().Add(-10 * time.Second)}
	for i := from / 100; i < from/100+int64(lines); i++ { // a line is the same whichever batch holds it
		start := i * 100
		sum := sha256.Sum256(fmt.Appendf(nil, "%s-%d", source, start))
		in := CaseEvidenceInput{GuildID: w.guild, ServerID: server, SourceID: source, SourceEndOffset: start + 100,
			LineSHA256: hex.EncodeToString(sum[:]), EventType: "PLAYER_HIT", ADMClock: "10:00:00",
			Actor:  CaseEvidencePerson{DayZID: fmt.Sprintf("p%d", i%7), Name: "Shooter ✓", X: f64(1.5), Z: f64(2.5), Altitude: f64(3)},
			Target: CaseEvidencePerson{DayZID: fmt.Sprintf("p%d", (i+1)%7), Name: "Victim"}, Weapon: "AKM", Damage: f64(28.8605), HP: f64(float64(i))}
		if i%3 == 2 {
			in.EventType, in.Target, in.Weapon, in.Damage, in.HP = "BUILD_ACTION", CaseEvidencePerson{}, "", nil, nil
			in.Subject, in.Actor = in.Actor, CaseEvidencePerson{}
			in.Build = &CaseBuildEvidence{Action: "Built", Object: "Wall", Target: "Fence", Tool: "Hatchet"}
		}
		b.Items = append(b.Items, CaseEvidenceBatchItem{Input: in, LineStart: start})
	}
	return b
}

func (w evidenceBatchWorld) store(b CaseEvidenceBatch) CaseEvidenceBatchResult {
	w.Helper()
	res, err := w.repo.RecordCaseEvidenceBatch(w.ctx, b)
	if err != nil {
		w.Fatal(err)
	}
	return res
}

func (w evidenceBatchWorld) covered(server int64, source string) [][2]int64 {
	w.Helper()
	ranges, err := w.repo.Coverage(w.ctx, w.guild, server, source)
	if err != nil {
		w.Fatal(err)
	}
	var out [][2]int64
	for _, r := range ranges {
		out = append(out, [2]int64{r.FromOffset, r.ToOffset})
	}
	return out
}

func (w evidenceBatchWorld) wantCovered(server int64, source string, want ...[2]int64) {
	w.Helper()
	if got := w.covered(server, source); !slices.Equal(got, want) {
		w.Fatalf("covered %v, want %v", got, want)
	}
}

func (w evidenceBatchWorld) rows(server int64) []string {
	w.Helper()
	rows, err := w.db.Pool.Query(w.ctx, `SELECT (to_jsonb(e)-'id'-'server_id'-'ingested_at')::text FROM case_evidence_events e WHERE server_id=$1 ORDER BY id`, server)
	if err != nil {
		w.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			w.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func TestCaseEvidenceBatchStoresTheSameRowsAsLineByLine(t *testing.T) {
	w := newEvidenceBatchWorld(t)
	for _, it := range w.batch(w.two, "a.ADM", 0, 450).Items {
		if err := w.repo.RecordCaseEvidence(w.ctx, it.Input); err != nil {
			t.Fatal(err)
		}
	}
	if res := w.store(w.batch(w.server, "a.ADM", 0, 450)); res.Inserted != 450 || res.Replayed != 0 || len(res.Rejected) != 0 || res.Holes != 0 {
		t.Fatalf("%+v", res)
	}
	one, batched := w.rows(w.two), w.rows(w.server)
	if len(one) != 450 || !reflect.DeepEqual(one, batched) {
		t.Fatalf("rows differ: %d and %d\n%s\n%s", len(one), len(batched), one[0], batched[0])
	}
	if got := w.covered(w.two, "a.ADM"); got != nil {
		t.Fatalf("the line-by-line path proves nothing: %v", got)
	}
}

func TestCaseEvidenceBatchCoverageJoinsAndShowsHoles(t *testing.T) {
	w := newEvidenceBatchWorld(t)
	w.store(w.batch(w.server, "a.ADM", 0, 5))
	w.store(w.batch(w.server, "a.ADM", 500, 5))
	w.wantCovered(w.server, "a.ADM", [2]int64{0, 1000})
	// 1000-1500 was lost.
	if res := w.store(w.batch(w.server, "a.ADM", 1500, 5)); res.Holes != 1 {
		t.Fatalf("%+v", res)
	}
	w.wantCovered(w.server, "a.ADM", [2]int64{0, 1000}, [2]int64{1500, 2000})
	// A re-read across the hole closes it, and stores nothing twice.
	if res := w.store(w.batch(w.server, "a.ADM", 500, 12)); res.Inserted != 5 || res.Replayed != 7 || res.Holes != 0 {
		t.Fatalf("%+v", res)
	}
	w.wantCovered(w.server, "a.ADM", [2]int64{0, 2000})
	if n := len(w.rows(w.server)); n != 20 {
		t.Fatalf("%d rows, want 20", n)
	}
	// A part without evidence lines is coverage too.
	empty := w.batch(w.server, "a.ADM", 2000, 1)
	empty.Items = nil
	w.store(empty)
	w.wantCovered(w.server, "a.ADM", [2]int64{0, 2100})
	w.wantCovered(w.two, "a.ADM")
	w.wantCovered(w.server, "b.ADM")
}

func TestCaseEvidenceBatchRefusedLineLeavesOnlyItsOwnHole(t *testing.T) {
	w := newEvidenceBatchWorld(t)
	b := w.batch(w.server, "a.ADM", 0, 10)
	b.Items[3].Input.Weapon = "AK\x00M"              // PostgreSQL refuses the text
	b.Items[6].Input.BoundaryKind = "NOT_A_BOUNDARY" // violates the table's CHECK
	b.Items[8].Input.Build = &CaseBuildEvidence{Action: "Exploded", Object: "Wall"}
	res := w.store(b)
	if res.Inserted != 7 || len(res.Rejected) != 3 || res.Holes != 3 {
		t.Fatalf("%+v", res)
	}
	w.wantCovered(w.server, "a.ADM", [2]int64{0, 300}, [2]int64{400, 600}, [2]int64{700, 800}, [2]int64{900, 1000})

	c := w.batch(w.server, "c.ADM", 0, 3)
	c.Items[1].Input.Actor.DayZID = "new\x00player"
	if res := w.store(c); res.Inserted != 2 || len(res.Rejected) != 1 {
		t.Fatalf("%+v", res)
	}

	// A line that changed at a stored position: the stored evidence stands and the rest is kept.
	d := w.batch(w.server, "a.ADM", 0, 12)
	d.Items[0].Input.LineSHA256 = d.Items[1].Input.LineSHA256
	res = w.store(d)
	if len(res.Rejected) != 1 || !errors.Is(res.Rejected[0].Err, ErrCaseEvidenceConflict) || res.Inserted != 5 || res.Replayed != 6 {
		t.Fatalf("%+v", res)
	}
}

func TestCaseEvidenceBatchStoresNothingWithoutItsCoverage(t *testing.T) {
	w := newEvidenceBatchWorld(t)
	b := w.batch(w.server, "a.ADM", 0, 5)
	b.Items[2].LineStart = 5000
	if _, err := w.repo.RecordCaseEvidenceBatch(w.ctx, b); !errors.Is(err, ErrCaseEvidenceBatchInvalid) {
		t.Fatalf("err = %v", err)
	}
	// A server that was deleted meanwhile can never be written: every line is refused and nothing is
	// retried; without lines the coverage itself is refused.
	gone := w.batch(w.server+1_000_000, "a.ADM", 0, 5)
	if res := w.store(gone); res.Inserted != 0 || len(res.Rejected) != 5 {
		t.Fatalf("%+v", res)
	}
	gone.Items = nil
	if _, err := w.repo.RecordCaseEvidenceBatch(w.ctx, gone); !CaseEvidencePermanent(err) {
		t.Fatalf("err = %v", err)
	}
	// The process dies inside the transaction: neither evidence nor coverage.
	ctx, cancel := context.WithCancel(w.ctx)
	hold, err := w.db.Pool.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback(w.ctx)
	if _, err = hold.Exec(w.ctx, `LOCK TABLE case_evidence_coverage IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(300*time.Millisecond, cancel)
	if _, err = w.repo.RecordCaseEvidenceBatch(ctx, w.batch(w.server, "a.ADM", 0, 5)); err == nil || CaseEvidencePermanent(err) {
		t.Fatalf("err = %v", err)
	}
	_ = hold.Rollback(w.ctx)
	if n := len(w.rows(w.server)); n != 0 {
		t.Fatalf("%d evidence rows without coverage", n)
	}
	w.wantCovered(w.server, "a.ADM")
}

// Both directions of "a kill never waits for evidence": evidence does not wait for a players row a
// kill holds, and holds no players row while it is stuck itself.
func TestCaseEvidenceBatchNeverBlocksAKillOnPlayers(t *testing.T) {
	w := newEvidenceBatchWorld(t)
	w.store(w.batch(w.server, "a.ADM", 0, 14)) // the seven players exist

	kill, err := w.db.Pool.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer kill.Rollback(w.ctx)
	if _, err = kill.Exec(w.ctx, `UPDATE players SET last_seen_at=NOW() WHERE guild_id=$1`, w.guild); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
	defer cancel()
	if _, err = w.repo.RecordCaseEvidenceBatch(ctx, w.batch(w.server, "a.ADM", 1400, 14)); err != nil {
		t.Fatalf("evidence waited for a kill's player rows: %v", err)
	}
	if err = kill.Commit(w.ctx); err != nil {
		t.Fatal(err)
	}

	stuck, err := w.db.Pool.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stuck.Rollback(w.ctx)
	if _, err = stuck.Exec(w.ctx, `LOCK TABLE case_evidence_coverage IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := w.repo.RecordCaseEvidenceBatch(w.ctx, w.batch(w.server, "a.ADM", 2800, 14))
		done <- err
	}()
	// Wait until the evidence transaction has its rows inserted and is blocked on coverage.
	for blocked := false; !blocked; time.Sleep(5 * time.Millisecond) {
		if err := w.db.Pool.QueryRow(w.ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database()
		  AND wait_event_type='Lock' AND query LIKE '%INSERT INTO case_evidence_coverage%')`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	for i := range 7 {
		if _, err := NewPlayerRepository(w.db.Pool).UpsertPlayer(ctx, w.guild, fmt.Sprintf("p%d", i), "Renamed", time.Now()); err != nil {
			t.Fatalf("a kill's player upsert waited for evidence: %v", err)
		}
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("player upserts took %s behind a stuck evidence write", took)
	}
	_ = stuck.Rollback(w.ctx)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Two processes write the same log during a deploy while kills upsert the same players.
func TestCaseEvidenceBatchOverlappingWritersAndKills(t *testing.T) {
	w := newEvidenceBatchWorld(t)
	var writers, kills sync.WaitGroup
	stop := make(chan struct{})
	for k := range 3 {
		kills.Add(1)
		go func() {
			defer kills.Done()
			players := NewPlayerRepository(w.db.Pool)
			for i := k; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := players.UpsertPlayer(w.ctx, w.guild, fmt.Sprintf("p%d", 6-i%7), "Name", time.Now()); err != nil {
					t.Errorf("kill writer: %v", err)
					return
				}
			}
		}()
	}
	for _, step := range []int{7, 11} { // different read boundaries, as two pollers have
		writers.Add(1)
		go func() {
			defer writers.Done()
			for at := 0; at < 300; at += step {
				if _, err := w.repo.RecordCaseEvidenceBatch(w.ctx, w.sliceBatch(at, min(step, 300-at))); err != nil {
					t.Errorf("evidence writer: %v", err)
					return
				}
			}
		}()
	}
	writers.Wait()
	close(stop)
	kills.Wait()
	if n := len(w.rows(w.server)); n != 300 {
		t.Fatalf("%d rows, want 300", n)
	}
	w.wantCovered(w.server, "a.ADM", [2]int64{0, 30_000})
}

// sliceBatch is lines [at,at+n) of one fixed 300-line log.
func (w evidenceBatchWorld) sliceBatch(at, n int) CaseEvidenceBatch {
	b := w.batch(w.server, "a.ADM", 0, 300)
	b.Items = b.Items[at : at+n]
	b.FromOffset, b.ToOffset = int64(at)*100, int64(at+n)*100
	return b
}

// A tournament-sized download, and what it costs next to one write per line.
func TestCaseEvidenceBatchTournamentDownload(t *testing.T) {
	w := newEvidenceBatchWorld(t)
	start := time.Now()
	if res := w.store(w.batch(w.server, "a.ADM", 0, 5900)); res.Inserted != 5900 {
		t.Fatalf("%+v", res)
	}
	batched := time.Since(start)
	start = time.Now()
	for _, it := range w.batch(w.two, "a.ADM", 0, 590).Items {
		if err := w.repo.RecordCaseEvidence(w.ctx, it.Input); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("5900 lines in one batch: %s; 590 lines one by one: %s", batched, time.Since(start))
	if batched > evidenceTestBudget {
		t.Fatalf("5900 lines took %s", batched)
	}
}

const evidenceTestBudget = 15 * time.Second
