//go:build integration

package app

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/autopilot"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// PH16: Assisted and Autopilot with isolated fakes. Nothing here is a request to run either
// mode anywhere; it is the evidence a later decision about them would need. Tests named
// "characterization" in their comments pin today's behavior where changing it is a product
// decision; each is listed in evidence/PH16-decision-log.md.

const (
	ph16BriefingKey = "briefing:2026-03-12" // the briefing due on Friday 13 March reports the 12th
	ph16OtherStaff  = "900000000000000003"
)

func (w *ph16World) str(sql string, args ...any) string {
	w.t.Helper()
	var s string
	if err := w.a.DB.Pool.QueryRow(context.Background(), `SELECT COALESCE((`+sql+`),'')`, args...).Scan(&s); err != nil {
		w.t.Fatal(err)
	}
	return s
}

// effect is the status of one logical effect, or "" when nothing was ever claimed for it.
func (w *ph16World) effect(key string) string {
	return w.str(`SELECT status FROM autopilot_effects WHERE installation_id=$1 AND business_key=$2`, w.f.InstallationID, key)
}

// proposal is the status of the newest proposal for a key, or "".
func (w *ph16World) proposal(key string) string {
	return w.str(`SELECT status FROM autopilot_proposals WHERE installation_id=$1 AND business_key=$2 ORDER BY id DESC LIMIT 1`, w.f.InstallationID, key)
}

func (w *ph16World) proposals(key string) int {
	return w.count(`SELECT COUNT(*) FROM autopilot_proposals WHERE installation_id=$1 AND business_key=$2`, w.f.InstallationID, key)
}

func (w *ph16World) sends() int { n, _ := w.fake.counts(); return n }

// evalAt sets the local time and evaluates once.
func (w *ph16World) evalAt(local string) {
	w.t.Helper()
	w.at(local)
	w.eval()
}

// approve approves the open proposal for a key and returns it.
func (w *ph16World) approve(key string) repository.AutopilotProposal {
	w.t.Helper()
	p := w.proposalFor(key)
	if p == nil {
		w.t.Fatalf("no open proposal for %s: %+v", key, w.openProposals())
	}
	if code := w.decide(w.f.OwnerDiscordID, p.ID, true, p.Fingerprint); code != http.StatusOK {
		w.t.Fatalf("approve %s: %d", key, code)
	}
	return *p
}

// once runs fn the first time the hook fires and never again.
func once(fn func()) func(autopilot.Action, string) {
	var done atomic.Bool
	return func(autopilot.Action, string) {
		if done.CompareAndSwap(false, true) {
			fn()
		}
	}
}

func (w *ph16World) needs() map[string]bool {
	out := map[string]bool{}
	for _, n := range w.view(w.f.OwnerDiscordID).NeedsYou {
		out[n.Kind] = true
	}
	return out
}

// --- pending proposals and claims across mode changes -------------------------------------------------------------

func TestPH16PendingProposalsAcrossModeChanges(t *testing.T) {
	// An open proposal ends when the mode leaves Assisted for Observe or Off. Coming back does not
	// bring it back for the same occurrence, and an answer to the old one is refused.
	for _, to := range []string{"OBSERVE", "OFF"} {
		w := newPH16World(t)
		w.savePolicy(briefingPolicy(false))
		w.mode("ASSISTED")
		w.evalAt("2026-03-13 09:05")
		old := w.proposalFor(ph16BriefingKey)
		if old == nil {
			t.Fatal("Assisted must propose")
		}
		w.mode(to)
		w.eval()
		w.evalAt("2026-03-13 09:10")
		if got := w.proposal(ph16BriefingKey); got != autopilot.ProposalCancelled {
			t.Fatalf("to %s: the proposal must be cancelled, is %s", to, got)
		}
		if code := w.decide(w.f.OwnerDiscordID, old.ID, true, old.Fingerprint); code != http.StatusConflict {
			t.Fatalf("to %s: an approval outside an acting mode must be refused, got %d", to, code)
		}
		w.mode("ASSISTED")
		if code := w.decide(w.f.OwnerDiscordID, old.ID, true, old.Fingerprint); code != http.StatusConflict {
			t.Fatalf("to %s: a cancelled proposal cannot be approved after coming back, got %d", to, code)
		}
		w.evalAt("2026-03-13 09:15")
		w.evalAt("2026-03-13 09:30")
		if w.sends() != 0 || w.effect(ph16BriefingKey) != "" {
			t.Fatalf("to %s: nothing may be sent or claimed for a proposal that ended: %d sends, effect %q", to, w.sends(), w.effect(ph16BriefingKey))
		}
		// The occurrence fell due before Assisted was switched on again: it is not offered again.
		if got := w.proposals(ph16BriefingKey); got != 1 {
			t.Fatalf("to %s: work from before the mode was switched on must not be offered again, %d proposals", to, got)
		}
		// The next day's briefing is offered normally.
		w.evalAt("2026-03-14 09:05")
		if w.proposal("briefing:2026-03-13") != autopilot.ProposalOpen {
			t.Fatal("the next briefing must be proposed after coming back to Assisted")
		}
	}

	// An approval given ahead of time, not yet sent, ends with a switch to Observe as well.
	const reminder = "raid-reminder:weekend-raids:2026-03-13:60"
	w := newPH16World(t)
	w.savePolicy(raidPolicy(false))
	w.mode("ASSISTED")
	w.evalAt("2026-03-13 14:00")
	w.approve(reminder)
	if w.sends() != 0 || w.proposal(reminder) != autopilot.ProposalApproved {
		t.Fatal("an approval ahead of time waits for the due time")
	}
	w.mode("OBSERVE")
	w.evalAt("2026-03-13 14:05")
	if got := w.proposal(reminder); got != autopilot.ProposalCancelled {
		t.Fatalf("the approval must be cancelled by the switch to Observe, is %s", got)
	}
	w.mode("ASSISTED")
	w.evalAt("2026-03-13 17:00")
	w.eval()
	if w.sends() != 0 || w.effect(reminder) != "" {
		t.Fatalf("an approval does not survive Observe: %d sends, effect %q", w.sends(), w.effect(reminder))
	}
	// The reminder is still ahead, so it is asked about again; the earlier yes does not count.
	if got := w.proposal(reminder); got != autopilot.ProposalOpen {
		t.Fatalf("the reminder must be asked about again, is %s", got)
	}
}

