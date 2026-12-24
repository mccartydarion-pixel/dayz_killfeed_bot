// Package autopilot holds the rules of CHAMPIONS Autopilot (docs/AUTOPILOT.md): small,
// deterministic decisions with typed inputs. Nothing here reads a clock, a database, Discord or
// Nitrado; the app package gathers the evidence, asks these functions what to do, and owns every
// side effect. Anything missing, stale or unknown is a reason NOT to act.
package autopilot

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Mode is what the owner allowed Autopilot to do for one installation.
type Mode string

const (
	// ModeOff is the default for every installation: no jobs, no messages, no changes.
	ModeOff Mode = "OFF"
	// ModeObserve reads existing evidence and explains it. No side effects of any kind.
	ModeObserve Mode = "OBSERVE"
	// ModeAssisted proposes specific actions and runs one only after a permitted person approves it.
	ModeAssisted Mode = "ASSISTED"
	// ModeAutopilot additionally runs the low-risk actions the owner marked as unattended.
	ModeAutopilot Mode = "AUTOPILOT"
)

// ParseMode accepts only the four known modes. Anything else is not a mode and must deny.
func ParseMode(s string) (Mode, bool) {
	switch Mode(strings.ToUpper(strings.TrimSpace(s))) {
	case ModeOff:
		return ModeOff, true
	case ModeObserve:
		return ModeObserve, true
	case ModeAssisted:
		return ModeAssisted, true
	case ModeAutopilot:
		return ModeAutopilot, true
	}
	return ModeOff, false
}

// StatePaused is the state shown while an installation is paused; the stored mode is kept so
// resuming returns to it.
const StatePaused = "PAUSED"

// EffectiveState is the single word shown to the owner.
func EffectiveState(mode Mode, paused bool) string {
	if mode == ModeOff {
		return string(ModeOff)
	}
	if paused {
		return StatePaused
	}
	return string(mode)
}

// Action names one kind of effect. Each has exactly one owner (see Catalog).
type Action string

const (
	ActionDailyBriefing  Action = "DAILY_BRIEFING"
	ActionControlPanel   Action = "CONTROL_PANEL"
	ActionPanelRepair    Action = "PANEL_REPAIR"
	ActionRecurringEvent Action = "RECURRING_EVENT"
	ActionRaidReminder   Action = "RAID_REMINDER"
	// Advisory-only: Autopilot explains and links to the existing staff flow, never executes.
	ActionRaidSettings    Action = "RAID_WINDOW_SETTINGS"
	ActionRestartRecovery Action = "RESTART_RECOVERY"
)

// Risk classes. Only RiskLow may ever run unattended.
type Risk string

const (
	RiskLow      Risk = "LOW"
	RiskAdvisory Risk = "ADVISORY" // never executed by Autopilot in any mode
)

// Visibility of what an action sends.
type Visibility string

const (
	VisibilityPrivate Visibility = "PRIVATE"
	VisibilityPublic  Visibility = "PUBLIC"
	VisibilityNone    Visibility = "NONE"
)

// ActionInfo describes one action for the gate and for the website.
type ActionInfo struct {
	Action     Action     `json:"action"`
	Label      string     `json:"label"`
	Risk       Risk       `json:"risk"`
	Visibility Visibility `json:"visibility"`
	// Owner is the single component that performs the effect.
	Owner string `json:"owner"`
	// ManualFlow is where staff do it by hand; set for advisory actions.
	ManualFlow string `json:"manualFlow,omitempty"`
}

