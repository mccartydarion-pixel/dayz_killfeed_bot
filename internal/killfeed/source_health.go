package killfeed

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/yourname/dayz-killfeed/internal/nitrado"
)

// Champion Live Sync phase 2.1: ADM worker liveness and source health, kept separate so a quiet
// server never looks like a dead worker and a real failure is never reported as quiet.

// ADM source health states.
const (
	ADMHealthy        = "HEALTHY"         // polling works and the ADM changed recently
	ADMQuiet          = "QUIET"           // polling works; the current boot's ADM has simply not changed
	ADMSourceLagging  = "SOURCE_LAGGING"  // a newer boot is listed but not yet accepted, or players are online and the ADM is not advancing
	ADMTransportError = "TRANSPORT_ERROR" // consecutive Nitrado list/read failures
	ADMWorkerStalled  = "WORKER_STALLED"  // no poll cycle has completed recently
)

const (
	admQuietAfter          = 3 * time.Minute // no ADM change for this long, with working polls = QUIET
	admActiveStallAfter    = 5 * time.Minute // players online and no change for this long = SOURCE_LAGGING
	admWorkerStallAfter    = 2 * time.Minute // no completed poll cycle for this long = WORKER_STALLED
	admTransportErrorAfter = 3               // consecutive failed list/read calls = TRANSPORT_ERROR
	admNewBootGrace        = 30 * time.Second
)

// PollOutcome is reported after every completed poll cycle.
type PollOutcome struct {
	At              time.Time
	Err             error // an error PollOnce returned (discovery/list failure)
	TransportStreak int   // consecutive failed Nitrado calls, including ones PollOnce retries silently
	LastErrorClass  string
}

// OnPollCycle registers a callback run on the engine goroutine after every poll cycle.
func (e *Engine) OnPollCycle(fn func(PollOutcome)) { e.onPollCycle = fn }

// ADMSourceHealth is a point-in-time copy of what the classification needs, written by the engine
// goroutine at the end of each poll cycle and read by the health refresher.
type ADMSourceHealth struct {
	LastCycleAt       time.Time
	LastChangeAt      time.Time
	TransportStreak   int
	LastErrorClass    string
	SelectedFile      string
	OnlinePlayers     int
	AcceptedFile      string
	NewestListedFile  string
	NewestListedSince time.Time
	// Incidents are the source faults that are lasting now (source_incident.go), oldest first.
	// Empty when there is none.
	Incidents []OpenSourceIncident
}

func (e *Engine) noteTransportFailure(class string) {
	e.transportStreak++
	e.lastTransportClass = class
	e.lastFailureOverload = false
}

// noteTransportError is noteTransportFailure for an error from a Nitrado call. It also remembers
// whether the failure means Nitrado is overloaded or unreachable, which is what the poll backoff
// (failureBackoff) reacts to.
func (e *Engine) noteTransportError(err error) {
	e.noteTransportFailure(safeDownloadErrorClass(err))
	e.lastFailureOverload = overloadFailure(err)
}

// overloadFailure reports whether err is a 429, a 5xx, a timeout or a network failure - from the
// API or from a signed download - as opposed to a missing file or a refused token.
func overloadFailure(err error) bool {
	var reqErr *nitrado.RequestError
	if errors.As(err, &reqErr) {
		return reqErr.Kind == nitrado.KindTemporary || reqErr.StatusCode == http.StatusTooManyRequests || reqErr.StatusCode >= http.StatusInternalServerError
	}
	var netErr net.Error
	return errors.As(err, &netErr) || errors.Is(err, context.DeadlineExceeded)
}

func (e *Engine) noteTransportSuccess() { e.transportStreak = 0 }

// noteMetadataSuccess is a metadata call of the selected log that worked. It ends the failure
// streak unless the log's content could not be read and still has not been: a listing that
// answers while every download fails is a failing source, and used to be reported as a quiet one
// and retried at the full poll rate.
func (e *Engine) noteMetadataSuccess() {
	if !e.readFailing {
		e.transportStreak = 0
	}
}

// noteReadFailure is a failed content read of the selected log.
func (e *Engine) noteReadFailure() { e.readFailing = true }

// noteReadSuccess is a content read of the selected log that worked.
func (e *Engine) noteReadSuccess() {
	e.readFailing = false
	e.transportStreak = 0
	e.incidentClear("component=adm", "download_failed")
}

func (e *Engine) firePollCycle(err error) {
	now := time.Now()
	snap := ADMSourceHealth{LastCycleAt: now, LastChangeAt: e.lastLogChange, TransportStreak: e.transportStreak,
		LastErrorClass: e.lastTransportClass, OnlinePlayers: e.players.OnlineCount(), Incidents: e.incidents.openIncidents()}
	if e.selected != nil {
		snap.SelectedFile = canonicalADMID(e.selected.Path)
	}
	e.presenceMu.Lock()
	snap.AcceptedFile = e.bootStats.AcceptedFile
	snap.NewestListedFile, snap.NewestListedSince = e.bootStats.LastNewBootFile, e.bootStats.LastNewBootSeenAt
	e.sourceHealth = snap
	e.presenceMu.Unlock()
	FeedLatency.LogIfDue(e.serverID)
	if e.onPollCycle != nil {
		e.onPollCycle(PollOutcome{At: now, Err: err, TransportStreak: e.transportStreak, LastErrorClass: e.lastTransportClass})
	}
}

// SourceHealth returns the latest ADM source-health snapshot.
func (e *Engine) SourceHealth() ADMSourceHealth {
	e.presenceMu.RLock()
	defer e.presenceMu.RUnlock()
	return e.sourceHealth
}

// ClassifyADMSourceHealth maps a snapshot to a state and a short reason. Failures win over quiet.
func ClassifyADMSourceHealth(h ADMSourceHealth, now time.Time) (state, reason string) {
	switch {
	case h.LastCycleAt.IsZero() || now.Sub(h.LastCycleAt) > admWorkerStallAfter:
		return ADMWorkerStalled, "no ADM poll cycle completed recently"
	case h.TransportStreak >= admTransportErrorAfter:
		return ADMTransportError, "consecutive Nitrado failures: " + h.LastErrorClass
	case newerUnacceptedBoot(h) && now.Sub(h.NewestListedSince) > admNewBootGrace:
		return ADMSourceLagging, "a newer boot is listed but not accepted"
	case h.OnlinePlayers > 0 && !h.LastChangeAt.IsZero() && now.Sub(h.LastChangeAt) > admActiveStallAfter:
		return ADMSourceLagging, "players online and the ADM is not advancing"
	case h.LastChangeAt.IsZero() || now.Sub(h.LastChangeAt) > admQuietAfter:
		return ADMQuiet, "polling healthy; the current boot's ADM has not changed"
	}
	return ADMHealthy, "polling healthy"
}

func newerUnacceptedBoot(h ADMSourceHealth) bool {
	if h.NewestListedFile == "" || h.NewestListedFile == h.AcceptedFile {
		return false
	}
	listed, listedOK := admBootStamp(h.NewestListedFile)
	accepted, acceptedOK := admBootStamp(h.AcceptedFile)
	// Unknown identities remain conservative; only a proven older listing
	// may suppress the lag warning.
	return !listedOK || !acceptedOK || listed.After(accepted)
}
