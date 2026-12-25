package app

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
)

// Phase 2: a card whose send was not answered and cannot be checked is held, then steps aside.
// The server status says so - how many, why, and since when - and stays exactly as it was for a
// feed that holds nothing.
func TestP2ServerStatusShowsHeldAndUnresolvedCards(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	aside := now.Add(-10 * time.Minute)
	record := discord.RouteDelivery{Route: "KILLFEED", Delivered: 3, LastSuccessAt: now.Add(-time.Minute)}

	quiet := &discord.FeedHealth{Mode: discord.FeedModeImmediate, Journal: discord.FeedJournalOK, ObservedAt: now}
	raw, err := json.Marshal(deliveryExtra(now, record, true, quiet, true, discord.DestinationOK))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"held", "heldReason", "unresolved", "oldestUnresolvedAt"} {
		if strings.Contains(string(raw), `"`+key+`"`) {
			t.Fatalf("a feed that holds nothing must answer as before; %q is present: %s", key, raw)
		}
	}

	held := &discord.FeedHealth{Mode: discord.FeedModeImmediate, Journal: discord.FeedJournalOK, ObservedAt: now,
		Pending: 2, Uncertain: 1, Held: 1, HeldReason: "HISTORY_DENIED"}
	out := deliveryExtra(now, record, true, held, true, discord.DestinationOK)
	if out.Held == nil || *out.Held != 1 || out.HeldReason == nil || *out.HeldReason != "HISTORY_DENIED" || out.Unresolved != nil {
		t.Fatalf("held card: %+v", out)
	}

	stepped := &discord.FeedHealth{Mode: discord.FeedModeImmediate, Journal: discord.FeedJournalOK, ObservedAt: now,
		Unresolved: 2, OldestUnresolvedAt: aside, HeldReason: "HISTORY_DENIED"}
	out = deliveryExtra(now, record, true, stepped, true, discord.DestinationOK)
	if out.Unresolved == nil || *out.Unresolved != 2 || out.OldestUnresolvedAt == nil || out.HeldReason == nil || out.Held != nil {
		t.Fatalf("cards that stepped aside: %+v", out)
	}
	// Nothing is waiting in the queue, the last card was accepted - and two cards are still
	// unaccounted for. That is not "all delivered".
	if got := deliveryHoldup(holdupInputs{InputArriving: true, Feed: stepped, Destination: discord.DestinationOK, Record: record, HasRecord: true, Now: now}); got != holdupUnknownOutcome {
		t.Fatalf("holdup = %q with two unresolved cards, want %q", got, holdupUnknownOutcome)
	}
}
