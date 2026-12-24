package autopilot

import (
	"fmt"
	"time"
)

// Evidence is what CHAMPIONS already knows about one server at one moment. It is filled from
// the existing health watches and stored rows; Autopilot does not poll for it. A nil pointer or
// Unknown means "not known" and is shown as unknown — never as zero, healthy or offline.
type Evidence struct {
	Now time.Time
	// Observed is false when this process has no worker evidence for the server (it is not the
	// process that reads it, or it started too recently to trust what it sees).
	Observed bool
	// InstallationStatus is the stored status (READY, DEGRADED, …).
	InstallationStatus string
	ServerLinked       bool
	// ServicePaused: service is paused for billing, so the worker is stopped on purpose.
	ServicePaused bool

	WorkerRunning bool
	// SourceState is the existing ADM source classification: "", QUIET, SOURCE_LAGGING,
	// TRANSPORT_ERROR, WORKER_STALLED or HEALTHY.
	SourceState string
	// GameState is the existing log-growth rule: UNKNOWN, ONLINE, RESTARTING or DOWN.
	GameState     string
	GameSilentFor time.Duration
	// FeedState and FeedReason are the existing owner-facing status (RUNNING, QUIET, DEGRADED, DOWN).
	FeedState  string
	FeedReason string

	LastLogCheckAt   *time.Time
	LastLogLineAt    *time.Time
	LastKillAt       *time.Time
	LastKillPostedAt *time.Time

	PlayersKnown  bool
	PlayersOnline int
	PlayersAt     *time.Time // when the count was read
	PlayerSlots   *int

	NitradoReachable Tri
	DiscordConnected bool
	// DeliveryProblems names feeds whose Discord delivery is failing (route keys).
	DeliveryProblems []string
	// PanelProblems names persistent panels or counters that are failing.
	PanelProblems []string

	Maintenance   Tri
	NextRestartAt *time.Time
	Incidents     []Incident
	Pending       []PendingOperation
}

// Incident is an open platform incident for this installation.
type Incident struct {
	Kind     string    `json:"kind"`
	Label    string    `json:"label"`
	OpenedAt time.Time `json:"openedAt"`
}

// PendingOperation is work another component has in flight that Autopilot must not disturb.
type PendingOperation struct {
	Kind   string `json:"kind"`   // MAP_SWITCH, MAP_SWITCH_AWAITING_RESTART, SHOP_WRITE, SHOP_ORDERS
	Owner  string `json:"owner"`  // the component that owns it
	Detail string `json:"detail"` // plain words
}

// Freshness limits for evidence.
const (
	PlayerCountFresh = 5 * time.Minute
	LogCheckFresh    = 5 * time.Minute
)

// Conditions: one word for what is going on. They are deliberately distinct; advice differs.
const (
	CondUnknown         = "UNKNOWN"
	CondHealthy         = "HEALTHY"
	CondEmptyServer     = "EMPTY_SERVER"
	CondQuietFeed       = "QUIET_FEED"
	CondStaleData       = "STALE_DATA"
	CondProviderFailure = "PROVIDER_FAILURE"
	CondWorkerIssue     = "WORKER_ISSUE"
	CondRestarting      = "RESTARTING"
	CondOutage          = "CONFIRMED_OUTAGE"
	CondNotActive       = "NOT_ACTIVE"
	CondServicePaused   = "SERVICE_PAUSED"
)

// Fact is one line of the overview: a state, the words for it, and when it was last known.
type Fact struct {
	State  string     `json:"state"`
	Label  string     `json:"label"`
	Detail string     `json:"detail,omitempty"`
	AsOf   *time.Time `json:"asOf"`
	// Tone is success, warning, danger, info or neutral; the label always carries the meaning.
	Tone string `json:"tone"`
}

// Assessment is the answer to "is the game server up, and is the killfeed current?".
type Assessment struct {
	Condition string `json:"condition"`
	Headline  string `json:"headline"`
	Advice    string `json:"advice"`
	Game      Fact   `json:"game"`
	Feed      Fact   `json:"feed"`
	Players   Fact   `json:"players"`
	Delivery  Fact   `json:"delivery"`
	// PlayersFresh is true only when the count is known and recent enough to act on.
	PlayersFresh bool `json:"playersFresh"`
}

