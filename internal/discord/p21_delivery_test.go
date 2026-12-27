package discord

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/killfeed"
)

// Phase 2.1, section 2: the mandatory deterministic cases, against the fake Discord over real
// HTTP (p21_fakediscord_test.go). Every assertion is about what the fake accepted, what the
// ledger counts and what the journal holds - never about what a card looks like.

func p21Route(route string) RouteDelivery {
	for _, r := range Deliveries.SnapshotUnbound() {
		if r.Route == route {
			return r
		}
	}
	return RouteDelivery{}
}

func p21FastRetry(t *testing.T) {
	t.Helper()
	base, max := feedRetryBase, feedRetryMax
	feedRetryBase, feedRetryMax = 20*time.Millisecond, 40*time.Millisecond
	t.Cleanup(func() { feedRetryBase, feedRetryMax = base, max })
}

func p21Enqueue(f *RotatingFeed, ids []string, text func(int) string) {
	for i, id := range ids {
		f.Enqueue(p21Card(id, text(i+1)))
	}
}

func p21Once(t *testing.T, d *p21Discord, ids []string) {
	t.Helper()
	got := d.accepted()
	for _, id := range ids {
		if got[id] != 1 {
			t.Fatalf("card %s was accepted %d times, want once (all: %v)", id, got[id], got)
		}
	}
	if dup := d.duplicates(); len(dup) > 0 {
		t.Fatalf("cards accepted more than once: %v", dup)
	}
}

// Row 3. Fresh replies of every size up to the configured maximum, with every card's text
// altered by Discord: each group is one request, every card is settled by that one answer, and
// nothing is sent a second time or read as a partial match.
func TestP21GroupSizesSettleInOneRequest(t *testing.T) {
	for _, max := range []int{6, 10} {
		for _, n := range []int{1, 2, 5, 6, 7, 10, 13} {
			t.Run(fmt.Sprintf("max%d_cards%d", max, n), func(t *testing.T) {
				freshLedger(t)
				noCoalesce(t)
				d := newP21Discord(t)
				d.store = p21StoreEvery
				ch := d.channel(t, fmt.Sprintf("p21-size-%d-%d", max, n))
				f := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
				f.SetMaxCardsPerMessage(max)
				ids := p21IDs("s", 1, n)
				p21Enqueue(f, ids, p21KillText)
				p21Run(t, f)
				p21Await(t, "every card to be settled and counted", func() bool { return f.Health().Pending == 0 && p21Route("KILLFEED").Delivered == int64(n) })
				requests := (n + max - 1) / max
				if d.sendCount() != requests || d.positions() != n {
					t.Fatalf("%d requests carrying %d positions, want %d and %d", d.sendCount(), d.positions(), requests, n)
				}
				p21Once(t, d, ids)
				r := p21Route("KILLFEED")
				if r.Delivered != int64(n) || r.Responses != int64(requests) || r.AttemptedPositions != int64(n) || r.RepeatConfirmations != 0 || r.AmbiguousReplies != 0 {
					t.Fatalf("ledger delivered=%d responses=%d positions=%d repeats=%d ambiguous=%d", r.Delivered, r.Responses, r.AttemptedPositions, r.RepeatConfirmations, r.AmbiguousReplies)
				}
				for reason := range r.Reasons() {
					if strings.HasPrefix(reason, "PRIOR_") || strings.HasPrefix(reason, "REPLY_") && reason != ReasonReplyTextDiffers {
						t.Fatalf("a fresh reply was read as %s", reason)
					}
				}
				if f.Health().Shown != n {
					t.Fatalf("window holds %d cards, want %d", f.Health().Shown, n)
				}
			})
		}
	}
}

// p21Pending builds waiting cards with chosen nonces: two processes holding the same card hold
// it under the same nonce.
func p21Pending(ids []string, text func(string) string) []feedItem {
	out := make([]feedItem, len(ids))
	now := time.Now()
	for i, id := range ids {
		out[i] = feedItem{embed: p21Card(id, text(id)), enqueuedAt: now, nonce: "nonce-" + id}
	}
	return out
}

