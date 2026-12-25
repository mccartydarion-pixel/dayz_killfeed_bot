//go:build integration

package app

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/autopilot"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

const (
	ap2Reminder60 = "raid-reminder:weekend-raids:2026-03-13:60"
	ap2EventKey   = "event:friday-frenzy:2026-03-13"
)

// ap2Path is one way an effect reaches its claim.
type ap2Path struct {
	name     string
	key      string
	private  bool
	approved bool
	policy   func() autopilot.Policy
	due      string   // local time at which the work is due
	later    []string // evaluations after the condition is lifted
}

var ap2Paths = []ap2Path{
	{name: "briefing by itself", key: ph16BriefingKey, private: true, policy: func() autopilot.Policy { return briefingPolicy(true) },
		due: "2026-03-13 09:05", later: []string{"2026-03-13 09:20", "2026-03-13 09:40"}},
	{name: "briefing approved", key: ph16BriefingKey, private: true, approved: true, policy: func() autopilot.Policy { return briefingPolicy(false) },
		due: "2026-03-13 09:05", later: []string{"2026-03-13 09:20", "2026-03-13 09:40"}},
	{name: "reminder by itself", key: ap2Reminder60, policy: func() autopilot.Policy { return raidPolicy(true) },
		due: "2026-03-13 17:00", later: []string{"2026-03-13 17:03", "2026-03-13 17:06"}},
	{name: "event by itself", key: ap2EventKey, policy: func() autopilot.Policy { return eventPolicy(true) },
		due: "2026-03-13 19:05", later: []string{"2026-03-13 19:10", "2026-03-13 19:20"}},
}

// ap2Change is one thing that can change between the claim and the outside effect.
type ap2Change struct {
	name    string
	applies func(p ap2Path) bool
	do      func(w *ph16World)
	undo    func(w *ph16World)
}

// ap2Holds names the conditions that only hold an effect back: it waits, and runs when the
// condition ends inside its own time. Every other change is a stop, which cancels the effect
// for good.
var ap2Holds = map[string]bool{"maintenance switched on": true, "maintenance unreadable": true, "service paused for billing": true, "billing state unreadable": true,
	"installation suspended": true, "installation disconnected": true, "private channel opened to members": true, "private channel unverifiable": true,
	"approver lost the permission": true, "approver's permission unverifiable": true}

func ap2Maintenance(state autopilot.Tri) func(w *ph16World) {
	return func(w *ph16World) {
		w.setEvidence(func(now time.Time) autopilot.Evidence {
			e := apHealthy(12)(now)
			e.Maintenance = state
			return e
		})
	}
}

func ap2Status(status string) func(w *ph16World) {
	return func(w *ph16World) {
		if _, err := w.a.DB.Pool.Exec(context.Background(), `UPDATE installations SET status=$2 WHERE id=$1`, w.f.InstallationID, status); err != nil {
			w.t.Error(err)
		}
	}
}