// Assisted to Autopilot with a proposal open. Characterization: the mode stays an acting mode,
// so nothing is cancelled and the occurrence is still due; it runs by itself, once.
func TestPH16AssistedToAutopilotWithAnOpenProposal(t *testing.T) {
	w := newPH16World(t)
	w.savePolicy(briefingPolicy(true))
	w.mode("ASSISTED")
	w.evalAt("2026-03-13 09:05")
	if w.proposal(ph16BriefingKey) != autopilot.ProposalOpen || w.sends() != 0 {
		t.Fatal("Assisted asks even for an action marked to run by itself")
	}
	w.mode("AUTOPILOT")
	w.eval()
	w.eval()
	w.evalAt("2026-03-13 09:20")
	if w.sends() != 1 || w.fake.delivered(apStaffChannel) != 1 || w.effect(ph16BriefingKey) != repository.EffectDone {
		t.Fatalf("the briefing must be sent exactly once: %d sends, effect %s", w.sends(), w.effect(ph16BriefingKey))
	}
	if origin := w.str(`SELECT origin FROM autopilot_effects WHERE installation_id=$1 AND business_key=$2`, w.f.InstallationID, ph16BriefingKey); origin != "AUTOPILOT" {
		t.Fatalf("it ran by itself, not on an approval: origin %s", origin)
	}
	// Ambiguity (see the decision log): the proposal nobody answered is still listed until it expires.
	t.Logf("characterization: the unanswered proposal is %q after the unattended run; Needs you lists a proposal: %v", w.proposal(ph16BriefingKey), w.needs()["PROPOSAL"])
	// An approval given now cannot send it again.
	if p := w.proposalFor(ph16BriefingKey); p != nil {
		code := w.decide(w.f.OwnerDiscordID, p.ID, true, p.Fingerprint)
		w.eval()
		w.evalAt("2026-03-13 09:25")
		t.Logf("characterization: approving the left-over proposal answers %d", code)
	}
	if w.sends() != 1 {
		t.Fatalf("approving a left-over proposal must not send again, got %d sends", w.sends())
	}
}

// Autopilot back to Assisted while a retry is waiting: the retry is not sent by itself.
func TestPH16AutopilotToAssistedWithARetryWaiting(t *testing.T) {
	w := newPH16World(t)
	w.savePolicy(briefingPolicy(true))
	w.mode("AUTOPILOT")
	w.fake.sendErr = func(int) (error, bool) { return apRESTError(http.StatusTooManyRequests, 0), false }
	w.evalAt("2026-03-13 09:05")
	if w.effect(ph16BriefingKey) != repository.EffectRetry || w.sends() != 1 {
		t.Fatalf("a rate limit leaves a retry: %s", w.effect(ph16BriefingKey))
	}
	w.fake.sendErr = nil
	w.mode("ASSISTED")
	for _, at := range []string{"2026-03-13 09:08", "2026-03-13 09:12", "2026-03-13 09:30"} {
		w.evalAt(at)
	}
	if w.sends() != 1 || w.fake.delivered(apStaffChannel) != 0 {
		t.Fatalf("in Assisted a retry that began unattended must not be sent without approval: %d sends", w.sends())
	}
	t.Logf("characterization: after Autopilot->Assisted the waiting retry is %q and the proposal is %q", w.effect(ph16BriefingKey), w.proposal(ph16BriefingKey))
}

// A send whose answer was lost, then a switch to Observe: Observe neither looks for it nor
// repeats it; back in an acting mode it is found and never re-sent.
func TestPH16UnansweredSendAcrossObserve(t *testing.T) {
	w := newPH16World(t)
	w.savePolicy(briefingPolicy(true))
	w.mode("AUTOPILOT")
	w.fake.sendErr = func(int) (error, bool) { return context.DeadlineExceeded, true }
	w.evalAt("2026-03-13 09:05")
	w.fake.sendErr = nil
	if w.effect(ph16BriefingKey) != repository.EffectReview {
		t.Fatalf("an unanswered send is under review: %s", w.effect(ph16BriefingKey))
	}
	w.mode("OBSERVE")
	mark := w.calls.len()
	for _, at := range []string{"2026-03-13 09:06", "2026-03-13 09:10", "2026-03-13 09:40"} {
		w.evalAt(at)
	}
	for _, l := range w.calls.since(mark) {
		if !strings.HasPrefix(l, "private ") {
			t.Fatalf("Observe must not read or send to settle an earlier effect: %v", w.calls.since(mark))
		}
	}
	if w.effect(ph16BriefingKey) != repository.EffectReview {
		t.Fatalf("the effect stays under review in Observe: %s", w.effect(ph16BriefingKey))
	}
	// Ambiguity (see the decision log): in Observe the open review is not listed under Needs you.
	t.Logf("characterization: Needs you in Observe lists the review: %v", w.needs()["REVIEW"])
	w.mode("AUTOPILOT")
	w.evalAt("2026-03-13 09:45")
	w.evalAt("2026-03-13 09:46")
	if w.sends() != 1 || w.fake.delivered(apStaffChannel) != 1 || w.effect(ph16BriefingKey) != repository.EffectDone {
		t.Fatalf("back in Autopilot the message is found and never re-sent: %d sends, effect %s", w.sends(), w.effect(ph16BriefingKey))
	}
}

// A claim left by a process that died between the claim and the send is never sent blindly.
func TestPH16ClaimLeftByADeadProcess(t *testing.T) {
	w := newPH16World(t)
	w.savePolicy(briefingPolicy(true))
	w.mode("AUTOPILOT")
	now := w.at("2026-03-13 09:05")
	if ok, err := w.a.Autopilot.ClaimEffect(context.Background(), w.f.InstallationID, string(autopilot.ActionDailyBriefing), ph16BriefingKey, "AUTOPILOT", nil, now); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	w.eval()
	w.evalAt("2026-03-13 09:06")
	if w.sends() != 0 || w.effect(ph16BriefingKey) != repository.EffectClaimed {
		t.Fatalf("while the claim's lease runs nobody else sends: %d sends, %s", w.sends(), w.effect(ph16BriefingKey))
	}
	// After the lease the destination is looked at first; only a confirmed absence is sent, once.
	mark := w.calls.len()
	for _, at := range []string{"2026-03-13 09:09", "2026-03-13 09:10", "2026-03-13 09:11", "2026-03-13 09:12", "2026-03-13 09:20"} {
		w.evalAt(at)
	}
	calls := w.calls.since(mark)
	read, send := -1, -1
	for i, l := range calls {
		if strings.HasPrefix(l, "read ") && read < 0 {
			read = i
		}
		if strings.HasPrefix(l, "send ") && send < 0 {
			send = i
		}
	}
	if read < 0 || (send >= 0 && send < read) {
		t.Fatalf("the destination must be read before anything is sent: %v", calls)
	}
	if w.sends() > 1 || w.fake.delivered(apStaffChannel) > 1 {
		t.Fatalf("at most one message: %d sends", w.sends())
	}
	t.Logf("characterization: an expired claim ends %q with %d message(s)", w.effect(ph16BriefingKey), w.fake.delivered(apStaffChannel))
}

// --- approvals ----------------------------------------------------------------------------------------------------

