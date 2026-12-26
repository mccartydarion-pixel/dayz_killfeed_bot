package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/autopilot"
	"github.com/yourname/dayz-killfeed/internal/discord"
	competitiveevents "github.com/yourname/dayz-killfeed/internal/events"
	"github.com/yourname/dayz-killfeed/internal/featureflags"
	"github.com/yourname/dayz-killfeed/internal/nitrado"
	"github.com/yourname/dayz-killfeed/internal/ownerops"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/routing"
)

// CHAMPIONS Autopilot (docs/AUTOPILOT.md): a coordinator around the existing features. It reads
// the evidence CHAMPIONS already keeps, explains it, proposes specific actions and - only where
// the owner said so - runs a small set of low-risk ones. The rules are in internal/autopilot;
// this package gathers their inputs and owns the side effects.
//
// Ownership: every effect has one owner. Autopilot owns its private briefing, its control panel
// and its raid reminders. A recurring event is created once through the event repository and
// from then on belongs to the event scheduler. Everything else that already runs (rewards,
// event cards, season jobs, shop deliveries, map rotation, recovery) is only reported.

// autopilotMessenger is the part of a Discord session Autopilot uses. *discordgo.Session
// satisfies it; tests use a fake.
type autopilotMessenger interface {
	ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, options ...discordgo.RequestOption) (*discordgo.Message, error)
	ChannelMessageEditComplex(m *discordgo.MessageEdit, options ...discordgo.RequestOption) (*discordgo.Message, error)
	ChannelMessages(channelID string, limit int, beforeID, afterID, aroundID string, options ...discordgo.RequestOption) ([]*discordgo.Message, error)
}

// autopilotHooks are the seams tests replace. A nil hook uses the real implementation.
type autopilotHooks struct {
	now       func() time.Time
	messenger func() autopilotMessenger
	// private reports whether a channel is private right now (Yes), visible to members (No),
	// or could not be checked (Unknown).
	private func(ctx context.Context, discordGuildID, channelID string) (autopilot.Tri, string)
	// evidence replaces the health reading.
	evidence func(ctx context.Context, t repository.AutopilotTarget, now time.Time) autopilot.Evidence
	// reminderChannel resolves the public reminder route of one server.
	reminderChannel func(ctx context.Context, t repository.AutopilotTarget, route string) (string, error)
	// gameSettings replaces the on-request Nitrado read of the raid damage settings.
	gameSettings func(ctx context.Context, t repository.AutopilotTarget) ([]nitrado.GameSetting, error)
	// billingPaused replaces the billing pause lookup for one server.
	billingPaused func(ctx context.Context, t repository.AutopilotTarget) (bool, error)
	// beforeDispatch runs between the claim and the send (tests pause or crash here).
	beforeDispatch func(action autopilot.Action, key string)
	// beforeEventCreate runs after the last read of the existing events and before the event is
	// written (tests interleave a second process here).
	beforeEventCreate func(key string)
	// approver replaces the check that the member who approved an effect may still approve it.
	approver func(ctx context.Context, t repository.AutopilotTarget, action autopilot.Action, discordUserID string) (autopilot.Tri, string)
}

// autopilotMetrics are counters for the overview. In memory: they describe this process.
type autopilotMetrics struct {
	evaluations       atomic.Int64
	failures          atomic.Int64
	duplicateRejected atomic.Int64
	staleObservations atomic.Int64
	dispatched        atomic.Int64
	lastDurationMS    atomic.Int64
	lastTickUnix      atomic.Int64
}

type autopilotMetricsDTO struct {
	Evaluations        int64   `json:"evaluations"`
	Failures           int64   `json:"failures"`
	RejectedDuplicates int64   `json:"rejectedDuplicates"`
	StaleObservations  int64   `json:"staleObservations"`
	Dispatched         int64   `json:"dispatched"`
	LastDurationMS     int64   `json:"lastDurationMs"`
	LastTickAt         *string `json:"lastTickAt"`
}

