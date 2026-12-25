package killfeed

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

const occFile = "dayzps/config/DayZServer_PS4_x64_2026-12-20_10-00-00.ADM"

func TestLineClockSeconds(t *testing.T) {
	cases := []struct {
		line string
		sec  int
		ok   bool
	}{
		{`12:00:30 | Player "A" (id=x) is connected`, 12*3600 + 30, true},
		{`00:00:00 | x`, 0, true},
		{`23:59:59 | x`, 86399, true},
		{`24:00:00 | x`, 0, false},
		{`12:60:00 | x`, 0, false},
		{`12:00:60 | x`, 0, false},
		{`12:00:30| x`, 0, false},
		{`AdminLog started on 2026-12-20 at 10:00:00`, 0, false},
		{`******************************************************************************`, 0, false},
		{``, 0, false},
		{`1a:00:30 | x`, 0, false},
		{` 12:00:30 | x`, 0, false},
	}
	for _, c := range cases {
		if sec, ok := lineClockSeconds(c.line); ok != c.ok || (ok && sec != c.sec) {
			t.Errorf("lineClockSeconds(%q) = %d, %v; want %d, %v", c.line, sec, ok, c.sec, c.ok)
		}
	}
}

func TestParseOccurrenceMode(t *testing.T) {
	cases := []struct {
		mode, ids string
		server    int64
		want      OccurrenceMode
	}{
		{"", "", 7, OccurrenceObserve},
		{"observe", "", 7, OccurrenceObserve},
		{"nonsense", "", 7, OccurrenceObserve},
		{"off", "", 7, OccurrenceOff},
		{" OFF ", "7", 7, OccurrenceOff},
		{"on", "", 7, OccurrenceEnforce},
		{"on", "7", 7, OccurrenceEnforce},
		{"on", "3, 7 ,9", 7, OccurrenceEnforce},
		{"on", "3,9", 7, OccurrenceObserve},
		{"on", "x", 7, OccurrenceObserve}, // a list that names nobody enforces nowhere
		{"on", " , ", 7, OccurrenceEnforce},
	}
	for _, c := range cases {
		if got := ParseOccurrenceMode(c.mode, c.ids, c.server); got != c.want {
			t.Errorf("ParseOccurrenceMode(%q, %q, %d) = %d, want %d", c.mode, c.ids, c.server, got, c.want)
		}
	}
}

// occLine is one line of a synthetic ADM: its text without the line break, the break, the byte
// offset just past it and the epoch a reader of the whole file gives it.
type occLine struct {
	text, eol string
	end       int64
	epoch     int
}

// occSyntheticFile builds a boot that runs over days midnights, with the real header, lines
// without a clock, small backwards steps (reordered lines) and a daylight-saving hour.
func occSyntheticFile(r *rand.Rand, days int, crlf bool) (content string, lines []occLine) {
	eol := "\n"
	if crlf {
		eol = "\r\n"
	}
	var b strings.Builder
	add := func(text string) {
		b.WriteString(text + eol)
		lines = append(lines, occLine{text: text, eol: eol, end: int64(b.Len())})
	}
	add("")
	add("")
	add("******************************************************************************")
	add("AdminLog started on 2026-12-20 at 10:00:00")
	sec := 10 * 3600
	for day := 0; day <= days; day++ {
		for sec < 86400 {
			jitter := 0
			if r.Intn(6) == 0 {
				jitter = -r.Intn(3) // a line written out of order by a second or two
			}
			at := sec + jitter
			if at < 0 {
				at = 0
			}
			switch r.Intn(5) {
			case 0:
				add("##### PlayerList log: 3 players")
			default:
				add(fmt.Sprintf(`%02d:%02d:%02d | Player "P%d" (id=id-%d) is connected`, at/3600, at/60%60, at%60, r.Intn(9), r.Intn(9)))
			}
			sec += 1 + r.Intn(2400)
		}
		sec -= 86400
	}
	// One pass over the whole file is the reference.
	state := occurrenceState{file: occFile, lastSec: -1}
	for i := range lines {
		state, lines[i].epoch = state.step(lines[i].text, lines[i].end)
	}
	return b.String(), lines
}

