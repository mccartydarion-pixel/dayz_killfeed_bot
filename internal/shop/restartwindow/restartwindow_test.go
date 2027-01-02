package restartwindow

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

func at(minutes int) time.Time { return t0.Add(time.Duration(minutes) * time.Minute) }

func TestPredict(t *testing.T) {
	sched := func(m int) *time.Time { v := at(m); return &v }
	regular := []time.Time{at(-720), at(-480), at(-240), at(0)} // every four hours, the last at t0
	for _, tc := range []struct {
		name    string
		in      Input
		known   bool
		next    time.Time
		source  string
		reason  string
		skipped int
	}{
		{name: "a stored schedule in the future wins", in: Input{Now: at(10), Scheduled: sched(90), Boots: regular}, known: true, next: at(90), source: SourceSchedule},
		{name: "a stored schedule alone is enough", in: Input{Now: at(10), Scheduled: sched(90)}, known: true, next: at(90), source: SourceSchedule},
		{name: "a stored schedule in the past is ignored", in: Input{Now: at(10), Scheduled: sched(-5), Boots: regular}, known: true, next: at(240), source: SourceBoots},
		{name: "a stored schedule at exactly now is ignored", in: Input{Now: at(10), Scheduled: sched(10)}, reason: ReasonTooFewBoots},
		{name: "four regular boots", in: Input{Now: at(100), Boots: regular}, known: true, next: at(240), source: SourceBoots},
		{name: "the order of the boots does not matter", in: Input{Now: at(100), Boots: []time.Time{at(0), at(-480), at(-720), at(-240)}}, known: true, next: at(240), source: SourceBoots},
		{name: "no boots", in: Input{Now: at(100)}, reason: ReasonTooFewBoots},
		{name: "three boots are two intervals", in: Input{Now: at(100), Boots: regular[1:]}, reason: ReasonTooFewBoots},
		{name: "intervals within ten minutes agree", in: Input{Now: at(100), Boots: []time.Time{at(-725), at(-480), at(-236), at(0)}}, known: true, next: at(244), source: SourceBoots},
		{name: "intervals eleven minutes apart do not", in: Input{Now: at(100), Boots: []time.Time{at(-731), at(-480), at(-240), at(0)}}, reason: ReasonIrregular},
		{name: "only the last three intervals count", in: Input{Now: at(100), Boots: []time.Time{at(-2000), at(-720), at(-480), at(-240), at(0)}}, known: true, next: at(240), source: SourceBoots},
		{name: "an extra restart is left out once the next boot is back on time", in: Input{Now: at(100), Boots: []time.Time{at(-720), at(-480), at(-240), at(-100), at(0)}}, known: true, next: at(240), source: SourceBoots, skipped: 1},
		{name: "right after an extra restart nothing is known", in: Input{Now: at(-50), Boots: []time.Time{at(-960), at(-720), at(-480), at(-240), at(-100)}}, reason: ReasonIrregular},
		{name: "two extra restarts are too many", in: Input{Now: at(100), Boots: []time.Time{at(-720), at(-480), at(-400), at(-240), at(-100), at(0)}}, reason: ReasonIrregular},
		{name: "an extra restart does not stand in for a missing boot", in: Input{Now: at(100), Boots: []time.Time{at(-480), at(-240), at(-100), at(0)}}, reason: ReasonIrregular},
		{name: "a skipped schedule still needs ten-minute agreement", in: Input{Now: at(100), Boots: []time.Time{at(-731), at(-480), at(-240), at(-100), at(0)}}, reason: ReasonIrregular},
		{name: "extras among half-hour restarts are still no schedule", in: Input{Now: at(10), Boots: []time.Time{at(-90), at(-60), at(-30), at(-10), at(0)}}, reason: ReasonIrregular},
		{name: "the plain rule wins over a longer fit", in: Input{Now: at(10), Boots: []time.Time{at(-360), at(-300), at(-240), at(-180), at(-120), at(-60), at(0)}}, known: true, next: at(60), source: SourceBoots},
		{name: "VENDETTA on 1 January: three-hour restarts and one by hand", in: Input{Now: at(60), Boots: []time.Time{at(-542), at(-358), at(-178), at(-50), at(0)}}, known: true, next: at(180), source: SourceBoots, skipped: 1},
		{name: "overdue after an extra restart", in: Input{Now: at(240), Boots: []time.Time{at(-720), at(-480), at(-240), at(-100), at(0)}}, reason: ReasonOverdue},
		{name: "one boot seen in two log files is one boot", in: Input{Now: at(100), Boots: []time.Time{at(-720), at(-719), at(-480), at(-240), at(-239), at(0), at(2)}}, known: true, next: at(240), source: SourceBoots},
		{name: "a boot in the future is not a boot", in: Input{Now: at(100), Boots: append([]time.Time{at(240)}, regular...)}, known: true, next: at(240), source: SourceBoots},
		{name: "restarts every half hour are not a schedule", in: Input{Now: at(10), Boots: []time.Time{at(-90), at(-60), at(-30), at(0)}}, reason: ReasonTooFrequent},
		{name: "the expected time has passed", in: Input{Now: at(241), Boots: regular}, reason: ReasonOverdue},
		{name: "the expected time is now", in: Input{Now: at(240), Boots: regular}, reason: ReasonOverdue},
	} {
		got := Predict(tc.in)
		if got.Known != tc.known || got.Reason != tc.reason || got.Source != tc.source || !got.Next.Equal(tc.next) || got.Skipped != tc.skipped {
			t.Errorf("%s: got %+v, want known=%v next=%v source=%q reason=%q", tc.name, got, tc.known, tc.next, tc.source, tc.reason)
		}
		if !got.Known && !got.Next.IsZero() {
			t.Errorf("%s: an unknown forecast names a time", tc.name)
		}
	}
}

