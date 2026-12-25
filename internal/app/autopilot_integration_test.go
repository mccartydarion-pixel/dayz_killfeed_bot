//go:build integration

package app

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/autopilot"
	"github.com/yourname/dayz-killfeed/internal/nitrado"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Autopilot integration tests. Everything external is a fake in this file: Discord is
// fakeAutopilotDiscord, channel privacy and server health are hooks, and no test builds a
// Nitrado client. The database is the disposable one named by TEST_DATABASE_URL.

const (
	apStaffChannel  = "900000000000000001"
	apEventsChannel = "900000000000000002"
	apZone          = "America/Chicago"
)

// fakeAutopilotDiscord counts every call Autopilot makes to Discord.
type fakeAutopilotDiscord struct {
	mu       sync.Mutex
	seq      int
	msgs     map[string][]*discordgo.Message
	deleted  map[string]bool
	attempts int // send attempts, delivered or not
	edits    int
	reads    int
	// sendErr decides one send: the error to return, and whether the message lands anyway.
	sendErr func(attempt int) (error, bool)
	editErr func() error
	last    *discordgo.MessageSend
	// now stamps new messages, when set.
	now func() time.Time
}

func newFakeAutopilotDiscord() *fakeAutopilotDiscord {
	return &fakeAutopilotDiscord{msgs: map[string][]*discordgo.Message{}, deleted: map[string]bool{}}
}

func apRESTError(status, code int) error {
	return &discordgo.RESTError{Response: &http.Response{StatusCode: status}, Message: &discordgo.APIErrorMessage{Code: code}}
}

func (f *fakeAutopilotDiscord) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	f.last = data
	var err error
	lands := true
	if f.sendErr != nil {
		if err, lands = f.sendErr(f.attempts); err == nil {
			lands = true
		}
	}
	var msg *discordgo.Message
	if lands {
		f.seq++
		msg = &discordgo.Message{ID: fmt.Sprintf("msg-%d", f.seq), ChannelID: channelID, Embeds: data.Embeds, Author: &discordgo.User{ID: "bot", Bot: true}}
		if f.now != nil {
			msg.Timestamp = f.now()
		}
		f.msgs[channelID] = append(f.msgs[channelID], msg)
	}
	if err != nil {
		return nil, err
	}
	return msg, nil
}

func (f *fakeAutopilotDiscord) ChannelMessageEditComplex(m *discordgo.MessageEdit, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.edits++
	if f.deleted[m.ID] {
		return nil, apRESTError(http.StatusNotFound, discordgo.ErrCodeUnknownMessage)
	}
	if f.editErr != nil {
		if err := f.editErr(); err != nil {
			return nil, err
		}
	}
	for _, msg := range f.msgs[m.Channel] {
		if msg.ID == m.ID && m.Embeds != nil {
			msg.Embeds = *m.Embeds
			return msg, nil
		}
	}
	return nil, apRESTError(http.StatusNotFound, discordgo.ErrCodeUnknownMessage)
}

// ChannelMessages answers as Discord does: newest first, at most limit, older than beforeID.
func (f *fakeAutopilotDiscord) ChannelMessages(channelID string, limit int, beforeID, _, _ string, _ ...discordgo.RequestOption) ([]*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	var out []*discordgo.Message
	skipping := beforeID != ""
	for i := len(f.msgs[channelID]) - 1; i >= 0; i-- {
		m := f.msgs[channelID][i]
		if skipping {
			skipping = m.ID != beforeID
			continue
		}
		if !f.deleted[m.ID] && (limit <= 0 || len(out) < limit) {
			out = append(out, m)
		}
	}
	return out, nil
}

// chatter adds n messages from a member to a channel.
func (f *fakeAutopilotDiscord) chatter(channelID string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := 0; i < n; i++ {
		f.seq++
		msg := &discordgo.Message{ID: fmt.Sprintf("msg-%d", f.seq), ChannelID: channelID, Content: "hello", Author: &discordgo.User{ID: "member"}}
		if f.now != nil {
			msg.Timestamp = f.now()
		}
		f.msgs[channelID] = append(f.msgs[channelID], msg)
	}
}

// delivered counts the messages that exist in a channel.
func (f *fakeAutopilotDiscord) delivered(channelID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.msgs[channelID])
}

func (f *fakeAutopilotDiscord) titles(channelID string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, m := range f.msgs[channelID] {
		for _, e := range m.Embeds {
			out = append(out, e.Title)
		}
	}
	return out
}

func (f *fakeAutopilotDiscord) counts() (attempts, edits int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attempts, f.edits
}

type autopilotWorld struct {
	*clientAdminWorld
	fake    *fakeAutopilotDiscord
	loc     *time.Location
	mu      sync.Mutex
	now     time.Time
	private autopilot.Tri
	// approver is what the check of an approver's present permission answers.
	approver autopilot.Tri
	// evidence overrides per installation; nil = healthy with 12 players.
	evidence map[int64]func(now time.Time) autopilot.Evidence
}

func apHealthy(players int) func(now time.Time) autopilot.Evidence {
	return func(now time.Time) autopilot.Evidence {
		at := now
		return autopilot.Evidence{Now: now, Observed: true, InstallationStatus: repository.InstallationReady, ServerLinked: true, WorkerRunning: true,
			SourceState: "HEALTHY", GameState: "ONLINE", FeedState: "RUNNING", LastLogCheckAt: &at, LastLogLineAt: &at, PlayersKnown: true,
			PlayersOnline: players, PlayersAt: &at, NitradoReachable: autopilot.Yes, DiscordConnected: true, Maintenance: autopilot.No}
	}
}