func TestPH16StaleAndDuplicateApprovals(t *testing.T) {
	// Stale: an approval at or after the proposal's expiry is refused and sends nothing.
	w := newPH16World(t)
	w.savePolicy(briefingPolicy(false))
	w.mode("ASSISTED")
	w.evalAt("2026-03-13 09:05")
	p := w.proposalFor(ph16BriefingKey)
	if p == nil || !p.ExpiresAt.Equal(w.at("2026-03-13 15:00")) {
		t.Fatalf("the briefing proposal expires with the briefing's grace (15:00 local): %+v", p)
	}
	w.setNow(p.ExpiresAt)
	if code := w.decide(w.f.OwnerDiscordID, p.ID, true, p.Fingerprint); code != http.StatusConflict {
		t.Fatalf("an approval at the expiry instant must be refused, got %d", code)
	}
	w.eval()
	if w.sends() != 0 || w.effect(ph16BriefingKey) != "" {
		t.Fatal("a refused approval sends and claims nothing")
	}

	// One minute before the expiry the approval is still good, and it sends at once, once.
	w = newPH16World(t)
	w.savePolicy(briefingPolicy(false))
	w.mode("ASSISTED")
	w.evalAt("2026-03-13 09:05")
	w.at("2026-03-13 14:59")
	w.approve(ph16BriefingKey)
	w.evalAt("2026-03-13 15:01")
	w.evalAt("2026-03-13 18:00")
	if w.sends() != 1 || w.fake.delivered(apStaffChannel) != 1 {
		t.Fatalf("an approval inside the proposal's time sends once, got %d sends", w.sends())
	}

	// Duplicate: eight approvals at once count as one, and four workers send one message.
	w = newPH16World(t)
	w.savePolicy(briefingPolicy(false))
	w.mode("ASSISTED")
	w.evalAt("2026-03-13 09:05")
	p = w.proposalFor(ph16BriefingKey)
	var ok, conflict atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch w.decide(w.f.OwnerDiscordID, p.ID, true, p.Fingerprint) {
			case http.StatusOK:
				ok.Add(1)
			case http.StatusConflict:
				conflict.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || conflict.Load() != 7 {
		t.Fatalf("exactly one of eight simultaneous approvals is accepted: %d accepted, %d refused", ok.Load(), conflict.Load())
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		worker := w.worker()
		target := w.target() // each process loads its own copy, as the real worker does
		go func() { defer wg.Done(); worker.autopilotEvaluate(context.Background(), target, w.clock()) }()
	}
	wg.Wait()
	w.eval()
	if w.sends() != 1 || w.fake.delivered(apStaffChannel) != 1 || w.proposal(ph16BriefingKey) != autopilot.ProposalDone {
		t.Fatalf("one approval is one message: %d sends, proposal %s", w.sends(), w.proposal(ph16BriefingKey))
	}
	if n := w.count(`SELECT COUNT(*) FROM admin_audit_log WHERE installation_id=$1 AND action='AUTOPILOT_DAILY_BRIEFING'`, w.f.InstallationID); n != 2 {
		t.Fatalf("one approval and one outcome are audited, got %d rows", n)
	}
}

// What was approved is what runs: when the content changes after the approval, without any
// settings change, the approval no longer covers it.
func TestPH16ApprovalDoesNotCoverChangedContent(t *testing.T) {
	w := newPH16World(t)
	ctx := context.Background()
	w.savePolicy(eventPolicy(false))
	w.mode("ASSISTED")
	w.evalAt("2026-03-13 19:05")
	const key = "event:friday-frenzy:2026-03-13"
	old := w.proposalFor(key)
	if old == nil {
		t.Fatal("the event must be proposed")
	}
	// A second DayZ server joins the same Discord server: the event would now count its kills too.
	var server2 int64
	if err := w.a.DB.Pool.QueryRow(ctx, `INSERT INTO game_servers(guild_id, provider, provider_service_id, game, platform, status, organization_id, display_name)
VALUES($1,'NITRADO',$2,'dayz','XBOX','ACTIVE',$3,'SUPREMACY® 2') RETURNING id`, w.guildID, fmt.Sprintf("ph16-%d", time.Now().UnixNano()), w.f.OrgID).Scan(&server2); err != nil {
		t.Fatal(err)
	}
	if _, err := w.a.DB.Pool.Exec(ctx, `INSERT INTO installations(organization_id, discord_guild_connection_id, game_server_id, status) VALUES($1,$2,$3,'READY')`,
		w.f.OrgID, w.f.ConnectionID, server2); err != nil {
		t.Fatal(err)
	}
	if w.target().GuildServers != 2 {
		t.Fatal("fixture: two servers must share the Discord server")
	}
	// The approver still has the old proposal on screen and approves what they read.
	// Ambiguity (see the decision log): the request is accepted, and the approval is then
	// cancelled at once because what would run is no longer what was approved.
	code := w.decide(w.f.OwnerDiscordID, old.ID, true, old.Fingerprint)
	t.Logf("characterization: approving content that has since changed answers %d and leaves the proposal %s", code, w.str(`SELECT status FROM autopilot_proposals WHERE id=$1`, old.ID))
	w.eval()
	if w.events() != 0 || w.effect(key) != "" {
		t.Fatalf("an approval for one server's event must not start a two-server event: %d events, effect %q", w.events(), w.effect(key))
	}
	if got := w.str(`SELECT status FROM autopilot_proposals WHERE id=$1`, old.ID); got == autopilot.ProposalApproved || got == autopilot.ProposalDone {
		t.Fatalf("the old proposal must not be approved, is %s", got)
	}
	// The changed content is offered as a new proposal, and only its own approval starts it.
	w.evalAt("2026-03-13 19:08")
	fresh := w.proposalFor(key)
	if fresh == nil || fresh.Fingerprint == old.Fingerprint || w.events() != 0 {
		t.Fatalf("the new content must be offered again and nothing started: %+v, %d events", fresh, w.events())
	}
	w.approve(key)
	w.eval()
	w.evalAt("2026-03-13 19:10")
	if w.events() != 1 {
		t.Fatalf("the newly approved event starts once, got %d", w.events())
	}
}

// --- emergency stop, pause and switches that land after the claim --------------------------------------------------

func TestPH16NothingIsSentWhenAStopLandsAfterTheClaim(t *testing.T) {
	ctx := context.Background()
	type stop struct {
		name     string
		do, undo func(w *ph16World)
		// stays is true when the stop also ends the acting mode, so nothing runs afterwards.
		reason string
	}
	stops := []stop{
		{"emergency stop (stored)", func(w *ph16World) {
			if _, err := w.a.Autopilot.SetGlobalStop(ctx, true, "fixture stop", "tester", w.clock()); err != nil {
				w.t.Error(err)
			}
		}, func(w *ph16World) { _, _ = w.a.Autopilot.SetGlobalStop(ctx, false, "", "tester", w.clock()) }, "stop"},
		{"emergency stop (environment)", func(w *ph16World) { w.a.Config.AutopilotStop = true }, func(w *ph16World) { w.a.Config.AutopilotStop = false }, "stop"},
		{"feature switched off", func(w *ph16World) { w.a.Config.AutopilotEnabled = false }, func(w *ph16World) { w.a.Config.AutopilotEnabled = true }, ""},
		{"pause", func(w *ph16World) {
			if _, err := w.a.Autopilot.SetPaused(ctx, w.f.InstallationID, true, "tester", w.clock()); err != nil {
				w.t.Error(err)
			}
		}, func(w *ph16World) { w.pause(true) }, "pause"},
		{"switch to Observe", func(w *ph16World) {
			if _, err := w.a.Autopilot.SetMode(ctx, w.f.InstallationID, autopilot.ModeObserve, "tester", w.clock()); err != nil {
				w.t.Error(err)
			}
		}, func(w *ph16World) { w.mode("AUTOPILOT") }, ""},
		{"switch to Off", func(w *ph16World) {
			if _, err := w.a.Autopilot.SetMode(ctx, w.f.InstallationID, autopilot.ModeOff, "tester", w.clock()); err != nil {
				w.t.Error(err)
			}
		}, func(w *ph16World) { w.mode("AUTOPILOT") }, ""},
		{"settings saved", func(w *ph16World) {
			st := w.target().State
			if _, err := w.a.Autopilot.SavePolicy(ctx, w.f.InstallationID, st.Version, st.Policy, "tester", w.clock()); err != nil {
				w.t.Error(err)
			}
		}, func(*ph16World) {}, ""},
	}
	for _, viaApproval := range []bool{false, true} {
		for _, s := range stops {
			t.Run(fmt.Sprintf("%s approved=%v", s.name, viaApproval), func(t *testing.T) {
				w := newPH16World(t)
				t.Cleanup(func() {
					_, _ = w.a.Autopilot.SetGlobalStop(ctx, false, "", "tester", time.Now())
				})
				w.savePolicy(briefingPolicy(!viaApproval))
				fired := false
				hook := once(func() { fired = true; s.do(w) })
				if viaApproval {
					// An approval sends at once when the work is due: the stop lands inside that.
					w.mode("ASSISTED")
					w.evalAt("2026-03-13 09:05")
					p := w.proposalFor(ph16BriefingKey)
					w.a.autopilotHooks.beforeDispatch = hook
					t.Logf("the approval that was overtaken answers %d", w.decide(w.f.OwnerDiscordID, p.ID, true, p.Fingerprint))
				} else {
					w.mode("AUTOPILOT")
					w.at("2026-03-13 09:05")
					w.a.autopilotHooks.beforeDispatch = hook
					w.eval()
				}
				w.a.autopilotHooks.beforeDispatch = nil
				if !fired {
					t.Fatal("fixture: the claim was never reached")
				}
				if w.sends() != 0 || w.effect(ph16BriefingKey) != repository.EffectCancelled {
					t.Fatalf("a claimed effect must be cancelled, not sent: %d sends, effect %s", w.sends(), w.effect(ph16BriefingKey))
				}
				detail := w.str(`SELECT detail FROM autopilot_effects WHERE installation_id=$1 AND business_key=$2`, w.f.InstallationID, ph16BriefingKey)
				if detail == "" || (s.reason != "" && !strings.Contains(strings.ToLower(detail), s.reason)) {
					t.Fatalf("the cancellation must say why (%q expected): %q", s.reason, detail)
				}
				if viaApproval && w.proposal(ph16BriefingKey) != autopilot.ProposalCancelled {
					t.Fatalf("the approval is spent: %s", w.proposal(ph16BriefingKey))
				}
				if n := w.count(`SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1 AND business_key=$2 AND outcome='CANCELLED'`, w.f.InstallationID, ph16BriefingKey); n != 1 {
					t.Fatalf("the cancellation is on the timeline once, got %d", n)
				}
				// Lifting the stop does not replay what was cancelled.
				s.undo(w)
				w.evalAt("2026-03-13 09:20")
				w.evalAt("2026-03-13 09:40")
				if w.sends() != 0 || w.effect(ph16BriefingKey) != repository.EffectCancelled {
					t.Fatalf("a cancelled effect is settled and never replayed: %d sends, effect %s", w.sends(), w.effect(ph16BriefingKey))
				}
			})
		}
	}
}

// --- destinations and privacy --------------------------------------------------------------------------------------

func TestPH16PrivateDestinationIsCheckedDirectlyBeforeEachSend(t *testing.T) {
	w := newPH16World(t)
	p := briefingPolicy(true)
	p.ReminderRoute = "EVENTS"
	p.RaidWindows = raidPolicy(true).RaidWindows
	w.savePolicy(p)
	w.mode("AUTOPILOT")
	guild := w.target().DiscordGuildID
	w.evalAt("2026-03-13 09:05")
	w.evalAt("2026-03-13 17:00")
	calls := w.calls.since(0)
	sends := 0
	for i, l := range calls {
		if !strings.HasPrefix(l, "send ") {
			continue
		}
		sends++
		switch l {
		case "send " + apStaffChannel:
			// The private send is preceded by the privacy check of that same channel in this server.
			found := false
			for j := i - 1; j >= 0 && !strings.HasPrefix(calls[j], "send "); j-- {
				found = found || calls[j] == "private "+guild+" "+apStaffChannel
			}
			if !found {
				t.Fatalf("the private send has no privacy check before it: %v", calls)
			}
		case "send " + apEventsChannel:
			// The reminder is public by design and goes to the events route only.
		default:
			t.Fatalf("a send to a channel nobody configured: %s", l)
		}
	}
	if sends != 2 || w.fake.delivered(apStaffChannel) != 1 || w.fake.delivered(apEventsChannel) != 1 {
		t.Fatalf("one private briefing and one public reminder: %v", calls)
	}
	if w.fake.titles(apEventsChannel)[0] == w.fake.titles(apStaffChannel)[0] {
		t.Fatal("the private briefing must not be what the public channel received")
	}
}

func TestPH16ApprovedSendStillNeedsAPrivateDestination(t *testing.T) {
	w := newPH16World(t)
	w.savePolicy(briefingPolicy(false))
	w.mode("ASSISTED")
	w.evalAt("2026-03-13 09:05")
	p := w.proposalFor(ph16BriefingKey)
	for _, state := range []autopilot.Tri{autopilot.No, autopilot.Unknown} {
		w.setPrivate(state)
		code := w.decide(w.f.OwnerDiscordID, p.ID, true, p.Fingerprint)
		t.Logf("privacy %d: the approval answers %d; the proposal is %s", state, code, w.proposal(ph16BriefingKey))
		w.eval()
		w.setNow(w.clock().Add(time.Minute))
		w.eval()
		if w.sends() != 0 || w.effect(ph16BriefingKey) != "" {
			t.Fatalf("privacy %d: an approval does not override a public or unreadable channel: %d sends, effect %q", state, w.sends(), w.effect(ph16BriefingKey))
		}
	}
	if n := w.needs(); !n["CHANNEL_UNKNOWN"] && !n["CHANNEL_NOT_PRIVATE"] {
		t.Fatalf("the privacy problem must be shown: %v", n)
	}
	w.setPrivate(autopilot.Yes)
	w.evalAt("2026-03-13 09:20")
	if open := w.proposalFor(ph16BriefingKey); open != nil {
		w.approve(ph16BriefingKey)
	}
	w.eval()
	w.evalAt("2026-03-13 09:25")
	if w.sends() != 1 || w.fake.delivered(apStaffChannel) != 1 {
		t.Fatalf("once private again the approved briefing is sent once: %d sends", w.sends())
	}
}

func TestPH16ChangedPrivateDestination(t *testing.T) {
	// A proposal names its channel. After the channel is changed, the old proposal cannot be
	// approved and nothing goes to either channel on it.
	w := newPH16World(t)
	w.savePolicy(briefingPolicy(false))
	w.mode("ASSISTED")
	w.evalAt("2026-03-13 09:05")
	old := w.proposalFor(ph16BriefingKey)
	if old == nil || !strings.Contains(string(old.Payload), apStaffChannel) {
		t.Fatalf("the proposal names its destination: %+v", old)
	}
	moved := briefingPolicy(false)
	moved.PrivateChannelID = ph16OtherStaff
	w.savePolicy(moved)
	if code := w.decide(w.f.OwnerDiscordID, old.ID, true, old.Fingerprint); code != http.StatusConflict {
		t.Fatalf("an approval for the old channel must be refused, got %d", code)
	}
	if w.sends() != 0 || w.effect(ph16BriefingKey) != "" {
		t.Fatalf("an approval for one channel must not send to another: %d sends", w.sends())
	}
	if got := w.str(`SELECT status FROM autopilot_proposals WHERE id=$1`, old.ID); got != autopilot.ProposalCancelled {
		t.Fatalf("the old proposal must be cancelled, is %s", got)
	}
	w.eval()
	w.evalAt("2026-03-13 09:10")
	// The new destination is asked about again, and its own approval sends there only.
	fresh := w.proposalFor(ph16BriefingKey)
	if fresh == nil || !strings.Contains(string(fresh.Payload), ph16OtherStaff) {
		t.Fatalf("the new destination must be proposed again: %+v", fresh)
	}
	w.approve(ph16BriefingKey)
	w.eval()
	if w.fake.delivered(ph16OtherStaff) != 1 || w.fake.delivered(apStaffChannel) != 0 {
		t.Fatalf("the newly approved briefing goes to the new channel only: old %d, new %d", w.fake.delivered(apStaffChannel), w.fake.delivered(ph16OtherStaff))
	}

	// After the claim, in Autopilot mode: the send that was about to go to the old channel is cancelled.
	w = newPH16World(t)
	w.savePolicy(briefingPolicy(true))
	w.mode("AUTOPILOT")
	w.at("2026-03-13 09:05")
	w.a.autopilotHooks.beforeDispatch = once(func() {
		st := w.target().State
		p := st.Policy
		p.PrivateChannelID = ph16OtherStaff
		if _, err := w.a.Autopilot.SavePolicy(context.Background(), w.f.InstallationID, st.Version, p, "tester", w.clock()); err != nil {
			t.Error(err)
		}
	})
	w.eval()
	w.a.autopilotHooks.beforeDispatch = nil
	if w.sends() != 0 || w.effect(ph16BriefingKey) != repository.EffectCancelled {
		t.Fatalf("a destination change after the claim cancels the send: %d sends, %s", w.sends(), w.effect(ph16BriefingKey))
	}
}

// Characterization: a reminder approved ahead of time names the Events route, not a channel.
// If the route is pointed at another channel before the reminder is due, the reminder follows
// the route under the same approval. (Listed as an owner decision in the decision log.)
func TestPH16ApprovedReminderFollowsTheEventsRoute(t *testing.T) {
	const key = "raid-reminder:weekend-raids:2026-03-13:60"
	w := newPH16World(t)
	w.savePolicy(raidPolicy(false))
	w.mode("ASSISTED")
	w.evalAt("2026-03-13 14:00")
	p := w.approve(key)
	if strings.Contains(string(p.Payload), apEventsChannel) || !strings.Contains(strings.ReplaceAll(string(p.Payload), " ", ""), `"route":"EVENTS"`) {
		t.Fatalf("the proposal names the route, not the channel: %s", p.Payload)
	}
	w.a.autopilotHooks.reminderChannel = func(context.Context, repository.AutopilotTarget, string) (string, error) { return ph16OtherStaff, nil }
	w.evalAt("2026-03-13 17:00")
	w.eval()
	if w.sends() != 1 {
		t.Fatalf("the reminder is sent once, got %d", w.sends())
	}
	if w.fake.delivered(ph16OtherStaff) != 1 || w.fake.delivered(apEventsChannel) != 0 {
		t.Fatalf("characterization: the reminder follows the route to its current channel: old %d, new %d", w.fake.delivered(apEventsChannel), w.fake.delivered(ph16OtherStaff))
	}
	// The route gone entirely: nothing is sent, and there is no fallback channel.
	w = newPH16World(t)
	w.savePolicy(raidPolicy(true))
	w.mode("AUTOPILOT")
	w.a.autopilotHooks.reminderChannel = func(context.Context, repository.AutopilotTarget, string) (string, error) { return "", nil }
	w.evalAt("2026-03-13 17:00")
	w.evalAt("2026-03-13 17:05")
	if w.sends() != 0 {
		t.Fatalf("with no events channel nothing is sent anywhere, got %d sends", w.sends())
	}
	if !w.needs()["NO_REMINDER_CHANNEL"] {
		t.Fatalf("the missing channel must be shown: %v", w.needs())
	}
}

// --- rate limits ---------------------------------------------------------------------------------------------------

func TestPH16RepeatedRateLimitsOnAnApprovedSend(t *testing.T) {
	w := newPH16World(t)
	w.savePolicy(briefingPolicy(false))
	w.mode("ASSISTED")
	w.evalAt("2026-03-13 09:05")
	w.fake.sendErr = func(int) (error, bool) { return apRESTError(http.StatusTooManyRequests, 0), false }
	w.approve(ph16BriefingKey) // the approval sends at once: this is the first attempt
	attemptAt := []string{"09:05"}
	for m := 6; m < 50; m++ {
		before := w.sends()
		w.evalAt(fmt.Sprintf("2026-03-13 09:%02d", m))
		if w.sends() != before {
			attemptAt = append(attemptAt, fmt.Sprintf("09:%02d", m))
		}
	}
	if w.sends() != repository.AutopilotMaxAttempts || w.fake.delivered(apStaffChannel) != 0 {
		t.Fatalf("attempts are bounded at %d, got %d (%v)", repository.AutopilotMaxAttempts, w.sends(), attemptAt)
	}
	if strings.Join(attemptAt, ",") != "09:05,09:07,09:09" {
		t.Fatalf("retries wait two minutes each: %v", attemptAt)
	}
	if w.effect(ph16BriefingKey) != repository.EffectFailed {
		t.Fatalf("after the last attempt the effect is closed as failed: %s", w.effect(ph16BriefingKey))
	}
	// Nothing is offered or sent again for that occurrence once Discord answers.
	w.fake.sendErr = nil
	w.evalAt("2026-03-13 10:00")
	if w.sends() != repository.AutopilotMaxAttempts || w.proposals(ph16BriefingKey) != 1 {
		t.Fatal("a failed occurrence is settled")
	}

	// One rate limit, then an answer: one message.
	w = newPH16World(t)
	w.savePolicy(briefingPolicy(false))
	w.mode("ASSISTED")
	w.evalAt("2026-03-13 09:05")
	w.fake.sendErr = func(n int) (error, bool) {
		if n == 1 {
			return apRESTError(http.StatusTooManyRequests, 0), false
		}
		return nil, true
	}
	w.approve(ph16BriefingKey)
	for m := 5; m < 15; m++ {
		w.evalAt(fmt.Sprintf("2026-03-13 09:%02d", m))
	}
	if w.sends() != 2 || w.fake.delivered(apStaffChannel) != 1 || w.proposal(ph16BriefingKey) != autopilot.ProposalDone {
		t.Fatalf("a retried send lands once: %d sends, %d delivered, proposal %s", w.sends(), w.fake.delivered(apStaffChannel), w.proposal(ph16BriefingKey))
	}
}

// --- duplicate workers ---------------------------------------------------------------------------------------------

// everythingDue is a policy whose briefing, panel, event and reminder are all due on Friday
// 13 March at 09:00 local.
func ph16EverythingDue() autopilot.Policy {
	p := briefingPolicy(true)
	p.ReminderRoute = "EVENTS"
	p.Panel = autopilot.PanelPolicy{Enabled: true, Repair: true, Unattended: true}
	p.Events = []autopilot.EventRule{{ID: "morning", Enabled: true, TemplateKey: "KILL_FRENZY", Days: []int{5}, StartLocal: "09:00", WindowMinutes: 30, DurationMinutes: 60, Unattended: true}}
	p.RaidWindows = []autopilot.RaidWindow{{ID: "morning-raids", Enabled: true, Days: []int{5}, StartLocal: "10:00", EndLocal: "12:00", ReminderMinutes: []int{60}, ReminderUnattended: true}}
	return p
}

func (w *ph16World) assertEachEffectOnce(t *testing.T, when string) {
	t.Helper()
	if dup := w.count(`SELECT COUNT(*) FROM (SELECT action,business_key FROM autopilot_effects WHERE installation_id=$1 GROUP BY 1,2 HAVING COUNT(*)>1) d`, w.f.InstallationID); dup != 0 {
		t.Fatalf("%s: a logical effect has more than one row", when)
	}
	if staff, public, events := w.fake.delivered(apStaffChannel), w.fake.delivered(apEventsChannel), w.events(); staff != 2 || public != 1 || events != 1 || w.sends() != 3 {
		t.Fatalf("%s: one panel, one briefing, one reminder and one event must exist: %d private, %d public, %d events, %d send attempts", when, staff, public, events, w.sends())
	}
	if done := w.effects(repository.EffectDone); done != 4 {
		t.Fatalf("%s: four effects are done, got %d", when, done)
	}
}

func TestPH16DuplicateWorkersTakeEachEffectOnce(t *testing.T) {
	w := newPH16World(t)
	ctx := context.Background()
	w.savePolicy(ph16EverythingDue())
	w.mode("AUTOPILOT")
	w.at("2026-03-13 09:02")
	var wg sync.WaitGroup
	for round := 0; round < 3; round++ {
		for i := 0; i < 8; i++ {
			wg.Add(1)
			worker := w.worker()
			target := w.target() // each process loads its own copy, as the real worker does
			go func() { defer wg.Done(); worker.autopilotEvaluate(ctx, target, w.clock()) }()
		}
		wg.Wait()
	}
	w.assertEachEffectOnce(t, "eight workers at once")

	// The claim itself: sixteen simultaneous claims of one key, one winner.
	var won atomic.Int32
	now := w.clock()
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, err := w.a.Autopilot.ClaimEffect(ctx, w.f.InstallationID, string(autopilot.ActionDailyBriefing), "briefing:fixture", "AUTOPILOT", nil, now); err == nil && ok {
				won.Add(1)
			}
		}()
	}
	wg.Wait()
	if won.Load() != 1 {
		t.Fatalf("one of sixteen simultaneous claims wins, got %d", won.Load())
	}
	if _, err := w.a.DB.Pool.Exec(ctx, `DELETE FROM autopilot_effects WHERE installation_id=$1 AND business_key='briefing:fixture'`, w.f.InstallationID); err != nil {
		t.Fatal(err)
	}

	// The same logical job never takes effect twice, whatever happens next.
	steps := []struct {
		name string
		do   func()
	}{
		{"a restarted bot", func() { w.worker().autopilotEvaluate(ctx, w.target(), w.clock()) }},
		{"the settings saved again", func() { w.savePolicy(ph16EverythingDue()) }},
		{"pause and resume", func() { w.pause(false); w.eval(); w.pause(true) }},
		{"Off and back to Autopilot", func() { w.mode("OFF"); w.eval(); w.mode("AUTOPILOT") }},
		{"Observe and back to Autopilot", func() { w.mode("OBSERVE"); w.eval(); w.mode("AUTOPILOT") }},
		{"the clock set back before the due time", func() { w.at("2026-03-13 08:58"); w.eval(); w.at("2026-03-13 09:01") }},
		{"the emergency stop set and lifted", func() {
			_, _ = w.a.Autopilot.SetGlobalStop(ctx, true, "fixture", "tester", w.clock())
			w.eval()
			_, _ = w.a.Autopilot.SetGlobalStop(ctx, false, "", "tester", w.clock())
		}},
	}
	t.Cleanup(func() { _, _ = w.a.Autopilot.SetGlobalStop(ctx, false, "", "tester", time.Now()) })
	for i, s := range steps {
		s.do()
		w.eval()
		w.setNow(w.at("2026-03-13 09:03").Add(time.Duration(i) * time.Minute))
		w.eval()
		w.worker().autopilotEvaluate(ctx, w.target(), w.clock())
		w.assertEachEffectOnce(t, "after "+s.name)
	}
}