// The epoch of a line is a function of the file's bytes before it: reading the file in any
// number of downloads, with restarts that hand the state over through its stored form, and with
// lines that fail and are read again, gives every line the epoch one pass over the file gives it.
func TestOccurrenceEpochIsTheSameForEveryReader(t *testing.T) {
	for seed := int64(1); seed <= 40; seed++ {
		r := rand.New(rand.NewSource(seed))
		_, lines := occSyntheticFile(r, 1+r.Intn(3), seed%2 == 0)
		if last := lines[len(lines)-1].epoch; last < 1 {
			t.Fatalf("seed %d: the synthetic boot never passed midnight (epoch %d)", seed, last)
		}
		tracker := occurrenceTracker{}
		i := 0
		for i < len(lines) {
			switch r.Intn(10) {
			case 0:
				// A restart: a new process takes over the state stored with the checkpoint.
				var offset int64
				if i > 0 {
					offset = lines[i-1].end
				}
				stored := tracker.at(occFile, offset).encode()
				if i > 0 && stored == "" {
					t.Fatalf("seed %d: no state to store at line %d", seed, i)
				}
				tracker = occurrenceTracker{}
				tracker.resume(decodeOccurrenceState(stored), occFile, offset)
			case 1:
				// The line fails after it was observed, and is read again.
				if _, known := tracker.observe(occFile, lines[i].text, lines[i].end); !known {
					t.Fatalf("seed %d: line %d unknown before its failure", seed, i)
				}
				var offset int64
				if i > 0 {
					offset = lines[i-1].end
				}
				if got := tracker.at(occFile, offset); !got.known() && i > 0 {
					t.Fatalf("seed %d: no state for the checkpoint before failed line %d", seed, i)
				}
			}
			epoch, known := tracker.observe(occFile, lines[i].text, lines[i].end)
			if !known || epoch != lines[i].epoch {
				t.Fatalf("seed %d: line %d (%q) got epoch %d known=%v, want %d", seed, i, lines[i].text, epoch, known, lines[i].epoch)
			}
			i++
		}
	}
}

func TestOccurrenceUnknownIsNeverGuessed(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	_, lines := occSyntheticFile(r, 2, false)
	mid := len(lines) / 2

	t.Run("a reader that starts in the middle of the file", func(t *testing.T) {
		tracker := occurrenceTracker{}
		for i := mid; i < len(lines); i++ {
			if _, known := tracker.observe(occFile, lines[i].text, lines[i].end); known {
				t.Fatalf("line %d is known to a reader that never saw the start of the file", i)
			}
		}
		if got := tracker.at(occFile, lines[len(lines)-1].end); got.known() {
			t.Fatal("a state was offered for a checkpoint of a file not followed from its start")
		}
	})

	t.Run("a stored state for another position or file", func(t *testing.T) {
		good := occurrenceTracker{}
		for i := 0; i < mid; i++ {
			good.observe(occFile, lines[i].text, lines[i].end)
		}
		stored := good.at(occFile, lines[mid-1].end)
		for name, c := range map[string]struct {
			state  occurrenceState
			file   string
			offset int64
		}{
			"the checkpoint moved on":   {stored, occFile, lines[mid].end},
			"the checkpoint moved back": {stored, occFile, lines[mid-2].end},
			"another file":              {stored, "dayzps/config/DayZServer_PS4_x64_2026-12-21_10-00-00.ADM", stored.offset},
			"nothing stored":            {occurrenceState{}, occFile, stored.offset},
		} {
			tracker := occurrenceTracker{}
			tracker.resume(c.state, c.file, c.offset)
			if tracker.cur.known() {
				t.Errorf("%s: the stored state was taken over", name)
			}
		}
	})

	t.Run("a gap in the lines", func(t *testing.T) {
		tracker := occurrenceTracker{}
		for i := 0; i < mid; i++ {
			tracker.observe(occFile, lines[i].text, lines[i].end)
		}
		if _, known := tracker.observe(occFile, lines[mid+1].text, lines[mid+1].end); known {
			t.Fatal("a line after a skipped line is known")
		}
		if _, known := tracker.observe(occFile, lines[mid+2].text, lines[mid+2].end); known {
			t.Fatal("the reader recovered an epoch after a gap")
		}
	})

	t.Run("a file name without a boot stamp", func(t *testing.T) {
		tracker := occurrenceTracker{}
		plain := "dayzps/config/DayZServer_PS4_x64.ADM"
		for i := 0; i < 5; i++ {
			if _, known := tracker.observe(plain, lines[i].text, lines[i].end); known {
				t.Fatal("a line of an unstamped file is known")
			}
		}
		if tracker.at(plain, 0).known() {
			t.Fatal("a state was offered for an unstamped file")
		}
	})

	t.Run("stored forms that encode did not write", func(t *testing.T) {
		for _, raw := range []string{"", "e1", "e1|1|2|3", "e0|10|0|5|" + occFile, "e1|-1|0|5|" + occFile, "e1|10|-1|5|" + occFile,
			"e1|10|0|86400|" + occFile, "e1|x|0|5|" + occFile, "e1|10|0|5|"} {
			if decodeOccurrenceState(raw).known() {
				t.Errorf("decodeOccurrenceState(%q) is known", raw)
			}
		}
		state := occurrenceState{file: "a|b/c.ADM", offset: 12, epoch: 3, lastSec: -1}
		if got := decodeOccurrenceState(state.encode()); got != state {
			t.Fatalf("round trip = %+v, want %+v", got, state)
		}
	})
}