func newAutopilotWorld(t *testing.T) *autopilotWorld {
	t.Helper()
	cw := newClientAdminWorld(t)
	loc, err := time.LoadLocation(apZone)
	if err != nil {
		t.Fatal(err)
	}
	w := &autopilotWorld{clientAdminWorld: cw, fake: newFakeAutopilotDiscord(), loc: loc, private: autopilot.Yes, approver: autopilot.Yes, evidence: map[int64]func(time.Time) autopilot.Evidence{}}
	a := cw.a
	ctx := context.Background()
	a.Autopilot = repository.NewAutopilotRepository(a.DB.Pool)
	a.Events = repository.NewEventRepository(a.DB.Pool)
	a.Upgrades = repository.NewUpgradeRepository(a.DB.Pool)
	a.Config.AutopilotEnabled = true
	a.autopilotHooks = w.hooks()
	// The database is shared by the whole suite: rows left by earlier tests must not be picked up.
	for _, q := range []string{`UPDATE autopilot_policies SET mode='OFF'`, `UPDATE autopilot_global SET stopped=FALSE, reason=''`} {
		if _, err := a.DB.Pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	w.activate(cw.f.InstallationID, cw.serverID, "SUPREMACY®")
	w.at("2026-03-13 08:00") // a Friday
	return w
}

func (w *autopilotWorld) hooks() autopilotHooks {
	return autopilotHooks{
		now:       func() time.Time { w.mu.Lock(); defer w.mu.Unlock(); return w.now },
		messenger: func() autopilotMessenger { return w.fake },
		private: func(context.Context, string, string) (autopilot.Tri, string) {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.private, "test"
		},
		evidence: func(_ context.Context, t repository.AutopilotTarget, now time.Time) autopilot.Evidence {
			w.mu.Lock()
			fn := w.evidence[t.State.InstallationID]
			w.mu.Unlock()
			if fn == nil {
				fn = apHealthy(12)
			}
			return fn(now)
		},
		approver: func(context.Context, repository.AutopilotTarget, autopilot.Action, string) (autopilot.Tri, string) {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.approver, "test"
		},
		reminderChannel: func(context.Context, repository.AutopilotTarget, string) (string, error) { return apEventsChannel, nil },
		gameSettings: func(context.Context, repository.AutopilotTarget) ([]nitrado.GameSetting, error) {
			return []nitrado.GameSetting{{ID: "disable_base_damage", Supported: true, Enabled: true}, {ID: "disable_container_damage", Supported: true}}, nil
		},
	}
}

// replica is a second process: its own App value over the same database and the same Discord.
func (w *autopilotWorld) replica() *App {
	a := w.a
	return &App{Config: a.Config, DB: a.DB, Autopilot: a.Autopilot, Events: a.Events, Upgrades: a.Upgrades, AdminAudit: a.AdminAudit, autopilotHooks: w.hooks()}
}

func (w *autopilotWorld) activate(installationID, serverID int64, name string) {
	w.t.Helper()
	ctx := context.Background()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE installations SET status='READY' WHERE id=$1`, []any{installationID}},
		{`INSERT INTO installation_settings(installation_id,timezone) VALUES($1,$2) ON CONFLICT (installation_id) DO UPDATE SET timezone=EXCLUDED.timezone`, []any{installationID, apZone}},
		{`UPDATE game_servers SET display_name=$2 WHERE id=$1`, []any{serverID, name}},
	} {
		if _, err := w.a.DB.Pool.Exec(ctx, q.sql, q.args...); err != nil {
			w.t.Fatal(err)
		}
	}
}

// at sets the clock to a local wall time in the server's zone.
func (w *autopilotWorld) at(local string) time.Time {
	w.t.Helper()
	ts, err := time.ParseInLocation("2006-01-02 15:04", local, w.loc)
	if err != nil {
		w.t.Fatal(err)
	}
	w.setNow(ts.UTC())
	return ts.UTC()
}

func (w *autopilotWorld) setNow(ts time.Time) {
	w.mu.Lock()
	w.now = ts
	w.mu.Unlock()
}

func (w *autopilotWorld) clock() time.Time { w.mu.Lock(); defer w.mu.Unlock(); return w.now }

func (w *autopilotWorld) target() repository.AutopilotTarget {
	w.t.Helper()
	t, err := w.a.Autopilot.Target(context.Background(), w.f.OrgID, w.f.InstallationID)
	if err != nil {
		w.t.Fatal(err)
	}
	return t
}

func (w *autopilotWorld) eval() {
	w.t.Helper()
	w.a.autopilotEvaluate(context.Background(), w.target(), w.clock())
}

func (w *autopilotWorld) view(actor string) autopilotView {
	w.t.Helper()
	rr := w.call(w.a.handleAutopilotGet, http.MethodGet, w.path("/autopilot"), actor, nil, nil)
	if rr.Code != http.StatusOK {
		w.t.Fatalf("GET autopilot: %d %s", rr.Code, rr.Body.String())
	}
	return decodeBody[autopilotView](w.t, rr)
}

func (w *autopilotWorld) savePolicy(p autopilot.Policy) autopilotView {
	w.t.Helper()
	rr := w.call(w.a.handleAutopilotSavePolicy, http.MethodPut, w.path("/autopilot/policy"), w.f.OwnerDiscordID,
		autopilotPolicyRequest{Version: w.target().State.Version, Policy: p}, nil)
	if rr.Code != http.StatusOK {
		w.t.Fatalf("save policy: %d %s", rr.Code, rr.Body.String())
	}
	return decodeBody[autopilotView](w.t, rr)
}

func (w *autopilotWorld) mode(mode string) {
	w.t.Helper()
	rr := w.call(w.a.handleAutopilotMode, http.MethodPost, w.path("/autopilot/mode"), w.f.OwnerDiscordID, autopilotModeRequest{Mode: mode, Confirm: mode}, nil)
	if rr.Code != http.StatusOK {
		w.t.Fatalf("set mode %s: %d %s", mode, rr.Code, rr.Body.String())
	}
}

func (w *autopilotWorld) decide(actor string, proposalID int64, approve bool, fingerprint string) int {
	w.t.Helper()
	h, verb := w.a.handleAutopilotReject, "reject"
	if approve {
		h, verb = w.a.handleAutopilotApprove, "approve"
	}
	rr := w.call(h, http.MethodPost, w.path(fmt.Sprintf("/autopilot/proposals/%d/%s", proposalID, verb)), actor,
		autopilotDecisionRequest{Fingerprint: fingerprint}, map[string]string{"proposalID": strconv.FormatInt(proposalID, 10)})
	return rr.Code
}

func (w *autopilotWorld) count(sql string, args ...any) int {
	w.t.Helper()
	var n int
	if err := w.a.DB.Pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

func (w *autopilotWorld) effects(status string) int {
	return w.count(`SELECT COUNT(*) FROM autopilot_effects WHERE installation_id=$1 AND status=$2`, w.f.InstallationID, status)
}

func (w *autopilotWorld) openProposals() []repository.AutopilotProposal {
	w.t.Helper()
	out, err := w.a.Autopilot.Proposals(context.Background(), w.f.InstallationID, true, 20)
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

func (w *autopilotWorld) events() int {
	return w.count(`SELECT COUNT(*) FROM competitive_events WHERE guild_id=$1 AND created_by_discord_user_id LIKE 'autopilot:%'`, w.guildID)
}

func briefingPolicy(unattended bool) autopilot.Policy {
	p, _ := autopilot.Preset(autopilot.PresetCustom)
	p.PrivateChannelID = apStaffChannel
	p.Briefing = autopilot.BriefingPolicy{Enabled: true, LocalTime: "09:00", Unattended: unattended}
	return p
}

func eventPolicy(unattended bool) autopilot.Policy {
	p, _ := autopilot.Preset(autopilot.PresetCustom)
	p.Events = []autopilot.EventRule{{ID: "friday-frenzy", Enabled: true, TemplateKey: "KILL_FRENZY", Days: []int{5}, StartLocal: "19:00", WindowMinutes: 30,
		DurationMinutes: 60, MinPlayers: 8, Announce: true, Unattended: unattended}}
	return p
}

// --- defaults and switches --------------------------------------------------------------------------------------

func TestAutopilotIsOffByDefaultAndMakesNoCalls(t *testing.T) {
	w := newAutopilotWorld(t)
	v := w.view(w.f.OwnerDiscordID)
	if !v.Available || v.Mode != "OFF" || v.State != "OFF" || v.Version != 0 {
		t.Fatalf("a fresh installation must be available and OFF: %+v", v)
	}
	if v.Policy.Briefing.Enabled || v.Policy.Panel.Enabled || len(v.Policy.Events) != 0 {
		t.Fatalf("nothing may be enabled by default: %+v", v.Policy)
	}
	// Saving a full policy enables nothing while the mode is OFF.
	p := briefingPolicy(true)
	p.Panel = autopilot.PanelPolicy{Enabled: true, Unattended: true}
	w.savePolicy(p)
	w.at("2026-03-13 09:05")
	w.a.autopilotTick(context.Background(), w.clock())
	w.eval()
	if attempts, edits := w.fake.counts(); attempts != 0 || edits != 0 {
		t.Fatalf("OFF must not call Discord: %d sends, %d edits", attempts, edits)
	}
	if n := w.count(`SELECT COUNT(*) FROM autopilot_effects WHERE installation_id=$1`, w.f.InstallationID); n != 0 {
		t.Fatalf("OFF must claim nothing, got %d effects", n)
	}
	targets, err := w.a.Autopilot.ActiveTargets(context.Background())
	if err != nil || len(targets) != 0 {
		t.Fatalf("no installation is active while every mode is OFF: %d %v", len(targets), err)
	}

	// With the flag off the feature is unavailable, even to the organization's owner.
	w.a.Config.AutopilotEnabled = false
	if v := w.view(w.f.OwnerDiscordID); v.Available {
		t.Fatal("flag off must report unavailable")
	}
	rr := w.call(w.a.handleAutopilotMode, http.MethodPost, w.path("/autopilot/mode"), w.f.OwnerDiscordID, autopilotModeRequest{Mode: "OBSERVE"}, nil)
	if rr.Code == http.StatusOK {
		t.Fatal("a mode other than OFF must be refused while the flag is off")
	}
}

func TestAutopilotObserveSendsNothing(t *testing.T) {
	w := newAutopilotWorld(t)
	p := briefingPolicy(true)
	p.Panel = autopilot.PanelPolicy{Enabled: true, Repair: true, Unattended: true}
	p.Events = eventPolicy(true).Events
	p.Events[0].StartLocal = "09:00"
	w.savePolicy(p)
	w.mode("OBSERVE")
	for _, at := range []string{"2026-03-13 09:01", "2026-03-13 09:06", "2026-03-13 09:20"} {
		w.at(at)
		w.a.autopilotTick(context.Background(), w.clock())
	}
	if attempts, edits := w.fake.counts(); attempts != 0 || edits != 0 {
		t.Fatalf("Observe must not call Discord: %d sends, %d edits", attempts, edits)
	}
	if n := w.count(`SELECT (SELECT COUNT(*) FROM autopilot_effects WHERE installation_id=$1)+(SELECT COUNT(*) FROM autopilot_proposals WHERE installation_id=$1)`, w.f.InstallationID); n != 0 {
		t.Fatalf("Observe must propose and claim nothing, got %d rows", n)
	}
	if w.events() != 0 {
		t.Fatal("Observe must not create events")
	}
	v := w.view(w.f.OwnerDiscordID)
	if len(v.Next) == 0 || v.Next[0].How != "SHOWS" {
		t.Fatalf("Observe still shows what is coming: %+v", v.Next)
	}
	if v.LastEvaluatedAt == nil {
		t.Fatal("Observe records that it evaluated")
	}
}

func TestAutopilotModeNeedsConfirmationAndPermission(t *testing.T) {
	w := newAutopilotWorld(t)
	rr := w.call(w.a.handleAutopilotMode, http.MethodPost, w.path("/autopilot/mode"), w.f.OwnerDiscordID, autopilotModeRequest{Mode: "AUTOPILOT"}, nil)
	if rr.Code == http.StatusOK {
		t.Fatal("AUTOPILOT without the confirmation word must be refused")
	}
	rr = w.call(w.a.handleAutopilotMode, http.MethodPost, w.path("/autopilot/mode"), w.f.OwnerDiscordID, autopilotModeRequest{Mode: "BANANA", Confirm: "BANANA"}, nil)
	if rr.Code == http.StatusOK {
		t.Fatal("an unknown mode must be refused")
	}
	w.mode("ASSISTED")

	mod := syncUser(t, w.a, fmt.Sprintf("ap-mod-%d", time.Now().UnixNano()), "Mod").DiscordUserID
	w.mapRole(mod, "role-ap-mod", "MODERATOR")
	if rr := w.call(w.a.handleAutopilotMode, http.MethodPost, w.path("/autopilot/mode"), mod, autopilotModeRequest{Mode: "AUTOPILOT", Confirm: "AUTOPILOT"}, nil); rr.Code != http.StatusForbidden {
		t.Fatalf("a moderator must not change the mode, got %d", rr.Code)
	}
	if rr := w.call(w.a.handleAutopilotSavePolicy, http.MethodPut, w.path("/autopilot/policy"), mod, autopilotPolicyRequest{Version: 0, Policy: briefingPolicy(false)}, nil); rr.Code != http.StatusForbidden {
		t.Fatalf("a moderator must not save settings, got %d", rr.Code)
	}
	mv := w.view(mod)
	if mv.Permissions.Manage || mv.Permissions.Health || mv.Now.Detailed || !mv.Permissions.Pause {
		t.Fatalf("moderator view must be read-only without health detail: %+v", mv.Permissions)
	}
	// Pausing is the safe direction: a moderator may. Resuming is not.
	if rr := w.call(w.a.handleAutopilotPause, http.MethodPost, w.path("/autopilot/pause"), mod, nil, nil); rr.Code != http.StatusOK {
		t.Fatalf("a moderator may pause, got %d %s", rr.Code, rr.Body.String())
	}
	if rr := w.call(w.a.handleAutopilotResume, http.MethodPost, w.path("/autopilot/resume"), mod, nil, nil); rr.Code != http.StatusForbidden {
		t.Fatalf("a moderator must not resume, got %d", rr.Code)
	}
	if v := w.view(w.f.OwnerDiscordID); v.State != "PAUSED" {
		t.Fatalf("state must be PAUSED, got %s", v.State)
	}
	// A stranger gets nothing.
	stranger := syncUser(t, w.a, fmt.Sprintf("ap-stranger-%d", time.Now().UnixNano()), "Stranger").DiscordUserID
	if rr := w.call(w.a.handleAutopilotGet, http.MethodGet, w.path("/autopilot"), stranger, nil, nil); rr.Code == http.StatusOK {
		t.Fatal("a user outside the organization must not read Autopilot")
	}
}

// --- propose, approve, send once --------------------------------------------------------------------------------

func TestAutopilotAssistedBriefingIsApprovedAndSentOnce(t *testing.T) {
	w := newAutopilotWorld(t)
	w.savePolicy(briefingPolicy(false))
	w.mode("ASSISTED")
	w.at("2026-03-13 09:05")
	w.eval()
	w.eval()
	open := w.openProposals()
	if len(open) != 1 || w.fake.delivered(apStaffChannel) != 0 {
		t.Fatalf("Assisted must propose once and send nothing: %d proposals, %d sent", len(open), w.fake.delivered(apStaffChannel))
	}
	p := open[0]
	if p.Action != string(autopilot.ActionDailyBriefing) || p.BusinessKey != "briefing:2026-03-12" {
		t.Fatalf("unexpected proposal %+v", p)
	}
	if v := w.view(w.f.OwnerDiscordID); len(v.NeedsYou) == 0 || v.NeedsYou[0].ProposalID != p.ID {
		t.Fatalf("the proposal must be listed under Needs you: %+v", v.NeedsYou)
	}
	if code := w.decide(w.f.OwnerDiscordID, p.ID, true, "not-the-fingerprint"); code != http.StatusConflict {
		t.Fatalf("an approval of another version must be refused, got %d", code)
	}
	if w.fake.delivered(apStaffChannel) != 0 {
		t.Fatal("a refused approval must send nothing")
	}
	if code := w.decide(w.f.OwnerDiscordID, p.ID, true, p.Fingerprint); code != http.StatusOK {
		t.Fatalf("approve: %d", code)
	}
	if code := w.decide(w.f.OwnerDiscordID, p.ID, true, p.Fingerprint); code != http.StatusConflict {
		t.Fatalf("an approval is consumed once; a second one must be refused, got %d", code)
	}
	w.eval()
	w.at("2026-03-13 09:30")
	w.eval()
	if n := w.fake.delivered(apStaffChannel); n != 1 {
		t.Fatalf("exactly one briefing must exist, got %d", n)
	}
	if attempts, _ := w.fake.counts(); attempts != 1 {
		t.Fatalf("exactly one send attempt, got %d", attempts)
	}
	if w.fake.last.AllowedMentions == nil || len(w.fake.last.AllowedMentions.Parse) != 0 {
		t.Fatal("the briefing must not be able to mention anyone")
	}
	if got := w.fake.titles(apStaffChannel)[0]; !strings.Contains(got, "SUPREMACY®") || !strings.Contains(got, "2026-03-12") {
		t.Fatalf("briefing title %q", got)
	}
	if w.effects(repository.EffectDone) != 1 {
		t.Fatal("the effect must be DONE")
	}
	if n := w.count(`SELECT COUNT(*) FROM admin_audit_log WHERE installation_id=$1 AND action='AUTOPILOT_DAILY_BRIEFING'`, w.f.InstallationID); n < 2 {
		t.Fatalf("the approval and the outcome must both be audited, got %d rows", n)
	}
}

func TestAutopilotApprovalIsRefusedAfterPermissionOrSettingsChange(t *testing.T) {
	w := newAutopilotWorld(t)
	w.savePolicy(briefingPolicy(false))
	w.mode("ASSISTED")
	w.at("2026-03-13 09:05")
	w.eval()
	p := w.openProposals()[0]

	admin := syncUser(t, w.a, fmt.Sprintf("ap-admin-%d", time.Now().UnixNano()), "Admin").DiscordUserID
	w.mapRole(admin, "role-ap-admin", "ADMINISTRATOR")
	// The role is taken away before the click arrives.
	w.verifier.memberRoles[w.f.DiscordGuildID][admin] = nil
	if code := w.decide(admin, p.ID, true, p.Fingerprint); code == http.StatusOK {
		t.Fatal("an approval from someone who lost the permission must be refused")
	}
	// The settings change: the open proposal is withdrawn and its old approval is void.
	changed := briefingPolicy(false)
	changed.Briefing.LocalTime = "09:01"
	w.savePolicy(changed)
	if code := w.decide(w.f.OwnerDiscordID, p.ID, true, p.Fingerprint); code != http.StatusConflict {
		t.Fatalf("an approval of a withdrawn proposal must be refused, got %d", code)
	}
	if w.fake.delivered(apStaffChannel) != 0 {
		t.Fatal("nothing may have been sent")
	}
	// It is offered again under the new settings, with a new version.
	w.eval()
	again := w.openProposals()
	if len(again) != 1 || again[0].PolicyVersion == p.PolicyVersion {
		t.Fatalf("the work must be offered again under the new settings: %+v", again)
	}
}

func TestAutopilotTwoReplicasSendOneBriefing(t *testing.T) {
	w := newAutopilotWorld(t)
	w.savePolicy(briefingPolicy(true))
	w.mode("AUTOPILOT")
	w.at("2026-03-13 09:05")
	// A second process: its own App value over the same database and the same Discord.
	replica := w.replica()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		app := w.a
		if i%2 == 1 {
			app = replica
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			app.autopilotTick(context.Background(), w.clock())
		}()
	}
	wg.Wait()
	if n := w.fake.delivered(apStaffChannel); n != 1 {
		t.Fatalf("two replicas ticking together must send exactly one briefing, got %d", n)
	}
	if attempts, _ := w.fake.counts(); attempts != 1 {
		t.Fatalf("exactly one send attempt, got %d", attempts)
	}
}

func TestAutopilotTimeoutNeverDuplicates(t *testing.T) {
	// The message arrives but the answer does not.
	w := newAutopilotWorld(t)
	w.savePolicy(briefingPolicy(true))
	w.mode("AUTOPILOT")
	w.at("2026-03-13 09:05")
	w.fake.sendErr = func(int) (error, bool) { return context.DeadlineExceeded, true }
	w.eval()
	if w.effects(repository.EffectReview) != 1 {
		t.Fatal("an unanswered send must be under review, not retried blindly")
	}
	w.fake.sendErr = nil
	w.at("2026-03-13 09:06")
	w.eval()
	w.eval()
	if n, done := w.fake.delivered(apStaffChannel), w.effects(repository.EffectDone); n != 1 || done != 1 {
		t.Fatalf("the landed message must be found and never re-sent: %d messages, %d done", n, done)
	}
	if attempts, _ := w.fake.counts(); attempts != 1 {
		t.Fatalf("one send attempt only, got %d", attempts)
	}

	// The message never arrived: it is looked for, confirmed missing, and sent once.
	w2 := newAutopilotWorld(t)
	w2.savePolicy(briefingPolicy(true))
	w2.mode("AUTOPILOT")
	w2.at("2026-03-13 09:05")
	w2.fake.sendErr = func(n int) (error, bool) {
		if n == 1 {
			return context.DeadlineExceeded, false
		}
		return nil, true
	}
	w2.eval()
	if w2.fake.delivered(apStaffChannel) != 0 || w2.effects(repository.EffectReview) != 1 {
		t.Fatal("first attempt must be under review with nothing delivered")
	}
	for _, at := range []string{"2026-03-13 09:06", "2026-03-13 09:07", "2026-03-13 09:08"} {
		w2.at(at)
		w2.eval()
	}
	if n := w2.fake.delivered(apStaffChannel); n != 1 {
		t.Fatalf("a confirmed-missing message is sent exactly once, got %d", n)
	}
}

func TestAutopilotPermissionErrorPublicChannelAndRateLimit(t *testing.T) {
	// 403: proven not sent, and not retried.
	w := newAutopilotWorld(t)
	w.savePolicy(briefingPolicy(true))
	w.mode("AUTOPILOT")
	w.at("2026-03-13 09:05")
	w.fake.sendErr = func(int) (error, bool) { return apRESTError(http.StatusForbidden, 50013), false }
	for i := 0; i < 3; i++ {
		w.eval()
	}
	if attempts, _ := w.fake.counts(); attempts != 1 || w.effects(repository.EffectFailed) != 1 {
		t.Fatalf("a permission error is one attempt and a FAILED effect: %d attempts", attempts)
	}

	// The channel is visible to members: nothing is sent, and there is no fallback channel.
	w = newAutopilotWorld(t)
	w.savePolicy(briefingPolicy(true))
	w.mode("AUTOPILOT")
	w.at("2026-03-13 09:05")
	for _, state := range []autopilot.Tri{autopilot.No, autopilot.Unknown} {
		w.mu.Lock()
		w.private = state
		w.mu.Unlock()
		w.eval()
	}
	if attempts, _ := w.fake.counts(); attempts != 0 {
		t.Fatalf("a public or unverifiable channel must receive nothing, got %d sends", attempts)
	}
	if n := w.count(`SELECT COUNT(*) FROM autopilot_effects WHERE installation_id=$1`, w.f.InstallationID); n != 0 {
		t.Fatal("nothing may be claimed for a channel that failed the privacy check")
	}
	v := w.view(w.f.OwnerDiscordID)
	found := false
	for _, n := range v.NeedsYou {
		found = found || n.Kind == "CHANNEL_UNKNOWN" || n.Kind == "CHANNEL_NOT_PRIVATE"
	}
	if !found {
		t.Fatalf("the privacy problem must be shown under Needs you: %+v", v.NeedsYou)
	}
	// Once the channel is private again, the same briefing goes out once.
	w.mu.Lock()
	w.private = autopilot.Yes
	w.mu.Unlock()
	w.eval()
	if w.fake.delivered(apStaffChannel) != 1 {
		t.Fatal("the briefing must go out once the channel is private")
	}

	// 429: proven not sent, retried after a backoff, bounded.
	w = newAutopilotWorld(t)
	w.savePolicy(briefingPolicy(true))
	w.mode("AUTOPILOT")
	w.at("2026-03-13 09:05")
	w.fake.sendErr = func(int) (error, bool) { return apRESTError(http.StatusTooManyRequests, 0), false }
	for m := 5; m < 40; m++ {
		w.at(fmt.Sprintf("2026-03-13 09:%02d", m))
		w.eval()
	}
	if attempts, _ := w.fake.counts(); attempts != repository.AutopilotMaxAttempts {
		t.Fatalf("retries are bounded at %d attempts, got %d", repository.AutopilotMaxAttempts, attempts)
	}
	if w.effects(repository.EffectFailed) != 1 || w.fake.delivered(apStaffChannel) != 0 {
		t.Fatal("after the last attempt the effect is FAILED")
	}
}

func TestAutopilotPauseAndStopWinMidFlight(t *testing.T) {
	w := newAutopilotWorld(t)
	w.savePolicy(briefingPolicy(true))
	w.mode("AUTOPILOT")
	w.at("2026-03-13 09:05")
	// The pause lands after the claim, before the send.
	w.a.autopilotHooks.beforeDispatch = func(autopilot.Action, string) {
		if _, err := w.a.Autopilot.SetPaused(context.Background(), w.f.InstallationID, true, "tester", w.clock()); err != nil {
			t.Error(err)
		}
	}
	w.eval()
	w.a.autopilotHooks.beforeDispatch = nil
	if attempts, _ := w.fake.counts(); attempts != 0 || w.effects(repository.EffectCancelled) != 1 {
		t.Fatalf("a pause between claim and send must cancel the send: %d attempts", attempts)
	}
	w.eval()
	// Resuming does not replay the briefing that was due while paused.
	w.at("2026-03-13 09:20")
	if rr := w.call(w.a.handleAutopilotResume, http.MethodPost, w.path("/autopilot/resume"), w.f.OwnerDiscordID, nil, nil); rr.Code != http.StatusOK {
		t.Fatalf("resume: %d %s", rr.Code, rr.Body.String())
	}
	w.eval()
	w.at("2026-03-13 10:00")
	w.eval()
	if attempts, _ := w.fake.counts(); attempts != 0 {
		t.Fatalf("resume must not replay missed work, got %d sends", attempts)
	}
	// The next day's briefing runs normally.
	w.at("2026-03-14 09:05")
	w.eval()
	if w.fake.delivered(apStaffChannel) != 1 {
		t.Fatal("the next briefing must run after a resume")
	}

	// The global stop wins over an enabled, unattended action and over an approval.
	w = newAutopilotWorld(t)
	w.savePolicy(briefingPolicy(false))
	w.mode("ASSISTED")
	w.at("2026-03-13 09:05")
	w.eval()
	p := w.openProposals()[0]
	if _, err := w.a.Autopilot.SetGlobalStop(context.Background(), true, "test stop", "tester", w.clock()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = w.a.Autopilot.SetGlobalStop(context.Background(), false, "", "tester", time.Now()) })
	if code := w.decide(w.f.OwnerDiscordID, p.ID, true, p.Fingerprint); code != http.StatusConflict {
		t.Fatalf("an approval under the global stop must be refused, got %d", code)
	}
	w.a.autopilotTick(context.Background(), w.clock())
	if attempts, edits := w.fake.counts(); attempts != 0 || edits != 0 {
		t.Fatal("the global stop must hold every Discord call")
	}
	if v := w.view(w.f.OwnerDiscordID); v.GlobalStop.State != "YES" || v.Next[0].How != "HELD" {
		t.Fatalf("the stop must be visible: %+v", v.GlobalStop)
	}
	// The environment switch is the same stop.
	_, _ = w.a.Autopilot.SetGlobalStop(context.Background(), false, "", "tester", w.clock())
	w.a.Config.AutopilotStop = true
	if state, _ := w.a.autopilotStop(context.Background()); state != autopilot.Yes {
		t.Fatal("CHAMPION_AUTOPILOT_STOP must stop Autopilot")
	}
}

// --- settings storage -------------------------------------------------------------------------------------------

func TestAutopilotSettingsAreVersionedAndSeparateFromAutomations(t *testing.T) {
	w := newAutopilotWorld(t)
	saved := w.savePolicy(briefingPolicy(false))
	if saved.Version != 1 {
		t.Fatalf("first save is version 1, got %d", saved.Version)
	}
	// A save from a stale tab is refused.
	rr := w.call(w.a.handleAutopilotSavePolicy, http.MethodPut, w.path("/autopilot/policy"), w.f.OwnerDiscordID, autopilotPolicyRequest{Version: 0, Policy: briefingPolicy(true)}, nil)
	if rr.Code != http.StatusConflict {
		t.Fatalf("a stale save must be a conflict, got %d", rr.Code)
	}
	// An invalid policy is refused with a sentence, and nothing changes.
	bad := briefingPolicy(false)
	bad.PrivateChannelID = "general"
	if rr := w.call(w.a.handleAutopilotSavePolicy, http.MethodPut, w.path("/autopilot/policy"), w.f.OwnerDiscordID, autopilotPolicyRequest{Version: 1, Policy: bad}, nil); rr.Code != http.StatusBadRequest {
		t.Fatalf("an invalid policy must be refused, got %d", rr.Code)
	}

	// Saving the automations document does not touch the Autopilot policy...
	up := repository.UpgradeSettings{WinbackDays: 7, EventScoreboard: true, DailyLoginCredits: 25}
	if rr := w.call(w.a.handleSaveUpgradeSettings, http.MethodPut, w.path("/upgrades"), w.f.OwnerDiscordID, up, nil); rr.Code != http.StatusOK {
		t.Fatalf("save automations: %d %s", rr.Code, rr.Body.String())
	}
	v := w.view(w.f.OwnerDiscordID)
	if v.Version != 1 || !v.Policy.Briefing.Enabled || v.Policy.PrivateChannelID != apStaffChannel {
		t.Fatalf("PUT /upgrades must not change the Autopilot policy: %+v", v.Policy)
	}
	on := map[string]bool{}
	for _, i := range v.Independent {
		on[i.Key] = i.On
	}
	if !on["eventScoreboard"] || !on["dailyLoginCredits"] || on["winback"] {
		t.Fatalf("existing automations must be listed as they are: %+v", v.Independent)
	}
	// ...and saving the Autopilot policy does not touch the automations.
	next := briefingPolicy(true)
	w.savePolicy(next)
	w.mode("AUTOPILOT")
	got, err := w.a.Upgrades.Settings(context.Background(), w.serverID)
	if err != nil || !got.EventScoreboard || got.DailyLoginCredits != 25 || got.WinbackDays != 7 || got.WinbackEnabled {
		t.Fatalf("the automations must be unchanged by Autopilot: %+v %v", got, err)
	}
}

func TestAutopilotMigrationIsRepeatable(t *testing.T) {
	w := newAutopilotWorld(t)
	for i := 0; i < 2; i++ {
		if err := w.a.DB.Migrate(context.Background()); err != nil {
			t.Fatalf("migrate run %d: %v", i+2, err)
		}
	}
	if n := w.count(`SELECT COUNT(*) FROM autopilot_global`); n != 1 {
		t.Fatalf("the emergency stop is one row, got %d", n)
	}
}

// --- recurring events -------------------------------------------------------------------------------------------

func TestAutopilotRecurringEventIsCreatedOnceWithNoPrizes(t *testing.T) {
	w := newAutopilotWorld(t)
	w.savePolicy(eventPolicy(true))
	w.mode("AUTOPILOT")
	inst := w.f.InstallationID

	// Not created while a condition is missing; each is said once.
	w.at("2026-03-13 19:01")
	w.evidence[inst] = func(now time.Time) autopilot.Evidence {
		e := apHealthy(12)(now)
		e.Maintenance = autopilot.Unknown
		return e
	}
	w.eval()
	w.evidence[inst] = func(now time.Time) autopilot.Evidence {
		e := apHealthy(12)(now)
		e.Maintenance = autopilot.Yes
		return e
	}
	w.eval()
	w.evidence[inst] = apHealthy(3)
	w.eval()
	w.evidence[inst] = func(now time.Time) autopilot.Evidence {
		e := apHealthy(12)(now)
		old := now.Add(-20 * time.Minute)
		e.PlayersAt = &old
		return e
	}
	w.eval()
	w.evidence[inst] = func(now time.Time) autopilot.Evidence {
		e := apHealthy(12)(now)
		e.PlayersKnown, e.PlayersAt = false, nil
		return e
	}
	w.eval()
	if w.events() != 0 {
		t.Fatal("maintenance, unknown maintenance, low, stale or unknown population must each hold the event")
	}

	// Conditions hold: two replicas and repeated ticks create exactly one event.
	w.evidence[inst] = apHealthy(12)
	w.at("2026-03-13 19:05")
	replica := w.replica()
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		app := w.a
		if i%2 == 1 {
			app = replica
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			app.autopilotTick(context.Background(), w.clock())
		}()
	}
	wg.Wait()
	w.at("2026-03-13 19:10")
	w.eval()
	if n := w.events(); n != 1 {
		t.Fatalf("exactly one event must exist, got %d", n)
	}
	var first, second, third int
	var template, status string
	var announce bool
	var startsAt, endsAt time.Time
	if err := w.a.DB.Pool.QueryRow(context.Background(), `SELECT winner_points,second_place_points,third_place_points,COALESCE(template_key,''),status,announce,starts_at,ends_at
FROM competitive_events WHERE guild_id=$1 AND created_by_discord_user_id=$2`, w.guildID, autopilotCreator(inst, "event:friday-frenzy:2026-03-13")).
		Scan(&first, &second, &third, &template, &status, &announce, &startsAt, &endsAt); err != nil {
		t.Fatal(err)
	}
	if first != 0 || second != 0 || third != 0 {
		t.Fatalf("the event must carry no prizes, got %d/%d/%d", first, second, third)
	}
	if template != "KILL_FRENZY" || status != "ACTIVE" || !announce || endsAt.Sub(startsAt) != time.Hour {
		t.Fatalf("stored event differs from the plan: %s %s %v %s", template, status, announce, endsAt.Sub(startsAt))
	}
	if attempts, _ := w.fake.counts(); attempts != 0 {
		t.Fatal("Autopilot itself posts nothing for an event; the event service announces it")
	}

	// A conflicting event holds the next occurrence.
	w.at("2026-03-20 19:02")
	if _, err := w.a.DB.Pool.Exec(context.Background(), `UPDATE competitive_events SET ends_at=$2 WHERE guild_id=$1`, w.guildID, w.clock().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	w.eval()
	if n := w.events(); n != 1 {
		t.Fatalf("an overlapping event must hold the new one, got %d", n)
	}
}

func TestAutopilotRecurringEventOnARepeatedLocalHour(t *testing.T) {
	w := newAutopilotWorld(t)
	p := eventPolicy(true)
	// 01:30 happens twice in Chicago on 2026-11-01 (a Sunday).
	p.Events[0].Days, p.Events[0].StartLocal, p.Events[0].ID = []int{0}, "01:30", "night-hunt"
	w.setNow(time.Date(2026, 10, 31, 20, 0, 0, 0, time.UTC))
	w.savePolicy(p)
	w.mode("AUTOPILOT")
	for _, utc := range []time.Time{time.Date(2026, 11, 1, 6, 35, 0, 0, time.UTC), time.Date(2026, 11, 1, 6, 50, 0, 0, time.UTC),
		time.Date(2026, 11, 1, 7, 35, 0, 0, time.UTC), time.Date(2026, 11, 1, 7, 50, 0, 0, time.UTC)} {
		w.setNow(utc)
		// The first event has ended by the second 01:30, so only the key keeps it from repeating.
		if _, err := w.a.DB.Pool.Exec(context.Background(), `UPDATE competitive_events SET status='ENDED' WHERE guild_id=$1 AND ends_at<$2`, w.guildID, utc); err != nil {
			t.Fatal(err)
		}
		w.eval()
	}
	if n := w.events(); n != 1 {
		t.Fatalf("a repeated local hour must create one event, got %d", n)
	}
}

func TestAutopilotSharedGuildNeedsApprovalAndOtherServersAreUntouched(t *testing.T) {
	w := newAutopilotWorld(t)
	ctx := context.Background()
	// A second DayZ server in the same Discord server (its own installation).
	var server2, inst2 int64
	if err := w.a.DB.Pool.QueryRow(ctx, `INSERT INTO game_servers(guild_id, provider, provider_service_id, game, platform, status, organization_id, display_name)
VALUES($1,'NITRADO',$2,'dayz','XBOX','ACTIVE',$3,'SUPREMACY® 2') RETURNING id`, w.guildID, fmt.Sprintf("ap2-%d", time.Now().UnixNano()), w.f.OrgID).Scan(&server2); err != nil {
		t.Fatal(err)
	}
	if err := w.a.DB.Pool.QueryRow(ctx, `INSERT INTO installations(organization_id, discord_guild_connection_id, game_server_id, status) VALUES($1,$2,$3,'READY') RETURNING id`,
		w.f.OrgID, w.f.ConnectionID, server2).Scan(&inst2); err != nil {
		t.Fatal(err)
	}
	// A server of another customer.
	other := buildInstallationFixture(t, w.a, w.verifier)

	w.savePolicy(eventPolicy(true))
	w.mode("AUTOPILOT")
	if v := w.view(w.f.OwnerDiscordID); v.Server.GuildServers != 2 {
		t.Fatalf("two servers share the Discord server, got %d", v.Server.GuildServers)
	}
	w.at("2026-03-13 19:05")
	w.a.autopilotTick(ctx, w.clock())
	w.a.autopilotTick(ctx, w.clock())
	open := w.openProposals()
	if w.events() != 0 || len(open) != 1 {
		t.Fatalf("with two servers in the guild an event is never created unattended: %d events, %d proposals", w.events(), len(open))
	}
	if !strings.Contains(open[0].Summary, "all 2 servers") {
		t.Fatalf("the proposal must say the event is guild-wide: %q", open[0].Summary)
	}

	// The proposal cannot be reached through another installation, same guild or not.
	for _, f := range []struct{ org, inst int64 }{{w.f.OrgID, inst2}, {other.OrgID, other.InstallationID}} {
		actor := w.f.OwnerDiscordID
		if f.org != w.f.OrgID {
			actor = other.OwnerDiscordID
		}
		pv := map[string]string{"organizationID": strconv.FormatInt(f.org, 10), "installationID": strconv.FormatInt(f.inst, 10), "proposalID": strconv.FormatInt(open[0].ID, 10)}
		rr := w.call(w.a.handleAutopilotApprove, http.MethodPost, "/x", actor, autopilotDecisionRequest{Fingerprint: open[0].Fingerprint}, pv)
		if rr.Code == http.StatusOK {
			t.Fatalf("installation %d must not approve installation %d's proposal", f.inst, w.f.InstallationID)
		}
	}
	if w.events() != 0 {
		t.Fatal("a cross-installation approval must create nothing")
	}
	if code := w.decide(w.f.OwnerDiscordID, open[0].ID, true, open[0].Fingerprint); code != http.StatusOK {
		t.Fatalf("the owner approves: %d", code)
	}
	if w.events() != 1 {
		t.Fatalf("the approved event must exist once, got %d", w.events())
	}
	// Neither the sibling installation nor the other customer has any Autopilot row.
	for _, id := range []int64{inst2, other.InstallationID} {
		if n := w.count(`SELECT (SELECT COUNT(*) FROM autopilot_policies WHERE installation_id=$1)+(SELECT COUNT(*) FROM autopilot_effects WHERE installation_id=$1)
+(SELECT COUNT(*) FROM autopilot_proposals WHERE installation_id=$1)+(SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1)`, id); n != 0 {
			t.Fatalf("installation %d must be untouched, got %d rows", id, n)
		}
	}
}

// --- control panel ----------------------------------------------------------------------------------------------

func TestAutopilotPanelIsPostedOnceEditedInPlaceAndRepairedOnlyWhenDeleted(t *testing.T) {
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
	step(1)
	if w.fake.delivered(apStaffChannel) != 1 {
		t.Fatal("the panel is posted once")
	}
	step(5)
	if attempts, edits := w.fake.counts(); attempts != 1 || edits != 0 {
		t.Fatalf("an unchanged panel is neither re-posted nor edited: %d sends, %d edits", attempts, edits)
	}
	title := w.fake.titles(apStaffChannel)[0]
	if !strings.Contains(title, "SUPREMACY®") || !strings.Contains(title, "Autopilot") {
		t.Fatalf("panel title %q", title)
	}
	// Something real changes: one edit, in place.
	w.evidence[inst] = apHealthy(27)
	step(3)
	if attempts, edits := w.fake.counts(); attempts != 1 || edits != 1 {
		t.Fatalf("a change is one edit in place: %d sends, %d edits", attempts, edits)
	}
	// An edit that times out or is forbidden never produces a second panel.
	w.fake.editErr = func() error { return context.DeadlineExceeded }
	w.evidence[inst] = apHealthy(31)
	step(4)
	w.fake.editErr = func() error { return apRESTError(http.StatusForbidden, 50013) }
	step(4)
	w.fake.editErr = func() error { return apRESTError(http.StatusTooManyRequests, 0) }
	step(4)
	w.fake.editErr = nil
	if w.fake.delivered(apStaffChannel) != 1 {
		t.Fatal("a timeout, a 403 or a 429 on an edit must never post another panel")
	}
	// The channel is opened to members: the panel is not edited again.
	w.mu.Lock()
	w.private = autopilot.No
	w.mu.Unlock()
	_, before := w.fake.counts()
	w.evidence[inst] = apHealthy(40)
	step(12)
	if _, after := w.fake.counts(); after != before {
		t.Fatal("a panel in a channel that is no longer private must not be edited")
	}
	w.mu.Lock()
	w.private = autopilot.Yes
	w.mu.Unlock()
	step(12)

	// Deleted in Discord, repair off: it stays missing and the owner is told.
	w.fake.mu.Lock()
	for _, m := range w.fake.msgs[apStaffChannel] {
		w.fake.deleted[m.ID] = true
	}
	w.fake.mu.Unlock()
	w.evidence[inst] = apHealthy(5)
	step(6)
	if w.fake.delivered(apStaffChannel) != 1 {
		t.Fatal("without the repair switch a deleted panel is not re-posted")
	}
	v := w.view(w.f.OwnerDiscordID)
	if v.Panel.Status != repository.PanelMissing {
		t.Fatalf("the panel must be MISSING, got %s", v.Panel.Status)
	}
	// Repair on: exactly one replacement.
	p.Panel.Repair = true
	w.savePolicy(p)
	step(6)
	if n := w.fake.delivered(apStaffChannel); n != 2 {
		t.Fatalf("a confirmed-deleted panel is restored exactly once, got %d messages", n)
	}
	if v := w.view(w.f.OwnerDiscordID); v.Panel.Status != repository.PanelPosted || v.Panel.Generation != 2 {
		t.Fatalf("the restored panel must be generation 2 and POSTED: %+v", v.Panel)
	}
}

// --- raid windows -----------------------------------------------------------------------------------------------

func raidPolicy(unattended bool) autopilot.Policy {
	p, _ := autopilot.Preset(autopilot.PresetCustom)
	p.ReminderRoute = "EVENTS"
	p.RaidWindows = []autopilot.RaidWindow{{ID: "weekend-raids", Enabled: true, Label: "Weekend raids", Days: []int{5}, StartLocal: "18:00", EndLocal: "23:00",
		ReminderMinutes: []int{60, 15}, ReminderUnattended: unattended}}
	return p
}

func TestAutopilotRaidRemindersAreSentOnceWithoutMentionsAndNeverLate(t *testing.T) {
	w := newAutopilotWorld(t)
	w.savePolicy(raidPolicy(true))
	w.mode("AUTOPILOT")
	for _, at := range []string{"2026-03-13 16:59", "2026-03-13 17:00", "2026-03-13 17:01", "2026-03-13 17:02"} {
		w.at(at)
		w.eval()
	}
	if n := w.fake.delivered(apEventsChannel); n != 1 {
		t.Fatalf("the 60-minute reminder is sent once, got %d", n)
	}
	msg := w.fake.last
	if msg.AllowedMentions == nil || len(msg.AllowedMentions.Parse) != 0 || msg.Content != "" {
		t.Fatal("a public reminder must carry no mentions")
	}
	body := strings.ToLower(msg.Embeds[0].Title + " " + msg.Embeds[0].Description)
	for _, banned := range []string{"@everyone", "@here", "raiding is on", "raiding enabled", "raids are enabled", "raiding is now"} {
		if strings.Contains(body, banned) {
			t.Fatalf("the reminder must not claim raiding is on or ping anyone: %q", body)
		}
	}
	if !strings.Contains(body, "scheduled") {
		t.Fatalf("the reminder states the schedule: %q", body)
	}
	// Maintenance holds the 15-minute reminder; when it ends too late, the reminder is dropped.
	w.evidence[w.f.InstallationID] = func(now time.Time) autopilot.Evidence {
		e := apHealthy(12)(now)
		e.Maintenance = autopilot.Yes
		return e
	}
	w.at("2026-03-13 17:45")
	w.eval()
	w.at("2026-03-13 17:50")
	w.eval()
	delete(w.evidence, w.f.InstallationID)
	w.at("2026-03-13 17:57")
	w.eval()
	if n := w.fake.delivered(apEventsChannel); n != 1 {
		t.Fatalf("a reminder held past its grace is not sent late, got %d", n)
	}

	// After an outage: nothing is backfilled, however many reminders were missed.
	w2 := newAutopilotWorld(t)
	w2.savePolicy(raidPolicy(true))
	w2.mode("AUTOPILOT")
	w2.at("2026-03-13 17:59")
	w2.eval()
	w2.eval()
	if n := w2.fake.delivered(apEventsChannel); n != 0 {
		t.Fatalf("missed reminders are never sent in a burst, got %d", n)
	}

	// Quiet hours hold reminders.
	w3 := newAutopilotWorld(t)
	q := raidPolicy(true)
	q.QuietHours = autopilot.QuietHours{Enabled: true, Start: "16:00", End: "17:30"}
	w3.savePolicy(q)
	w3.mode("AUTOPILOT")
	w3.at("2026-03-13 17:00")
	w3.eval()
	if n := w3.fake.delivered(apEventsChannel); n != 0 {
		t.Fatal("quiet hours must hold a reminder")
	}
	w3.at("2026-03-13 17:45")
	w3.eval()
	if n := w3.fake.delivered(apEventsChannel); n != 1 {
		t.Fatalf("the 15-minute reminder is outside quiet hours and goes out, got %d", n)
	}
}

func TestAutopilotRaidChecklistIsAdvisoryOnly(t *testing.T) {
	w := newAutopilotWorld(t)
	w.savePolicy(raidPolicy(false))
	w.at("2026-03-13 12:00")
	rr := w.call(w.a.handleAutopilotChecklist, http.MethodGet, w.path("/autopilot/checklist?window=weekend-raids&check=1"), w.f.OwnerDiscordID, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("checklist: %d %s", rr.Code, rr.Body.String())
	}
	res := decodeBody[autopilotChecklistResponse](t, rr)
	if !res.Advisory {
		t.Fatal("the checklist is advisory")
	}
	state := map[string]string{}
	for _, i := range res.Items {
		state[i.Key] = i.State
	}
	if state["switch:disable_base_damage"] != autopilot.CheckWarn || state["switch:disable_container_damage"] != autopilot.CheckOK ||
		state["verify"] != autopilot.CheckManual || state["restore"] != autopilot.CheckManual || state["restart"] != autopilot.CheckUnknown {
		t.Fatalf("unexpected checklist: %+v", state)
	}
	if n := w.count(`SELECT COUNT(*) FROM autopilot_effects WHERE installation_id=$1`, w.f.InstallationID); n != 0 {
		t.Fatal("the checklist must change nothing")
	}
	if rr := w.call(w.a.handleAutopilotChecklist, http.MethodGet, w.path("/autopilot/checklist?window=nope"), w.f.OwnerDiscordID, nil, nil); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown window: %d", rr.Code)
	}
}

// --- simulation -------------------------------------------------------------------------------------------------

func TestAutopilotSimulationCallsNothing(t *testing.T) {
	w := newAutopilotWorld(t)
	draft := eventPolicy(true)
	draft.PrivateChannelID = apStaffChannel
	draft.Briefing = autopilot.BriefingPolicy{Enabled: true, LocalTime: "09:00", Unattended: true}
	start := time.Date(2026, 3, 13, 12, 0, 0, 0, time.UTC)
	var obs []autopilot.Observation
	for i := 0; i < 24*6; i++ {
		at := start.Add(time.Duration(i) * 10 * time.Minute)
		obs = append(obs, autopilot.Observation{At: at, PlayersKnown: true, Players: 12})
	}
	rr := w.call(w.a.handleAutopilotSimulate, http.MethodPost, w.path("/autopilot/simulate"), w.f.OwnerDiscordID, autopilotSimRequest{Policy: &draft, Mode: "AUTOPILOT", Observations: obs}, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("simulate: %d %s", rr.Code, rr.Body.String())
	}
	res := decodeBody[autopilot.SimResult](t, rr)
	got := map[string]int{}
	for _, e := range res.Entries {
		got[string(e.Action)+":"+e.Outcome]++
	}
	if got["RECURRING_EVENT:WOULD_RUN"] != 1 || got["DAILY_BRIEFING:WOULD_RUN"] != 1 {
		t.Fatalf("simulation result: %+v", got)
	}
	// With no recorded history it says so instead of inventing a result.
	rr = w.call(w.a.handleAutopilotSimulate, http.MethodPost, w.path("/autopilot/simulate"), w.f.OwnerDiscordID, autopilotSimRequest{Policy: &draft}, nil)
	res = decodeBody[autopilot.SimResult](t, rr)
	if res.Sufficient || len(res.Entries) != 0 || res.Note == "" {
		t.Fatalf("no history must be reported as insufficient: %+v", res)
	}
	if attempts, edits := w.fake.counts(); attempts != 0 || edits != 0 || w.events() != 0 {
		t.Fatal("a simulation must call and create nothing")
	}
	if n := w.count(`SELECT COUNT(*) FROM autopilot_policies WHERE installation_id=$1`, w.f.InstallationID); n != 0 {
		t.Fatal("simulating a draft must not save it")
	}
}

// --- health -----------------------------------------------------------------------------------------------------

func TestAutopilotOverviewKeepsUnknownUnknown(t *testing.T) {
	w := newAutopilotWorld(t)
	inst := w.f.InstallationID
	cases := []struct {
		name string
		ev   func(now time.Time) autopilot.Evidence
		want string
	}{
		{"healthy", apHealthy(12), autopilot.CondHealthy},
		{"empty", apHealthy(0), autopilot.CondEmptyServer},
		{"no reading", func(now time.Time) autopilot.Evidence {
			return autopilot.Evidence{Now: now, InstallationStatus: repository.InstallationReady, ServerLinked: true}
		}, autopilot.CondUnknown},
		{"provider", func(now time.Time) autopilot.Evidence {
			e := apHealthy(12)(now)
			e.NitradoReachable = autopilot.No
			return e
		}, autopilot.CondProviderFailure},
		{"worker", func(now time.Time) autopilot.Evidence { e := apHealthy(12)(now); e.WorkerRunning = false; return e }, autopilot.CondWorkerIssue},
		{"outage", func(now time.Time) autopilot.Evidence {
			e := apHealthy(12)(now)
			e.GameState, e.GameSilentFor = "DOWN", 40*time.Minute
			return e
		}, autopilot.CondOutage},
		{"stale", func(now time.Time) autopilot.Evidence {
			e := apHealthy(12)(now)
			old := now.Add(-30 * time.Minute)
			e.LastLogCheckAt = &old
			return e
		}, autopilot.CondStaleData},
	}
	for _, tc := range cases {
		w.evidence[inst] = tc.ev
		v := w.view(w.f.OwnerDiscordID)
		if v.Now.Assessment.Condition != tc.want {
			t.Fatalf("%s: condition %s, want %s", tc.name, v.Now.Assessment.Condition, tc.want)
		}
		if tc.want == autopilot.CondUnknown && (v.Now.Assessment.Players.State != "UNKNOWN" || v.Now.Assessment.Game.State != "UNKNOWN") {
			t.Fatalf("an unknown reading must stay unknown: %+v", v.Now.Assessment)
		}
		if tc.want == autopilot.CondOutage && !v.Now.Restart.Applies {
			t.Fatal("an outage must carry the restart advice")
		}
	}
	if attempts, edits := w.fake.counts(); attempts != 0 || edits != 0 {
		t.Fatal("reading the overview must not call Discord")
	}
}

// --- a whole local day ------------------------------------------------------------------------------------------

func TestAutopilotSupremacyDay(t *testing.T) {
	w := newAutopilotWorld(t)
	ctx := context.Background()
	// A second customer with Autopilot available but never opened.
	other := buildInstallationFixture(t, w.a, w.verifier)

	p := briefingPolicy(true)
	p.Panel = autopilot.PanelPolicy{Enabled: true, Repair: true, Unattended: true}
	p.Events = eventPolicy(true).Events
	p.ReminderRoute = "EVENTS"
	p.RaidWindows = raidPolicy(true).RaidWindows
	p.RaidWindows[0].StartLocal, p.RaidWindows[0].EndLocal = "21:00", "23:30"
	p.DailyRoutine = true
	w.at("2026-03-13 00:00")
	w.savePolicy(p)
	w.mode("AUTOPILOT")

	// Friday 13 March 2026, one tick a minute, on two replicas.
	replica := w.replica()
	start := w.clock()
	players := func(minute int) int {
		switch h := minute / 60; {
		case h < 8:
			return 2
		case h < 17:
			return 6
		default:
			return 14
		}
	}
	for minute := 0; minute < 24*60; minute++ {
		now := start.Add(time.Duration(minute) * time.Minute)
		w.setNow(now)
		w.mu.Lock()
		w.evidence[w.f.InstallationID] = apHealthy(players(minute))
		w.mu.Unlock()
		w.a.autopilotTick(ctx, now)
		replica.autopilotTick(ctx, now)
	}

	attempts, edits := w.fake.counts()
	private, public := w.fake.delivered(apStaffChannel), w.fake.delivered(apEventsChannel)
	t.Logf("SUPREMACY® day: %d send attempts (%d private, %d public), %d panel edits, %d events, %d duplicate claims rejected",
		attempts, private, public, edits, w.events(), w.a.autopilotMetrics.duplicateRejected.Load()+replica.autopilotMetrics.duplicateRejected.Load())
	if private != 2 {
		t.Fatalf("private channel: one control panel and one briefing, got %d: %v", private, w.fake.titles(apStaffChannel))
	}
	if public != 2 {
		t.Fatalf("events channel: the 60- and 15-minute reminders, got %d: %v", public, w.fake.titles(apEventsChannel))
	}
	if attempts != 4 {
		t.Fatalf("exactly four messages are sent in the day, got %d attempts", attempts)
	}
	if n := w.events(); n != 1 {
		t.Fatalf("exactly one event is created, got %d", n)
	}
	// The panel changes when the player count, the next item or the last result changes; it is
	// never edited more often than once every two minutes.
	if edits == 0 || edits > 24*30 {
		t.Fatalf("panel edits out of range: %d", edits)
	}
	if n := w.count(`SELECT COUNT(*) FROM autopilot_effects WHERE installation_id=$1 AND status NOT IN ('DONE','SKIPPED')`, w.f.InstallationID); n != 0 {
		t.Fatalf("every effect of the day is settled, %d are not", n)
	}
	if n := w.count(`SELECT COUNT(*) FROM autopilot_effects WHERE installation_id=$1 AND status='DONE'`, w.f.InstallationID); n != 5 {
		t.Fatalf("five effects ran (panel, briefing, two reminders, one event), got %d", n)
	}
	// The other customer: no row, no call.
	if n := w.count(`SELECT (SELECT COUNT(*) FROM autopilot_policies WHERE installation_id=$1)+(SELECT COUNT(*) FROM autopilot_effects WHERE installation_id=$1)
+(SELECT COUNT(*) FROM autopilot_proposals WHERE installation_id=$1)+(SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1)`, other.InstallationID); n != 0 {
		t.Fatalf("the second server must have zero Autopilot rows, got %d", n)
	}
	v := w.view(w.f.OwnerDiscordID)
	if len(v.Recent) == 0 || v.State != "AUTOPILOT" {
		t.Fatalf("the day must be on the timeline: %d entries, state %s", len(v.Recent), v.State)
	}
}

// --- cost with Autopilot unused ---------------------------------------------------------------------------------

func TestAutopilotTickCostWhenUnused(t *testing.T) {
	w := newAutopilotWorld(t)
	ctx := context.Background()
	evidenceReads := 0
	w.a.autopilotHooks.evidence = func(_ context.Context, _ repository.AutopilotTarget, now time.Time) autopilot.Evidence {
		evidenceReads++
		return apHealthy(1)(now)
	}
	const runs = 200
	began := time.Now()
	for i := 0; i < runs; i++ {
		w.a.autopilotTick(ctx, w.clock())
	}
	per := time.Since(began) / runs
	t.Logf("autopilot tick with every installation OFF: %s per tick (one indexed query, no evidence read)", per)
	if evidenceReads != 0 {
		t.Fatalf("with every installation OFF no health evidence is read, got %d reads", evidenceReads)
	}
	if attempts, edits := w.fake.counts(); attempts != 0 || edits != 0 {
		t.Fatal("an unused Autopilot calls nothing")
	}
	if per > 50*time.Millisecond {
		t.Fatalf("an unused tick should be a single small query; it took %s", per)
	}
}