// Row 4, without a shared record. A first attempt made [A,B] under A's nonce. Another holder of
// A sends [A,C] under the same nonce and Discord answers with the message that exists: [A,B],
// two cards, as many as were sent. A is proven. C is not taken for the second card - the answer
// is older than the attempt that asked - and is not sent again on a guess either: it is held,
// visible as uncertain, and B is not posted twice.
func TestP21OverlappingRetryUnderOneNonceDoesNotCreditTheOtherCard(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	d := newP21Discord(t)
	d.store = p21StoreEmojiFallback
	ch := d.channel(t, "p21-overlap")
	text := func(id string) string { return "<:skull:112233445566778899> Synth" + id + " eliminated Other" + id }

	skew := feedPriorSkew
	feedPriorSkew = 20 * time.Millisecond
	t.Cleanup(func() { feedPriorSkew = skew })
	first := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	first.pending = p21Pending([]string{"A", "B"}, text)
	stopFirst := p21Run(t, first)
	p21Await(t, "the first attempt", func() bool { return first.Health().Pending == 0 })
	stopFirst()
	time.Sleep(150 * time.Millisecond) // the first attempt's message is older than the second attempt

	second := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	second.SetRoute("OVERLAP_SECOND") // its own ledger record, as its own process would have
	second.pending = p21Pending([]string{"A", "C"}, text)
	p21Run(t, second)
	p21Await(t, "the answer to the overlapping attempt", func() bool { return second.Health().Held == 1 })
	time.Sleep(10 * feedRetryMax) // several retry periods: nothing more may be sent

	sends, _ := d.log()
	if len(sends) != 2 || strings.Join(sends[1].Cards, ",") != "A,C" || sends[1].Nonce != sends[0].Nonce {
		t.Fatalf("sends %+v: want [A,B] then [A,C] under the same nonce, and nothing after", sends)
	}
	got := d.accepted()
	if got["A"] != 1 || got["B"] != 1 || got["C"] != 0 {
		t.Fatalf("accepted %v: A and B once, C not yet", got)
	}
	r := p21Route("OVERLAP_SECOND")
	if r.Delivered != 1 || r.Reasons()[ReasonPriorUnproven] == 0 {
		t.Fatalf("second holder: delivered=%d reasons=%v; want A alone proven, PRIOR_GROUP_UNPROVEN", r.Delivered, r.Reasons())
	}
	h := second.Health()
	if h.Pending != 1 || h.Uncertain != 1 || h.HeldReason == "" {
		t.Fatalf("C must be waiting, uncertain and held with a reason: %+v", h)
	}
}

