package killfeed

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// fakeBatchStore keeps what it is given, or does what fn says.
type fakeBatchStore struct {
	mu     sync.Mutex
	stored []repository.CaseEvidenceBatch
	calls  int
	fn     func(ctx context.Context, call int, b repository.CaseEvidenceBatch) (repository.CaseEvidenceBatchResult, error)
}

func (s *fakeBatchStore) RecordCaseEvidenceBatch(ctx context.Context, b repository.CaseEvidenceBatch) (repository.CaseEvidenceBatchResult, error) {
	s.mu.Lock()
	s.calls++
	call, fn := s.calls, s.fn
	s.mu.Unlock()
	res := repository.CaseEvidenceBatchResult{Inserted: len(b.Items)}
	if fn != nil {
		var err error
		if res, err = fn(ctx, call, b); err != nil {
			return res, err
		}
	}
	s.mu.Lock()
	s.stored = append(s.stored, b)
	s.mu.Unlock()
	return res, nil
}

func (s *fakeBatchStore) batches() []repository.CaseEvidenceBatch {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]repository.CaseEvidenceBatch(nil), s.stored...)
}

// evPart is a part [from,to) of source holding n lines of ten bytes from its start.
func evPart(source string, from, to int64, n int) repository.CaseEvidenceBatch {
	b := repository.CaseEvidenceBatch{GuildID: 1, ServerID: 2, SourceID: source, FromOffset: from, ToOffset: to, ParserVersion: 1, ReadAt: time.Now()}
	for i := range int64(n) {
		b.Items = append(b.Items, repository.CaseEvidenceBatchItem{LineStart: from + i*10,
			Input: repository.CaseEvidenceInput{GuildID: 1, ServerID: 2, SourceID: source, SourceEndOffset: from + (i+1)*10}})
	}
	return b
}

func fastQueue(s EvidenceBatchStore) *EvidenceQueue {
	q := NewEvidenceQueue(s, 2)
	q.retryFirst, q.retryMax, q.drainBudget = time.Millisecond, 4*time.Millisecond, 200*time.Millisecond
	return q
}

func runQueue(q *EvidenceQueue) (wait func(t *testing.T)) {
	done := make(chan struct{})
	go func() { defer close(done); q.Run() }()
	return func(t *testing.T) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("queue did not stop")
		}
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

func TestEvidenceQueueHandOffNeverWaitsForTheStore(t *testing.T) {
	s := &fakeBatchStore{fn: func(ctx context.Context, _ int, _ repository.CaseEvidenceBatch) (repository.CaseEvidenceBatchResult, error) {
		<-ctx.Done() // a hung database
		return repository.CaseEvidenceBatchResult{}, ctx.Err()
	}}
	q := fastQueue(s)
	wait := runQueue(q)
	start := time.Now()
	for i := range int64(500) {
		q.HandOff(evPart("a", i*100, i*100+100, 5))
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("500 hand-offs took %s with a hung store", took)
	}
	start = time.Now()
	q.Close()
	wait(t)
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("a hung store held the stop for %s", took)
	}
	if h := q.Health(); h.DroppedLines != 2500 || h.Lines != 0 || h.Stored != 0 {
		t.Fatalf("everything unwritten must be counted: %+v", h)
	}
}

func TestEvidenceQueueRetriesInOrderUntilStored(t *testing.T) {
	s := &fakeBatchStore{fn: func(_ context.Context, call int, b repository.CaseEvidenceBatch) (repository.CaseEvidenceBatchResult, error) {
		if call <= 4 {
			return repository.CaseEvidenceBatchResult{}, errors.New("connection refused")
		}
		return repository.CaseEvidenceBatchResult{Inserted: len(b.Items)}, nil
	}}
	q := fastQueue(s)
	for i := range int64(3) {
		q.HandOff(evPart("a", i*100, i*100+100, 5))
	}
	wait := runQueue(q)
	eventually(t, "all stored", func() bool { return q.Health().Stored == 15 })
	q.Close()
	wait(t)
	for i, b := range s.batches() {
		if b.FromOffset != int64(i)*100 {
			t.Fatalf("part %d stored out of order: %+v", i, b)
		}
	}
	if h := q.Health(); h.Retries != 4 || h.DroppedBatches != 0 {
		t.Fatalf("%+v", h)
	}
}

func TestEvidenceQueueFullDropsTheNewestAndCounts(t *testing.T) {
	q := fastQueue(&fakeBatchStore{})
	q.maxLines = 10
	q.HandOff(evPart("a", 0, 1000, 50)) // larger than the queue, alone: accepted
	q.HandOff(evPart("a", 1000, 1100, 5))
	if h := q.Health(); h.Lines != 50 || h.DroppedBatches != 1 || h.DroppedLines != 5 || h.HighWater != 50 {
		t.Fatalf("%+v", h)
	}
	q.maxLines, q.maxBatches = 1000, 2
	q.HandOff(evPart("b", 0, 100, 1))
	q.HandOff(evPart("c", 0, 100, 1))
	if h := q.Health(); h.DroppedBatches != 2 {
		t.Fatalf("part limit not applied: %+v", h)
	}
}

