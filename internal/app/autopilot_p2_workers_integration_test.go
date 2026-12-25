//go:build integration

package app

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/autopilot"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Two real workers on one database. Each worker is its own App value with nothing in memory
// (ph16World.worker): what they share is PostgreSQL, the fake Discord and the fake clock.

// ap2LockWaiters counts sessions of this database waiting for an advisory lock.
func (w *ph16World) ap2LockWaiters() int {
	return w.count(`SELECT COUNT(*) FROM pg_locks l JOIN pg_database d ON d.oid=l.database WHERE d.datname=current_database() AND l.locktype='advisory' AND NOT l.granted`)
}

// Two different recurring rules are due at the same instant, and the second worker reaches its
// decision exactly between the first worker's last read of the existing events and its write.
// One event starts; the other rule is skipped, naming the event in its way.
func TestAP2TwoRulesTwoWorkersNeverStartTwoEvents(t *testing.T) {
	ctx := context.Background()
	w := newPH16World(t)
	w.savePolicy(ph16TwoRules())
	w.mode("AUTOPILOT")
	now := w.at("2026-03-13 19:02")
	first, second := w.worker(), w.worker()
	t1, t2 := w.target(), w.target()
	c := ap2Begin(t, w, "two-workers: two rules, same window")
	done := make(chan struct{})
	var fired atomic.Bool
	first.autopilotHooks.beforeEventCreate = func(string) {
		if !fired.CompareAndSwap(false, true) {
			return
		}
		go func() { defer close(done); second.autopilotEvaluate(ctx, t2, now) }()
		// The second worker either runs to its end (nothing holds it back), or stops and waits
		// for the first one to finish starting its event.
		ap2Wait(t, "the second worker to finish or to wait its turn", func() bool {
			select {
			case <-done:
				return true
			default:
				return w.ap2LockWaiters() > 0
			}
		})
	}
	first.autopilotEvaluate(ctx, t1, now)
	if !fired.Load() {
		t.Fatal("fixture: the first worker never reached the event write")
	}
	ap2Recv(t, done, "the second worker to finish")
	c.row("event:alpha:2026-03-13", "worker 1 claims and starts rule alpha", repository.EffectDone, "none")
	c.row("event:bravo:2026-03-13", "worker 2 claims rule bravo between worker 1's last read and its write", repository.EffectSkipped, "none: read again under the lock")
	if n := w.events(); n != 1 {
		t.Fatalf("two rules for the same window start one event, got %d", n)
	}
	if n := w.count(`SELECT COUNT(*) FROM competitive_events a JOIN competitive_events b ON a.guild_id=b.guild_id AND a.id<b.id AND a.starts_at<b.ends_at AND b.starts_at<a.ends_at
 WHERE a.guild_id=$1 AND a.created_by_discord_user_id LIKE 'autopilot:%' AND b.created_by_discord_user_id LIKE 'autopilot:%'`, w.guildID); n != 0 {
		t.Fatalf("no two Autopilot events overlap, %d pairs do", n)
	}
	w.evalAt("2026-03-13 19:10")
	w.evalAt("2026-03-13 19:25")
	if n := w.events(); n != 1 {
		t.Fatalf("the skipped rule is not started later in its window, got %d events", n)
	}
}

// The same two rules with six workers released together, with no hook at all.
func TestAP2TwoRulesManyWorkersTogether(t *testing.T) {
	ctx := context.Background()
	for round := 0; round < 3; round++ {
		w := newPH16World(t)
		w.savePolicy(ph16TwoRules())
		w.mode("AUTOPILOT")
		now := w.at("2026-03-13 19:02")
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 6; i++ {
			wg.Add(1)
			worker, target := w.worker(), w.target()
			go func() { defer wg.Done(); <-start; worker.autopilotEvaluate(ctx, target, now) }()
		}
		close(start)
		wg.Wait()
		if n := w.events(); n != 1 {
			t.Fatalf("round %d: exactly one event may exist, got %d", round, n)
		}
		a, b := w.effect("event:alpha:2026-03-13"), w.effect("event:bravo:2026-03-13")
		if !(a == repository.EffectDone && b == repository.EffectSkipped) && !(a == repository.EffectSkipped && b == repository.EffectDone) {
			t.Fatalf("round %d: one rule runs and the other is skipped: alpha %s, bravo %s", round, a, b)
		}
	}
}

