package killfeed

import (
	"os"
	"strconv"
	"strings"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Occurrence identity (production hardening PH06).
//
// The stored identity of a kill or death (repository/event_identity.go) is what the line says
// plus the game server and the ADM boot file. One boot that runs over midnight can therefore
// hold two different events with one identity: the same player dying at the same clock second on
// the boot's first and on its second day. The line itself does not say which day it is.
//
// What the file does say is where its clock went backwards. The clock epoch of a line is the
// number of times, from the first byte of the file to that line, the HH:MM:SS at the start of a
// line was more than an hour earlier than the latest clock seen before it. It is a function of
// the file's bytes before the line and of nothing else - not of when the bot read them, in how
// many downloads, through which mount or by which process - so every reader that knows it,
// knows the same number. Two lines with different epochs are two different lines with a clock
// discontinuity between them: they cannot be one record read twice, and they cannot be one line
// the game wrote twice in a row.
//
// A reader knows the epoch of a line only when it has followed the file without a gap from byte
// zero, or from a stored checkpoint that carries the epoch state for exactly the position it
// resumes at (adm_checkpoints.occurrence_state). In every other case - a first install that
// starts at the end of the file, a checkpoint written by an earlier binary, a truncated or
// replaced file, a file name without a boot stamp - the epoch is unknown, the event carries no
// occurrence and the stored identity decides exactly as before. Unknown is never guessed: a
// wrong epoch would store one event twice.
//
// Two identical lines in the SAME epoch (the same second of the same day, at different byte
// offsets) stay one event. Nothing in the log tells a second event from a line written twice,
// and a player cannot die twice within one second.

// OccurrenceMode is how far occurrence identity goes on one engine.
type OccurrenceMode int

const (
	// OccurrenceOff: epochs are not followed, events carry none, nothing new is stored.
	OccurrenceOff OccurrenceMode = iota
	// OccurrenceObserve: epochs are followed and stored beside the event and the checkpoint, and
	// an event that enforcement would store is counted (repository.EventIdentityOutcomes). What
	// is a duplicate is decided exactly as before.
	OccurrenceObserve
	// OccurrenceEnforce: an event whose epoch is known and differs from the stored event's known
	// epoch is another event and is stored.
	OccurrenceEnforce
)

// occurrenceModeEnv and occurrenceServersEnv are the rollout switches.
//
//	EVENT_OCCURRENCE_IDENTITY             off | observe (default) | on
//	EVENT_OCCURRENCE_IDENTITY_SERVER_IDS  with "on": only these game server ids enforce, every
//	                                      other server observes. Empty: all servers enforce.
const (
	occurrenceModeEnv    = "EVENT_OCCURRENCE_IDENTITY"
	occurrenceServersEnv = "EVENT_OCCURRENCE_IDENTITY_SERVER_IDS"
)

// ParseOccurrenceMode reads the rollout switch for one game server. Anything it does not
// recognise is the default, observe: never more than was asked for.
func ParseOccurrenceMode(mode, serverIDs string, serverID int64) OccurrenceMode {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "off", "false", "0":
		return OccurrenceOff
	case "on", "enforce", "true", "1":
		listed, any := false, false
		for _, part := range strings.Split(serverIDs, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			any = true
			if id, err := strconv.ParseInt(part, 10, 64); err == nil && id > 0 && id == serverID {
				listed = true
			}
		}
		if !any || listed {
			return OccurrenceEnforce
		}
		return OccurrenceObserve
	default:
		return OccurrenceObserve
	}
}

// SetOccurrenceMode overrides the rollout switch for this engine (tests; the worker uses the
// environment through SetDurableCheckpoint).
func (e *Engine) SetOccurrenceMode(mode OccurrenceMode) {
	e.occurrenceMode, e.occurrenceModeSet = mode, true
	if mode == OccurrenceOff {
		e.occurrence = occurrenceTracker{}
	}
}

func (e *Engine) loadOccurrenceModeFromEnv() {
	if e.occurrenceModeSet {
		return
	}
	e.occurrenceMode = ParseOccurrenceMode(os.Getenv(occurrenceModeEnv), os.Getenv(occurrenceServersEnv), e.serverID)
}

