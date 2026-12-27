package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Routed channel faults: what is wrong with a panel or alert destination, and the one
// confirmed step that puts it right (Phase 2.1, section 4).
//
// Reading is part of GET .../channels/layout (routeFaults, managers only). Repairing is
// POST .../channels/route-repair, in two calls: the first changes nothing and returns what
// would happen with a confirmation token; the second, carrying the token, checks everything
// again and only then points the route at the chosen channel (or retries the same one). No
// channel is ever created, matched by name, deleted or written to by this file: the panel is
// put up by the worker that owns it, and a fault ends only when Discord accepts a call.

// routeRepairKeys are the routes this surface covers: the seven panel routes and the private
// alert destination. Every other route keeps using PUT .../channel-routes.
var routeRepairKeys = map[string]bool{
	"LINK_GAMERTAG": true, "STATS_LEADERBOARDS": true, "AUTO_LEADERBOARD": true, "SERVER_RANKS": true,
	"BOUNTY": true, "HEATMAPS": true, "SERVER_STATUS": true, "ADMIN_ALERTS": true,
	// The voice counter (saas_api_counter_repair.go): retried in place, or moved to another
	// counter voice channel. Never a text channel.
	"ONLINE_COUNTER": true,
}

// What the owner may do about a fault.
const (
	RepairReassignChannel = "REASSIGN_CHANNEL"             // the channel is gone or unusable: choose another
	RepairGrantThenRetry  = "GRANT_PERMISSIONS_THEN_RETRY" // the channel exists: give the bot access, then retry
	RepairWait            = "WAIT"                         // Discord asked the bot to wait; it retries by itself
	RepairInvestigate     = "INVESTIGATE"                  // the refusal names nothing actionable
	// RepairRestrictThenRetry: the staff alerts channel can be seen by people who are not staff
	// (or that could not be confirmed). Make it staff-only in Discord and retry it, or choose a
	// channel that is.
	RepairRestrictThenRetry = "RESTRICT_ACCESS_THEN_RETRY"
	routeRepairActionMove   = "REASSIGN_CHANNEL"
	routeRepairActionRetry  = "RETRY_SAME_CHANNEL"
)

// Reasons a repair cannot be confirmed as asked.
const (
	RepairBlockBotNotInServer    = "BOT_NOT_IN_SERVER"
	RepairBlockChannelNotInGuild = "CHANNEL_NOT_IN_THIS_SERVER" // deleted, or a channel of another server
	RepairBlockWrongChannelType  = "WRONG_CHANNEL_TYPE"
	RepairBlockChannelNotVisible = "CHANNEL_NOT_VISIBLE_TO_BOT"
	RepairBlockMissingPermission = "MISSING_PERMISSIONS"
	// RepairBlockAlertsNotStaffOnly: someone who is not staff can see the chosen ADMIN_ALERTS
	// channel. RepairBlockAlertsUnverified: Discord could not confirm who can. Both refuse: no
	// confirmation token is issued and the route is not written (Phase 2.2, section 2).
	RepairBlockAlertsNotStaffOnly = "ADMIN_ALERTS_CHANNEL_NOT_STAFF_ONLY"
	RepairBlockAlertsUnverified   = "ADMIN_ALERTS_VISIBILITY_UNVERIFIED"
	// RepairWarnAlertsNotPrivate accompanies RepairBlockAlertsNotStaffOnly when the channel is
	// open to @everyone, so a website that only knows this older code still says why. Until
	// Phase 2.2 it was the only signal and did not refuse.
	RepairWarnAlertsNotPrivate = "ADMIN_ALERTS_CHANNEL_NOT_PRIVATE"
)

const (
	routeRepairConfirmTTL  = 5 * time.Minute
	routeRepairMaxPending  = 256
	routeRepairAlertsRoute = "ADMIN_ALERTS"
)