// A daylight-saving hour and reordered lines stay in the epoch; midnight starts the next one.
func TestOccurrenceEpochBoundaries(t *testing.T) {
	state := occurrenceState{file: occFile, lastSec: -1}
	var end int64
	epochOf := func(clock string) int {
		line := clock + " | x"
		end += int64(len(line)) + 1
		var epoch int
		state, epoch = state.step(line, end)
		return epoch
	}
	steps := []struct {
		clock string
		want  int
	}{
		{"01:59:58", 0},
		{"01:00:01", 0}, // the clock was set back one hour
		{"01:00:00", 0}, // and a line out of order
		{"23:59:59", 0},
		{"23:59:57", 0},
		{"00:00:01", 1},
		{"23:59:59", 1},
		{"22:59:58", 2}, // back by more than an hour: counted, whatever caused it
	}
	for _, s := range steps {
		if got := epochOf(s.clock); got != s.want {
			t.Fatalf("line at %s: epoch %d, want %d", s.clock, got, s.want)
		}
	}
}

// With occurrence identity enforced the 90 s window tells two epochs of one boot apart, and an
// event read without an epoch still matches the same line read with one.
func TestMemoryDedupeTellsEpochsApartOnlyWhenEnforced(t *testing.T) {
	death := func(epoch int, known, enforced bool) *Event {
		return &Event{Type: EventPlayerDeath, TimeOfDay: "12:00:30", Player: &PlayerRef{ID: "id-P", Name: "P"},
			SourceFile: occFile, OccurrenceEpoch: epoch, OccurrenceKnown: known, OccurrenceEnforced: enforced}
	}
	t.Run("enforced", func(t *testing.T) {
		d := NewDeduplicator(0, 0)
		if d.IsDuplicate(death(0, true, true)) {
			t.Fatal("first event is a duplicate")
		}
		if !d.IsDuplicate(death(0, true, true)) {
			t.Fatal("the same line again is not a duplicate")
		}
		if d.IsDuplicate(death(1, true, true)) {
			t.Fatal("the same details in the next epoch are a duplicate")
		}
		if !d.IsDuplicate(death(0, false, true)) {
			t.Fatal("the line read without an epoch is not a duplicate of the stored one")
		}
	})
	t.Run("observed", func(t *testing.T) {
		d := NewDeduplicator(0, 0)
		d.IsDuplicate(death(0, true, false))
		if !d.IsDuplicate(death(1, true, false)) {
			t.Fatal("without enforcement another epoch must stay a duplicate, as before")
		}
	})
	t.Run("an event without an epoch first", func(t *testing.T) {
		d := NewDeduplicator(0, 0)
		d.IsDuplicate(death(0, false, true))
		// Not matched in memory: the stored identity decides (it has no epoch, so: duplicate).
		if d.IsDuplicate(death(1, true, true)) {
			t.Fatal("an event with an epoch was dropped in memory against one without")
		}
	})
}