func (m *autopilotMetrics) dto() autopilotMetricsDTO {
	out := autopilotMetricsDTO{Evaluations: m.evaluations.Load(), Failures: m.failures.Load(), RejectedDuplicates: m.duplicateRejected.Load(),
		StaleObservations: m.staleObservations.Load(), Dispatched: m.dispatched.Load(), LastDurationMS: m.lastDurationMS.Load()}
	if u := m.lastTickUnix.Load(); u > 0 {
		s := time.Unix(u, 0).UTC().Format(time.RFC3339)
		out.LastTickAt = &s
	}
	return out
}

const (
	autopilotTickEvery = time.Minute
	// autopilotClaimLease: a claim older than this with no outcome means the sender died.
	autopilotClaimLease = 3 * time.Minute
	autopilotTimeout    = 20 * time.Second
	// autopilotEvaluationBudget is all the time one evaluation has, every request to Discord
	// included. It is deliberately well inside autopilotClaimLease: when a claim's lease has
	// run out, no request made under it can still be on its way.
	autopilotEvaluationBudget = 3 * autopilotTimeout
	// autopilotEventLockWait is how long a worker waits for another to finish starting an event.
	autopilotEventLockWait = 10 * time.Second
	// autopilotProposalTTL is how long a proposal waits for a decision.
	autopilotProposalTTL = 6 * time.Hour
	// autopilotMarker tags Autopilot's own messages so an uncertain send can be found again.
	autopilotMarker = "CHAMPIONS® Autopilot"
)

func (a *App) autopilotNow() time.Time {
	if a.autopilotHooks.now != nil {
		return a.autopilotHooks.now().UTC()
	}
	return time.Now().UTC()
}

func (a *App) autopilotMessenger() autopilotMessenger {
	if a.autopilotHooks.messenger != nil {
		return a.autopilotHooks.messenger()
	}
	if a.Discord == nil || a.Discord.Session() == nil {
		return nil
	}
	return a.Discord.Session()
}

// autopilotFlag is the feature flag for one installation: the platform owner's override when
// there is one, else CHAMPION_AUTOPILOT_ENABLED (default off). Owner access does not switch it on.
func (a *App) autopilotFlag(installationID int64) bool {
	def := a.Config != nil && a.Config.AutopilotEnabled
	if a.FeatureFlags == nil {
		return def
	}
	return a.FeatureFlags.Enabled(installationID, featureflags.Autopilot, def)
}

// autopilotFlagNow is autopilotFlag read from the store now. The flag snapshot is kept in memory
// for up to 30 seconds and only the bot process that served the platform owner's change reloads
// its own at once, so what is asked immediately before an external effect reloads it first.
// ok=false means the flags could not be read: the caller does not act on the old answer.
func (a *App) autopilotFlagNow(ctx context.Context, installationID int64) (on, ok bool) {
	if a.FeatureFlags != nil {
		if err := a.FeatureFlags.Refresh(ctx); err != nil {
			return false, false
		}
	}
	return a.autopilotFlag(installationID), true
}

// autopilotStop reads the global emergency stop. The environment switch and the stored switch
// are OR-ed; a stored switch that cannot be read is Unknown, and Unknown stops everything.
func (a *App) autopilotStop(ctx context.Context) (autopilot.Tri, string) {
	if a.Config != nil && a.Config.AutopilotStop {
		return autopilot.Yes, "Stopped by the CHAMPION_AUTOPILOT_STOP environment switch."
	}
	if a.Autopilot == nil {
		return autopilot.Unknown, ""
	}
	s, err := a.Autopilot.GlobalStop(ctx)
	if err != nil {
		return autopilot.Unknown, ""
	}
	return autopilot.TriOf(s.Stopped), s.Reason
}

