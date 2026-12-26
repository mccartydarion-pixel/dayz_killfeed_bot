package discord

import (
	"fmt"
	"sort"
	"testing"
)

// Two processes overlap (a deploy) and both hold the same waiting card. On 7724412 each put it at
// the head of a group with a card only it held, both groups went out under that first card's
// nonce, Discord answered the second request with the first group's message, and the second
// process recorded its own second card as posted in a message that does not carry it: the card
// was never shown and nothing was left to show it (TestB09ReconciliationRuns' overlap run, 4 in
// 450 on 7724412, none on 9a66f4b).
//
// Phase 2 compared the answer with the cards sent, by their text. Phase 2.1 keeps the
// protection by making the second request impossible: a card that has been sent is pinned to
// the attempt it was sent in, the attempt is recorded in the journal both processes share, and
// a card is sent again only as that same attempt. So the shared card goes out alone from both
// processes - one message - and each process's own card follows in a message of its own. (The
// test before this one held "[1 2]" and "[1 3]" in flight together; neither is ever formed now.)
func TestP2OverlappingGroupsUnderOneNonceLoseNoCard(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	// Card 1's first send is never answered, so it is still waiting when the second process starts.
	w.script = func(n int, _ string, _ []string) b09Verdict {
		if n <= 3 { // one pass: three attempts
			return b09Verdict{kind: b09Timeout}
		}
		return b09Verdict{}
	}
	a := w.start(t, FeedModeImmediate, 50)
	if err := a.accept(b09ID(1)); err != nil {
		t.Fatal(err)
	}
	b09Await(t, "the first process to have tried card 1", func() bool { return w.sendCount() >= 3 })
	b := w.start(t, FeedModeImmediate, 50)
	b09Await(t, "the second process to hold card 1 from the journal", func() bool { return b.feed.Health().Pending >= 1 || len(w.visible(a.channel)) >= 1 })
	if err := a.accept(b09ID(2)); err != nil {
		t.Fatal(err)
	}
	if err := b.accept(b09ID(3)); err != nil {
		t.Fatal(err)
	}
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
	// No request under card 1's nonce ever carried another card.
	w.mu.Lock()
	first := w.sendNonces[0]
	for _, p := range w.posts {
		if p.nonce == first && len(p.titles) != 1 {
			w.mu.Unlock()
			t.Fatalf("a message under card 1's nonce holds %v", p.titles)
		}
	}
	w.mu.Unlock()
	o := w.reconcile(a.channel, a.key, b09Ledger())
	t.Logf("P2|%s|%s", t.Name(), o)
	b09WantClean(t, o)
	if len(o.Posted) != 3 {
		t.Fatalf("want all 3 recorded as posted: %s", o)
	}
}
