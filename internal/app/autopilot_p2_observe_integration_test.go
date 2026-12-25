//go:build integration

package app

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/autopilot"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// ap2DayNotes says what the fixture week (ph16WeekEvidence, ph16BotDown) puts on each local day.
var ap2DayNotes = map[int]string{
	5:  "ordinary day",
	6:  "Friday: event rule and raid reminders scheduled",
	7:  "player count stale 02:00-04:00; maintenance 16:30-17:20",
	8:  "clocks go forward (02:00 becomes 03:00)",
	9:  "no reading of the server 02:00-04:00",
	10: "the bot is down 08:50-09:10 and comes back as a new process",
	11: "the game restarts on schedule 02:25-02:40",
}

// A fresh installation: Off, then seven days of Observe with stale evidence, a restart of the
// bot, a clock change, seven daily rollovers, and at the end the machine's own clock set back
// and then far forward. Nothing leaves, nothing that could later leave is stored, and the one
// thing Observe writes is the time of its last look.
func TestAP2OffThenSevenObserveDays(t *testing.T) {
	w := newPH16World(t)
	ctx := context.Background()
	inst := w.f.InstallationID
	w.setEvidence(ph16WeekEvidence(w.loc))
	start := w.at(ph16WeekStart)
	state := func() string {
		sends, edits := w.fake.counts()
		return fmt.Sprintf("sends=%d edits=%d reads=%d events=%d effects=%d proposals=%d panels=%d decisions=%d", sends, edits, w.fake.reads, w.events(),
			w.rowsFor("autopilot_effects"), w.rowsFor("autopilot_proposals"), w.rowsFor("autopilot_panels"),
			w.count(`SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1 AND kind<>'CONTROL'`, inst))
	}
	const nothing = "sends=0 edits=0 reads=0 events=0 effects=0 proposals=0 panels=0 decisions=0"

	// Off.
	c := ap2Begin(t, w, "observe pilot: fresh installation")
	track := ph16TrackWrites(t, w.a.DB.Pool)
	w.a.autopilotTick(ctx, start)
	w.a.autopilotEvaluate(ctx, w.target(), start)
	offWrites := track.changed()
	if len(offWrites) != 0 || len(w.calls.since(0)) != 0 || w.rowsFor("autopilot_policies") != 0 {
		t.Fatalf("Off writes nothing and calls nothing: wrote %v, called %v", offWrites, w.calls.since(0))
	}
	ap2WriteRow(t, []string{fmt.Sprintf("sim-%d %s", inst, c.label), start.In(w.loc).Format("2006-01-02 15:04 MST"), "OFF", "a tick and a direct evaluation while Off", "none",
		nothing, state(), "", "discord sends +0, edits +0, events +0", "", "none"})

	// The owner's two writes.
	w.savePolicy(ph16WeekPolicy())
	w.mode("OBSERVE")
	before := w.policyRow()
	track = ph16TrackWrites(t, w.a.DB.Pool)
	callsMark := w.calls.len()
	days := 0
	w.runWeek(func(now time.Time, restarted bool) {
		l := now.In(w.loc)
		if l.Format("15:04") != "23:55" {
			return
		}
		days++
		c.observed("day "+l.Format("Mon 2 Jan"), "OBSERVE; "+ap2DayNotes[l.Day()], nothing, state(), "none: Observe shows, it does not act")
	})
	if days != 7 {
		t.Fatalf("fixture: seven local days must roll over, got %d", days)
	}
	// The machine's clock is set back two and a half days, and then eight days forward.
	for _, at := range []string{"2026-03-09 12:00", "2026-03-09 12:05", "2026-03-20 09:05", "2026-03-20 09:10", "2026-03-20 19:05"} {
		w.evalAt(at)
	}
	c.observed("clock set back 2.5 days, then forward 8 days", "OBSERVE; wall clock changed under the worker", nothing, state(), "none")
	weekWrites := track.changed()
	delete(weekWrites, "app_users")
	delete(weekWrites, "user_sessions")

	if got := state(); got != nothing {
		t.Fatalf("Observe must send, edit, read, start, claim, propose, post and decide nothing: %s", got)
	}
	for _, line := range w.calls.since(callsMark) {
		if !strings.HasPrefix(line, "private ") {
			t.Fatalf("unexpected outside call in Observe: %s", line)
		}
	}
	// Every table of the database was watched. One changed.
	tables := ph16Tables(weekWrites)
	if len(tables) != 1 || tables[0] != "autopilot_policies" {
		t.Fatalf("seven days of Observe may write autopilot_policies only (no game, wallet, case, ban, shop, event or panel table), wrote %v", weekWrites)
	}
	cols := ph16ChangedColumns(before, w.policyRow())
	if len(cols) != 1 || cols[0] != "last_evaluated_at" {
		t.Fatalf("Observe may change last_evaluated_at only (and last_error when there is an error), changed %v", cols)
	}
	var names []string
	for tbl, how := range weekWrites {
		names = append(names, tbl+": "+how)
	}
	sort.Strings(names)
	ap2Evidence(t, "AP-observe-week-permitted-writes.txt", fmt.Sprintf(`Permitted writes of a fresh Observe installation, measured by TestAP2OffThenSevenObserveDays.
Run at %s against the disposable local database. Every table of the schema was watched (row versions before and after).

Off (one tick, one direct evaluation): tables written: %d; outside calls: 0; autopilot rows for the installation: 0.

Seven days of Observe, evaluated every five minutes (2,0xx evaluations; stale player count, maintenance, no reading,
a scheduled game restart, the clocks going forward, a restart of the bot, seven midnights), then the wall clock set
back 2.5 days and forward 8 days:
  tables written:   %s
  columns changed:  autopilot_policies.%s  (one row: this installation's)
  outside calls:    only the read-only question "is the chosen channel private" (%d of them); no send, edit or message read
  state at the end: %s

Not written at all: every other table, including events, wallets and ledgers, cases and bans, shop, panels,
proposals, effects, and the audit log.
`, time.Now().UTC().Format(time.RFC3339), len(offWrites), strings.Join(names, "; "), strings.Join(cols, ", "), ph16Count(w.calls.since(callsMark), "private "), state()))
}

