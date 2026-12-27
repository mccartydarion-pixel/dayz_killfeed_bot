package killfeed

import (
	"regexp"
	"strings"
	"time"
)

// EventEmote is a gesture the server logged: `Player "NAME" (id=… pos=<…>) performed EmoteSalute`.
// It is not a feed event. Account linking reads it to prove that a Discord member controls a player
// (docs/ACCOUNT_LINK.md). The two gestures that hurt the player are never EventEmote: suicide has
// its own event and vomiting is not a gesture anyone chooses.
const EventEmote EventType = "PLAYER_EMOTE"

// EmoteObservation is one gesture, as handed to the EmoteObserver.
type EmoteObservation struct {
	GuildID, ServerID int64
	DayZID            string
	Emote             string
	// At is when the server logged it (UTC), or when Champion read it if the server's clock could
	// not be converted; Logged says which.
	At     time.Time
	Logged bool
}

// EmoteObserver receives gestures. It is called on the log pipeline, so it must return at once: no
// database, no Discord, no waiting.
type EmoteObserver interface{ ObserveEmote(EmoteObservation) }

// SetEmoteObserver attaches the observer (optional; nil-safe).
func (e *Engine) SetEmoteObserver(o EmoteObserver) { e.emotes = o }

var emoteTailRe = regexp.MustCompile(`^performed (Emote[A-Za-z]{2,40})(?: with .+)?$`)

// parseEmote matches a gesture line. The verb must directly follow the player's metadata block, so
// no other kind of line can be taken for one.
func parseEmote(line string) (*Event, bool) {
	if !strings.Contains(line, " performed Emote") {
		return nil, false
	}
	head := playerHeadRe.FindStringIndex(line)
	if head == nil {
		return nil, false
	}
	rest := line[head[1]:]
	open := strings.Index(rest, "(")
	if open < 0 || strings.TrimSpace(rest[:open]) != "" {
		return nil, false
	}
	end := strings.Index(rest[open:], ")")
	if end < 0 {
		return nil, false
	}
	m := emoteTailRe.FindStringSubmatch(strings.TrimSpace(rest[open+end+1:]))
	if m == nil || m[1] == "EmoteSuicide" || m[1] == "EmoteVomit" {
		return nil, false
	}
	player, ok := parsePlayer(line)
	if !ok {
		return nil, false
	}
	return &Event{Type: EventEmote, TimeOfDay: parseTimeOfDay(line), Player: player, Emote: m[1], Raw: line}, true
}

// observeEmote hands a gesture on. The time is derived the same way as a kill's.
func (e *Engine) observeEmote(ev *Event, sourcePath string, endOffset int64) {
	if e.emotes == nil || ev.Player.ID == "" || ev.Dead {
		return
	}
	now := time.Now().UTC()
	o := EmoteObservation{GuildID: e.guildID, ServerID: e.serverID, DayZID: ev.Player.ID, Emote: ev.Emote, At: now}
	if at := e.loggedAtUTC(e.locationSource(ev, sourcePath, endOffset, "").LocalTime); !at.IsZero() && plausibleEventTime(at, now) {
		o.At, o.Logged = at.UTC(), true
	}
	e.emotes.ObserveEmote(o)
}
