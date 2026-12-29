package killfeed

import "time"

// Presence sightings: who the game log proves was on the server, and when by the log's own clock.
// Account-linking enforcement counts gameplay time from it (docs/LINK_ENFORCEMENT.md). It is
// reported in log order, and only with a time derived from the log: a line whose time is unknown
// proves nothing about how long somebody played.

type SightingKind string

const (
	SightingJoined SightingKind = "JOINED"
	SightingLeft   SightingKind = "LEFT"
	// SightingListed is a complete player list: everyone on the server at that moment.
	SightingListed SightingKind = "LISTED"
)

type PresenceSighting struct {
	Kind      SightingKind
	PlayerIDs []string // in-game IDs (players.dayz_player_id)
	At        time.Time
}

// PresenceObserver receives evidence on the log pipeline: it must return quickly.
type PresenceObserver interface{ ObservePresence(PresenceSighting) }

// SetPresenceObserver attaches the observer (optional). Call before Start.
func (e *Engine) SetPresenceObserver(o PresenceObserver) { e.presenceObserver = o }

// observeConnection reports a connect or disconnect line that was stored and is not a repeat.
func (e *Engine) observeConnection(ev *Event) {
	if e.presenceObserver == nil || ev.Player == nil || ev.Player.ID == "" || !ev.TimestampDerived {
		return
	}
	switch ev.Type {
	case EventPlayerConnect:
		e.presenceObserver.ObservePresence(PresenceSighting{Kind: SightingJoined, PlayerIDs: []string{ev.Player.ID}, At: ev.Timestamp})
	case EventPlayerDisconnect:
		e.presenceObserver.ObservePresence(PresenceSighting{Kind: SightingLeft, PlayerIDs: []string{ev.Player.ID}, At: ev.Timestamp})
	}
}

// observePlayerList reports a complete player list. local is the list's server-local time.
func (e *Engine) observePlayerList(s *PlayerListSnapshot, local *time.Time) {
	if e.presenceObserver == nil || s == nil || !s.Complete {
		return
	}
	at := e.loggedAtUTC(local)
	if !plausibleEventTime(at, time.Now()) {
		return
	}
	ids := make([]string, 0, len(s.Entries))
	for _, p := range s.Entries {
		if p != nil && p.ID != "" {
			ids = append(ids, p.ID)
		}
	}
	e.presenceObserver.ObservePresence(PresenceSighting{Kind: SightingListed, PlayerIDs: ids, At: at})
}
