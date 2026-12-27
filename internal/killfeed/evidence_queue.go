package killfeed

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// EvidenceBatchStore stores the evidence of one part of an ADM file together with the record of
// the bytes it covers (repository.CaseEvidenceRepository).
type EvidenceBatchStore interface {
	RecordCaseEvidenceBatch(context.Context, repository.CaseEvidenceBatch) (repository.CaseEvidenceBatchResult, error)
}

const (
	// evidenceQueueMaxLines bounds the memory of one server's queue: about 25 times the largest
	// download measured on a tournament server (815 evidence lines).
	evidenceQueueMaxLines = 20_000
	// evidenceQueueMaxBatches bounds the parts that hold no line (they are joined while they are
	// contiguous, so this is reached only by constant file changes during an outage).
	evidenceQueueMaxBatches = 1_000
	// evidencePartLines is how much one transaction stores, so a long backlog makes progress.
	evidencePartLines    = 1_000
	evidenceStoreTimeout = 30 * time.Second
	evidenceRetryFirst   = time.Second
	evidenceRetryMax     = 30 * time.Second
	// evidenceDrainBudget is how long a stopping worker's evidence may still be written.
	evidenceDrainBudget = 5 * time.Second
)

// EvidenceQueue writes C.A.S.E. evidence behind the killfeed. HandOff never blocks and never
// fails: the poll loop, the kill cards and the ADM checkpoint do not depend on evidence. What
// cannot be written is lost, and the loss is visible: the part of the log has no coverage record.
//
// One writer per server, one database connection at a time, parts stored in log order. A failed
// write is retried until it succeeds or the worker stops.
type EvidenceQueue struct {
	store    EvidenceBatchStore
	serverID int64

	maxLines, maxBatches, partLines int
	retryFirst, retryMax            time.Duration
	drainBudget                     time.Duration

	// writes is the context of every write; it ends drainBudget after Close, not with the worker.
	writes     context.Context
	stopWrites context.CancelFunc
	closing    chan struct{}
	wake       chan struct{}

	mu       sync.Mutex
	pending  []queuedEvidence
	inFlight *queuedEvidence
	closed   bool
	health   EvidenceQueueHealth
}

type queuedEvidence struct {
	batch repository.CaseEvidenceBatch
	at    time.Time
}

// EvidenceQueueHealth is a point-in-time snapshot. Counters are since the worker started.
type EvidenceQueueHealth struct {
	Lines, Capacity, HighWater int
	// OldestAge is how long the oldest part not yet stored has waited.
	OldestAge time.Duration
	Stored    int64 // lines written
	Replayed  int64 // lines already stored, confirmed
	Rejected  int64 // lines refused (conflict or unstorable values)
	// DroppedBatches and DroppedLines were never written: queue full, unstorable, or still waiting
	// when the worker stopped.
	DroppedBatches, DroppedLines int64
	Retries                      int64
	LastStoredAt                 time.Time
	// Holes is how many uncovered parts lie inside the ADM file last written to.
	Holes int
}

func NewEvidenceQueue(store EvidenceBatchStore, serverID int64) *EvidenceQueue {
	writes, stop := context.WithCancel(context.Background())
	return &EvidenceQueue{store: store, serverID: serverID,
		maxLines: evidenceQueueMaxLines, maxBatches: evidenceQueueMaxBatches, partLines: evidencePartLines,
		retryFirst: evidenceRetryFirst, retryMax: evidenceRetryMax, drainBudget: evidenceDrainBudget,
		writes: writes, stopWrites: stop, closing: make(chan struct{}), wake: make(chan struct{}, 1)}
}

func (q *EvidenceQueue) ServerID() int64 {
	if q == nil {
		return 0
	}
	return q.serverID
}