// occurrenceState is the clock epoch state of one ADM file at one byte offset: everything that
// the bytes before offset decide about the epoch of the lines after it.
type occurrenceState struct {
	file    string // canonical ADM identity (canonicalADMID); "" = nothing known
	offset  int64  // the state holds for a line that starts exactly here
	epoch   int
	lastSec int // latest clock seen, seconds of the day; -1 before the first clocked line
}

func (s occurrenceState) known() bool { return s.file != "" }

const occurrenceStateVersion = "e1"

// encode is the stored form (adm_checkpoints.occurrence_state): version, offset, epoch, latest
// clock and the file, which comes last because it is the only part that may hold a "|".
func (s occurrenceState) encode() string {
	if !s.known() {
		return ""
	}
	return occurrenceStateVersion + "|" + strconv.FormatInt(s.offset, 10) + "|" + strconv.Itoa(s.epoch) + "|" + strconv.Itoa(s.lastSec) + "|" + s.file
}

// decodeOccurrenceState reads a stored state. Anything not written by encode is "nothing known".
func decodeOccurrenceState(raw string) occurrenceState {
	parts := strings.SplitN(raw, "|", 5)
	if len(parts) != 5 || parts[0] != occurrenceStateVersion || parts[4] == "" {
		return occurrenceState{}
	}
	offset, err1 := strconv.ParseInt(parts[1], 10, 64)
	epoch, err2 := strconv.Atoi(parts[2])
	lastSec, err3 := strconv.Atoi(parts[3])
	if err1 != nil || err2 != nil || err3 != nil || offset < 0 || epoch < 0 || lastSec < -1 || lastSec >= 86400 {
		return occurrenceState{}
	}
	return occurrenceState{file: parts[4], offset: offset, epoch: epoch, lastSec: lastSec}
}

// lineClockSeconds is the HH:MM:SS at the very start of a raw ADM line ("12:00:30 | ..."), as
// seconds of the day. ok is false for every other line (the header, blank lines, separators):
// such a line moves the position and nothing else.
func lineClockSeconds(line string) (int, bool) {
	if len(line) < 10 || line[2] != ':' || line[5] != ':' || line[8] != ' ' || line[9] != '|' {
		return 0, false
	}
	two := func(i int) (int, bool) {
		a, b := line[i], line[i+1]
		if a < '0' || a > '9' || b < '0' || b > '9' {
			return 0, false
		}
		return int(a-'0')*10 + int(b-'0'), true
	}
	h, ok1 := two(0)
	m, ok2 := two(3)
	s, ok3 := two(6)
	if !ok1 || !ok2 || !ok3 || h > 23 || m > 59 || s > 59 {
		return 0, false
	}
	return h*3600 + m*60 + s, true
}

// occurrenceRollback is how far a clock must go back to start a new epoch. It is admClock's rule
// (playerlist.go): reordered lines and a daylight-saving hour stay in the epoch, midnight does not.
const occurrenceRollback = 3600

// step is the state after a line that starts at s.offset and ends at end, and the epoch of that
// line.
func (s occurrenceState) step(line string, end int64) (next occurrenceState, epoch int) {
	next = s
	next.offset = end
	if sec, ok := lineClockSeconds(line); ok {
		if s.lastSec >= 0 && sec < s.lastSec-occurrenceRollback {
			next.epoch++
		}
		if sec > s.lastSec || sec < s.lastSec-occurrenceRollback {
			next.lastSec = sec
		}
	}
	return next, next.epoch
}

// occurrenceTracker follows the epoch state of the file an engine is reading.
type occurrenceTracker struct {
	cur occurrenceState
	// prev is the state before the line cur was stepped over. When that line failed (its event
	// was not stored) the engine reads it again from prev.offset, and the checkpoint it saves
	// in between is prev's.
	prev occurrenceState
}

// lineStartsAt reports whether a line of this text that ends at end starts at offset: the line
// break is "\n" or "\r\n" (the tracker strips both, tracker.go).
func lineStartsAt(line string, end, offset int64) bool {
	start := end - int64(len(line)) - 1
	return start == offset || start-1 == offset
}

