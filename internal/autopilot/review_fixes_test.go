package autopilot

import (
	"strings"
	"testing"
	"time"
)

// A reminder whose lead time reaches into the occurrence before it is still sent: the open
// occurrence must not hide the next one.
func TestReminderIsSentWhileThePreviousWindowIsOpen(t *testing.T) {
	// 2027-01-01 is a Friday, 2027-01-02 a Saturday.
	w := RaidWindow{ID: "wk", Enabled: true, Days: []int{5, 6}, StartLocal: "18:00", EndLocal: "23:00", ReminderMinutes: []int{1440}}
	friday := time.Date(2027, 1, 1, 18, 0, 0, 0, time.UTC)
	const saturday = "raid-reminder:wk:2027-01-02:1440"
	find := func(now time.Time) ReminderDecision {
		for _, d := range DecideReminders(w, QuietHours{}, time.UTC, true, No, time.Time{}, now) {
			if d.Key == saturday {
				return d
			}
		}
		t.Fatalf("no decision for Saturday's reminder at %s", now)
		return ReminderDecision{}
	}
	// Friday's window opens at the moment Saturday's 24-hour reminder is due.
	if d := find(friday); !d.Send {
		t.Fatalf("due as Friday's window opens: %+v", d)
	}
	if d := find(friday.Add(5 * time.Minute)); !d.Send {
		t.Fatalf("still inside the grace, with Friday's window open: %+v", d)
	}
	if d := find(friday.Add(-time.Minute)); d.Send || d.Skip != RemindNotDue {
		t.Fatalf("not due before its time: %+v", d)
	}
	if d := find(friday.Add(time.Hour)); d.Send || d.Skip != RemindMissed || !d.Final {
		t.Fatalf("an hour late it is dropped, not sent: %+v", d)
	}
}

// A daily window with a notice longer than the gap to the occurrence before it: the reminder for
// the day after is due before today's window has even started.
func TestReminderForTheOccurrenceAfterNext(t *testing.T) {
	w := RaidWindow{ID: "d", Enabled: true, Days: []int{5, 6}, StartLocal: "18:00", EndLocal: "20:00", ReminderMinutes: []int{1440 + 60}}
	now := time.Date(2027, 1, 1, 17, 0, 0, 0, time.UTC) // Friday 17:00: 25 hours before Saturday 18:00
	for _, d := range DecideReminders(w, QuietHours{}, time.UTC, true, No, time.Time{}, now) {
		if d.Window.Date == "2027-01-02" {
			if !d.Send {
				t.Fatalf("%+v", d)
			}
			return
		}
	}
	t.Fatal("Saturday's occurrence was not evaluated")
}

func TestGateDeniesWhileServiceIsPausedForBilling(t *testing.T) {
	in := allowed()
	in.ServicePaused = true
	if d := Authorize(in); d.Allow || d.Code != DenyServicePaused {
		t.Fatalf("%+v", d)
	}
	in.Approved = true // an approval does not lift it
	if d := Authorize(in); d.Allow || d.Code != DenyServicePaused {
		t.Fatalf("%+v", d)
	}
}

// A billing pause stops the worker on purpose. It must not be reported as a CHAMPIONS fault.
func TestAssessNamesABillingPause(t *testing.T) {
	now := time.Date(2027, 1, 2, 18, 0, 0, 0, time.UTC)
	e := Evidence{Now: now, Observed: true, InstallationStatus: "READY", ServerLinked: true, WorkerRunning: false, ServicePaused: true}
	a := Assess(e)
	if a.Condition != CondServicePaused || strings.Contains(a.Headline, "CHAMPIONS side") || !strings.Contains(a.Headline, "billing") {
		t.Fatalf("%+v", a)
	}
	e.ServicePaused = false
	if a := Assess(e); a.Condition != CondWorkerIssue {
		t.Fatalf("without the pause a stopped worker is still a worker issue: %+v", a)
	}
}

// Active and new players are stored per UTC day. The briefing says so whenever the reported
// local day is not one UTC day.
func TestBriefingLabelsPlayerCountsThatCoverUTCDays(t *testing.T) {
	utc := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	if got := PlayerDaysNote(utc, utc.Add(24*time.Hour)); got != "" {
		t.Fatalf("a UTC day needs no note, got %q", got)
	}
	ny := mustLoc(t, "America/New_York")
	from := time.Date(2026, 12, 23, 0, 0, 0, 0, ny)
	note := PlayerDaysNote(from, from.Add(24*time.Hour))
	if note != " (whole UTC days 2026-12-23 to 2026-12-24)" {
		t.Fatalf("%q", note)
	}
	f := BriefingFacts{ServerName: "S", ActivePlayers: Measured(7), NewPlayers: Measured(2), PlayerDays: note}
	var body string
	for _, s := range BriefingSections(f) {
		body += s.Body + "\n"
	}
	for _, want := range []string{"Active players (whole UTC days 2026-12-23 to 2026-12-24): 7", "New players (whole UTC days 2026-12-23 to 2026-12-24): 2"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in:\n%s", want, body)
		}
	}
}
