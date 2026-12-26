//go:build integration

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yourname/dayz-killfeed/internal/autopilot"
	competitiveevents "github.com/yourname/dayz-killfeed/internal/events"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Phase 2.1, section 9: what the Phase 2 files left to two workers running together. Each worker
// is its own App value with nothing in memory; they share PostgreSQL, the fake Discord and the
// fake clock.

// s9Together runs fn on every worker at the same time and waits for all of them.
func s9Together(workers []*App, fn func(a *App)) {
	var wg sync.WaitGroup
	for _, a := range workers {
		if a == nil {
			continue
		}
		wg.Add(1)
		go func(a *App) { defer wg.Done(); fn(a) }(a)
	}
	wg.Wait()
}

// --- Off, then seven days of Observe, on two workers ----------------------------------------------------------------

// A fresh installation with two bot processes running the whole time: Off, then seven days of
// Observe in which both processes tick in the same instant every five minutes, run the event
// announcer and the completion publisher's recovery, one process is down for twenty minutes and
// comes back as a new one, both are replaced once, the clocks go forward, readings go stale and
// missing, and at the end the machine's clock is set back and far forward. Nothing public is
// posted, no panel appears, no economy, game or enforcement table is written. The one write is
// the time of the last look.
func TestS9TwoWorkersOffThenSevenObserveDays(t *testing.T) {
	w := newPH16World(t)
	ctx := context.Background()
	inst := w.f.InstallationID
	w.setEvidence(ph16WeekEvidence(w.loc))
	_, tr := w.s9Announcer()
	w.s9GuardCompletions()
	start := w.at(ph16WeekStart)
	state := func() string {
		sends, edits := w.fake.counts()
		return fmt.Sprintf("sends=%d edits=%d reads=%d events=%d effects=%d proposals=%d panels=%d decisions=%d cards=%d", sends, edits, w.fake.reads, w.events(),
			w.rowsFor("autopilot_effects"), w.rowsFor("autopilot_proposals"), w.rowsFor("autopilot_panels"),
			w.count(`SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1 AND kind<>'CONTROL'`, inst), tr.requests())
	}
	const nothing = "sends=0 edits=0 reads=0 events=0 effects=0 proposals=0 panels=0 decisions=0 cards=0"
	var evaluations atomic.Int64
	round := func(now time.Time, workers ...*App) {
		w.setNow(now)
		s9Together(workers, func(a *App) {
			a.autopilotTick(ctx, now)
			evaluations.Add(1)
			a.publishEventAnnouncements(ctx, w.guildID, now)
			if err := a.CompletionPublisher.RecoverPending(ctx, w.guildID); err != nil {
				t.Errorf("completion recovery: %v", err)
			}
		})
	}

	// Off.
	c := ap2Begin(t, w, "two workers: fresh installation")
	one, two := w.s9Worker(), w.s9Worker()
	track := ph16TrackWrites(t, w.a.DB.Pool)
	round(start, one, two)
	s9Together([]*App{one, two}, func(a *App) { a.autopilotEvaluate(ctx, w.target(), start) })
	offWrites := track.changed()
	if len(offWrites) != 0 || len(w.calls.since(0)) != 0 || w.rowsFor("autopilot_policies") != 0 || tr.requests() != 0 {
		t.Fatalf("Off writes nothing and calls nothing on either worker: wrote %v, called %v, announcer requests %d", offWrites, w.calls.since(0), tr.requests())
	}
	ap2WriteRow(t, []string{fmt.Sprintf("sim-%d %s", inst, c.label), start.In(w.loc).Format("2006-01-02 15:04 MST"), "OFF", "two workers: a tick each and a direct evaluation each, while Off", "none",
		nothing, state(), "", "discord sends +0, edits +0, events +0", "MODE_OFF: the worker does not load the installation", "none"})

	// The owner's two writes, then the week.
	w.savePolicy(ph16WeekPolicy())
	w.mode("OBSERVE")
	before := w.policyRow()
	track = ph16TrackWrites(t, w.a.DB.Pool)
	callsMark := w.calls.len()
	evaluations.Store(0)
	days, restarts, wasDown := 0, 0, false
	for now := start; now.Before(start.Add(7 * 24 * time.Hour)); now = now.Add(ph16Step) {
		l := now.In(w.loc)
		switch {
		case ph16BotDown(l):
			// The first process is down; the second carries on alone.
			wasDown = true
			round(now, two)
		case wasDown:
			one, wasDown = w.s9Worker(), false
			restarts++
			round(now, one, two)
		case l.Day() == 9 && l.Format("15:04") == "12:00":
			// A deployment: both processes are replaced.
			one, two = w.s9Worker(), w.s9Worker()
			restarts += 2
			round(now, one, two)
		default:
			round(now, one, two)
		}
		if l.Format("15:04") == "23:55" {
			days++
			note := ap2DayNotes[l.Day()]
			switch l.Day() {
			case 9:
				note += "; both processes replaced at 12:00"
			case 10:
				note = "one process is down 08:50-09:10 and comes back as a new one; the other carries on"
			}
			c.observed("day "+l.Format("Mon 2 Jan"), "OBSERVE on two workers; "+note, nothing, state(), "none: Observe shows, it does not act")
		}
	}
	if days != 7 || restarts != 3 {
		t.Fatalf("fixture: seven local days must roll over and three processes must be replaced, got %d days, %d replacements", days, restarts)
	}
	// The machine's clock is set back two and a half days, and then eight days forward.
	for _, at := range []string{"2026-03-09 12:00", "2026-03-09 12:05", "2026-03-20 09:05", "2026-03-20 09:10", "2026-03-20 19:05"} {
		round(w.at(at), one, two)
	}
	c.observed("clock set back 2.5 days, then forward 8 days", "OBSERVE on two workers; wall clock changed under both", nothing, state(), "none")
	weekWrites := track.changed()

	if got := state(); got != nothing {
		t.Fatalf("Observe must send, edit, read, start, claim, propose, post and decide nothing, on any worker: %s", got)
	}
	for _, line := range w.calls.since(callsMark) {
		if !strings.HasPrefix(line, "private ") {
			t.Fatalf("unexpected outside call in Observe: %s", line)
		}
	}
	tables := ph16Tables(weekWrites)
	if len(tables) != 1 || tables[0] != "autopilot_policies" {
		t.Fatalf("seven days of Observe on two workers may write autopilot_policies only (no game, wallet, case, ban, shop, event, panel or announcement table), wrote %v", weekWrites)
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
	ap2Evidence(t, "S9-observe-week-two-workers-permitted-writes.txt", fmt.Sprintf(`Permitted writes of a fresh Observe installation served by two bot processes, measured by TestS9TwoWorkersOffThenSevenObserveDays.
Run at %s against the disposable local database. Every table of the schema was watched (row versions before and after).
Discord is a fake; the event announcer and the completion publisher run against an in-process transport.

Off (both processes: one tick and one direct evaluation each, the announcer, the completion recovery):
  tables written: %d; outside calls: 0; announcer requests: 0; autopilot rows for the installation: 0.

Seven days of Observe. Every five minutes both processes tick in the same instant, run the event announcer and the
completion publisher's recovery (%d process-rounds in all). During the week: stale player count, maintenance, no
reading, a scheduled game restart, the clocks going forward, one process down for twenty minutes and replaced, both
processes replaced once (%d replacements), seven midnights; then the wall clock set back 2.5 days and forward 8 days.
  tables written:   %s
  columns changed:  autopilot_policies.%s  (one row: this installation's)
  outside calls:    only the read-only question "is the chosen channel private" (%d of them); no send, edit or message read
  announcer:        %d requests (no card of any kind)
  state at the end: %s

Not written at all: every other table, including events, completion announcements, wallets and ledgers, cases and
bans, shop, panels, proposals, effects, activity and the audit log.
`, time.Now().UTC().Format(time.RFC3339), len(offWrites), evaluations.Load(), restarts, strings.Join(names, "; "), strings.Join(cols, ", "),
		ph16Count(w.calls.since(callsMark), "private "), tr.requests(), state()))
}

// --- the one transition edit of an existing panel, on two workers ----------------------------------------------------

// s9Row writes one decision-log row for a count the test judges itself (a range, not one value).
func s9Row(c *ap2Case, subject, gate, expected, actual, uncertainty string, ok bool) {
	c.t.Helper()
	w := c.w
	st := w.target().State
	mode := st.Mode
	if st.Paused {
		mode += " (paused)"
	}
	var writes []string
	now := w.ap2Counts()
	for tbl, n := range now {
		if d := n - c.rows[tbl]; d != 0 {
			writes = append(writes, fmt.Sprintf("%s %+d", tbl, d))
		}
	}
	sort.Strings(writes)
	sends, edits := w.fake.counts()
	effects := fmt.Sprintf("discord sends %+d, edits %+d, events %+d", sends-c.sends, edits-c.edits, now["competitive_events"]-c.rows["competitive_events"])
	ap2WriteRow(c.t, []string{fmt.Sprintf("sim-%d %s", w.f.InstallationID, c.label), w.clock().In(w.loc).Format("2006-01-02 15:04 MST"), mode, gate, "not an effect claim: " + subject,
		expected, actual, strings.Join(writes, "; "), effects, "", uncertainty})
	if !ok {
		c.t.Errorf("%s / %s / %s: expected %s, got %s", c.label, subject, gate, expected, actual)
	}
}

// The owner switches to Observe with a control panel already posted. The request that makes the
// switch edits the panel once; two workers ticking together afterwards leave it alone.
func TestS9PanelTransitionEditOnTwoWorkers(t *testing.T) {
	ctx := context.Background()
	t.Run("the switch edits once; two workers then leave the panel alone", func(t *testing.T) {
		w := newPH16World(t)
		panel := w.posted()
		wantEdit := "edit " + panel.ChannelID + " " + panel.MessageID
		workers := []*App{w.worker(), w.worker()}
		c := ap2Begin(t, w, "panel transition edit on two workers: edited by the switch")
		mark := w.calls.len()
		w.mode("OBSERVE")
		for i := 0; i < 8; i++ {
			w.setEvidence(apHealthy(3 + (i*7)%40))
			w.setNow(w.clock().Add(time.Minute))
			now := w.clock()
			s9Together(workers, func(a *App) { a.autopilotEvaluate(ctx, w.target(), now) })
		}
		calls := w.calls.since(mark)
		c.observed("panel:"+panel.MessageID, "switch to OBSERVE, then two workers evaluate together for eight minutes", "panel edits=1 sends=0",
			fmt.Sprintf("panel edits=%d sends=%d", ph16Count(calls, wantEdit), ph16Count(calls, "send ")), "none")
		if ph16Count(calls, "edit ") != ph16Count(calls, wantEdit) {
			t.Fatalf("no other message is edited: %v", calls)
		}
		if titles := w.fake.titles(panel.ChannelID); len(titles) != 1 || !strings.Contains(titles[0], "Observe") {
			t.Errorf("the one panel shows Observe: %v", titles)
		}
	})

	// The switch was stored, but the process that served it ended before it edited the panel.
	// Two workers then reach the edit in the same instant: each has read "not edited yet" before
	// either edits. The edit is not claimed (it is idempotent: the same content into the same
	// owned message), so each of them may make it. It is never a new message, and it stops there.
	t.Run("the switch did not edit; two workers reach the edit in the same instant", func(t *testing.T) {
		w := newPH16World(t)
		panel := w.posted()
		wantEdit := "edit " + panel.ChannelID + " " + panel.MessageID
		if _, err := w.a.Autopilot.SetMode(ctx, w.f.InstallationID, autopilot.ModeObserve, "tester", w.clock()); err != nil {
			t.Fatal(err)
		}
		// Both workers are held at the privacy question, which is asked after the panel row was read.
		private := w.a.autopilotHooks.private
		var armed atomic.Bool
		var arrived atomic.Int32
		both := make(chan struct{})
		w.a.autopilotHooks.private = func(ctx context.Context, g, ch string) (autopilot.Tri, string) {
			state, detail := private(ctx, g, ch)
			if armed.Load() {
				if arrived.Add(1) == 2 {
					close(both)
				}
				select {
				case <-both:
				case <-time.After(10 * time.Second):
				}
			}
			return state, detail
		}
		workers := []*App{w.worker(), w.worker()}
		c := ap2Begin(t, w, "panel transition edit on two workers: same instant")
		mark := w.calls.len()
		w.setNow(w.clock().Add(time.Minute))
		now := w.clock()
		armed.Store(true)
		s9Together(workers, func(a *App) { a.autopilotEvaluate(ctx, w.target(), now) })
		armed.Store(false)
		if arrived.Load() != 2 {
			t.Fatalf("fixture: both workers must reach the privacy question of the edit, %d did", arrived.Load())
		}
		first := ph16Count(w.calls.since(mark), wantEdit)
		for i := 0; i < 8; i++ {
			w.setEvidence(apHealthy(3 + (i*7)%40))
			w.setNow(w.clock().Add(time.Minute))
			now := w.clock()
			s9Together(workers, func(a *App) { a.autopilotEvaluate(ctx, w.target(), now) })
		}
		calls := w.calls.since(mark)
		total, sends := ph16Count(calls, wantEdit), ph16Count(calls, "send ")
		ok := first >= 1 && first <= 2 && total == first && sends == 0 && ph16Count(calls, "edit ") == total && w.fake.delivered(panel.ChannelID) == 1
		s9Row(c, "panel:"+panel.MessageID, "mode stored as OBSERVE without the request's edit; two workers reach the edit together, then eight more minutes",
			"panel edits=1 or 2 (one per worker at most, same message, same content) sends=0 later edits=0",
			fmt.Sprintf("panel edits=%d sends=%d later edits=%d messages in the channel=%d", first, sends, total-first, w.fake.delivered(panel.ChannelID)),
			"the edit is not claimed: two workers in the same instant may each make it; it is idempotent", ok)
		if titles := w.fake.titles(panel.ChannelID); len(titles) != 1 || !strings.Contains(titles[0], "Observe") {
			t.Errorf("the one panel shows Observe: %v", titles)
		}
		t.Logf("two workers in the same instant made %d edit request(s) of the one panel message", first)
	})
}

// An edit of the panel that gets no answer is not recorded as made: the panel row keeps its old
// edit time, the next evaluation makes the edit again, and after the answer it stops. No new
// message is ever posted for it.
func TestS9UnansweredPanelEditIsNotRecordedAsMade(t *testing.T) {
	ctx := context.Background()
	w := newPH16World(t)
	panel := w.posted()
	wantEdit := "edit " + panel.ChannelID + " " + panel.MessageID
	var n atomic.Int32
	w.fake.editErr = func() error {
		if n.Add(1) == 1 {
			return context.DeadlineExceeded
		}
		return nil
	}
	c := ap2Begin(t, w, "panel transition edit: no answer")
	mark := w.calls.len()
	w.mode("OBSERVE")
	row, err := w.a.Autopilot.Panel(ctx, w.f.InstallationID)
	if err != nil {
		t.Fatal(err)
	}
	unchanged := row.LastEditedAt != nil && panel.LastEditedAt != nil && row.LastEditedAt.Equal(*panel.LastEditedAt) && row.ContentHash == panel.ContentHash
	c.observed("panel:"+panel.MessageID, "switch to OBSERVE; Discord does not answer the edit", "edit requests=1 recorded as edited=false",
		fmt.Sprintf("edit requests=%d recorded as edited=%v", ph16Count(w.calls.since(mark), wantEdit), !unchanged), "unknown whether the edit arrived; nothing is recorded")
	w.churn(1)
	c.observed("panel:"+panel.MessageID, "next evaluation in OBSERVE: the edit is made again and answered", "edit requests=2",
		fmt.Sprintf("edit requests=%d", ph16Count(w.calls.since(mark), wantEdit)), "none")
	w.churn(5)
	calls := w.calls.since(mark)
	c.observed("panel:"+panel.MessageID, "five more evaluations in OBSERVE", "edit requests=2 sends=0",
		fmt.Sprintf("edit requests=%d sends=%d", ph16Count(calls, wantEdit), ph16Count(calls, "send ")), "none")
	if titles := w.fake.titles(panel.ChannelID); len(titles) != 1 || !strings.Contains(titles[0], "Observe") {
		t.Errorf("the one panel shows Observe: %v", titles)
	}
}

// --- a stalled worker on the event path -----------------------------------------------------------------------------

// A worker freezes between its claim and its last look for longer than the lease. A second
// worker takes the occurrence over. Whenever the first one wakes, one event exists and the
// outcome is recorded once, by the worker that holds the claim.
func TestS9StalledEventWriterCannotStartASecondEvent(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// early: the first worker wakes while the occurrence waits for its retry, before the
		// second worker has started the event.
		early bool
	}{{"wakes while the occurrence waits for its retry", true}, {"wakes after the replacement started the event", false}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPH16World(t)
			w.savePolicy(eventPolicy(true))
			w.mode("AUTOPILOT")
			now := w.at("2026-03-13 19:02")
			c := ap2Begin(t, w, "stalled worker: event, "+tc.name)
			stalled, replacement := w.worker(), w.worker()
			asleep, wake, stalledDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
			stalled.autopilotHooks.beforeDispatch = func(autopilot.Action, string) { close(asleep); <-wake }
			target := w.target()
			go func() { defer close(stalledDone); stalled.autopilotEvaluate(ctx, target, now) }()
			ap2Recv(t, asleep, "the first worker to hold its claim")
			replacement.autopilotEvaluate(ctx, w.target(), w.at("2026-03-13 19:04"))
			c.row(ap2EventKey, "worker 1 frozen holding the claim; worker 2 inside the lease", repository.EffectClaimed, "unknown until the lease ends")
			if w.events() != 0 {
				t.Fatalf("nothing is started while the lease runs, %d events", w.events())
			}
			replacement.autopilotEvaluate(ctx, w.target(), w.at("2026-03-13 19:06"))
			c.row(ap2EventKey, "lease over; worker 2 looked for the event and found none", repository.EffectRetry, "none: read and confirmed absent")
			if tc.early {
				close(wake)
				ap2Recv(t, stalledDone, "the first worker to finish")
				c.row(ap2EventKey, "worker 1 wakes; its claim is no longer the one in force", repository.EffectRetry, "none")
				if w.events() != 0 {
					t.Fatalf("the worker that lost its claim starts nothing, %d events", w.events())
				}
			}
			replacement.autopilotEvaluate(ctx, w.target(), w.at("2026-03-13 19:07"))
			c.row(ap2EventKey, "worker 2 starts the event on the second attempt", repository.EffectDone, "none")
			if !tc.early {
				close(wake)
				ap2Recv(t, stalledDone, "the first worker to finish")
				c.row(ap2EventKey, "worker 1 wakes after the event exists; it writes nothing", repository.EffectDone, "none")
			}
			if n := w.events(); n != 1 {
				t.Fatalf("exactly one event exists, got %d", n)
			}
			if n := w.count(`SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1 AND business_key=$2 AND kind='OUTCOME'`, w.f.InstallationID, ap2EventKey); n != 1 {
				t.Fatalf("the outcome is recorded once, by the worker that holds the claim, got %d lines", n)
			}
			if got := w.str(`SELECT attempts::text FROM autopilot_effects WHERE installation_id=$1 AND business_key=$2`, w.f.InstallationID, ap2EventKey); got != "2" {
				t.Fatalf("the event was started on the replacement's attempt (2), row says %s", got)
			}
		})
	}
}