func ap2Changes() []ap2Change {
	ctx := context.Background()
	all := func(ap2Path) bool { return true }
	public := func(p ap2Path) bool { return !p.private }
	private := func(p ap2Path) bool { return p.private }
	approved := func(p ap2Path) bool { return p.approved }
	return []ap2Change{
		{"pause", all, func(w *ph16World) { _, _ = w.a.Autopilot.SetPaused(ctx, w.f.InstallationID, true, "tester", w.clock()) }, func(w *ph16World) { w.pause(true) }},
		{"emergency stop", all, func(w *ph16World) { _, _ = w.a.Autopilot.SetGlobalStop(ctx, true, "fixture stop", "tester", w.clock()) },
			func(w *ph16World) { _, _ = w.a.Autopilot.SetGlobalStop(ctx, false, "", "tester", w.clock()) }},
		{"maintenance switched on", public, ap2Maintenance(autopilot.Yes), ap2Maintenance(autopilot.No)},
		{"maintenance unreadable", public, ap2Maintenance(autopilot.Unknown), ap2Maintenance(autopilot.No)},
		{"service paused for billing", all, func(w *ph16World) {
			w.a.autopilotHooks.billingPaused = func(context.Context, repository.AutopilotTarget) (bool, error) { return true, nil }
		}, func(w *ph16World) { w.a.autopilotHooks.billingPaused = nil }},
		{"billing state unreadable", all, func(w *ph16World) {
			w.a.autopilotHooks.billingPaused = func(context.Context, repository.AutopilotTarget) (bool, error) {
				return false, errors.New("fixture: billing unavailable")
			}
		}, func(w *ph16World) { w.a.autopilotHooks.billingPaused = nil }},
		{"installation suspended", all, ap2Status(repository.InstallationSuspended), ap2Status(repository.InstallationReady)},
		{"installation disconnected", all, ap2Status(repository.InstallationDisconnected), ap2Status(repository.InstallationReady)},
		{"private channel opened to members", private, func(w *ph16World) { w.setPrivate(autopilot.No) }, func(w *ph16World) { w.setPrivate(autopilot.Yes) }},
		{"private channel unverifiable", private, func(w *ph16World) { w.setPrivate(autopilot.Unknown) }, func(w *ph16World) { w.setPrivate(autopilot.Yes) }},
		{"approval withdrawn", approved, func(w *ph16World) {
			if _, err := w.a.DB.Pool.Exec(ctx, `UPDATE autopilot_proposals SET status='CANCELLED',decision_reason='fixture: access withdrawn' WHERE installation_id=$1 AND status='APPROVED'`, w.f.InstallationID); err != nil {
				w.t.Error(err)
			}
		}, func(*ph16World) {}},
		{"approver lost the permission", approved, func(w *ph16World) { w.ap2Approver(autopilot.No) }, func(w *ph16World) { w.ap2Approver(autopilot.Yes) }},
		{"approver's permission unverifiable", approved, func(w *ph16World) { w.ap2Approver(autopilot.Unknown) }, func(w *ph16World) { w.ap2Approver(autopilot.Yes) }},
	}
}

// Every condition the gate reads is read again after the claim. One that turns against the
// effect between the claim and the outside call stops it: nothing is sent. A stop (pause,
// emergency stop, a withdrawn approval) cancels the effect, says why, and it is not replayed
// when the stop is lifted. A condition that only holds work back (maintenance, the billing
// pause, an inactive installation, a channel or approver that does not check out) puts the
// effect back to waiting, and it runs once when the condition ends inside its own time -
// the same as if the condition had been found a moment earlier, before the claim.
func TestAP2ConditionsAreReadAgainAfterTheClaim(t *testing.T) {
	ctx := context.Background()
	for _, p := range ap2Paths {
		for _, ch := range ap2Changes() {
			if !ch.applies(p) {
				continue
			}
			t.Run(p.name+"/"+ch.name, func(t *testing.T) {
				w := newPH16World(t)
				t.Cleanup(func() { _, _ = w.a.Autopilot.SetGlobalStop(ctx, false, "", "tester", time.Now()) })
				w.savePolicy(p.policy())
				fired := false
				hook := once(func() { fired = true; ch.do(w) })
				var c *ap2Case
				if p.approved {
					w.mode("ASSISTED")
					w.evalAt(p.due)
					prop := w.proposalFor(p.key)
					if prop == nil {
						t.Fatalf("fixture: no proposal for %s", p.key)
					}
					c = ap2Begin(t, w, "after-claim: "+p.name)
					w.a.autopilotHooks.beforeDispatch = hook
					w.decide(w.f.OwnerDiscordID, prop.ID, true, prop.Fingerprint)
				} else {
					w.mode("AUTOPILOT")
					w.at(p.due)
					c = ap2Begin(t, w, "after-claim: "+p.name)
					w.a.autopilotHooks.beforeDispatch = hook
					w.eval()
				}
				w.a.autopilotHooks.beforeDispatch = nil
				if !fired {
					t.Fatal("fixture: the claim was never reached")
				}
				cancelled := w.count(`SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1 AND business_key=$2 AND outcome='CANCELLED'`, w.f.InstallationID, p.key)
				if ap2Holds[ch.name] {
					c.row(p.key, ch.name+" after the claim, before the effect", "NO_CLAIM", "none: nothing had been sent; the effect waits")
					if n := c.outside(); n != 0 {
						t.Fatalf("nothing may leave after %s: %d outside effects", ch.name, n)
					}
					if n := w.count(`SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1 AND business_key=$2 AND outcome='BLOCKED' AND detail<>''`, w.f.InstallationID, p.key); n != 1 || cancelled != 0 {
						t.Errorf("a held effect says why once and is not reported as cancelled: %d BLOCKED lines, %d CANCELLED", n, cancelled)
					}
					if p.approved && w.proposal(p.key) != autopilot.ProposalApproved {
						t.Errorf("a held approval is not consumed, got %s", w.proposal(p.key))
					}
					ch.undo(w)
					for _, at := range p.later {
						w.evalAt(at)
					}
					c.row(p.key, ch.name+" ended inside the effect's own time", repository.EffectDone, "none")
					if n := c.outside(); n != 1 {
						t.Fatalf("a held effect runs exactly once when %s ends in time: %d outside effects", ch.name, n)
					}
					return
				}
				c.row(p.key, ch.name+" after the claim, before the effect", repository.EffectCancelled, "none: nothing had been sent")
				if n := c.outside(); n != 0 {
					t.Fatalf("nothing may leave after %s: %d outside effects", ch.name, n)
				}
				if w.effect(p.key) == repository.EffectCancelled {
					if detail := w.str(`SELECT detail FROM autopilot_effects WHERE installation_id=$1 AND business_key=$2`, w.f.InstallationID, p.key); detail == "" {
						t.Fatal("the cancellation must say why")
					}
				}
				if cancelled != 1 {
					t.Errorf("the cancellation is on the timeline once, got %d", cancelled)
				}
				if p.approved {
					if st := w.proposal(p.key); st != autopilot.ProposalCancelled {
						t.Errorf("the approval is spent, got %s", st)
					}
				}
				ch.undo(w)
				for _, at := range p.later {
					w.evalAt(at)
				}
				if n := c.outside(); n != 0 {
					t.Fatalf("a cancelled effect is never replayed: %d outside effects after %s was lifted", n, ch.name)
				}
			})
		}
	}
}

