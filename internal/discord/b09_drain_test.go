package discord

// B09 (core optimization, phase 6): accepted work is drained before the feeds' final flush, and
// what a stop cannot deliver is recorded or counted, never silently lost. These tests stop a
// worker at chosen points, held there by a barrier (never by a sleep), and then reconcile every
// accepted event (b09_rig_test.go). They change nothing in production; where today's behaviour
// is a limit and not a goal, the test says PINNED.

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

func b09Modes(t *testing.T, run func(t *testing.T, mode string)) {
	for _, mode := range []string{FeedModeRotating, FeedModeImmediate} {
		t.Run(mode, func(t *testing.T) { run(t, mode) })
	}
}

func b09WantClean(t *testing.T, o b09Outcome) {
	t.Helper()
	t.Logf("B09|%s|%s", t.Name(), o)
	if !o.clean() {
		t.Fatalf("the run does not reconcile: %s (unexplained %v)", o, o.Unexplained)
	}
}

func b09Titles(from, to int) []string {
	var out []string
	for n := from; n <= to; n++ {
		out = append(out, b09ID(n))
	}
	return out
}

// The worker is cancelled while an event's row is being committed, with another event already
// accepted behind it. Both are finished: stored, rewarded once, and their cards posted by the
// final flush, which comes after the drain.
func TestB09CancelAtCommitFinishesAcceptedEvents(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		w := newB09World()
		p := w.start(t, mode, 50)
		p.acceptAll(1, 3)
		release := w.store.holdCommitOf(b09ID(4))
		answers := make(chan error, 2)
		go func() { answers <- p.accept(b09ID(4)) }()
		b09Recv(t, "the commit of ev-0004 to begin", w.store.held)
		go func() { answers <- p.accept(b09ID(5)) }()
		b09Await(t, "ev-0005 to be accepted behind it", func() bool { return p.pq.Depth() == 1 })

		p.cancelWorker() // the stop begins while the commit is in flight
		release()
		p.stop()
		for i := 0; i < 2; i++ {
			if err := b09Recv(t, "the queue's answers", answers); err != nil {
				t.Fatalf("an accepted event was answered with %v", err)
			}
		}
		o := w.reconcile(p.channel, p.key, b09Ledger())
		b09WantClean(t, o)
		if o.Accepted != 5 || len(o.Posted) != 5 {
			t.Fatalf("want 5 stored and 5 posted: %s", o)
		}
	})
}

// The worker is cancelled after an event is committed and rewarded but before its card is
// handed to the feed. The feed is still running (it stops after the drain), so the card is
// posted.
func TestB09CancelBeforeCardIsQueuedStillPostsIt(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		w := newB09World()
		p := w.start(t, mode, 50)
		entered, gate := make(chan struct{}, 1), make(chan struct{})
		p.beforeCard = func(id string) {
			if id == b09ID(2) {
				entered <- struct{}{}
				<-gate
			}
		}
		p.acceptAll(1, 1)
		answer := make(chan error, 1)
		go func() { answer <- p.accept(b09ID(2)) }()
		b09Recv(t, "ev-0002 to be committed and rewarded", entered)
		p.cancelWorker()
		close(gate)
		p.stop()
		if err := b09Recv(t, "the queue's answer", answer); err != nil {
			t.Fatal(err)
		}
		o := w.reconcile(p.channel, p.key, b09Ledger())
		b09WantClean(t, o)
		if o.Accepted != 2 || len(o.Posted) != 2 {
			t.Fatalf("want 2 stored and 2 posted: %s", o)
		}
	})
}

// Immediate mode: the stop arrives while a card is being written to the journal. The write
// finishes, the card is posted once and its row closed.
//
// Since PH04 that write is the card's durable intent and is made before the card is queued, on
// the goroutine that accepted the event (it was the feed's own goroutine, after queueing). So
// the stop now finds the event not yet answered - and it must stay unanswered until the write
// has committed.
func TestB09CancelDuringJournalWritePostsOnce(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	gate := make(chan struct{})
	w.recordGate = gate
	p := w.start(t, FeedModeImmediate, 50)
	accepted := make(chan error, 1)
	go func() { accepted <- p.accept(b09ID(1)) }()
	b09Recv(t, "the journal write to begin", w.recordHeld)

	stopped := make(chan struct{})
	go func() { p.stop(); close(stopped) }() // the stop arrives while the journal write is in flight
	select {
	case err := <-accepted:
		t.Fatalf("the event was answered (%v) before its card's intent was written", err)
	case <-time.After(50 * time.Millisecond):
	}
	w.mu.Lock()
	w.recordGate = nil
	w.mu.Unlock()
	close(gate)
	if err := b09Recv(t, "the event's answer", accepted); err != nil {
		t.Fatal(err)
	}
	b09Recv(t, "the stop", stopped)

	o := w.reconcile(p.channel, p.key, b09Ledger())
	b09WantClean(t, o)
	if len(o.Posted) != 1 || w.sendCount() != 1 || w.journal.open(p.key) != 1 {
		t.Fatalf("want one card posted by one request, its journal row marked posted (open as shown): %s, %d requests, %d open rows", o, w.sendCount(), w.journal.open(p.key))
	}
	if r, _ := serverRoute(t, b09Server, "KILLFEED"); r.Dropped != 0 || r.JournalFailures != 0 {
		t.Fatalf("nothing was dropped and no journal write failed: %+v", r)
	}
}

