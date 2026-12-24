package autopilot

import (
	"fmt"
	"sort"
	"time"
)

// --- recurring events -----------------------------------------------------------------------------------

// Skip codes for a recurring event occurrence.
const (
	SkipNotDue          = "NOT_DUE"
	SkipWindowMissed    = "WINDOW_MISSED"
	SkipBeforeEnabled   = "BEFORE_ENABLED"
	SkipTimezone        = "TIMEZONE_INVALID"
	SkipMaintenance     = "MAINTENANCE"
	SkipMaintenanceUnkn = "MAINTENANCE_UNKNOWN"
	SkipPlayersUnknown  = "PLAYERS_UNKNOWN"
	SkipPlayersStale    = "PLAYERS_STALE"
	SkipPlayersLow      = "PLAYERS_LOW"
	SkipEventConflict   = "EVENT_CONFLICT"
	SkipEventsUnknown   = "EVENTS_UNKNOWN"
	SkipCooldown        = "COOLDOWN"
	SkipMaxRuns         = "MAX_RUNS"
	SkipScopeAmbiguous  = "SCOPE_AMBIGUOUS"
	SkipNotHealthy      = "SERVER_NOT_HEALTHY"
	SkipTemplate        = "TEMPLATE_UNSUPPORTED"
)

// ExistingEvent is an event the event service already holds for the guild.
type ExistingEvent struct {
	ID       int64     `json:"id"`
	Name     string    `json:"name"`
	Status   string    `json:"status"` // ACTIVE or SCHEDULED
	StartsAt time.Time `json:"startsAt"`
	EndsAt   time.Time `json:"endsAt"`
}

// EventInput is what one evaluation of a recurring event rule needs.
type EventInput struct {
	Now      time.Time
	Rule     EventRule
	Location *time.Location
	// TimezoneValid is false when the installation's timezone is missing or not a real zone.
	TimezoneValid bool
	// EnabledAt is when Autopilot was last switched on or resumed. Occurrences that started
	// before it are never created: nothing is replayed.
	EnabledAt time.Time

	Assessment  Assessment
	Players     int
	Maintenance Tri
	// Events are the guild's active and scheduled events; EventsKnown is false when the read failed.
	Events      []ExistingEvent
	EventsKnown bool
	// GuildServers is how many DayZ servers share this Discord server. Events are guild-wide.
	GuildServers int
	// LastRunAt is when this rule last created an event (zero = never); Runs is how many it created.
	LastRunAt time.Time
	Runs      int
}

// EventPlan is the exact event Autopilot would create. Prizes are always explicit zeros.
type EventPlan struct {
	RuleID      string    `json:"ruleId"`
	TemplateKey string    `json:"templateKey"`
	StartsAt    time.Time `json:"startsAt"`
	EndsAt      time.Time `json:"endsAt"`
	Announce    bool      `json:"announce"`
	Prizes      [3]int    `json:"prizes"`
	// GuildWide is always true: the event service scores every server in the Discord server.
	GuildWide    bool `json:"guildWide"`
	GuildServers int  `json:"guildServers"`
}

// EventDecision is the outcome of one evaluation.
type EventDecision struct {
	// Due is true when an occurrence's start window contains now.
	Due        bool       `json:"due"`
	Occurrence Occurrence `json:"occurrence"`
	Key        string     `json:"key"`
	// Create is true when every condition holds.
	Create bool   `json:"create"`
	Skip   string `json:"skip,omitempty"`
	Reason string `json:"reason,omitempty"`
	// UnattendedOK is false when the occurrence may only ever be created with an approval
	// (several servers share the guild, or the template is not on the unattended list).
	UnattendedOK bool      `json:"unattendedOk"`
	Plan         EventPlan `json:"plan"`
}

func skip(d EventDecision, code, reason string) EventDecision {
	d.Create, d.Skip, d.Reason = false, code, reason
	return d
}