// --- competing recurring rules -------------------------------------------------------------------------------------

func ph16TwoRules() autopilot.Policy {
	p, _ := autopilot.Preset(autopilot.PresetCustom)
	for _, id := range []string{"alpha", "bravo"} {
		p.Events = append(p.Events, autopilot.EventRule{ID: id, Enabled: true, TemplateKey: "KILL_FRENZY", Days: []int{5}, StartLocal: "19:00", WindowMinutes: 30, DurationMinutes: 60, Unattended: true})
	}
	return p
}

// Two rules due at the same moment, two processes, the worst interleaving that can be forced:
// the second process starts its rule while the first holds its claim. One event starts.
func TestPH16CompetingRulesAcrossTwoProcessesStartOneEvent(t *testing.T) {
	w := newPH16World(t)
	ctx := context.Background()
	w.savePolicy(ph16TwoRules())
	w.mode("AUTOPILOT")
	w.at("2026-03-13 19:02")
	first, second := w.worker(), w.worker()
	target := w.target()
	first.autopilotHooks.beforeDispatch = once(func() { second.autopilotEvaluate(ctx, target, w.clock()) })
	first.autopilotEvaluate(ctx, target, w.clock())
	w.eval()
	w.evalAt("2026-03-13 19:10")
	if n := w.events(); n != 1 {
		t.Fatalf("two rules for the same time start one event, got %d", n)
	}
	a, b := w.effect("event:alpha:2026-03-13"), w.effect("event:bravo:2026-03-13")
	if !(a == repository.EffectDone && b == repository.EffectSkipped) && !(a == repository.EffectSkipped && b == repository.EffectDone) {
		t.Fatalf("one rule runs and the other is skipped with a reason: alpha %s, bravo %s", a, b)
	}
	if n := w.count(`SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1 AND outcome='SKIPPED' AND detail LIKE '%already%'`, w.f.InstallationID); n != 1 {
		t.Fatalf("the skipped rule says which event was in its way, got %d lines", n)
	}

	// Truly simultaneous processes. Until Phase 2 this was a documented limit (two events could
	// start inside the moment between one process's last read and its insert, and this test
	// allowed two). Starting an event is now serialized per Discord server, so exactly one
	// event exists, and no rule starts its own occurrence twice.
	for round := 0; round < 5; round++ {
		w := newPH16World(t)
		w.savePolicy(ph16TwoRules())
		w.mode("AUTOPILOT")
		w.at("2026-03-13 19:02")
		var wg sync.WaitGroup
		for i := 0; i < 6; i++ {
			wg.Add(1)
			worker := w.worker()
			target := w.target() // each process loads its own copy, as the real worker does
			go func() { defer wg.Done(); worker.autopilotEvaluate(ctx, target, w.clock()) }()
		}
		wg.Wait()
		if n := w.count(`SELECT COALESCE(MAX(n),0) FROM (SELECT COUNT(*) n FROM competitive_events WHERE guild_id=$1 GROUP BY created_by_discord_user_id) c`, w.guildID); n != 1 {
			t.Fatalf("a rule must never start its own occurrence twice, one did %d times", n)
		}
		if w.events() != 1 {
			t.Fatalf("exactly one event may exist, got %d", w.events())
		}
	}
}