// The stop arrives while a card is being sent. The send finishes; the card is in the channel
// once and is not sent again.
func TestB09CancelDuringSendPostsOnce(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		w := newB09World()
		p := w.start(t, mode, 50)
		release := w.holdSend(1)
		p.acceptAll(1, 1)
		stopped := make(chan struct{})
		if mode == FeedModeImmediate {
			b09Recv(t, "the send to begin", w.held)
			go func() { p.stop(); close(stopped) }()
		} else {
			// A rotating feed sends only at its cycle: here the final flush.
			go func() { p.stop(); close(stopped) }()
			b09Recv(t, "the final flush's send to begin", w.held)
		}
		select {
		case <-stopped:
			t.Fatal("the stop returned while a send was in flight")
		default:
		}
		release()
		b09Recv(t, "the stop to finish", stopped)
		o := w.reconcile(p.channel, p.key, b09Ledger())
		b09WantClean(t, o)
		if len(o.Posted) != 1 || w.sendCount() != 1 {
			t.Fatalf("want one card by one request: %s, %d requests", o, w.sendCount())
		}
	})
}

// Immediate mode, the ambiguous case: Discord creates the message but its reply never arrives.
// Every further attempt - the two in-call retries, the final flush, and the next process's
// replay from the journal - carries the SAME nonce, so Discord answers with the message it
// already has. One card, one reward, and the row is closed by the next start.
//
// PINNED: that protection is Discord's enforced nonce, which Discord keeps only for a few
// minutes. A replay after a longer stop would post the card a second time. It would never score
// again: the feed has no path to the store.
func TestB09ImmediateLostReplyIsResentOnlyUnderTheSameNonce(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	w.script = func(int, string, []string) b09Verdict { return b09Verdict{kind: b09LostReply} }
	p := w.start(t, FeedModeImmediate, 50)
	p.acceptAll(1, 1)
	// A pass is three attempts. (The start of Run wakes the feed once too, so the card may get
	// one pass or two before the stop; the count of passes is not what is pinned here.)
	b09Await(t, "the three attempts of the first pass", func() bool { return w.sendCount() >= 3 })
	o := w.reconcile(p.channel, p.key, b09Ledger())
	b09WantClean(t, o)
	if len(o.Ambiguous) != 1 {
		t.Fatalf("want the card ambiguous (in the channel, never confirmed): %s", o)
	}
	p.stop() // the final flush tries again and still hears nothing
	atStop := w.sendCount()
	if atStop < 6 || atStop%3 != 0 {
		t.Fatalf("requests after the final flush = %d, want whole passes of 3, at least two", atStop)
	}
	if w.journal.open(p.key) != 1 {
		t.Fatal("the unconfirmed card must stay in the journal as waiting")
	}
	if r, _ := serverRoute(t, b09Server, "KILLFEED"); r.Dropped != 0 {
		t.Fatalf("an unconfirmed journalled card is not dropped: %+v", r)
	}

	w.mu.Lock()
	w.script = nil // Discord answers again
	w.mu.Unlock()
	p2 := w.start(t, FeedModeImmediate, 50)
	b09Await(t, "the next start's replay", func() bool { return w.sendCount() == atStop+1 })
	p2.stop()
	if got := w.sendCount(); got != atStop+1 {
		t.Fatalf("the next start sent %d requests, want the one replay", got-atStop)
	}
	w.mu.Lock()
	nonces, posts := append([]string(nil), w.sendNonces...), len(w.posts)
	w.mu.Unlock()
	for _, n := range nonces {
		if n == "" || n != nonces[0] {
			t.Fatalf("every attempt must carry the card's one nonce, got %q", nonces)
		}
	}
	if posts != 1 {
		t.Fatalf("the channel holds %d messages, want 1", posts)
	}
	o = w.reconcile(p.channel, p.key, b09Ledger())
	b09WantClean(t, o)
	if len(o.Posted) != 1 || len(o.Ambiguous) != 0 {
		t.Fatalf("after the replay the card is confirmed: %s", o)
	}
}