// Catalog lists every action Autopilot knows. An action missing here is denied.
var Catalog = []ActionInfo{
	{Action: ActionDailyBriefing, Label: "Private daily briefing", Risk: RiskLow, Visibility: VisibilityPrivate, Owner: "autopilot"},
	{Action: ActionControlPanel, Label: "Private control panel", Risk: RiskLow, Visibility: VisibilityPrivate, Owner: "autopilot"},
	{Action: ActionPanelRepair, Label: "Restore the missing control panel", Risk: RiskLow, Visibility: VisibilityPrivate, Owner: "autopilot"},
	{Action: ActionRecurringEvent, Label: "Recurring event", Risk: RiskLow, Visibility: VisibilityPublic, Owner: "events (creation routed once; the event scheduler owns scoring, cards and finalization)"},
	{Action: ActionRaidReminder, Label: "Raid window reminder", Risk: RiskLow, Visibility: VisibilityPublic, Owner: "autopilot"},
	{Action: ActionRaidSettings, Label: "Raid damage settings", Risk: RiskAdvisory, Visibility: VisibilityNone, Owner: "staff (Server panel → Game settings)", ManualFlow: "game-settings"},
	{Action: ActionRestartRecovery, Label: "Restart recovery", Risk: RiskAdvisory, Visibility: VisibilityNone, Owner: "staff (Server panel → Restart)", ManualFlow: "server-restart"},
}

// Info returns the catalog entry of an action.
func Info(a Action) (ActionInfo, bool) {
	for _, i := range Catalog {
		if i.Action == a {
			return i, true
		}
	}
	return ActionInfo{}, false
}

// --- policy -------------------------------------------------------------------------------------------

// PolicySchema is the version of the Policy document. A stored document with another schema is
// not executed (see Policy.Validate).
const PolicySchema = 1

// Presets are editable starting points. None of them enables anything by itself.
const (
	PresetCompetitive = "COMPETITIVE_FACTIONS"
	PresetSurvival    = "SURVIVAL"
	PresetCustom      = "CUSTOM"
)

// QuietHours is a local-time span in which public reminders are not sent. Start == End means off.
type QuietHours struct {
	Enabled bool   `json:"enabled"`
	Start   string `json:"start"` // "HH:MM" local
	End     string `json:"end"`   // "HH:MM" local
}

// BriefingPolicy is the private daily briefing.
type BriefingPolicy struct {
	Enabled bool `json:"enabled"`
	// LocalTime is when the briefing for the previous local day becomes due, "HH:MM".
	LocalTime string `json:"localTime"`
	// Unattended lets Autopilot mode send it without an approval.
	Unattended bool `json:"unattended"`
}

// PanelPolicy is the private Discord control panel.
type PanelPolicy struct {
	Enabled bool `json:"enabled"`
	// Repair lets Autopilot restore the panel when its message is confirmed deleted.
	Repair bool `json:"repair"`
	// Unattended lets Autopilot mode post and repair without an approval.
	Unattended bool `json:"unattended"`
}

// EventRule is one recurring event.
type EventRule struct {
	ID              string `json:"id"`
	Enabled         bool   `json:"enabled"`
	TemplateKey     string `json:"templateKey"`
	Days            []int  `json:"days"`            // 0 = Sunday … 6 = Saturday, server local
	StartLocal      string `json:"startLocal"`      // "HH:MM"
	WindowMinutes   int    `json:"windowMinutes"`   // how long after StartLocal it may still start
	DurationMinutes int    `json:"durationMinutes"` // 0 = the template's own length
	MinPlayers      int    `json:"minPlayers"`      // fresh player count needed
	CooldownHours   int    `json:"cooldownHours"`   // gap after this rule's previous event
	MaxRuns         int    `json:"maxRuns"`         // 0 = no limit
	Announce        bool   `json:"announce"`        // let the existing event publisher announce it
	Unattended      bool   `json:"unattended"`
}

// RaidWindow is an owner-approved raid window. Autopilot reminds and checks; it never changes
// the game's raid settings.
type RaidWindow struct {
	ID         string `json:"id"`
	Enabled    bool   `json:"enabled"`
	Label      string `json:"label"`
	Days       []int  `json:"days"`       // weekday the window starts on
	StartLocal string `json:"startLocal"` // "HH:MM"
	EndLocal   string `json:"endLocal"`   // "HH:MM"; earlier than start = ends next day
	// ReminderMinutes are how long before the start a public reminder goes out. Empty = none.
	ReminderMinutes    []int `json:"reminderMinutes"`
	ReminderUnattended bool  `json:"reminderUnattended"`
}