// HandOff gives the queue one read part of a log. It never blocks. The queue owns b.Items after it.
func (q *EvidenceQueue) HandOff(b repository.CaseEvidenceBatch) {
	if q == nil || b.ToOffset <= b.FromOffset {
		return
	}
	q.mu.Lock()
	reason := ""
	waiting := q.health.Lines
	switch {
	case q.closed:
		reason = "stopped"
	case q.joinTail(b):
	case waiting > 0 && waiting+len(b.Items) > q.maxLines, len(q.pending) >= q.maxBatches:
		reason = "queue_full"
	default:
		q.pending = append(q.pending, queuedEvidence{batch: b, at: time.Now()})
	}
	if reason == "" {
		q.health.Lines += len(b.Items)
		q.health.HighWater = max(q.health.HighWater, q.health.Lines)
	}
	q.mu.Unlock()
	if reason != "" {
		q.dropped(b, reason, nil)
		return
	}
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// joinTail adds b to the newest waiting part when it continues it and at most one of them holds
// lines (their read times differ). It keeps an outage from filling the queue with empty parts.
func (q *EvidenceQueue) joinTail(b repository.CaseEvidenceBatch) bool {
	if len(q.pending) == 0 || q.health.Lines+len(b.Items) > q.maxLines {
		return false
	}
	t := &q.pending[len(q.pending)-1].batch
	if t.SourceID != b.SourceID || t.GuildID != b.GuildID || t.ServerID != b.ServerID || t.ToOffset != b.FromOffset ||
		t.BuildLines != b.BuildLines || t.ParserVersion != b.ParserVersion || (len(t.Items) > 0 && len(b.Items) > 0) {
		return false
	}
	t.ToOffset = b.ToOffset
	if len(b.Items) > 0 {
		t.Items, t.ReadAt = b.Items, b.ReadAt
	}
	return true
}

// Close ends intake. What is waiting is still written, for at most drainBudget from now; Run then
// returns. It does not wait and may be called more than once.
func (q *EvidenceQueue) Close() {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.closed = true
	close(q.closing)
	time.AfterFunc(q.drainBudget, q.stopWrites)
}

// Run writes until Close has been called and the queue is empty or its drain budget is spent.
func (q *EvidenceQueue) Run() {
	defer q.stopWrites()
	for {
		item, ok := q.next()
		if !ok {
			return
		}
		q.write(item)
		q.mu.Lock()
		q.inFlight = nil
		q.health.Lines -= len(item.batch.Items)
		q.mu.Unlock()
	}
}

func (q *EvidenceQueue) next() (queuedEvidence, bool) {
	for {
		q.mu.Lock()
		if len(q.pending) > 0 {
			item := q.pending[0]
			q.pending[0] = queuedEvidence{}
			q.pending = q.pending[1:]
			q.inFlight = &item
			q.mu.Unlock()
			return item, true
		}
		q.pending = nil
		closed := q.closed
		q.mu.Unlock()
		if closed {
			return queuedEvidence{}, false
		}
		select {
		case <-q.wake:
		case <-q.closing:
		}
	}
}

func (q *EvidenceQueue) write(item queuedEvidence) {
	stored := 0
	for _, part := range splitEvidence(item.batch, q.partLines) {
		if q.writePart(part) {
			stored += len(part.Items)
		}
	}
	if stored > 0 {
		slog.Info("component=case", "event", "evidence_batch_stored", "server_id", q.serverID,
			"lines", stored, "read_to_stored_ms", time.Since(item.batch.ReadAt).Milliseconds())
	}
}

// splitEvidence cuts a batch into contiguous parts of at most limit lines.
func splitEvidence(b repository.CaseEvidenceBatch, limit int) []repository.CaseEvidenceBatch {
	var parts []repository.CaseEvidenceBatch
	for len(b.Items) > limit {
		part := b
		part.Items = b.Items[:limit]
		part.ToOffset = part.Items[limit-1].Input.SourceEndOffset
		parts = append(parts, part)
		b.Items, b.FromOffset = b.Items[limit:], part.ToOffset
	}
	if b.ToOffset > b.FromOffset {
		parts = append(parts, b)
	}
	return parts
}

// writePart stores one part, retrying while the failure may pass. It reports whether it was stored.
func (q *EvidenceQueue) writePart(b repository.CaseEvidenceBatch) bool {
	wait := q.retryFirst
	for attempt := 1; ; attempt++ {
		res, err := q.storeOnce(b)
		if err == nil {
			q.noteStored(b, res)
			if attempt > 1 {
				slog.Info("component=case", "event", "evidence_write_recovered", "server_id", q.serverID, "attempts", attempt)
			}
			return true
		}
		if repository.CaseEvidencePermanent(err) || errors.Is(err, errEvidencePanic) {
			q.dropped(b, "unstorable", err)
			return false
		}
		if q.writes.Err() != nil {
			q.dropped(b, "stopped", err)
			return false
		}
		q.mu.Lock()
		q.health.Retries++
		q.mu.Unlock()
		slog.Warn("component=case", "event", "evidence_write_retry", "server_id", q.serverID,
			"attempt", attempt, "lines", len(b.Items), "retry_in", wait.String(), "err", err.Error())
		closing := q.closing
		select {
		case <-closing:
			// Stopping: no long waits, the budget is short.
			closing, wait = nil, min(wait, q.retryFirst/4)
		default:
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-closing: // stop began: try again at once
		case <-q.writes.Done():
		}
		timer.Stop()
		wait = min(wait*2, q.retryMax)
	}
}

var errEvidencePanic = errors.New("panic while storing evidence")

func (q *EvidenceQueue) storeOnce(b repository.CaseEvidenceBatch) (res repository.CaseEvidenceBatchResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w: %v", errEvidencePanic, r)
		}
	}()
	ctx, cancel := context.WithTimeout(q.writes, evidenceStoreTimeout)
	defer cancel()
	return q.store.RecordCaseEvidenceBatch(ctx, b)
}