// The read is repeated immediately before the request, not only once after the claim: a pause
// that lands while the reminder's channel is being looked up still wins.
func TestAP2ConditionsAreReadImmediatelyBeforeTheRequest(t *testing.T) {
	ctx := context.Background()
	w := newPH16World(t)
	w.savePolicy(raidPolicy(true))
	w.mode("AUTOPILOT")
	w.at("2026-03-13 17:00")
	var fired atomic.Bool
	w.a.autopilotHooks.reminderChannel = func(context.Context, repository.AutopilotTarget, string) (string, error) {
		if fired.CompareAndSwap(false, true) {
			if _, err := w.a.Autopilot.SetPaused(ctx, w.f.InstallationID, true, "tester", w.clock()); err != nil {
				t.Error(err)
			}
		}
		return apEventsChannel, nil
	}
	c := ap2Begin(t, w, "before-request: reminder")
	w.eval()
	if !fired.Load() {
		t.Fatal("fixture: the channel lookup was never reached")
	}
	c.row(ap2Reminder60, "pause while the destination is looked up (after the claim)", repository.EffectCancelled, "none: nothing had been sent")
	if n := c.outside(); n != 0 {
		t.Fatalf("a pause that lands before the request stops it: %d sends", n)
	}
}

// A request that is already on its way when a stop lands is not recalled, and is never reported
// as cancelled: it is DONE when Discord confirms it, and under review when Discord does not.
func TestAP2StopDuringARequestInFlightIsNotReportedAsCancelled(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		lands    bool
		err      error
		expected string
		note     string
	}{
		{"confirmed", true, nil, repository.EffectDone, "none: Discord confirmed the message"},
		{"no answer, message arrived", true, context.DeadlineExceeded, repository.EffectReview, "outcome unknown until the destination is read"},
		{"no answer, message did not arrive", false, context.DeadlineExceeded, repository.EffectReview, "outcome unknown until the destination is read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPH16World(t)
			w.fake.now = w.clock
			d := w.ap2Hold()
			w.savePolicy(briefingPolicy(true))
			w.mode("AUTOPILOT")
			w.at("2026-03-13 09:05")
			d.setOnSend(func(context.Context, bool, string) (bool, error) {
				// The request has left. The owner pauses now.
				if _, err := w.a.Autopilot.SetPaused(ctx, w.f.InstallationID, true, "tester", w.clock()); err != nil {
					t.Error(err)
				}
				return tc.lands, tc.err
			})
			c := ap2Begin(t, w, "in-flight: briefing, "+tc.name)
			w.eval()
			d.setOnSend(nil)
			c.row(ph16BriefingKey, "pause while the request is in flight", tc.expected, tc.note)
			if n := w.count(`SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1 AND business_key=$2 AND outcome='CANCELLED'`, w.f.InstallationID, ph16BriefingKey); n != 0 {
				t.Fatalf("a request that had left is never reported as cancelled, got %d lines", n)
			}
			if n := w.count(`SELECT COUNT(*) FROM autopilot_effects WHERE installation_id=$1 AND business_key=$2 AND status='CANCELLED'`, w.f.InstallationID, ph16BriefingKey); n != 0 {
				t.Fatal("the effect must not read CANCELLED")
			}
			// While paused the effect is settled by reading the destination, never by sending again.
			for _, at := range []string{"2026-03-13 09:06", "2026-03-13 09:08", "2026-03-13 09:10"} {
				w.evalAt(at)
			}
			want, note := repository.EffectDone, "none: found at its destination"
			if !tc.lands {
				// Confirmed absent. Paused, so it is not sent again; it stays a queued retry that the pause holds.
				want, note = repository.EffectRetry, "none: read and confirmed absent; held by the pause, not sent again"
			}
			c.row(ph16BriefingKey, "paused; destination read after the in-flight window", want, note)
			if got, max := w.fake.delivered(apStaffChannel), 1; got > max {
				t.Fatalf("at most one message exists, got %d", got)
			}
			if n := d.requests.Load(); n != 1 {
				t.Fatalf("one request only, got %d", n)
			}
		})
	}
}