// Row 4, as production runs: the feeds share a journal, and the journal records every attempt
// before it is sent. The first process queues A and B; a replacement that restored A alone, and
// then queued C, cannot pin [A,C] - A is pinned to [A,B] - so the request the incident needs is
// never made. Whoever settles [A,B], each card is accepted once and recorded once.
func TestP21OverlapWithASharedJournalNeverSendsAnotherGroupUnderTheNonce(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	d := newP21Discord(t)
	d.store = p21StoreEvery
	ch := d.channel(t, "p21-overlap-j")
	j := newMemJournal()
	var lost atomic.Bool
	d.script = func(s p21Send) p21Action {
		if len(s.Cards) == 2 && lost.CompareAndSwap(false, true) {
			return p21Action{Accept: true, LoseReply: true} // accepted, the answer never arrives
		}
		return p21Action{}
	}
	text := func(n int) string { return fmt.Sprintf("<:skull:112233445566778899> Overlap %d", n) }

	first := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	first.SetJournal(j, "feed-overlap")
	first.Enqueue(p21Card("A", text(1))) // recorded; not sent: the first process is not running yet

	var open atomic.Bool
	second := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	second.SetRoute("OVERLAP_SECOND")
	second.SetJournal(j, "feed-overlap")
	second.store = nil // no destination until open: its cards wait
	second.routeLookupFn = func() (string, bool, error) {
		if open.Load() {
			return ch, true, nil
		}
		return "", false, nil
	}
	p21Run(t, second)
	<-second.Started() // it has restored A
	second.Enqueue(p21Card("C", text(3)))

	first.Enqueue(p21Card("B", text(2)))
	p21Run(t, first)
	p21Await(t, "the first attempt to be accepted", func() bool { return d.sendCount() >= 1 })
	open.Store(true)
	second.poke()
	// The queues empty a moment before the journal is written: wait for the recorded messages too.
	p21Await(t, "every card to be settled and recorded", func() bool {
		rows, _ := j.Open(context.Background(), "feed-overlap")
		for _, row := range rows {
			if row.MessageID == "" {
				return false
			}
		}
		return first.Health().Pending == 0 && second.Health().Pending == 0 && len(rows) == 3
	})

	t.Cleanup(func() {
		if t.Failed() {
			sends, msgs := d.log()
			for _, s := range sends {
				t.Logf("request %d: cards %v, nonce of %s", s.N, s.Cards, map[bool]string{true: "its first card", false: "another card"}[len(s.Embeds) > 0 && strings.HasSuffix(s.Nonce, s.Nonce)])
			}
			for _, m := range msgs {
				t.Logf("message %s: cards %v nonce %q", m.ID, m.Cards, m.Nonce)
			}
			for _, s := range sends {
				t.Logf("request %d nonce %q", s.N, s.Nonce)
			}
		}
	})
	p21Once(t, d, []string{"A", "B", "C"})
	sends, _ := d.log()
	// Whichever process got to a nonce first, every request under it carries the same cards -
	// or its first card alone.
	groups := map[string]string{}
	for _, s := range sends {
		cards := strings.Join(s.Cards, ",")
		if len(s.Cards) == 1 {
			continue
		}
		if have, ok := groups[s.Nonce]; ok && have != cards {
			t.Fatalf("two different groups under one nonce: %s and %s", have, cards)
		}
		groups[s.Nonce] = cards
	}
	rows, _ := j.Open(t.Context(), "feed-overlap")
	for _, c := range rows {
		if c.MessageID == "" {
			t.Fatalf("card %s is not recorded as posted", c.Nonce)
		}
	}
}

