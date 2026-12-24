package killfeed

import (
	"testing"
	"time"
)

func derivedDeath(playerID, timeOfDay string, day time.Time) *Event {
	return &Event{Type: EventPlayerDeath, TimeOfDay: timeOfDay, Timestamp: day, TimestampDerived: true,
		Player: &PlayerRef{ID: playerID, Name: playerID}}
}

// TestFingerprintKnownLimitSameClockSecondOnDifferentDays pins a KNOWN LIMIT of the durable
// event key; it is not a statement that the behaviour is right.
//
// ADM lines carry only a clock time. The date the engine derives for them is deliberately left
// out of the fingerprint (TestFingerprintUnchangedByDerivedTimestamp: adding it would change
// every stored key and re-post history). The durable unique key is (guild, fingerprint) with no
// server, file or offset in it. So a second, legitimate death of the same player at the same
// clock second on another day - or on another server of the same guild - has the same key as
// the first, is answered as a duplicate and is never stored or shown.
//
// Fixing this needs a new key version written beside the old one (source file + offset +
// server), never a replacement in place. That is a data migration and a decision for the owner;
// see the hand-back notes. This test must be changed deliberately, together with that migration.
func TestFingerprintKnownLimitSameClockSecondOnDifferentDays(t *testing.T) {
	monday := time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC)
	tuesday := monday.AddDate(0, 0, 1)

	first := derivedDeath("player-1", "16:40:12", monday)
	nextDay := derivedDeath("player-1", "16:40:12", tuesday)
	if fingerprint(first) != fingerprint(nextDay) {
		t.Fatal("the key now separates days: update this test together with the key migration and its compatibility plan")
	}
	// Source position does not take part either, so it cannot tell them apart today.
	nextDay.SourceFile, nextDay.SourceOffset = "DayZServer_PS4_x64_2026-09-22_08-00-00.ADM", 4096
	if fingerprint(first) != fingerprint(nextDay) {
		t.Fatal("source position now takes part in the key: update this test with the migration")
	}

	// What does keep events apart today, and must keep doing so.
	if fingerprint(first) == fingerprint(derivedDeath("player-2", "16:40:12", monday)) {
		t.Fatal("two players dying in the same second must be two events")
	}
	if fingerprint(first) == fingerprint(derivedDeath("player-1", "16:40:13", monday)) {
		t.Fatal("the same player a second later must be a new event")
	}
	// A genuine replay (the same line read again, even after the date rolled over) still matches.
	if fingerprint(first) != fingerprint(derivedDeath("player-1", "16:40:12", monday)) {
		t.Fatal("a replayed line must keep its key")
	}
	// A line that states its own full date is already kept apart by day.
	a, b := derivedDeath("player-1", "16:40:12", monday), derivedDeath("player-1", "16:40:12", tuesday)
	a.TimestampDerived, b.TimestampDerived = false, false
	if fingerprint(a) == fingerprint(b) {
		t.Fatal("events with a stated date on different days must differ")
	}
}