func (q *EvidenceQueue) noteStored(b repository.CaseEvidenceBatch, res repository.CaseEvidenceBatchResult) {
	q.mu.Lock()
	q.health.Stored += int64(res.Inserted)
	q.health.Replayed += int64(res.Replayed)
	q.health.Rejected += int64(len(res.Rejected))
	q.health.LastStoredAt = time.Now()
	newHole := res.Holes > q.health.Holes
	q.health.Holes = res.Holes
	q.mu.Unlock()
	if newHole {
		slog.Warn("component=case", "event", "evidence_coverage_hole", "server_id", q.serverID, "source", b.SourceID, "holes", res.Holes)
	}
	// Never one line per refusal: a log rewritten in place refuses every line it holds.
	if len(res.Rejected) > 0 {
		first, conflicts := res.Rejected[0], 0
		for _, r := range res.Rejected {
			if errors.Is(r.Err, repository.ErrCaseEvidenceConflict) {
				conflicts++
			}
		}
		event := "evidence_lines_rejected"
		if conflicts > 0 {
			event = "evidence_integrity_conflict"
		}
		slog.Error("component=case", "event", event, "server_id", q.serverID, "source", b.SourceID, "lines", len(res.Rejected),
			"conflicts", conflicts, "first_event_type", first.EventType, "first_offset", first.EndOffset, "first_err", first.Err.Error())
	}
}

func (q *EvidenceQueue) dropped(b repository.CaseEvidenceBatch, reason string, err error) {
	q.mu.Lock()
	q.health.DroppedBatches++
	q.health.DroppedLines += int64(len(b.Items))
	q.mu.Unlock()
	args := []any{"event", "evidence_dropped", "server_id", q.serverID, "reason", reason, "source", b.SourceID,
		"from_offset", b.FromOffset, "to_offset", b.ToOffset, "lines", len(b.Items)}
	if err != nil {
		args = append(args, "err", err.Error())
	}
	slog.Error("component=case", args...)
}

func (q *EvidenceQueue) Health() EvidenceQueueHealth {
	if q == nil {
		return EvidenceQueueHealth{}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	h := q.health
	h.Capacity = q.maxLines
	if q.inFlight != nil {
		h.OldestAge = time.Since(q.inFlight.at)
	} else if len(q.pending) > 0 {
		h.OldestAge = time.Since(q.pending[0].at)
	}
	return h
}
