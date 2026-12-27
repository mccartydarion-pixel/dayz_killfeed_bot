package app

import (
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// What happens between a confirmed route repair and its proof (Phase 2.3, section 2).
//
// Saving a route is not evidence that the panel is up. From the confirmation until the worker
// that owns the panel gets an accepted Discord call for the chosen channel, the route is
// "waiting for verification". What ends it is that channel's own success after the confirmation:
// not the save, not the success of another route, channel or server, and not a success from
// before. A refused attempt is listed as a route fault as usual. The state lives in memory like
// the faults it accompanies; after a restart every worker tries its destinations again anyway.

// RouteAwaitingInfo is one confirmed repair that is not verified yet.
type RouteAwaitingInfo struct {
	RouteKey    string `json:"routeKey"`
	PanelKey    string `json:"panelKey,omitempty"`
	ChannelID   string `json:"channelId"`
	ConfirmedAt string `json:"confirmedAt"`
}

type routeRepairSlot struct {
	installationID int64
	routeKey       string
}

type routeRepairWait struct {
	panelKey, channelID string
	confirmedAt         time.Time
}

// awaitRouteVerification records a confirmed repair. ADMIN_ALERTS is left out: nothing is ever
// posted to prove it, the next real alert does.
func (a *App) awaitRouteVerification(installationID int64, loaded *loadedInstallation, routeKey, channelID string, confirmedAt time.Time) {
	if routeKey == routeRepairAlertsRoute {
		return
	}
	panelKey := routeKey
	if routeKey == "SERVER_RANKS" && loaded.GameServerID != nil {
		panelKey = fmt.Sprintf("%s:%d", routeKey, *loaded.GameServerID) // one panel per server
	}
	a.routeRepairMu.Lock()
	defer a.routeRepairMu.Unlock()
	if a.routeRepairWaiting == nil {
		a.routeRepairWaiting = map[routeRepairSlot]routeRepairWait{}
	}
	a.routeRepairWaiting[routeRepairSlot{installationID, routeKey}] = routeRepairWait{panelKey: panelKey, channelID: channelID, confirmedAt: confirmedAt}
}

// routeVerifiedAt is when Discord last accepted the destination on exactly this channel.
func (a *App) routeVerifiedAt(guildRowID int64, routeKey, panelKey, channelID string) time.Time {
	if routeKey != routeRepairCounterRoute {
		return a.routePanels.VerifiedAt(guildRowID, panelKey, channelID)
	}
	counter, _ := a.counterForGuild(guildRowID)
	if h := counter.Health(); h.ChannelID == channelID && h.State != "CONFIG_FAULT" && h.VerifiedAt != nil {
		return *h.VerifiedAt
	}
	return time.Time{}
}

// routeAwaitingVerification reports whether the installation's route still waits for its proof,
// and forgets the wait once it has it.
func (a *App) routeAwaitingVerification(installationID, guildRowID int64, routeKey string) bool {
	slot := routeRepairSlot{installationID, routeKey}
	a.routeRepairMu.Lock()
	w, ok := a.routeRepairWaiting[slot]
	a.routeRepairMu.Unlock()
	if !ok {
		return false
	}
	if at := a.routeVerifiedAt(guildRowID, routeKey, w.panelKey, w.channelID); at.IsZero() || at.Before(w.confirmedAt) {
		return true
	}
	a.forgetRouteWait(slot, w)
	return false
}

// forgetRouteWait drops the wait w, unless a newer confirmation replaced it.
func (a *App) forgetRouteWait(slot routeRepairSlot, w routeRepairWait) {
	a.routeRepairMu.Lock()
	defer a.routeRepairMu.Unlock()
	if a.routeRepairWaiting[slot] == w {
		delete(a.routeRepairWaiting, slot)
	}
}

// routesAwaitingVerification lists the installation's unproven repairs. A route that has since
// been pointed elsewhere no longer waits; one whose retry Discord refused after the confirmation
// is a listed fault instead.
func (a *App) routesAwaitingVerification(installationID, guildRowID int64, routes []repository.ChannelRoute, faults []RouteFaultInfo) []RouteAwaitingInfo {
	channel := map[string]string{}
	for _, rt := range routes {
		channel[rt.RouteKey] = rt.ChannelID
	}
	a.routeRepairMu.Lock()
	waiting := map[string]routeRepairWait{}
	for slot, w := range a.routeRepairWaiting {
		if slot.installationID == installationID {
			waiting[slot.routeKey] = w
		}
	}
	a.routeRepairMu.Unlock()
	var out []RouteAwaitingInfo
	for routeKey, w := range waiting {
		if channel[routeKey] != w.channelID {
			a.forgetRouteWait(routeRepairSlot{installationID, routeKey}, w)
			continue
		}
		if !a.routeAwaitingVerification(installationID, guildRowID, routeKey) || refusedSince(faults, routeKey, w.confirmedAt) {
			continue
		}
		info := RouteAwaitingInfo{RouteKey: routeKey, ChannelID: w.channelID, ConfirmedAt: rfc3339OrEmpty(w.confirmedAt)}
		if w.panelKey != routeKey {
			info.PanelKey = w.panelKey
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RouteKey < out[j].RouteKey })
	return out
}

// refusedSince reports whether routeKey has a fault whose last attempt came after at. The listed
// times carry whole seconds.
func refusedSince(faults []RouteFaultInfo, routeKey string, at time.Time) bool {
	for _, f := range faults {
		if f.RouteKey != routeKey {
			continue
		}
		tried, err := time.Parse(time.RFC3339, f.LastAttemptAt)
		return err == nil && !tried.Before(at.Truncate(time.Second))
	}
	return false
}

// nameAlertsDestination tells a staff alerts channel that is gone, or closed to Champion, apart
// from one whose audience is wrong or could not be confirmed. The staff-only check only says it
// could not read the channel; the server's own channel list says why. A failed list proves
// nothing and changes nothing: the fault stays "could not be confirmed". channels may be nil.
func (a *App) nameAlertsDestination(guildSnowflake string, faults []RouteFaultInfo, channels []discord.RawGuildChannel) []RouteFaultInfo {
	for i := range faults {
		f := &faults[i]
		if f.RouteKey != routeRepairAlertsRoute || f.Class != discord.AlertHoldClass || a.saasDiscordVerifier == nil ||
			(f.Reason != discord.AudienceChannelLookupFailed && f.Reason != discord.AudienceChannelNotInGuild) {
			continue
		}
		if channels == nil {
			listed, err := a.saasDiscordVerifier.ListAllGuildChannels(guildSnowflake)
			if err != nil {
				slog.Warn("component=saas_api", "msg", "list guild channels failed", "err", err.Error())
				return faults
			}
			channels = listed
		}
		exists := false
		for _, ch := range channels {
			exists = exists || ch.ID == f.ChannelID
		}
		if !exists {
			if len(channels) == 0 {
				continue // an empty list is no proof that one channel was deleted
			}
			f.Class, f.Reason = discord.CounterFaultUnknownChannel, discord.ChannelReasonNotFound
			f.PermittedAction = RepairReassignChannel
			continue
		}
		if v := a.saasDiscordVerifier.Verify(guildSnowflake, f.ChannelID); v.GuildFound && !v.ChannelFound {
			f.Class, f.Reason = discord.CounterFaultMissingPermissions, discord.ChannelReasonMissingAccess
			f.PermittedAction = RepairGrantThenRetry
		}
	}
	return faults
}