// Rotating mode, the ambiguous case. The in-call retries reuse the nonce, so there is one card.
//
// This was pinned as TestB09RotatingLostReplyIsCountedDroppedAndNeverResent: a rotating feed had
// no journal, counted the card as dropped while it was in the channel, and never learned the
// message's id, so no later cycle and no later process removed it
// (hardening/evidence/PH04-before.txt). Since PH04 the card is recorded: the stopping feed keeps
// it as waiting, the next start asks for it again under the same nonce, Discord answers with the
// message that already exists, and the card is then a known, confirmed card of the feed -
// posted once, scored once, and removed by the cycle like any other. (The nonce is the limit:
// Discord keeps it for a few minutes only; see PH05.)
func TestB09RotatingLostReplyIsResolvedUnderTheSameNonce(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	w.script = func(int, string, []string) b09Verdict { return b09Verdict{kind: b09LostReply} }
	p := w.start(t, FeedModeRotating, 50)
	p.acceptAll(1, 1)
	p.stop()
	if got := w.sendCount(); got != 3 {
		t.Fatalf("requests = %d, want the 3 attempts of the final flush", got)
	}
	o := w.reconcile(p.channel, p.key, b09Ledger())
	b09WantClean(t, o)
	if len(o.Ambiguous) != 1 {
		t.Fatalf("want the card ambiguous: %s", o)
	}
	if r, _ := serverRoute(t, b09Server, "KILLFEED"); r.Dropped != 0 || r.Delivered != 0 || r.Deferred != 1 || r.UnknownOutcomes != 3 {
		t.Fatalf("the ledger of the stopped feed: delivered=%d dropped=%d deferred=%d unknown=%d, want 0, 0, 1 and 3", r.Delivered, r.Dropped, r.Deferred, r.UnknownOutcomes)
	}

	w.mu.Lock()
	w.script = nil
	w.mu.Unlock()
	p2 := w.start(t, FeedModeRotating, 50)
	p2.acceptAll(2, 2)
	p2.stop()
	if got := w.visible(p.channel); len(got) != 2 || got[0] != b09ID(1) || got[1] != b09ID(2) {
		t.Fatalf("visible cards = %v, want ev-0001 once beside ev-0002", got)
	}
	// 3 attempts of the first process, then one request per card: the one for ev-0001 carries
	// its original nonce and creates nothing.
	if got := w.sendCount(); got != 5 {
		t.Fatalf("requests = %d, want 5", got)
	}
	w.mu.Lock()
	sameNonce, posts := w.sendNonces[3] == w.sendNonces[0], len(w.posts)
	w.mu.Unlock()
	if !sameNonce || posts != 2 {
		t.Fatalf("the replay must carry the card's one nonce and create no second message (same nonce %v, %d messages)", sameNonce, posts)
	}
	o = w.reconcile(p.channel, p.key, b09Ledger())
	b09WantClean(t, o)
	if len(o.Posted) != 2 || len(o.Ambiguous) != 0 {
		t.Fatalf("after the next start both cards are confirmed: %s", o)
	}
	// The card is now the feed's own: the journal knows its message, so a cycle removes it.
	if w.journal.open(p.key) != 2 {
		t.Fatalf("both cards must be recorded as shown, %d open rows", w.journal.open(p.key))
	}
}

// The known forced-stop loss path of rotating mode, closed (PH04). It was pinned as
// TestB09RotatingForcedStopLosesUnpostedCards: a rotating feed's unposted cards lived in memory
// only, so a forced termination (no flush) lost every card queued since the last cycle - 7 of 9
// here, with no record anywhere (hardening/evidence/PH04-before.txt). Each card now has a
// durable intent before its event is answered, so the next process finds the seven and its
// cycle posts them with its own two: 9 of 9, each once, rewards once.
func TestB09RotatingForcedStopRecoversUnpostedCards(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	p := w.start(t, FeedModeRotating, 50)
	p.acceptAll(1, 7)
	p.kill()
	atKill := b09Ledger()

	p2 := w.start(t, FeedModeRotating, 50)
	p2.acceptAll(8, 9)
	p2.stop()
	o := w.reconcile(p.channel, p.key, b09Ledger().since(atKill))
	t.Logf("B09|%s|%s", t.Name(), o)
	if o.Accepted != 9 || len(o.Posted) != 9 || len(o.Unexplained) != 0 {
		t.Fatalf("want 9 stored and 9 posted, none lost with the killed process: %s", o)
	}
	b09WantClean(t, o)
	if got := w.visible(p.channel); fmt.Sprint(got) != fmt.Sprint(b09IDs(1, 9)) {
		t.Fatalf("visible = %v, want the nine in their original order", got)
	}
	if r, _ := serverRoute(t, b09Server, "KILLFEED"); r.Replayed != 7 {
		t.Fatalf("replayed = %d, want 7", r.Replayed)
	}
}

// The same forced stop with the rotating journal switched off (SetRotatingJournal(false), the
// way back): the pre-PH04 behaviour, unchanged - 7 lost of 9, nothing duplicated.
func TestB09RotatingForcedStopWithTheJournalOffStillLoses(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	w.rotatingJournalOff = true
	p := w.start(t, FeedModeRotating, 50)
	p.acceptAll(1, 7)
	if h := p.feed.Health(); h.MemoryOnly != 7 || h.Journal != FeedJournalOff {
		t.Fatalf("with the journal off the waiting cards must show as memory-only: %+v", h)
	}
	p.kill()
	atKill := b09Ledger()
	p2 := w.start(t, FeedModeRotating, 50)
	p2.acceptAll(8, 9)
	p2.stop()
	o := w.reconcile(p.channel, p.key, b09Ledger().since(atKill))
	if o.Accepted != 9 || len(o.Posted) != 2 || len(o.Unexplained) != 7 {
		t.Fatalf("want 9 stored, 2 posted, 7 lost with the killed process: %s", o)
	}
	if o.DuplicatePosts != 0 || o.DuplicateRewards != 0 || o.ExtraDeaths != 0 || o.WrongChannel != 0 {
		t.Fatalf("a forced stop must not duplicate anything: %s", o)
	}
}