// SuggestionPolicy are opt-in, advice-only suggestions.
type SuggestionPolicy struct {
	LowPopulation   bool `json:"lowPopulation"`
	PeakHourEvents  bool `json:"peakHourEvents"`
	DominantFaction bool `json:"dominantFaction"`
	Economy         bool `json:"economy"`
}

// Policy is everything the owner configured for one installation. It is stored as its own
// versioned record, never inside the automations document.
type Policy struct {
	Schema int    `json:"schema"`
	Preset string `json:"preset"`
	// PrivateChannelID is the existing private Discord channel for the briefing and the panel.
	PrivateChannelID string `json:"privateChannelId"`
	// ReminderRoute is the channel route public reminders use ("" = no public reminders).
	ReminderRoute string           `json:"reminderRoute"`
	QuietHours    QuietHours       `json:"quietHours"`
	Briefing      BriefingPolicy   `json:"briefing"`
	Panel         PanelPolicy      `json:"panel"`
	Events        []EventRule      `json:"events"`
	RaidWindows   []RaidWindow     `json:"raidWindows"`
	DailyRoutine  bool             `json:"dailyRoutine"`
	Suggestions   SuggestionPolicy `json:"suggestions"`
}

// ReminderRoutes are the public routes a reminder may use.
var ReminderRoutes = []string{"EVENTS", "ANNOUNCEMENTS"}

// UnattendedEventTemplates are the templates Autopilot mode may start by itself: solo templates
// with no extra input, always created with explicit zero prizes.
var UnattendedEventTemplates = []string{"KILL_FRENZY", "POWER_HOUR", "HEADSHOT_HOUR", "HEADSHOT_HUNT", "LONG_RANGE_HUNT", "STREAK_SPRINT"}

// UnattendedTemplate reports whether a template may run without an approval.
func UnattendedTemplate(key string) bool {
	for _, k := range UnattendedEventTemplates {
		if k == key {
			return true
		}
	}
	return false
}

var (
	clockRe = regexp.MustCompile(`^([01]\d|2[0-3]):([0-5]\d)$`)
	idRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	snowRe  = regexp.MustCompile(`^\d{5,25}$`)
)

// ParseClock reads "HH:MM" into minutes after local midnight.
func ParseClock(s string) (int, bool) {
	m := clockRe.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	h := int(m[1][0]-'0')*10 + int(m[1][1]-'0')
	mm := int(m[2][0]-'0')*10 + int(m[2][1]-'0')
	return h*60 + mm, true
}

func validDays(days []int) bool {
	if len(days) == 0 || len(days) > 7 {
		return false
	}
	seen := map[int]bool{}
	for _, d := range days {
		if d < 0 || d > 6 || seen[d] {
			return false
		}
		seen[d] = true
	}
	return true
}

// Limits on a policy document.
const (
	MaxEventRules  = 8
	MaxRaidWindows = 8
)

// TemplateInfo is what validation needs to know about an event template.
type TemplateInfo struct {
	Key           string
	DurationHours int
	NeedsWeapons  bool
}