func TestEvidenceQueueJoinsPartsWithoutLines(t *testing.T) {
	s := &fakeBatchStore{}
	q := fastQueue(s)
	for i := range int64(5000) { // hours of quiet polls during an outage
		q.HandOff(evPart("a", i*10, i*10+10, 0))
	}
	q.HandOff(evPart("a", 50_000, 50_100, 3)) // joins: the waiting part has no line
	q.HandOff(evPart("a", 50_100, 50_200, 3)) // does not: both hold lines, read at different times
	q.HandOff(evPart("a", 50_300, 50_400, 0)) // does not: bytes are missing between them
	q.Close()
	runQueue(q)(t)
	got := s.batches()
	if len(got) != 3 || got[0].FromOffset != 0 || got[0].ToOffset != 50_100 || len(got[0].Items) != 3 ||
		got[1].FromOffset != 50_100 || got[2].FromOffset != 50_300 {
		t.Fatalf("%d parts: %+v", len(got), got)
	}
}

func TestEvidenceQueueSplitsABacklogIntoContiguousParts(t *testing.T) {
	s := &fakeBatchStore{}
	q := fastQueue(s)
	q.partLines = 4
	q.HandOff(evPart("a", 0, 500, 10))
	q.Close()
	runQueue(q)(t)
	at, lines := int64(0), 0
	for _, b := range s.batches() {
		if b.FromOffset != at {
			t.Fatalf("hole or overlap at %d: %+v", at, b)
		}
		at, lines = b.ToOffset, lines+len(b.Items)
	}
	if at != 500 || lines != 10 || len(s.batches()) != 3 {
		t.Fatalf("to=%d lines=%d parts=%d", at, lines, len(s.batches()))
	}
}

// Neither a part that can never be stored nor a panic stops the parts behind it.
func TestEvidenceQueueSurvivesUnstorablePartAndPanic(t *testing.T) {
	s := &fakeBatchStore{fn: func(_ context.Context, call int, b repository.CaseEvidenceBatch) (repository.CaseEvidenceBatchResult, error) {
		switch call {
		case 1:
			return repository.CaseEvidenceBatchResult{}, fmt.Errorf("x: %w", repository.ErrCaseEvidenceBatchInvalid)
		case 2:
			panic("boom")
		}
		return repository.CaseEvidenceBatchResult{Inserted: len(b.Items)}, nil
	}}
	q := fastQueue(s)
	for i := range int64(3) {
		q.HandOff(evPart("a", i*100, i*100+100, 2))
	}
	q.Close()
	runQueue(q)(t)
	if h := q.Health(); h.Stored != 2 || h.DroppedBatches != 2 || h.Retries != 0 {
		t.Fatalf("%+v", h)
	}
}

func TestEvidenceQueueDrainsOnCloseAndRefusesAfter(t *testing.T) {
	s := &fakeBatchStore{}
	q := fastQueue(s)
	q.HandOff(evPart("a", 0, 100, 5))
	q.Close()
	q.Close()
	q.HandOff(evPart("a", 100, 200, 5))
	runQueue(q)(t)
	if h := q.Health(); h.Stored != 5 || h.DroppedLines != 5 {
		t.Fatalf("%+v", h)
	}
	var none *EvidenceQueue
	none.Close()
	none.HandOff(evPart("a", 0, 1, 0))
	if none.Health() != (EvidenceQueueHealth{}) || none.ServerID() != 0 {
		t.Fatal("a nil queue must be inert")
	}
}

type sinkRecorder struct {
	parts  []repository.CaseEvidenceBatch
	onHand func()
}

func (s *sinkRecorder) HandOff(b repository.CaseEvidenceBatch) {
	s.parts = append(s.parts, b)
	if s.onHand != nil {
		s.onHand()
	}
}

type checkpointFunc func(DurableCheckpoint)

func (f checkpointFunc) LoadADMCheckpoint(context.Context, int64, int64) (*DurableCheckpoint, error) {
	return nil, nil
}
func (f checkpointFunc) SaveADMCheckpoint(_ context.Context, _, _ int64, _ string, cp DurableCheckpoint) error {
	f(cp)
	return nil
}

