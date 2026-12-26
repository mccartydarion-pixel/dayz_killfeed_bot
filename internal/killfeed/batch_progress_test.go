package killfeed

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func newSinkTracker(now *time.Time) (*BatchTracker, *[]BatchReport) {
	t := NewBatchTracker()
	var reports []BatchReport
	t.sink = func(r BatchReport) { reports = append(reports, r) }
	t.now = func() time.Time { return *now }
	return t, &reports
}

// One line per download batch, written when the batch's last card is confirmed, with the
// read-to-last-card-queued and read-to-last-card-posted times.
func TestBatchTrackerLogsOncePerBatchWhenItsCardsArePosted(t *testing.T) {
	read := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	now := read
	tr, reports := newSinkTracker(&now)
	timing := FeedTiming{ServerID: 3, ReadAt: read}

	tr.CardIntended(timing, "a", read.Add(200*time.Millisecond))
	tr.CardIntended(timing, "b", read.Add(900*time.Millisecond))
	tr.CardConfirmed(timing, "a", read.Add(1500*time.Millisecond))
	tr.BatchFinished(3, read, 5) // 5 events persisted, 2 of them cards
	if len(*reports) != 0 {
		t.Fatalf("a batch with a card still queued must not be logged yet: %+v", *reports)
	}
	if snap := tr.Snapshot(3); len(snap) != 1 || snap[0].State != BatchStillWaiting || snap[0].Waiting != 1 {
		t.Fatalf("snapshot of a waiting batch: %+v", snap)
	}
	tr.CardConfirmed(timing, "b", read.Add(2400*time.Millisecond))
	if len(*reports) != 1 {
		t.Fatalf("expected one report, got %+v", *reports)
	}
	got := (*reports)[0]
	want := BatchReport{ServerID: 3, Events: 5, Cards: 2, Posted: 2, ReadToLastCardQueuedMs: 900, CardsPostedMs: 2400, Complete: true, State: BatchFullyDelivered}
	if got != want {
		t.Fatalf("report %+v, want %+v", got, want)
	}
	if tr.OpenBatches(3) != 0 {
		t.Fatal("a logged batch must be forgotten")
	}

	// A batch without cards is logged as soon as its events are persisted, and says so.
	tr.BatchFinished(3, read.Add(time.Minute), 2)
	if len(*reports) != 2 || (*reports)[1].Cards != 0 || (*reports)[1].CardsPostedMs != 0 || !(*reports)[1].Complete || (*reports)[1].State != BatchNoCards {
		t.Fatalf("card-less batch: %+v", *reports)
	}
	// Cards restored from the journal (no read time) and a zero batch are ignored.
	tr.CardConfirmed(FeedTiming{ServerID: 3}, "x", now)
	tr.BatchFinished(3, read, 0)
	if tr.OpenBatches(3) != 0 || len(*reports) != 2 {
		t.Fatalf("unexpected tracking: open=%d reports=%+v", tr.OpenBatches(3), *reports)
	}
}

// A batch whose cards never all post is still logged, as timed out, once it is old - never lost.
func TestBatchTrackerLogsStaleBatchesAsIncomplete(t *testing.T) {
	read := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	now := read
	tr, reports := newSinkTracker(&now)
	timing := FeedTiming{ServerID: 7, ReadAt: read}
	tr.CardIntended(timing, "a", read.Add(time.Second))
	tr.BatchFinished(7, read, 1)
	now = read.Add(batchLogTimeout + time.Second)
	tr.BatchFinished(7, now, 1) // the next batch settles the old one
	if len(*reports) != 2 || (*reports)[0].Complete || (*reports)[0].Posted != 0 || (*reports)[0].ReadToLastCardQueuedMs != 1000 ||
		(*reports)[0].State != BatchTimedOut || (*reports)[0].Waiting != 1 {
		t.Fatalf("stale batch must be logged as timed out, then the new one: %+v", *reports)
	}
	// The card arrives after all: it is counted as late and opens nothing.
	tr.CardConfirmed(timing, "a", now)
	if late := tr.Late(); late.Confirmations != 1 || tr.OpenBatches(7) != 0 || len(*reports) != 2 {
		t.Fatalf("a late confirmation must be counted and nothing else: late=%+v open=%d reports=%d", late, tr.OpenBatches(7), len(*reports))
	}
	// Cards taken for a batch the engine never finished (an interrupted read) are dropped
	// quietly once they age out, so the map cannot grow.
	tr.CardIntended(FeedTiming{ServerID: 7, ReadAt: now.Add(time.Second)}, "z", now)
	now = now.Add(batchLogTimeout + time.Minute)
	tr.BatchFinished(7, now, 1)
	if n := tr.OpenBatches(7); n != 0 {
		t.Fatalf("open batches %d, want 0", n)
	}
}

