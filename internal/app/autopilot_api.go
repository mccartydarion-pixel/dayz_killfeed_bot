package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/yourname/dayz-killfeed/internal/autopilot"
	competitiveevents "github.com/yourname/dayz-killfeed/internal/events"
	"github.com/yourname/dayz-killfeed/internal/nitrado"
	"github.com/yourname/dayz-killfeed/internal/permissions"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The Autopilot API (docs/AUTOPILOT.md "API"). Every route resolves the installation from the
// signed-in member's own scope (requireCapability); no route accepts a guild, channel or server
// id to act on. The JSON below is a contract with the website: add fields, do not rename them.

const autopilotAutomationsLink = "/dashboard/community/seasons?tab=automations#automations"

func (a *App) registerAutopilotRoutes(adminBase string) {
	h := a.HTTPServer.Handle
	h("GET "+adminBase+"/autopilot", a.handleAutopilotGet)
	h("PUT "+adminBase+"/autopilot/policy", a.handleAutopilotSavePolicy)
	h("POST "+adminBase+"/autopilot/mode", a.handleAutopilotMode)
	h("POST "+adminBase+"/autopilot/pause", a.handleAutopilotPause)
	h("POST "+adminBase+"/autopilot/resume", a.handleAutopilotResume)
	h("POST "+adminBase+"/autopilot/proposals/{proposalID}/approve", a.handleAutopilotApprove)
	h("POST "+adminBase+"/autopilot/proposals/{proposalID}/reject", a.handleAutopilotReject)
	h("POST "+adminBase+"/autopilot/simulate", a.handleAutopilotSimulate)
	h("GET "+adminBase+"/autopilot/checklist", a.handleAutopilotChecklist)
}

func (a *App) registerAutopilotAdminAPI() {
	if a.HTTPServer == nil {
		return
	}
	a.adminHandle("GET /api/admin/autopilot", a.handleOwnerAutopilot)
	a.adminHandle("PUT /api/admin/autopilot/stop", a.handleOwnerAutopilotStop)
}