// A log read through the real download path: evidence is handed over before the checkpoint is
// saved, identical hits stay separate, every byte of the read is covered exactly once.
func TestEngineHandsEvidenceOverBeforeTheCheckpoint(t *testing.T) {
	first := "AdminLog started on 2026-09-23 at 16:00:00\n"
	e, fake := newFakeEngine(first, int64(len(first)))
	e.parser = NewADMParser()
	var order []string
	sink := &sinkRecorder{onHand: func() { order = append(order, "evidence") }}
	e.SetDurableCheckpoint(checkpointFunc(func(DurableCheckpoint) { order = append(order, "checkpoint") }), 11, 22)
	e.SetEvidenceSink(sink)
	poll := func() {
		t.Helper()
		if err := e.PollOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	poll()
	poll()
	order, sink.parts = nil, nil
	grown := first + caseTestHit + "\r\n\n" + caseTestHit + "\n" + "noise\n" + "16:31:00 | Player \"half"
	fake.content, fake.logs[0].Size = []byte(grown), int64(len(grown))
	poll()
	if len(sink.parts) != 1 || strings.Join(order, ",") != "evidence,checkpoint" {
		t.Fatalf("order=%v parts=%+v", order, sink.parts)
	}
	b := sink.parts[0]
	complete := int64(strings.LastIndex(grown, "\n") + 1)
	if b.FromOffset != int64(len(first)) || b.ToOffset != complete || len(b.Items) != 2 || b.GuildID != 11 || b.ServerID != 22 ||
		b.BuildLines || b.ParserVersion != caseEvidenceParserVersion || b.ReadAt.IsZero() {
		t.Fatalf("part: %+v", b)
	}
	for i, it := range b.Items {
		if line := strings.TrimRight(grown[it.LineStart:it.Input.SourceEndOffset], "\r\n"); line != caseTestHit {
			t.Fatalf("item %d does not address its own line: %q", i, line)
		}
	}
	poll()
	if len(sink.parts) != 1 {
		t.Fatalf("a poll without new lines covers nothing: %+v", sink.parts)
	}
}

// Evidence of a line whose kill could not be stored is left to the read that repeats the line, and
// nothing collected for one log is handed over under another.
func TestHandOffEvidenceStopsAtTheCheckpoint(t *testing.T) {
	e := NewEngine(nil, "svc", NewADMParser())
	e.SetDurableCheckpoint(nil, 11, 22)
	sink := &sinkRecorder{}
	e.SetEvidenceSink(sink)
	const path = "/ftproot/dayzps/config/a.ADM"
	collect := func() {
		e.beginEvidencePart(path, 0)
		for _, end := range []int64{200, 400} {
			if _, err := e.processLineAt(caseTestHit, path, end); err != nil {
				t.Fatal(err)
			}
		}
	}
	collect()
	e.handOffEvidence("/noftp/dayzps/config/a.ADM", 200) // the same file through its other mount
	if len(sink.parts) != 1 || sink.parts[0].ToOffset != 200 || len(sink.parts[0].Items) != 1 {
		t.Fatalf("%+v", sink.parts)
	}
	collect()
	e.handOffEvidence("/ftproot/dayzps/config/b.ADM", 400)
	e.handOffEvidence(path, 400) // already discarded
	collect()
	e.handOffEvidence(path, 9000) // past anything read
	collect()
	e.handOffEvidence(path, 0)
	if len(sink.parts) != 1 {
		t.Fatalf("unproven coverage handed over: %+v", sink.parts[1:])
	}
}

func TestEngineEvidenceSinkKeepsTheBuildOptIn(t *testing.T) {
	for _, build := range []bool{false, true} {
		e := NewEngine(nil, "svc", NewADMParser())
		e.SetDurableCheckpoint(nil, 11, 22)
		sink := &sinkRecorder{}
		e.SetEvidenceSink(sink)
		e.SetBuildEvidenceEnabled(build)
		const path = "/ftproot/dayzps/config/a.ADM"
		e.beginEvidencePart(path, 0)
		if _, err := e.processLineAt(caseTestBuild, path, 100); err != nil {
			t.Fatal(err)
		}
		e.handOffEvidence(path, 100)
		if len(sink.parts) != 1 || sink.parts[0].BuildLines != build || (len(sink.parts[0].Items) == 1) != build {
			t.Fatalf("build=%v: %+v", build, sink.parts)
		}
	}
}

// The killfeed runs its real restart scenario with an evidence database that never answers: every
// kill is posted once, in order, and within the scenario's own deadline.
func TestKillfeedUnaffectedByHungEvidenceStore(t *testing.T) {
	t.Parallel()
	fx, apiURL, svc := newRestartFixture(t, 90000191)
	db := fakeRestartDB()
	bot := startTestBot(t, apiURL, svc, db, db.stores[0], db.checkpoints)
	q := fastQueue(&fakeBatchStore{fn: func(ctx context.Context, _ int, _ repository.CaseEvidenceBatch) (repository.CaseEvidenceBatchResult, error) {
		<-ctx.Done()
		return repository.CaseEvidenceBatchResult{}, ctx.Err()
	}})
	bot.engine.SetEvidenceSink(q)
	wait := runQueue(q)
	bot.pollUntilKills(t, "start", 0)
	want := fx.AddKills(40)
	start := time.Now()
	bot.pollUntilKills(t, "hung evidence store", 40)
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("kills took %s", took)
	}
	if got := bot.killVictims(); !sameNames(got, want) {
		t.Fatalf("order changed: %v", got)
	}
	if q.Health().Lines == 0 {
		t.Fatal("the evidence of the kills should be waiting")
	}
	q.Close()
	wait(t)
}
