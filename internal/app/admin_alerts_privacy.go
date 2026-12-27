package app

import (
	"context"
	"log/slog"
	"sort"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/permissions"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// ADMIN_ALERTS is staff-only (Phase 2.2, section 2). One policy, asked in every place a channel
// can become, or be used as, the staff alerts destination:
//
//   - the repair preview and its confirmation (saas_api_route_repair.go),
//   - a direct route save (PUT .../channel-routes),
//   - the Champion layout: one-click setup, Repair Champion Discord Layout and Discord /setup
//     (saas_channel_layout.go),
//   - every send: the alert publisher, the server-down card, tournament staff pings and platform
//     broadcasts (adminAlertsSendGate).
//
// The answer is discord.StaffAudience. Anything but STAFF_ONLY refuses: no confirmation token,
// no route written, nothing posted, and no other channel used instead. Staff is the server
// owner, Champion, a role Discord gives Administrator or Manage Server, and a role the owner
// mapped on the Staff page at MODERATOR or above (the level that already reads intrusion and
// zone data). Nothing else is ever treated as staff, and no role is created or granted here.
//
// Phase 2.3, section 1: "Champion" is Champion's own account (added to the channel by name) and
// its own integration role as Discord's role tags prove it. A role is not staff because Champion
// holds it; when the tags cannot be read the answer is CHAMPION_ROLE_UNVERIFIED and the content
// is held (internal/discord/staff_audience.go).

// alertsStaffFloor is the lowest Staff-page level whose role may read staff alerts.
const alertsStaffFloor = permissions.LevelModerator

// staffAudienceChecker is the Discord side of the question; *discord.Client implements it.
type staffAudienceChecker interface {
	StaffOnlyAudience(ctx context.Context, guildID, channelID string, approved map[string]bool, fresh bool) discord.StaffAudience
}

// audienceChecker returns who answers the question in this process: the SaaS API's Discord
// surface when it can (tests replace it there), else the bot's own client.
func (a *App) audienceChecker() staffAudienceChecker {
	if a.saasDiscordVerifier != nil {
		if c, ok := a.saasDiscordVerifier.(staffAudienceChecker); ok {
			return c
		}
	}
	if a.Discord != nil {
		return a.Discord
	}
	return nil
}

func approvedStaffRoleSet(rows []permissionLevelRow) map[string]bool {
	out := map[string]bool{}
	for _, row := range rows {
		if level, ok := permissions.ParseLevel(row.level); ok && level >= alertsStaffFloor && row.roleID != "" {
			out[row.roleID] = true
		}
	}
	return out
}

type permissionLevelRow struct{ roleID, level string }

// alertsAudience asks who can read channelID of the Discord server guildSnowflake, judged by
// the staff roles in approved. A failed read of the Staff-page mapping (rolesErr) never widens
// the answer: the check runs with no mapped role, and a refusal then says the mapping was the
// thing that could not be read.
func (a *App) alertsAudience(ctx context.Context, guildSnowflake, channelID string, approved map[string]bool, rolesErr error, fresh bool) discord.StaffAudience {
	checker := a.audienceChecker()
	if checker == nil {
		return discord.StaffAudience{State: discord.StaffAudienceUnverified, Reason: discord.AudienceCheckUnavailable}
	}
	if rolesErr != nil {
		approved = nil
	}
	verdict := checker.StaffOnlyAudience(ctx, guildSnowflake, channelID, approved, fresh)
	if rolesErr != nil && !verdict.StaffOnly() {
		return discord.StaffAudience{State: discord.StaffAudienceUnverified, Reason: discord.AudienceStaffRolesUnavailable}
	}
	return verdict
}

// alertsAudienceForInstallation is alertsAudience for a channel of one installation. fresh is
// true wherever an owner is choosing or confirming a channel (the answer must be Discord's, now)
// and false for the read-only diagnosis, which may use the gateway state.
func (a *App) alertsAudienceForInstallation(ctx context.Context, installationID int64, guildSnowflake, channelID string, fresh bool) discord.StaffAudience {
	var rows []permissionLevelRow
	var rolesErr error
	if a.Permissions != nil {
		mapped, err := a.Permissions.List(ctx, installationID)
		rolesErr = err
		for _, m := range mapped {
			rows = append(rows, permissionLevelRow{m.DiscordRoleID, m.Level})
		}
	}
	return a.alertsAudience(ctx, guildSnowflake, channelID, approvedStaffRoleSet(rows), rolesErr, fresh)
}

// withAlertsAudienceFault adds, to a manager's route diagnosis, a staff alerts channel that is
// not staff-only even though no alert has been held there yet: an existing mapping made before
// the rule, or a channel opened to players since. It asks the gateway state only and changes
// nothing; a hold or delivery fault already listed for the route is left as it is.
func (a *App) withAlertsAudienceFault(ctx context.Context, installationID int64, guildSnowflake string, routes []repository.ChannelRoute, faults []RouteFaultInfo) []RouteFaultInfo {
	channelID := ""
	for _, rt := range routes {
		if rt.RouteKey == routeRepairAlertsRoute {
			channelID = rt.ChannelID
		}
	}
	if channelID == "" {
		return faults
	}
	for _, f := range faults {
		if f.RouteKey == routeRepairAlertsRoute {
			return faults
		}
	}
	verdict := a.alertsAudienceForInstallation(ctx, installationID, guildSnowflake, channelID, false)
	if verdict.StaffOnly() {
		return faults
	}
	faults = append(faults, RouteFaultInfo{RouteKey: routeRepairAlertsRoute, ChannelID: channelID, Class: discord.AlertHoldClass, Reason: verdict.Reason,
		PermittedAction: RepairRestrictThenRetry, SharedWith: routesSharingChannel(routes, channelID, routeRepairAlertsRoute)})
	sort.SliceStable(faults, func(i, j int) bool {
		if faults[i].RouteKey != faults[j].RouteKey {
			return faults[i].RouteKey < faults[j].RouteKey
		}
		return faults[i].PanelKey < faults[j].PanelKey
	})
	return faults
}

// adminAlertsSendGate is the publisher's destination gate and the check of every other sender
// that posts to the ADMIN_ALERTS route. It is asked for each send, from the gateway state, so a
// channel opened to players after the route was saved stops receiving staff content with the
// next alert. It never returns a different channel.
func (a *App) adminAlertsSendGate(ctx context.Context, guildRowID, serverID int64, channelID string) discord.StaffAudience {
	if a.alertsSendGateOverride != nil {
		return a.alertsSendGateOverride(ctx, guildRowID, serverID, channelID)
	}
	if a.Guilds == nil {
		return discord.StaffAudience{State: discord.StaffAudienceUnverified, Reason: discord.AudienceCheckUnavailable}
	}
	opCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	guild, err := a.Guilds.GetGuildByID(opCtx, guildRowID)
	if err != nil || guild == nil || guild.DiscordGuildID == "" {
		return discord.StaffAudience{State: discord.StaffAudienceUnverified, Reason: discord.AudienceGuildLookupFailed}
	}
	var rows []permissionLevelRow
	var rolesErr error
	if a.Permissions != nil {
		mapped, err := a.Permissions.RoleLevelsForGuildServer(opCtx, guildRowID, serverID)
		rolesErr = err
		for _, m := range mapped {
			rows = append(rows, permissionLevelRow{m.DiscordRoleID, m.Level})
		}
	}
	return a.alertsAudience(opCtx, guild.DiscordGuildID, channelID, approvedStaffRoleSet(rows), rolesErr, false)
}

// adminAlertsChannelAllowed is adminAlertsSendGate for a sender outside the publisher. A refusal
// is logged once per caller's send with the reason and without any content.
func (a *App) adminAlertsChannelAllowed(ctx context.Context, component string, guildRowID, serverID int64, channelID string) bool {
	verdict := a.adminAlertsSendGate(ctx, guildRowID, serverID, channelID)
	if verdict.StaffOnly() {
		return true
	}
	slog.Warn("component="+component, "event", "admin_alert_held_not_staff_only", "server_id", serverID, "guild_id", guildRowID, "channel_id", channelID,
		"audience", verdict.State, "reason", verdict.Reason)
	return false
}

// alertsAudienceBlocker is the repair blocker for a staff alerts channel that failed the check.
func alertsAudienceBlocker(v discord.StaffAudience) string {
	if v.State == discord.StaffAudienceNotStaffOnly {
		return RepairBlockAlertsNotStaffOnly
	}
	return RepairBlockAlertsUnverified
}

// alertsAudienceSentence explains a refusal to the manager who asked: what is wrong and what
// makes a channel acceptable. It names roles (the manager's own server) and never a member.
func alertsAudienceSentence(v discord.StaffAudience) string {
	fix := " Choose a channel that only your staff can see: hide it from @everyone and allow only roles that are Administrator or Manage Server in Discord, or that you mapped as Moderator or above on the Staff page."
	switch v.Reason {
	case discord.AudienceEveryoneCanView:
		return "Everyone in your Discord can see that channel." + fix
	case discord.AudienceEveryoneAdministrator:
		return "Every member of your Discord is an Administrator, so every channel is visible to everyone." + fix
	case discord.AudienceRoleCanView:
		return "A role that is not a staff role can see that channel." + fix + " A role does not become a staff role because Champion has it: to let Champion in, add Champion to the channel by name."
	case discord.AudienceBotRoleUnverified:
		return "That channel is open to a Discord role Champion holds, and Discord could not confirm right now that the role is Champion's own. Nothing was changed. Try again in a moment, or add Champion to the channel by name (the member, not a role) and remove that role from the channel."
	case discord.AudienceMemberCanView:
		return "A member who holds no staff role was added to that channel by name." + fix
	case discord.AudienceMemberUnverified:
		return "A member was added to that channel by name and Champion could not check their roles." + fix
	case discord.AudienceStaffRolesUnavailable:
		return "Champion could not read your Staff page roles, so it cannot confirm who may see that channel. Nothing was changed; try again in a moment."
	case discord.AudienceNotTextChannel, discord.AudienceChannelNotInGuild:
		return "That is not a text channel of this Discord server."
	}
	return "Champion could not confirm with Discord who can see that channel, so it is not used for staff alerts. Nothing was changed; try again in a moment."
}