// A worker dies between its claim and its request. Its replacement sends nothing while the
// claim's lease runs, and after it reads the destination before it sends: one message.
func TestAP2ReplacementWorkerAfterACrashWaitsForTheLease(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		landed bool
	}{{"died before the request", false}, {"died after the message arrived", true}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPH16World(t)
			w.fake.now = w.clock
			d := w.ap2Hold()
			w.savePolicy(briefingPolicy(true))
			w.mode("AUTOPILOT")
			now := w.at("2026-03-13 09:05")
			c := ap2Begin(t, w, "crash: briefing, worker "+tc.name)
			dead := w.worker()
			if tc.landed {
				d.setOnSend(func(context.Context, bool, string) (bool, error) {
					d.setOnSend(nil)
					return true, context.Canceled // the message exists; the worker is gone before it hears
				})
				dead.autopilotHooks.beforeDispatch = nil
				// The process ends right after the request: its outcome is never written.
				if _, err := w.a.DB.Pool.Exec(ctx, `SELECT 1`); err != nil {
					t.Fatal(err)
				}
				dead.autopilotEvaluateSafely(ctx, w.target(), now)
				if _, err := w.a.DB.Pool.Exec(ctx, `UPDATE autopilot_effects SET status='CLAIMED',detail='' WHERE installation_id=$1 AND business_key=$2`, w.f.InstallationID, ph16BriefingKey); err != nil {
					t.Fatal(err)
				}
			} else {
				dead.autopilotHooks.beforeDispatch = func(autopilot.Action, string) { panic("fixture: the process dies here") }
				dead.autopilotEvaluateSafely(ctx, w.target(), now)
			}
			c.row(ph16BriefingKey, "worker died holding the claim", repository.EffectClaimed, "unknown until the lease ends: the dead worker may have sent")
			replacement := w.worker()
			for _, at := range []string{"2026-03-13 09:06", "2026-03-13 09:07"} {
				replacement.autopilotEvaluate(ctx, w.target(), w.at(at))
			}
			c.row(ph16BriefingKey, "replacement worker, inside the dead worker's lease", repository.EffectClaimed, "unknown until the lease ends")
			if n := d.requests.Load(); (tc.landed && n != 1) || (!tc.landed && n != 0) {
				t.Fatalf("the replacement sends nothing while the lease runs, %d requests", n)
			}
			for _, at := range []string{"2026-03-13 09:09", "2026-03-13 09:10", "2026-03-13 09:11"} {
				replacement.autopilotEvaluate(ctx, w.target(), w.at(at))
			}
			c.row(ph16BriefingKey, "replacement worker, after the lease: destination read first", repository.EffectDone, "none")
			if n := w.fake.delivered(apStaffChannel); n != 1 {
				t.Fatalf("exactly one briefing exists, got %d", n)
			}
			if n := d.requests.Load(); n != 1 {
				t.Fatalf("exactly one request was made in all, got %d", n)
			}
		})
	}
}

// A worker stalls between its claim and its request for longer than the lease (a frozen
// process, a long pause). A second worker takes the effect over and is in the middle of its own
// request when the first one wakes up. The first one must not send.
func TestAP2StalledWorkerCannotSendAfterItWasReplaced(t *testing.T) {
	ctx := context.Background()
	w := newPH16World(t)
	w.fake.now = w.clock
	d := w.ap2Hold()
	w.savePolicy(briefingPolicy(true))
	w.mode("AUTOPILOT")
	now := w.at("2026-03-13 09:05")
	c := ap2Begin(t, w, "stalled worker: briefing")
	stalled, replacement := w.worker(), w.worker()
	asleep, wake, stalledDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	stalled.autopilotHooks.beforeDispatch = func(autopilot.Action, string) { close(asleep); <-wake }
	target := w.target()
	go func() { defer close(stalledDone); stalled.autopilotEvaluate(ctx, target, now) }()
	ap2Recv(t, asleep, "the first worker to reach its send")
	// The lease passes. The replacement finds the claim stale, reads the destination, finds nothing.
	replacement.autopilotEvaluate(ctx, w.target(), w.at("2026-03-13 09:09"))
	c.row(ph16BriefingKey, "worker 1 asleep past its lease; worker 2 read the destination", repository.EffectRetry, "none: read and confirmed absent")
	// Its own request is now in flight.
	inFlight, release, replacementDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	d.setOnSend(func(context.Context, bool, string) (bool, error) {
		if first.CompareAndSwap(false, true) {
			close(inFlight)
			<-release
		}
		return true, nil
	})
	at := w.at("2026-03-13 09:10")
	target2 := w.target()
	go func() { defer close(replacementDone); replacement.autopilotEvaluate(ctx, target2, at) }()
	ap2Recv(t, inFlight, "the replacement's request to be in flight")
	close(wake)
	ap2Recv(t, stalledDone, "the stalled worker to finish")
	c.row(ph16BriefingKey, "worker 1 wakes while worker 2's request is in flight", repository.EffectClaimed, "worker 2's request is in flight")
	if n := d.requests.Load(); n != 1 {
		t.Fatalf("the stalled worker must not send once it has been replaced: %d requests", n)
	}
	close(release)
	ap2Recv(t, replacementDone, "the replacement to finish")
	c.row(ph16BriefingKey, "worker 2's request confirmed", repository.EffectDone, "none")
	if n, req := w.fake.delivered(apStaffChannel), d.requests.Load(); n != 1 || req != 1 {
		t.Fatalf("exactly one briefing from exactly one request, got %d messages from %d requests", n, req)
	}
	if n := w.count(`SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1 AND business_key=$2 AND outcome='DONE'`, w.f.InstallationID, ph16BriefingKey); n != 1 {
		t.Fatalf("the outcome is recorded once, by the worker that holds the claim, got %d lines", n)
	}
}

