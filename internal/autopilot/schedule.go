package autopilot

import (
	"fmt"
	"time"
)

// Local-time rules (docs/AUTOPILOT.md, "Time"):
//
//   - A schedule is written in the installation's timezone; every instant is stored in UTC.
//   - A logical occurrence is named by its LOCAL calendar date, so the key of "Saturday's event"
//     is the same on every retry, replica and after a restart, whatever the UTC offset does.
//   - Spring forward: a local time that does not exist that day (02:30) runs at the first instant
//     after the gap (03:00). It still happens once.
//   - Fall back: a local time that happens twice (01:30) runs at the FIRST one. The key is the
//     date, so the second 01:30 finds the occurrence already claimed.

// LocalDate is the local calendar date of an instant, "2006-01-02".
func LocalDate(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("2006-01-02")
}

// AtLocal returns the UTC instant of a wall-clock time on a local date (minutes after midnight),
// following the rules above for a skipped or a repeated local time.
func AtLocal(year int, month time.Month, day, minutes int, loc *time.Location) time.Time {
	wall := time.Date(year, month, day, minutes/60, minutes%60, 0, 0, time.UTC)
	// The offsets in force a day either side cover any single transition near this time.
	_, before := wall.Add(-24 * time.Hour).In(loc).Zone()
	_, after := wall.Add(24 * time.Hour).In(loc).Zone()
	a := wall.Add(-time.Duration(before) * time.Second)
	b := wall.Add(-time.Duration(after) * time.Second)
	if b.Before(a) {
		a, b = b, a
	}
	matches := func(t time.Time) bool {
		l := t.In(loc)
		return l.Year() == year && l.Month() == wall.Month() && l.Day() == wall.Day() && l.Hour() == wall.Hour() && l.Minute() == wall.Minute()
	}
	switch {
	case matches(a): // the only instant, or the first of a repeated time
		return a
	case matches(b):
		return b
	}
	// The local time does not exist: return the first instant after the gap.
	_, start := a.In(loc).Zone()
	for t := a; !t.After(b); t = t.Add(time.Minute) {
		if _, off := t.In(loc).Zone(); off != start {
			return t
		}
	}
	return b
}

// Occurrence is one scheduled local occurrence.
type Occurrence struct {
	// Date is the local date that names the occurrence.
	Date string `json:"date"`
	// At is the instant it starts, UTC.
	At time.Time `json:"at"`
}

// NextOccurrences lists the next n occurrences of "these weekdays at this local time" at or
// after from. days uses 0 = Sunday. It looks at most 60 days ahead.
func NextOccurrences(days []int, clock string, loc *time.Location, from time.Time, n int) []Occurrence {
	minutes, ok := ParseClock(clock)
	if !ok || n <= 0 || loc == nil {
		return nil
	}
	want := map[time.Weekday]bool{}
	for _, d := range days {
		want[time.Weekday(d)] = true
	}
	var out []Occurrence
	local := from.In(loc)
	for i := 0; i < 60 && len(out) < n; i++ {
		d := time.Date(local.Year(), local.Month(), local.Day()+i, 12, 0, 0, 0, loc)
		if !want[d.Weekday()] {
			continue
		}
		at := AtLocal(d.Year(), d.Month(), d.Day(), minutes, loc)
		if at.Before(from) {
			continue
		}
		out = append(out, Occurrence{Date: d.Format("2006-01-02"), At: at})
	}
	return out
}

// CurrentOccurrence returns the occurrence whose start window [At, At+window) contains now.
// It also looks at yesterday's date, for a window that crosses local midnight.
func CurrentOccurrence(days []int, clock string, window time.Duration, loc *time.Location, now time.Time) (Occurrence, bool) {
	minutes, ok := ParseClock(clock)
	if !ok || loc == nil {
		return Occurrence{}, false
	}
	local := now.In(loc)
	for back := 0; back <= 1; back++ {
		d := time.Date(local.Year(), local.Month(), local.Day()-back, 12, 0, 0, 0, loc)
		match := false
		for _, wd := range days {
			match = match || time.Weekday(wd) == d.Weekday()
		}
		if !match {
			continue
		}
		at := AtLocal(d.Year(), d.Month(), d.Day(), minutes, loc)
		if !now.Before(at) && now.Before(at.Add(window)) {
			return Occurrence{Date: d.Format("2006-01-02"), At: at}, true
		}
	}
	return Occurrence{}, false
}