// Per-server bound: with more than maxOpenBatches waiting, the oldest are logged as timed out.
func TestBatchTrackerBoundsOpenBatches(t *testing.T) {
	read := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	now := read
	tr, reports := newSinkTracker(&now)
	for i := 0; i < maxOpenBatches+3; i++ {
		at := read.Add(time.Duration(i) * time.Second)
		tr.CardIntended(FeedTiming{ServerID: 1, ReadAt: at}, "c", at)
		tr.BatchFinished(1, at, 1)
	}
	if n := tr.OpenBatches(1); n != maxOpenBatches {
		t.Fatalf("open %d, want %d", n, maxOpenBatches)
	}
	if len(*reports) != 3 {
		t.Fatalf("%d batches logged, want the 3 oldest", len(*reports))
	}
	for _, r := range *reports {
		if r.State != BatchTimedOut || r.Complete {
			t.Fatalf("a batch pushed out while waiting is timed out, not complete: %+v", r)
		}
	}
}

// Phase 2.1, mandatory case 1. Production, 2026-12-25: a batch of 94 cards was reported complete
// with 148 posted. 94 intended cards, sent in overlapping repeated attempts that add up to 148
// card positions, with confirmations that repeat: at most 94 distinct confirmations, and the
// batch is complete only when all 94 are proven.
func TestP21BatchOfNinetyFourIsCompleteOnlyWhenAllAreProven(t *testing.T) {
	read := time.Date(2026, 12, 25, 22, 53, 54, 0, time.UTC)
	now := read
	tr, reports := newSinkTracker(&now)
	timing := FeedTiming{ServerID: 9, ReadAt: read}
	id := func(n int) string { return fmt.Sprintf("card-%03d", n) }
	for n := 1; n <= 94; n++ {
		tr.CardIntended(timing, id(n), read.Add(time.Duration(n)*time.Millisecond))
	}
	// 148 positions: every card once (94), and the first 54 again in repeated attempts. Each
	// attempt is followed by a confirmation callback for every position - 148 callbacks - but
	// the last card's proof is withheld until the end.
	tr.CardsAttempted(timing, 94)
	tr.CardsAttempted(timing, 54)
	for n := 1; n <= 93; n++ {
		tr.CardConfirmed(timing, id(n), read.Add(time.Second))
	}
	for n := 1; n <= 54; n++ {
		tr.CardConfirmed(timing, id(n), read.Add(2*time.Second)) // the repeats
	}
	tr.BatchFinished(9, read, 189)
	if len(*reports) != 0 {
		t.Fatalf("147 callbacks for 93 distinct cards must not complete a batch of 94: %+v", *reports)
	}
	snap := tr.Snapshot(9)
	if len(snap) != 1 || snap[0].Posted != 93 || snap[0].Waiting != 1 || snap[0].AttemptedPositions != 148 || snap[0].RepeatConfirmations != 54 || snap[0].State != BatchStillWaiting {
		t.Fatalf("the batch as it stands: %+v", snap)
	}
	tr.CardConfirmed(timing, id(94), read.Add(3*time.Second))
	if len(*reports) != 1 {
		t.Fatalf("the last distinct proof closes the batch: %+v", *reports)
	}
	r := (*reports)[0]
	if r.Cards != 94 || r.Posted != 94 || !r.Complete || r.State != BatchFullyDelivered || r.AttemptedPositions != 148 || r.RepeatConfirmations != 54 || r.Events != 189 {
		t.Fatalf("report %+v", r)
	}
}

// Phase 2.1, mandatory case 2. 32 intended cards and 32 confirmation callbacks, one of them a
// repeat of a card already confirmed, so that one card is still missing: 31 distinct
// confirmations at that point, and only the last distinct proof closes full delivery.
func TestP21ThirtyTwoCallbacksWithOneRepeatedLeaveOneCardMissing(t *testing.T) {
	read := time.Date(2026, 12, 25, 22, 59, 15, 0, time.UTC)
	now := read
	tr, reports := newSinkTracker(&now)
	timing := FeedTiming{ServerID: 9, ReadAt: read}
	id := func(n int) string { return fmt.Sprintf("card-%03d", n) }
	for n := 1; n <= 32; n++ {
		tr.CardIntended(timing, id(n), read)
	}
	tr.BatchFinished(9, read, 69)
	for n := 1; n <= 31; n++ {
		tr.CardConfirmed(timing, id(n), read.Add(time.Second))
	}
	tr.CardConfirmed(timing, id(7), read.Add(2*time.Second)) // the 32nd callback repeats card 7
	if len(*reports) != 0 {
		t.Fatalf("32 callbacks, 31 distinct: not complete: %+v", *reports)
	}
	if snap := tr.Snapshot(9); len(snap) != 1 || snap[0].Posted != 31 || snap[0].Waiting != 1 || snap[0].RepeatConfirmations != 1 {
		t.Fatalf("the batch as it stands: %+v", snap)
	}
	tr.CardConfirmed(timing, id(7), read.Add(3*time.Second)) // another repeat still closes nothing
	if len(*reports) != 0 {
		t.Fatalf("a repeated proof must not close the batch: %+v", *reports)
	}
	tr.CardConfirmed(timing, id(32), read.Add(4*time.Second))
	if len(*reports) != 1 || (*reports)[0].Posted != 32 || !(*reports)[0].Complete || (*reports)[0].CardsPostedMs != 4000 {
		t.Fatalf("the last distinct proof alone closes full delivery: %+v", *reports)
	}
}