// A request is still on its way when its worker's time is up. The request ends with the
// worker's evaluation, so that by the time another worker may take the effect over nothing of
// the first claim can still arrive.
func TestAP2RequestInFlightEndsBeforeTheLeaseDoes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		landed bool
	}{{"the cut-off request never arrived", false}, {"the cut-off request had arrived", true}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPH16World(t)
			w.fake.now = w.clock
			d := w.ap2Hold()
			w.savePolicy(briefingPolicy(true))
			w.mode("AUTOPILOT")
			now := w.at("2026-03-13 09:05")
			c := ap2Begin(t, w, "in-flight at lease end: briefing, "+tc.name)
			slow, replacement := w.worker(), w.worker()
			inFlight, giveUp, slowDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var first atomic.Bool
			var unbounded atomic.Bool
			d.setOnSend(func(ctx context.Context, bound bool, _ string) (bool, error) {
				if !first.CompareAndSwap(false, true) {
					return true, nil
				}
				close(inFlight)
				if !bound {
					// Nothing ends this request: it arrives whenever the network lets it.
					unbounded.Store(true)
					<-giveUp
					return true, nil
				}
				<-ctx.Done()
				return tc.landed, ctx.Err()
			})
			// The evaluation's time (one minute in the bot) runs out here at the moment the test
			// chooses: once the request is in flight. A fixed short deadline would sometimes run
			// out before the request had even begun.
			short, timeUp := context.WithCancel(context.Background())
			defer timeUp()
			target := w.target()
			go func() { defer close(slowDone); slow.autopilotEvaluate(short, target, now) }()
			select {
			case <-inFlight:
			case <-slowDone:
				t.Fatal("fixture: the first worker finished without making its request")
			case <-time.After(30 * time.Second):
				t.Fatal("timed out after 30 s waiting for the first worker's request to be in flight")
			}
			timeUp()
			select {
			case <-slowDone:
			case <-time.After(3 * time.Second):
			}
			if !unbounded.Load() {
				c.row(ph16BriefingKey, "worker 1's request was cut off at the end of its evaluation", repository.EffectReview, "outcome unknown: the request was cut off")
			}
			// The lease ends; the replacement works on.
			for _, at := range []string{"2026-03-13 09:09", "2026-03-13 09:10", "2026-03-13 09:11"} {
				replacement.autopilotEvaluate(context.Background(), w.target(), w.at(at))
			}
			close(giveUp)
			ap2Recv(t, slowDone, "the first worker to finish")
			c.row(ph16BriefingKey, "worker 2 after the lease: destination read, then at most one send", repository.EffectDone, "none")
			if n := w.fake.delivered(apStaffChannel); n != 1 {
				t.Fatalf("exactly one briefing may exist, got %d (a request of the first claim arrived after the effect was taken over)", n)
			}
		})
	}
}

// A claim is timed from the moment it is made. A tick that has been busy with other
// installations for a while must not hand out a claim that already looks minutes old, or a
// second worker would treat it as abandoned while the first is still sending.
func TestAP2ClaimIsTimedFromWhenItIsMade(t *testing.T) {
	w := newPH16World(t)
	w.savePolicy(briefingPolicy(true))
	w.mode("AUTOPILOT")
	tickStarted := w.at("2026-03-13 09:05")
	target := w.target()
	reached := w.at("2026-03-13 09:12") // the tick reaches this installation seven minutes later
	w.a.autopilotEvaluate(context.Background(), target, tickStarted)
	var claimedAt time.Time
	if err := w.a.DB.Pool.QueryRow(context.Background(), `SELECT claimed_at FROM autopilot_effects WHERE installation_id=$1 AND business_key=$2`, w.f.InstallationID, ph16BriefingKey).Scan(&claimedAt); err != nil {
		t.Fatal(err)
	}
	if !claimedAt.Equal(reached) {
		t.Fatalf("the claim must carry the time it was made (%s), not the time the tick began: %s", reached.Format(time.RFC3339), claimedAt.UTC().Format(time.RFC3339))
	}
}