// RouteFaultInfo is one routed destination the bot cannot use right now. It carries no message
// text and no alert content.
type RouteFaultInfo struct {
	RouteKey string `json:"routeKey"`
	// PanelKey is the panel the fault belongs to when it differs from RouteKey (one panel per
	// server on a shared route).
	PanelKey string `json:"panelKey,omitempty"`
	// ServerName is the game server this installation runs, as its owner named it.
	ServerName string `json:"serverName,omitempty"`
	ChannelID  string `json:"channelId"`
	// Class is the standing fault class (UNKNOWN_CHANNEL | MISSING_PERMISSIONS); Reason is what
	// Discord's last refusal said, as finely as it allows (discord.ChannelFaultReason).
	Class  string `json:"class"`
	Reason string `json:"reason"`
	// Since is when this process first saw the fault. Fault state is not stored: after a restart
	// the fault is listed again from its next failed attempt.
	Since         string `json:"since,omitempty"`
	LastAttemptAt string `json:"lastAttemptAt,omitempty"`
	NextRetryAt   string `json:"nextRetryAt,omitempty"`
	Attempts      int    `json:"attempts,omitempty"`
	// PermittedAction is what the owner may do: one of the Repair* actions.
	PermittedAction string `json:"permittedAction"`
	// SharedWith lists this installation's other routes on the same channel: they are affected
	// by the same fault and are not moved by repairing this one.
	SharedWith []string `json:"sharedWith,omitempty"`
	// AlertsNotSent counts admin alerts held back since the fault (ADMIN_ALERTS only). Which
	// alerts they were is not reported.
	AlertsNotSent int `json:"alertsNotSent,omitempty"`
	// LastSuccessAt is when Discord last accepted this destination's content on this very channel
	// since the process started: the panel written or read back, the counter's name shown. Left
	// out when it never did, and for ADMIN_ALERTS.
	LastSuccessAt string `json:"lastSuccessAt,omitempty"`
}

type routeRepairRequest struct {
	RouteKey string `json:"routeKey"`
	// ChannelID is the channel the route should use. The route's current channel means "the
	// channel is right, try it again" (after permissions were granted in Discord).
	ChannelID string `json:"channelId"`
	// ConfirmToken is empty for a preview and the previewed token for the confirmation.
	ConfirmToken string `json:"confirmToken"`
}

// RouteAlertsAudience is who can read the channel chosen for ADMIN_ALERTS, as Discord answered
// during this call. Roles names roles of the caller's own server; no member is ever named.
type RouteAlertsAudience struct {
	State  string   `json:"state"`  // STAFF_ONLY | NOT_STAFF_ONLY | UNVERIFIED
	Reason string   `json:"reason"` // discord.Audience* ("" when STAFF_ONLY)
	Roles  []string `json:"roles,omitempty"`
	// Explanation says what is wrong and what a usable channel looks like. Empty when STAFF_ONLY.
	Explanation string `json:"explanation,omitempty"`
}

// RouteRepairResponse is both the preview (Applied false, ConfirmToken set when nothing blocks)
// and the confirmation result (Applied true).
type RouteRepairResponse struct {
	Applied            bool            `json:"applied"`
	Action             string          `json:"action"`
	RouteKey           string          `json:"routeKey"`
	CurrentChannelID   string          `json:"currentChannelId"`
	CurrentChannelName string          `json:"currentChannelName,omitempty"`
	NewChannelID       string          `json:"newChannelId"`
	NewChannelName     string          `json:"newChannelName,omitempty"`
	Fault              *RouteFaultInfo `json:"fault,omitempty"`
	// AlsoOnNewChannel are this installation's routes already using the chosen channel;
	// StaysOnCurrentChannel are its other routes on the current channel, which this repair does
	// not move.
	AlsoOnNewChannel      []string `json:"alsoOnNewChannel,omitempty"`
	StaysOnCurrentChannel []string `json:"staysOnCurrentChannel,omitempty"`
	MissingPermissions    []string `json:"missingPermissions,omitempty"`
	Blockers              []string `json:"blockers,omitempty"`
	Warnings              []string `json:"warnings,omitempty"`
	// AlertsAudience is set for ADMIN_ALERTS once the chosen channel is a text channel of this
	// server: the staff-only check behind the two ADMIN_ALERTS blockers.
	AlertsAudience *RouteAlertsAudience `json:"alertsAudience,omitempty"`
	ConfirmToken   string               `json:"confirmToken,omitempty"`
	ExpiresAt      string               `json:"expiresAt,omitempty"`
	// FaultStanding (confirmation only) reports whether a fault is still listed for the route's
	// channel right after the confirmation. After a retry of the same channel it normally is: it
	// ends when the owning worker's next call succeeds. False never means "the panel is up" -
	// that is what the destinations of GET .../channels/layout report.
	FaultStanding *bool `json:"faultStanding,omitempty"`
	// Refresh (confirmation only) says when the owning worker acts on the repair:
	// REQUESTED (asked to run now) or ON_NEXT_ALERT. An older bot also answers
	// NEXT_SCHEDULED_PASS (SERVER_RANKS, which had no way to be asked).
	Refresh string `json:"refresh,omitempty"`
	// AwaitingVerification (confirmation only) is true until Discord has accepted this route's
	// content on the chosen channel. Saving a route never ends it. Left out for ADMIN_ALERTS,
	// whose next real alert is the proof.
	AwaitingVerification *bool `json:"awaitingVerification,omitempty"`
}