// DecideEvent evaluates one recurring event rule at one moment.
func DecideEvent(in EventInput) EventDecision {
	var d EventDecision
	if !in.TimezoneValid || in.Location == nil {
		return skip(d, SkipTimezone, "The server's timezone is not set to a real zone, so no local time can be trusted.")
	}
	occ, ok := CurrentOccurrence(in.Rule.Days, in.Rule.StartLocal, time.Duration(in.Rule.WindowMinutes)*time.Minute, in.Location, in.Now)
	if !ok {
		return skip(d, SkipNotDue, "No occurrence is due now.")
	}
	d.Due, d.Occurrence, d.Key = true, occ, EventKey(in.Rule.ID, occ.Date)
	length := time.Duration(in.Rule.DurationMinutes) * time.Minute
	d.Plan = EventPlan{RuleID: in.Rule.ID, TemplateKey: in.Rule.TemplateKey, StartsAt: in.Now, EndsAt: in.Now.Add(length),
		Announce: in.Rule.Announce, Prizes: [3]int{0, 0, 0}, GuildWide: true, GuildServers: in.GuildServers}
	d.UnattendedOK = in.GuildServers == 1 && UnattendedTemplate(in.Rule.TemplateKey)

	if occ.At.Before(in.EnabledAt) {
		return skip(d, SkipBeforeEnabled, "This occurrence started before Autopilot was switched on or resumed; nothing is replayed.")
	}
	if in.GuildServers < 1 {
		return skip(d, SkipScopeAmbiguous, "The servers sharing this Discord server could not be counted.")
	}
	if in.Rule.MaxRuns > 0 && in.Runs >= in.Rule.MaxRuns {
		return skip(d, SkipMaxRuns, fmt.Sprintf("This rule already ran its maximum of %d times.", in.Rule.MaxRuns))
	}
	if !in.LastRunAt.IsZero() && in.Now.Sub(in.LastRunAt) < time.Duration(in.Rule.CooldownHours)*time.Hour {
		return skip(d, SkipCooldown, fmt.Sprintf("The %d-hour cooldown since this rule's last event has not passed.", in.Rule.CooldownHours))
	}
	switch in.Maintenance {
	case Unknown:
		return skip(d, SkipMaintenanceUnkn, "Maintenance mode could not be read.")
	case Yes:
		return skip(d, SkipMaintenance, "The server is in maintenance mode.")
	}
	switch in.Assessment.Condition {
	case CondHealthy, CondQuietFeed, CondEmptyServer:
	default:
		return skip(d, SkipNotHealthy, "The server is not confirmed healthy right now: "+in.Assessment.Headline)
	}
	if in.Assessment.Players.State == "UNKNOWN" {
		return skip(d, SkipPlayersUnknown, "The player count is unknown.")
	}
	if !in.Assessment.PlayersFresh {
		return skip(d, SkipPlayersStale, "The player count is too old to act on.")
	}
	if in.Players < in.Rule.MinPlayers {
		return skip(d, SkipPlayersLow, fmt.Sprintf("%d players online; the rule needs %d.", in.Players, in.Rule.MinPlayers))
	}
	if !in.EventsKnown {
		return skip(d, SkipEventsUnknown, "The existing events could not be read.")
	}
	for _, ev := range in.Events {
		if ev.StartsAt.Before(d.Plan.EndsAt) && d.Plan.StartsAt.Before(ev.EndsAt) {
			return skip(d, SkipEventConflict, fmt.Sprintf("“%s” is already %s in that time.", ev.Name, lower(ev.Status)))
		}
	}
	d.Create = true
	if in.GuildServers > 1 {
		d.Reason = fmt.Sprintf("Events count kills from all %d servers in this Discord server, so this one always needs an approval.", in.GuildServers)
	}
	return d
}

func lower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

// VerifyEventPlan checks what the event service stored against the plan. Autopilot reports an
// event as created only when this passes.
func VerifyEventPlan(plan EventPlan, storedTemplate string, storedPrizes [3]int, storedStart, storedEnd time.Time) error {
	if storedPrizes != [3]int{0, 0, 0} {
		return fmt.Errorf("the stored event carries prizes %v, expected none", storedPrizes)
	}
	if storedTemplate != "" && storedTemplate != plan.TemplateKey {
		return fmt.Errorf("the stored event uses template %s, expected %s", storedTemplate, plan.TemplateKey)
	}
	if d := storedEnd.Sub(plan.EndsAt); d > time.Minute || d < -time.Minute {
		return fmt.Errorf("the stored event ends at %s, expected %s", storedEnd.UTC().Format(time.RFC3339), plan.EndsAt.UTC().Format(time.RFC3339))
	}
	_ = storedStart
	return nil
}

