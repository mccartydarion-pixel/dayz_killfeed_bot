//go:build integration

package app

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/autopilot"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Regression tests for the findings of the Autopilot code review. Same fakes and the same
// disposable database as autopilot_integration_test.go.

func (w *autopilotWorld) pause(resume bool) {
	w.t.Helper()
	h, path := w.a.handleAutopilotPause, "/autopilot/pause"
	if resume {
		h, path = w.a.handleAutopilotResume, "/autopilot/resume"
	}
	if rr := w.call(h, http.MethodPost, w.path(path), w.f.OwnerDiscordID, nil, nil); rr.Code != http.StatusOK {
		w.t.Fatalf("%s: %d %s", path, rr.Code, rr.Body.String())
	}
}

func (w *autopilotWorld) proposalFor(key string) *repository.AutopilotProposal {
	w.t.Helper()
	for _, p := range w.openProposals() {
		if p.BusinessKey == key {
			p := p
			return &p
		}
	}
	return nil
}

// An approval given ahead of time does not outlive a pause or a switch to Off.
func TestAutopilotApprovalDoesNotSurviveAPauseOrOff(t *testing.T) {
	const key = "raid-reminder:weekend-raids:2026-03-13:60"
	for _, how := range []string{"pause", "off"} {
		w := newAutopilotWorld(t)
		w.savePolicy(raidPolicy(false))
		w.mode("ASSISTED")
		w.at("2026-03-13 14:00") // the 60-minute reminder is due at 17:00
		w.eval()
		p := w.proposalFor(key)
		if p == nil {
			t.Fatalf("%s: the reminder must be offered ahead of its time: %+v", how, w.openProposals())
		}
		if code := w.decide(w.f.OwnerDiscordID, p.ID, true, p.Fingerprint); code != http.StatusOK {
			t.Fatalf("%s: approve: %d", how, code)
		}
		if how == "pause" {
			w.pause(false)
			w.pause(true)
		} else {
			w.mode("OFF")
			w.mode("ASSISTED")
		}
		if n := w.count(`SELECT COUNT(*) FROM autopilot_proposals WHERE installation_id=$1 AND status='APPROVED'`, w.f.InstallationID); n != 0 {
			t.Fatalf("%s: %d approvals survived", how, n)
		}
		w.at("2026-03-13 17:00")
		w.eval()
		w.eval()
		if n := w.fake.delivered(apEventsChannel); n != 0 {
			t.Fatalf("%s: the reminder was posted on an approval from before: %d", how, n)
		}
		if w.proposalFor(key) == nil {
			t.Fatalf("%s: the reminder must be offered again for a new approval", how)
		}
	}
}

// A retry of an approved action is sent only while the approval still covers it.
func TestAutopilotRetryNeedsItsApprovalToStillHold(t *testing.T) {
	start := func() (*autopilotWorld, repository.AutopilotProposal) {
		w := newAutopilotWorld(t)
		w.savePolicy(briefingPolicy(false))
		w.mode("ASSISTED")
		w.at("2026-03-13 09:05")
		w.eval()
		open := w.openProposals()
		if len(open) != 1 {
			t.Fatalf("one proposal expected, got %d", len(open))
		}
		// The first attempt is rate limited: proven not sent, queued for a retry.
		w.fake.sendErr = func(n int) (error, bool) {
			if n == 1 {
				return apRESTError(http.StatusTooManyRequests, 0), false
			}
			return nil, true
		}
		if code := w.decide(w.f.OwnerDiscordID, open[0].ID, true, open[0].Fingerprint); code != http.StatusOK {
			t.Fatalf("approve: %d", code)
		}
		w.eval()
		if w.effects(repository.EffectRetry) != 1 || w.fake.delivered(apStaffChannel) != 0 {
			t.Fatalf("the first attempt must be queued for a retry: %d retry, %d delivered", w.effects(repository.EffectRetry), w.fake.delivered(apStaffChannel))
		}
		return w, open[0]
	}

	// Nothing changed: the retry goes out under the same approval.
	w, _ := start()
	w.at("2026-03-13 09:08")
	w.eval()
	if w.fake.delivered(apStaffChannel) != 1 || w.effects(repository.EffectDone) != 1 {
		t.Fatalf("the retry must be sent once: %d delivered", w.fake.delivered(apStaffChannel))
	}

	// The settings were saved between the attempts: the approval no longer covers the retry.
	w, p := start()
	changed := briefingPolicy(false)
	changed.Briefing.LocalTime = "09:01"
	w.savePolicy(changed)
	for _, at := range []string{"2026-03-13 09:08", "2026-03-13 09:10", "2026-03-13 09:12"} {
		w.at(at)
		w.eval()
	}
	if n := w.fake.delivered(apStaffChannel); n != 0 {
		t.Fatalf("a retry was sent under an approval the settings change ended: %d", n)
	}
	if w.effects(repository.EffectCancelled) != 1 {
		t.Fatal("the queued retry must be cancelled")
	}
	if got, err := w.a.Autopilot.Proposal(context.Background(), w.f.InstallationID, p.ID); err != nil || got.Status != autopilot.ProposalCancelled {
		t.Fatalf("the proposal must be cancelled: %+v %v", got, err)
	}
}