// routeRepairTicket is one previewed repair waiting for its confirmation.
type routeRepairTicket struct {
	organizationID, installationID, actorID int64
	guildID, routeKey                       string
	seenChannelID, newChannelID             string
	seenUpdatedAt                           time.Time
	expires                                 time.Time
}

func routeRepairPermittedAction(reason, class string) string {
	if class == discord.AlertHoldClass {
		return RepairRestrictThenRetry
	}
	switch reason {
	case discord.ChannelReasonNotFound, discord.ChannelReasonGuildNotFound, discord.ChannelReasonNotFoundUnspecified, discord.ChannelReasonWrongType:
		return RepairReassignChannel
	case discord.ChannelReasonMissingAccess, discord.ChannelReasonMissingPermission, discord.ChannelReasonForbiddenUnspecified:
		return RepairGrantThenRetry
	case discord.ChannelReasonRateLimited, discord.ChannelReasonTransient:
		return RepairWait
	}
	// A fault recorded before its reason was kept: fall back on the class.
	switch class {
	case discord.CounterFaultUnknownChannel:
		return RepairReassignChannel
	case discord.CounterFaultMissingPermissions:
		return RepairGrantThenRetry
	}
	return RepairInvestigate
}

func rfc3339OrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// routesSharingChannel returns the installation's route keys on channelID other than except.
func routesSharingChannel(routes []repository.ChannelRoute, channelID, except string) []string {
	var out []string
	for _, rt := range routes {
		if rt.ChannelID == channelID && rt.RouteKey != except && channelID != "" {
			out = append(out, rt.RouteKey)
		}
	}
	sort.Strings(out)
	return out
}

// routeFaultsFor lists the standing faults of one installation's repairable routes. A panel
// fault is a guild-wide record keyed by channel, so it is this installation's only while its own
// route still points at the faulted channel (and, for a per-server panel, the server is its own).
func (a *App) routeFaultsFor(guildRowID int64, gameServerID *int64, routes []repository.ChannelRoute) []RouteFaultInfo {
	byKey := make(map[string]repository.ChannelRoute, len(routes))
	for _, rt := range routes {
		byKey[rt.RouteKey] = rt
	}
	out := []RouteFaultInfo{}
	for _, pf := range a.routePanels.Faults() {
		if pf.GuildRowID != guildRowID {
			continue
		}
		base, suffix, perServer := strings.Cut(pf.RouteKey, ":")
		rt, ok := byKey[base]
		if !routeRepairKeys[base] || !ok || rt.ChannelID != pf.ChannelID {
			continue
		}
		if perServer && (gameServerID == nil || suffix != strconv.FormatInt(*gameServerID, 10)) {
			continue
		}
		info := RouteFaultInfo{RouteKey: base, ChannelID: pf.ChannelID, Class: pf.Class, Reason: pf.Reason,
			Since: rfc3339OrEmpty(pf.Since), LastAttemptAt: rfc3339OrEmpty(pf.LastTried), NextRetryAt: rfc3339OrEmpty(pf.NextRetry),
			Attempts: pf.Attempts, PermittedAction: routeRepairPermittedAction(pf.Reason, pf.Class),
			SharedWith: routesSharingChannel(routes, pf.ChannelID, base), LastSuccessAt: rfc3339OrEmpty(pf.LastVerified)}
		if perServer {
			info.PanelKey = pf.RouteKey
		}
		out = append(out, info)
	}
	if rt, ok := byKey[routeRepairAlertsRoute]; ok {
		if hold, held := a.AdminAlerts.ChannelHold(rt.ChannelID); held {
			// Held for privacy: nothing is posted there. This is listed before (and instead of) a
			// delivery fault of the same channel, because it is what has to be put right first.
			out = append(out, RouteFaultInfo{RouteKey: routeRepairAlertsRoute, ChannelID: hold.ChannelID, Class: discord.AlertHoldClass, Reason: hold.Reason,
				Since: rfc3339OrEmpty(hold.Since), LastAttemptAt: rfc3339OrEmpty(hold.LastChecked), NextRetryAt: rfc3339OrEmpty(hold.NextCheck),
				PermittedAction: RepairRestrictThenRetry,
				SharedWith:      routesSharingChannel(routes, hold.ChannelID, routeRepairAlertsRoute), AlertsNotSent: hold.Skipped})
		} else if af, faulted := a.AdminAlerts.ChannelFault(rt.ChannelID); faulted {
			out = append(out, RouteFaultInfo{RouteKey: routeRepairAlertsRoute, ChannelID: af.ChannelID, Class: af.Class, Reason: af.Reason,
				Since: rfc3339OrEmpty(af.Since), LastAttemptAt: rfc3339OrEmpty(af.LastTried), NextRetryAt: rfc3339OrEmpty(af.NextRetry),
				PermittedAction: routeRepairPermittedAction(af.Reason, af.Class),
				SharedWith:      routesSharingChannel(routes, af.ChannelID, routeRepairAlertsRoute), AlertsNotSent: af.Skipped})
		}
	}
	if cf, faulted := a.counterRouteFault(guildRowID, routes); faulted {
		out = append(out, cf)
	}
	if gameServerID != nil && len(out) > 0 {
		name := a.serverName(*gameServerID)
		for i := range out {
			out[i].ServerName = name
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].RouteKey != out[j].RouteKey {
			return out[i].RouteKey < out[j].RouteKey
		}
		return out[i].PanelKey < out[j].PanelKey
	})
	return out
}