// --- raid windows -------------------------------------------------------------------------------------------

// WindowOccurrence is one occurrence of a raid window.
type WindowOccurrence struct {
	WindowID string    `json:"windowId"`
	Label    string    `json:"label"`
	Date     string    `json:"date"`
	StartsAt time.Time `json:"startsAt"`
	EndsAt   time.Time `json:"endsAt"`
}

// NextWindows lists the next n occurrences of a raid window that have not ended at now.
func NextWindows(w RaidWindow, loc *time.Location, now time.Time, n int) []WindowOccurrence {
	start, ok1 := ParseClock(w.StartLocal)
	end, ok2 := ParseClock(w.EndLocal)
	if !ok1 || !ok2 || loc == nil {
		return nil
	}
	var out []WindowOccurrence
	// Start a day back so a window that began yesterday and is still open is included.
	for _, occ := range NextOccurrences(w.Days, w.StartLocal, loc, now.Add(-36*time.Hour), n+3) {
		d, _ := time.ParseInLocation("2006-01-02", occ.Date, loc)
		endDay := d
		if end <= start {
			endDay = time.Date(d.Year(), d.Month(), d.Day()+1, 12, 0, 0, 0, loc)
		}
		endsAt := AtLocal(endDay.Year(), endDay.Month(), endDay.Day(), end, loc)
		if !endsAt.After(now) {
			continue
		}
		out = append(out, WindowOccurrence{WindowID: w.ID, Label: w.Label, Date: occ.Date, StartsAt: occ.At, EndsAt: endsAt})
		if len(out) == n {
			break
		}
	}
	return out
}

// ReminderGrace is how late a reminder may still go out. Past it the reminder is dropped: an
// outage or a maintenance window never ends in a burst of old notices.
const ReminderGrace = 10 * time.Minute

// Reminder skip codes.
const (
	RemindNotDue      = "NOT_DUE"
	RemindMissed      = "MISSED"
	RemindQuiet       = "QUIET_HOURS"
	RemindMaintenance = "MAINTENANCE"
	RemindMaintUnkn   = "MAINTENANCE_UNKNOWN"
	RemindBeforeOn    = "BEFORE_ENABLED"
	RemindTimezone    = "TIMEZONE_INVALID"
)

// ReminderDecision is one reminder of one window occurrence.
type ReminderDecision struct {
	Key           string           `json:"key"`
	Window        WindowOccurrence `json:"window"`
	MinutesBefore int              `json:"minutesBefore"`
	DueAt         time.Time        `json:"dueAt"`
	Send          bool             `json:"send"`
	Skip          string           `json:"skip,omitempty"`
	Reason        string           `json:"reason,omitempty"`
	// Final is true when the reminder can no longer be sent (missed); it is recorded once so
	// it is not evaluated again.
	Final bool `json:"final"`
}