// autopilotActor is the gate every installation route shares.
func (a *App) autopilotActor(w http.ResponseWriter, r *http.Request, capability permissions.Capability, write bool) (adminActor, repository.AutopilotTarget, bool) {
	ac, ok := a.requireCapability(w, r, capability)
	if !ok {
		return ac, repository.AutopilotTarget{}, false
	}
	if a.Autopilot == nil {
		writeSaaSError(w, codeInternalError, "Autopilot is unavailable")
		return ac, repository.AutopilotTarget{}, false
	}
	limiter := a.saasAdminReadLimiter
	if write {
		limiter = a.saasAdminActionLimiter
	}
	if !enforceRateLimit(w, limiter, rateLimitKey(r)) {
		return ac, repository.AutopilotTarget{}, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	t, err := a.Autopilot.Target(ctx, ac.scope.OrganizationID, ac.scope.InstallationID)
	if errors.Is(err, repository.ErrAutopilotNotFound) {
		writeSaaSError(w, codeNotFound, "installation not found")
		return ac, t, false
	}
	if err != nil {
		slog.Warn("component=autopilot", "event", "target_load_failed", "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not load Autopilot")
		return ac, t, false
	}
	return ac, t, true
}

// --- the overview -----------------------------------------------------------------------------------------------

type autopilotNeedDTO struct {
	Kind        string `json:"kind"`
	Title       string `json:"title"`
	Detail      string `json:"detail"`
	Tone        string `json:"tone"` // danger, warning or info
	ProposalID  int64  `json:"proposalId,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Action      string `json:"action,omitempty"`
	ExpiresAt   string `json:"expiresAt,omitempty"`
	// Link names the existing screen where staff act, when there is one.
	Link string `json:"link,omitempty"`
}

type autopilotIndependentDTO struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	On    bool   `json:"on"`
	Link  string `json:"link"`
}

type autopilotNowDTO struct {
	Assessment    autopilot.Assessment         `json:"assessment"`
	Maintenance   string                       `json:"maintenance"` // YES, NO or UNKNOWN
	NextRestartAt *time.Time                   `json:"nextRestartAt"`
	Incidents     []autopilot.Incident         `json:"incidents"`
	Pending       []autopilot.PendingOperation `json:"pending"`
	Restart       autopilot.RestartAdvice      `json:"restart"`
	CheckedAt     time.Time                    `json:"checkedAt"`
	// Detailed is false when the member may not see server health; only the headline is sent.
	Detailed bool `json:"detailed"`
}

type autopilotTemplateDTO struct {
	Key           string `json:"key"`
	Name          string `json:"name"`
	DurationHours int    `json:"durationHours"`
	// Unattended is whether Autopilot may start it without an approval (zero prizes, no owner input).
	Unattended bool `json:"unattended"`
}

type autopilotView struct {
	// Available is false when Autopilot is not offered for this installation.
	Available  bool   `json:"available"`
	Mode       string `json:"mode"`
	Paused     bool   `json:"paused"`
	State      string `json:"state"`
	StateLabel string `json:"stateLabel"`
	PausedBy   string `json:"pausedBy,omitempty"`
	GlobalStop struct {
		State  string `json:"state"` // YES, NO or UNKNOWN
		Reason string `json:"reason"`
	} `json:"globalStop"`
	Version     int64            `json:"version"`
	Policy      autopilot.Policy `json:"policy"`
	PolicyError string           `json:"policyError,omitempty"`
	Timezone    struct {
		Name  string `json:"name"`
		Valid bool   `json:"valid"`
	} `json:"timezone"`
	Server struct {
		ID           int64  `json:"id"`
		Name         string `json:"name"`
		GuildServers int    `json:"guildServers"`
	} `json:"server"`
	Permissions struct {
		Manage  bool `json:"manage"`
		Approve bool `json:"approve"`
		Pause   bool `json:"pause"`
		Health  bool `json:"health"`
	} `json:"permissions"`
	Private struct {
		ChannelID string `json:"channelId"`
		State     string `json:"state"` // UNSET, YES, NO or UNKNOWN
		Detail    string `json:"detail"`
	} `json:"private"`
	ReminderChannelSet bool                           `json:"reminderChannelSet"`
	Now                autopilotNowDTO                `json:"now"`
	Next               []autopilotUpcomingDTO         `json:"next"`
	NeedsYou           []autopilotNeedDTO             `json:"needsYou"`
	Recent             []repository.AutopilotActivity `json:"recent"`
	Independent        []autopilotIndependentDTO      `json:"independent"`
	Panel              repository.AutopilotPanel      `json:"panel"`
	Suggestions        []autopilot.Suggestion         `json:"suggestions"`
	Catalog            []autopilot.ActionInfo         `json:"catalog"`
	Templates          []autopilotTemplateDTO         `json:"templates"`
	Presets            map[string]autopilot.Policy    `json:"presets"`
	ReminderRoutes     []string                       `json:"reminderRoutes"`
	Metrics            autopilotMetricsDTO            `json:"metrics"`
	LastEvaluatedAt    *time.Time                     `json:"lastEvaluatedAt"`
	LastError          string                         `json:"lastError,omitempty"`
}

func triText(t autopilot.Tri) string {
	switch t {
	case autopilot.Yes:
		return "YES"
	case autopilot.No:
		return "NO"
	}
	return "UNKNOWN"
}

// autopilotPrivacyCache keeps the overview from asking Discord on every page load. A send never
// uses it: the gate asks Discord itself immediately before every post and edit.
type autopilotPrivacyCache struct {
	mu sync.Mutex
	m  map[string]autopilotPrivacyEntry
}

type autopilotPrivacyEntry struct {
	at     time.Time
	state  autopilot.Tri
	detail string
}

var autopilotViewPrivacy autopilotPrivacyCache

func (a *App) autopilotPrivateForView(ctx context.Context, discordGuildID, channelID string, now time.Time) (autopilot.Tri, string) {
	key := discordGuildID + "/" + channelID
	autopilotViewPrivacy.mu.Lock()
	e, ok := autopilotViewPrivacy.m[key]
	autopilotViewPrivacy.mu.Unlock()
	if ok && now.Sub(e.at) < time.Minute && now.Sub(e.at) >= 0 && a.autopilotHooks.private == nil {
		return e.state, e.detail
	}
	state, detail := a.autopilotPrivate(ctx, discordGuildID, channelID)
	autopilotViewPrivacy.mu.Lock()
	if autopilotViewPrivacy.m == nil || len(autopilotViewPrivacy.m) > 2000 {
		autopilotViewPrivacy.m = map[string]autopilotPrivacyEntry{}
	}
	autopilotViewPrivacy.m[key] = autopilotPrivacyEntry{at: now, state: state, detail: detail}
	autopilotViewPrivacy.mu.Unlock()
	return state, detail
}

// autopilotBuildView assembles the overview for one member. It reads; it sends nothing.
func (a *App) autopilotBuildView(ctx context.Context, t repository.AutopilotTarget, level permissions.Level, now time.Time) autopilotView {
	inst := t.State.InstallationID
	var c autopilotContext
	if a.autopilotFlag(inst) {
		c = a.autopilotLoad(ctx, t, now)
	} else {
		// Not available for this installation: answer without reading health, events, billing
		// or the emergency stop. The website asks on every Home load, for every customer.
		c = autopilotContext{t: t, now: now, enabledAt: now}
		c.loc, c.tzValid = autopilot.LoadLocation(t.Timezone)
		c.evidence = autopilot.Evidence{Now: now, InstallationStatus: t.Status, ServerLinked: t.ServerID > 0}
		c.assess = autopilot.Assess(c.evidence)
		if _, err := t.State.Policy.Validate(autopilotTemplate); err != nil {
			c.policyErr = err.Error()
		} else {
			c.policyOK = true
		}
	}
	mode, modeOK := autopilot.ParseMode(t.State.Mode)
	var v autopilotView
	v.Available = c.flag
	v.Mode, v.Paused, v.PausedBy = t.State.Mode, t.State.Paused, t.State.PausedBy
	v.State = autopilot.EffectiveState(mode, t.State.Paused)
	if !modeOK {
		v.State = "UNKNOWN"
	}
	v.StateLabel = autopilot.StateLabel(v.State)
	v.GlobalStop.State, v.GlobalStop.Reason = triText(c.stop), c.stopNote
	v.Version, v.Policy, v.PolicyError = t.State.Version, t.State.Policy, c.policyErr
	if v.Policy.Events == nil {
		v.Policy.Events = []autopilot.EventRule{}
	}
	if v.Policy.RaidWindows == nil {
		v.Policy.RaidWindows = []autopilot.RaidWindow{}
	}
	v.Timezone.Name, v.Timezone.Valid = t.Timezone, c.tzValid
	v.Server.ID, v.Server.Name, v.Server.GuildServers = t.ServerID, t.ServerName, t.GuildServers
	v.Permissions.Manage = permissions.Allows(level, permissions.CapFeatureSettingsManage)
	v.Permissions.Approve = v.Permissions.Manage && permissions.Allows(level, permissions.CapEventsManage)
	v.Permissions.Pause = permissions.Allows(level, permissions.CapFeatureSettingsView)
	v.Permissions.Health = permissions.Allows(level, permissions.CapServerStatusView)
	v.LastEvaluatedAt, v.LastError = t.State.LastEvaluatedAt, t.State.LastError
	v.Catalog, v.ReminderRoutes, v.Metrics = autopilot.Catalog, autopilot.ReminderRoutes, a.autopilotMetrics.dto()
	v.Presets = map[string]autopilot.Policy{}
	for _, name := range []string{autopilot.PresetCompetitive, autopilot.PresetSurvival, autopilot.PresetCustom} {
		v.Presets[name], _ = autopilot.Preset(name)
	}
	v.Templates = []autopilotTemplateDTO{}
	for _, tpl := range competitiveevents.Templates() {
		if !tpl.NeedsWeapons {
			v.Templates = append(v.Templates, autopilotTemplateDTO{Key: tpl.Key, Name: tpl.Name, DurationHours: tpl.DurationHours, Unattended: autopilot.UnattendedTemplate(tpl.Key)})
		}
	}
	v.Next, v.NeedsYou, v.Recent, v.Independent, v.Suggestions = []autopilotUpcomingDTO{}, []autopilotNeedDTO{}, []repository.AutopilotActivity{}, []autopilotIndependentDTO{}, []autopilot.Suggestion{}
	v.Now = autopilotNowDTO{Assessment: c.assess, Maintenance: triText(c.evidence.Maintenance), NextRestartAt: c.evidence.NextRestartAt,
		Incidents: c.evidence.Incidents, Pending: c.evidence.Pending, Restart: autopilot.AssessRestart(c.evidence, c.assess), CheckedAt: now, Detailed: v.Permissions.Health}
	if !v.Permissions.Health {
		// Server health belongs to a higher level: keep the one-line answer, drop the detail.
		a := c.assess
		v.Now = autopilotNowDTO{Assessment: autopilot.Assessment{Condition: a.Condition, Headline: a.Headline, Advice: a.Advice,
			Game: autopilot.Fact{State: a.Game.State, Label: a.Game.Label, Tone: a.Game.Tone}, Feed: autopilot.Fact{State: a.Feed.State, Label: a.Feed.Label, Tone: a.Feed.Tone},
			Players: autopilot.Fact{State: "HIDDEN", Label: "Not shown at your level", Tone: "neutral"}, Delivery: autopilot.Fact{State: "HIDDEN", Label: "Not shown at your level", Tone: "neutral"}},
			Maintenance: triText(c.evidence.Maintenance), CheckedAt: now, Restart: autopilot.RestartAdvice{Blockers: []string{}}}
	}
	if v.Now.Incidents == nil {
		v.Now.Incidents = []autopilot.Incident{}
	}
	if v.Now.Pending == nil {
		v.Now.Pending = []autopilot.PendingOperation{}
	}
	if !c.flag {
		return v
	}
	v.Next = a.autopilotUpcoming(c)
	if recent, err := a.Autopilot.Activity(ctx, inst, 40); err == nil {
		v.Recent = recent
	}
	if panel, err := a.Autopilot.Panel(ctx, inst); err == nil {
		v.Panel = panel
	}

	p := t.State.Policy
	need := func(n autopilotNeedDTO) { v.NeedsYou = append(v.NeedsYou, n) }
	acting := modeOK && (mode == autopilot.ModeAssisted || mode == autopilot.ModeAutopilot)
	switch c.stop {
	case autopilot.Yes:
		need(autopilotNeedDTO{Kind: "GLOBAL_STOP", Tone: "warning", Title: "Autopilot is stopped for every server", Detail: orDefault(c.stopNote, "CHAMPIONS stopped Autopilot.") + " Your existing automations keep running."})
	case autopilot.Unknown:
		need(autopilotNeedDTO{Kind: "GLOBAL_STOP_UNKNOWN", Tone: "warning", Title: "The emergency stop could not be read", Detail: "Nothing runs until it can be."})
	}
	if c.policyErr != "" {
		need(autopilotNeedDTO{Kind: "POLICY_INVALID", Tone: "danger", Title: "The saved settings are not valid", Detail: c.policyErr + " Nothing runs until they are saved again."})
	}
	scheduled := p.Briefing.Enabled || len(p.Events) > 0 || len(p.RaidWindows) > 0
	if !c.tzValid && scheduled {
		need(autopilotNeedDTO{Kind: "TIMEZONE", Tone: "danger", Title: "Set the server's timezone", Detail: "“" + t.Timezone + "” is not a real timezone, so no local time can be trusted.", Link: "server-settings"})
	}
	v.Private.ChannelID, v.Private.State = p.PrivateChannelID, "UNSET"
	if p.PrivateChannelID != "" {
		state, detail := a.autopilotPrivateForView(ctx, t.DiscordGuildID, p.PrivateChannelID, now)
		v.Private.State, v.Private.Detail = triText(state), detail
		switch state {
		case autopilot.No:
			need(autopilotNeedDTO{Kind: "CHANNEL_NOT_PRIVATE", Tone: "danger", Title: "The private channel is not private", Detail: detail + " Nothing is posted there until it is."})
		case autopilot.Unknown:
			need(autopilotNeedDTO{Kind: "CHANNEL_UNKNOWN", Tone: "warning", Title: "The private channel could not be checked", Detail: orDefault(detail, "Discord could not be asked.") + " Nothing is posted until it can be."})
		}
	} else if p.Briefing.Enabled || p.Panel.Enabled {
		need(autopilotNeedDTO{Kind: "NO_CHANNEL", Tone: "warning", Title: "Choose a private channel", Detail: "The briefing and the control panel need a private staff channel."})
	}
	if p.ReminderRoute != "" {
		ch, err := a.autopilotReminderChannel(ctx, t, p.ReminderRoute)
		v.ReminderChannelSet = err == nil && ch != ""
		for _, w := range p.RaidWindows {
			if w.Enabled && len(w.ReminderMinutes) > 0 && err == nil && ch == "" {
				need(autopilotNeedDTO{Kind: "NO_REMINDER_CHANNEL", Tone: "warning", Title: "No events channel is set", Detail: "Raid reminders go to the events channel. Until one is set, they are not sent anywhere else.", Link: "channels"})
				break
			}
		}
	}
	switch v.Panel.Status {
	case repository.PanelMissing:
		if !p.Panel.Repair {
			need(autopilotNeedDTO{Kind: "PANEL_MISSING", Tone: "warning", Title: "The control panel was deleted in Discord", Detail: "Switch on “Restore the panel if it is deleted” to have it posted again."})
		}
	case repository.PanelBlocked:
		need(autopilotNeedDTO{Kind: "PANEL_BLOCKED", Tone: "warning", Title: "The control panel cannot be updated", Detail: v.Panel.LastError})
	}
	// A panel posted in a channel that is no longer the chosen one is never edited or removed by
	// Autopilot. It is said here instead, so it does not go on showing an old state unnoticed.
	if v.Panel.MessageID != "" && v.Panel.ChannelID != "" && v.Panel.ChannelID != p.PrivateChannelID && v.Panel.Status != repository.PanelMissing {
		need(autopilotNeedDTO{Kind: "PANEL_STALE", Tone: "warning", Title: "An earlier control panel is no longer updated",
			Detail: fmt.Sprintf("The panel posted in <#%s> still shows its last state, because another private channel was chosen. Autopilot does not edit or delete it. Delete that message in Discord if it is not wanted.", v.Panel.ChannelID)})
	}
	if c.t.GuildServers > 1 {
		for _, rule := range p.Events {
			if rule.Enabled {
				need(autopilotNeedDTO{Kind: "EVENT_SCOPE", Tone: "info", Title: "Events are shared by every server in this Discord server",
					Detail: fmt.Sprintf("%d servers share it, so a recurring event always asks for an approval here.", c.t.GuildServers)})
				break
			}
		}
	}
	if acting {
		if open, err := a.Autopilot.Proposals(ctx, inst, true, 20); err == nil {
			for _, pr := range open {
				if pr.ExpiresAt.After(now) {
					need(autopilotNeedDTO{Kind: "PROPOSAL", Tone: "info", Title: pr.Title, Detail: pr.Summary, ProposalID: pr.ID, Fingerprint: pr.Fingerprint,
						Action: pr.Action, ExpiresAt: pr.ExpiresAt.UTC().Format(time.RFC3339)})
				}
			}
		}
		if effects, err := a.Autopilot.OpenEffects(ctx, inst); err == nil {
			for _, e := range effects {
				if e.Status == repository.EffectReview {
					info, _ := autopilot.Info(autopilot.Action(e.Action))
					need(autopilotNeedDTO{Kind: "REVIEW", Tone: "warning", Title: info.Label + ": outcome unknown", Action: e.Action,
						Detail: orDefault(e.Detail, "The outcome is unknown.") + " CHAMPIONS checks the destination before anything is sent again."})
				}
			}
		}
	}
	if v.Permissions.Health {
		if r := v.Now.Restart; r.Applies {
			need(autopilotNeedDTO{Kind: "RESTART", Tone: "danger", Title: "The server looks down", Detail: r.Summary + " " + r.NextStep, Link: r.ManualFlow})
		}
		switch c.assess.Condition {
		case autopilot.CondWorkerIssue, autopilot.CondProviderFailure:
			need(autopilotNeedDTO{Kind: c.assess.Condition, Tone: "warning", Title: c.assess.Headline, Detail: c.assess.Advice})
		}
	}

	// What already runs without Autopilot. Listed so nothing looks missing; changed where it lives.
	if a.Upgrades != nil && t.ServerID > 0 {
		if s, err := a.Upgrades.Settings(ctx, t.ServerID); err == nil {
			add := func(key, label string, on bool) {
				v.Independent = append(v.Independent, autopilotIndependentDTO{Key: key, Label: label, On: on, Link: autopilotAutomationsLink})
			}
			add("dailyLoginCredits", "Daily play rewards", s.DailyLoginCredits > 0)
			add("seasonRewards", "Season rewards for the top three", s.SeasonRewards[0] > 0 || s.SeasonRewards[1] > 0 || s.SeasonRewards[2] > 0)
			add("eventScoreboard", "Live event scoreboard", s.EventScoreboard)
			add("winback", "Win-back messages", s.WinbackEnabled)
			add("featureAnnouncements", "Feature announcements", s.FeatureAnnouncements)
		}
	}

	if sp := p.Suggestions; (sp.LowPopulation || sp.PeakHourEvents || sp.DominantFaction || sp.Economy) && t.ServerID > 0 && c.tzValid {
		in := autopilot.SuggestInput{Policy: sp}
		from := now.Add(-28 * 24 * time.Hour)
		if hours, err := a.Autopilot.HourlyPeaks(ctx, t.ServerID, from, now); err == nil {
			days := map[string]bool{}
			for _, h := range hours {
				local := h.Hour.In(c.loc)
				in.Hours = append(in.Hours, autopilot.HourSample{Day: local.Format("2006-01-02"), Hour: local.Hour(), Peak: h.Peak})
				days[local.Format("2006-01-02")] = true
			}
			in.FactionDays = len(days)
		}
		if sp.DominantFaction {
			if kills, err := a.Autopilot.FactionKillsSince(ctx, t.GuildID, t.ServerID, from); err == nil {
				in.FactionKills = kills
			}
		}
		v.Suggestions = autopilot.Suggest(in)
	}
	return v
}

func (a *App) writeAutopilotView(w http.ResponseWriter, r *http.Request, ac adminActor) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*adminTimeout)
	defer cancel()
	t, err := a.Autopilot.Target(ctx, ac.scope.OrganizationID, ac.scope.InstallationID)
	if err != nil {
		writeSaaSError(w, codeInternalError, "could not load Autopilot")
		return
	}
	writeSaaSJSON(w, http.StatusOK, a.autopilotBuildView(ctx, t, ac.level, a.autopilotNow()))
}

func (a *App) handleAutopilotGet(w http.ResponseWriter, r *http.Request) {
	ac, _, ok := a.autopilotActor(w, r, permissions.CapFeatureSettingsView, false)
	if !ok {
		return
	}
	a.writeAutopilotView(w, r, ac)
}

// --- settings, mode, pause --------------------------------------------------------------------------------------

func (a *App) autopilotControl(ctx context.Context, t repository.AutopilotTarget, actor, outcome, detail string, now time.Time) {
	c := autopilotContext{t: t, now: now}
	a.autopilotNote(ctx, c, repository.ActivityControl, "", "", outcome, detail, actor, "")
}

type autopilotPolicyRequest struct {
	Version int64            `json:"version"`
	Policy  autopilot.Policy `json:"policy"`
}

func (a *App) handleAutopilotSavePolicy(w http.ResponseWriter, r *http.Request) {
	ac, t, ok := a.autopilotActor(w, r, permissions.CapFeatureSettingsManage, true)
	if !ok {
		return
	}
	req, ok := decodeJSONBody[autopilotPolicyRequest](w, r)
	if !ok {
		return
	}
	if !a.autopilotFlag(t.State.InstallationID) {
		writeSaaSError(w, codeForbidden, "Autopilot is not available for this server")
		return
	}
	clean, err := req.Policy.Validate(autopilotTemplate)
	if err != nil {
		writeSaaSError(w, codeInvalidRequest, err.Error())
		return
	}
	// A rule that can create an event, or a public reminder, is an events decision too.
	if (len(clean.Events) > 0 || len(clean.RaidWindows) > 0) && !permissions.Allows(ac.level, permissions.CapEventsManage) {
		writeSaaSError(w, codeForbidden, "recurring events and reminders need the events permission")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	now := a.autopilotNow()
	saved, err := a.Autopilot.SavePolicy(ctx, t.State.InstallationID, req.Version, clean, ac.user.DiscordUserID, now)
	if errors.Is(err, repository.ErrAutopilotConflict) {
		writeSaaSError(w, codeConflict, "These settings were changed somewhere else. Reload and try again.")
		return
	}
	if err != nil {
		slog.Warn("component=autopilot", "event", "policy_save_failed", "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not save Autopilot settings")
		return
	}
	a.recordAudit(ctx, ac, "AUTOPILOT_POLICY_SAVE", fmt.Sprintf("installation:%d", t.State.InstallationID), "", "success", t.State.Policy, saved.Policy)
	a.autopilotControl(ctx, t, ac.user.DiscordUserID, "SETTINGS_SAVED", "Settings saved. Open proposals were withdrawn.", now)
	a.writeAutopilotView(w, r, ac)
}

type autopilotModeRequest struct {
	Mode    string `json:"mode"`
	Confirm string `json:"confirm"`
}

func (a *App) handleAutopilotMode(w http.ResponseWriter, r *http.Request) {
	ac, t, ok := a.autopilotActor(w, r, permissions.CapFeatureSettingsManage, true)
	if !ok {
		return
	}
	req, ok := decodeJSONBody[autopilotModeRequest](w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*adminTimeout)
	defer cancel()
	inst := t.State.InstallationID
	current, _ := autopilot.ParseMode(t.State.Mode)
	stop, _ := a.autopilotStop(ctx)
	next, d := autopilot.ModeChange(current, req.Mode, req.Confirm, a.autopilotFlag(inst), stop)
	if !d.Allow {
		writeSaaSError(w, codeInvalidRequest, d.Reason)
		return
	}
	if next != autopilot.ModeOff && t.ServerID <= 0 {
		writeSaaSError(w, codeInvalidRequest, "select a DayZ server first")
		return
	}
	now := a.autopilotNow()
	if _, err := a.Autopilot.SetMode(ctx, inst, next, ac.user.DiscordUserID, now); err != nil {
		slog.Warn("component=autopilot", "event", "mode_save_failed", "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not change the Autopilot mode")
		return
	}
	a.recordAudit(ctx, ac, "AUTOPILOT_MODE", fmt.Sprintf("installation:%d", inst), "", "success", map[string]string{"mode": t.State.Mode}, map[string]string{"mode": string(next)})
	a.autopilotControl(ctx, t, ac.user.DiscordUserID, "MODE_"+string(next), "Mode set to "+autopilot.StateLabel(string(next))+".", now)
	if fresh, err := a.Autopilot.Target(ctx, ac.scope.OrganizationID, inst); err == nil {
		a.autopilotPanelSync(ctx, a.autopilotLoad(ctx, fresh, now), true)
	}
	a.writeAutopilotView(w, r, ac)
}

// autopilotSetPaused pauses or resumes one installation, from the website or the Discord panel.
func (a *App) autopilotSetPaused(ctx context.Context, t repository.AutopilotTarget, paused bool, actor string, now time.Time) (repository.AutopilotState, error) {
	inst := t.State.InstallationID
	if !t.State.Exists {
		return t.State, errors.New("Autopilot has not been set up for this server")
	}
	st, err := a.Autopilot.SetPaused(ctx, inst, paused, actor, now)
	if err != nil {
		slog.Warn("component=autopilot", "event", "pause_save_failed", "err", err.Error())
		return st, errors.New("the change could not be saved")
	}
	if t.State.Paused != paused {
		word, detail := "RESUMED", "Resumed. Work that was due while paused is not run."
		if paused {
			word, detail = "PAUSED", "Paused. Open proposals and queued retries were cancelled."
		}
		a.autopilotControl(ctx, t, actor, word, detail, now)
		c := autopilotContext{t: t, now: now}
		a.autopilotAudit(ctx, c, actor, "", "installation:"+strconv.FormatInt(inst, 10), "success", word)
	}
	if fresh, err := a.Autopilot.Target(ctx, t.OrganizationID, inst); err == nil {
		a.autopilotPanelSync(ctx, a.autopilotLoad(ctx, fresh, now), true)
	}
	return st, nil
}

func (a *App) handleAutopilotPause(w http.ResponseWriter, r *http.Request) {
	// Pausing only ever stops things, so the viewing level may do it.
	ac, t, ok := a.autopilotActor(w, r, permissions.CapFeatureSettingsView, true)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*adminTimeout)
	defer cancel()
	if _, err := a.autopilotSetPaused(ctx, t, true, ac.user.DiscordUserID, a.autopilotNow()); err != nil {
		writeSaaSError(w, codeInvalidRequest, err.Error())
		return
	}
	a.writeAutopilotView(w, r, ac)
}

func (a *App) handleAutopilotResume(w http.ResponseWriter, r *http.Request) {
	ac, t, ok := a.autopilotActor(w, r, permissions.CapFeatureSettingsManage, true)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*adminTimeout)
	defer cancel()
	if _, err := a.autopilotSetPaused(ctx, t, false, ac.user.DiscordUserID, a.autopilotNow()); err != nil {
		writeSaaSError(w, codeInvalidRequest, err.Error())
		return
	}
	a.writeAutopilotView(w, r, ac)
}

// --- approvals --------------------------------------------------------------------------------------------------

// autopilotDecide approves or rejects one proposal for one member, from the website or the
// Discord panel. The approval is bound to the member (their level is checked here, now), to the
// exact proposal shown (fingerprint), to the settings it was made under (version) and to its
// expiry, and it is consumed once. An approved effect is then run through the same gate, claim
// and last look as every other effect.
func (a *App) autopilotDecide(ctx context.Context, t repository.AutopilotTarget, level permissions.Level, actor string, proposalID int64, approve bool,
	fingerprint, reason string, now time.Time) (repository.AutopilotProposal, autopilot.Decision, error) {
	inst := t.State.InstallationID
	refuse := func(code, why string) (repository.AutopilotProposal, autopilot.Decision, error) {
		return repository.AutopilotProposal{}, autopilot.Decision{Code: code, Reason: why}, nil
	}
	if !permissions.Allows(level, permissions.CapFeatureSettingsManage) {
		return refuse("FORBIDDEN", "Approving needs the Administrator level in CHAMPIONS.")
	}
	p, err := a.Autopilot.Proposal(ctx, inst, proposalID)
	if errors.Is(err, repository.ErrAutopilotNotFound) {
		return refuse("NOT_FOUND", "That proposal does not exist for this server.")
	}
	if err != nil {
		return p, autopilot.Decision{}, err
	}
	action := autopilot.Action(p.Action)
	if (action == autopilot.ActionRecurringEvent || action == autopilot.ActionRaidReminder) && !permissions.Allows(level, permissions.CapEventsManage) {
		return refuse("FORBIDDEN", "Approving an event or a public reminder needs the events permission.")
	}
	if approve {
		// The switches are checked before the approval is consumed, so a refused attempt
		// leaves the proposal as it was.
		stop, _ := a.autopilotStop(ctx)
		mode, ok := autopilot.ParseMode(t.State.Mode)
		switch {
		case stop == autopilot.Yes:
			return refuse(autopilot.DenyGlobalStop, "CHAMPIONS stopped Autopilot for every server.")
		case stop == autopilot.Unknown:
			return refuse(autopilot.DenyStopUnknown, "The emergency stop could not be read, so nothing runs.")
		case !a.autopilotFlag(inst):
			return refuse(autopilot.DenyFlagOff, "Autopilot is not available for this server.")
		case !ok || (mode != autopilot.ModeAssisted && mode != autopilot.ModeAutopilot):
			return refuse(autopilot.DenyModeOff, "Autopilot is not in a mode that can act.")
		case t.State.Paused:
			return refuse(autopilot.DenyPaused, "Autopilot is paused.")
		}
	}
	p, d, err := a.Autopilot.Decide(ctx, inst, proposalID, approve, fingerprint, actor, reason, now)
	if err != nil || !d.Allow {
		return p, d, err
	}
	c := autopilotContext{t: t, now: now}
	if !approve {
		a.autopilotNote(ctx, c, repository.ActivityDecision, action, p.BusinessKey, "REJECTED", "Rejected: "+p.Title, actor, "")
		a.autopilotAudit(ctx, c, actor, action, p.BusinessKey, "rejected", reason)
		return p, d, nil
	}
	a.autopilotNote(ctx, c, repository.ActivityDecision, action, p.BusinessKey, "APPROVED", "Approved: "+p.Title, actor, "")
	a.autopilotAudit(ctx, c, actor, action, p.BusinessKey, "approved", p.Fingerprint)
	// Run it now if it is due; otherwise the tick runs it at its time.
	if fresh, err := a.Autopilot.Target(ctx, t.OrganizationID, inst); err == nil {
		a.autopilotEvaluate(ctx, fresh, now)
	}
	return p, d, nil
}

type autopilotDecisionRequest struct {
	Fingerprint string `json:"fingerprint"`
	Reason      string `json:"reason"`
}

func (a *App) handleAutopilotDecision(w http.ResponseWriter, r *http.Request, approve bool) {
	ac, t, ok := a.autopilotActor(w, r, permissions.CapFeatureSettingsManage, true)
	if !ok {
		return
	}
	proposalID, ok := pathInt64(w, r, "proposalID")
	if !ok {
		return
	}
	req, ok := decodeJSONBody[autopilotDecisionRequest](w, r)
	if !ok {
		return
	}
	if len([]rune(req.Reason)) > 300 {
		writeSaaSError(w, codeInvalidRequest, "the reason is too long")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*adminTimeout)
	defer cancel()
	_, d, err := a.autopilotDecide(ctx, t, ac.level, ac.user.DiscordUserID, proposalID, approve, req.Fingerprint, req.Reason, a.autopilotNow())
	switch {
	case err != nil:
		slog.Warn("component=autopilot", "event", "decision_failed", "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not record the decision")
		return
	case !d.Allow && d.Code == "FORBIDDEN":
		writeSaaSError(w, codeForbidden, d.Reason)
		return
	case !d.Allow && d.Code == "NOT_FOUND":
		writeSaaSError(w, codeNotFound, d.Reason)
		return
	case !d.Allow:
		writeSaaSError(w, codeConflict, d.Reason)
		return
	}
	a.writeAutopilotView(w, r, ac)
}

func (a *App) handleAutopilotApprove(w http.ResponseWriter, r *http.Request) {
	a.handleAutopilotDecision(w, r, true)
}
func (a *App) handleAutopilotReject(w http.ResponseWriter, r *http.Request) {
	a.handleAutopilotDecision(w, r, false)
}

// --- simulation -------------------------------------------------------------------------------------------------

type autopilotSimRequest struct {
	// Policy is the draft to try; omitted = the saved settings.
	Policy *autopilot.Policy `json:"policy"`
	Mode   string            `json:"mode"`
	Days   int               `json:"days"`
	// Observations, when given, are simulated instead of the recorded history.
	Observations []autopilot.Observation `json:"observations"`
}

// handleAutopilotSimulate answers "what would these settings have done?". It reads recorded
// hourly peaks (or the inputs sent) and returns a list. It sends and stores nothing.
func (a *App) handleAutopilotSimulate(w http.ResponseWriter, r *http.Request) {
	_, t, ok := a.autopilotActor(w, r, permissions.CapFeatureSettingsView, false)
	if !ok {
		return
	}
	req, ok := decodeJSONBody[autopilotSimRequest](w, r)
	if !ok {
		return
	}
	policy := t.State.Policy
	if req.Policy != nil {
		policy = *req.Policy
	}
	policy, err := policy.Validate(autopilotTemplate)
	if err != nil {
		writeSaaSError(w, codeInvalidRequest, err.Error())
		return
	}
	for i := range policy.Events {
		if tpl, found := competitiveevents.TemplateByKey(policy.Events[i].TemplateKey); found && policy.Events[i].DurationMinutes <= 0 {
			policy.Events[i].DurationMinutes = tpl.DurationHours * 60
		}
	}
	mode, okMode := autopilot.ParseMode(req.Mode)
	if !okMode || mode == autopilot.ModeOff {
		mode = autopilot.ModeAutopilot
	}
	if len(req.Observations) > 2000 {
		writeSaaSError(w, codeInvalidRequest, "at most 2000 observations")
		return
	}
	loc, tzValid := autopilot.LoadLocation(t.Timezone)
	in := autopilot.SimInput{Policy: policy, Mode: mode, Location: loc, TimezoneValid: tzValid, GuildServers: t.GuildServers}
	hours := 0
	if len(req.Observations) > 0 {
		in.Observations, in.Synthetic = req.Observations, true
	} else {
		days := req.Days
		if days < 1 || days > 28 {
			days = 14
		}
		ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
		defer cancel()
		now := a.autopilotNow()
		recorded, err := a.Autopilot.HourlyPeaks(ctx, t.ServerID, now.Add(-time.Duration(days)*24*time.Hour), now)
		if err != nil {
			writeSaaSError(w, codeInternalError, "could not read the recorded history")
			return
		}
		hours = len(recorded)
		// One recorded hour is replayed as six ten-minute looks, so a start window inside the
		// hour is met. The reading is the same for all six.
		for _, h := range recorded {
			for step := 0; step < 6; step++ {
				in.Observations = append(in.Observations, autopilot.Observation{At: h.Hour.Add(time.Duration(step) * 10 * time.Minute), PlayersKnown: true, Players: h.Peak})
			}
		}
	}
	res := autopilot.Simulate(in)
	if !in.Synthetic {
		res.Observed = hours
		if hours < autopilot.SimMinObservations && tzValid {
			res.Sufficient = false
			res.Note = fmt.Sprintf("Only %d recorded hours exist; at least %d are needed before this says much. Hours with no recording are not treated as empty.", hours, autopilot.SimMinObservations)
		}
	}
	writeSaaSJSON(w, http.StatusOK, res)
}

// --- raid weekend checklist -------------------------------------------------------------------------------------

type autopilotChecklistResponse struct {
	WindowID string                `json:"windowId"`
	Items    []autopilot.CheckItem `json:"items"`
	// Advisory is always true: the checklist changes nothing.
	Advisory bool `json:"advisory"`
}

// autopilotGameSwitches reads the raid damage settings from Nitrado, on request only.
func (a *App) autopilotGameSwitches(ctx context.Context, t repository.AutopilotTarget) ([]autopilot.GameSwitch, error) {
	var items []nitrado.GameSetting
	var err error
	if a.autopilotHooks.gameSettings != nil {
		items, err = a.autopilotHooks.gameSettings(ctx, t)
	} else {
		if a.ServerPanels == nil {
			return nil, errors.New("the server could not be looked up")
		}
		rows, rerr := a.ServerPanels.Servers(ctx, t.DiscordGuildID)
		if rerr != nil {
			return nil, errors.New("the server could not be looked up")
		}
		serviceID := ""
		for _, row := range rows {
			if row.InstallationID == t.State.InstallationID {
				serviceID = row.ServiceID
			}
		}
		client, _, _ := a.nitradoClientForOrganization(ctx, t.OrganizationID)
		if client == nil || serviceID == "" {
			return nil, errors.New("Nitrado is not connected")
		}
		items, err = client.GameSettings(ctx, serviceID)
	}
	if err != nil {
		return nil, errors.New("Nitrado did not answer")
	}
	var out []autopilot.GameSwitch
	for _, id := range []string{"disable_base_damage", "disable_container_damage"} {
		sw := autopilot.GameSwitch{ID: id, Label: id}
		for _, spec := range nitrado.GameSettingCatalogue {
			if spec.ID == id {
				sw.Label = spec.Label
			}
		}
		if st, ok := findGameSetting(items, id); ok {
			sw.Supported, sw.Known, sw.Enabled = st.Supported, st.Supported, st.Enabled
		}
		out = append(out, sw)
	}
	return out, nil
}

func (a *App) handleAutopilotChecklist(w http.ResponseWriter, r *http.Request) {
	check := r.URL.Query().Get("check") == "1"
	capability := permissions.CapFeatureSettingsView
	if check {
		// Reading game settings from Nitrado is a server-status read.
		capability = permissions.CapServerStatusView
	}
	_, t, ok := a.autopilotActor(w, r, capability, check)
	if !ok {
		return
	}
	windowID := r.URL.Query().Get("window")
	var window *autopilot.RaidWindow
	for i := range t.State.Policy.RaidWindows {
		if t.State.Policy.RaidWindows[i].ID == windowID {
			window = &t.State.Policy.RaidWindows[i]
		}
	}
	if window == nil {
		writeSaaSError(w, codeNotFound, "no such raid window")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*adminTimeout)
	defer cancel()
	now := a.autopilotNow()
	c := a.autopilotLoad(ctx, t, now)
	in := autopilot.ChecklistInput{Now: now, Window: *window, TimezoneName: t.Timezone, TimezoneValid: c.tzValid, ReminderRoute: t.State.Policy.ReminderRoute,
		Maintenance: c.evidence.Maintenance, NextRestartAt: c.evidence.NextRestartAt, Pending: c.evidence.Pending}
	if c.tzValid {
		if occ := autopilot.NextWindows(*window, c.loc, now, 1); len(occ) > 0 {
			in.Occurrence = &occ[0]
		}
	}
	if in.ReminderRoute != "" {
		ch, err := a.autopilotReminderChannel(ctx, t, in.ReminderRoute)
		in.RouteChannelSet = err == nil && ch != ""
	}
	if check {
		in.SwitchesChecked = true
		switches, err := a.autopilotGameSwitches(ctx, t)
		if err != nil {
			in.SwitchesError = err.Error()
		}
		in.Switches = switches
	}
	writeSaaSJSON(w, http.StatusOK, autopilotChecklistResponse{WindowID: windowID, Items: autopilot.RaidChecklist(in), Advisory: true})
}

// --- platform owner: the emergency stop -------------------------------------------------------------------------

func (a *App) handleOwnerAutopilot(w http.ResponseWriter, r *http.Request, _ adminIdentity) {
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	out := map[string]any{"envStop": a.Config != nil && a.Config.AutopilotStop, "envEnabled": a.Config != nil && a.Config.AutopilotEnabled, "metrics": a.autopilotMetrics.dto()}
	state, reason := a.autopilotStop(ctx)
	out["stop"] = map[string]string{"state": triText(state), "reason": reason}
	active := 0
	if a.Autopilot != nil {
		if targets, err := a.Autopilot.ActiveTargets(ctx); err == nil {
			active = len(targets)
		}
	}
	out["activeInstallations"] = active
	a.writeAdminJSON(w, http.StatusOK, out)
}

// handleOwnerAutopilotStop sets or lifts the stored emergency stop. Lifting it does not replay
// anything: each installation's missed work stays missed.
func (a *App) handleOwnerAutopilotStop(w http.ResponseWriter, r *http.Request, admin adminIdentity) {
	req, ok := a.readOwnerRequest(w, r)
	if !ok {
		return
	}
	if req.Enabled == nil || a.Autopilot == nil {
		writeSaaSError(w, codeInvalidRequest, "send enabled: true to stop Autopilot everywhere, false to lift the stop")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	before, _ := a.Autopilot.GlobalStop(ctx)
	after, err := a.Autopilot.SetGlobalStop(ctx, *req.Enabled, req.Reason, admin.DiscordID, a.autopilotNow())
	if err != nil {
		ownerFailed(w, "set the Autopilot stop", err)
		return
	}
	a.ownerAudit(ctx, admin, "autopilot.global_stop", "platform", 0, nil, req.Reason, "OK", before, after)
	a.writeAdminJSON(w, http.StatusOK, after)
}