// routeDiagnosis is what GET .../channels/layout tells a manager about this installation's
// destinations beyond the layout itself.
type routeDiagnosis struct {
	faults             *[]RouteFaultInfo
	awaiting           []RouteAwaitingInfo
	verifiedRoleStatus string
}

// layoutRouteDiagnosis reads the diagnosis. Its faults are nil (left out) for a reader who is not
// a manager or while no fault tracking runs in this process, otherwise the list, which may be
// empty.
func (a *App) layoutRouteDiagnosis(ctx context.Context, r *http.Request, organizationID, installationID int64, routes []repository.ChannelRoute) (out routeDiagnosis) {
	if a.routePanels == nil && a.AdminAlerts == nil && a.onlineCounter == nil {
		return out
	}
	if a.SaaSUsers == nil {
		return out
	}
	user, err := a.SaaSUsers.GetByDiscordID(ctx, strings.TrimSpace(r.Header.Get(actingUserHeader)))
	if err != nil || user == nil {
		return out
	}
	if _, manager, err := a.organizationManager(ctx, organizationID, user, r.PathValue("installationID")); err != nil || !manager {
		return out
	}
	loaded, guildSnowflake, errCode, _ := a.loadInstallationGuildSnowflake(ctx, organizationID, installationID)
	if errCode != "" {
		return out
	}
	faults := a.routeFaultsFor(loaded.guildRowID, loaded.GameServerID, routes)
	faults = a.withAlertsAudienceFault(ctx, installationID, guildSnowflake, routes, faults)
	faults = a.nameAlertsDestination(guildSnowflake, faults, nil)
	out.faults = &faults
	out.awaiting = a.routesAwaitingVerification(installationID, loaded.guildRowID, routes, faults)
	out.verifiedRoleStatus = a.layoutVerifiedRoleStatus(loaded.guildRowID)
	return out
}

