//go:build integration

package app

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/autopilot"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The decision matrix: one simulated installation per line, an expected decision written down
// before the run, and the decision the run actually produced. Every line is also a row of the
// decision log (AP_DECISIONS_CSV).

type ap2Scenario struct {
	name string
	// key is the logical effect the scenario is about, expected the status it must end in
	// (NO_CLAIM when nothing may be claimed for it).
	key, gate, expected, uncertainty string
	// outside is how many outside effects (messages sent, events started) the scenario may produce.
	outside int
	run     func(t *testing.T, w *ph16World)
}

func ap2Matrix() []ap2Scenario {
	ctx := context.Background()
	const reminder15 = "raid-reminder:weekend-raids:2026-03-13:15"
	return []ap2Scenario{
		// --- stale content and stale approvals ---
		{name: "approval at the proposal's expiry instant", key: ph16BriefingKey, gate: "ASSISTED; approval attempted at expiry (refused)", expected: "NO_CLAIM", uncertainty: "none",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(briefingPolicy(false))
				w.mode("ASSISTED")
				w.evalAt("2026-03-13 09:05")
				p := w.proposalFor(ph16BriefingKey)
				w.setNow(p.ExpiresAt)
				if code := w.decide(w.f.OwnerDiscordID, p.ID, true, p.Fingerprint); code != http.StatusConflict {
					t.Errorf("an approval at expiry is refused, got %d", code)
				}
				w.eval()
			}},
		{name: "approval one minute before expiry", key: ph16BriefingKey, gate: "ASSISTED; approved inside the proposal's time", expected: repository.EffectDone, uncertainty: "none", outside: 1,
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(briefingPolicy(false))
				w.mode("ASSISTED")
				w.evalAt("2026-03-13 09:05")
				w.at("2026-03-13 14:59")
				w.approve(ph16BriefingKey)
				w.evalAt("2026-03-13 15:01")
			}},
		{name: "content changed after it was proposed (a second server joined)", key: ap2EventKey, gate: "ASSISTED; approval of content that has since changed", expected: "NO_CLAIM", uncertainty: "none",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(eventPolicy(false))
				w.mode("ASSISTED")
				w.evalAt("2026-03-13 19:05")
				old := w.proposalFor(ap2EventKey)
				var server2 int64
				if err := w.a.DB.Pool.QueryRow(ctx, `INSERT INTO game_servers(guild_id, provider, provider_service_id, game, platform, status, organization_id, display_name)
VALUES($1,'NITRADO',$2,'dayz','XBOX','ACTIVE',$3,'Fixture server 2') RETURNING id`, w.guildID, fmt.Sprintf("ap2-%d", time.Now().UnixNano()), w.f.OrgID).Scan(&server2); err != nil {
					t.Fatal(err)
				}
				if _, err := w.a.DB.Pool.Exec(ctx, `INSERT INTO installations(organization_id, discord_guild_connection_id, game_server_id, status) VALUES($1,$2,$3,'READY')`,
					w.f.OrgID, w.f.ConnectionID, server2); err != nil {
					t.Fatal(err)
				}
				w.decide(w.f.OwnerDiscordID, old.ID, true, old.Fingerprint)
				w.eval()
			}},
		{name: "settings changed after the approval", key: ph16BriefingKey, gate: "ASSISTED; approved, then the settings revision moved before the send", expected: "NO_CLAIM", uncertainty: "none",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(briefingPolicy(false))
				w.mode("ASSISTED")
				w.evalAt("2026-03-13 09:05")
				p := w.proposalFor(ph16BriefingKey)
				changed := briefingPolicy(false)
				changed.Briefing.LocalTime = "09:01"
				w.savePolicy(changed)
				if code := w.decide(w.f.OwnerDiscordID, p.ID, true, p.Fingerprint); code != http.StatusConflict {
					t.Errorf("an approval for an earlier settings revision is refused, got %d", code)
				}
				w.eval()
			}},
		// --- route changes ---
		{name: "private channel changed while the proposal was open", key: ph16BriefingKey, gate: "ASSISTED; approval names the old channel (refused)", expected: "NO_CLAIM", uncertainty: "none",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(briefingPolicy(false))
				w.mode("ASSISTED")
				w.evalAt("2026-03-13 09:05")
				old := w.proposalFor(ph16BriefingKey)
				moved := briefingPolicy(false)
				moved.PrivateChannelID = ph16OtherStaff
				w.savePolicy(moved)
				if code := w.decide(w.f.OwnerDiscordID, old.ID, true, old.Fingerprint); code != http.StatusConflict {
					t.Errorf("an approval for the old channel is refused, got %d", code)
				}
			}},
		{name: "private channel changed after the claim", key: ph16BriefingKey, gate: "AUTOPILOT; destination changed between claim and send", expected: repository.EffectCancelled, uncertainty: "none: nothing had been sent",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(briefingPolicy(true))
				w.mode("AUTOPILOT")
				w.at("2026-03-13 09:05")
				w.a.autopilotHooks.beforeDispatch = once(func() {
					st := w.target().State
					p := st.Policy
					p.PrivateChannelID = ph16OtherStaff
					if _, err := w.a.Autopilot.SavePolicy(ctx, w.f.InstallationID, st.Version, p, "tester", w.clock()); err != nil {
						t.Error(err)
					}
				})
				w.eval()
				w.a.autopilotHooks.beforeDispatch = nil
			}},
		{name: "Events route re-pointed after a reminder was approved (kept behaviour, owner decision)", key: ap2Reminder60, gate: "ASSISTED; approved ahead; route now names another channel", expected: repository.EffectDone,
			uncertainty: "policy: the approval names the route, not the channel", outside: 1,
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(raidPolicy(false))
				w.mode("ASSISTED")
				w.evalAt("2026-03-13 14:00")
				w.approve(ap2Reminder60)
				w.a.autopilotHooks.reminderChannel = func(context.Context, repository.AutopilotTarget, string) (string, error) { return ph16OtherStaff, nil }
				w.evalAt("2026-03-13 17:00")
				w.eval()
				if w.fake.delivered(ph16OtherStaff) != 1 || w.fake.delivered(apEventsChannel) != 0 {
					t.Errorf("the reminder follows the route: old %d, new %d", w.fake.delivered(apEventsChannel), w.fake.delivered(ph16OtherStaff))
				}
			}},
		{name: "Events route removed", key: ap2Reminder60, gate: "AUTOPILOT; no events channel is set", expected: repository.EffectFailed, uncertainty: "none: nothing is sent anywhere, there is no fallback channel",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(raidPolicy(true))
				w.mode("AUTOPILOT")
				w.a.autopilotHooks.reminderChannel = func(context.Context, repository.AutopilotTarget, string) (string, error) { return "", nil }
				w.evalAt("2026-03-13 17:00")
				w.evalAt("2026-03-13 17:05")
			}},
		{name: "Events route unreadable", key: ap2Reminder60, gate: "AUTOPILOT; the events channel cannot be read", expected: repository.EffectRetry, uncertainty: "destination unknown: nothing is sent anywhere; proven not sent, so it may be tried again",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(raidPolicy(true))
				w.mode("AUTOPILOT")
				w.a.autopilotHooks.reminderChannel = func(context.Context, repository.AutopilotTarget, string) (string, error) {
					return "", fmt.Errorf("fixture: routes unavailable")
				}
				w.evalAt("2026-03-13 17:00")
				w.evalAt("2026-03-13 17:05")
			}},
		// --- lost permissions ---
		{name: "bot lost permission to post in the channel", key: ph16BriefingKey, gate: "AUTOPILOT; Discord answers 403 Missing Permissions", expected: repository.EffectFailed, uncertainty: "none: refused by Discord, proven not sent", outside: 1,
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(briefingPolicy(true))
				w.mode("AUTOPILOT")
				w.at("2026-03-13 09:05")
				w.fake.sendErr = func(int) (error, bool) { return apRESTError(http.StatusForbidden, 50013), false }
				for i := 0; i < 3; i++ {
					w.eval()
				}
				if w.fake.delivered(apStaffChannel) != 0 {
					t.Error("a refused send delivers nothing")
				}
			}},
		{name: "approver lost the permission before an approval given ahead was used", key: ap2Reminder60, gate: "ASSISTED; approved ahead; approver no longer allowed at the due time", expected: "NO_CLAIM", uncertainty: "none",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(raidPolicy(false))
				w.mode("ASSISTED")
				w.evalAt("2026-03-13 14:00")
				w.approve(ap2Reminder60)
				w.ap2Approver(autopilot.No)
				w.evalAt("2026-03-13 17:00")
				w.evalAt("2026-03-13 17:05")
			}},
		{name: "a member without the permission tries to approve", key: ph16BriefingKey, gate: "ASSISTED; approval by a signed-in member with no role (refused)", expected: "NO_CLAIM", uncertainty: "none",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(briefingPolicy(false))
				w.mode("ASSISTED")
				w.evalAt("2026-03-13 09:05")
				p := w.proposalFor(ph16BriefingKey)
				if code := w.decide("ap2-stranger", p.ID, true, p.Fingerprint); code == http.StatusOK {
					t.Error("a member without the permission must not be able to approve")
				}
				w.eval()
			}},
		// --- pending proposals across mode changes ---
		{name: "open proposal, mode to Observe and back", key: ph16BriefingKey, gate: "ASSISTED -> OBSERVE -> ASSISTED with a proposal open", expected: "NO_CLAIM", uncertainty: "none",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(briefingPolicy(false))
				w.mode("ASSISTED")
				w.evalAt("2026-03-13 09:05")
				old := w.proposalFor(ph16BriefingKey)
				w.mode("OBSERVE")
				w.evalAt("2026-03-13 09:10")
				w.mode("ASSISTED")
				if code := w.decide(w.f.OwnerDiscordID, old.ID, true, old.Fingerprint); code != http.StatusConflict {
					t.Errorf("a proposal that ended with the mode cannot be approved, got %d", code)
				}
				w.evalAt("2026-03-13 09:15")
				if st := w.proposal(ph16BriefingKey); st != autopilot.ProposalCancelled {
					t.Errorf("the proposal is cancelled, is %s", st)
				}
			}},
		{name: "open proposal, mode to Off", key: ph16BriefingKey, gate: "ASSISTED -> OFF with a proposal open", expected: "NO_CLAIM", uncertainty: "none",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(briefingPolicy(false))
				w.mode("ASSISTED")
				w.evalAt("2026-03-13 09:05")
				old := w.proposalFor(ph16BriefingKey)
				w.mode("OFF")
				w.evalAt("2026-03-13 09:10")
				if code := w.decide(w.f.OwnerDiscordID, old.ID, true, old.Fingerprint); code != http.StatusConflict {
					t.Errorf("an approval while Off is refused, got %d", code)
				}
			}},
		{name: "approval given ahead, then Pause and Resume", key: ap2Reminder60, gate: "ASSISTED; approved ahead; paused and resumed before the due time", expected: "NO_CLAIM", uncertainty: "none",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(raidPolicy(false))
				w.mode("ASSISTED")
				w.evalAt("2026-03-13 14:00")
				w.approve(ap2Reminder60)
				w.pause(false)
				w.evalAt("2026-03-13 14:05")
				w.pause(true)
				w.evalAt("2026-03-13 17:00")
				if n := w.count(`SELECT COUNT(*) FROM autopilot_proposals WHERE installation_id=$1 AND status='APPROVED'`, w.f.InstallationID); n != 0 {
					t.Errorf("an approval does not survive a pause, %d did", n)
				}
			}},
		// --- schedule boundaries ---
		{name: "briefing one minute before its time", key: ph16BriefingKey, gate: "AUTOPILOT; 08:59 local, briefing at 09:00", expected: "NO_CLAIM", uncertainty: "none",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(briefingPolicy(true))
				w.mode("AUTOPILOT")
				w.evalAt("2026-03-13 08:59")
			}},
		{name: "briefing at its time exactly", key: ph16BriefingKey, gate: "AUTOPILOT; 09:00 local", expected: repository.EffectDone, uncertainty: "none", outside: 1,
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(briefingPolicy(true))
				w.mode("AUTOPILOT")
				w.evalAt("2026-03-13 09:00")
			}},
		{name: "briefing at the last instant of its six hours", key: ph16BriefingKey, gate: "AUTOPILOT; first evaluation at 15:00 local", expected: repository.EffectDone, uncertainty: "none", outside: 1,
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(briefingPolicy(true))
				w.mode("OBSERVE")
				w.evalAt("2026-03-13 08:00")
				w.at("2026-03-13 08:30")
				w.mode("AUTOPILOT")
				w.evalAt("2026-03-13 15:00")
			}},
		{name: "briefing one minute past its six hours", key: ph16BriefingKey, gate: "AUTOPILOT; first evaluation at 15:01 local", expected: "NO_CLAIM", uncertainty: "none",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(briefingPolicy(true))
				w.mode("OBSERVE")
				w.evalAt("2026-03-13 08:00")
				w.at("2026-03-13 08:30")
				w.mode("AUTOPILOT")
				w.evalAt("2026-03-13 15:01")
			}},
		{name: "reminder one minute before its time", key: ap2Reminder60, gate: "AUTOPILOT; 16:59 local, reminder at 17:00", expected: "NO_CLAIM", uncertainty: "none",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(raidPolicy(true))
				w.mode("AUTOPILOT")
				w.evalAt("2026-03-13 16:59")
			}},
		{name: "reminder at the last instant of its ten minutes", key: ap2Reminder60, gate: "AUTOPILOT; first evaluation at 17:10 local", expected: repository.EffectDone, uncertainty: "none", outside: 1,
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(raidPolicy(true))
				w.mode("AUTOPILOT")
				w.evalAt("2026-03-13 16:00")
				w.evalAt("2026-03-13 17:10")
			}},
		{name: "reminder one minute past its ten minutes", key: ap2Reminder60, gate: "AUTOPILOT; first evaluation at 17:11 local", expected: repository.EffectSkipped, uncertainty: "none",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(raidPolicy(true))
				w.mode("AUTOPILOT")
				w.evalAt("2026-03-13 16:00")
				w.evalAt("2026-03-13 17:11")
			}},
		{name: "event one minute before its window", key: ap2EventKey, gate: "AUTOPILOT; 18:59 local, window opens 19:00", expected: "NO_CLAIM", uncertainty: "none",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(eventPolicy(true))
				w.mode("AUTOPILOT")
				w.evalAt("2026-03-13 18:59")
			}},
		{name: "event at the opening of its window", key: ap2EventKey, gate: "AUTOPILOT; 19:00 local", expected: repository.EffectDone, uncertainty: "none", outside: 1,
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(eventPolicy(true))
				w.mode("AUTOPILOT")
				w.evalAt("2026-03-13 19:00")
			}},
		{name: "event after its window closed", key: ap2EventKey, gate: "AUTOPILOT; first evaluation at 19:31 local, window 19:00-19:30", expected: "NO_CLAIM", uncertainty: "none",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(eventPolicy(true))
				w.mode("AUTOPILOT")
				w.evalAt("2026-03-13 18:00")
				w.evalAt("2026-03-13 19:31")
			}},
		// --- UTC days and server-local days ---
		{name: "Friday rule at 19:02 local, which is already Saturday in UTC", key: ap2EventKey, gate: "AUTOPILOT; local Friday 19:02 = Saturday 00:02 UTC", expected: repository.EffectDone, uncertainty: "none", outside: 1,
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(eventPolicy(true))
				w.mode("AUTOPILOT")
				now := w.at("2026-03-13 19:02")
				if now.UTC().Format("2006-01-02") != "2026-03-14" {
					t.Fatalf("fixture: this instant must fall on the next UTC day, is %s", now.UTC())
				}
				w.eval()
				if w.effect("event:friday-frenzy:2026-03-14") != "" {
					t.Error("the occurrence is named by the server's local day, never the UTC day")
				}
			}},
		{name: "Friday rule on local Thursday evening, which is already Friday in UTC", key: "event:friday-frenzy:2026-03-13", gate: "AUTOPILOT; local Thursday 19:02 = Friday 00:02 UTC", expected: "NO_CLAIM", uncertainty: "none",
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(eventPolicy(true))
				w.mode("AUTOPILOT")
				now := w.at("2026-03-12 19:02")
				if now.UTC().Weekday() != time.Friday {
					t.Fatalf("fixture: this instant must be a Friday in UTC, is %s", now.UTC().Weekday())
				}
				w.eval()
				if w.events() != 0 || w.effect("event:friday-frenzy:2026-03-12") != "" {
					t.Error("a Friday rule must not run on the server's Thursday")
				}
			}},
		{name: "late-evening briefing covers the local day before, not the UTC one", key: "briefing:2026-03-11", gate: "AUTOPILOT; briefing 23:00, local 12 Mar 23:05 = 13 Mar 04:05 UTC", expected: repository.EffectDone, uncertainty: "none", outside: 1,
			run: func(t *testing.T, w *ph16World) {
				p := briefingPolicy(true)
				p.Briefing.LocalTime = "23:00"
				w.at("2026-03-12 22:00")
				w.savePolicy(p)
				w.mode("AUTOPILOT")
				w.evalAt("2026-03-12 23:05")
				if w.effect("briefing:2026-03-12") != "" {
					t.Error("the briefing is named for the local day before, not for the UTC date minus one")
				}
			}},
		// --- unknown insights ---
		{name: "event needs players, and there is no reading of the server", key: ap2EventKey, gate: "AUTOPILOT; player count and game state unknown", expected: "NO_CLAIM", uncertainty: "evidence unknown: unknown is not zero and not healthy",
			run: func(t *testing.T, w *ph16World) {
				w.setEvidence(func(now time.Time) autopilot.Evidence {
					return autopilot.Evidence{Now: now, InstallationStatus: repository.InstallationReady, ServerLinked: true, Maintenance: autopilot.No}
				})
				w.savePolicy(eventPolicy(true))
				w.mode("AUTOPILOT")
				w.evalAt("2026-03-13 19:02")
				w.evalAt("2026-03-13 19:20")
			}},
		{name: "event needs players, and the reading is twenty minutes old", key: ap2EventKey, gate: "AUTOPILOT; player count is stale", expected: "NO_CLAIM", uncertainty: "evidence stale: an old count is not a count",
			run: func(t *testing.T, w *ph16World) {
				w.setEvidence(func(now time.Time) autopilot.Evidence {
					e := apHealthy(12)(now)
					old := now.Add(-20 * time.Minute)
					e.PlayersAt = &old
					return e
				})
				w.savePolicy(eventPolicy(true))
				w.mode("AUTOPILOT")
				w.evalAt("2026-03-13 19:02")
			}},
		{name: "maintenance state cannot be read", key: ap2Reminder60, gate: "AUTOPILOT; maintenance unknown", expected: "NO_CLAIM", uncertainty: "maintenance unknown: treated as possibly on",
			run: func(t *testing.T, w *ph16World) {
				w.setEvidence(func(now time.Time) autopilot.Evidence {
					e := apHealthy(12)(now)
					e.Maintenance = autopilot.Unknown
					return e
				})
				w.savePolicy(raidPolicy(true))
				w.mode("AUTOPILOT")
				w.evalAt("2026-03-13 17:00")
			}},
		{name: "second reminder after the first, same window", key: reminder15, gate: "AUTOPILOT; 15-minute reminder at 17:45", expected: repository.EffectDone, uncertainty: "none", outside: 2,
			run: func(t *testing.T, w *ph16World) {
				w.savePolicy(raidPolicy(true))
				w.mode("AUTOPILOT")
				w.evalAt("2026-03-13 17:00")
				w.evalAt("2026-03-13 17:45")
				w.evalAt("2026-03-13 17:46")
			}},
	}
}