// --- maintenance ---------------------------------------------------------------------------------------------------

func TestPH16MaintenanceTransitions(t *testing.T) {
	maintenance := func(on *atomic.Bool) func(time.Time) autopilot.Evidence {
		return func(now time.Time) autopilot.Evidence {
			e := apHealthy(12)(now)
			if on.Load() {
				e.Maintenance = autopilot.Yes
			}
			return e
		}
	}
	const key = "event:friday-frenzy:2026-03-13"

	// Maintenance on before the decision: the event waits, with the reason, and starts once when
	// maintenance ends inside its window.
	w := newPH16World(t)
	var on atomic.Bool
	on.Store(true)
	w.setEvidence(maintenance(&on))
	p := eventPolicy(true)
	p.Events[0].Announce = false
	w.savePolicy(p)
	w.mode("AUTOPILOT")
	for _, at := range []string{"2026-03-13 19:00", "2026-03-13 19:05", "2026-03-13 19:10"} {
		w.evalAt(at)
	}
	if w.events() != 0 || w.effect(key) != "" {
		t.Fatalf("nothing starts during maintenance: %d events", w.events())
	}
	if n := w.count(`SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1 AND business_key=$2 AND outcome='WAITING' AND detail ILIKE '%maintenance%'`, w.f.InstallationID, key); n != 1 {
		t.Fatalf("the wait is on the timeline once with its reason, got %d lines", n)
	}
	on.Store(false)
	w.evalAt("2026-03-13 19:15")
	w.evalAt("2026-03-13 19:20")
	if w.events() != 1 {
		t.Fatalf("the event starts once when maintenance ends inside its window, got %d", w.events())
	}

	// Maintenance that outlasts the window: the occurrence never starts.
	w = newPH16World(t)
	var stays atomic.Bool
	stays.Store(true)
	w.setEvidence(maintenance(&stays))
	w.savePolicy(p)
	w.mode("AUTOPILOT")
	for m := 0; m < 35; m += 5 {
		w.evalAt(fmt.Sprintf("2026-03-13 19:%02d", m))
	}
	stays.Store(false)
	w.evalAt("2026-03-13 19:35")
	w.evalAt("2026-03-13 20:00")
	if w.events() != 0 {
		t.Fatalf("an occurrence whose window passed in maintenance is not started late, got %d events", w.events())
	}

	// Maintenance flipping while four processes evaluate: never more than one event.
	w = newPH16World(t)
	var flip atomic.Bool
	w.setEvidence(maintenance(&flip))
	w.savePolicy(p)
	w.mode("AUTOPILOT")
	w.at("2026-03-13 19:02")
	stop := make(chan struct{})
	var toggler, wg sync.WaitGroup
	toggler.Add(1)
	go func() {
		defer toggler.Done()
		for {
			select {
			case <-stop:
				return
			default:
				flip.Store(!flip.Load())
				time.Sleep(200 * time.Microsecond)
			}
		}
	}()
	for round := 0; round < 6; round++ {
		for i := 0; i < 4; i++ {
			wg.Add(1)
			worker := w.worker()
			target := w.target() // each process loads its own copy, as the real worker does
			go func() { defer wg.Done(); worker.autopilotEvaluate(context.Background(), target, w.clock()) }()
		}
		wg.Wait()
	}
	close(stop)
	toggler.Wait()
	flip.Store(false)
	w.eval()
	if w.events() != 1 {
		t.Fatalf("a maintenance switch racing the workers yields exactly one event in the end, got %d", w.events())
	}
}