// InQuietHours reports whether now falls inside the owner's quiet hours.
func InQuietHours(q QuietHours, loc *time.Location, now time.Time) bool {
	if !q.Enabled || loc == nil {
		return false
	}
	start, ok1 := ParseClock(q.Start)
	end, ok2 := ParseClock(q.End)
	if !ok1 || !ok2 || start == end {
		return false
	}
	l := now.In(loc)
	m := l.Hour()*60 + l.Minute()
	if start < end {
		return m >= start && m < end
	}
	return m >= start || m < end // crosses midnight
}

// BriefingPeriod describes the briefing that is due at now: it reports the local day before the
// day whose briefing time has passed.
type BriefingPeriod struct {
	// Key is the local date being reported; it names the one briefing for that day.
	Key string
	// From and To bound the reported local day, UTC. A DST day is 23 or 25 hours long.
	From, To time.Time
	// DueAt is when this briefing became due.
	DueAt time.Time
}

// BriefingGrace is how long after its time a briefing may still be sent. Later than this it is
// skipped rather than delivered stale (an outage does not produce a backlog).
const BriefingGrace = 6 * time.Hour

// BriefingDue returns the briefing due at now, if its time has passed today and it is still
// within the grace period.
func BriefingDue(clock string, loc *time.Location, now time.Time) (BriefingPeriod, bool) {
	minutes, ok := ParseClock(clock)
	if !ok || loc == nil {
		return BriefingPeriod{}, false
	}
	local := now.In(loc)
	due := AtLocal(local.Year(), local.Month(), local.Day(), minutes, loc)
	if now.Before(due) || now.Sub(due) > BriefingGrace {
		return BriefingPeriod{}, false
	}
	y := time.Date(local.Year(), local.Month(), local.Day()-1, 12, 0, 0, 0, loc)
	from := AtLocal(y.Year(), y.Month(), y.Day(), 0, loc)
	to := AtLocal(local.Year(), local.Month(), local.Day(), 0, loc)
	return BriefingPeriod{Key: y.Format("2006-01-02"), From: from, To: to, DueAt: due}, true
}

// NextBriefing is when the next briefing becomes due after now.
func NextBriefing(clock string, loc *time.Location, now time.Time) (time.Time, bool) {
	minutes, ok := ParseClock(clock)
	if !ok || loc == nil {
		return time.Time{}, false
	}
	local := now.In(loc)
	for i := 0; i <= 1; i++ {
		d := time.Date(local.Year(), local.Month(), local.Day()+i, 12, 0, 0, 0, loc)
		if at := AtLocal(d.Year(), d.Month(), d.Day(), minutes, loc); at.After(now) {
			return at, true
		}
	}
	return time.Time{}, false
}

// Business keys. A key names one logical effect; it never contains a policy version or a
// timestamp of evaluation, so it is the same across retries, restarts and policy edits.

// BriefingKey names the briefing for one local day.
func BriefingKey(localDate string) string { return "briefing:" + localDate }

// EventKey names one occurrence of a recurring event rule.
func EventKey(ruleID, localDate string) string { return "event:" + ruleID + ":" + localDate }

// ReminderKey names one reminder of one raid window occurrence.
func ReminderKey(windowID, localDate string, minutesBefore int) string {
	return fmt.Sprintf("raid-reminder:%s:%s:%d", windowID, localDate, minutesBefore)
}

// PanelPostKey names the nth posting of the control panel (0 = the first, each confirmed loss
// of the message starts the next generation).
func PanelPostKey(generation int) string { return fmt.Sprintf("panel:post:%d", generation) }
