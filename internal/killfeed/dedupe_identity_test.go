package killfeed

import (
	"testing"
	"time"
)

func derivedDeath(playerID, timeOfDay string, day time.Time) *Event {
	return &Event{Type: EventPlayerDeath, TimeOfDay: timeOfDay, Timestamp: day, TimestampDerived: true,
		Player: &PlayerRef{ID: playerID, Name: playerID}}
}

// TestFingerprintIsFrozenAndIdentityKeySeparatesServersAndBoots replaces the pin of the known
// limit "same clock second on different days" (F9, migration 0147).
//
// ADM lines carry only a clock time. The fingerprint (key version 1) is what the line says; the
// derived date is deliberately left out of it (TestFingerprintUnchangedByDerivedTimestamp) and
// neither server nor source take part. That stays exactly so: every stored row carries it, and
// both this binary and earlier ones recognise a stored event by it. What tells a second,
// legitimate death of the same player at the same clock second apart - in another boot of the
// game server, or on another server of the guild - is key version 2, eventIdentityKey, stored
// beside the fingerprint: the fingerprint, the game server and the ADM boot file.
func TestFingerprintIsFrozenAndIdentityKeySeparatesServersAndBoots(t *testing.T) {
	monday := time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC)
	tuesday := monday.AddDate(0, 0, 1)
	const mondayBoot, tuesdayBoot = "dayzps/config/DayZServer_PS4_x64_2026-09-21_08-00-00.ADM", "dayzps/config/DayZServer_PS4_x64_2026-09-22_08-00-00.ADM"

	first := derivedDeath("player-1", "16:40:12", monday)
	nextDay := derivedDeath("player-1", "16:40:12", tuesday)
	if fingerprint(first) != fingerprint(nextDay) {
		t.Fatal("the fingerprint (key version 1) changed with the derived day: stored rows would no longer be recognised")
	}
	first.SourceFile, first.SourceOffset = mondayBoot, 512
	nextDay.SourceFile, nextDay.SourceOffset = tuesdayBoot, 4096
	if fingerprint(first) != fingerprint(nextDay) {
		t.Fatal("the source now takes part in the fingerprint (key version 1): stored rows would no longer be recognised")
	}

	// Key version 2: another boot of the same server, and another server, are other events.
	if eventIdentityKey(first, 7) == eventIdentityKey(nextDay, 7) {
		t.Fatal("the same details in another ADM boot must have another identity")
	}
	if eventIdentityKey(first, 7) == eventIdentityKey(first, 8) {
		t.Fatal("the same details on another game server must have another identity")
	}
	// The same line read again has the same identity whatever was derived while reading it: the
	// byte offset, the derived date (a process that resumes mid-file after a midnight counts the
	// days differently), a derived time at all, and the mount the file was listed under.
	again := derivedDeath("player-1", "16:40:12", tuesday)
	again.SourceFile, again.SourceOffset = "/games/ni1_1/ftproot/"+mondayBoot, 9999
	if eventIdentityKey(first, 7) != eventIdentityKey(again, 7) {
		t.Fatal("offset, derived date or mount now take part in the identity: a replayed line would be a new event")
	}
	again.Timestamp, again.TimestampDerived = time.Time{}, false
	if eventIdentityKey(first, 7) != eventIdentityKey(again, 7) {
		t.Fatal("a line read without a derived time must keep its identity")
	}
	if len(eventIdentityKey(first, 7)) != 64 {
		t.Fatalf("identity key %q, want 64 hex characters (SHA-256)", eventIdentityKey(first, 7))
	}
	// No server or no source file: no version-2 identity; the fingerprint alone decides, as before.
	if eventIdentityKey(first, 0) != "" || eventIdentityKey(derivedDeath("player-1", "16:40:12", monday), 7) != "" {
		t.Fatal("an event without a server or a source file must have no identity key")
	}
	// KNOWN LIMIT that remains: one ADM file is one boot. The same details at the same clock
	// second on two days INSIDE one file (a game server up for more than 24 hours without a
	// restart) keep one identity - the second is still answered as a duplicate, never doubled.
	sameFileNextDay := derivedDeath("player-1", "16:40:12", tuesday)
	sameFileNextDay.SourceFile, sameFileNextDay.SourceOffset = mondayBoot, 900000
	if eventIdentityKey(first, 7) != eventIdentityKey(sameFileNextDay, 7) {
		t.Fatal("days inside one ADM file are now told apart: prove first that a resumed process derives the same day")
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

// The in-memory window follows the stored identity for the events that are stored: the same
// details from another boot file are another event, the same line again is not, and an event
// without a source file matches every event with its fingerprint (the rule before boots).
func TestMemoryDedupeTellsBootsApart(t *testing.T) {
	day := time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC)
	at := func(file string) *Event {
		ev := derivedDeath("player-1", "16:40:12", day)
		ev.SourceFile = file
		return ev
	}
	const bootA, bootB = "dayzps/config/DayZServer_PS4_x64_2026-09-21_08-00-00.ADM", "dayzps/config/DayZServer_PS4_x64_2026-09-22_08-00-00.ADM"

	d := NewDeduplicator(time.Minute, 64)
	if d.IsDuplicate(at(bootA)) {
		t.Fatal("first sight of an event")
	}
	if !d.IsDuplicate(at(bootA)) || !d.Contains(at("/games/x/noftp/"+bootA)) {
		t.Fatal("the same line of the same boot (under either mount) must be a duplicate")
	}
	if d.Contains(at(bootB)) {
		t.Fatal("the same details in another boot must not be a duplicate")
	}
	d.Remember(at(bootB))
	if !d.Contains(at(bootB)) {
		t.Fatal("the second boot's event was remembered")
	}
	if !d.Contains(at("")) {
		t.Fatal("an event without a source must match an event with the same fingerprint")
	}

	d = NewDeduplicator(time.Minute, 64)
	d.Remember(at(""))
	if !d.Contains(at("")) || !d.Contains(at(bootA)) {
		t.Fatal("an event remembered without a source must match the same fingerprint with or without one")
	}

	// Events that are not stored keep one key: the fingerprint, whatever the file.
	d = NewDeduplicator(time.Minute, 64)
	connect := func(file string) *Event {
		return &Event{Type: EventPlayerConnect, TimeOfDay: "16:40:12", Player: &PlayerRef{ID: "player-1", Name: "player-1"}, SourceFile: file}
	}
	d.Remember(connect(bootA))
	if !d.Contains(connect(bootB)) {
		t.Fatal("the in-memory key of an event that is not stored changed")
	}
}
