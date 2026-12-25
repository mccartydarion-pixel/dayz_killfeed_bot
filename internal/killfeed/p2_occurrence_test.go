package killfeed

import (
	"reflect"
	"strings"
	"testing"
)

// Production hardening phase 2, section 4: the cases of occurrence identity that the epoch
// tracker decides by itself, on fixture lines. What the database then does with a known or an
// unknown epoch is TestPH06* (integration).

// p2OccLines lays lines out as a file and returns each line's end offset.
func p2OccLines(lines ...string) (ends []int64) {
	var at int64
	for _, l := range lines {
		at += int64(len(l)) + 1
		ends = append(ends, at)
	}
	return ends
}

const (
	p2Death     = `12:00:30 | Player "Fixture One" (id=fixture-1 pos=<1.0, 2.0, 3.0>) died. Stats> Water: 1 Energy: 1 Bleed sources: 0`
	p2BootOld   = "dayzps/config/DayZServer_PS4_x64_2026-12-20_10-00-00.ADM"
	p2BootNew   = "dayzps/config/DayZServer_PS4_x64_2026-12-21_16-00-00.ADM"
	p2Unstamped = "dayzps/config/DayZServer_PS4_x64.ADM"
)

// With nothing set, and with anything the switch does not recognise, a server observes: epochs
// are followed and stored, and what is a duplicate is decided exactly as before. Enforcing takes
// an explicit "on", and with a server list only the listed servers.
func TestP2OccurrenceIdentityObservesUnlessExplicitlyEnforced(t *testing.T) {
	for _, mode := range []string{"", " ", "observe", "OBSERVE", "yes", "enabled", "enforced", "2", "on,off"} {
		if got := ParseOccurrenceMode(mode, "", 7); got != OccurrenceObserve {
			t.Errorf("EVENT_OCCURRENCE_IDENTITY=%q gives mode %d, want observe", mode, got)
		}
	}
	t.Setenv(occurrenceModeEnv, "")
	t.Setenv(occurrenceServersEnv, "")
	e := NewEngine(nil, "fixture", NewADMParser())
	e.loadOccurrenceModeFromEnv()
	if e.occurrenceMode != OccurrenceObserve {
		t.Fatalf("an engine with the switch unset runs in mode %d, want observe", e.occurrenceMode)
	}
	// Observing never marks an event as enforced: the repository then decides as before.
	ends := p2OccLines(p2Death)
	epoch, known := e.observeOccurrence(p2BootOld, p2Death, ends[0])
	if !known || epoch != 0 {
		t.Fatalf("observe mode does not follow the file: epoch %d known %v", epoch, known)
	}
	if e.occurrenceMode == OccurrenceEnforce {
		t.Fatal("the default enforces")
	}
}

// Two identical records in the same second of the same file are in one epoch: nothing tells a
// second event from a line the game wrote twice, so they stay one event in every mode.
func TestP2OccurrenceSameSecondSameFileIsOneEpoch(t *testing.T) {
	other := `12:00:30 | Player "Fixture Two" (id=fixture-2) is connected`
	ends := p2OccLines(p2Death, other, p2Death)
	var tr occurrenceTracker
	first, k1 := tr.observe(p2BootOld, p2Death, ends[0])
	tr.observe(p2BootOld, other, ends[1])
	second, k2 := tr.observe(p2BootOld, p2Death, ends[2])
	if !k1 || !k2 || first != second {
		t.Fatalf("epochs %d (known %v) and %d (known %v): the same second of one file must be one epoch", first, k1, second, k2)
	}
}