// An approval is only as good as the approver's permission at the time of the effect. One given
// ahead of time is not used while the approver no longer holds the permission, or while that
// cannot be checked; it is used once the check passes again, inside the effect's own time.
func TestAP2ApprovalGivenAheadNeedsTheApproverToStillHoldThePermission(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state autopilot.Tri
		gate  string
	}{
		{"lost", autopilot.No, "approver lost the permission before the effect was due"},
		{"unverifiable", autopilot.Unknown, "approver's permission cannot be checked when the effect is due"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPH16World(t)
			w.savePolicy(raidPolicy(false))
			w.mode("ASSISTED")
			w.evalAt("2026-03-13 14:00")
			w.approve(ap2Reminder60)
			if w.sends() != 0 || w.proposal(ap2Reminder60) != autopilot.ProposalApproved {
				t.Fatalf("fixture: approved ahead of time and not yet sent: %d sends, proposal %s", w.sends(), w.proposal(ap2Reminder60))
			}
			c := ap2Begin(t, w, "approved-ahead: reminder, approver "+tc.name)
			w.ap2Approver(tc.state)
			w.evalAt("2026-03-13 17:00")
			w.evalAt("2026-03-13 17:02")
			c.row(ap2Reminder60, tc.gate, "NO_CLAIM", "none: nothing was claimed or sent")
			if n := c.outside(); n != 0 {
				t.Fatalf("the reminder must be held: %d sends", n)
			}
			if st := w.proposal(ap2Reminder60); st != autopilot.ProposalApproved {
				t.Errorf("a held approval is not consumed, got %s", st)
			}
			w.ap2Approver(autopilot.Yes)
			w.evalAt("2026-03-13 17:05")
			w.evalAt("2026-03-13 17:06")
			c.row(ap2Reminder60, "approver's permission confirmed again, inside the reminder's 10 minutes", repository.EffectDone, "none")
			if n := c.outside(); n != 1 {
				t.Fatalf("sent once after the check passes, got %d", n)
			}
		})
	}
}

