//go:build integration

package app

import (
	"testing"

	"github.com/yourname/dayz-killfeed/internal/autopilot"
)

// PH16 defect D1. After Autopilot started an event, the next evaluation inside the rule's window
// found that event "in the way" of its own occurrence and wrote "Waiting: ... is already active"
// on the timeline, after the line that says it started. Nothing was created twice; the timeline
// was wrong. An occurrence that has already been settled is not described as waiting.
func TestPH16StartedEventIsNotReportedAsWaitingOnItself(t *testing.T) {
	w := newPH16World(t)
	p := eventPolicy(true)
	p.Events[0].Announce = false
	p.Events = append(p.Events, autopilot.EventRule{ID: "late", Enabled: true, TemplateKey: "KILL_FRENZY", Days: []int{5}, StartLocal: "19:30",
		WindowMinutes: 20, DurationMinutes: 60, Unattended: true})
	w.savePolicy(p)
	w.mode("AUTOPILOT")
	for _, at := range []string{"2026-03-13 19:00", "2026-03-13 19:05", "2026-03-13 19:10", "2026-03-13 19:25", "2026-03-13 19:30", "2026-03-13 19:35", "2026-03-13 19:40"} {
		w.evalAt(at)
	}
	if w.events() != 1 {
		t.Fatalf("one event starts, got %d", w.events())
	}
	waiting := func(key string) int {
		return w.count(`SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1 AND business_key=$2 AND outcome='WAITING'`, w.f.InstallationID, key)
	}
	if n := waiting("event:friday-frenzy:2026-03-13"); n != 0 {
		t.Errorf("the occurrence that started must not then be reported as waiting on its own event, got %d line(s)", n)
	}
	// A different rule really is held by that event, and still says so, once.
	if n := waiting("event:late:2026-03-13"); n != 1 {
		t.Errorf("a rule held by another event says so once, got %d line(s)", n)
	}
}