// Immediate mode with the journal failing keeps delivering from memory (and counts every failed
// journal write). What it then cannot post before a stop it cannot record either: those cards
// are counted as dropped by that process.
//
// The events' owed rows are still there (they could not be closed), so the next process rebuilds
// all five cards. It must post only the two that were never shown. This test used to end with
// "the next process sends nothing", which held only while that process was stopped before its
// first look at the owed rows; when the look won the race it posted all five, the three shown
// ones a second time (main's CI, 2026-12-25). A rebuilt card is now looked for in the channel
// before it is sent.
func TestB09ImmediateJournalFailureDeliversFromMemory(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	w.journal.setFailAll(true)
	p := w.start(t, FeedModeImmediate, 50)
	p.acceptAll(1, 3)
	b09Await(t, "the three cards to be posted from memory", func() bool { return len(w.visible(p.channel)) == 3 })
	w.mu.Lock()
	w.script = func(int, string, []string) b09Verdict { return b09Verdict{kind: b09Timeout} }
	w.mu.Unlock()
	p.acceptAll(4, 5)
	p.stop()
	r, _ := serverRoute(t, b09Server, "KILLFEED")
	if r.Delivered != 3 || r.Dropped != 2 || r.JournalFailures == 0 || r.Journaled != 0 {
		t.Fatalf("delivered=%d dropped=%d journal failures=%d journaled=%d, want 3, 2, some, 0", r.Delivered, r.Dropped, r.JournalFailures, r.Journaled)
	}
	o := w.reconcile(p.channel, p.key, b09Ledger())
	b09WantClean(t, o)
	if len(o.Posted) != 3 || o.Counted != 2 {
		t.Fatalf("want 3 posted and 2 counted as dropped: %s", o)
	}

	// The journal and Discord are back. The next process finds the five owed rows: the three
	// shown cards are found in the channel and not sent, the two dropped ones are posted.
	w.journal.setFailAll(false)
	w.mu.Lock()
	w.script = nil
	before := w.sends
	w.mu.Unlock()
	p2 := w.start(t, FeedModeImmediate, 50)
	b09Await(t, "the next process's look at the owed cards", func() bool { return p2.pq.CardRecovery().Looks >= 1 })
	b09Await(t, "the two cards that were never shown", func() bool { return len(w.visible(p2.channel)) >= 5 && p2.feed.Health().Pending == 0 })
	p2.stop()
	// The two cards that were never shown: in one message, or one each when the second was
	// rebuilt after the first had gone out.
	if got := w.sendCount() - before; got != 1 && got != 2 {
		t.Fatalf("the next process sent %d requests, want 1 or 2 (only the two cards that were never shown)", got)
	}
	if got := w.visible(p.channel); fmt.Sprint(got) != fmt.Sprint(b09IDs(1, 5)) {
		t.Fatalf("visible = %v, want each of the five cards once, in order", got)
	}
	after := w.reconcile(p.channel, p.key, b09Ledger())
	if after.DuplicatePosts != 0 {
		t.Fatalf("%d cards were posted twice: %s", after.DuplicatePosts, after)
	}
}

// The same gap on its own: every card was shown, none could be recorded, and the process ended.
// The next process rebuilds the cards from their owed rows and must show each card once.
//
//   - immediate, stopped or killed: the cards are still in the channel; nothing is sent.
//   - rotating, killed: the same.
//   - rotating, stopped: a rotating feed takes its cards down when it stops, so the next process
//     posts them again - once.
func TestPH04RebuiltCardAlreadyShownIsNotPostedAgain(t *testing.T) {
	for _, c := range []struct {
		name, mode string
		kill       bool
		sends      int
	}{
		{"immediate stopped", FeedModeImmediate, false, 0},
		{"immediate killed", FeedModeImmediate, true, 0},
		{"rotating killed", FeedModeRotating, true, 0},
		{"rotating stopped", FeedModeRotating, false, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			b09Setup(t)
			w := newB09World()
			w.journal.setFailAll(true)
			p := w.start(t, c.mode, 50)
			p.acceptAll(1, 3)
			if c.mode == FeedModeRotating {
				b09Await(t, "the three cards to be queued", func() bool { return p.feed.Health().Pending == 3 })
				p.feed.flush()
			}
			b09Await(t, "three cards shown from memory", func() bool { return len(w.visible(p.channel)) == 3 })
			if c.kill {
				p.kill()
			} else {
				p.stop()
			}

			w.journal.setFailAll(false)
			before := w.sendCount()
			p2 := w.start(t, c.mode, 50)
			b09Await(t, "the next process's look at the owed cards", func() bool { return p2.pq.CardRecovery().Looks >= 1 })
			if c.mode == FeedModeRotating {
				p2.feed.flush()
			}
			b09Await(t, "the rebuilt cards to be settled", func() bool { return p2.feed.Health().Pending == 0 })
			if got := w.sendCount() - before; got != c.sends {
				t.Fatalf("the next process sent %d requests, want %d", got, c.sends)
			}
			if got := w.visible(p.channel); fmt.Sprint(got) != fmt.Sprint(b09IDs(1, 3)) {
				t.Fatalf("visible = %v, want each card once", got)
			}
			p2.stop()
		})
	}
}

