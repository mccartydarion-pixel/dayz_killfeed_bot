package killfeed

import (
	"testing"
	"time"
)

// Phase 2.2, section 4: a confirmation is counted in exactly one place, and the tracker says
// which.
func TestP22ConfirmationHasExactlyOneAttribution(t *testing.T) {
	read := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	now := read
	tr, reports := newSinkTracker(&now)
	timing := FeedTiming{ServerID: 9, ReadAt: read}
	at := read.Add(time.Second)

	tr.CardIntended(timing, "a", at)
	tr.CardIntended(timing, "b", at)
	tr.CardIntended(timing, "c", at)
	tr.BatchFinished(9, read, 3)

	if got := tr.CardConfirmed(timing, "a", at); got != CardInBatch {
		t.Fatalf("first confirmation of a member: %v, want CardInBatch", got)
	}
	if got := tr.CardConfirmed(timing, "a", at); got != CardRepeat {
		t.Fatalf("second confirmation of the same member: %v, want CardRepeat", got)
	}
	if got := tr.CardConfirmed(timing, "stranger", at); got != CardUnattributed {
		t.Fatalf("a card the batch never took: %v, want CardUnattributed", got)
	}
	if got := tr.CardConfirmed(FeedTiming{ServerID: 9}, "restored", at); got != CardUnattributed {
		t.Fatalf("a card without a read time: %v, want CardUnattributed", got)
	}
	if got := tr.CardConfirmed(FeedTiming{ServerID: 9, ReadAt: read.Add(time.Hour)}, "a", at); got != CardUnattributed {
		t.Fatalf("a card of a read this tracker never saw: %v, want CardUnattributed", got)
	}
	tr.CardClosed(timing, "b", "DEFERRED")
	if got := tr.CardConfirmed(timing, "b", at); got != CardAfterReport {
		t.Fatalf("a member the batch had closed with a reason: %v, want CardAfterReport", got)
	}
	// c is never confirmed: the batch times out with it outstanding and is reported as that.
	now = read.Add(batchLogTimeout + time.Minute)
	tr.BatchFinished(9, now, 1) // any later call settles the server's batches
	if len(*reports) < 1 || (*reports)[0].State != BatchTimedOut || (*reports)[0].Posted != 1 || (*reports)[0].Waiting != 1 || (*reports)[0].Excepted != 1 || (*reports)[0].Complete {
		t.Fatalf("reports %+v, want the first batch timed out with one confirmed, one excepted, one waiting", *reports)
	}
	if got := tr.CardConfirmed(timing, "c", now); got != CardAfterReport {
		t.Fatalf("a member confirmed after its batch's report: %v, want CardAfterReport", got)
	}

	tot, ok := tr.Totals(9)
	if !ok {
		t.Fatal("no totals for a server whose batches were reported")
	}
	want := BatchTotals{Since: read, TimedOut: 1, NoCards: 1, CardsIntended: 3, CardsConfirmed: 1, CardsExcepted: 1, CardsTimedOut: 1, LateConfirmations: 2}
	if tot != want {
		t.Fatalf("totals %+v\nwant   %+v", tot, want)
	}
	// Every card of a reported batch is in exactly one of the three.
	if tot.CardsIntended != tot.CardsConfirmed+tot.CardsExcepted+tot.CardsTimedOut {
		t.Fatalf("cards do not add up: %+v", tot)
	}
	if _, ok := tr.Totals(10); ok {
		t.Fatal("totals for a server this tracker never saw: unknown must not read as zero")
	}
}