// No database transaction is open while Autopilot talks to Discord: not during a send, an
// edit, a read of the destination, the privacy question or the approver question.
func TestAP2NoTransactionIsOpenDuringDiscordCalls(t *testing.T) {
	ctx := context.Background()
	w := newPH16World(t)
	w.fake.now = w.clock
	d := w.ap2Hold()
	// A transaction that is held while the process does something else (a Discord call) is a
	// session that is "idle in transaction": begun, and waiting for its client. A single
	// statement that happens to be running at the same instant is not one, and is not counted.
	open := func() int {
		return w.count(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND state LIKE 'idle in transaction%'`)
	}
	// The check sees an open transaction when there is one.
	func() {
		tx, err := w.a.DB.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SELECT 1`); err != nil {
			t.Fatal(err)
		}
		if n := open(); n != 1 {
			t.Errorf("fixture: an open transaction must be visible to the check, saw %d", n)
		}
	}()
	if n := open(); n != 0 {
		t.Fatalf("fixture: no transaction is open before the scenario starts, saw %d", n)
	}

	var mu sync.Mutex
	calls, bad := map[string]int{}, []string{}
	check := func(what string) {
		n := open()
		mu.Lock()
		calls[what[:4]]++
		if n != 0 {
			bad = append(bad, what)
		}
		mu.Unlock()
	}
	// Control: a call made while the event-start lock's transaction is open is caught by the check.
	if started, err := w.a.Autopilot.WithEventLock(ctx, w.guildID, time.Second, func(context.Context) { check("ctrl inside the event lock") }); !started || err != nil {
		t.Fatalf("fixture: the event lock must be taken: %v %v", started, err)
	}
	mu.Lock()
	if len(bad) != 1 {
		t.Fatalf("fixture: a call inside a transaction must be caught by the check, caught %v", bad)
	}
	calls, bad = map[string]int{}, nil
	mu.Unlock()
	d.mu.Lock()
	d.onCall = check
	d.mu.Unlock()
	private := w.a.autopilotHooks.private
	w.a.autopilotHooks.private = func(ctx context.Context, g, ch string) (autopilot.Tri, string) {
		check("priv " + ch)
		return private(ctx, g, ch)
	}
	w.a.autopilotHooks.approver = func(context.Context, repository.AutopilotTarget, autopilot.Action, string) (autopilot.Tri, string) {
		check("appr")
		return autopilot.Yes, ""
	}
	// Everything due by itself: panel, briefing, event (under the event-start lock) and reminder.
	w.savePolicy(ph16EverythingDue())
	w.mode("AUTOPILOT")
	w.evalAt("2026-03-13 09:00")
	w.assertEachEffectOnce(t, "everything due")
	// An unanswered send, so that the destination is read.
	w2 := w
	w2.fake.sendErr = func(int) (error, bool) { return context.DeadlineExceeded, true }
	p := ph16EverythingDue()
	p.RaidWindows[0].ReminderMinutes = []int{60, 15}
	w.savePolicy(p)
	w.evalAt("2026-03-13 09:45")
	w2.fake.sendErr = nil
	w.evalAt("2026-03-13 09:47")
	// The approved path, so that the approver is asked.
	w.mode("ASSISTED")
	q := ph16EverythingDue()
	q.Briefing.LocalTime = "10:30"
	q.Briefing.Unattended = false
	w.savePolicy(q)
	w.evalAt("2026-03-14 10:31")
	w.approve("briefing:2026-03-13")
	mu.Lock()
	defer mu.Unlock()
	for _, kind := range []string{"send", "edit", "read", "priv", "appr"} {
		if calls[kind] == 0 {
			t.Errorf("fixture: no %q call was made, so it was not checked (%v)", kind, calls)
		}
	}
	if len(bad) != 0 {
		t.Fatalf("a database transaction was open during these outside calls: %v", bad)
	}
	t.Logf("outside calls checked with no transaction open: %v", calls)
}

// ap2Recv waits for a step of a two-worker scenario. A step that does not happen is a failure
// with a name, not a test that never ends.
func ap2Recv(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out after 30 s waiting for %s", what)
	}
}