// Immediate mode, forced termination. What the next process, on the same journal, replays:
//   - a card already posted and marked: kept as the window, not sent again;
//   - a card journalled and in flight when the process died: replayed once, under its nonce;
//   - a card accepted while the feed was busy in that send: replayed too.
//
// The last point was the forced-stop gap, pinned as
// TestB09ImmediateForcedStopReplaysJournalledAndLosesTheRest: such a card was in memory only
// until the feed's goroutine got to it, and ev-0003 and ev-0004 were lost without a record
// (hardening/evidence/PH04-before.txt). Since PH04 the card's intent is written before its event
// is answered, whatever the feed is busy with.
func TestB09ImmediateForcedStopReplaysEveryAcceptedCard(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	p := w.start(t, FeedModeImmediate, 50)
	p.acceptAll(1, 1)
	b09Await(t, "ev-0001 to be posted", func() bool { return len(w.visible(p.channel)) == 1 })
	w.holdSend(2)
	p.acceptAll(2, 2)
	b09Recv(t, "the send of ev-0002 to begin", w.held)
	p.acceptAll(3, 4) // accepted and stored while the feed is inside that send
	p.kill()
	atKill := b09Ledger()

	p2 := w.start(t, FeedModeImmediate, 50)
	b09Await(t, "the replay of ev-0002 to ev-0004", func() bool { return len(w.visible(p.channel)) == 4 })
	p2.acceptAll(5, 5)
	p2.stop()
	o := w.reconcile(p.channel, p.key, b09Ledger().since(atKill))
	t.Logf("B09|%s|%s", t.Name(), o)
	if o.Accepted != 5 || fmt.Sprint(o.Posted) != fmt.Sprint(b09IDs(1, 5)) {
		t.Fatalf("want all five posted: %s (%v)", o, o.Posted)
	}
	b09WantClean(t, o)
	if got := w.visible(p.channel); fmt.Sprint(got) != fmt.Sprint(b09IDs(1, 5)) {
		t.Fatalf("visible = %v, want the five in their original order", got)
	}
	if r, _ := serverRoute(t, b09Server, "KILLFEED"); r.Replayed != 3 {
		t.Fatalf("replayed = %d, want 3", r.Replayed)
	}
}

// A 429 during the final flush. A Retry-After within the cap is waited and the card is posted
// once. One above the cap (10 s) is not waited: a rotating feed counts the card as dropped, an
// immediate feed leaves it in the journal and the next start posts it.
func TestB09RateLimitedFinalFlush(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		t.Run("retry-after within the cap", func(t *testing.T) {
			slept := b09Setup(t)
			w := newB09World()
			w.script = func(n int, _ string, _ []string) b09Verdict {
				if n == 1 {
					return b09Verdict{kind: b09RateLimited, retryAfter: "2"}
				}
				return b09Verdict{}
			}
			release := w.holdSend(1) // so the 429 is answered inside the final flush in both modes
			p := w.start(t, mode, 50)
			p.acceptAll(1, 1)
			if mode == FeedModeImmediate {
				b09Recv(t, "the send to begin", w.held)
			}
			stopped := make(chan struct{})
			go func() { p.stop(); close(stopped) }()
			if mode == FeedModeRotating {
				b09Recv(t, "the final flush's send to begin", w.held)
			} else {
				// The answer must come after the stop has begun. With the recorded (instant) sleep
				// of this rig a wait that the stop interrupts at the very moment it ends would
				// otherwise be recorded twice, which a real wait cannot be.
				b09Recv(t, "the stop to begin", p.feed.stopCh)
			}
			release()
			b09Recv(t, "the stop to finish", stopped)
			if len(*slept) != 1 || (*slept)[0] != 2*time.Second {
				t.Fatalf("waits = %v, want the one Retry-After of 2s", *slept)
			}
			o := w.reconcile(p.channel, p.key, b09Ledger())
			b09WantClean(t, o)
			if len(o.Posted) != 1 || w.sendCount() != 2 {
				t.Fatalf("want one card after two requests: %s, %d requests", o, w.sendCount())
			}
		})
		t.Run("retry-after above the cap", func(t *testing.T) {
			slept := b09Setup(t)
			w := newB09World()
			w.script = func(int, string, []string) b09Verdict { return b09Verdict{kind: b09RateLimited, retryAfter: "30"} }
			p := w.start(t, mode, 50)
			p.acceptAll(1, 1)
			p.stop()
			if len(*slept) != 0 {
				t.Fatalf("a Retry-After above the cap must not be waited, waits = %v", *slept)
			}
			o := w.reconcile(p.channel, p.key, b09Ledger())
			b09WantClean(t, o)
			// (A rotating feed used to count this card as dropped; since PH04 it is recorded
			// and waits for the next start, like an immediate feed's.)
			if len(o.Waiting) != 1 {
				t.Fatalf("%s: want the card waiting in the journal: %s", mode, o)
			}
			w.mu.Lock()
			w.script = nil
			w.mu.Unlock()
			p2 := w.start(t, mode, 50)
			if mode == FeedModeImmediate {
				b09Await(t, "the next start to post it", func() bool { return len(w.visible(p.channel)) == 1 })
			}
			p2.stop() // a rotating feed posts it with its cycle: here, the final one
			o = w.reconcile(p.channel, p.key, b09Ledger())
			b09WantClean(t, o)
			if len(o.Posted) != 1 {
				t.Fatalf("immediate: want the card posted by the next start: %s", o)
			}
		})
	})
}