// Validate checks a policy and returns it normalised. knownTemplate looks an event template up.
// A problem is returned as a plain sentence the owner can act on.
func (p Policy) Validate(knownTemplate func(key string) (TemplateInfo, bool)) (Policy, error) {
	if p.Schema == 0 {
		p.Schema = PolicySchema
	}
	if p.Schema != PolicySchema {
		return p, fmt.Errorf("this policy was saved by a different version (schema %d)", p.Schema)
	}
	switch p.Preset {
	case PresetCompetitive, PresetSurvival, PresetCustom:
	case "":
		p.Preset = PresetCustom
	default:
		return p, fmt.Errorf("unknown preset %q", p.Preset)
	}
	p.PrivateChannelID = strings.TrimSpace(p.PrivateChannelID)
	if p.PrivateChannelID != "" && !snowRe.MatchString(p.PrivateChannelID) {
		return p, fmt.Errorf("the private channel is not a Discord channel")
	}
	if p.ReminderRoute != "" {
		ok := false
		for _, r := range ReminderRoutes {
			ok = ok || r == p.ReminderRoute
		}
		if !ok {
			return p, fmt.Errorf("reminders can only use the Events or Announcements channel")
		}
	}
	if p.QuietHours.Enabled {
		if _, ok := ParseClock(p.QuietHours.Start); !ok {
			return p, fmt.Errorf("quiet hours need a start time like 22:00")
		}
		if _, ok := ParseClock(p.QuietHours.End); !ok {
			return p, fmt.Errorf("quiet hours need an end time like 08:00")
		}
	}
	if p.Briefing.LocalTime == "" {
		p.Briefing.LocalTime = "09:00"
	}
	if _, ok := ParseClock(p.Briefing.LocalTime); !ok {
		return p, fmt.Errorf("the briefing time must look like 09:00")
	}
	if (p.Briefing.Enabled || p.Panel.Enabled) && p.PrivateChannelID == "" {
		return p, fmt.Errorf("pick a private channel for the briefing and the control panel")
	}
	if len(p.Events) > MaxEventRules {
		return p, fmt.Errorf("at most %d recurring events", MaxEventRules)
	}
	ids := map[string]bool{}
	for i := range p.Events {
		e := &p.Events[i]
		if !idRe.MatchString(e.ID) || ids["e:"+e.ID] {
			return p, fmt.Errorf("recurring event %d needs its own short id", i+1)
		}
		ids["e:"+e.ID] = true
		tpl, ok := TemplateInfo{}, false
		if knownTemplate != nil {
			tpl, ok = knownTemplate(e.TemplateKey)
		}
		if !ok {
			return p, fmt.Errorf("recurring event %q uses an unknown template", e.ID)
		}
		if tpl.NeedsWeapons {
			return p, fmt.Errorf("the %s template needs a weapon list, so it cannot recur", e.TemplateKey)
		}
		if !validDays(e.Days) {
			return p, fmt.Errorf("recurring event %q needs at least one day", e.ID)
		}
		sort.Ints(e.Days)
		if _, ok := ParseClock(e.StartLocal); !ok {
			return p, fmt.Errorf("recurring event %q needs a start time like 19:00", e.ID)
		}
		if e.WindowMinutes == 0 {
			e.WindowMinutes = 30
		}
		if e.WindowMinutes < 5 || e.WindowMinutes > 240 {
			return p, fmt.Errorf("recurring event %q: the start window is 5 to 240 minutes", e.ID)
		}
		if e.DurationMinutes == 0 {
			e.DurationMinutes = tpl.DurationHours * 60
		}
		if e.DurationMinutes < 15 || e.DurationMinutes > 48*60 {
			return p, fmt.Errorf("recurring event %q: the length is 15 minutes to 48 hours", e.ID)
		}
		if e.MinPlayers < 0 || e.MinPlayers > 200 {
			return p, fmt.Errorf("recurring event %q: minimum players is 0 to 200", e.ID)
		}
		if e.CooldownHours < 0 || e.CooldownHours > 24*14 {
			return p, fmt.Errorf("recurring event %q: the cooldown is 0 hours to 14 days", e.ID)
		}
		if e.MaxRuns < 0 || e.MaxRuns > 1000 {
			return p, fmt.Errorf("recurring event %q: maximum runs is 0 to 1000", e.ID)
		}
		if e.Unattended && !UnattendedTemplate(e.TemplateKey) {
			return p, fmt.Errorf("the %s template always needs an approval; only %s can run unattended", e.TemplateKey, strings.Join(UnattendedEventTemplates, ", "))
		}
	}
	if len(p.RaidWindows) > MaxRaidWindows {
		return p, fmt.Errorf("at most %d raid windows", MaxRaidWindows)
	}
	for i := range p.RaidWindows {
		w := &p.RaidWindows[i]
		if !idRe.MatchString(w.ID) || ids["w:"+w.ID] {
			return p, fmt.Errorf("raid window %d needs its own short id", i+1)
		}
		ids["w:"+w.ID] = true
		w.Label = strings.TrimSpace(w.Label)
		if len([]rune(w.Label)) > 60 {
			return p, fmt.Errorf("raid window %q: the name is at most 60 characters", w.ID)
		}
		if !validDays(w.Days) {
			return p, fmt.Errorf("raid window %q needs at least one day", w.ID)
		}
		sort.Ints(w.Days)
		start, ok1 := ParseClock(w.StartLocal)
		end, ok2 := ParseClock(w.EndLocal)
		if !ok1 || !ok2 || start == end {
			return p, fmt.Errorf("raid window %q needs a start and a different end time", w.ID)
		}
		if len(w.ReminderMinutes) > 3 {
			return p, fmt.Errorf("raid window %q: at most three reminders", w.ID)
		}
		seen := map[int]bool{}
		for _, m := range w.ReminderMinutes {
			if m < 5 || m > 24*60 || seen[m] {
				return p, fmt.Errorf("raid window %q: a reminder is 5 minutes to 24 hours before, each once", w.ID)
			}
			seen[m] = true
		}
		sort.Sort(sort.Reverse(sort.IntSlice(w.ReminderMinutes)))
		if len(w.ReminderMinutes) > 0 && w.Enabled && p.ReminderRoute == "" {
			return p, fmt.Errorf("pick the channel raid reminders go to")
		}
	}
	if p.Events == nil {
		p.Events = []EventRule{}
	}
	if p.RaidWindows == nil {
		p.RaidWindows = []RaidWindow{}
	}
	return p, nil
}

