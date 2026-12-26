package killfeed

import (
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// BatchTracker follows one download batch (one ADM read) from the moment its bytes arrived to
// the moment every card it was meant to produce has a final state, and writes one log line per
// batch:
//
//	component=killfeed event=batch_processed server_id=… events=… cards=… cards_posted=…
//	read_to_last_card_queued_ms=… cards_posted_ms=… complete=… state=…
//
// Phase 2.1: a batch is followed by the identity of its cards, not by two counters. (The audited
// build compared "cards posted" with "cards queued"; a card sent twice was posted twice, and a
// batch of 94 cards was reported complete with 148 posted while most of its cards were still
// waiting.)
//
//   - A card belongs to its batch from the moment its feed takes it (CardIntended), which is
//     before the feed's publisher can see it. The batch is sealed when the engine has handed over
//     the last event of the read (BatchFinished).
//   - A card ends in exactly one final state: confirmed (Discord holds it, proven - CardConfirmed)
//     or closed with a reason (CardClosed: rejected, hidden by the display limit, unrouted, kept
//     for the next start, outcome unknown ...). The first final state stands; a second
//     confirmation of the same card adds nothing and is counted as a repeat.
//   - Attempts are a different unit: CardsAttempted counts card positions in requests, repeats
//     included. It never completes anything.
//
// The states a batch is reported in (BatchReport.State):
//
//	FULLY_DELIVERED          sealed, and every intended card is confirmed
//	NO_ELIGIBLE_CARDS        sealed, and the batch produced no card
//	SETTLED_WITH_EXCEPTIONS  sealed, every card has a final state, at least one is not a delivery
//	TIMED_OUT                sealed, cards still without a final state when the batch was given up
//	                         (older than batchLogTimeout, or pushed out by newer batches)
//
// and, only in Snapshot (never logged, the batch is still open):
//
//	PROCESSING               the read is not sealed yet
//	STILL_WAITING            sealed, cards still without a final state
//
// Old readers: events, cards, cards_posted, read_to_last_card_queued_ms, cards_posted_ms and
// complete keep their names. cards is the batch's distinct intended cards; cards_posted is the
// distinct cards confirmed (never more than cards); complete is true only for FULLY_DELIVERED and
// NO_ELIGIBLE_CARDS. Everything else is additive.
//
// Measurement only: it reads the timestamps and the card identity the pipeline already carries
// and never delays anything. A card is known here by an opaque id (its feed nonce); nothing about
// players or messages is kept. Memory is bounded: maxOpenBatches batches a server,
// maxBatchCards cards a batch (cards beyond that are counted, not followed, and such a batch is
// never reported fully delivered), and a short memory of reported batches so that a late
// confirmation is counted as late instead of opening a batch that never ends.
type BatchTracker struct {
	mu   sync.Mutex
	open map[int64][]*batchProgress // per server, oldest first
	now  func() time.Time
	// sink receives every batch instead of the log when set (tests).
	sink func(BatchReport)
	// reported remembers the last batches written, so that what arrives for them afterwards is
	// counted (late) and not taken for a new batch.
	reported []batchKey
	late     BatchLate
	// totals is what the server's reported batches came to, since the process first saw a
	// batch of the server (Phase 2.2). One small record a server.
	totals map[int64]*BatchTotals
}

// CardAttribution says which batch a confirmed card was counted in. Exactly one holds for a
// confirmation: the classes are mutually exclusive.
type CardAttribution uint8

const (
	// CardUnattributed: no batch of this process is known for the card - it carries no read
	// clock (a card restored or rebuilt after a restart, a card made without an event), its
	// batch was never sealed, or it lies beyond the tracker's bounds.
	CardUnattributed CardAttribution = iota
	// CardInBatch: the first final state of a member of an open batch.
	CardInBatch
	// CardAfterReport: a member of a batch that had already been reported without it (the
	// batch timed out, or had closed the card with a reason).
	CardAfterReport
	// CardRepeat: a member that was already confirmed. Not a new card.
	CardRepeat
)

// BatchTotals is one server's batches since Since: what was reported, and what is open now.
// Cards are distinct cards. A batch is counted once, when it is reported; the open ones are
// counted nowhere but in Open, OpenWaiting and OldestOpenReadAt.
type BatchTotals struct {
	// Since is when the process first saw a batch of the server: every count is "since then".
	Since time.Time
	// Reported batches by their final state.
	FullyDelivered, NoCards, WithExceptions, TimedOut int64
	// Cards of the reported batches: intended, confirmed inside their batch, closed with a
	// reason, and still without a final state when their batch timed out.
	CardsIntended, CardsConfirmed, CardsExcepted, CardsTimedOut int64
	// LateConfirmations is cards confirmed after their batch's report. They are in
	// CardsTimedOut or CardsExcepted of that report, never in CardsConfirmed.
	LateConfirmations int64
	// Unsealed is batches forgotten without a report: cards were taken for them and the read
	// never ended (it was interrupted). Their cards are not in any count above.
	Unsealed int64
	// Open is the batches not reported yet, OpenWaiting their cards without a final state,
	// OldestOpenReadAt when the oldest of them was read (zero when none is open).
	Open, OpenWaiting int
	OldestOpenReadAt  time.Time
}

type batchKey struct {
	serverID int64
	readAt   int64
}

// BatchLate counts what reached the tracker for a batch that had already been reported.
type BatchLate struct {
	// Confirmations is cards confirmed after their batch's report (it had timed out, or the card
	// had been closed with a reason and was confirmed after all).
	Confirmations int64
	// Other is every other late call (a card intended, closed or attempted after the report).
	Other int64
}

// Batch states (BatchReport.State).
const (
	BatchFullyDelivered = "FULLY_DELIVERED"
	BatchNoCards        = "NO_ELIGIBLE_CARDS"
	BatchWithExceptions = "SETTLED_WITH_EXCEPTIONS"
	BatchTimedOut       = "TIMED_OUT"
	BatchProcessing     = "PROCESSING"
	BatchStillWaiting   = "STILL_WAITING"
)

// BatchReport is one batch, as logged (or, from Snapshot, as it stands).
type BatchReport struct {
	ServerID int64
	// Events is the events of the read that were persisted. Cards is the distinct cards the feeds
	// took for it. Posted is the distinct cards confirmed delivered; it is never more than Cards.
	Events, Cards, Posted  int
	ReadToLastCardQueuedMs int64
	CardsPostedMs          int64
	// Complete: every intended card is confirmed (true as well for a batch without cards).
	Complete bool

	// State is one of the Batch* states. Waiting is the cards without a final state, Excepted
	// the cards closed without a delivery; Exceptions says how many for each reason
	// ("REJECTED:1,UNROUTED:2", sorted, "" when none).
	State      string
	Waiting    int
	Excepted   int
	Exceptions string
	// AttemptedPositions is card positions in send requests, repeats included (not cards).
	// RepeatConfirmations is confirmations of a card that already had its final state.
	AttemptedPositions  int
	RepeatConfirmations int
	// Untracked is cards beyond maxBatchCards: counted in Cards, not followed.
	Untracked int
}

const (
	cardWaiting uint8 = iota
	cardConfirmed
	cardClosed
)

type batchProgress struct {
	readAt       time.Time
	events       int
	finished     bool
	cards        map[string]uint8
	confirmed    int
	closed       map[string]int // reason -> cards
	closedCount  int
	untracked    int
	attempted    int
	repeats      int
	lastQueuedAt time.Time
	lastPostedAt time.Time
}

var (
	batchLogTimeout = 15 * time.Minute
	maxOpenBatches  = 32
	// maxBatchCards bounds the cards followed for one batch.
	maxBatchCards = 5000
	// maxBatchReasons bounds the distinct close reasons kept for one batch; further ones are
	// counted under OTHER.
	maxBatchReasons = 16
	// reportedBatchMemory is how many reported batches are remembered for late arrivals.
	reportedBatchMemory = 128
)

// Batches is the process-wide tracker the engine, the persistence queue and the feeds report to.
var Batches = NewBatchTracker()

// NewBatchTracker returns an empty tracker.
func NewBatchTracker() *BatchTracker {
	return &BatchTracker{open: map[int64][]*batchProgress{}, now: time.Now, totals: map[int64]*BatchTotals{}}
}

// totalsLocked is the server's totals record, started now when there is none. Caller holds t.mu.
func (t *BatchTracker) totalsLocked(serverID int64) *BatchTotals {
	if t.totals == nil {
		t.totals = map[int64]*BatchTotals{}
	}
	bt := t.totals[serverID]
	if bt == nil {
		bt = &BatchTotals{Since: t.now()}
		t.totals[serverID] = bt
	}
	return bt
}

// Totals is the server's batches since the process first saw one. ok is false when it never
// did: then nothing is known, which is not the same as "no batch failed".
func (t *BatchTracker) Totals(serverID int64) (out BatchTotals, ok bool) {
	if t == nil {
		return BatchTotals{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	bt := t.totals[serverID]
	if bt == nil {
		return BatchTotals{}, false
	}
	out = *bt
	for _, b := range t.open[serverID] {
		out.Open++
		out.OpenWaiting += b.waiting()
		if out.OldestOpenReadAt.IsZero() || b.readAt.Before(out.OldestOpenReadAt) {
			out.OldestOpenReadAt = b.readAt
		}
	}
	return out, true
}

// find returns the batch for (serverID, readAt), creating it when create is set.
func (t *BatchTracker) find(serverID int64, readAt time.Time, create bool) *batchProgress {
	for _, b := range t.open[serverID] {
		if b.readAt.Equal(readAt) {
			return b
		}
	}
	if !create {
		return nil
	}
	b := &batchProgress{readAt: readAt, cards: map[string]uint8{}}
	t.open[serverID] = append(t.open[serverID], b)
	t.totalsLocked(serverID)
	return b
}

func (t *BatchTracker) wasReported(serverID int64, readAt time.Time) bool {
	k := batchKey{serverID, readAt.UnixNano()}
	for _, r := range t.reported {
		if r == k {
			return true
		}
	}
	return false
}

func tracked(timing FeedTiming, cardID string) bool {
	return timing.ServerID != 0 && !timing.ReadAt.IsZero() && cardID != ""
}

// CardIntended records that a feed took card cardID of the batch timing belongs to. It is called
// before the card can be published. Taking the same card twice is one card.
func (t *BatchTracker) CardIntended(timing FeedTiming, cardID string, at time.Time) {
	if t == nil || !tracked(timing, cardID) {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.wasReported(timing.ServerID, timing.ReadAt) {
		t.late.Other++
		return
	}
	b := t.find(timing.ServerID, timing.ReadAt, true)
	if _, known := b.cards[cardID]; !known {
		if len(b.cards) >= maxBatchCards {
			b.untracked++
		} else {
			b.cards[cardID] = cardWaiting
		}
	}
	if at.After(b.lastQueuedAt) {
		b.lastQueuedAt = at
	}
}

// CardsAttempted records positions card positions of the batch going out in one request. A card
// sent again counts again: this is a count of attempts, and completes nothing.
func (t *BatchTracker) CardsAttempted(timing FeedTiming, positions int) {
	if t == nil || timing.ServerID == 0 || timing.ReadAt.IsZero() || positions <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	b := t.find(timing.ServerID, timing.ReadAt, false)
	if b == nil {
		if t.wasReported(timing.ServerID, timing.ReadAt) {
			t.late.Other++
		}
		return
	}
	b.attempted += positions
}

// CardConfirmed records that card cardID of the batch is proven delivered. Only the first final
// state of a card counts: a repeated confirmation, or one for a card already closed, changes
// nothing. A card the batch never took is ignored. The answer says where the confirmation was
// counted (Phase 2.2): the caller confirms a card once, so every confirmed card has exactly one
// attribution.
func (t *BatchTracker) CardConfirmed(timing FeedTiming, cardID string, at time.Time) CardAttribution {
	if t == nil || !tracked(timing, cardID) {
		return CardUnattributed
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	b := t.find(timing.ServerID, timing.ReadAt, false)
	if b == nil {
		if t.wasReported(timing.ServerID, timing.ReadAt) {
			t.late.Confirmations++
			t.totalsLocked(timing.ServerID).LateConfirmations++
			return CardAfterReport
		}
		return CardUnattributed
	}
	state, known := b.cards[cardID]
	switch {
	case !known:
		return CardUnattributed // not a card of this batch (or one beyond the bound): nothing to complete
	case state == cardClosed:
		b.repeats++
		t.totalsLocked(timing.ServerID).LateConfirmations++
		return CardAfterReport // the batch had given the card a reason; it stands there
	case state != cardWaiting:
		b.repeats++
		return CardRepeat
	}
	b.cards[cardID] = cardConfirmed
	b.confirmed++
	if at.After(b.lastPostedAt) {
		b.lastPostedAt = at
	}
	t.settleLocked(timing.ServerID)
	return CardInBatch
}

// CardClosed records that card cardID of the batch ended without a delivery, and why (a short
// fixed reason code). The first final state stands.
func (t *BatchTracker) CardClosed(timing FeedTiming, cardID, reason string) {
	if t == nil || !tracked(timing, cardID) {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	b := t.find(timing.ServerID, timing.ReadAt, false)
	if b == nil {
		if t.wasReported(timing.ServerID, timing.ReadAt) {
			t.late.Other++
		}
		return
	}
	if state, known := b.cards[cardID]; !known || state != cardWaiting {
		return
	}
	b.cards[cardID] = cardClosed
	b.closedCount++
	if b.closed == nil {
		b.closed = map[string]int{}
	}
	if reason == "" {
		reason = "UNSPECIFIED"
	}
	if _, have := b.closed[reason]; !have && len(b.closed) >= maxBatchReasons {
		reason = "OTHER"
	}
	b.closed[reason]++
	t.settleLocked(timing.ServerID)
}

// BatchFinished seals the batch read at readAt: the engine has handed every event of it to
// persistence, all of them are durable and their cards were taken by the feeds. events is their
// number.
func (t *BatchTracker) BatchFinished(serverID int64, readAt time.Time, events int) {
	if t == nil || serverID == 0 || readAt.IsZero() || events <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.wasReported(serverID, readAt) {
		t.late.Other++
		return
	}
	b := t.find(serverID, readAt, true)
	b.events = events
	b.finished = true
	t.settleLocked(serverID)
}

func (b *batchProgress) intended() int { return len(b.cards) + b.untracked }

func (b *batchProgress) waiting() int {
	return b.intended() - b.confirmed - b.closedCount
}

// state is the batch's state now; final says whether it will not change any more.
func (b *batchProgress) state() (state string, final bool) {
	switch {
	case !b.finished:
		return BatchProcessing, false
	case b.intended() == 0:
		return BatchNoCards, true
	case b.waiting() > 0:
		return BatchStillWaiting, false
	case b.confirmed == b.intended():
		return BatchFullyDelivered, true
	}
	return BatchWithExceptions, true
}

// settleLocked logs and forgets every batch of the server that has reached a final state, is too
// old, or is beyond the per-server bound. Caller holds t.mu.
func (t *BatchTracker) settleLocked(serverID int64) {
	now := t.now()
	open := t.open[serverID]
	keep := open[:0]
	for i, b := range open {
		state, final := b.state()
		expired := now.Sub(b.readAt) > batchLogTimeout
		crowded := len(open)-i > maxOpenBatches
		if !final && !expired && !crowded {
			keep = append(keep, b)
			continue
		}
		if !b.finished {
			// Only cards reported so far and no batch end: the engine never handed this batch
			// over (its read was interrupted); nothing to measure.
			if b.intended() > 0 {
				t.totalsLocked(serverID).Unsealed++
			}
			continue
		}
		if !final {
			state = BatchTimedOut
		}
		bt := t.totalsLocked(serverID)
		switch state {
		case BatchFullyDelivered:
			bt.FullyDelivered++
		case BatchNoCards:
			bt.NoCards++
		case BatchWithExceptions:
			bt.WithExceptions++
		default:
			bt.TimedOut++
		}
		bt.CardsIntended += int64(b.intended())
		bt.CardsConfirmed += int64(b.confirmed)
		bt.CardsExcepted += int64(b.closedCount)
		bt.CardsTimedOut += int64(b.waiting())
		t.reported = append(t.reported, batchKey{serverID, b.readAt.UnixNano()})
		if over := len(t.reported) - reportedBatchMemory; over > 0 {
			t.reported = append([]batchKey(nil), t.reported[over:]...)
		}
		t.log(t.report(serverID, b, state))
	}
	if len(keep) == 0 {
		delete(t.open, serverID)
		return
	}
	t.open[serverID] = keep
}

func (t *BatchTracker) report(serverID int64, b *batchProgress, state string) BatchReport {
	r := BatchReport{ServerID: serverID, Events: b.events, Cards: b.intended(), Posted: b.confirmed, State: state,
		Waiting: b.waiting(), Excepted: b.closedCount, AttemptedPositions: b.attempted, RepeatConfirmations: b.repeats, Untracked: b.untracked}
	r.Complete = state == BatchFullyDelivered || state == BatchNoCards
	if r.Cards > 0 {
		r.ReadToLastCardQueuedMs = b.lastQueuedAt.Sub(b.readAt).Milliseconds()
	}
	if b.confirmed > 0 {
		r.CardsPostedMs = b.lastPostedAt.Sub(b.readAt).Milliseconds()
	}
	if len(b.closed) > 0 {
		reasons := make([]string, 0, len(b.closed))
		for reason, n := range b.closed {
			reasons = append(reasons, reason+":"+strconv.Itoa(n))
		}
		sort.Strings(reasons)
		r.Exceptions = strings.Join(reasons, ",")
	}
	return r
}

func (t *BatchTracker) log(r BatchReport) {
	if t.sink != nil {
		t.sink(r)
		return
	}
	slog.Info("component=killfeed", "event", "batch_processed", "server_id", r.ServerID, "events", r.Events, "cards", r.Cards,
		"cards_posted", r.Posted, "read_to_last_card_queued_ms", r.ReadToLastCardQueuedMs, "cards_posted_ms", r.CardsPostedMs, "complete", r.Complete,
		"state", r.State, "cards_waiting", r.Waiting, "cards_excepted", r.Excepted, "exceptions", r.Exceptions,
		"attempted_positions", r.AttemptedPositions, "repeat_confirmations", r.RepeatConfirmations, "cards_untracked", r.Untracked)
}

// Snapshot is the server's open batches as they stand, oldest first. Nothing is logged or
// forgotten by reading.
func (t *BatchTracker) Snapshot(serverID int64) []BatchReport {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]BatchReport, 0, len(t.open[serverID]))
	for _, b := range t.open[serverID] {
		state, _ := b.state()
		out = append(out, t.report(serverID, b, state))
	}
	return out
}

// Late is what arrived for batches already reported, since the process started.
func (t *BatchTracker) Late() BatchLate {
	if t == nil {
		return BatchLate{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.late
}

// SetSink makes the tracker hand every report to fn instead of the log, and returns a func that
// undoes it. For tests outside this package.
func (t *BatchTracker) SetSink(fn func(BatchReport)) (restore func()) {
	t.mu.Lock()
	old := t.sink
	t.sink = fn
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		t.sink = old
		t.mu.Unlock()
	}
}

// OpenBatches reports how many batches of the server are still waiting for their cards. Tests only.
func (t *BatchTracker) OpenBatches(serverID int64) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.open[serverID])
}
