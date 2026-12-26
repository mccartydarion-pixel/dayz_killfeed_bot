package killfeed

import (
	"log/slog"
	"time"
)

// Source incidents (Phase 2.2, section 6): one lasting fault of one server's log source is one
// incident, not one warning per poll. The first failure is the WARN it always was, with
// incident=onset. Repeats with the same reason are DEBUG. A changed reason is a WARN again
// (incident=changed), and while the fault lasts a WARN is repeated every incidentReminderEvery
// (incident=ongoing) so a log window never looks clean in the middle of one. The first success
// logs <event>_recovered with how long it lasted and how often it was seen. A later onset of the
// same kind says which recurrence it is and how long the source had been well.
//
// Incidents are per engine (one server) and per kind, are only touched on the engine goroutine,
// and hold no more than the handful of kinds the engine reports.

// incidentReminderEvery is how often a lasting incident is warned about again.
const incidentReminderEvery = 15 * time.Minute

type sourceIncident struct {
	since       time.Time
	lastWarnAt  time.Time
	reason      string
	occurrences int
}

type sourceIncidentPast struct {
	count       int
	recoveredAt time.Time
}

type sourceIncidents struct {
	open map[string]*sourceIncident
	past map[string]sourceIncidentPast
	now  func() time.Time // tests
}

func (s *sourceIncidents) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// incidentWarn reports one failure of kind (the log event name) with reason, a short class and
// never raw error text that differs per attempt. attrs are the event's own fields.
func (e *Engine) incidentWarn(component, kind, reason string, attrs ...any) {
	s := &e.incidents
	now := s.clock()
	if s.open == nil {
		s.open = make(map[string]*sourceIncident)
	}
	args := append([]any{"event", kind, "server_id", e.serverID, "reason", reason}, attrs...)
	inc := s.open[kind]
	if inc == nil {
		inc = &sourceIncident{since: now, lastWarnAt: now, reason: reason, occurrences: 1}
		s.open[kind] = inc
		args = append(args, "incident", "onset")
		if past := s.past[kind]; past.count > 0 {
			args = append(args, "recurrence", past.count, "since_recovery_ms", now.Sub(past.recoveredAt).Milliseconds())
		}
		slog.Warn(component, args...)
		return
	}
	inc.occurrences++
	args = append(args, "occurrences", inc.occurrences, "duration_ms", now.Sub(inc.since).Milliseconds())
	switch {
	case inc.reason != reason:
		args = append(args, "incident", "changed", "previous_reason", inc.reason)
		inc.reason, inc.lastWarnAt = reason, now
		slog.Warn(component, args...)
	case now.Sub(inc.lastWarnAt) >= incidentReminderEvery:
		inc.lastWarnAt = now
		slog.Warn(component, append(args, "incident", "ongoing")...)
	default:
		slog.Debug(component, append(args, "incident", "repeat")...)
	}
}

// incidentClear ends the incident of kind, if one is open, and logs its recovery.
func (e *Engine) incidentClear(component, kind string) {
	s := &e.incidents
	inc := s.open[kind]
	if inc == nil {
		return
	}
	now := s.clock()
	delete(s.open, kind)
	if s.past == nil {
		s.past = make(map[string]sourceIncidentPast)
	}
	past := s.past[kind]
	past.count, past.recoveredAt = past.count+1, now
	s.past[kind] = past
	slog.Info(component, "event", kind+"_recovered", "server_id", e.serverID, "reason", inc.reason,
		"duration_ms", now.Sub(inc.since).Milliseconds(), "occurrences", inc.occurrences, "incident", "recovered", "recurrence", past.count-1)
}

// OpenSourceIncident is one lasting fault as SourceHealth reports it.
type OpenSourceIncident struct {
	Kind        string
	Reason      string
	Since       time.Time
	Occurrences int
}

// openIncidents copies the incidents that are open now, oldest first.
func (s *sourceIncidents) openIncidents() []OpenSourceIncident {
	if len(s.open) == 0 {
		return nil
	}
	out := make([]OpenSourceIncident, 0, len(s.open))
	for kind, inc := range s.open {
		out = append(out, OpenSourceIncident{Kind: kind, Reason: inc.reason, Since: inc.since, Occurrences: inc.occurrences})
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && (out[j].Since.Before(out[j-1].Since) || (out[j].Since.Equal(out[j-1].Since) && out[j].Kind < out[j-1].Kind)); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