// Row 5. Answers that prove nothing: none confirms a card, none makes the feed send the card as
// a new message, and none makes it delete anything. The card is settled by the next answer that
// does prove it - the same message, returned for the same nonce.
func TestP21RepliesThatProveNothingConfirmNothing(t *testing.T) {
	for _, c := range []struct {
		name   string
		act    p21Action
		reason string
		// byLook: the answer says a webhook wrote the message, and no nonce protects a webhook
		// send - so the cards are not sent again but looked for, and found in the channel (the
		// bot's own message, the same cards in the same order).
		byLook bool
	}{
		{"no embeds", p21Action{NoEmbeds: true}, ReasonReplyNoEmbeds, false},
		{"no id", p21Action{NoID: true}, ReasonReplyNoID, false},
		{"another author", p21Action{Author: p21OtherBotID}, ReasonReplyForeignAuthor, false},
		{"a foreign webhook", p21Action{ReplyWebhookID: "999000111"}, ReasonReplyForeignAuthor, true},
		{"another channel", p21Action{ReplyChannel: "424242"}, ReasonReplyWrongChannel, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			freshLedger(t)
			noCoalesce(t)
			p21FastRetry(t)
			d := newP21Discord(t)
			d.store = p21StoreEvery
			ch := d.channel(t, "p21-amb-"+strings.ReplaceAll(c.name, " ", "-"))
			gate, held := make(chan struct{}), make(chan int, 1)
			d.script = func(s p21Send) p21Action {
				switch s.N {
				case 1:
					return c.act
				case 2:
					return p21Action{Hold: gate, Held: held}
				}
				return p21Action{}
			}
			f := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
			f.SetMaxCardsPerMessage(6)
			ids := p21IDs("a", 1, 3)
			p21Enqueue(f, ids, p21KillText)
			p21Run(t, f)
			retried := false
			p21Await(t, "the retry, or the look that settles the cards", func() bool {
				select {
				case <-held:
					retried = true
					return true
				default:
					return f.Health().Pending == 0 && p21Route("KILLFEED").Delivered == 3
				}
			})
			if retried == c.byLook {
				t.Fatalf("retried=%v, want the cards settled by look=%v", retried, c.byLook)
			}
			r := p21Route("KILLFEED")
			if r.AmbiguousReplies != 1 || r.Reasons()[c.reason] != 3 {
				t.Fatalf("after the answer: ambiguous=%d reasons=%v", r.AmbiguousReplies, r.Reasons())
			}
			if retried {
				// The retry is on its way: this is the state after the first answer.
				if h := f.Health(); r.Delivered != 0 || h.Pending != 3 || h.Uncertain != 3 || h.Shown != 0 {
					t.Fatalf("the cards must wait, uncertain, and nothing is shown: delivered=%d %+v", r.Delivered, h)
				}
			} else if d.sendCount() != 1 || r.Reconciled != 3 {
				t.Fatalf("%d requests, %d cards found by the look: want 1 and 3", d.sendCount(), r.Reconciled)
			}
			close(gate)
			p21Await(t, "the cards to be settled", func() bool { return f.Health().Pending == 0 && p21Route("KILLFEED").Delivered == 3 })
			p21Once(t, d, ids)
			sends, _ := d.log()
			for _, s := range sends {
				if s.Nonce != sends[0].Nonce || len(s.Cards) != 3 {
					t.Fatalf("every request must be the same attempt: %+v", sends)
				}
			}
			if r := p21Route("KILLFEED"); r.Delivered != 3 || d.deletes != 0 {
				t.Fatalf("delivered=%d deletes=%d, want 3 and 0", r.Delivered, d.deletes)
			}
		})
	}
}