// planRouteRepair works out, from Discord and the store as they are now, what repairing
// routeKey with channelID would do. It changes nothing. errCode is set only when the question
// itself cannot be answered (unknown route, Discord unreachable).
func (a *App) planRouteRepair(ctx context.Context, organizationID, installationID int64, loaded *loadedInstallation, guildID, routeKey, channelID string) (RouteRepairResponse, repository.ChannelRoute, string, string) {
	routes, err := a.SaaSChannelRoutes.ListForInstallation(ctx, organizationID, installationID)
	if err != nil {
		slog.Warn("component=saas_api", "msg", "list channel routes failed", "err", err.Error())
		return RouteRepairResponse{}, repository.ChannelRoute{}, codeInternalError, "could not load channel routes"
	}
	var current repository.ChannelRoute
	found := false
	for _, rt := range routes {
		if rt.RouteKey == routeKey {
			current, found = rt, true
		}
	}
	if !found {
		return RouteRepairResponse{}, repository.ChannelRoute{}, codeInvalidRequest, "this route has no channel yet; set it in channel settings"
	}
	plan := RouteRepairResponse{Action: routeRepairActionMove, RouteKey: routeKey, CurrentChannelID: current.ChannelID, NewChannelID: channelID}
	if channelID == current.ChannelID {
		plan.Action = routeRepairActionRetry
	} else {
		plan.AlsoOnNewChannel = routesSharingChannel(routes, channelID, routeKey)
		plan.StaysOnCurrentChannel = routesSharingChannel(routes, current.ChannelID, routeKey)
	}
	for _, f := range a.routeFaultsFor(loaded.guildRowID, loaded.GameServerID, routes) {
		if f.RouteKey == routeKey {
			fault := f
			plan.Fault = &fault
			break
		}
	}

	verification := a.saasDiscordVerifier.Verify(guildID, channelID)
	if !verification.GuildFound {
		if verification.GuildLookupFailed {
			return RouteRepairResponse{}, repository.ChannelRoute{}, codeDiscordUnavailable, "could not reach Discord to check this server"
		}
		plan.Blockers = append(plan.Blockers, RepairBlockBotNotInServer)
		return plan, current, "", ""
	}
	channels, err := a.saasDiscordVerifier.ListAllGuildChannels(guildID)
	if err != nil {
		slog.Warn("component=saas_api", "msg", "list guild channels failed", "err", err.Error())
		return RouteRepairResponse{}, repository.ChannelRoute{}, codeDiscordUnavailable, "could not check your Discord channels"
	}
	byID := make(map[string]discord.RawGuildChannel, len(channels))
	for _, ch := range channels {
		byID[ch.ID] = ch
	}
	plan.CurrentChannelName = byID[current.ChannelID].Name
	if plan.Fault != nil {
		named := a.nameAlertsDestination(guildID, []RouteFaultInfo{*plan.Fault}, channels)
		plan.Fault = &named[0]
	}
	target, inGuild := byID[channelID]
	switch {
	case !inGuild:
		// Deleted, or a channel of another server: the two are one answer here, and neither is
		// ever accepted.
		plan.Blockers = append(plan.Blockers, RepairBlockChannelNotInGuild)
	case routeKey == routeRepairCounterRoute:
		a.planCounterTarget(&plan, guildID, target, current.ChannelID)
	case target.Type != discordgo.ChannelTypeGuildText && target.Type != discordgo.ChannelTypeGuildNews:
		plan.NewChannelName = target.Name
		plan.Blockers = append(plan.Blockers, RepairBlockWrongChannelType)
	default:
		plan.NewChannelName = target.Name
		if !verification.ChannelFound {
			plan.Blockers = append(plan.Blockers, RepairBlockChannelNotVisible)
		} else if len(verification.Missing) > 0 {
			plan.MissingPermissions = append([]string(nil), verification.Missing...)
			plan.Blockers = append(plan.Blockers, RepairBlockMissingPermission)
		}
		if routeKey == routeRepairAlertsRoute {
			// Staff-only is a blocker, for a move and for a retry of the same channel alike, and
			// it is asked of Discord again on every call: a preview's answer is never reused.
			verdict := a.alertsAudienceForInstallation(ctx, installationID, guildID, channelID, true)
			audience := &RouteAlertsAudience{State: verdict.State, Reason: verdict.Reason, Roles: verdict.Roles}
			if !verdict.StaffOnly() {
				audience.Explanation = alertsAudienceSentence(verdict)
				plan.Blockers = append(plan.Blockers, alertsAudienceBlocker(verdict))
				if verdict.Reason == discord.AudienceEveryoneCanView || verdict.Reason == discord.AudienceEveryoneAdministrator {
					plan.Warnings = append(plan.Warnings, RepairWarnAlertsNotPrivate)
				}
			}
			plan.AlertsAudience = audience
		}
	}
	return plan, current, "", ""
}

