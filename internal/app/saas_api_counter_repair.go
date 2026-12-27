package app

import (
	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/routing"
)

// ONLINE_COUNTER in the route diagnosis and repair (Phase 2.2, section 5).
//
// The players-online counter is a voice channel Champion renames, not a text channel it posts
// in, so it has its own rules:
//
//   - its fault is the fault of the counter that shows this installation's guild (the public
//     counter for the primary guild, else that guild's own counter) and of nothing else;
//   - a permission fault is repaired in Discord and then retried on the same channel;
//   - a deleted channel is replaced by Repair Champion Discord Layout, which creates the voice
//     channel and maps the route. This surface never creates a channel, and it moves the route
//     only to a voice channel that already carries a counter name (one Champion made earlier):
//     it will not start renaming a voice channel people talk in.

const routeRepairCounterRoute = routing.RouteOnlineCounter

// RepairBlockNotCounterChannel: the chosen voice channel is not a Champion counter channel.
const RepairBlockNotCounterChannel = "NOT_A_COUNTER_VOICE_CHANNEL"

// counterChannelChecker is the optional Discord read behind the permission blocker of an
// ONLINE_COUNTER repair; *discord.Client implements it.
type counterChannelChecker interface {
	CounterChannelMissing(guildID, channelID string) ([]string, error)
}

// counterRouteFault returns the standing fault of the counter behind this installation's
// ONLINE_COUNTER route: listed only while the route still points at the faulted channel.
func (a *App) counterRouteFault(guildRowID int64, routes []repository.ChannelRoute) (RouteFaultInfo, bool) {
	channelID := ""
	for _, rt := range routes {
		if rt.RouteKey == routeRepairCounterRoute {
			channelID = rt.ChannelID
		}
	}
	if channelID == "" {
		return RouteFaultInfo{}, false
	}
	counter, _ := a.counterForGuild(guildRowID)
	if counter == nil {
		return RouteFaultInfo{}, false
	}
	h := counter.Health()
	if h.State != "CONFIG_FAULT" || h.FaultClass == "" || h.FaultChannelID != channelID {
		return RouteFaultInfo{}, false
	}
	info := RouteFaultInfo{RouteKey: routeRepairCounterRoute, ChannelID: channelID, Class: h.FaultClass, Reason: h.FaultReason,
		Since: rfc3339OrEmpty(h.FaultAt), LastAttemptAt: rfc3339OrEmpty(h.LastAttemptAt),
		PermittedAction: counterPermittedAction(h.FaultClass), SharedWith: routesSharingChannel(routes, channelID, routeRepairCounterRoute)}
	if h.NextProbeAt != nil {
		info.NextRetryAt = rfc3339OrEmpty(*h.NextProbeAt)
	}
	// Only a verified name on THIS channel says how old the number shown there is: the counter's
	// last success may have been on the channel it showed before.
	if h.ChannelID == channelID && h.VerifiedAt != nil {
		info.LastSuccessAt = rfc3339OrEmpty(*h.VerifiedAt)
	}
	return info, true
}

func counterPermittedAction(class string) string {
	switch class {
	case discord.CounterFaultMissingPermissions:
		return RepairGrantThenRetry
	case discord.CounterFaultUnknownChannel, discord.CounterFaultNotOwned, discord.CounterFaultWrongType:
		return RepairReassignChannel
	}
	return RepairInvestigate
}

// planCounterTarget fills in the blockers of an ONLINE_COUNTER repair whose target is a channel
// of this guild. It reads Discord and changes nothing.
func (a *App) planCounterTarget(plan *RouteRepairResponse, guildID string, target discord.RawGuildChannel, currentChannelID string) {
	plan.NewChannelName = target.Name
	if target.Type != discordgo.ChannelTypeGuildVoice {
		plan.Blockers = append(plan.Blockers, RepairBlockWrongChannelType)
		return
	}
	if target.ID != currentChannelID && !discord.IsOnlineCounterName(target.Name) {
		plan.Blockers = append(plan.Blockers, RepairBlockNotCounterChannel)
		return
	}
	checker, ok := a.saasDiscordVerifier.(counterChannelChecker)
	if !ok {
		return // no pre-check available: the counter's own probe is the answer (faultStanding)
	}
	missing, err := checker.CounterChannelMissing(guildID, target.ID)
	switch {
	case err != nil:
		plan.Blockers = append(plan.Blockers, RepairBlockChannelNotVisible)
	case len(missing) > 0:
		plan.MissingPermissions = missing
		plan.Blockers = append(plan.Blockers, RepairBlockMissingPermission)
	}
}