// Two rules that become due in the same evaluation start one event, not two overlapping ones.
func TestAutopilotTwoEventRulesDueTogetherStartOneEvent(t *testing.T) {
	w := newAutopilotWorld(t)
	p := eventPolicy(true)
	second := p.Events[0]
	second.ID = "friday-frenzy-2"
	p.Events = append(p.Events, second)
	w.savePolicy(p)
	w.mode("AUTOPILOT")
	w.at("2026-03-13 19:01")
	w.eval()
	w.eval()
	if n := w.events(); n != 1 {
		t.Fatalf("one event must be running, got %d", n)
	}
	if w.effects(repository.EffectDone) != 1 || w.effects(repository.EffectSkipped) != 1 {
		t.Fatalf("one rule runs and the other yields: %d done, %d skipped", w.effects(repository.EffectDone), w.effects(repository.EffectSkipped))
	}
	if n := w.count(`SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1 AND outcome='SKIPPED' AND detail LIKE '%already active%'`, w.f.InstallationID); n != 1 {
		t.Fatalf("the skip must be explained once, got %d", n)
	}
}

// A cooldown that ends inside the start window only delays the event; it does not cancel it.
func TestAutopilotCooldownEndingInsideTheWindowStillRuns(t *testing.T) {
	w := newAutopilotWorld(t)
	p := eventPolicy(true)
	p.Events[0].Days = []int{0, 1, 2, 3, 4, 5, 6}
	p.Events[0].WindowMinutes = 60
	p.Events[0].CooldownHours = 24
	w.savePolicy(p)
	w.mode("AUTOPILOT")
	w.at("2026-03-13 19:05")
	w.eval()
	if w.events() != 1 {
		t.Fatal("Friday's event must be created")
	}
	w.at("2026-03-14 19:00") // 23h55m after Friday's: still cooling down
	w.eval()
	if w.events() != 1 || w.effects(repository.EffectSkipped) != 0 {
		t.Fatalf("during the cooldown nothing is created and nothing is settled: %d events, %d skipped", w.events(), w.effects(repository.EffectSkipped))
	}
	w.at("2026-03-14 19:06") // the cooldown has passed and the window is still open
	w.eval()
	if w.events() != 2 {
		t.Fatalf("Saturday's event must be created once the cooldown has passed, got %d events", w.events())
	}
}

// A panic while evaluating one installation is contained to it.
func TestAutopilotPanicInOneInstallationDoesNotStopTheTick(t *testing.T) {
	w := newAutopilotWorld(t)
	w.savePolicy(briefingPolicy(true))
	w.mode("AUTOPILOT")
	now := w.at("2026-03-13 09:05")
	w.a.autopilotHooks.evidence = func(context.Context, repository.AutopilotTarget, time.Time) autopilot.Evidence {
		panic("bad data")
	}
	before := w.a.autopilotMetrics.failures.Load()
	w.a.autopilotTick(context.Background(), now)
	if w.a.autopilotMetrics.failures.Load() == before {
		t.Fatal("the panic must be counted")
	}
	if got := w.a.autopilotMetrics.lastTickUnix.Load(); got != now.Unix() {
		t.Fatalf("the tick must run to its end after one installation panicked: last tick %d, want %d", got, now.Unix())
	}
}