// issueRouteRepairTicket stores a previewed repair and returns its single-use token.
func (a *App) issueRouteRepairTicket(t routeRepairTicket) (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw)
	a.routeRepairMu.Lock()
	defer a.routeRepairMu.Unlock()
	if a.routeRepairPending == nil {
		a.routeRepairPending = map[string]routeRepairTicket{}
	}
	now := a.routeRepairNow()
	for k, v := range a.routeRepairPending {
		if !now.Before(v.expires) {
			delete(a.routeRepairPending, k)
		}
	}
	for len(a.routeRepairPending) >= routeRepairMaxPending { // bounded: drop the one closest to expiry
		oldest, at := "", time.Time{}
		for k, v := range a.routeRepairPending {
			if oldest == "" || v.expires.Before(at) {
				oldest, at = k, v.expires
			}
		}
		delete(a.routeRepairPending, oldest)
	}
	a.routeRepairPending[token] = t
	return token, nil
}

// takeRouteRepairTicket removes and returns the ticket of token. A token works once: whatever
// the confirmation then finds, a second one needs a new preview.
func (a *App) takeRouteRepairTicket(token string) (routeRepairTicket, bool) {
	a.routeRepairMu.Lock()
	defer a.routeRepairMu.Unlock()
	t, ok := a.routeRepairPending[token]
	if !ok {
		return routeRepairTicket{}, false
	}
	delete(a.routeRepairPending, token)
	if !a.routeRepairNow().Before(t.expires) {
		return routeRepairTicket{}, false
	}
	return t, true
}

func (a *App) routeRepairNow() time.Time {
	if a.routeRepairClock != nil {
		return a.routeRepairClock()
	}
	return time.Now()
}

// handleRouteRepair is POST .../channels/route-repair. OWNER/ADMIN only, like every other
// channel write. See the file comment for the two-call flow.
func (a *App) handleRouteRepair(w http.ResponseWriter, r *http.Request) {
	if !a.requireSaaSServiceAuth(w, r) {
		return
	}
	user := a.resolveActingUser(w, r)
	if user == nil {
		return
	}
	organizationID, ok := pathInt64(w, r, "organizationID")
	if !ok {
		return
	}
	// The role is read from the store on every call, so the confirmation re-checks it.
	if _, ok := a.requireOrganizationManager(w, r, organizationID, user); !ok {
		return
	}
	installationID, ok := pathInt64(w, r, "installationID")
	if !ok {
		return
	}
	if a.SaaSInstallations == nil || a.SaaSGuildConnections == nil || a.Guilds == nil || a.SaaSChannelRoutes == nil {
		writeSaaSError(w, codeInternalError, "installation service unavailable")
		return
	}
	if a.saasDiscordVerifier == nil {
		writeSaaSError(w, codeDiscordUnavailable, "Discord bot session is unavailable")
		return
	}
	var req routeRepairRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeSaaSError(w, codeInvalidRequest, "invalid request body")
		return
	}
	routeKey, channelID, token := strings.ToUpper(strings.TrimSpace(req.RouteKey)), strings.TrimSpace(req.ChannelID), strings.TrimSpace(req.ConfirmToken)
	if !routeRepairKeys[routeKey] {
		writeSaaSError(w, codeInvalidRequest, "this route cannot be repaired here")
		return
	}
	if channelID == "" {
		writeSaaSError(w, codeInvalidRequest, "channelId is required")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	// Installation, its organization and its Discord server are loaded again on every call.
	loaded, guildID, errCode, errMsg := a.loadInstallationGuildSnowflake(ctx, organizationID, installationID)
	if errCode != "" {
		writeSaaSError(w, errCode, errMsg)
		return
	}

	var ticket routeRepairTicket
	if token != "" {
		t, ok := a.takeRouteRepairTicket(token)
		if !ok || t.organizationID != organizationID || t.installationID != installationID || t.actorID != user.ID ||
			t.guildID != guildID || t.routeKey != routeKey || t.newChannelID != channelID {
			writeSaaSError(w, codeConflict, "this confirmation is no longer valid; preview the repair again")
			return
		}
		ticket = t
	}

	plan, current, errCode, errMsg := a.planRouteRepair(ctx, organizationID, installationID, loaded, guildID, routeKey, channelID)
	if errCode != "" {
		writeSaaSError(w, errCode, errMsg)
		return
	}

	if token == "" {
		if len(plan.Blockers) == 0 {
			expires := a.routeRepairNow().Add(routeRepairConfirmTTL)
			issued, err := a.issueRouteRepairTicket(routeRepairTicket{organizationID: organizationID, installationID: installationID, actorID: user.ID,
				guildID: guildID, routeKey: routeKey, seenChannelID: current.ChannelID, newChannelID: channelID, seenUpdatedAt: current.UpdatedAt, expires: expires})
			if err != nil {
				writeSaaSError(w, codeInternalError, "could not prepare the confirmation")
				return
			}
			plan.ConfirmToken, plan.ExpiresAt = issued, expires.UTC().Format(time.RFC3339)
		}
		writeSaaSJSON(w, http.StatusOK, plan)
		return
	}

	// Confirmation. Everything the preview showed is checked against now.
	if current.ChannelID != ticket.seenChannelID || !current.UpdatedAt.Equal(ticket.seenUpdatedAt) {
		writeSaaSError(w, codeConflict, "this route changed after the preview; preview the repair again")
		return
	}
	if len(plan.Blockers) > 0 {
		writeSaaSError(w, codeConflict, "the channel can no longer be used ("+strings.Join(plan.Blockers, ", ")+"); preview the repair again")
		return
	}
	confirmedAt := a.routeRepairNow()
	if plan.Action == routeRepairActionMove {
		changed, err := a.SaaSChannelRoutes.ReassignRouteIfUnchanged(ctx, organizationID, installationID, routeKey, channelID, ticket.seenChannelID, ticket.seenUpdatedAt)
		if err != nil {
			slog.Warn("component=saas_api", "msg", "reassign channel route failed", "err", err.Error())
			writeSaaSError(w, codeInternalError, "could not save the route")
			return
		}
		if !changed {
			writeSaaSError(w, codeConflict, "this route changed after the preview; preview the repair again")
			return
		}
	}
	// Recorded before the worker is woken: only what Discord accepts from here on counts.
	a.awaitRouteVerification(installationID, loaded, routeKey, channelID, confirmedAt)
	plan.Refresh = a.refreshRepairedRoute(loaded.guildRowID, routeKey, current.ChannelID, channelID)
	slog.Info("component=saas_api", "event", "route_repair_confirmed", "installation_id", installationID, "route_key", routeKey, "action", plan.Action)

	standing := false
	if routes, err := a.SaaSChannelRoutes.ListForInstallation(ctx, organizationID, installationID); err == nil {
		for _, f := range a.routeFaultsFor(loaded.guildRowID, loaded.GameServerID, routes) {
			standing = standing || f.RouteKey == routeKey
		}
	}
	if routeKey != routeRepairAlertsRoute {
		waiting := a.routeAwaitingVerification(installationID, loaded.guildRowID, routeKey)
		plan.AwaitingVerification = &waiting
	}
	plan.Applied, plan.FaultStanding = true, &standing
	writeSaaSJSON(w, http.StatusOK, plan)
}