// DecideReminders evaluates every reminder of the window's coming occurrences that have not
// started. More than one is looked at because a reminder can be due while the occurrence before
// it is still open, or has not even started (a 24-hour notice for a daily window). Only reminders whose
// time has come are returned as due; at most one is sent per occurrence per evaluation (the
// latest one due), so catching up never sends two.
func DecideReminders(w RaidWindow, q QuietHours, loc *time.Location, tzValid bool, maintenance Tri, enabledAt, now time.Time) []ReminderDecision {
	if !tzValid || loc == nil {
		return []ReminderDecision{{Skip: RemindTimezone, Reason: "The server's timezone is not set to a real zone."}}
	}
	var out []ReminderDecision
	for _, occ := range NextWindows(w, loc, now, 3) {
		if !occ.StartsAt.After(now) {
			continue // already started: reminders are for before the start
		}
		mins := append([]int(nil), w.ReminderMinutes...)
		sort.Sort(sort.Reverse(sort.IntSlice(mins)))
		sent := false
		for i := len(mins) - 1; i >= 0; i-- { // nearest to the start first
			m := mins[i]
			due := occ.StartsAt.Add(-time.Duration(m) * time.Minute)
			d := ReminderDecision{Key: ReminderKey(w.ID, occ.Date, m), Window: occ, MinutesBefore: m, DueAt: due}
			switch {
			case now.Before(due):
				d.Skip, d.Reason = RemindNotDue, "Not due yet."
			case due.Before(enabledAt):
				d.Skip, d.Reason, d.Final = RemindBeforeOn, "It was due before Autopilot was switched on or resumed.", true
			case sent || now.Sub(due) > ReminderGrace:
				d.Skip, d.Reason, d.Final = RemindMissed, "Its time passed; old reminders are not sent late.", true
			case maintenance == Unknown:
				d.Skip, d.Reason = RemindMaintUnkn, "Maintenance mode could not be read."
			case maintenance == Yes:
				d.Skip, d.Reason = RemindMaintenance, "The server is in maintenance mode."
			case InQuietHours(q, loc, now):
				d.Skip, d.Reason = RemindQuiet, "Quiet hours."
			default:
				d.Send, sent = true, true
			}
			out = append(out, d)
		}
	}
	return out
}

// ReminderText is the one approved public reminder. It states the schedule only; it never says
// raiding is on, because only staff can confirm what the game is doing.
func ReminderText(serverName string, occ WindowOccurrence) (title, body string) {
	label := occ.Label
	if label == "" {
		label = "Raid window"
	}
	title = label + " starts soon"
	body = fmt.Sprintf("%s on %s is scheduled to start <t:%d:R> (<t:%d:t>) and end <t:%d:t>.\nStaff will confirm in this channel when raiding is live.",
		label, serverName, occ.StartsAt.Unix(), occ.StartsAt.Unix(), occ.EndsAt.Unix())
	return title, body
}

// --- raid weekend checklist ---------------------------------------------------------------------------------

// Check states.
const (
	CheckOK      = "OK"
	CheckWarn    = "ATTENTION"
	CheckBlocked = "BLOCKED"
	CheckManual  = "MANUAL"
	CheckUnknown = "UNKNOWN"
)

// CheckItem is one line of a checklist.
type CheckItem struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	State  string `json:"state"`
	Detail string `json:"detail"`
	// Link names the existing staff flow for this item, when there is one.
	Link string `json:"link,omitempty"`
}

// GameSwitch is one raid-relevant game setting as the provider reports it.
type GameSwitch struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Supported bool   `json:"supported"`
	// Known is false when the value could not be read.
	Known   bool `json:"known"`
	Enabled bool `json:"enabled"`
}

// ChecklistInput is what the raid weekend checklist is built from.
type ChecklistInput struct {
	Now           time.Time
	Window        RaidWindow
	Occurrence    *WindowOccurrence
	TimezoneName  string
	TimezoneValid bool
	ReminderRoute string
	// RouteChannelSet is whether the reminder route points at a channel for this server.
	RouteChannelSet bool
	Maintenance     Tri
	NextRestartAt   *time.Time
	Pending         []PendingOperation
	// Switches are the base and container damage settings; SwitchesChecked is false when the
	// provider was not asked (it is only asked on request, never on a schedule).
	Switches        []GameSwitch
	SwitchesChecked bool
	SwitchesError   string
}