// A missing card keeps its batch open and outstanding: it is in OpenWaiting, the batch is in no
// reported state, and nothing about it reads as delivered.
func TestP22MissingCardStaysOutstandingInTheTotals(t *testing.T) {
	read := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	now := read
	tr, reports := newSinkTracker(&now)
	timing := FeedTiming{ServerID: 4, ReadAt: read}
	for _, id := range []string{"a", "b", "c"} {
		tr.CardIntended(timing, id, read)
	}
	tr.BatchFinished(4, read, 3)
	tr.CardConfirmed(timing, "a", read.Add(time.Second))
	tr.CardConfirmed(timing, "b", read.Add(time.Second))
	for i := 0; i < 5; i++ {
		tr.CardConfirmed(timing, "a", read.Add(2*time.Second)) // answered again and again: still one card
	}
	tr.CardsAttempted(timing, 9)

	tot, _ := tr.Totals(4)
	if len(*reports) != 0 || tot.FullyDelivered+tot.NoCards+tot.WithExceptions+tot.TimedOut != 0 || tot.CardsConfirmed != 0 {
		t.Fatalf("a batch with a missing card was reported: %+v %+v", *reports, tot)
	}
	if tot.Open != 1 || tot.OpenWaiting != 1 || !tot.OldestOpenReadAt.Equal(read) {
		t.Fatalf("totals %+v, want one open batch with one card outstanding since the read", tot)
	}
	if s := tr.Snapshot(4)[0]; s.Posted != 2 || s.Waiting != 1 || s.RepeatConfirmations != 5 || s.AttemptedPositions != 9 || s.Complete {
		t.Fatalf("open batch %+v: repeats and positions must not complete it", s)
	}
}

// A read that was interrupted after cards were taken for it is never sealed. It is forgotten
// when it is too old - and counted as that, not silently.
func TestP22UnsealedBatchIsCounted(t *testing.T) {
	read := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	now := read
	tr, reports := newSinkTracker(&now)
	tr.CardIntended(FeedTiming{ServerID: 5, ReadAt: read}, "a", read)
	now = read.Add(batchLogTimeout + time.Minute)
	tr.BatchFinished(5, now, 1)
	tot, _ := tr.Totals(5)
	if tot.Unsealed != 1 || tot.NoCards != 1 || tot.CardsIntended != 0 || len(*reports) != 1 {
		t.Fatalf("totals %+v reports %+v, want the interrupted read counted as unsealed and not reported", tot, *reports)
	}
	if got := tr.CardConfirmed(FeedTiming{ServerID: 5, ReadAt: read}, "a", now); got != CardUnattributed {
		t.Fatalf("a card of a forgotten read: %v, want CardUnattributed", got)
	}
}

// The PvE notice carries the timing of its own event and nothing else's: the read the line came
// in, where there is one; nothing for a card rebuilt for an event an earlier process stored.
func TestP22PveNoticeCarriesOnlyItsOwnEventsTiming(t *testing.T) {
	r := newPveRig(t, true)
	read := time.Now().Add(-time.Second)
	r.engine.batchReadAt = read
	r.engine.processLines([]string{suicideLine})
	r.queue.Close()
	if r.pve.calls() != 1 {
		t.Fatalf("setup: %d notices", r.pve.calls())
	}
	got := r.pve.notices[0].Timing
	if !got.ReadAt.Equal(read) || got.ParsedAt.IsZero() || got.ServerID == 0 {
		t.Fatalf("timing %+v, want the event's own: read at %v", got, read)
	}
	if !got.LoggedAt.IsZero() {
		t.Fatalf("the server's clock is not known in this rig, and the notice has a game time: %+v", got)
	}

	rebuilt := &Event{Type: EventSuicideAction, Cause: DeathCauseSuicide, Player: &PlayerRef{Name: "Alice"}, ServerID: r.engine.serverID,
		ReadAt: read, DetectedAt: read, LoggedAt: read, CardRecovered: true}
	if !r.engine.claimByPveFeed(rebuilt) {
		t.Fatal("setup: the rebuilt death was not claimed")
	}
	if tm := r.pve.notices[1].Timing; tm != (FeedTiming{}) {
		t.Fatalf("a rebuilt card was given a timing: %+v", tm)
	}
}
