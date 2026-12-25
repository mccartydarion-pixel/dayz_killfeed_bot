package discord

// Production hardening PH02: every intended card has one final or current disposition, kept
// apart from attempt counts and from the event's own accounting, and counters say where they start.

import (
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
)

// The test ledger: one disposition per stored event, whatever the milestones say. Queued,
// journaled and accepted overlap (they are stages of the same cards) and are never summed; the
// dispositions partition the events exactly.
func TestPH02OneDispositionPerCardAndMilestonesAreNotSummed(t *testing.T) {
	for _, mode := range []string{FeedModeRotating, FeedModeImmediate} {
		t.Run(mode, func(t *testing.T) {
			l := hwSeed(t, mode)
			if f := l.faults(); len(f) != 0 {
				t.Fatalf("%v", f)
			}
			total := 0
			for _, d := range []string{hwPosted, hwUncertain, hwWaiting, hwHidden, hwExpired, hwDropped, hwUnrouted, hwLost} {
				total += l.count("", d)
			}
			if total != len(l.Cards) {
				t.Fatalf("dispositions add up to %d for %d events", total, len(l.Cards))
			}
			// Server B in immediate mode: 121 queued, 121 journaled, 121 accepted. Added up as if
			// independent they would claim 363 cards; the ledger has 121 events, each POSTED.
			if mode == FeedModeImmediate {
				b := hwRecord(hwB)
				// (Before PH04 a card enqueued between the feed's journal write and its next
				// group could be posted without a journal row - 113 of 121 were recorded in one
				// run. Every card now has its row before its event is answered.)
				if b.Queued != 121 || b.Journaled != 121 || b.Delivered != 121 {
					t.Fatalf("B milestones: queued %d journaled %d accepted %d", b.Queued, b.Journaled, b.Delivered)
				}
				if l.count("B", hwPosted) != 121 {
					t.Fatalf("B posted = %d", l.count("B", hwPosted))
				}
			}
			// M has no destination: its four events are stored and rewarded, and each has a
			// disposition (unrouted when its cycle ran, or waiting for a route) - never nothing.
			if got := l.count("M", hwUnrouted) + l.count("M", hwWaiting); got != 4 {
				t.Fatalf("M: %d of 4 events have a card disposition\n%s", got, l)
			}
		})
	}
}

// Attempts are not cards: one card that needs three requests is one accepted card, two retries
// and three requests.
func TestPH02RetriesAreCountedApartFromCards(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	w.script = func(n int, _ string, _ []string) b09Verdict {
		if n < 3 {
			return b09Verdict{kind: b09RateLimited, retryAfter: "1"}
		}
		return b09Verdict{}
	}
	p := w.start(t, FeedModeRotating, 50)
	p.acceptAll(1, 1)
	p.stop()
	r := hwRecord(hwServer{ID: b09Server})
	if r.Queued != 1 || r.Delivered != 1 || r.Sent != 3 || r.Retries != 2 || r.Failed != 0 {
		t.Fatalf("queued %d accepted %d sent %d retries %d failed %d, want 1 1 3 2 0", r.Queued, r.Delivered, r.Sent, r.Retries, r.Failed)
	}
}

// A send Discord never answers is counted as an unknown outcome - neither a delivery nor a
// definite failure of the card.
func TestPH02UnansweredSendIsAnUnknownOutcome(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	w.script = func(int, string, []string) b09Verdict { return b09Verdict{kind: b09LostReply} }
	p := w.start(t, FeedModeImmediate, 50)
	p.acceptAll(1, 1)
	b09Await(t, "the first pass", func() bool { return w.sendCount() >= 3 })
	b09Await(t, "the pass to be recorded", func() bool { return hwRecord(hwServer{ID: b09Server}).UnknownOutcomes >= 3 })
	r := hwRecord(hwServer{ID: b09Server})
	if r.Delivered != 0 || r.UnknownOutcomes < 3 {
		t.Fatalf("accepted %d unknown outcomes %d", r.Delivered, r.UnknownOutcomes)
	}
	if h := p.feed.Health(); h.Pending != 1 {
		t.Fatalf("the unanswered card must still be waiting: %+v", h)
	}
}