func ago(now time.Time, t *time.Time) string {
	if t == nil || t.IsZero() {
		return "never seen"
	}
	d := now.Sub(*t)
	switch {
	case d < 90*time.Second:
		return "under 2 minutes ago"
	case d < time.Hour:
		return fmt.Sprintf("%d minutes ago", int(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d hours ago", int(d/time.Hour))
	}
	return fmt.Sprintf("%d days ago", int(d/(24*time.Hour)))
}

func operational(status string) bool { return status == "READY" || status == "DEGRADED" }

// Assess reads the evidence. The order matters: what CHAMPIONS cannot see is reported before
// anything is said about the game.
func Assess(e Evidence) Assessment {
	a := Assessment{
		Game:     Fact{State: "UNKNOWN", Label: "Game state unknown", Tone: "neutral"},
		Feed:     Fact{State: "UNKNOWN", Label: "Feed state unknown", Tone: "neutral", AsOf: e.LastLogCheckAt},
		Players:  Fact{State: "UNKNOWN", Label: "Player count unknown", Tone: "neutral", AsOf: e.PlayersAt},
		Delivery: Fact{State: "UNKNOWN", Label: "Killfeed delivery unknown", Tone: "neutral", AsOf: e.LastKillPostedAt},
	}

	// Players: only ever a number that was actually read.
	if e.PlayersKnown && e.PlayersAt != nil {
		fresh := e.Now.Sub(*e.PlayersAt) <= PlayerCountFresh
		a.PlayersFresh = fresh
		label := fmt.Sprintf("%d players", e.PlayersOnline)
		if e.PlayerSlots != nil && *e.PlayerSlots > 0 {
			label = fmt.Sprintf("%d/%d players", e.PlayersOnline, *e.PlayerSlots)
		}
		if fresh {
			a.Players = Fact{State: "KNOWN", Label: label, Tone: "info", AsOf: e.PlayersAt}
		} else {
			a.Players = Fact{State: "STALE", Label: label + " (old reading)", Detail: "Read " + ago(e.Now, e.PlayersAt) + ".", Tone: "warning", AsOf: e.PlayersAt}
		}
	}

	// Delivery.
	switch {
	case !e.DiscordConnected && e.Observed:
		a.Delivery = Fact{State: "DISCORD_DOWN", Label: "Discord connection down", Tone: "danger", AsOf: e.LastKillPostedAt}
	case len(e.DeliveryProblems) > 0:
		a.Delivery = Fact{State: "FAILING", Label: fmt.Sprintf("%d feed channels failing", len(e.DeliveryProblems)), Tone: "warning", AsOf: e.LastKillPostedAt}
	case e.Observed && e.LastKillPostedAt != nil:
		a.Delivery = Fact{State: "OK", Label: "Killfeed delivering", Detail: "Last kill posted " + ago(e.Now, e.LastKillPostedAt) + ".", Tone: "success", AsOf: e.LastKillPostedAt}
	case e.Observed:
		a.Delivery = Fact{State: "NO_KILLS_YET", Label: "No kill posted since the bot started", Tone: "neutral"}
	}

	set := func(cond, headline, advice string) Assessment {
		a.Condition, a.Headline, a.Advice = cond, headline, advice
		return a
	}

	if !e.ServerLinked || !operational(e.InstallationStatus) {
		a.Game.Label, a.Feed.Label = "No active server", "No feed"
		return set(CondNotActive, "This installation is not active.", "Finish setup or reconnect the server in Server → Connection.")
	}
	if e.ServicePaused {
		// The worker is stopped on purpose. That is neither a CHAMPIONS fault nor an outage.
		a.Feed = Fact{State: "PAUSED", Label: "Paused for billing", Tone: "warning", AsOf: e.LastLogCheckAt}
		return set(CondServicePaused, "Service for this server is paused for billing, so CHAMPIONS is not reading its log.",
			"Nothing is wrong with your game server as far as CHAMPIONS can tell. The feed and Autopilot resume by themselves once billing is settled in Billing.")
	}
	if !e.Observed {
		return set(CondUnknown, "CHAMPIONS has no current reading for this server.",
			"Nothing is assumed. The reading returns by itself a few minutes after the bot starts.")
	}
	if !e.WorkerRunning || e.SourceState == "WORKER_STALLED" {
		a.Feed = Fact{State: "WORKER", Label: "CHAMPIONS reader not running", Tone: "danger", AsOf: e.LastLogCheckAt}
		return set(CondWorkerIssue, "The problem is on the CHAMPIONS side: its log reader for this server is not running.",
			"Nothing is wrong with your game server as far as CHAMPIONS can tell. CHAMPIONS support is alerted by the existing incident watch; do not restart the game for this.")
	}
	if e.SourceState == "TRANSPORT_ERROR" || e.NitradoReachable == No {
		a.Feed = Fact{State: "PROVIDER", Label: "Nitrado not answering", Tone: "danger", AsOf: e.LastLogCheckAt}
		return set(CondProviderFailure, "Nitrado is not answering, so the feed cannot be read.",
			"The game may still be running. Check the Nitrado connection in Server → Connection; do not restart the game for this.")
	}

	// From here the reader works, so the log-growth rule can speak about the game.
	switch e.GameState {
	case "DOWN":
		a.Game = Fact{State: "DOWN", Label: "Game server down", Detail: fmt.Sprintf("No log file has grown for %d minutes.", int(e.GameSilentFor/time.Minute)), Tone: "danger", AsOf: e.LastLogLineAt}
		a.Feed = Fact{State: "DOWN", Label: "Feed stopped with the server", Tone: "danger", AsOf: e.LastLogCheckAt}
		return set(CondOutage, "The game server looks down: none of its log files is growing.",
			"Check the server in Nitrado. A restart is a staff action in Server → Power; Autopilot does not restart the game.")
	case "RESTARTING":
		a.Game = Fact{State: "RESTARTING", Label: "Game restarting", Detail: "The logs stopped at the scheduled restart.", Tone: "info", AsOf: e.LastLogLineAt}
		a.Feed = Fact{State: "WAITING", Label: "Feed waiting for the restart", Tone: "info", AsOf: e.LastLogCheckAt}
		return set(CondRestarting, "The server is restarting on schedule.", "No action needed unless it stays down for more than 15 minutes.")
	case "ONLINE":
		a.Game = Fact{State: "ONLINE", Label: "Game online", Tone: "success", AsOf: e.LastLogLineAt}
	}

	checkFresh := e.LastLogCheckAt != nil && e.Now.Sub(*e.LastLogCheckAt) <= LogCheckFresh
	if e.SourceState == "SOURCE_LAGGING" || e.FeedState == "DEGRADED" || e.FeedState == "DOWN" || !checkFresh {
		detail := e.FeedReason
		if detail == "" {
			detail = "Last log check " + ago(e.Now, e.LastLogCheckAt) + "."
		}
		a.Feed = Fact{State: "STALE", Label: "Feed behind", Detail: detail, Tone: "warning", AsOf: e.LastLogCheckAt}
		return set(CondStaleData, "The feed is behind: players may be on, but no new log lines are arriving.",
			"Kills during this time can appear late. The existing feed watch is already tracking it.")
	}
	if e.PlayersKnown && a.PlayersFresh && e.PlayersOnline == 0 {
		a.Feed = Fact{State: "CURRENT", Label: "Feed current", Detail: "Nobody is online.", Tone: "success", AsOf: e.LastLogCheckAt}
		return set(CondEmptyServer, "The server is up and empty.", "Nothing to do.")
	}
	if e.SourceState == "QUIET" || e.FeedState == "QUIET" {
		a.Feed = Fact{State: "QUIET", Label: "Feed current, quiet", Detail: "Last new log line " + ago(e.Now, e.LastLogLineAt) + ".", Tone: "success", AsOf: e.LastLogCheckAt}
		return set(CondQuietFeed, "The feed is working; nothing new has happened in game for a while.", "Nothing to do.")
	}
	a.Feed = Fact{State: "CURRENT", Label: "Feed current", Tone: "success", AsOf: e.LastLogCheckAt}
	return set(CondHealthy, "The server is up and the killfeed is current.", "Nothing to do.")
}

// RestartAdvice is the read-only assessment shown when a restart looks failed or overdue.
type RestartAdvice struct {
	Applies      bool     `json:"applies"`
	Summary      string   `json:"summary"`
	ExpectedDown string   `json:"expectedDowntime"`
	Blockers     []string `json:"blockers"`
	NextStep     string   `json:"nextStep"`
	// ManualFlow is where staff act; Autopilot has no restart of its own.
	ManualFlow string `json:"manualFlow"`
	// Recovered is true only when fresh evidence shows the server back.
	Recovered bool `json:"recovered"`
}

// AssessRestart explains a failed or slow restart from the same evidence.
func AssessRestart(e Evidence, a Assessment) RestartAdvice {
	out := RestartAdvice{ManualFlow: "server-restart", ExpectedDown: "A restart normally takes up to 15 minutes before new logs appear.", Blockers: []string{}}
	if a.Condition != CondOutage && a.Condition != CondRestarting {
		// Recovery is only ever reported from fresh positive evidence.
		out.Recovered = a.Condition == CondHealthy || a.Condition == CondEmptyServer || a.Condition == CondQuietFeed
		return out
	}
	out.Applies = true
	for _, p := range e.Pending {
		out.Blockers = append(out.Blockers, p.Detail+" ("+p.Owner+")")
	}
	switch e.Maintenance {
	case Yes:
		out.Blockers = append(out.Blockers, "Maintenance mode is on, so players expect downtime.")
	case Unknown:
		out.Blockers = append(out.Blockers, "Maintenance mode could not be read.")
	}
	if a.Condition == CondRestarting {
		out.Summary = "The logs stopped at the scheduled restart and have not resumed yet."
		out.NextStep = "Wait. If no log grows 15 minutes after the restart, CHAMPIONS reports the server as down."
		return out
	}
	out.Summary = fmt.Sprintf("No log file has grown for %d minutes, which is longer than a restart takes.", int(e.GameSilentFor/time.Minute))
	if len(out.Blockers) > 0 {
		out.NextStep = "Another operation is in progress. Let it finish or resolve it before anyone restarts the server."
	} else {
		out.NextStep = "A staff member with restart permission can start the server from Server → Power. Autopilot will report recovery only once logs grow again."
	}
	return out
}