// Row 5. Cards that read the same are different cards: three with identical text in one message
// are three confirmations by one answer. A reply that lists them in another order is still that
// message. And a prior message under the nonce that is shorter than the request settles its
// first card only - the others go out, once, in an attempt of their own.
func TestP21IdenticalCardsReorderedReplyAndShorterPriorGroup(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	same := func(int) string { return "<:skull:112233445566778899> the same words on every card" }

	t.Run("identical cards and a reordered reply", func(t *testing.T) {
		freshLedger(t)
		d := newP21Discord(t)
		d.store = p21StoreEvery
		d.script = func(p21Send) p21Action { return p21Action{Reorder: true} }
		ch := d.channel(t, "p21-same")
		f := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
		ids := p21IDs("i", 1, 3)
		p21Enqueue(f, ids, same)
		p21Run(t, f)
		p21Await(t, "every card to be settled and counted", func() bool { return f.Health().Pending == 0 && p21Route("KILLFEED").Delivered == 3 })
		p21Once(t, d, ids)
		if r := p21Route("KILLFEED"); d.sendCount() != 1 || r.Delivered != 3 {
			t.Fatalf("requests=%d delivered=%d, want 1 and 3", d.sendCount(), r.Delivered)
		}
	})

	t.Run("a shorter prior group", func(t *testing.T) {
		freshLedger(t)
		d := newP21Discord(t)
		d.store = p21StoreEvery
		ch := d.channel(t, "p21-shorter")
		text := func(id string) string { return "<:skull:112233445566778899> Synth " + id }
		prior := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
		prior.SetRoute("PRIOR")
		prior.pending = p21Pending([]string{"A"}, text)
		stop := p21Run(t, prior)
		p21Await(t, "the prior message", func() bool { return prior.Health().Pending == 0 })
		stop()

		f := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
		f.pending = p21Pending([]string{"A", "B", "C"}, text)
		p21Run(t, f)
		p21Await(t, "every card to be settled and counted", func() bool { return f.Health().Pending == 0 && p21Route("KILLFEED").Delivered == 3 })
		p21Once(t, d, []string{"A", "B", "C"})
		sends, _ := d.log()
		if len(sends) != 3 || strings.Join(sends[2].Cards, ",") != "B,C" || sends[2].Nonce == sends[1].Nonce {
			t.Fatalf("want [A], [A,B,C] answered by [A], then [B,C] under its own nonce: %+v", sends)
		}
		if r := p21Route("KILLFEED"); r.Delivered != 3 || r.Reasons()[ReasonPriorHeadOnly] == 0 {
			t.Fatalf("delivered=%d reasons=%v", r.Delivered, r.Reasons())
		}
	})

	t.Run("a longer prior group", func(t *testing.T) {
		freshLedger(t)
		d := newP21Discord(t)
		d.store = p21StoreEvery // altered beyond what the text comparison allows for
		ch := d.channel(t, "p21-longer")
		text := func(id string) string { return "<:skull:112233445566778899> Synth " + id }
		prior := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
		prior.SetRoute("PRIOR")
		prior.pending = p21Pending([]string{"A", "B", "C", "D"}, text)
		stop := p21Run(t, prior)
		p21Await(t, "the prior message", func() bool { return prior.Health().Pending == 0 })
		stop()

		f := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
		f.pending = p21Pending([]string{"A", "B"}, text)
		p21Run(t, f)
		p21Await(t, "the answer", func() bool { return p21Route("KILLFEED").Delivered == 1 })
		time.Sleep(10 * feedRetryMax)
		p21Once(t, d, []string{"A", "B", "C", "D"}) // B is not posted a second time
		if h := f.Health(); h.Pending+h.Unresolved != 1 || p21Route("KILLFEED").Delivered != 1 {
			t.Fatalf("B must be held, not counted: %+v delivered=%d", h, p21Route("KILLFEED").Delivered)
		}
	})
}

// Row 6. The answer to an accepted message is lost; a 5xx hides an accepted message; Discord
// asks to wait. Each time the same attempt is asked again under the same nonce, the message
// exists once, and every card is confirmed once.
func TestP21LostResponseServerErrorAndRateLimit(t *testing.T) {
	for _, c := range []struct {
		name string
		act  p21Action
	}{
		{"lost response after acceptance", p21Action{Accept: true, LoseReply: true}},
		{"lost response, nothing accepted", p21Action{LoseReply: true}},
		{"server error after acceptance", p21Action{Status: 503, Accept: true}},
		{"rate limited", p21Action{Status: 429, RetryAfter: 0.05}},
	} {
		t.Run(c.name, func(t *testing.T) {
			freshLedger(t)
			noCoalesce(t)
			p21FastRetry(t)
			d := newP21Discord(t)
			d.store = p21StoreEvery
			ch := d.channel(t, "p21-lost-"+strings.ReplaceAll(strings.ReplaceAll(c.name, " ", "-"), ",", ""))
			d.script = func(s p21Send) p21Action {
				if s.N == 1 {
					return c.act
				}
				return p21Action{}
			}
			j := newMemJournal()
			f := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
			f.SetJournal(j, "feed-lost")
			f.SetMaxCardsPerMessage(6)
			ids := p21IDs("l", 1, 6)
			p21Enqueue(f, ids, p21KillText)
			p21Run(t, f)
			// The queue empties a moment before the ledger and the journal are written: wait for both.
			p21Await(t, "every card to be settled and counted", func() bool {
				rows, _ := j.Open(context.Background(), "feed-lost")
				recorded := 0
				for _, row := range rows {
					if row.MessageID != "" {
						recorded++
					}
				}
				return f.Health().Pending == 0 && p21Route("KILLFEED").Delivered == 6 && recorded == 6
			})
			p21Once(t, d, ids)
			sends, msgs := d.log()
			for _, s := range sends {
				if s.Nonce != sends[0].Nonce || len(s.Cards) != 6 {
					t.Fatalf("every request must be the same attempt: %+v", sends)
				}
			}
			r := p21Route("KILLFEED")
			if len(msgs) != 1 || r.Delivered != 6 || r.AttemptedPositions < 6 || r.AttemptedPositions > int64(6*len(sends)) || j.attempts != 1 {
				t.Fatalf("messages=%d delivered=%d positions=%d attempts recorded=%d", len(msgs), r.Delivered, r.AttemptedPositions, j.attempts)
			}
			rows, _ := j.Open(t.Context(), "feed-lost")
			for _, row := range rows {
				if row.MessageID != msgs[0].ID || row.AttemptNonce != sends[0].Nonce || row.AttemptSize != 6 {
					t.Fatalf("journal row %+v: want the one message and the attempt that made it", row)
				}
			}
		})
	}
}