// Predict is a function of its input only: the same facts give the same forecast, and it does not
// change the slice it is given.
func TestPredictIsPure(t *testing.T) {
	boots := []time.Time{at(0), at(-480), at(-720), at(-240)}
	in := Input{Now: at(100), Boots: boots}
	first := Predict(in)
	for i := 0; i < 5; i++ {
		if got := Predict(in); got != first {
			t.Fatalf("forecast changed: %+v then %+v", first, got)
		}
	}
	if !boots[0].Equal(at(0)) || !boots[1].Equal(at(-480)) || !boots[2].Equal(at(-720)) || !boots[3].Equal(at(-240)) {
		t.Fatal("Predict reordered its input")
	}
}

func TestWindow(t *testing.T) {
	next := at(240)
	w := WindowFor(next)
	if !w.Opens.Equal(at(215)) || !w.Closes.Equal(at(234)) {
		t.Fatalf("window %v .. %v, want 25 to 6 minutes before the restart", w.Opens, w.Closes)
	}
	for m, want := range map[int]bool{0: false, 214: false, 215: true, 220: true, 233: true, 234: false, 239: false, 240: false, 300: false} {
		if got := w.Contains(at(m)); got != want {
			t.Errorf("minute %d inside the window: %v, want %v", m, got, want)
		}
	}
	// The window closes more than the worker's three-minute rule before the restart.
	if next.Sub(w.Closes) <= 3*time.Minute {
		t.Fatal("the window closes too close to the restart")
	}
	// A position that was fresh when the window opened is not older than the window is long.
	if PositionMaxAge > WindowOpens {
		t.Fatal("a position may be older than the window is early")
	}
}

func TestOrderBy(t *testing.T) {
	known := Forecast{Known: true, Next: at(240)}
	if got := OrderBy(known, at(100)); got == nil || !got.Equal(at(234)) {
		t.Fatalf("order by %v, want the end of the staging window", got)
	}
	if got := OrderBy(known, at(234)); got != nil {
		t.Fatalf("order by %v after the window closed", got)
	}
	if got := OrderBy(Forecast{}, at(100)); got != nil {
		t.Fatalf("order by %v for an unknown restart", got)
	}
}