// The final flush has a deadline of its own (production hardening PH03). This was pinned as
// TestB09FinalFlushHasNoDeadlineOfItsOwn: five cards that are each rate limited twice
// (Retry-After 9 s, under the cap) made the last flush ask for 90 s of waiting, far past the
// 20 s a shutdown has in all (hardening/evidence/PH03-before.txt). The same fixture now waits
// only for what fits before the stop deadline: a 9 s Retry-After does not fit in the feed's
// stop budget, so it is neither waited for nor cut short - no card is sent again early, none is
// sent late, and every one of the five is accounted for.
func TestB09FinalFlushIsBoundedByItsDeadline(t *testing.T) {
	slept := b09Setup(t)
	clock := ph03Clock(t)
	w := newB09World()
	var sentAt []time.Time
	w.script = func(n int, _ string, _ []string) b09Verdict {
		sentAt = append(sentAt, clock.now())
		if n%3 != 0 {
			return b09Verdict{kind: b09RateLimited, retryAfter: "9"}
		}
		return b09Verdict{}
	}
	p := w.start(t, FeedModeRotating, 50)
	p.acceptAll(1, 5)
	stopAt := clock.now()
	p.stop()
	var total time.Duration
	for _, d := range *slept {
		total += d
	}
	if total > FeedStopBudget {
		t.Fatalf("the final flush waited %v, more than its %v budget", total, FeedStopBudget)
	}
	for _, d := range *slept {
		if d != 9*time.Second {
			t.Fatalf("a Retry-After of 9s was waited as %v: it must be waited in full or not at all", d)
		}
	}
	for _, at := range sentAt {
		if !at.Before(stopAt.Add(FeedStopBudget)) {
			t.Fatalf("a request was sent %v after the stop began, past the %v deadline", at.Sub(stopAt), FeedStopBudget)
		}
	}
	o := w.reconcile(p.channel, p.key, b09Ledger())
	b09WantClean(t, o)
	if got := len(o.Posted) + len(o.Waiting) + o.Counted; got != 5 {
		t.Fatalf("5 cards, %d accounted for: %s", got, o)
	}
	t.Logf("B09|%s|the final flush waited %v for 5 cards (budget %v): %s", t.Name(), total, FeedStopBudget, o)
}

// A burst above the cap. Rotating: a cycle shows the newest 50 cards; the other 70 are hidden by
// policy and counted. Immediate: the backlog holds 500 cards; with Discord down the oldest 20 of
// 520 are dropped (journalled with the reason, and counted), the 500 wait in the journal across
// the stop, and the next start posts every one of them, keeping the newest 50 visible.
func TestB09BurstAboveTheCap(t *testing.T) {
	t.Run("rotating", func(t *testing.T) {
		b09Setup(t)
		w := newB09World()
		p := w.start(t, FeedModeRotating, 50)
		p.acceptAll(1, 120)
		p.stop()
		o := w.reconcile(p.channel, p.key, b09Ledger())
		b09WantClean(t, o)
		if len(o.Posted) != 50 || o.Hidden != 70 || fmt.Sprint(o.Posted) != fmt.Sprint(b09Titles(71, 120)) {
			t.Fatalf("want the newest 50 posted and 70 hidden: %s", o)
		}
	})
	t.Run("immediate", func(t *testing.T) {
		b09Setup(t)
		w := newB09World()
		w.script = func(int, string, []string) b09Verdict { return b09Verdict{kind: b09Timeout} }
		p := w.start(t, FeedModeImmediate, 50)
		p.acceptAll(1, 520)
		b09Await(t, "the backlog bound to drop the oldest 20", func() bool { return b09Ledger().Dropped == 20 })
		p.stop()
		o := w.reconcile(p.channel, p.key, b09Ledger())
		b09WantClean(t, o)
		if len(o.Waiting) != 500 || fmt.Sprint(o.FailedRow) != fmt.Sprint(b09Titles(1, 20)) {
			t.Fatalf("want 500 waiting in the journal and the oldest 20 dropped: %s", o)
		}

		w.mu.Lock()
		w.script = nil
		w.mu.Unlock()
		p2 := w.start(t, FeedModeImmediate, 50)
		b09Await(t, "the next start to post the 500", func() bool {
			return len(w.reconcile(p.channel, p.key, b09Ledger()).Posted) == 500
		})
		p2.stop()
		o = w.reconcile(p.channel, p.key, b09Ledger())
		b09WantClean(t, o)
		if len(o.Posted) != 500 || len(o.FailedRow) != 20 || len(o.Waiting) != 0 {
			t.Fatalf("after the restart: %s", o)
		}
		if got := w.visible(p.channel); len(got) != 50 || got[49] != b09ID(520) {
			t.Fatalf("%d cards visible after the replay, want the newest 50", len(got))
		}
	})
}

