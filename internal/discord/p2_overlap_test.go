package discord

import (
	"fmt"
	"sort"
	"testing"
)

// Two processes overlap (a deploy) and both hold the same waiting card. Each puts it at the head
// of a group with a card only it holds, and both groups go out under that first card's nonce.
// Discord creates the first group's message and answers the second request with that same
// message. The second process took the answer for "the first N waiting cards are in it" and
// recorded its own second card as posted in a message that does not carry it: the card was never
// shown and nothing was left to show it (TestB09ReconciliationRuns' overlap run, 4 in 450 on
// 7724412, none on 9a66f4b).
//
// A message returned for a nonce is now compared with the cards that were sent: only the cards
// it carries are recorded under it, and the others stay queued and go out under their own nonce.
func TestP2OverlappingGroupsUnderOneNonceLoseNoCard(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	// Card 1 alone is never answered, so it is still waiting when the second process starts.
	w.script = func(_ int, _ string, titles []string) b09Verdict {
		if len(titles) == 1 && titles[0] == b09ID(1) {
			return b09Verdict{kind: b09Timeout}
		}
		return b09Verdict{}
	}
	gate := make(chan struct{})
	w.mu.Lock()
	w.holdIf = func(titles []string) bool { return len(titles) > 1 }
	w.sendGate, w.sendHeld = gate, make(chan struct{}, 8)
	w.mu.Unlock()

	a := w.start(t, FeedModeImmediate, 50)
	if err := a.accept(b09ID(1)); err != nil {
		t.Fatal(err)
	}
	b09Await(t, "the first process to have tried card 1", func() bool { return w.sendCount() >= 1 })
	b := w.start(t, FeedModeImmediate, 50)
	b09Await(t, "the second process to hold card 1 from the journal", func() bool { return b.feed.Health().Pending == 1 })
	if err := a.accept(b09ID(2)); err != nil {
		t.Fatal(err)
	}
	if err := b.accept(b09ID(3)); err != nil {
		t.Fatal(err)
	}
	// Both groups are on their way: [1 2] and [1 3], each under card 1's nonce.
	b09Recv(t, "the first group to be sent", w.sendHeld)
	b09Recv(t, "the second group to be sent", w.sendHeld)
	w.mu.Lock()
	w.holdIf = nil
	w.mu.Unlock()
	close(gate)

	b09Await(t, "every card to be shown and both queues to empty", func() bool {
		return len(w.visible(a.channel)) >= 3 && a.feed.Health().Pending == 0 && b.feed.Health().Pending == 0
	})
	a.stop()
	b.stop()
	got := w.visible(a.channel)
	sort.Strings(got)
	if fmt.Sprint(got) != fmt.Sprint(b09IDs(1, 3)) {
		t.Fatalf("visible = %v, want cards 1-3 once each", got)
	}
	o := w.reconcile(a.channel, a.key, b09Ledger())
	t.Logf("P2|%s|%s", t.Name(), o)
	b09WantClean(t, o)
	if len(o.Posted) != 3 {
		t.Fatalf("want all 3 recorded as posted: %s", o)
	}
}