// Observe and Paused do not keep editing the panel: one edit shows the new state, then none.
func TestAutopilotObserveAndPausedDoNotKeepEditingThePanel(t *testing.T) {
	w := newAutopilotWorld(t)
	p, _ := autopilot.Preset(autopilot.PresetCustom)
	p.PrivateChannelID = apStaffChannel
	p.Panel = autopilot.PanelPolicy{Enabled: true, Unattended: true}
	w.savePolicy(p)
	w.mode("AUTOPILOT")
	inst := w.f.InstallationID
	minute := 0
	step := func(n int) {
		for i := 0; i < n; i++ {
			minute++
			w.setNow(time.Date(2026, 3, 13, 14, 0, 0, 0, time.UTC).Add(time.Duration(minute) * time.Minute))
			w.eval()
		}
	}
	churn := func() { // what the panel shows keeps changing
		for i, players := range []int{3, 21, 7, 30} {
			w.evidence[inst] = apHealthy(players + i)
			step(3)
		}
	}
	step(1)
	if w.fake.delivered(apStaffChannel) != 1 {
		t.Fatal("the panel is posted once")
	}

	w.mode("OBSERVE")
	_, shown := w.fake.counts()
	if shown != 1 {
		t.Fatalf("switching to Observe edits the panel once to show it, got %d edits", shown)
	}
	if title := w.fake.titles(apStaffChannel)[0]; !strings.Contains(title, "Observe") {
		t.Fatalf("the panel must show Observe: %q", title)
	}
	churn()
	if _, edits := w.fake.counts(); edits != shown {
		t.Fatalf("Observe must not edit the panel again: %d edits after the one that showed the state", edits-shown)
	}

	w.mode("AUTOPILOT")
	step(1)
	w.pause(false)
	_, shown = w.fake.counts()
	if title := w.fake.titles(apStaffChannel)[0]; !strings.Contains(title, "Paused") {
		t.Fatalf("the panel must show Paused: %q", title)
	}
	churn()
	if _, edits := w.fake.counts(); edits != shown {
		t.Fatalf("a paused Autopilot must not edit the panel again: %d more edits", edits-shown)
	}
	if attempts, _ := w.fake.counts(); attempts != 1 {
		t.Fatalf("no new message is ever posted for this, got %d sends", attempts)
	}
}

// While service is paused for billing Autopilot sends nothing, and says why.
func TestAutopilotDoesNothingWhileServiceIsPausedForBilling(t *testing.T) {
	w := newAutopilotWorld(t)
	p := briefingPolicy(true)
	p.Panel = autopilot.PanelPolicy{Enabled: true, Unattended: true}
	p.ReminderRoute = "EVENTS"
	p.RaidWindows = raidPolicy(true).RaidWindows
	w.savePolicy(p)
	w.mode("AUTOPILOT")
	paused, lookupFails := true, false
	w.a.autopilotHooks.billingPaused = func(context.Context, repository.AutopilotTarget) (bool, error) {
		if lookupFails {
			return false, context.DeadlineExceeded
		}
		return paused, nil
	}
	// The worker is stopped by the pause, which on its own would read as a CHAMPIONS fault.
	w.evidence[w.f.InstallationID] = func(now time.Time) autopilot.Evidence {
		e := apHealthy(0)(now)
		e.WorkerRunning = false
		return e
	}
	for _, at := range []string{"2026-03-13 09:05", "2026-03-13 09:06", "2026-03-13 17:00", "2026-03-13 17:01"} {
		w.at(at)
		w.eval()
	}
	if attempts, edits := w.fake.counts(); attempts != 0 || edits != 0 {
		t.Fatalf("nothing may be sent or edited during a billing pause: %d sends, %d edits", attempts, edits)
	}
	v := w.view(w.f.OwnerDiscordID)
	if v.Now.Assessment.Condition != autopilot.CondServicePaused || strings.Contains(v.Now.Assessment.Headline, "CHAMPIONS side") {
		t.Fatalf("the pause must be named, not blamed on CHAMPIONS: %+v", v.Now.Assessment)
	}
	if n := w.count(`SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1 AND outcome='BLOCKED' AND detail LIKE '%paused for billing%'`, w.f.InstallationID); n == 0 {
		t.Fatal("the history must say why nothing was sent")
	}
	// A billing state that cannot be read is treated as paused.
	paused, lookupFails = false, true
	w.at("2026-03-13 09:10")
	w.eval()
	if attempts, _ := w.fake.counts(); attempts != 0 {
		t.Fatalf("an unknown billing state must send nothing, got %d sends", attempts)
	}
	// Paid again: the work that is still due goes out.
	lookupFails = false
	w.evidence[w.f.InstallationID] = apHealthy(12)
	w.at("2026-03-13 09:12")
	w.eval()
	if w.fake.delivered(apStaffChannel) == 0 {
		t.Fatal("after the pause ends Autopilot works again")
	}
}