// autopilotPrivate checks, live, that a channel is private. It reuses the existing strict staff
// channel check: an explicit @everyone View deny, no broad role allows, and the bot able to post.
func (a *App) autopilotPrivate(ctx context.Context, discordGuildID, channelID string) (autopilot.Tri, string) {
	if a.autopilotHooks.private != nil {
		return a.autopilotHooks.private(ctx, discordGuildID, channelID)
	}
	if a.Discord == nil || discordGuildID == "" || channelID == "" {
		return autopilot.Unknown, "Discord is not connected."
	}
	err := a.Discord.VerifyCaseStaffChannel(ctx, discordGuildID, channelID)
	switch {
	case err == nil:
		return autopilot.Yes, ""
	case errors.Is(err, discord.ErrCaseStaffLookupTransient):
		return autopilot.Unknown, "Discord could not be asked about the channel right now."
	case errors.Is(err, discord.ErrCaseStaffChannelUnsafe):
		return autopilot.No, "The channel is visible to members, or the bot cannot post there. It must deny View Channel to @everyone and allow only staff roles."
	}
	return autopilot.Unknown, "The channel could not be checked."
}

// templateInfo adapts the event templates for policy validation.
func autopilotTemplate(key string) (autopilot.TemplateInfo, bool) {
	t, ok := competitiveevents.TemplateByKey(key)
	if !ok {
		return autopilot.TemplateInfo{}, false
	}
	return autopilot.TemplateInfo{Key: t.Key, DurationHours: t.DurationHours, NeedsWeapons: t.NeedsWeapons}, true
}

// --- evidence ---------------------------------------------------------------------------------------------------

func parseRFC3339(s *string) *time.Time {
	if s == nil || *s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339, *s)
	if err != nil {
		return nil
	}
	return &t
}