// No producer can hand a card to a feed silently once its final flush has begun. A card that
// arrives during the final flush or after it is journalled for the next start (counted as
// deferred), or - when it cannot be recorded - counted as dropped: one or the other, for every
// card, whatever the interleaving. (Before PH04 a rotating feed could only count them dropped.)
func TestB09NoCardIsAcceptedSilentlyAfterTheFinalFlush(t *testing.T) {
	t.Run("rotating: during and after the flush", func(t *testing.T) {
		b09Setup(t)
		w := newB09World()
		p := w.start(t, FeedModeRotating, 50)
		p.acceptAll(1, 4)
		release := w.holdSend(1)
		stopped := make(chan struct{})
		go func() { p.stop(); close(stopped) }()
		b09Recv(t, "the final flush's first send to begin", w.held)
		for _, title := range []string{"during-1", "during-2", "during-3"} {
			p.feed.Enqueue(&discordgo.MessageEmbed{Title: title})
		}
		release()
		b09Recv(t, "the stop to finish", stopped)
		for _, title := range []string{"after-1", "after-2"} {
			p.feed.Enqueue(&discordgo.MessageEmbed{Title: title})
		}
		r, _ := serverRoute(t, b09Server, "KILLFEED")
		if r.Queued != 9 || r.Delivered != 4 || r.Deferred != 5 || r.Dropped != 0 {
			t.Fatalf("queued=%d delivered=%d deferred=%d dropped=%d, want 9 = 4 + 5 kept for the next start", r.Queued, r.Delivered, r.Deferred, r.Dropped)
		}
		if got := w.journal.open(p.key); got != 9 {
			t.Fatalf("%d open journal rows, want 9 (4 shown, 5 waiting)", got)
		}
		if waiting, _ := p.feed.Backlog(); waiting != 0 {
			t.Fatalf("a stopped feed holds %d cards", waiting)
		}
	})
	t.Run("rotating: many producers across the stop", func(t *testing.T) {
		b09Setup(t)
		w := newB09World()
		p := w.start(t, FeedModeRotating, 50)
		const producers, each = 8, 200
		var wg sync.WaitGroup
		half := make(chan struct{}, producers)
		for g := 0; g < producers; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				for i := 0; i < each; i++ {
					if i == each/2 {
						half <- struct{}{}
					}
					p.feed.Enqueue(&discordgo.MessageEmbed{Title: fmt.Sprintf("p%d-%d", g, i)})
				}
			}(g)
		}
		b09Recv(t, "a producer to be half way", half)
		p.stop()
		wg.Wait()
		r, _ := serverRoute(t, b09Server, "KILLFEED")
		if r.Queued != producers*each || r.Delivered+r.Hidden+r.Dropped+r.Deferred != r.Queued {
			t.Fatalf("queued=%d but delivered=%d + hidden=%d + dropped=%d + deferred=%d: a card is unaccounted for", r.Queued, r.Delivered, r.Hidden, r.Dropped, r.Deferred)
		}
		if waiting, _ := p.feed.Backlog(); waiting != 0 {
			t.Fatalf("a stopped feed holds %d cards", waiting)
		}
	})
	t.Run("immediate: during and after the flush", func(t *testing.T) {
		b09Setup(t)
		w := newB09World()
		p := w.start(t, FeedModeImmediate, 50)
		release := w.holdSend(1)
		p.acceptAll(1, 1)
		b09Recv(t, "the send of ev-0001 to begin", w.held)
		p.cancelWorker()
		p.pq.Close()
		<-p.queueDone
		p.stopFeeds()
		p.feed.Enqueue(&discordgo.MessageEmbed{Title: "during-1"})
		p.feed.Enqueue(&discordgo.MessageEmbed{Title: "during-2"})
		release()
		<-p.feedDone
		p.feed.Enqueue(&discordgo.MessageEmbed{Title: "after-1"})

		// The cards that arrived while the last pass was running were posted by it; the one
		// after the stop is in the journal, waiting.
		if got := w.visible(p.channel); fmt.Sprint(got) != fmt.Sprint([]string{b09ID(1), "during-1", "during-2"}) {
			t.Fatalf("visible = %v", got)
		}
		r, _ := serverRoute(t, b09Server, "KILLFEED")
		if r.Queued != 4 || r.Delivered != 3 || r.Dropped != 0 || r.Journaled != 4 {
			t.Fatalf("queued=%d delivered=%d dropped=%d journaled=%d, want 4, 3, 0, 4", r.Queued, r.Delivered, r.Dropped, r.Journaled)
		}
		p2 := w.start(t, FeedModeImmediate, 50)
		b09Await(t, "the next start to post the late card", func() bool { return len(w.visible(p.channel)) == 4 })
		p2.stop()
		// Three requests in all: ev-0001, the two "during" cards together, the late card.
		if got := w.visible(p.channel); got[3] != "after-1" || w.sendCount() != 3 {
			t.Fatalf("visible = %v after %d requests, want the late card posted once", got, w.sendCount())
		}
	})
}

// b09Faults is a mixed fault script: every 5th request times out, every 7th is accepted with
// the reply lost, the 3rd is rate limited, the 20th is forbidden.
func b09Faults(n int, _ string, _ []string) b09Verdict {
	switch {
	case n == 3:
		return b09Verdict{kind: b09RateLimited, retryAfter: "1"}
	case n == 20:
		return b09Verdict{kind: b09Forbidden}
	case n%7 == 0:
		return b09Verdict{kind: b09LostReply}
	case n%5 == 0:
		return b09Verdict{kind: b09Timeout}
	}
	return b09Verdict{}
}