// observe moves the tracker over one complete line of file ending at end and returns the line's
// epoch. known is false when the bytes before the line were not all followed.
func (t *occurrenceTracker) observe(file, line string, end int64) (epoch int, known bool) {
	if file == "" || end < 0 {
		return 0, false
	}
	if _, stamped := admBootStamp(file); !stamped {
		// A name without a boot stamp is reused by the next boot: a position in it does not
		// name the bytes before it.
		t.cur, t.prev = occurrenceState{}, occurrenceState{}
		return 0, false
	}
	var from occurrenceState
	switch {
	case t.cur.known() && t.cur.file == file && lineStartsAt(line, end, t.cur.offset):
		from = t.cur
	case t.prev.known() && t.prev.file == file && lineStartsAt(line, end, t.prev.offset):
		from = t.prev
	case lineStartsAt(line, end, 0):
		from = occurrenceState{file: file, offset: 0, lastSec: -1}
	default:
		t.cur, t.prev = occurrenceState{}, occurrenceState{}
		return 0, false
	}
	next, epoch := from.step(line, end)
	t.prev, t.cur = from, next
	return epoch, true
}

// at is the state to store with a checkpoint of file at offset: the tracker's own state when it
// stands exactly there, otherwise nothing.
func (t *occurrenceTracker) at(file string, offset int64) occurrenceState {
	switch {
	case file == "":
	case t.cur.known() && t.cur.file == file && t.cur.offset == offset:
		return t.cur
	case t.prev.known() && t.prev.file == file && t.prev.offset == offset:
		return t.prev
	case offset == 0:
		if _, stamped := admBootStamp(file); stamped {
			return occurrenceState{file: file, offset: 0, lastSec: -1}
		}
	}
	return occurrenceState{}
}

// resume takes a stored state over for a read of file that continues at offset. A state for
// another file or another position (a checkpoint an earlier binary moved on without it) is
// dropped.
func (t *occurrenceTracker) resume(stored occurrenceState, file string, offset int64) {
	if stored.known() && stored.file == file && stored.offset == offset {
		t.cur, t.prev = stored, occurrenceState{}
		return
	}
	if t.cur.known() && t.cur.file == file && t.cur.offset == offset {
		return // already following this file to exactly here
	}
	t.cur, t.prev = occurrenceState{}, occurrenceState{}
}

// observeOccurrence follows one complete line of a real file, parsed or not, before anything in
// its handling can fail, and returns its epoch when this reader knows it.
func (e *Engine) observeOccurrence(file, line string, end int64) (epoch int, known bool) {
	if e.occurrenceMode == OccurrenceOff {
		return 0, false
	}
	return e.occurrence.observe(file, line, end)
}

// eventOccurrence is the occurrence a stored event carries to the repository.
func eventOccurrence(ev *Event) repository.EventOccurrence {
	if ev == nil || !ev.OccurrenceKnown {
		return repository.EventOccurrence{}
	}
	return repository.EventOccurrence{Epoch: ev.OccurrenceEpoch, Known: true, Enforce: ev.OccurrenceEnforced}
}

// resumeOccurrence takes over the epoch state stored with a checkpoint that the engine resumes
// under path (the stored path or its mount alias).
func (e *Engine) resumeOccurrence(checkpoint *DurableCheckpoint, path string) {
	if e.occurrenceMode == OccurrenceOff || checkpoint == nil {
		return
	}
	e.occurrence.resume(decodeOccurrenceState(checkpoint.OccurrenceState), canonicalADMID(path), checkpoint.ProcessedOffset)
}

// noteMemoryDuplicate names a stored event (kill, death, suicide) that the 90 s window answered
// before the database was asked, with the outcomes the repository uses for the ones it answers
// (repository.EventIdentityOutcomes), so one set of counters covers both. A plain replay - the
// same record at the same byte offset - is counted and not logged.
func (e *Engine) noteMemoryDuplicate(ev *Event, seen seenRecord) {
	table := ""
	switch ev.Type {
	case EventPlayerKill:
		table = "kills"
	case EventPlayerDeath, EventSuicideAction:
		table = "deaths"
	default:
		return
	}
	if ev.SourceFile == "" || !seen.sourced {
		return
	}
	outcome := repository.OutcomeReplay
	switch {
	case seen.epochKnown && ev.OccurrenceKnown && seen.epoch != ev.OccurrenceEpoch:
		outcome = repository.OutcomeOccurrenceObserved
	case seen.offset == ev.SourceOffset:
	case !seen.epochKnown || !ev.OccurrenceKnown:
		outcome = repository.OutcomeOccurrenceUnknown
	default:
		outcome = repository.OutcomeRepeatRecord
	}
	repository.NoteEventIdentityOutcome(outcome, table, e.serverID)
}