func TestAP2DecisionMatrix(t *testing.T) {
	for _, s := range ap2Matrix() {
		t.Run(s.name, func(t *testing.T) {
			w := newPH16World(t)
			c := ap2Begin(t, w, "matrix: "+s.name)
			s.run(t, w)
			c.row(s.key, s.gate, s.expected, s.uncertainty)
			if n := c.outside(); n != s.outside {
				t.Errorf("%d outside effects (messages sent, events started), expected %d", n, s.outside)
			}
		})
	}
}

// A control panel left behind in a channel that is no longer Autopilot's is not edited, in any
// mode, and the overview says where it was left.
func TestAP2StalePrivatePanelIsNeverEdited(t *testing.T) {
	for _, mode := range []string{"OBSERVE", "ASSISTED", "AUTOPILOT"} {
		t.Run(mode, func(t *testing.T) {
			w := newPH16World(t)
			old := w.posted()
			c := ap2Begin(t, w, "stale panel: channel changed, then "+mode)
			w.mode(mode)
			moved := ph16PanelPolicy()
			moved.PrivateChannelID = ph16OtherStaff
			mark := w.calls.len()
			w.savePolicy(moved)
			w.churn(6)
			calls := w.calls.since(mark)
			for _, l := range calls {
				if l == "edit "+old.ChannelID+" "+old.MessageID {
					t.Fatalf("the panel left in the old channel must never be edited: %v", calls)
				}
			}
			newPanels := ph16Count(calls, "send "+ph16OtherStaff)
			want := 0 // Observe posts nothing; Assisted asks first; Autopilot posts one new panel in the new channel
			if mode == "AUTOPILOT" {
				want = 1
			}
			if newPanels != want || ph16Count(calls, "send "+old.ChannelID) != 0 {
				t.Fatalf("%s: %d new panel(s) in the new channel expected, got %d; none in the old one: %v", mode, want, newPanels, calls)
			}
			stale := false
			for _, n := range w.view(w.f.OwnerDiscordID).NeedsYou {
				stale = stale || n.Kind == "PANEL_STALE"
			}
			if mode == "OBSERVE" && !stale {
				t.Errorf("the overview must say a panel was left in the old channel: %+v", w.view(w.f.OwnerDiscordID).NeedsYou)
			}
			actual := fmt.Sprintf("old panel edits=%d, new panels=%d", ph16Count(calls, "edit "+old.ChannelID), newPanels)
			c.observed("panel:"+old.MessageID, "private channel changed after the panel was posted", fmt.Sprintf("old panel edits=0, new panels=%d", want), actual, "none")
		})
	}
}
