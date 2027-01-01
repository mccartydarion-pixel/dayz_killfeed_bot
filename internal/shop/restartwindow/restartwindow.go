// Package restartwindow answers one question for restart delivery of cart orders
// (docs/SHOP_CONSTRUCTION_DELIVERY.md): when is this server expected to restart next, and when may
// an order be written into the Champion spawner file for that restart?
//
// It is pure: no clock, no database and no server access. The delivery worker and the API both call
// it with the same stored facts, so what a buyer is shown is what the worker acts on. It never
// causes a restart and nothing here can: it only reads times.
package restartwindow

import (
	"sort"
	"time"
)

const (
	// WindowOpens and WindowCloses bound the staging window before the expected restart: an order is
	// written into the file no earlier than 25 minutes and no later than 6 minutes before it. Early
	// enough that the buyer's position is still where they are; late enough before the restart that
	// the write has certainly landed (the worker's own three-minute rule still applies on top).
	WindowOpens  = 25 * time.Minute
	WindowCloses = 6 * time.Minute

	// PositionMaxAge is how old a buyer's logged position may be to be used as a drop point.
	PositionMaxAge = 20 * time.Minute

	// Agreement is how far the last three intervals between boots may differ for the server to count
	// as restarting on a schedule.
	Agreement = 10 * time.Minute
	// MinInterval is the shortest interval accepted as a schedule. Anything shorter is a server that
	// is being restarted by hand or is crashing, not one with a schedule to plan around.
	MinInterval = 45 * time.Minute
	// sameBoot: two recorded starts closer than this are one boot seen through two log files.
	sameBoot = 5 * time.Minute
	// intervalsNeeded consecutive intervals must agree (so four boots must be known).
	intervalsNeeded = 3
)

// Sources of a forecast.
const (
	SourceSchedule = "SCHEDULE" // the server's stored restart schedule
	SourceBoots    = "BOOTS"    // derived from the last boots
)

// Reasons a forecast is unknown (short codes, also shown to staff).
const (
	ReasonTooFewBoots = "TOO_FEW_BOOTS" // fewer than four boots are known
	ReasonIrregular   = "IRREGULAR"     // the last three intervals do not agree within ten minutes
	ReasonTooFrequent = "TOO_FREQUENT"  // the intervals agree but are shorter than a schedule
	ReasonOverdue     = "OVERDUE"       // the expected restart time has passed and no new boot is known yet
)

// Input is what is stored about a server's restarts.
type Input struct {
	Now time.Time
	// Scheduled is the stored next scheduled restart, when the installation has one.
	Scheduled *time.Time
	// Boots are the known boot start times, in any order.
	Boots []time.Time
}

// Forecast is the expected next restart. When Known is false, Next is zero and Reason says why.
type Forecast struct {
	Known  bool
	Next   time.Time
	Source string
	Reason string
	// Interval is the schedule derived from the boots (zero for a stored schedule).
	Interval time.Duration
}

// Predict returns the expected next restart: the stored schedule when it names a time in the
// future, else the last boot plus the interval the last three intervals agree on. Anything less
// certain is unknown - an order is never planned around a guess.
func Predict(in Input) Forecast {
	if in.Scheduled != nil && in.Scheduled.After(in.Now) {
		return Forecast{Known: true, Next: in.Scheduled.UTC(), Source: SourceSchedule}
	}
	boots := distinctBoots(in.Boots, in.Now)
	if len(boots) < intervalsNeeded+1 {
		return Forecast{Reason: ReasonTooFewBoots}
	}
	last := boots[len(boots)-intervalsNeeded-1:]
	intervals := make([]time.Duration, 0, intervalsNeeded)
	for i := 1; i < len(last); i++ {
		intervals = append(intervals, last[i].Sub(last[i-1]))
	}
	sort.Slice(intervals, func(i, j int) bool { return intervals[i] < intervals[j] })
	if intervals[len(intervals)-1]-intervals[0] > Agreement {
		return Forecast{Reason: ReasonIrregular}
	}
	interval := intervals[len(intervals)/2] // the median of the three
	if interval < MinInterval {
		return Forecast{Reason: ReasonTooFrequent}
	}
	next := boots[len(boots)-1].Add(interval)
	if !next.After(in.Now) {
		return Forecast{Reason: ReasonOverdue}
	}
	return Forecast{Known: true, Next: next.UTC(), Source: SourceBoots, Interval: interval}
}

// distinctBoots sorts the boots oldest first, drops the ones in the future and merges starts that
// are the same boot recorded twice.
func distinctBoots(boots []time.Time, now time.Time) []time.Time {
	sorted := make([]time.Time, 0, len(boots))
	for _, b := range boots {
		if !b.IsZero() && !b.After(now) {
			sorted = append(sorted, b)
		}
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Before(sorted[j]) })
	var out []time.Time
	for _, b := range sorted {
		if len(out) > 0 && b.Sub(out[len(out)-1]) < sameBoot {
			continue
		}
		out = append(out, b)
	}
	return out
}

// Window is when an order may be staged for one restart: from Opens (inclusive) to Closes (exclusive).
type Window struct{ Opens, Closes time.Time }

// WindowFor is the staging window of a restart expected at next.
func WindowFor(next time.Time) Window {
	return Window{Opens: next.Add(-WindowOpens), Closes: next.Add(-WindowCloses)}
}

// Contains reports whether at is inside the window.
func (w Window) Contains(at time.Time) bool {
	return !at.Before(w.Opens) && at.Before(w.Closes)
}

// OrderBy is the latest moment an order can still be placed for the forecast's restart (the end of
// its staging window), or nil when the restart is unknown or that moment has passed.
func OrderBy(f Forecast, now time.Time) *time.Time {
	if !f.Known {
		return nil
	}
	closes := WindowFor(f.Next).Closes
	if !closes.After(now) {
		return nil
	}
	return &closes
}