// Row 6. A group Discord rejects is tried card by card: only the card rejected on its own is
// closed, with its reason, in the journal and in its batch; the others are delivered once.
func TestP21RejectedGroupLosesOnlyTheRejectedCard(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	d := newP21Discord(t)
	ch := d.channel(t, "p21-rejected")
	d.script = func(s p21Send) p21Action {
		for _, c := range s.Cards {
			if c == "r002" {
				return p21Action{Status: 400, Code: 50035}
			}
		}
		return p21Action{}
	}
	tracker := killfeed.NewBatchTracker()
	old := killfeed.Batches
	killfeed.Batches = tracker
	t.Cleanup(func() { killfeed.Batches = old })
	var mu sync.Mutex
	var reports []killfeed.BatchReport
	t.Cleanup(tracker.SetSink(func(r killfeed.BatchReport) { mu.Lock(); reports = append(reports, r); mu.Unlock() }))

	f := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	// With the journal: the refused group's recorded attempt must not stand in the way of its
	// cards going out one by one.
	f.SetJournal(newMemJournal(), "feed-rejected")
	read := time.Now()
	ids := p21IDs("r", 1, 4)
	for i, id := range ids {
		f.EnqueueTimed(p21Card(id, p21KillText(i+1)), killfeed.FeedTiming{ServerID: 77, ReadAt: read, ParsedAt: read})
	}
	tracker.BatchFinished(77, read, 9)
	p21Run(t, f)
	// The queue empties a moment before the last card is confirmed in its batch: wait for the report.
	p21Await(t, "the queue to empty and the batch to be reported", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return f.Health().Pending == 0 && len(reports) > 0
	})
	got := d.accepted()
	if got[ids[0]] != 1 || got[ids[1]] != 0 || got[ids[2]] != 1 || got[ids[3]] != 1 {
		t.Fatalf("accepted %v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reports) != 1 {
		t.Fatalf("reports %+v", reports)
	}
	r := reports[0]
	if r.State != killfeed.BatchWithExceptions || r.Complete || r.Cards != 4 || r.Posted != 3 || r.Exceptions != dropRejected+":1" {
		t.Fatalf("batch report %+v", r)
	}
}