// --- an event write with no answer ----------------------------------------------------------------------------------

// The write that starts an event gets no answer (the worker's time runs out while the database
// is still working on it). The occurrence is recorded as unknown, not as failed and not as
// cancelled. A second worker leaves it alone while the first could still be running, then looks
// for the event: found means done, once; not found means one more attempt.
func TestS9EventWriteWithNoAnswerIsUnknownUntilLookedFor(t *testing.T) {
	for _, tc := range []struct {
		name   string
		landed bool
	}{{"the write had not happened", false}, {"the write had happened", true}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPH16World(t)
			w.savePolicy(eventPolicy(true))
			w.mode("AUTOPILOT")
			now := w.at("2026-03-13 19:02")
			inst := w.f.InstallationID
			c := ap2Begin(t, w, "event write with no answer: "+tc.name)
			slow, replacement := w.worker(), w.worker()
			// The table is locked against writes from the moment the worker is about to write, so
			// its own write waits; the worker's time is then ended by the test.
			var lock pgx.Tx
			slow.autopilotHooks.beforeEventCreate = func(key string) {
				bg := context.Background()
				if tc.landed {
					// The row a lost answer would have confirmed.
					tpl, _ := competitiveevents.TemplateByKey("KILL_FRENZY")
					start, end := now, now.Add(time.Hour)
					valid, err := competitiveevents.ValidatePlan(tpl.Type, tpl.Name, tpl.Description, tpl.Config, nil, end, [3]int{0, 0, 0}, start)
					if err != nil {
						t.Errorf("fixture: %v", err)
						return
					}
					cfg, _ := json.Marshal(valid.Config)
					if _, err := w.a.Events.CreateOwnerEvent(bg, w.guildID, repository.CompetitiveEvent{Type: valid.Type, Name: valid.Name, Description: valid.Description,
						Status: competitiveevents.StatusActive, StartsAt: &valid.StartsAt, EndsAt: &valid.EndsAt, Config: cfg}, tpl.Key, true, [3]int{0, 0, 0}, autopilotCreator(inst, key)); err != nil {
						t.Errorf("fixture: %v", err)
						return
					}
				}
				tx, err := w.a.DB.Pool.Begin(bg)
				if err != nil {
					t.Errorf("fixture: %v", err)
					return
				}
				if _, err := tx.Exec(bg, `LOCK TABLE competitive_events IN SHARE ROW EXCLUSIVE MODE`); err != nil {
					t.Errorf("fixture: %v", err)
				}
				lock = tx
			}
			short, timeUp := context.WithCancel(context.Background())
			defer timeUp()
			slowDone := make(chan struct{})
			target := w.target()
			go func() { defer close(slowDone); slow.autopilotEvaluate(short, target, now) }()
			ap2Wait(t, "the worker's event write to be waiting on the table", func() bool {
				select {
				case <-slowDone:
					return true
				default:
				}
				return w.count(`SELECT COUNT(*) FROM pg_locks WHERE locktype='relation' AND relation='competitive_events'::regclass AND NOT granted`) > 0
			})
			timeUp()
			ap2Recv(t, slowDone, "the first worker to finish")
			if lock == nil {
				t.Fatal("fixture: the worker never reached its event write")
			}
			_ = lock.Rollback(context.Background())
			c.row(ap2EventKey, "worker 1's event write was cut off with no answer", repository.EffectReview, "outcome unknown: the write had no answer")
			if n := w.count(`SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1 AND business_key=$2 AND outcome='UNKNOWN'`, inst, ap2EventKey); n != 1 {
				t.Fatalf("the timeline says the outcome is unknown, once: %d lines", n)
			}
			if n := w.count(`SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1 AND business_key=$2 AND outcome IN ('FAILED','CANCELLED','DONE')`, inst, ap2EventKey); n != 0 {
				t.Fatalf("an unanswered write is not reported as failed, cancelled or done: %d lines", n)
			}
			want := 0
			if tc.landed {
				want = 1
			}
			if tc.landed {
				// Found by its creator mark: done, and never started again.
				replacement.autopilotEvaluate(context.Background(), w.target(), w.at("2026-03-13 19:03"))
				c.row(ap2EventKey, "worker 2 looked for the event and found it", repository.EffectDone, "none: found by its creator mark")
			} else {
				replacement.autopilotEvaluate(context.Background(), w.target(), w.at("2026-03-13 19:02"))
				c.row(ap2EventKey, "worker 2, while worker 1 could still be running: not found is not yet proof", repository.EffectReview, "unknown until the sender's time has passed")
				if w.events() != want {
					t.Fatalf("nothing is started while the first write could still land, %d events", w.events())
				}
				replacement.autopilotEvaluate(context.Background(), w.target(), w.at("2026-03-13 19:04"))
				c.row(ap2EventKey, "worker 2 after the sender's time: confirmed absent", repository.EffectRetry, "none: read and confirmed absent")
				replacement.autopilotEvaluate(context.Background(), w.target(), w.at("2026-03-13 19:05"))
				c.row(ap2EventKey, "worker 2 starts the event on the second attempt", repository.EffectDone, "none")
			}
			for _, at := range []string{"2026-03-13 19:08", "2026-03-13 19:15", "2026-03-13 19:29"} {
				replacement.autopilotEvaluate(context.Background(), w.target(), w.at(at))
			}
			if n := w.events(); n != 1 {
				t.Fatalf("exactly one event exists at the end, got %d", n)
			}
		})
	}
}