// refreshRepairedRoute makes the runtime act on one repaired route and nothing else: that
// route's cached lookups are dropped, its faulted channels are due for a retry, and the worker
// that owns the panel is asked to run. It does no Discord I/O and clears no fault.
func (a *App) refreshRepairedRoute(guildRowID int64, routeKey, oldChannelID, newChannelID string) string {
	a.ChannelRoutes.Invalidate(guildRowID, routeKey)
	a.routePanels.RetryNow(guildRowID, routeKey)
	refresh := "REQUESTED"
	switch routeKey {
	case "LINK_GAMERTAG", "STATS_LEADERBOARDS", "AUTO_LEADERBOARD":
		a.RouteSyncer.Recheck(guildRowID, routeKey)
		a.RouteSyncer.Trigger()
	case "BOUNTY":
		a.BountyBoard.Trigger()
	case "HEATMAPS":
		a.HeatmapBoard.Trigger()
	case "SERVER_STATUS":
		a.ServerStatusBoard.Trigger()
	case "SERVER_RANKS":
		a.ServerRanksBoards.Trigger(guildRowID)
	case routeRepairCounterRoute:
		// The counter's own loop binds the route's channel and probes it on its next evaluation,
		// which this asks for now. Nothing is renamed from here.
		if counter, _ := a.counterForGuild(guildRowID); counter != nil {
			counter.RetryNow()
		}
		a.pokeOnlineCounter()
	case routeRepairAlertsRoute:
		// Nothing is sent to prove the channel: the next real alert is the probe.
		a.AdminAlerts.RetryNow(oldChannelID)
		if newChannelID != oldChannelID {
			a.AdminAlerts.RetryNow(newChannelID)
		}
		refresh = "ON_NEXT_ALERT"
	}
	return refresh
}
