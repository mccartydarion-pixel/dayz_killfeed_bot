package discord

// Phase 2.2, section 4: one card, one membership.
//
// The fixtures here put the cards of a server's feeds - kills, deaths, PvE deaths, a card carried
// in from the process before, a card rebuilt from the owed record, a card with no clock - through
// the production feeds against the fake Discord, and compare three independent ledgers:
//
//	what Discord accepted            (the fake's own record, by card)
//	what the delivery ledger counted (distinct confirmed cards, and where each was counted)
//	what the batches reported        (members, by batch)
//
// Requests, attempted positions and repeated answers are counted as what they are and never as
// cards. (The helpers are in p22_pve_batch_test.go.)

import (
	"sync"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// A PvE death without a timing of its own (a card rebuilt for an event an earlier process read)
// is queued as before and belongs to no batch: no clock is made up for it.
func TestP22PveCardWithoutItsOwnTimingBelongsToNoBatch(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	tracker, reports := p22Tracker(t)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-pve-untimed")
	feed := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	feed.SetRoute("DEATH_FEED")
	pve := p22Pve(t, feed, ch)
	p21Run(t, feed)
	<-feed.Started()

	if !pve.PublishPveDeath(killfeed.PveDeathNotice{Cause: killfeed.DeathCauseAnimal, Name: "Hunter"}) {
		t.Fatal("setup: not claimed")
	}
	pve.Flush()
	p21Await(t, "the card", func() bool { return p22Texts(d, ch, "Hunter")["Hunter"] == 1 })
	p21Await(t, "its confirmation", func() bool { return p21Route("DEATH_FEED").Delivered == 1 })
	r := p21Route("DEATH_FEED")
	if r.ConfirmedUnattributed != 1 || r.ConfirmedInBatch != 0 || r.ConfirmedPve != 1 || r.QueuedPve != 1 || r.ConfirmedUnclassified() != 0 {
		t.Fatalf("ledger %+v, want one PvE card confirmed with no batch", r)
	}
	if r.MaxDetectToDeliverMs != 0 {
		t.Fatalf("a detect-to-deliver latency was measured for a card with no detection time: %+v", r)
	}
	if _, ok := tracker.Totals(p22Server); ok || len(reports()) != 0 {
		t.Fatal("a batch was made for a card that has none")
	}
}

// What a claimed PvE death's card becomes when it is never sent is told to its batch: the batch
// ends with an exception and a reason, it is neither left open for ever nor reported delivered.
func TestP22PveCardThatIsNeverSentClosesItsBatchMembership(t *testing.T) {
	t.Run("the route is removed while the card waits", func(t *testing.T) {
		freshLedger(t)
		tracker, reports := p22Tracker(t)
		d := newP21Discord(t)
		ch := d.channel(t, "p22-pve-unrouted")
		feed := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
		res := newKeyedResolver()
		res.set(7, p22Server, "PVE_FEED", ch)
		pve := NewPveFeedPublisher(&fakeHitSender{fail: map[string]error{}}, res, 7, p22Server)
		pve.SetFeed(feed)
		pve.tick(false)
		readAt := time.Now()
		pve.PublishPveDeath(p22PveNotice(killfeed.DeathCauseSuicide, "Walker", p22Timing(readAt, true)))
		tracker.BatchFinished(p22Server, readAt, 1)
		res.clear(7, p22Server, "PVE_FEED")
		pve.tick(false)
		got := reports()
		if len(got) != 1 || got[0].State != killfeed.BatchWithExceptions || got[0].Exceptions != "UNROUTED:1" || got[0].Complete {
			t.Fatalf("reports %+v, want one batch settled with UNROUTED:1", got)
		}
	})
	t.Run("the bounded queue overflows", func(t *testing.T) {
		freshLedger(t)
		tracker, reports := p22Tracker(t)
		d := newP21Discord(t)
		ch := d.channel(t, "p22-pve-overflow")
		feed := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
		pve := p22Pve(t, feed, ch)
		readAt := time.Now()
		for i := 0; i < pveMaxQueue+2; i++ {
			pve.PublishPveDeath(p22PveNotice(killfeed.DeathCauseSuicide, "Walker", p22Timing(readAt, true)))
		}
		tracker.BatchFinished(p22Server, readAt, pveMaxQueue+2)
		snap := tracker.Snapshot(p22Server)
		if len(snap) != 1 || snap[0].Cards != pveMaxQueue+2 || snap[0].Excepted != 2 || snap[0].Exceptions != "PVE_QUEUE_OVERFLOW:2" || snap[0].Waiting != pveMaxQueue {
			t.Fatalf("open batch %+v, want %d cards, 2 pushed out and %d waiting", snap, pveMaxQueue+2, pveMaxQueue)
		}
		if len(reports()) != 0 {
			t.Fatal("the batch was reported while cards wait")
		}
	})
}

// The mixed fixture. One server, one process after a restart:
//
//	read 1   three kills, two of them identical to the letter; one event that makes two cards;
//	         two ordinary deaths, one from a line with no game clock; two PvE deaths beside them
//	         in the shared death feed
//	read 2   events and no card at all
//	read 3   two kills, the second of which Discord never takes
//	besides  a card the process before had recorded and not sent; a card rebuilt from the owed
//	         record; a card with no clock at all; one answer that is lost and asked for again
func TestP22MixedCardsReconcileAgainstWhatDiscordAccepted(t *testing.T) {
	noCoalesce(t)
	p21FastRetry(t)
	p22FastBackoff(t)
	oldBudget := FeedStopBudget
	FeedStopBudget = 100 * time.Millisecond
	t.Cleanup(func() { FeedStopBudget = oldBudget })
	d := newP21Discord(t)
	chK, chD := d.channel(t, "p22-mixed-kills"), d.channel(t, "p22-mixed-deaths")
	j := newMemJournal()
	const keyK, keyD = "KILLFEED:61", "DEATH_FEED:61"

	// The process before: it recorded one kill card and stopped before sending it.
	{
		freshLedger(t)
		p22Tracker(t)
		before := p21Feed(t, d, chK, FeedModeImmediate, 100, false)
		before.SetJournal(j, keyK)
		before.Enqueue(p21Card("carried", p21KillText(90)))
	}

	// This process. Its counters and its batches start empty.
	freshLedger(t)
	tracker, reports := p22Tracker(t)
	var scriptMu sync.Mutex
	lostOnce := false
	p22Script(d, func(s p21Send) p21Action {
		scriptMu.Lock()
		defer scriptMu.Unlock()
		for _, c := range s.Cards {
			if c == "k1" && !lostOnce {
				lostOnce = true
				return p21Action{Accept: true, LoseReply: true} // accepted; the answer never arrives
			}
			if c == "m2" {
				return p21Action{Status: 503} // never taken
			}
		}
		return p21Action{}
	})
	kills := p21Feed(t, d, chK, FeedModeImmediate, 100, false)
	kills.SetJournal(j, keyK)
	deaths := p21Feed(t, d, chD, FeedModeImmediate, 100, false)
	deaths.SetRoute("DEATH_FEED")
	deaths.SetJournal(j, keyD)
	pve := p22Pve(t, deaths, chD)
	p21Run(t, kills)
	p21Run(t, deaths)
	<-kills.Started()
	<-deaths.Started()

	// Read 1.
	r1 := time.Now()
	clock, noClock := p22Timing(r1, true), p22Timing(r1, false)
	kills.EnqueueTimed(p21Card("k1", p21KillText(1)), clock)
	kills.EnqueueTimed(p21Card("twin", p21KillText(2)), clock) // two kills that look the same:
	kills.EnqueueTimed(p21Card("twin", p21KillText(2)), clock) // two cards
	kills.EnqueueTimed(p21Card("k2a", p21KillText(3)), clock)  // one event,
	kills.EnqueueTimed(p21Card("k2b", p21KillText(4)), clock)  // two cards
	deaths.EnqueueTimed(p21Card("d1", "SynthVictim010 died"), noClock)
	deaths.EnqueueTimed(p21Card("d2", "SynthVictim011 died"), clock)
	pve.PublishPveDeath(p22PveNotice(killfeed.DeathCauseSuicide, "Walker", clock))
	pve.PublishPveDeath(p22PveNotice(killfeed.DeathCauseInfected, "Runner", noClock))
	tracker.BatchFinished(p22Server, r1, 8)

	// Outside any read of this process.
	deaths.Enqueue(p21Card("noclock", "SynthVictim012 died"))
	owed := repository.OwedCardKey{GuildID: 7, Kind: repository.OwedCardKill, Ref: "p22-owed-kill"}
	j.putOwed(owed, p22Server, []byte(`{}`))
	if h := kills.EnqueueCard(p21Card("recovered", p21KillText(91)), killfeed.FeedTiming{ServerID: p22Server, ReadAt: r1, ParsedAt: r1.Add(-time.Minute)},
		CardIntent{Owed: &owed, OwedAt: time.Now().Add(-time.Minute), Recovered: true}); h != killfeed.CardRecorded {
		t.Fatalf("setup: the rebuilt card was not recorded: %v", h)
	}

	// Everything but the two PvE cards is in Discord; they wait in the PvE queue. Read 1 is
	// sealed and must still be open, waiting for exactly them.
	p21Await(t, "the kills and deaths of read 1", func() bool {
		s := tracker.Snapshot(p22Server)
		return len(s) == 1 && s[0].Posted == 7
	})
	if s := tracker.Snapshot(p22Server)[0]; s.State != killfeed.BatchStillWaiting || s.Cards != 9 || s.Waiting != 2 || len(reports()) != 0 {
		t.Fatalf("read 1 before its PvE cards were sent: %+v, reports %d; want 9 cards, 2 waiting, no report", s, len(reports()))
	}
	pve.Flush()
	p21Await(t, "read 1 to be reported", func() bool { return len(reports()) == 1 })
	if r := reports()[0]; r.State != killfeed.BatchFullyDelivered || r.Events != 8 || r.Cards != 9 || r.Posted != 9 || r.RepeatConfirmations != 0 {
		t.Fatalf("read 1: %+v, want 8 events, 9 distinct cards, 9 confirmed", r)
	} else if r.AttemptedPositions <= r.Posted {
		t.Fatalf("read 1: %d attempted positions for %d cards: the request that was asked for twice is not counted as a position", r.AttemptedPositions, r.Posted)
	}

	// Read 2: events, no card.
	r2 := r1.Add(time.Second)
	tracker.BatchFinished(p22Server, r2, 3)
	if got := reports(); len(got) != 2 || got[1].State != killfeed.BatchNoCards || got[1].Cards != 0 || got[1].Events != 3 {
		t.Fatalf("read 2: %+v, want a batch of 3 events and no cards", got)
	}

	// Read 3: the second card never arrives.
	r3 := r1.Add(2 * time.Second)
	kills.EnqueueTimed(p21Card("m1", p21KillText(5)), p22Timing(r3, true))
	// (One at a time: two cards queued together may share one request, and the refusal below
	// is of the second card only.)
	p21Await(t, "the first card of read 3", func() bool {
		s := tracker.Snapshot(p22Server)
		return len(s) == 1 && s[0].Posted == 1
	})
	kills.EnqueueTimed(p21Card("m2", p21KillText(6)), p22Timing(r3, true))
	tracker.BatchFinished(p22Server, r3, 2)
	p21Await(t, "the carried and the rebuilt card", func() bool { g := d.accepted(); return g["carried"] == 1 && g["recovered"] == 1 })
	p21Await(t, "every confirmation to be counted", func() bool {
		return p21Route("KILLFEED").Delivered == 8 && p21Route("DEATH_FEED").Delivered == 5
	})
	time.Sleep(150 * time.Millisecond) // several more refused tries of m2

	// 1. What Discord accepted, by card.
	got := d.accepted()
	want := map[string]int{"k1": 1, "twin": 2, "k2a": 1, "k2b": 1, "carried": 1, "recovered": 1, "m1": 1, "d1": 1, "d2": 1, "noclock": 1}
	for id, n := range want {
		if got[id] != n {
			t.Fatalf("Discord accepted %s %d times, want %d (all: %v)", id, got[id], n, got)
		}
	}
	if got["m2"] != 0 {
		t.Fatalf("the card Discord never took is in Discord: %v", got)
	}
	if pv := p22Texts(d, chD, "Walker", "Runner"); pv["Walker"] != 1 || pv["Runner"] != 1 {
		t.Fatalf("PvE cards in Discord: %v, want each once", pv)
	}
	accepted := 0
	_, msgs := d.log()
	for _, m := range msgs {
		accepted += len(m.Embeds)
	}

	// 2. The delivery ledger: distinct cards, each in one class.
	k, dr := p21Route("KILLFEED"), p21Route("DEATH_FEED")
	if int64(accepted) != k.Delivered+dr.Delivered || accepted != 13 {
		t.Fatalf("Discord holds %d cards, the ledger confirmed %d+%d, want 13 on both sides", accepted, k.Delivered, dr.Delivered)
	}
	if k.ConfirmedInBatch != 6 || k.ConfirmedReplayed != 1 || k.ConfirmedRecovered != 1 || k.ConfirmedUnattributed != 0 || k.ConfirmedAfterReport != 0 || k.ConfirmedUnclassified() != 0 {
		t.Fatalf("kill cards: %+v, want 6 in their batch, 1 replayed, 1 recovered", k)
	}
	if dr.ConfirmedInBatch != 4 || dr.ConfirmedUnattributed != 1 || dr.ConfirmedOutOfBatch() != 1 || dr.ConfirmedUnclassified() != 0 || dr.QueuedPve != 2 || dr.ConfirmedPve != 2 {
		t.Fatalf("death cards: %+v, want 4 in their batch (2 of them PvE) and 1 with no batch", dr)
	}
	// Other units stay other units.
	if k.UnknownOutcomes < 1 || k.AttemptedPositions <= k.Delivered || k.Sent <= k.Delivered || k.RepeatConfirmations != 0 {
		t.Fatalf("kill requests: unknown=%d positions=%d sent=%d repeats=%d for %d cards", k.UnknownOutcomes, k.AttemptedPositions, k.Sent, k.RepeatConfirmations, k.Delivered)
	}
	// Queued is this process's own: five of read 1, two of read 3 and the rebuilt card. The card
	// carried in was queued by the process before and is counted as replayed.
	if k.Queued != 8 || k.Replayed != 1 || k.Recovered != 1 {
		t.Fatalf("kill feed queued=%d replayed=%d recovered=%d, want 8, 1 and 1", k.Queued, k.Replayed, k.Recovered)
	}

	// 3. The batches, and the two sides of the same boundary.
	tot, ok := tracker.Totals(p22Server)
	if !ok || tot.FullyDelivered != 1 || tot.NoCards != 1 || tot.WithExceptions != 0 || tot.TimedOut != 0 || tot.CardsIntended != 9 || tot.CardsConfirmed != 9 ||
		tot.Open != 1 || tot.OpenWaiting != 1 || !tot.OldestOpenReadAt.Equal(r3) {
		t.Fatalf("batch totals %+v, want read 1 delivered (9 cards), read 2 without cards, read 3 open with one card waiting", tot)
	}
	open := tracker.Snapshot(p22Server)
	if len(open) != 1 || open[0].State != killfeed.BatchStillWaiting || open[0].Cards != 2 || open[0].Posted != 1 || open[0].Waiting != 1 || open[0].Complete {
		t.Fatalf("read 3: %+v, want it open with its missing card outstanding", open)
	}
	if in := k.ConfirmedInBatch + dr.ConfirmedInBatch; in != tot.CardsConfirmed+int64(open[0].Posted) {
		t.Fatalf("the feeds confirmed %d cards inside batches, the batches hold %d reported + %d open", in, tot.CardsConfirmed, open[0].Posted)
	}
	if len(reports()) != 2 {
		t.Fatalf("%d batches reported, want two: read 3 must not be reported while a card is missing", len(reports()))
	}
	if h := kills.Health(); h.Pending != 1 {
		t.Fatalf("the kill feed holds %d waiting cards, want the one missing card", h.Pending)
	}
}
