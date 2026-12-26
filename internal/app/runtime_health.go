package app

import (
	"fmt"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
)

// Health states. A successful deployment is not evidence of any of these:
// HEALTHY requires a bound server, a running worker reading a selected ADM,
// known presence and no delivery fault.
const (
	HealthHealthy     = "HEALTHY"
	HealthDegraded    = "DEGRADED"
	HealthUnavailable = "UNAVAILABLE"
	HealthUnknown     = "UNKNOWN"
)

// oldestPendingDegradedAfter is how long an event may wait in the
// persistence queue before the installation counts as degraded.
const oldestPendingDegradedAfter = 60 * time.Second

// RuntimeHealth is the per-installation diagnostics block of
// GET /api/runtime/status (docs/runtime-status-api.md).
type RuntimeHealth struct {
	State   string   `json:"state"`
	Reasons []string `json:"reasons"`

	InstallationBinding string `json:"installationBinding"` // BOUND | INACTIVE | NOT_FOUND | OTHER_GUILD

	SelectedADM           *string `json:"selectedAdm"`
	PipelineStatus        *string `json:"pipelineStatus"`
	LastSourceReadAt      *string `json:"lastSourceReadAt"`
	LastSourceGrowthAt    *string `json:"lastSourceGrowthAt"`
	LastPersistedEventAt  *string `json:"lastPersistedEventAt"`
	LastDiscordDeliveryAt *string `json:"lastDiscordDeliveryAt"`

	PlayersOnline      *int    `json:"playersOnline"` // the counter's authoritative reading; null while unknown
	PlayersSource      string  `json:"playersSource"` // NITRADO_QUERY | NITRADO_SERVER_STOPPED | ADM_PLAYER_LIST | ADM_BOOT_RESET | UNKNOWN
	PresenceState      string  `json:"presenceState"` // ADM evidence: UNKNOWN | SNAPSHOT_CONFIRMED | BOOT_RESET
	PresenceEvidenceAt *string `json:"presenceEvidenceAt"`
	// PresenceDisagreementSince is set while Nitrado and the proven ADM
	// tracker disagree (Nitrado is shown).
	PresenceDisagreementSince *string `json:"presenceDisagreementSince"`

	PendingEvents           *int     `json:"pendingEvents"`
	OldestPendingAgeSeconds *float64 `json:"oldestPendingAgeSeconds"`
	DroppedEvents           *int64   `json:"droppedEvents"`
	FailedDeliveries        int64    `json:"failedDeliveries"`

	// VerifiedRoles counts VERIFIED links by Verified-role delivery state
	// (PENDING / ASSIGNED / FAILED / MEMBER_GONE; "" = verified before
	// role tracking existed). A verified link is not an assigned role.
	VerifiedRoles map[string]int `json:"verifiedRoles,omitempty"`

	OnlineCounter discord.CounterHealth `json:"onlineCounter"`
	// Deliveries are this server's own delivery records, one per feed. Results of other servers
	// in the process are never listed and never change this server's state.
	Deliveries []discord.RouteDelivery `json:"deliveries"`
	// GuildDeliveries are the records of sends that belong to no one server (role assignment,
	// verification messages). Listed for reference; they do not change this server's state -
	// a failing Verified role is reported through verifiedRoles above.
	GuildDeliveries []discord.RouteDelivery `json:"guildDeliveries,omitempty"`
	// Episodes are the recorded stretches, since this process started, of one of this server's
	// own background checks (adm_source, persistence_queue, and adm_stall for the public counter
	// server) being DEGRADED or UNHEALTHY: reason, when it was first seen and when it was seen
	// healthy again (null while it lasts). Newest first. They explain a past change of the bot's
	// status; state and reasons above remain the current evaluation. Absent on older builds and
	// while there are none.
	Episodes []HealthEpisode `json:"episodes,omitempty"`
	// FeedDelay says on which side a delay between the game and Discord is right now: the game
	// host's log as this bot reads it (provider), or events the bot has read and not yet stored
	// or delivered (bot). Absent on older builds and while no worker of this process has
	// completed a poll for the server: unknown, never "no delay".
	FeedDelay *RuntimeFeedDelay `json:"feedDelay,omitempty"`
}