// --- the one edit Observe and Paused may make: an existing private panel ---------------------------------------

// The edit of an existing control panel after a switch to Observe (or a pause) is the single
// Discord write those states make. What allows it is read again immediately before it: a stop,
// a billing pause, an installation that is no longer active, or a newer decision by the owner
// that lands while the channel's privacy is being checked holds the edit. It is made once, with
// current content, when the condition is gone.
func TestAP2PanelTransitionEditIsRevalidated(t *testing.T) {
	ctx := context.Background()
	type hold struct {
		name string
		do   func(w *ph16World)
		undo func(w *ph16World)
		// after is the panel title expected once the hold is lifted.
		after string
		// during is how many edits are expected while the condition lasts: none for a condition
		// that holds the edit, one for a newer decision of the owner, which is itself shown.
		during int
	}
	holds := []hold{
		{"emergency stop", func(w *ph16World) { _, _ = w.a.Autopilot.SetGlobalStop(ctx, true, "fixture stop", "tester", w.clock()) },
			func(w *ph16World) { _, _ = w.a.Autopilot.SetGlobalStop(ctx, false, "", "tester", w.clock()) }, "Observe", 0},
		{"service paused for billing", func(w *ph16World) {
			w.a.autopilotHooks.billingPaused = func(context.Context, repository.AutopilotTarget) (bool, error) { return true, nil }
		}, func(w *ph16World) { w.a.autopilotHooks.billingPaused = nil }, "Observe", 0},
		{"billing state unreadable", func(w *ph16World) {
			w.a.autopilotHooks.billingPaused = func(context.Context, repository.AutopilotTarget) (bool, error) {
				return false, errors.New("fixture: billing unavailable")
			}
		}, func(w *ph16World) { w.a.autopilotHooks.billingPaused = nil }, "Observe", 0},
		{"installation suspended", ap2Status(repository.InstallationSuspended), ap2Status(repository.InstallationReady), "Observe", 0},
		// The switch to Observe is overtaken by a pause: the panel is never edited to say
		// "Observe"; its one edit says "Paused".
		{"owner paused in the same moment", func(w *ph16World) { _, _ = w.a.Autopilot.SetPaused(ctx, w.f.InstallationID, true, "tester", w.clock()) }, func(*ph16World) {}, "Paused", 1},
	}
	for _, h := range holds {
		t.Run(h.name, func(t *testing.T) {
			w := newPH16World(t)
			panel := w.posted()
			wantEdit := "edit " + panel.ChannelID + " " + panel.MessageID
			c := ap2Begin(t, w, "panel transition edit: "+h.name)
			// The change lands while the privacy of the panel's channel is being checked for the edit.
			private := w.a.autopilotHooks.private
			var armed, fired atomic.Bool
			w.a.autopilotHooks.private = func(ctx context.Context, g, ch string) (autopilot.Tri, string) {
				state, detail := private(ctx, g, ch)
				if armed.Load() && fired.CompareAndSwap(false, true) {
					h.do(w)
				}
				return state, detail
			}
			mark := w.calls.len()
			armed.Store(true)
			w.mode("OBSERVE")
			w.churn(3)
			if !fired.Load() {
				t.Fatal("fixture: the privacy check before the edit never ran")
			}
			held := ph16Count(w.calls.since(mark), wantEdit)
			c.observed("panel:"+panel.MessageID, "switch to OBSERVE; "+h.name+" lands during the privacy check", fmt.Sprintf("panel edits=%d", h.during), fmt.Sprintf("panel edits=%d", held), "none")
			if n := ph16Count(w.calls.since(mark), "send "); n != 0 {
				t.Fatalf("no message may be sent: %v", w.calls.since(mark))
			}
			h.undo(w)
			w.churn(6)
			calls := w.calls.since(mark)
			total := ph16Count(calls, wantEdit)
			c.observed("panel:"+panel.MessageID, h.name+" ended; Observe re-reads and edits once", "panel edits=1", fmt.Sprintf("panel edits=%d", total), "none")
			if ph16Count(calls, "send ") != 0 || ph16Count(calls, "edit ") != total {
				t.Fatalf("the transition is one edit of the existing message and nothing else: %v", calls)
			}
			if titles := w.fake.titles(panel.ChannelID); len(titles) != 1 || !strings.Contains(titles[0], h.after) {
				t.Errorf("the panel must show the current state (%s) after its one edit: %v", h.after, titles)
			}
		})
	}
}