// A genuine replay - the same bytes read again after a restart, from the stored checkpoint or
// from the start of the file - gives every line the epoch it had: a replay can never look like
// another day's event.
func TestP2OccurrenceReplayGivesTheSameEpoch(t *testing.T) {
	day1 := `23:59:50 | Player "Fixture One" (id=fixture-1) is connected`
	lines := []string{day1, p2Death, strings.Replace(p2Death, "12:00:30", "00:00:10", 1), p2Death}
	ends := p2OccLines(lines...)
	read := func(tr *occurrenceTracker, from int) (epochs []int) {
		for i := from; i < len(lines); i++ {
			epoch, known := tr.observe(p2BootOld, lines[i], ends[i])
			if !known {
				t.Fatalf("line %d is unknown to a reader that followed the file", i)
			}
			epochs = append(epochs, epoch)
		}
		return epochs
	}
	var first occurrenceTracker
	want := read(&first, 0)
	// 23:59:50; 12:00:30 (the clock went back over midnight); 00:00:10 (and again); 12:00:30.
	if len(want) != 4 || want[0] != 0 || want[1] != 1 || want[2] != 2 || want[3] != 2 {
		t.Fatalf("epochs of the fixture: %v, want [0 1 2 2]", want)
	}
	// The whole file again by a new process.
	var again occurrenceTracker
	if got := read(&again, 0); !reflect.DeepEqual(got, want) {
		t.Fatalf("a second read of the same bytes gave %v, the first %v", got, want)
	}
	// From a checkpoint after the second line, handed over in its stored form.
	var upTo occurrenceTracker
	upTo.observe(p2BootOld, lines[0], ends[0])
	upTo.observe(p2BootOld, lines[1], ends[1])
	stored := decodeOccurrenceState(upTo.at(p2BootOld, ends[1]).encode())
	var resumed occurrenceTracker
	resumed.resume(stored, p2BootOld, ends[1])
	if got := read(&resumed, 2); got[0] != want[2] || got[1] != want[3] {
		t.Fatalf("resumed from the checkpoint: %v, want %v", got, want[2:])
	}
	// The line just read is read once more (its event was not stored): same epoch.
	if epoch, known := resumed.observe(p2BootOld, lines[3], ends[3]); !known || epoch != want[3] {
		t.Fatalf("the retried line: epoch %d known %v, want %d", epoch, known, want[3])
	}
	// The identical death on two days of one boot: distinct epochs, and each stable.
	if want[1] == want[3] {
		t.Fatalf("the same record on two days of one boot has one epoch (%v)", want)
	}
}

// Rotation overlap: while the new boot's file is already listed, the old file's tail is still
// being read. Each file has its own epochs from its own first byte; a state of one file is
// never used for the other, in either direction.
func TestP2OccurrenceRotationOverlapKeepsFilesApart(t *testing.T) {
	late := `23:59:58 | Player "Fixture One" (id=fixture-1) is connected`
	oldLines := []string{late, p2Death} // the old boot passed midnight: p2Death is epoch 1 there
	oldEnds := p2OccLines(oldLines...)
	newEnds := p2OccLines(p2Death) // the new boot's first line: the same text

	var tr occurrenceTracker
	tr.observe(p2BootOld, oldLines[0], oldEnds[0])
	oldEpoch, known := tr.observe(p2BootOld, oldLines[1], oldEnds[1])
	if !known || oldEpoch != 1 {
		t.Fatalf("old boot: epoch %d known %v, want 1", oldEpoch, known)
	}
	stored := tr.at(p2BootOld, oldEnds[1])

	// The new file from its first byte: its own epoch 0, not the old file's 1.
	newEpoch, known := tr.observe(p2BootNew, p2Death, newEnds[0])
	if !known || newEpoch != 0 {
		t.Fatalf("new boot's first line: epoch %d known %v, want its own 0", newEpoch, known)
	}
	// Back to the old file's tail (a line appended after the switch): this reader no longer
	// stands there, so the line is unknown - not epoch 0 from the new file, not a guess.
	tail := `12:00:31 | Player "Fixture One" (id=fixture-1) has been disconnected`
	tailEnd := oldEnds[1] + int64(len(tail)) + 1
	if epoch, known := tr.observe(p2BootOld, tail, tailEnd); known {
		t.Fatalf("the old file's tail got epoch %d from a reader that had left the file", epoch)
	}
	// With the old file's stored state it is known again, and it is the old file's epoch.
	var back occurrenceTracker
	back.resume(stored, p2BootOld, oldEnds[1])
	if epoch, known := back.observe(p2BootOld, tail, tailEnd); !known || epoch != 1 {
		t.Fatalf("the old file's tail from its own checkpoint: epoch %d known %v, want 1", epoch, known)
	}
	// The old file's state is never taken over for the new file at the same offset.
	var wrong occurrenceTracker
	wrong.resume(stored, p2BootNew, stored.offset)
	if wrong.cur.known() {
		t.Fatal("the old boot's state was taken over for the new boot's file")
	}
}

