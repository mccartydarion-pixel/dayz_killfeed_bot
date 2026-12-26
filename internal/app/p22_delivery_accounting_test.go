package app

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
)

// Phase 2.2: the added status fields are optional. A feed with nothing held and nothing confirmed
// answers exactly as before - none of the new keys appear, so an older page reads what it read.
func TestP22AddedStatusFieldsAreAbsentUntilThereIsSomethingToSay(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	extra := deliveryExtra(now, discord.RouteDelivery{Route: "KILLFEED", Queued: 2, Since: now}, true,
		&discord.FeedHealth{Mode: discord.FeedModeImmediate, Pending: 2, Journal: discord.FeedJournalOK, ObservedAt: now}, true, "")
	raw, err := json.Marshal(extra)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"heldSince", "heldClosesAt", "recoveryAction", "terminalUnknown", "accounting"} {
		if strings.Contains(string(raw), `"`+key+`"`) {
			t.Fatalf("%s is present with nothing to report: %s", key, raw)
		}
	}
	if batchesDTO(nil) != nil {
		t.Fatal("batches reported for a server this process read none of")
	}
}

// Held cards say since when, until when and what settles them; closed ones are counted as closed.
func TestP22HeldCardsCarryAgeEndAndRecoveryAction(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	held := now.Add(-10 * time.Minute)
	cases := map[string]string{
		"HISTORY_DENIED":      recoveryGrantHistory,
		"WEBHOOKS_UNVERIFIED": recoveryGrantWebhooks,
		"HISTORY_UNREADABLE":  recoveryWait,
		"OWN_ID_UNKNOWN":      recoveryWait,
		"HISTORY_INCOMPLETE":  recoveryCheckChannel,
		"LEGACY_UNPROVEN":     recoveryCheckChannel,
		"LEGACY_MESSAGE_GONE": recoveryCheckChannel,
		"NO_HISTORY_READER":   recoveryCheckChannel,
	}
	for reason, action := range cases {
		extra := deliveryExtra(now, discord.RouteDelivery{Route: "KILLFEED", Delivered: 4, ConfirmedInBatch: 4, TerminalUnknown: 2, Dropped: 2, Expired: 2, Since: now}, true,
			&discord.FeedHealth{Mode: discord.FeedModeImmediate, Unresolved: 3, HeldReason: reason, HeldSince: held, HeldClosesAt: held.Add(time.Hour), ObservedAt: now}, true, "")
		if extra.RecoveryAction == nil || *extra.RecoveryAction != action {
			t.Fatalf("%s: recovery action %v, want %s", reason, extra.RecoveryAction, action)
		}
		if extra.HeldSince == nil || extra.HeldClosesAt == nil || extra.Unresolved == nil || *extra.Unresolved != 3 {
			t.Fatalf("%s: held cards without age or end: %+v", reason, extra)
		}
		if extra.TerminalUnknown == nil || *extra.TerminalUnknown != 2 {
			t.Fatalf("%s: terminal unknown %v, want 2", reason, extra.TerminalUnknown)
		}
		if extra.Holdup == nil || *extra.Holdup != holdupUnknownOutcome {
			t.Fatalf("%s: holdup %v, want %s", reason, extra.Holdup, holdupUnknownOutcome)
		}
	}
}

// The accounting block adds up or says that it does not: cards confirmed by a path that does not
// classify are shown as unclassified, never folded into a class.
func TestP22AccountingAddsUpOrSaysSo(t *testing.T) {
	r := discord.RouteDelivery{Route: "DEATH_FEED", Delivered: 10, ConfirmedInBatch: 5, ConfirmedAfterReport: 1, ConfirmedReplayed: 1, ConfirmedRecovered: 1,
		ConfirmedUnattributed: 2, QueuedPve: 4, ConfirmedPve: 3}
	a := cardAccounting(r)
	if a == nil || a.InBatch != 5 || a.AfterBatchReport != 1 || a.CarriedIn != 2 || a.Replayed != 1 || a.Recovered != 1 || a.Unattributed != 2 || !a.Balanced || a.Unclassified != nil {
		t.Fatalf("accounting %+v", a)
	}
	if a.UnattributedReason == nil || *a.UnattributedReason != "NO_READ_CLOCK" || a.QueuedPve == nil || *a.QueuedPve != 4 || *a.ConfirmedPve != 3 {
		t.Fatalf("accounting %+v", a)
	}
	if a.InBatch+a.AfterBatchReport+a.CarriedIn+a.Unattributed != r.Delivered {
		t.Fatal("the classes do not add up to the confirmed cards")
	}
	r.Delivered = 12 // two cards confirmed by a direct send
	a = cardAccounting(r)
	if a.Balanced || a.Unclassified == nil || *a.Unclassified != 2 {
		t.Fatalf("accounting %+v, want 2 unclassified and not balanced", a)
	}
	if cardAccounting(discord.RouteDelivery{Route: "KILLFEED", Queued: 3}) != nil {
		t.Fatal("an accounting block for a feed that confirmed nothing")
	}
	read := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	b := batchesDTO(&killfeed.BatchTotals{Since: read, FullyDelivered: 2, TimedOut: 1, CardsIntended: 9, CardsConfirmed: 7, CardsTimedOut: 2, Open: 1, OpenWaiting: 3, OldestOpenReadAt: read})
	if b == nil || b.OldestOpenAt == nil || b.Open != 1 || b.OpenWaiting != 3 || b.CardsIntended != b.CardsConfirmed+b.CardsExcepted+b.CardsTimedOut {
		t.Fatalf("batches %+v", b)
	}
	if none := batchesDTO(&killfeed.BatchTotals{Since: read}); none.OldestOpenAt != nil {
		t.Fatal("an oldest open batch with none open")
	}
}