// A card that ends without a delivery is a final state with a reason: the batch is then settled
// with exceptions - never "complete", never waiting for ever.
func TestP21BatchSettledWithExceptionsNamesThem(t *testing.T) {
	read := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	now := read
	tr, reports := newSinkTracker(&now)
	timing := FeedTiming{ServerID: 4, ReadAt: read}
	for _, c := range []string{"a", "b", "c", "d"} {
		tr.CardIntended(timing, c, read)
	}
	tr.CardIntended(timing, "a", read) // the same card twice is one card
	tr.BatchFinished(4, read, 6)
	tr.CardConfirmed(timing, "a", read.Add(time.Second))
	tr.CardClosed(timing, "b", "REJECTED")
	tr.CardClosed(timing, "c", "UNROUTED")
	tr.CardClosed(timing, "c", "REJECTED")               // the first final state stands
	tr.CardConfirmed(timing, "b", read.Add(time.Second)) // and a confirmation after it is a repeat
	if len(*reports) != 0 {
		t.Fatalf("one card is still waiting: %+v", *reports)
	}
	tr.CardClosed(timing, "d", "UNROUTED")
	if len(*reports) != 1 {
		t.Fatalf("every card has a final state: %+v", *reports)
	}
	r := (*reports)[0]
	if r.Complete || r.State != BatchWithExceptions || r.Cards != 4 || r.Posted != 1 || r.Excepted != 3 || r.Waiting != 0 ||
		r.Exceptions != "REJECTED:1,UNROUTED:2" || r.RepeatConfirmations != 1 {
		t.Fatalf("report %+v", r)
	}
}

// Confirmations that arrive before the batch is sealed, out of order, and from several
// goroutines at once give the same answer: every card once.
func TestP21BatchTrackerOutOfOrderAndConcurrentCallbacks(t *testing.T) {
	read := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	now := read
	tr := NewBatchTracker()
	var mu sync.Mutex
	var reports []BatchReport
	tr.sink = func(r BatchReport) { mu.Lock(); reports = append(reports, r); mu.Unlock() }
	tr.now = func() time.Time { return now }
	timing := FeedTiming{ServerID: 5, ReadAt: read}
	const cards = 200
	for n := 0; n < cards; n++ {
		tr.CardIntended(timing, fmt.Sprint("c", n), read)
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for n := cards - 1; n >= 0; n-- { // every goroutine confirms every card, newest first
				tr.CardConfirmed(timing, fmt.Sprint("c", n), read.Add(time.Duration(g+1)*time.Second))
				tr.CardsAttempted(timing, 1)
			}
		}(g)
	}
	wg.Wait()
	mu.Lock()
	early := len(reports)
	mu.Unlock()
	if early != 0 {
		t.Fatal("a batch is not reported before it is sealed, however many confirmations arrived")
	}
	tr.BatchFinished(5, read, cards)
	mu.Lock()
	defer mu.Unlock()
	if len(reports) != 1 || reports[0].Posted != cards || reports[0].RepeatConfirmations != 7*cards || !reports[0].Complete {
		t.Fatalf("reports %+v", reports)
	}
}

// The cards followed for one batch are bounded. Beyond the bound a card is counted, not
// followed, and such a batch is never reported fully delivered.
func TestP21BatchTrackerBoundsCardsPerBatch(t *testing.T) {
	old := maxBatchCards
	maxBatchCards = 3
	t.Cleanup(func() { maxBatchCards = old })
	read := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	now := read
	tr, reports := newSinkTracker(&now)
	timing := FeedTiming{ServerID: 6, ReadAt: read}
	for n := 0; n < 5; n++ {
		tr.CardIntended(timing, fmt.Sprint("c", n), read)
	}
	tr.BatchFinished(6, read, 5)
	for n := 0; n < 5; n++ {
		tr.CardConfirmed(timing, fmt.Sprint("c", n), read)
	}
	if len(*reports) != 0 {
		t.Fatalf("two cards are not followed: the batch cannot be called delivered: %+v", *reports)
	}
	now = read.Add(batchLogTimeout + time.Second)
	tr.BatchFinished(6, now, 1)
	if r := (*reports)[0]; r.State != BatchTimedOut || r.Cards != 5 || r.Posted != 3 || r.Untracked != 2 || r.Complete {
		t.Fatalf("report %+v", r)
	}
}