// Truncated or replaced log, and no usable checkpoint: the reader does not stand where the
// bytes say, so the epoch is unknown and the event carries no occurrence.
func TestP2OccurrenceIsUnknownAfterTruncationOrWithoutACheckpoint(t *testing.T) {
	first := `10:00:00 | Player "Fixture One" (id=fixture-1) is connected`
	lines := []string{first, p2Death, p2Death}
	ends := p2OccLines(lines...)

	t.Run("the file was cut and grew again", func(t *testing.T) {
		var tr occurrenceTracker
		for i := range lines {
			tr.observe(p2BootOld, lines[i], ends[i])
		}
		// The file now ends before the reader's position; a new line ends where no followed
		// line started.
		short := `10:00:05 | x`
		if epoch, known := tr.observe(p2BootOld, short, ends[0]+int64(len(short))+1+7); known {
			t.Fatalf("a line of a cut file got epoch %d", epoch)
		}
		if tr.cur.known() || tr.prev.known() {
			t.Fatal("the state of the file before the cut was kept")
		}
		if got := tr.at(p2BootOld, ends[2]); got.known() {
			t.Fatal("a checkpoint state was offered for a position the reader lost")
		}
	})
	t.Run("no checkpoint, an unreadable one, or one of an earlier binary", func(t *testing.T) {
		for name, raw := range map[string]string{
			"nothing stored": "", "garbage": "not-a-state", "another version": "e0|10|0|5|" + p2BootOld,
			"negative offset": "e1|-1|0|5|" + p2BootOld, "impossible clock": "e1|10|0|86400|" + p2BootOld, "no file": "e1|10|0|5|",
		} {
			if decodeOccurrenceState(raw).known() {
				t.Errorf("%s: %q was read as a state", name, raw)
			}
			var tr occurrenceTracker
			tr.resume(decodeOccurrenceState(raw), p2BootOld, ends[0])
			if epoch, known := tr.observe(p2BootOld, lines[1], ends[1]); known {
				t.Errorf("%s: the line after the checkpoint got epoch %d", name, epoch)
			}
		}
		// The engine with no stored checkpoint at all.
		e := NewEngine(nil, "fixture", NewADMParser())
		e.SetOccurrenceMode(OccurrenceEnforce)
		e.resumeOccurrence(nil, p2BootOld)
		if epoch, known := e.observeOccurrence(p2BootOld, lines[1], ends[1]); known {
			t.Fatalf("without a checkpoint the engine gave epoch %d to a line in the middle of the file", epoch)
		}
	})
	t.Run("a file name the next boot reuses", func(t *testing.T) {
		var tr occurrenceTracker
		if epoch, known := tr.observe(p2Unstamped, lines[0], ends[0]); known {
			t.Fatalf("a file without a boot stamp got epoch %d", epoch)
		}
	})
}

// The same file through the other mount is the same file: one identity, so a checkpoint stored
// under one path is taken over under the other, and never for another boot.
func TestP2OccurrenceAlternatePathIsTheSameFile(t *testing.T) {
	viaNoFTP := "/games/ni1_1/noftp/" + p2BootOld
	viaFTP := "/games/ni1_1/ftproot/" + p2BootOld
	if canonicalADMID(viaNoFTP) != p2BootOld || canonicalADMID(viaFTP) != p2BootOld {
		t.Fatalf("mount aliases: %q and %q", canonicalADMID(viaNoFTP), canonicalADMID(viaFTP))
	}
	first := `10:00:00 | Player "Fixture One" (id=fixture-1) is connected`
	ends := p2OccLines(first, p2Death)
	e := NewEngine(nil, "fixture", NewADMParser())
	e.SetOccurrenceMode(OccurrenceObserve)
	if _, known := e.observeOccurrence(canonicalADMID(viaNoFTP), first, ends[0]); !known {
		t.Fatal("the first line of a followed file is unknown")
	}
	checkpoint := &DurableCheckpoint{ProcessedOffset: ends[0], OccurrenceState: e.occurrence.at(p2BootOld, ends[0]).encode()}

	other := NewEngine(nil, "fixture", NewADMParser())
	other.SetOccurrenceMode(OccurrenceObserve)
	other.resumeOccurrence(checkpoint, viaFTP)
	if epoch, known := other.observeOccurrence(canonicalADMID(viaFTP), p2Death, ends[1]); !known || epoch != 0 {
		t.Fatalf("through the other mount: epoch %d known %v, want the same file's 0", epoch, known)
	}
	stranger := NewEngine(nil, "fixture", NewADMParser())
	stranger.SetOccurrenceMode(OccurrenceObserve)
	stranger.resumeOccurrence(checkpoint, "/games/ni1_1/ftproot/"+p2BootNew)
	if epoch, known := stranger.observeOccurrence(p2BootNew, p2Death, ends[1]); known {
		t.Fatalf("another boot's file took the checkpoint over: epoch %d", epoch)
	}
}