// autopilotEvidence reads what CHAMPIONS already knows about one server. It reuses the server
// status builder, the feed watch, the log-growth rule and the stored rows; it calls neither
// Nitrado nor Discord and adds no polling. What cannot be read stays unknown.
func (a *App) autopilotEvidence(ctx context.Context, t repository.AutopilotTarget, now time.Time) autopilot.Evidence {
	if a.autopilotHooks.evidence != nil {
		return a.autopilotHooks.evidence(ctx, t, now)
	}
	e := autopilot.Evidence{Now: now, InstallationStatus: t.Status, ServerLinked: t.ServerID > 0, DiscordConnected: a.discordGatewayConnected()}
	if t.ServerID <= 0 {
		return e
	}
	// Maintenance: read from the row, fail closed (the cached helper returns false on an error).
	if a.ServerPanels != nil {
		if on, err := a.ServerPanels.Maintenance(ctx, t.ServerID); err == nil {
			e.Maintenance = autopilot.TriOf(on)
		}
	}
	e.Pending = a.autopilotPending(ctx, t)
	if a.Autopilot != nil {
		if incidents, err := a.Autopilot.OpenIncidents(ctx, t.State.InstallationID); err == nil {
			for _, i := range incidents {
				e.Incidents = append(e.Incidents, autopilot.Incident{Kind: i.Kind, Label: ownerops.KindLabel(i.Kind), OpenedAt: i.DetectedAt})
			}
		}
	}
	if a.PlatformOps == nil || a.WorkerManager == nil || !a.ownerOpsRuntimeReady() {
		return e // no trustworthy worker reading in this process yet
	}
	fact, found, err := a.serverStatusFact(ctx, t.State.InstallationID, now)
	if err != nil || !found || fact.OrganizationID != t.OrganizationID || fact.ServerID != t.ServerID {
		return e
	}
	e.Observed = true
	// Served is true for every installation: each bot process starts a worker for every active
	// server (docs/MULTI_PROCESS.md, "The log pipeline"), so this process's own runtime is a
	// reading of this server, whichever Discord server it belongs to.
	a.feedWatch.observe(t.ServerID, a.sampleServer(t.ServerID, now), now)
	in := serverStatusInputs{Now: now, Fact: fact, Served: true, RuntimeReady: true, DiscordConnected: e.DiscordConnected,
		Runtime: a.serverRuntime(t.ServerID, now), Watch: a.feedWatch.view(t.ServerID, now)}
	in.Deliveries = autopilotDeliveries(t.ServerID)
	st := buildServerStatus(in)
	e.WorkerRunning, e.SourceState = in.Runtime.WorkerRunning, in.Runtime.SourceState
	e.FeedState, e.FeedReason = st.Feed.State, st.Feed.Reason
	e.LastLogCheckAt, e.LastLogLineAt = parseRFC3339(st.LastLogCheckAt), parseRFC3339(st.LastLogLineAt)
	e.LastKillAt, e.LastKillPostedAt = parseRFC3339(st.LastKillAt), parseRFC3339(st.LastKillPostedAt)
	if st.Nitrado.Reachable != nil {
		e.NitradoReachable = autopilot.TriOf(*st.Nitrado.Reachable)
	}
	for _, p := range st.Discord.Problems {
		e.DeliveryProblems = append(e.DeliveryProblems, p.Feed)
	}
	if st.Players.Online != nil {
		e.PlayersKnown, e.PlayersOnline = true, *st.Players.Online
		// The count's own reading time, when the counter has one; else the poll that produced it.
		if cs, ok := a.onlineCounterStatusFor(t.ServerID); ok && !cs.LastKnownAt.IsZero() {
			at := cs.LastKnownAt
			e.PlayersAt = &at
		} else {
			e.PlayersAt = e.LastLogCheckAt
		}
	}
	if cs, ok := a.onlineCounterStatusFor(t.ServerID); ok && cs.Held {
		// A held counter is a display matter. It is never evidence of an outage.
		e.PanelProblems = append(e.PanelProblems, "The online counter is holding its last known value.")
	}
	// The game itself: the existing log-growth rule, when live sync is watching this server.
	e.GameState = ownerops.GameUnknown
	a.liveSyncMu.Lock()
	sup := a.liveSyncSupervisors[t.ServerID]
	a.liveSyncMu.Unlock()
	if sup != nil {
		down := a.serverDownInput(sup, t.ServerID, 0, nil, now)
		e.GameState = ownerops.GameState(down)
		if !down.LastGrowth.IsZero() {
			e.GameSilentFor = now.Sub(down.LastGrowth)
		}
		if next := down.NextRestart(); !next.IsZero() {
			e.NextRestartAt = &next
		}
	}
	return e
}

// autopilotPending lists work other components have in flight for this installation.
func (a *App) autopilotPending(ctx context.Context, t repository.AutopilotTarget) []autopilot.PendingOperation {
	var out []autopilot.PendingOperation
	inst := t.State.InstallationID
	if a.MapRotation != nil {
		if sw, err := a.MapRotation.PendingSwitch(ctx, inst); err == nil && sw != nil {
			out = append(out, autopilot.PendingOperation{Kind: "MAP_SWITCH", Owner: "map rotation", Detail: "A map switch is pending."})
		}
		if waiting, err := a.MapRotation.SwitchAwaitingRestart(ctx, inst); err == nil && waiting {
			out = append(out, autopilot.PendingOperation{Kind: "MAP_SWITCH_AWAITING_RESTART", Owner: "map rotation", Detail: "A map switch is written and waiting for the next restart."})
		}
	}
	if a.ShopAuto != nil {
		if w, err := a.ShopAuto.UnresolvedWrite(ctx, inst); err == nil && w != nil {
			out = append(out, autopilot.PendingOperation{Kind: "SHOP_WRITE", Owner: "shop delivery", Detail: "A shop delivery write to the game server is unresolved."})
		}
	}
	return out
}