// Row 6. The journal cannot take the confirmation: the card is delivered and counted once, is
// not sent again, and the journal is brought up to it when it answers again.
func TestP21JournalOutageAtConfirmationIsRetriedNotResent(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	d := newP21Discord(t)
	ch := d.channel(t, "p21-receipt")
	j := newMemJournal()
	f := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	f.SetJournal(j, "feed-receipt")
	ids := p21IDs("j", 1, 3)
	p21Enqueue(f, ids, p21KillText)
	j.mu.Lock()
	j.failPosted = true
	j.mu.Unlock()
	p21Run(t, f)
	p21Await(t, "the cards to be delivered and the failed receipts counted", func() bool {
		r := p21Route("KILLFEED")
		return f.Health().Pending == 0 && r.Delivered == 3 && r.ReceiptsUnrecorded == 3
	})
	r := p21Route("KILLFEED")
	if r.Delivered != 3 || r.ReceiptsUnrecorded != 3 || j.open("feed-receipt") != 3 {
		t.Fatalf("delivered=%d unrecorded=%d", r.Delivered, r.ReceiptsUnrecorded)
	}
	j.mu.Lock()
	j.failPosted = false
	j.mu.Unlock()
	f.Enqueue(p21Card("j4", p21KillText(4))) // the next pass writes the receipts
	p21Await(t, "the receipts to be recorded", func() bool {
		rows, _ := j.Open(t.Context(), "feed-receipt")
		for _, row := range rows {
			if row.MessageID == "" {
				return false
			}
		}
		return len(rows) == 4
	})
	p21Once(t, d, append(ids, "j4"))
	if r := p21Route("KILLFEED"); r.Delivered != 4 || d.sendCount() != 2 {
		t.Fatalf("delivered=%d requests=%d, want 4 and 2", r.Delivered, d.sendCount())
	}
}

// Row 6, restart or takeover between steps. A process records its attempt, Discord accepts the
// message, and the process is gone before the answer. The process that takes the cards over
// sends exactly that attempt again - the same cards under the same nonce - and so learns of the
// message that exists; cards queued meanwhile follow in an attempt of their own.
func TestP21TakeoverReproducesTheRecordedAttempt(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	d := newP21Discord(t)
	d.store = p21StoreEvery
	ch := d.channel(t, "p21-takeover")
	j := newMemJournal()
	frozen, held := make(chan struct{}), make(chan int, 1)
	d.script = func(s p21Send) p21Action {
		switch s.N {
		case 1:
			return p21Action{Accept: true, LoseReply: true}
		case 2:
			return p21Action{Hold: frozen, Held: held} // the first process never gets further
		}
		return p21Action{}
	}
	first := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	first.SetRoute("FIRST")
	first.SetJournal(j, "feed-takeover")
	ids := p21IDs("t", 1, 4)
	p21Enqueue(first, ids, p21KillText)
	go first.Run(t.Context())
	// The first process is let go and awaited before the test ends: it must not still be
	// counting into the ledger when the next test replaces it.
	t.Cleanup(func() { close(frozen); first.WaitDone() })
	<-held

	second := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	second.SetJournal(j, "feed-takeover")
	second.Enqueue(p21Card("t5", p21KillText(5)))
	p21Run(t, second)
	<-second.Started()
	p21Await(t, "the takeover to settle and count every card", func() bool {
		return second.Health().Pending == 0 && p21Route("KILLFEED").Delivered == 5
	})
	p21Once(t, d, append(ids, "t5"))
	sends, msgs := d.log()
	last := sends[len(sends)-1]
	if len(msgs) != 2 || len(msgs[0].Cards) != 4 || strings.Join(last.Cards, ",") != "t5" {
		t.Fatalf("want the one message of four and then t5 alone: messages=%d last=%+v", len(msgs), last)
	}
	if r := p21Route("KILLFEED"); r.Delivered != 5 {
		t.Fatalf("the process that took over confirmed %d cards, want 5", r.Delivered)
	}
}

// Row 6. A card restored from a row an older build wrote may have been sent in a message nothing
// records. It is never put in a group: it goes out alone under its own nonce.
func TestP21LegacyRowsAreSentAlone(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	d := newP21Discord(t)
	ch := d.channel(t, "p21-legacy")
	j := newMemJournal()
	j.legacy = true
	old := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	old.SetJournal(j, "feed-legacy")
	ids := p21IDs("g", 1, 3)
	p21Enqueue(old, ids, p21KillText) // recorded as an older build records, never sent

	f := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	f.SetJournal(j, "feed-legacy")
	p21Run(t, f)
	<-f.Started()
	p21Await(t, "the queue to empty", func() bool { return f.Health().Pending == 0 })
	p21Once(t, d, ids)
	sends, _ := d.log()
	if len(sends) != 3 {
		t.Fatalf("%d requests, want one a card", len(sends))
	}
	for _, s := range sends {
		if len(s.Cards) != 1 {
			t.Fatalf("a legacy card was grouped: %+v", s)
		}
	}
}