// The reconciliation, run by run. Every accepted event ends in exactly one state; nothing is
// unexplained, no reward runs twice, no victim death is written twice, no card is in another
// channel. The run lines (B09|...) are the table of evidence/B09-bot.md.
func TestB09ReconciliationRuns(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		t.Run("normal", func(t *testing.T) {
			b09Setup(t)
			w := newB09World()
			p := w.start(t, mode, 50)
			p.acceptAll(1, 30)
			p.stop()
			o := w.reconcile(p.channel, p.key, b09Ledger())
			b09WantClean(t, o)
			if len(o.Posted) != 30 {
				t.Fatalf("want all 30 posted: %s", o)
			}
		})
		t.Run("burst", func(t *testing.T) {
			b09Setup(t)
			w := newB09World()
			p := w.start(t, mode, 50)
			p.acceptAll(1, 300)
			p.stop()
			o := w.reconcile(p.channel, p.key, b09Ledger())
			b09WantClean(t, o)
			if mode == FeedModeRotating && (len(o.Posted) != 50 || o.Hidden != 250) {
				t.Fatalf("rotating: want 50 posted, 250 hidden: %s", o)
			}
			if mode == FeedModeImmediate && len(o.Posted) != 300 {
				t.Fatalf("immediate: want all 300 posted: %s", o)
			}
		})
		t.Run("errors", func(t *testing.T) {
			b09Setup(t)
			w := newB09World()
			w.script = b09Faults
			p := w.start(t, mode, 50)
			p.acceptAll(1, 40)
			p.stop()
			o := w.reconcile(p.channel, p.key, b09Ledger())
			b09WantClean(t, o)
			if got := len(o.Posted) + len(o.Waiting) + len(o.Ambiguous) + o.Counted + o.Hidden + len(o.FailedRow); got != 40 {
				t.Fatalf("the states add up to %d, want 40: %s", got, o)
			}
		})
		t.Run("restart", func(t *testing.T) {
			b09Setup(t)
			w := newB09World()
			w.script = func(int, string, []string) b09Verdict { return b09Verdict{kind: b09Timeout} }
			p := w.start(t, mode, 50)
			p.acceptAll(1, 10)
			p.stop() // Discord is down through the stop
			w.mu.Lock()
			w.script = nil
			w.mu.Unlock()
			p2 := w.start(t, mode, 50)
			p2.acceptAll(11, 15)
			if mode == FeedModeImmediate {
				b09Await(t, "the replay and the new cards", func() bool { return len(w.visible(p.channel)) == 15 })
			}
			p2.stop()
			o := w.reconcile(p.channel, p.key, b09Ledger())
			b09WantClean(t, o)
			// (A rotating feed used to post 5 and count the 10 of the failed final flush as
			// dropped; since PH04 they are recorded and the next start's cycle posts them.)
			if len(o.Posted) != 15 {
				t.Fatalf("%s: want all 15 posted after the restart: %s", mode, o)
			}
		})
		t.Run("two processes overlap", func(t *testing.T) {
			b09Setup(t)
			w := newB09World()
			a, b := w.start(t, mode, 50), w.start(t, mode, 50)
			var wg sync.WaitGroup
			for _, p := range []*b09Proc{a, b} {
				wg.Add(1)
				go func(p *b09Proc) {
					defer wg.Done()
					for n := 1; n <= 40; n++ {
						if err := p.accept(b09ID(n)); err != nil {
							t.Errorf("%s: %v", b09ID(n), err)
						}
					}
				}(p)
			}
			wg.Wait()
			a.stop()
			b.stop()
			o := w.reconcile(a.channel, a.key, b09Ledger())
			b09WantClean(t, o)
			w.store.mu.Lock()
			duplicates := w.store.duplicates
			w.store.mu.Unlock()
			if o.Accepted != 40 || len(o.Posted) != 40 || duplicates != 40 {
				t.Fatalf("want 40 stored once (40 duplicate inserts refused) and 40 posted: %s, duplicates %d", o, duplicates)
			}
		})
	})
}

// Immediate mode: cards that waited in the journal for longer than the replay window (an hour)
// are not posted by the next start as if they were live. Each is closed in the journal and
// counted - the "stored and expired" state.
//
// Phase 2.2: how a card is closed follows what its row records. The cards wait here because
// requests for them were not answered, and how many of the three were in a request when the
// feed stopped depends on timing. A card with a recorded attempt may be in the channel for all
// the next start can know: it is closed as OUTCOME_UNKNOWN. A card that was never in a request
// is closed as STALE_AFTER_RESTART, as before. (Until Phase 2.2 all three were asserted to be
// STALE_AFTER_RESTART, which called an unanswered send "never shown".)
func TestB09RestartAfterTheReplayWindowExpiresWaitingCards(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	w.script = func(int, string, []string) b09Verdict { return b09Verdict{kind: b09Timeout} }
	p := w.start(t, FeedModeImmediate, 50)
	p.acceptAll(1, 3)
	p.stop()
	if o := w.reconcile(p.channel, p.key, b09Ledger()); len(o.Waiting) != 3 {
		t.Fatalf("want 3 waiting at the stop: %s", o)
	}
	w.mu.Lock()
	w.script = nil
	before := w.sends
	w.mu.Unlock()
	want := map[string]string{}
	attempted := 0
	w.journal.mu.Lock()
	for _, r := range w.journal.rows[p.key] {
		want[r.card.Nonce] = dropStaleAfterRestart
		if r.card.AttemptNonce != "" {
			want[r.card.Nonce] = dropOutcomeUnknown
			attempted++
		}
	}
	w.journal.mu.Unlock()
	if attempted == 0 {
		t.Fatal("no card was in a request when the feed stopped: the run does not show what it is for")
	}
	oldWindow := feedReplayWindow
	feedReplayWindow = -time.Second // the stop lasted longer than the window
	t.Cleanup(func() { feedReplayWindow = oldWindow })
	p2 := w.start(t, FeedModeImmediate, 50)
	p2.stop()
	o := w.reconcile(p.channel, p.key, b09Ledger())
	b09WantClean(t, o)
	if len(o.Expired) != 3-attempted || len(o.FailedRow) != attempted || w.sendCount() != before {
		t.Fatalf("want %d expired, %d closed with an unknown outcome and nothing sent: %s, %d requests", 3-attempted, attempted, o, w.sendCount()-before)
	}
	w.journal.mu.Lock()
	for _, r := range w.journal.rows[p.key] {
		if !r.dropped || r.reason != want[r.card.Nonce] {
			w.journal.mu.Unlock()
			t.Fatalf("a row was closed as %q (closed=%v), want %s", r.reason, r.dropped, want[r.card.Nonce])
		}
	}
	w.journal.mu.Unlock()
	if got := b09Ledger().Dropped; got != 3 {
		t.Fatalf("dropped = %d, want the 3 expired cards counted", got)
	}
}