// autopilotEvents reads the guild's active and scheduled events. known is false when the read failed.
func (a *App) autopilotEvents(ctx context.Context, guildID int64) (events []autopilot.ExistingEvent, known bool) {
	if a.Events == nil {
		return nil, false
	}
	add := func(list []repository.CompetitiveEvent) {
		for _, ev := range list {
			e := autopilot.ExistingEvent{ID: ev.ID, Name: ev.Name, Status: ev.Status}
			if ev.StartsAt != nil {
				e.StartsAt = *ev.StartsAt
			}
			if ev.EndsAt != nil {
				e.EndsAt = *ev.EndsAt
			} else {
				e.EndsAt = e.StartsAt.Add(competitiveevents.MaxEventDuration)
			}
			events = append(events, e)
		}
	}
	active, err := a.Events.GetActiveEvents(ctx, guildID)
	if err != nil {
		return nil, false
	}
	scheduled, err := a.Events.GetScheduledEvents(ctx, guildID)
	if err != nil {
		return nil, false
	}
	add(active)
	add(scheduled)
	return events, true
}

// autopilotReminderChannel resolves the public reminder route for one server.
func (a *App) autopilotReminderChannel(ctx context.Context, t repository.AutopilotTarget, route string) (string, error) {
	if a.autopilotHooks.reminderChannel != nil {
		return a.autopilotHooks.reminderChannel(ctx, t, route)
	}
	if route != routing.RouteEvents {
		return "", fmt.Errorf("route %q is not approved for reminders", route)
	}
	var channelID string
	var ok bool
	var err error
	switch {
	case a.SaaSChannelRoutes != nil:
		// Read from the store itself. The resolver keeps a route for up to 30 seconds, and a
		// route changed through another bot process is not dropped from this one's cache: a
		// public notice must not go to a channel the route no longer names.
		if t.GuildID <= 0 || t.ServerID <= 0 {
			return "", nil
		}
		channelID, ok, err = a.SaaSChannelRoutes.ResolveChannel(ctx, t.GuildID, t.ServerID, route)
	case a.ChannelRoutes != nil:
		channelID, ok, err = a.ChannelRoutes.Resolve(ctx, t.GuildID, t.ServerID, route)
	default:
		return "", errors.New("channel routes unavailable")
	}
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	return channelID, nil
}

// --- one installation's evaluation context -------------------------------------------------------------------------

// autopilotContext is everything read once for one installation at one moment.
type autopilotContext struct {
	t        repository.AutopilotTarget
	now      time.Time
	loc      *time.Location
	tzValid  bool
	flag     bool
	stop     autopilot.Tri
	stopNote string
	// servicePaused: the organization's service is paused for billing (billing_pause.go), or
	// that could not be read. The server's worker is then stopped on purpose.
	servicePaused bool
	evidence      autopilot.Evidence
	assess        autopilot.Assessment
	events        []autopilot.ExistingEvent
	eventsOK      bool
	enabledAt     time.Time
	policyOK      bool
	policyErr     string
}

func (a *App) autopilotLoad(ctx context.Context, t repository.AutopilotTarget, now time.Time) autopilotContext {
	c := autopilotContext{t: t, now: now, flag: a.autopilotFlag(t.State.InstallationID)}
	c.stop, c.stopNote = a.autopilotStop(ctx)
	c.loc, c.tzValid = autopilot.LoadLocation(t.Timezone)
	c.servicePaused = a.autopilotServicePaused(ctx, t)
	c.evidence = a.autopilotEvidence(ctx, t, now)
	c.evidence.ServicePaused = c.servicePaused
	c.assess = autopilot.Assess(c.evidence)
	c.events, c.eventsOK = a.autopilotEvents(ctx, t.GuildID)
	if t.State.EnabledAt != nil {
		c.enabledAt = *t.State.EnabledAt
	} else {
		c.enabledAt = now // never enabled: nothing in the past may run
	}
	if _, err := t.State.Policy.Validate(autopilotTemplate); err != nil {
		c.policyErr = err.Error()
	} else {
		c.policyOK = true
	}
	return c
}