// Maintenance is read again after the claim, immediately before the send. Maintenance switched
// on after the claim holds that send exactly as it would have a moment earlier: the reminder
// waits, and is sent once if maintenance ends inside its ten minutes.
//
// (Until Phase 2 this test pinned the opposite: maintenance was read once per evaluation and
// the reminder claimed before it began was still sent. That was owner decision 1 of the Phase 1
// decision log; the Phase 2 brief asks for the re-read.)
func TestPH16MaintenanceSwitchedOnAfterTheClaim(t *testing.T) {
	w := newPH16World(t)
	var on atomic.Bool
	w.setEvidence(func(now time.Time) autopilot.Evidence {
		e := apHealthy(12)(now)
		if on.Load() {
			e.Maintenance = autopilot.Yes
		}
		return e
	})
	w.savePolicy(raidPolicy(true))
	w.mode("AUTOPILOT")
	w.at("2026-03-13 17:00")
	w.a.autopilotHooks.beforeDispatch = once(func() { on.Store(true) })
	w.eval()
	w.a.autopilotHooks.beforeDispatch = nil
	if w.fake.delivered(apEventsChannel) != 0 || w.sends() != 0 {
		t.Fatalf("a reminder claimed just before maintenance began is held, not sent: %d delivered, %d sends", w.fake.delivered(apEventsChannel), w.sends())
	}
	if st := w.effect("raid-reminder:weekend-raids:2026-03-13:60"); st != "" {
		t.Fatalf("the held reminder is waiting again, with no claim left on it, got %s", st)
	}
	// Maintenance ends inside the reminder's ten minutes: it is sent, once.
	on.Store(false)
	w.evalAt("2026-03-13 17:04")
	w.evalAt("2026-03-13 17:06")
	if w.fake.delivered(apEventsChannel) != 1 || w.sends() != 1 {
		t.Fatalf("the held reminder is sent once when maintenance ends in time: %d delivered, %d sends", w.fake.delivered(apEventsChannel), w.sends())
	}
	// Maintenance again: the 15-minute reminder is held, and dropped when its time has passed.
	on.Store(true)
	w.evalAt("2026-03-13 17:45")
	w.evalAt("2026-03-13 17:50")
	w.evalAt("2026-03-13 17:56")
	if w.sends() != 1 {
		t.Fatalf("the 15-minute reminder is held by maintenance, got %d sends", w.sends())
	}
}