// --- the owner's change is served by one worker while the other holds a claim ----------------------------------------

// One worker has claimed the briefing and is about to send it. The owner's request (a mode
// change, a pause, a settings save) is served by the other worker, through the real API
// handlers. The first worker reads everything again before its request and sends nothing.
func TestS9OwnerChangeServedByTheOtherWorkerStopsAClaimedEffect(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		do   func(w *ph16World)
	}{
		{"mode switched to Observe", func(w *ph16World) { w.mode("OBSERVE") }},
		{"mode switched to Off", func(w *ph16World) { w.mode("OFF") }},
		{"paused", func(w *ph16World) { w.pause(false) }},
		{"settings saved again (new revision)", func(w *ph16World) { w.savePolicy(briefingPolicy(true)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPH16World(t)
			d := w.ap2Hold()
			w.savePolicy(briefingPolicy(true))
			w.mode("AUTOPILOT")
			now := w.at("2026-03-13 09:05")
			c := ap2Begin(t, w, "two workers: owner change on the other worker, "+tc.name)
			ticking := w.worker()
			var fired atomic.Bool
			ticking.autopilotHooks.beforeDispatch = func(autopilot.Action, string) {
				if fired.CompareAndSwap(false, true) {
					tc.do(w) // served by the other process (w.a), not by the one holding the claim
				}
			}
			ticking.autopilotEvaluate(ctx, w.target(), now)
			if !fired.Load() {
				t.Fatal("fixture: the ticking worker never claimed the briefing")
			}
			c.row(ph16BriefingKey, tc.name+" by the other worker between this worker's claim and its request", repository.EffectCancelled, "none: nothing had left")
			for _, at := range []string{"2026-03-13 09:06", "2026-03-13 09:10"} {
				ticking.autopilotEvaluate(ctx, w.target(), w.at(at))
			}
			if n := d.requests.Load(); n != 0 || w.fake.delivered(apStaffChannel) != 0 {
				t.Fatalf("nothing is sent, then or later: %d requests, %d messages", n, w.fake.delivered(apStaffChannel))
			}
			if got := w.effect(ph16BriefingKey); got != repository.EffectCancelled {
				t.Fatalf("a cancelled effect is not replayed: %s", got)
			}
		})
	}
}