// The event announcer is outside Autopilot, but a card for an event Autopilot created is the
// rest of Autopilot's own effect. Before the announcer posts one it asks Autopilot, and every
// stop holds the card. A card for an event staff created is never held by Autopilot.
func TestAP2AnnouncerAsksAutopilotBeforePostingItsEvents(t *testing.T) {
	ctx := context.Background()
	w := newPH16World(t)
	t.Cleanup(func() { _, _ = w.a.Autopilot.SetGlobalStop(ctx, false, "", "tester", time.Now()) })
	w.savePolicy(eventPolicy(true))
	w.mode("AUTOPILOT")
	c := ap2Begin(t, w, "announcer: card of an event Autopilot created")
	w.evalAt("2026-03-13 19:05")
	own := int64(w.count(`SELECT id FROM competitive_events WHERE guild_id=$1 AND created_by_discord_user_id LIKE 'autopilot:%'`, w.guildID))
	starts, ends := w.clock(), w.clock().Add(time.Hour)
	staff, err := w.a.Events.CreateOwnerEvent(ctx, w.guildID, repository.CompetitiveEvent{Type: "KILL_RACE", Name: "Staff event", Status: "SCHEDULED", StartsAt: &starts, EndsAt: &ends, Config: []byte(`{}`)},
		"", true, [3]int{0, 0, 0}, "900000000000000777")
	if err != nil {
		t.Fatal(err)
	}
	c.row(ap2EventKey, "event created; its card is queued for the announcer", repository.EffectDone, "the announcer's own post is not driven here")
	allowed := func() (bool, bool) {
		return w.a.autopilotAnnouncementAllowed(ctx, w.guildID, own, w.clock()), w.a.autopilotAnnouncementAllowed(ctx, w.guildID, staff, w.clock())
	}
	if a, s := allowed(); !a || !s {
		t.Fatalf("with nothing stopped both cards may be posted: autopilot %v, staff %v", a, s)
	}
	for _, step := range []struct {
		name     string
		do, undo func()
	}{
		{"pause", func() { w.pause(false) }, func() { w.pause(true) }},
		{"emergency stop", func() { _, _ = w.a.Autopilot.SetGlobalStop(ctx, true, "fixture", "tester", w.clock()) },
			func() { _, _ = w.a.Autopilot.SetGlobalStop(ctx, false, "", "tester", w.clock()) }},
		{"feature switched off", func() { w.a.Config.AutopilotEnabled = false }, func() { w.a.Config.AutopilotEnabled = true }},
		{"maintenance", func() { ap2Maintenance(autopilot.Yes)(w) }, func() { ap2Maintenance(autopilot.No)(w) }},
		{"maintenance unreadable", func() { ap2Maintenance(autopilot.Unknown)(w) }, func() { ap2Maintenance(autopilot.No)(w) }},
		{"service paused for billing", func() {
			w.a.autopilotHooks.billingPaused = func(context.Context, repository.AutopilotTarget) (bool, error) { return true, nil }
		}, func() { w.a.autopilotHooks.billingPaused = nil }},
		{"installation suspended", func() { ap2Status(repository.InstallationSuspended)(w) }, func() { ap2Status(repository.InstallationReady)(w) }},
		{"Observe", func() { w.mode("OBSERVE") }, func() { w.mode("AUTOPILOT") }},
		{"Off", func() { w.mode("OFF") }, func() { w.mode("AUTOPILOT") }},
	} {
		step.do()
		a, s := allowed()
		actual := map[bool]string{true: "ANNOUNCE", false: "HELD"}[a]
		ap2WriteRow(t, []string{fmt.Sprintf("sim-%d announcer: card of an event Autopilot created", w.f.InstallationID), w.clock().In(w.loc).Format("2006-01-02 15:04 MST"),
			w.target().State.Mode, step.name + " after the event exists, before its card is posted", "claimed AUTOPILOT attempts=1 (event DONE)", "HELD", actual,
			"", "announcer posts 0 cards (it was not run)", step.name, "held, not cancelled: the card stays queued while the event is active"})
		if a {
			t.Errorf("%s must hold the card of an event Autopilot created", step.name)
		}
		if !s {
			t.Errorf("%s must not hold the card of an event staff created", step.name)
		}
		step.undo()
		if a, s := allowed(); !a || !s {
			t.Fatalf("after %s is lifted both cards may be posted again: autopilot %v, staff %v", step.name, a, s)
		}
	}
	if pending, _ := w.a.Events.PendingEventAnnouncements(ctx, w.guildID, 10); len(pending) != 2 {
		t.Fatalf("a held card stays in the announcer's queue, queue has %d", len(pending))
	}
}

// An event that is not there at all is not Autopilot's to hold.
func TestAP2AnnouncerQuestionForAnUnknownEvent(t *testing.T) {
	w := newPH16World(t)
	if !w.a.autopilotAnnouncementAllowed(context.Background(), w.guildID, 1<<40, w.clock()) {
		t.Fatal("an event with no Autopilot creator is never held by Autopilot")
	}
}