// --- the downstream event announcer --------------------------------------------------------------------------------

// Autopilot does not post event announcements. It creates the event; the existing announcer,
// which is not part of Autopilot, picks it up from its own queue. This test stops at that
// boundary: what Autopilot leaves in the queue, and that Autopilot's switches do not reach it.
func TestPH16DownstreamEventAnnouncerIsSeparate(t *testing.T) {
	ctx := context.Background()
	w := newPH16World(t)
	w.savePolicy(eventPolicy(true)) // announce: true
	w.mode("AUTOPILOT")
	w.evalAt("2026-03-13 19:05")
	if w.events() != 1 || w.sends() != 0 {
		t.Fatalf("Autopilot creates the event and sends nothing itself: %d events, %d sends", w.events(), w.sends())
	}
	pending, err := w.a.Events.PendingEventAnnouncements(ctx, w.guildID, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("one announcement is queued for the announcer: %+v %v", pending, err)
	}
	q := pending[0]
	if q.Kind != "STARTED" || q.FirstPoints != 0 || q.SecondPoints != 0 || q.ThirdPoints != 0 {
		t.Fatalf("the queued card is a start card with no prizes: %+v", q)
	}
	card := discord.BuildEventAnnouncementEmbed(discord.EventAnnouncementCard{Kind: q.Kind, Name: q.Event.Name, Description: q.Event.Description, Type: q.Event.Type,
		Config: q.Event.Config, StartsAt: q.Event.StartsAt, EndsAt: q.Event.EndsAt, Prizes: [3]int{q.FirstPoints, q.SecondPoints, q.ThirdPoints}})
	text := card.Title + " " + card.Description
	for _, f := range card.Fields {
		text += " " + f.Name + " " + f.Value
	}
	if !strings.Contains(text, q.Event.Name) || strings.Contains(text, "@everyone") || strings.Contains(text, "@here") {
		t.Fatalf("the card names the event and pings nobody: %q", text)
	}
	// With no announcer attached (as in every Autopilot test) nothing is posted and the queue keeps it.
	w.a.publishEventAnnouncements(ctx, w.guildID, w.clock())
	if w.sends() != 0 {
		t.Fatal("Autopilot's messenger is never used for announcements")
	}

	// Characterization: the queue is the announcer's own. Pause, Observe, Off and the emergency
	// stop, all set after the event exists, do not take the card out of it.
	t.Cleanup(func() { _, _ = w.a.Autopilot.SetGlobalStop(ctx, false, "", "tester", time.Now()) })
	for _, step := range []struct {
		name string
		do   func()
	}{
		{"pause", func() { w.pause(false) }},
		{"Observe", func() { w.mode("OBSERVE") }},
		{"Off", func() { w.mode("OFF") }},
		{"emergency stop", func() { _, _ = w.a.Autopilot.SetGlobalStop(ctx, true, "fixture", "tester", w.clock()) }},
	} {
		step.do()
		if pending, _ := w.a.Events.PendingEventAnnouncements(ctx, w.guildID, 10); len(pending) != 1 {
			t.Fatalf("characterization: %s does not recall a queued announcement, queue has %d", step.name, len(pending))
		}
	}
	// Characterization: the card leaves the queue only when the announcer stamps it. A post whose
	// stamp is lost is therefore still queued (at-least-once).
	if err := w.a.Events.MarkEventAnnounced(ctx, w.guildID, q.Event.ID, "STARTED", w.clock()); err != nil {
		t.Fatal(err)
	}
	if pending, _ := w.a.Events.PendingEventAnnouncements(ctx, w.guildID, 10); len(pending) != 0 {
		t.Fatalf("a stamped card is never queued again, queue has %d", len(pending))
	}

	// announce: false queues nothing at all.
	_, _ = w.a.Autopilot.SetGlobalStop(ctx, false, "", "tester", w.clock())
	w = newPH16World(t)
	p := eventPolicy(true)
	p.Events[0].Announce = false
	w.savePolicy(p)
	w.mode("AUTOPILOT")
	w.evalAt("2026-03-13 19:05")
	if pending, _ := w.a.Events.PendingEventAnnouncements(ctx, w.guildID, 10); w.events() != 1 || len(pending) != 0 {
		t.Fatalf("an event with announcements off is never queued: %d events, %d queued", w.events(), len(pending))
	}
}