// With the feature off for an installation, the overview is answered without reading anything.
func TestAutopilotOverviewReadsNothingWhenNotAvailable(t *testing.T) {
	w := newAutopilotWorld(t)
	reads := 0
	w.a.autopilotHooks.evidence = func(_ context.Context, _ repository.AutopilotTarget, now time.Time) autopilot.Evidence {
		reads++
		return apHealthy(12)(now)
	}
	w.a.autopilotHooks.billingPaused = func(context.Context, repository.AutopilotTarget) (bool, error) {
		reads++
		return false, nil
	}
	cfg := *w.a.Config
	cfg.AutopilotEnabled = false
	w.a.Config = &cfg
	v := w.view(w.f.OwnerDiscordID)
	if v.Available {
		t.Fatal("the feature is off")
	}
	if reads != 0 {
		t.Fatalf("an unavailable overview must not read health or billing, got %d reads", reads)
	}
	if v.Now.Assessment.Condition != autopilot.CondUnknown || v.Next == nil || v.NeedsYou == nil || v.Recent == nil {
		t.Fatalf("the unavailable overview must still be well formed and claim nothing: %+v", v.Now.Assessment)
	}
	cfg.AutopilotEnabled = true
	if v := w.view(w.f.OwnerDiscordID); !v.Available || reads == 0 {
		t.Fatalf("with the feature on the overview reads as before: available %v, %d reads", v.Available, reads)
	}
}

// A send whose answer was lost is looked for where it was sent, however the settings or the
// channel have changed since.
func TestAutopilotUnansweredSendIsLookedForWhereItWent(t *testing.T) {
	const otherChannel = "900000000000000003"
	lost := func() *autopilotWorld {
		w := newAutopilotWorld(t)
		w.fake.now = w.clock
		w.savePolicy(briefingPolicy(true))
		w.mode("AUTOPILOT")
		w.at("2026-03-13 09:05")
		w.fake.sendErr = func(int) (error, bool) { return context.DeadlineExceeded, true } // it lands; the answer is lost
		w.eval()
		if w.effects(repository.EffectReview) != 1 || w.fake.delivered(apStaffChannel) != 1 {
			t.Fatal("the briefing must have landed and be under review")
		}
		w.fake.sendErr = nil
		return w
	}

	// The owner points Autopilot at another private channel before the next evaluation.
	w := lost()
	moved := briefingPolicy(true)
	moved.PrivateChannelID = otherChannel
	w.savePolicy(moved)
	for _, at := range []string{"2026-03-13 09:06", "2026-03-13 09:07", "2026-03-13 09:08"} {
		w.at(at)
		w.eval()
	}
	if a, b := w.fake.delivered(apStaffChannel), w.fake.delivered(otherChannel); a != 1 || b != 0 {
		t.Fatalf("the briefing must be found where it went and not sent again: %d in the old channel, %d in the new", a, b)
	}
	if attempts, _ := w.fake.counts(); attempts != 1 || w.effects(repository.EffectDone) != 1 {
		t.Fatalf("one send, confirmed: %d attempts, %d done", attempts, w.effects(repository.EffectDone))
	}

	// Staff post more than a page of messages after it.
	w = lost()
	w.at("2026-03-13 09:06")
	w.fake.chatter(apStaffChannel, 2*autopilotFindPage+10)
	w.eval()
	w.at("2026-03-13 09:07")
	w.eval()
	if attempts, _ := w.fake.counts(); attempts != 1 || w.effects(repository.EffectDone) != 1 {
		t.Fatalf("the briefing is found behind newer messages and never re-sent: %d attempts, %d done", attempts, w.effects(repository.EffectDone))
	}

	// So many that the search cannot reach it: that is "unknown", which never sends again.
	w = lost()
	w.at("2026-03-13 09:06")
	w.fake.chatter(apStaffChannel, autopilotFindPages*autopilotFindPage+10)
	w.eval()
	w.at("2026-03-13 09:07")
	w.eval()
	if attempts, _ := w.fake.counts(); attempts != 1 || w.effects(repository.EffectReview) != 1 {
		t.Fatalf("an unreachable message leaves the effect under review: %d attempts, %d review", attempts, w.effects(repository.EffectReview))
	}
}