// Preset returns an editable starting point. Every switch that sends or creates something is
// off: applying a preset by itself enables nothing.
func Preset(name string) (Policy, bool) {
	base := Policy{Schema: PolicySchema, Preset: name, Briefing: BriefingPolicy{LocalTime: "09:00"},
		QuietHours: QuietHours{Start: "23:00", End: "08:00"}, Events: []EventRule{}, RaidWindows: []RaidWindow{}}
	switch name {
	case PresetCompetitive:
		base.Events = []EventRule{{ID: "evening-frenzy", TemplateKey: "KILL_FRENZY", Days: []int{5, 6}, StartLocal: "19:00",
			WindowMinutes: 60, DurationMinutes: 120, MinPlayers: 8, CooldownHours: 20, Announce: true}}
		base.RaidWindows = []RaidWindow{{ID: "weekend-raids", Label: "Weekend raids", Days: []int{5, 6}, StartLocal: "18:00", EndLocal: "23:00",
			ReminderMinutes: []int{60, 15}}}
		base.Suggestions = SuggestionPolicy{}
	case PresetSurvival:
		base.Events = []EventRule{{ID: "sunday-hunt", TemplateKey: "LONG_RANGE_HUNT", Days: []int{0}, StartLocal: "17:00",
			WindowMinutes: 60, DurationMinutes: 180, MinPlayers: 4, CooldownHours: 48, Announce: true}}
	case PresetCustom:
	default:
		return Policy{}, false
	}
	return base, true
}

// ActionEnabled reports whether the owner switched an action on in the policy, and whether it
// may run unattended. ref names the rule or window for actions that have several.
func (p Policy) ActionEnabled(a Action, ref string) (enabled, unattended bool) {
	switch a {
	case ActionDailyBriefing:
		return p.Briefing.Enabled, p.Briefing.Unattended
	case ActionControlPanel:
		return p.Panel.Enabled, p.Panel.Unattended
	case ActionPanelRepair:
		return p.Panel.Enabled && p.Panel.Repair, p.Panel.Unattended
	case ActionRecurringEvent:
		for _, e := range p.Events {
			if e.ID == ref {
				return e.Enabled, e.Unattended && UnattendedTemplate(e.TemplateKey)
			}
		}
	case ActionRaidReminder:
		for _, w := range p.RaidWindows {
			if w.ID == ref {
				return w.Enabled && len(w.ReminderMinutes) > 0 && p.ReminderRoute != "", w.ReminderUnattended
			}
		}
	}
	return false, false
}

// LoadLocation resolves the installation's configured timezone. ok is false when the name is
// empty or not a real zone; the caller then shows the problem and schedules nothing.
func LoadLocation(name string) (*time.Location, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return time.UTC, false
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return time.UTC, false
	}
	return loc, true
}