// RaidChecklist models the preparation of one raid window. It never changes a setting.
func RaidChecklist(in ChecklistInput) []CheckItem {
	var out []CheckItem
	add := func(key, label, state, detail, link string) {
		out = append(out, CheckItem{Key: key, Label: label, State: state, Detail: detail, Link: link})
	}
	if in.TimezoneValid {
		add("timezone", "Server timezone", CheckOK, "Times are in "+in.TimezoneName+".", "")
	} else {
		add("timezone", "Server timezone", CheckBlocked, "The server's timezone is not set to a real zone, so the window has no trustworthy start time.", "server-settings")
	}
	if in.Occurrence == nil {
		add("window", "Next window", CheckUnknown, "No upcoming occurrence could be worked out.", "")
		return out
	}
	occ := *in.Occurrence
	add("window", "Next window", CheckOK, fmt.Sprintf("Starts <t:%d:F>, ends <t:%d:F>.", occ.StartsAt.Unix(), occ.EndsAt.Unix()), "")

	switch {
	case len(in.Window.ReminderMinutes) == 0:
		add("notices", "Advance notices", CheckWarn, "No reminder is set for this window.", "")
	case in.ReminderRoute == "" || !in.RouteChannelSet:
		add("notices", "Advance notices", CheckBlocked, "Reminders are set but the channel they go to is not routed for this server.", "channels")
	default:
		add("notices", "Advance notices", CheckOK, fmt.Sprintf("%d reminders before the start, in the %s channel.", len(in.Window.ReminderMinutes), lower(in.ReminderRoute)), "")
	}

	switch in.Maintenance {
	case Yes:
		add("maintenance", "Maintenance mode", CheckBlocked, "Maintenance mode is on. Reminders are held while it is.", "maintenance")
	case Unknown:
		add("maintenance", "Maintenance mode", CheckUnknown, "Maintenance mode could not be read.", "maintenance")
	default:
		add("maintenance", "Maintenance mode", CheckOK, "Off.", "")
	}

	switch {
	case in.NextRestartAt == nil:
		add("restart", "Restart timing", CheckUnknown, "The next restart time is not known. Damage settings only take effect at a restart, so plan one before the window.", "server-restart")
	case in.NextRestartAt.After(occ.StartsAt) && in.NextRestartAt.Before(occ.EndsAt):
		add("restart", "Restart timing", CheckWarn, fmt.Sprintf("A restart is expected inside the window, about <t:%d:t>.", in.NextRestartAt.Unix()), "server-restart")
	case in.NextRestartAt.After(occ.StartsAt):
		add("restart", "Restart timing", CheckWarn, "No restart is expected before the window starts, so a setting changed now would not be live in time.", "server-restart")
	default:
		add("restart", "Restart timing", CheckOK, fmt.Sprintf("Next restart about <t:%d:t>, before the window. Settings changed before it take effect then.", in.NextRestartAt.Unix()), "")
	}

	for _, p := range in.Pending {
		add("pending:"+p.Kind, "Operation in progress", CheckBlocked, p.Detail+" Owned by "+p.Owner+".", "")
	}

	switch {
	case !in.SwitchesChecked:
		add("switches", "Base and container damage", CheckUnknown, "Not read. Use “Check game settings” to read the current values from Nitrado.", "game-settings")
	case in.SwitchesError != "":
		add("switches", "Base and container damage", CheckUnknown, "Nitrado could not be read: "+in.SwitchesError, "game-settings")
	default:
		for _, s := range in.Switches {
			switch {
			case !s.Supported:
				add("switch:"+s.ID, s.Label, CheckBlocked, "This server does not offer the setting, so it cannot be changed from CHAMPIONS.", "")
			case !s.Known:
				add("switch:"+s.ID, s.Label, CheckUnknown, "The current value could not be read.", "game-settings")
			case s.Enabled:
				add("switch:"+s.ID, s.Label, CheckWarn, "Currently ON (damage disabled). For raiding it must be OFF, changed by staff in Game settings, then a restart. Note the current value so it can be restored after the window.", "game-settings")
			default:
				add("switch:"+s.ID, s.Label, CheckOK, "Currently OFF (damage enabled) as saved at Nitrado. The running game uses the value from its last restart.", "game-settings")
			}
		}
	}
	add("verify", "Confirm in game", CheckManual, "CHAMPIONS can read what is saved at Nitrado, not what the running game enforces. A staff member must confirm in game that raiding works before announcing it.", "")
	add("restore", "Restore after the window", CheckManual, "After the window ends, staff set the damage settings back to the values noted above and restart. Autopilot does not change them.", "game-settings")
	return out
}