// RuntimeFeedDelay is the feedDelay block of the health answer. Every time in it is this
// process's own clock at the moment it observed something; none is a game timestamp, so the
// server's clock offset plays no part. It adds no rule to state and reasons above.
type RuntimeFeedDelay struct {
	// Where is PROVIDER, BOT, BOTH, NONE or UNKNOWN.
	Where string `json:"where"`

	// ProviderState is the game log as last polled: CURRENT (it changed recently), QUIET (polls
	// work, nothing new was written), LAGGING (players are online or a newer boot is listed and
	// the log is not advancing), UNREACHABLE (consecutive failed list or read calls) or UNKNOWN
	// (this bot is not polling, so nothing is known about the provider).
	ProviderState  string `json:"providerState"`
	ProviderReason string `json:"providerReason,omitempty"`
	// ProviderLastChangeAt is when this bot last saw the log advance, ProviderLastCheckedAt when
	// it last completed a poll. Null while not yet observed.
	ProviderLastChangeAt  *string `json:"providerLastChangeAt"`
	ProviderLastCheckedAt *string `json:"providerLastCheckedAt"`
	// ProviderFailingSince and ProviderFailures describe the oldest source fault that is still
	// lasting (one incident, however many polls it spans). Absent when there is none.
	ProviderFailingSince *string `json:"providerFailingSince,omitempty"`
	ProviderFailures     int     `json:"providerFailures,omitempty"`

	// BotState is the bot's own side: CLEAR, BACKLOG (events have waited over a minute to be
	// stored, were dropped, or a feed's delivery is failing), STALLED (no poll completed
	// recently) or UNKNOWN (no queue evidence).
	BotState  string `json:"botState"`
	BotReason string `json:"botReason,omitempty"`
	// BotPendingEvents and BotOldestPendingAgeSeconds repeat pendingEvents and
	// oldestPendingAgeSeconds above; null when there is no queue evidence.
	BotPendingEvents           *int     `json:"botPendingEvents"`
	BotOldestPendingAgeSeconds *float64 `json:"botOldestPendingAgeSeconds"`
}