// Process reset: a new process starts its counters at zero with a new boundary, and says so. A
// worker restart inside one process keeps the counters and starts a new run.
func TestPH02CounterBoundaries(t *testing.T) {
	freshLedger(t)
	before := time.Now()
	run1 := Deliveries.Activate(7)
	Deliveries.recordQueued(run1, "KILLFEED", 3)
	Deliveries.recordSuccess(run1, "KILLFEED", "chan")
	r1, _ := serverRoute(t, 7, "KILLFEED")
	if r1.Since.Before(before) || r1.RunSince.Before(before) || r1.Queued != 3 {
		t.Fatalf("first record: %+v", r1)
	}
	// A -> B -> A: server 8 works in between; server 7's worker is restarted twice.
	other := Deliveries.Activate(8)
	Deliveries.recordFailure(other, "KILLFEED", "chan-8", DeliveryConfigFault, restErr(403, discordCodeMissingPermission, ""))
	Deliveries.Retire(run1)
	if _, ok := serverRoute(t, 7, "KILLFEED"); ok {
		t.Fatal("a stopped worker's record is not evidence about the server now")
	}
	run2 := Deliveries.Activate(7)
	Deliveries.recordQueued(run2, "KILLFEED", 1)
	r2, _ := serverRoute(t, 7, "KILLFEED")
	if r2.Queued != 4 || !r2.Since.Equal(r1.Since) || r2.RunSince.Before(r1.RunSince) || r2.State() != "IDLE" || r2.ChannelID != "" {
		t.Fatalf("after the restart the counters continue and the state starts over: %+v", r2)
	}
	if r8, _ := serverRoute(t, 8, "KILLFEED"); r8.DestinationHealth() != DestinationMissingPermission || r8.Queued != 0 {
		t.Fatalf("server 8 = %+v", r8)
	}
	if r2.LastFaultKind != "" || r2.Failed != 0 {
		t.Fatalf("server 8's fault reached server 7: %+v", r2)
	}

	// A process reset is a new ledger: nothing carries, and nothing is reported for a server
	// until it has evidence of its own - unknown, not zero.
	Deliveries = &DeliveryLedger{}
	if got := Deliveries.SnapshotServer(7); len(got) != 0 {
		t.Fatalf("a new process must have no evidence: %+v", got)
	}
	run3 := Deliveries.Activate(7)
	Deliveries.recordQueued(run3, "KILLFEED", 1)
	r3, _ := serverRoute(t, 7, "KILLFEED")
	if r3.Queued != 1 || !r3.Since.After(r1.Since) && !r3.Since.Equal(r1.Since) {
		t.Fatalf("after a process reset: %+v", r3)
	}
}

// Unknown log clocks: a card whose event carries no usable log time is still delivered and
// counted; only the detect-to-deliver timing is left unmeasured, never invented.
func TestPH02UnknownLogClockLeavesTimingUnmeasured(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	p := w.start(t, FeedModeImmediate, 50)
	p.feed.EnqueueTimed(&discordgo.MessageEmbed{Title: "no-clock"}, killfeed.FeedTiming{})
	b09Await(t, "the card", func() bool { return len(w.visible(p.channel)) == 1 })
	// The delivery and its timing sample are two writes to the ledger: wait for the second.
	b09Await(t, "the record and its timing sample", func() bool {
		r := hwRecord(hwServer{ID: b09Server})
		return r.Delivered == 1 && r.LatencySamples >= 1
	})
	r := hwRecord(hwServer{ID: b09Server})
	if r.LatencySamples != 1 || r.LastDetectToDeliverMs != 0 || r.MaxDetectToDeliverMs != 0 {
		t.Fatalf("timing of a card with no log time: %+v", r)
	}
}

// Feed health is a reading of what waits now, with the durable record's state.
func TestPH02FeedHealthReading(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	w.script = func(int, string, []string) b09Verdict { return b09Verdict{kind: b09Forbidden} }
	p := w.start(t, FeedModeImmediate, 50)
	if h := p.feed.Health(); h.Pending != 0 || h.Journal != FeedJournalOK || h.Mode != FeedModeImmediate || h.ServerID != b09Server || !h.OldestPendingAt.IsZero() {
		t.Fatalf("empty feed: %+v", h)
	}
	p.acceptAll(1, 3)
	b09Await(t, "the cards to be recorded and refused", func() bool {
		h := p.feed.Health()
		return h.Pending == 3 && h.MemoryOnly == 0 && hwRecord(hwServer{ID: b09Server}).ConsecutiveFailures > 0
	})
	h := p.feed.Health()
	if h.OldestPendingAt.IsZero() || h.Uncertain != 0 {
		t.Fatalf("waiting feed: %+v", h)
	}
	w.journal.failAll = true
	p.acceptAll(4, 4)
	b09Await(t, "the failed journal write", func() bool { return p.feed.Health().Journal == FeedJournalFailing })
	if h := p.feed.Health(); h.MemoryOnly != 1 || h.Pending != 4 {
		t.Fatalf("with the journal failing one card is memory only: %+v", h)
	}
}