// autopilotServicePaused reports whether the server's service is paused for billing. A billing
// pause stops the server's worker without changing the installation's status, so the gate asks
// for it by name. A lookup that fails counts as paused: nothing is sent on an unknown.
func (a *App) autopilotServicePaused(ctx context.Context, t repository.AutopilotTarget) bool {
	if t.ServerID <= 0 {
		return false
	}
	var paused bool
	var err error
	if a.autopilotHooks.billingPaused != nil {
		paused, err = a.autopilotHooks.billingPaused(ctx, t)
	} else {
		paused, err = a.serverBillingPaused(ctx, t.ServerID)
	}
	return err != nil || paused
}

// gate builds the gate input for one action from the context. destination is the channel a
// private action would post to; privacy is checked by the caller right before sending.
func (c autopilotContext) gate(action autopilot.Action, ref string, approved, policyCurrent bool) autopilot.GateInput {
	enabled, unattended := c.t.State.Policy.ActionEnabled(action, ref)
	return autopilot.GateInput{GlobalStop: c.stop, FlagEnabled: c.flag, ModeText: c.t.State.Mode, Paused: c.t.State.Paused, Action: action,
		Enabled: enabled && c.policyOK, Unattended: unattended, Approved: approved, PolicyCurrent: policyCurrent,
		Operational:   c.t.Status == repository.InstallationReady || c.t.Status == repository.InstallationDegraded,
		ServicePaused: c.servicePaused,
		ServerLinked:  c.t.ServerID > 0, DestinationSet: c.t.State.Policy.PrivateChannelID != "", Maintenance: c.evidence.Maintenance}
}

// startAutopilot starts the coordinator. It runs on the leader only; each effect is additionally
// claimed by its business key, because two leaders can overlap for a few seconds.
func (a *App) startAutopilot(ctx context.Context) {
	if a.Autopilot == nil {
		return
	}
	go a.singleton(ctx, "autopilot", a.runAutopilot)
}

func (a *App) runAutopilot(ctx context.Context) {
	ticker := time.NewTicker(autopilotTickEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.autopilotTick(ctx, a.autopilotNow())
		}
	}
}

// autopilotTick evaluates every installation whose mode is not OFF. With Autopilot unused this
// is one indexed read that returns no rows: no evidence is gathered and nothing else runs.
func (a *App) autopilotTick(ctx context.Context, now time.Time) {
	if a.Autopilot == nil {
		return
	}
	started := time.Now()
	listCtx, cancel := context.WithTimeout(ctx, autopilotTimeout)
	targets, err := a.Autopilot.ActiveTargets(listCtx)
	cancel()
	if err != nil {
		a.autopilotMetrics.failures.Add(1)
		slog.Warn("component=autopilot", "event", "list_failed", "err", err.Error())
		return
	}
	for _, t := range targets {
		if ctx.Err() != nil {
			return
		}
		a.autopilotEvaluateSafely(ctx, t, now)
	}
	a.autopilotMetrics.lastTickUnix.Store(now.Unix())
	a.autopilotMetrics.lastDurationMS.Store(time.Since(started).Milliseconds())
}

// autopilotEvaluateSafely evaluates one installation and contains a panic to it: one
// installation's bad data must not stop the installations after it in the list.
func (a *App) autopilotEvaluateSafely(ctx context.Context, t repository.AutopilotTarget, now time.Time) {
	defer func() {
		if r := recover(); r != nil {
			a.autopilotMetrics.failures.Add(1)
			slog.Error("component=autopilot", "msg", "evaluation panic recovered", "installation_id", t.State.InstallationID, "panic", fmt.Sprint(r))
		}
	}()
	a.autopilotEvaluate(ctx, t, now)
}

// autopilotDeliveries is the Discord delivery evidence Autopilot may judge a server by: that
// server's own records, the same ones the server status route reads. The process totals
// (discord.Deliveries.SnapshotTotals) span every customer's servers and carry one channel per
// route, so matching them by channel would hand one installation another's faults, or none.
func autopilotDeliveries(serverID int64) []discord.RouteDelivery {
	return discord.Deliveries.SnapshotServer(serverID)
}