// Row 7. Cards that arrive while an answer is awaited are neither lost nor mixed into the
// attempt in flight; the window counts cards and evicts whole messages of this feed only.
func TestP21ArrivalsDuringASendAndWindowEviction(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	d := newP21Discord(t)
	d.store = p21StoreEvery
	ch := d.channel(t, "p21-arrivals")
	foreign := d.seed(ch, p21OtherBotID, "", p21Card("foreign", "someone else's message"))
	gate, held := make(chan struct{}), make(chan int, 1)
	d.script = func(s p21Send) p21Action {
		if s.N == 1 {
			return p21Action{Hold: gate, Held: held}
		}
		return p21Action{}
	}
	f := p21Feed(t, d, ch, FeedModeImmediate, 5, false)
	f.SetMaxCardsPerMessage(3)
	ids := p21IDs("w", 1, 8)
	p21Enqueue(f, ids[:2], p21KillText)
	p21Run(t, f)
	<-held
	for i := 2; i < 8; i++ {
		f.Enqueue(p21Card(ids[i], p21KillText(i+1))) // arrive while the first answer is awaited
	}
	close(gate)
	p21Await(t, "every card to be settled and counted", func() bool { return f.Health().Pending == 0 && p21Route("KILLFEED").Delivered == 8 })
	p21Once(t, d, ids)
	sends, msgs := d.log()
	var order []string
	for _, s := range sends {
		order = append(order, s.Cards...)
	}
	if strings.Join(order, ",") != strings.Join(ids, ",") || strings.Join(sends[0].Cards, ",") != ids[0]+","+ids[1] {
		t.Fatalf("order %v; the attempt in flight must stay [w1,w2]", order)
	}
	shown := d.shown(ch)
	if len(shown)-1 > 5 || f.Health().Shown != len(shown)-1 {
		t.Fatalf("channel shows %v, the feed counts %d: at most five of its own", shown, f.Health().Shown)
	}
	for _, m := range msgs {
		if m.ID == foreign.ID && m.Deleted {
			t.Fatal("a message of another author was deleted")
		}
	}
	if r := p21Route("KILLFEED"); r.Delivered != 8 {
		t.Fatalf("delivered=%d, want 8", r.Delivered)
	}
}

// Row 7, rotating mode: one message a card. An answer that proves nothing confirms nothing; the
// card is asked for again under its nonce in the next cycle and is shown once.
func TestP21RotatingCycleCountsOnlyProvenCards(t *testing.T) {
	freshLedger(t)
	d := newP21Discord(t)
	d.store = p21StoreEvery
	ch := d.channel(t, "p21-rotating")
	d.script = func(s p21Send) p21Action {
		if s.N == 2 {
			return p21Action{NoEmbeds: true}
		}
		return p21Action{}
	}
	f := p21Feed(t, d, ch, FeedModeRotating, 10, false)
	ids := p21IDs("c", 1, 3)
	p21Enqueue(f, ids, p21KillText)
	defer f.openSendContext()()
	f.flush()
	r := p21Route("KILLFEED")
	if r.Delivered != 1 || r.AmbiguousReplies != 1 || f.Health().Pending != 2 {
		t.Fatalf("first cycle: delivered=%d ambiguous=%d pending=%d", r.Delivered, r.AmbiguousReplies, f.Health().Pending)
	}
	f.flush()
	p21Once(t, d, ids)
	if r := p21Route("KILLFEED"); r.Delivered != 3 || f.Health().Pending != 0 {
		t.Fatalf("second cycle: delivered=%d pending=%d", r.Delivered, f.Health().Pending)
	}
}
