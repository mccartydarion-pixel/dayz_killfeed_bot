package killfeed

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/nitrado"
)

// One lasting source fault is one incident: onset, change of reason, reminder, recovery and
// recurrence are logged; the polls in between are not.

func TestSourceIncidentKeepsOnsetDurationReasonRecoveryAndRecurrence(t *testing.T) {
	s := newScenario(t)
	buf := captureLevel(t, slog.LevelInfo)
	now := time.Date(2026, 9, 24, 13, 0, 0, 0, time.UTC)
	s.e.incidents.now = func() time.Time { return now }
	s.e.serverID = 9

	s.write(scenarioKill("12:20:01", "held"))
	s.src.failing(errOverloaded, -1)
	for i := 0; i < 5; i++ {
		s.poll()
		now = now.Add(2 * time.Second)
	}
	warns := warnLines(buf.String(), "download_failed")
	if len(warns) != 1 || !strings.Contains(warns[0], "incident=onset") || !strings.Contains(warns[0], "reason=temporary") ||
		!strings.Contains(warns[0], "server_id=9") || strings.Contains(warns[0], "recurrence=") {
		t.Fatalf("onset: one warning naming the reason and the server:\n%s", strings.Join(warns, "\n"))
	}
	if h := s.e.SourceHealth(); len(h.Incidents) != 1 || h.Incidents[0].Kind != "download_failed" || h.Incidents[0].Occurrences != 5 ||
		h.Incidents[0].Reason != "temporary" || !h.Incidents[0].Since.Equal(time.Date(2026, 9, 24, 13, 0, 0, 0, time.UTC)) {
		t.Fatalf("the open incident is part of the source health: %+v", h.Incidents)
	}

	// The reason changes: said once.
	s.src.failing(&nitrado.RequestError{Op: "read", Kind: nitrado.KindPermission, StatusCode: 403}, -1)
	for i := 0; i < 3; i++ {
		s.poll()
		now = now.Add(2 * time.Second)
	}
	warns = warnLines(buf.String(), "download_failed")
	if len(warns) != 2 || !strings.Contains(warns[1], "incident=changed") || !strings.Contains(warns[1], "previous_reason=temporary") {
		t.Fatalf("a changed reason is one more warning:\n%s", strings.Join(warns, "\n"))
	}

	// It lasts: one reminder per quarter of an hour, with how long and how often.
	now = now.Add(incidentReminderEvery)
	s.poll()
	s.poll()
	warns = warnLines(buf.String(), "download_failed")
	if len(warns) != 3 || !strings.Contains(warns[2], "incident=ongoing") || !strings.Contains(warns[2], "occurrences=9") ||
		!strings.Contains(warns[2], fmt.Sprintf("duration_ms=%d", (16*time.Second+incidentReminderEvery).Milliseconds())) {
		t.Fatalf("a lasting incident is repeated every %s:\n%s", incidentReminderEvery, strings.Join(warns, "\n"))
	}

	// Recovery: duration, occurrences and the last reason; the kill held back is delivered once.
	now = now.Add(4 * time.Second)
	s.src.failing(nil, 0)
	s.poll()
	out := buf.String()
	if !strings.Contains(out, "event=download_failed_recovered") || !strings.Contains(out, "occurrences=10") ||
		!strings.Contains(out, fmt.Sprintf("duration_ms=%d", (20*time.Second+incidentReminderEvery).Milliseconds())) {
		t.Fatalf("recovery is logged with its duration and count:\n%s", out)
	}
	if h := s.e.SourceHealth(); len(h.Incidents) != 0 {
		t.Fatalf("no incident is open after recovery: %+v", h.Incidents)
	}
	s.wantKills("after recovery", "held")

	// Recurrence: a new onset that says it is the second time and how long the source was well.
	now = now.Add(10 * time.Minute)
	s.write(scenarioKill("12:40:01", "again"))
	s.src.failing(errOverloaded, 2)
	s.poll()
	s.poll()
	warns = warnLines(buf.String(), "download_failed")
	if len(warns) != 4 || !strings.Contains(warns[3], "incident=onset") || !strings.Contains(warns[3], "recurrence=1") ||
		!strings.Contains(warns[3], fmt.Sprintf("since_recovery_ms=%d", (10*time.Minute).Milliseconds())) {
		t.Fatalf("a recurrence is a new onset that counts the earlier ones:\n%s", strings.Join(warns, "\n"))
	}
	s.poll()
	s.wantKills("after the recurrence", "held", "again")
}

func TestPollAndCheckpointFaultsAreIncidentsToo(t *testing.T) {
	s := newScenario(t)
	buf := captureLevel(t, slog.LevelInfo)

	// The listing itself fails: the selected log is given up after three failed checks, and
	// discovery then fails every cycle.
	s.src.mu.Lock()
	s.src.statFail = true
	s.src.mu.Unlock()
	for i := 0; i < 10; i++ {
		s.poll()
	}
	out := buf.String()
	if got := warnLines(out, "poll_failed"); len(got) != 1 || !strings.Contains(got[0], `msg="poll failed"`) {
		t.Fatalf("a listing that keeps failing is one poll_failed warning, got %d:\n%s", len(got), out)
	}
	if got := warnLines(out, "selected_log_lost"); len(got) != 1 {
		t.Fatalf("selected_log_lost: %d warnings:\n%s", len(got), out)
	}
	if st := s.state(); st != ADMTransportError {
		t.Fatalf("state: %s", st)
	}
	s.src.mu.Lock()
	s.src.statFail = false
	s.src.mu.Unlock()
	for i := 0; i < 4; i++ {
		s.poll()
	}
	out = buf.String()
	if !strings.Contains(out, "event=poll_failed_recovered") || !strings.Contains(out, "event=selected_log_lost_recovered") {
		t.Fatalf("both incidents end when the listing answers again:\n%s", out)
	}
	s.write(scenarioKill("12:20:01", "afterlisting"))
	s.poll()
	s.poll()
	s.wantKills("after the listing fault", "afterlisting")
}