// evaluateFeedDelay is pure: it reads the same inputs as evaluateRuntimeHealth.
func evaluateFeedDelay(in healthInputs) *RuntimeFeedDelay {
	if !in.WorkerFound || in.Source == nil || in.Source.LastCycleAt.IsZero() {
		return nil
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	src := *in.Source
	state, reason := killfeed.ClassifyADMSourceHealth(src, now)
	d := &RuntimeFeedDelay{ProviderState: "UNKNOWN", BotState: "UNKNOWN",
		ProviderLastChangeAt: nullableTime(src.LastChangeAt), ProviderLastCheckedAt: nullableTime(src.LastCycleAt)}
	providerLate := false
	switch state {
	case killfeed.ADMHealthy:
		d.ProviderState = "CURRENT"
	case killfeed.ADMQuiet:
		d.ProviderState = "QUIET"
	case killfeed.ADMSourceLagging:
		d.ProviderState, d.ProviderReason, providerLate = "LAGGING", reason, true
	case killfeed.ADMTransportError:
		d.ProviderState, d.ProviderReason, providerLate = "UNREACHABLE", reason, true
	}
	if len(src.Incidents) > 0 {
		d.ProviderFailingSince = nullableTime(src.Incidents[0].Since)
		d.ProviderFailures = src.Incidents[0].Occurrences
	}

	botLate := false
	if in.Pending != nil {
		depth, age := in.Pending.Depth, in.Pending.OldestAgeSec
		d.BotPendingEvents, d.BotOldestPendingAgeSeconds = &depth, &age
		d.BotState = "CLEAR"
		switch {
		case in.Pending.OldestAge > oldestPendingDegradedAfter:
			d.BotState, d.BotReason, botLate = "BACKLOG", "events waiting to be stored for over a minute", true
		case in.Pending.Dropped > 0:
			d.BotState, d.BotReason, botLate = "BACKLOG", "events were dropped from the queue", true
		}
	}
	if !botLate {
		for _, r := range in.Deliveries {
			if st := r.State(); st == discord.DeliveryConfigFault || st == "FAILING" {
				d.BotState, d.BotReason, botLate = "BACKLOG", r.Route+" delivery is not getting through", true
				break
			}
		}
	}
	if state == killfeed.ADMWorkerStalled {
		d.BotState, d.BotReason, botLate = "STALLED", reason, true
	}

	switch {
	case providerLate && botLate:
		d.Where = "BOTH"
	case providerLate:
		d.Where = "PROVIDER"
	case botLate:
		d.Where = "BOT"
	case d.ProviderState == "UNKNOWN" || d.BotState == "UNKNOWN":
		d.Where = "UNKNOWN"
	default:
		d.Where = "NONE"
	}
	return d
}

// healthInputs is everything evaluateRuntimeHealth reads, gathered by the
// caller from in-memory state so the evaluation itself is pure and testable.
type healthInputs struct {
	Binding     string
	WorkerFound bool
	Pipeline    killfeed.RuntimeDiagnosticSnapshot
	Presence    killfeed.PresenceSnapshot
	Pending     *killfeed.PendingEvents
	// Source is the engine's latest source-health snapshot (nil without a worker). It feeds
	// feedDelay only; state and reasons do not read it.
	Source       *killfeed.ADMSourceHealth
	Counter      discord.CounterHealth
	CounterOwned bool // this server drives the online counter
	// CounterStatus is the online counter loop's latest evaluation for this
	// server (nil when this server is not the counter's public server or it
	// has not evaluated yet).
	CounterStatus *onlineCounterStatus
	Now           time.Time
	RoleSync      map[string]int
	// Deliveries are this server's own records (discord.Deliveries.SnapshotServer).
	Deliveries []discord.RouteDelivery
	// GuildDeliveries are records without a server binding: reported, never evaluated.
	GuildDeliveries []discord.RouteDelivery
}

func evaluateRuntimeHealth(in healthInputs) RuntimeHealth {
	h := RuntimeHealth{InstallationBinding: in.Binding, Reasons: []string{}, Deliveries: in.Deliveries, GuildDeliveries: in.GuildDeliveries, OnlineCounter: in.Counter}
	if h.Deliveries == nil {
		h.Deliveries = []discord.RouteDelivery{}
	}
	var unavailable, degraded []string

	switch in.Binding {
	case "BOUND":
	case "INACTIVE":
		unavailable = append(unavailable, "installation server is not active (disconnected)")
	default:
		unavailable = append(unavailable, "installation server binding "+in.Binding)
	}

	h.PresenceState = killfeed.PresenceUnknown
	if in.WorkerFound {
		p := in.Pipeline
		h.SelectedADM = nullableString(p.SelectedADM)
		h.LastSourceReadAt = nullableTime(p.LastDownloadSuccess)
		h.LastSourceGrowthAt = nullableTime(p.LastSourceGrowthAt)
		if p.LastPersistenceResult == "SUCCESS" {
			h.LastPersistedEventAt = nullableTime(p.LastPersistenceAt)
		}
		classification := p.Classification()
		h.PipelineStatus = nullableString(classification)
		switch {
		case !p.WorkerRunning:
			unavailable = append(unavailable, "log worker is not running")
		case p.CheckpointReadFailures > 0:
			// Not "no source": the worker is holding back until it knows where it stopped.
			unavailable = append(unavailable, fmt.Sprintf("saved log position could not be read (%d attempts in a row since %s); the log is not processed until it can be read",
				p.CheckpointReadFailures, p.CheckpointReadFailingSince.UTC().Format(time.RFC3339)))
		case p.SelectedADM == "":
			unavailable = append(unavailable, "no ADM source selected")
		case classification == "UNKNOWN":
			// no metadata check yet: evidence pending, not a fault
		case classification == "HEALTHY":
		case classification == killfeed.ProbeSourceQuiet:
			// Quiet with known-empty presence is normal; quiet with players
			// believed online is suspicious.
			if !in.Presence.Presence.Known || in.Presence.OnlineCount > 0 {
				degraded = append(degraded, "ADM source quiet (no new bytes) while presence is unknown or non-zero")
			}
		default:
			degraded = append(degraded, "ADM pipeline: "+classification)
		}

		ev := in.Presence.Presence
		h.PresenceState = ev.State
		h.PresenceEvidenceAt = nullableTime(ev.EvidenceAt)
		h.PlayersSource = counterSourceUnknown
		switch {
		case in.CounterStatus != nil && in.CounterStatus.Reading.Known:
			// One authority: the same reading the voice counter shows.
			count := in.CounterStatus.Reading.Count
			h.PlayersOnline, h.PlayersSource = &count, in.CounterStatus.Source
		case in.CounterStatus == nil && ev.Known:
			// Not the counter's server: ADM evidence is the only source.
			count := in.Presence.OnlineCount
			h.PlayersOnline, h.PlayersSource = &count, "ADM_"+ev.State
		default:
			degraded = append(degraded, "current player count unknown (no fresh Nitrado query and no complete ADM evidence)")
		}
		if in.CounterStatus != nil && in.CounterStatus.Disagreement != nil {
			d := in.CounterStatus.Disagreement
			h.PresenceDisagreementSince = nullableTime(d.Since)
			now := in.Now
			if now.IsZero() {
				now = time.Now()
			}
			if now.Sub(d.Since) > onlineCounterADMTrust {
				degraded = append(degraded, fmt.Sprintf("Nitrado (%d) and ADM player list (%d) have disagreed since %s", d.NitradoCount, d.ADMCount, d.Since.UTC().Format(time.RFC3339)))
			}
		}

		if in.Pending != nil {
			depth, dropped, age := in.Pending.Depth, in.Pending.Dropped, in.Pending.OldestAgeSec
			h.PendingEvents, h.DroppedEvents, h.OldestPendingAgeSeconds = &depth, &dropped, &age
			if in.Pending.OldestAge > oldestPendingDegradedAfter {
				degraded = append(degraded, "events waiting in the persistence queue for over a minute")
			}
			if dropped > 0 {
				degraded = append(degraded, "persistence queue dropped events")
			}
		}
	}

	if in.CounterOwned {
		switch in.Counter.State {
		case "CONFIG_FAULT":
			degraded = append(degraded, "online counter channel fault: "+in.Counter.FaultClass+" (run /setup repair)")
		case "RETRYING", "RATE_LIMITED":
			degraded = append(degraded, "online counter delivery "+in.Counter.State)
		case "UNBOUND":
			degraded = append(degraded, "online counter channel is not configured")
		}
	}

	h.VerifiedRoles = in.RoleSync
	if n := in.RoleSync["FAILED"]; n > 0 {
		degraded = append(degraded, fmt.Sprintf("%d verified link(s) whose Verified role could not be assigned yet (retrying)", n))
	}

	// The voice counter is one server's: its rename is a delivery of the server that drives it
	// and of no other server of the guild.
	var lastDelivery time.Time
	if in.CounterOwned && in.Counter.LastSuccessAt.After(lastDelivery) {
		lastDelivery = in.Counter.LastSuccessAt
	}
	for _, d := range in.Deliveries {
		h.FailedDeliveries += d.Failed
		if d.LastSuccessAt.After(lastDelivery) {
			lastDelivery = d.LastSuccessAt
		}
		switch d.State() {
		case discord.DeliveryConfigFault:
			degraded = append(degraded, d.Route+" delivery configuration fault")
		case "FAILING":
			degraded = append(degraded, d.Route+" delivery failing")
		}
	}
	h.LastDiscordDeliveryAt = nullableTime(lastDelivery)

	switch {
	case len(unavailable) > 0:
		h.State = HealthUnavailable
		h.Reasons = append(unavailable, degraded...)
	case !in.WorkerFound:
		h.State = HealthUnknown
		h.Reasons = append(h.Reasons, "no live worker evidence for this server yet")
	case len(degraded) > 0:
		h.State = HealthDegraded
		h.Reasons = degraded
	case in.Pipeline.Classification() == "UNKNOWN":
		h.State = HealthUnknown
		h.Reasons = append(h.Reasons, "worker has not completed a source check yet")
	default:
		h.State = HealthHealthy
	}
	h.FeedDelay = evaluateFeedDelay(in)
	return h
}
