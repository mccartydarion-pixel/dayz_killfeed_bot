package discord

import (
	"context"
	"sort"

	"github.com/bwmarrin/discordgo"
)

// Who can read a channel (Phase 2.2, section 2). ADMIN_ALERTS carries staff-only content, so its
// destination must be a channel only staff can see. This file answers that one question from
// Discord's own permission model and nothing else: the @everyone role, every role's base
// permissions, the channel's own overwrites (a channel synced with its category carries a copy
// of the category's overwrites; an unsynced child does not inherit anything) and member
// overwrites.
//
// Staff is never guessed from a name, a position, a "managed" flag or from who else holds a
// role. A role is staff when Discord itself gives it Administrator or Manage Server (the rule
// the C.A.S.E. staff channel already uses, case_staff_privacy.go) or when the owner mapped it on
// the Staff page (the caller passes those role ids). The server owner and Champion's own account
// may always read the channel.
//
// Phase 2.3, section 1: a role is NOT staff because Champion holds it. Champion's role list says
// what Champion may do in a channel (channels.go, managed_channels.go, counter_channel_check.go)
// and nothing about who else reads it: a colour role or a join role given to the bot and to
// players is an ordinary role. The one role of Champion's that is trusted is its own integration
// role, and only when Discord itself says so: the role is managed and its tags name this bot's
// user id (role tags, bot_id). Discord creates that role with the bot and gives it to nobody
// else. discordgo's Role type does not carry tags, so they are read with one bounded REST
// request (staff_audience_own_role.go), only when a channel's answer depends on it. When they
// cannot be read, such a role is judged like any other role and the answer is UNVERIFIED, never
// "staff only".

// Staff audience states.
const (
	// StaffAudienceStaffOnly: only staff can see the channel.
	StaffAudienceStaffOnly = "STAFF_ONLY"
	// StaffAudienceNotStaffOnly: someone who is not staff can see the channel.
	StaffAudienceNotStaffOnly = "NOT_STAFF_ONLY"
	// StaffAudienceUnverified: Discord could not be asked, or what it said does not settle the
	// question. Sensitive content is held exactly as for NOT_STAFF_ONLY.
	StaffAudienceUnverified = "UNVERIFIED"
)

// Staff audience reasons: finite, and none of them names a member or carries message text.
const (
	AudienceEveryoneCanView       = "EVERYONE_CAN_VIEW"         // @everyone has View Channel here
	AudienceEveryoneAdministrator = "EVERYONE_IS_ADMINISTRATOR" // @everyone holds Administrator
	AudienceRoleCanView           = "NON_STAFF_ROLE_CAN_VIEW"   // a role that is not staff can see it
	AudienceMemberCanView         = "NON_STAFF_MEMBER_CAN_VIEW" // a member who is not staff was added by name
	AudienceMemberUnverified      = "MEMBER_ACCESS_UNVERIFIED"  // a member was added by name and could not be checked
	AudienceChannelLookupFailed   = "CHANNEL_LOOKUP_FAILED"
	AudienceGuildLookupFailed     = "GUILD_LOOKUP_FAILED"
	AudienceChannelNotInGuild     = "CHANNEL_NOT_IN_THIS_SERVER"
	AudienceNotTextChannel        = "NOT_A_TEXT_CHANNEL"
	AudienceStaffRolesUnavailable = "STAFF_ROLES_UNAVAILABLE" // the Staff page mapping could not be read
	AudienceCheckUnavailable      = "CHECK_UNAVAILABLE"       // no Discord session to ask
	// AudienceBotRoleUnverified: the only reader that is not staff is a managed role Champion
	// holds, and Discord could not be asked whether that role is Champion's own integration role.
	// Recovery: add Champion to the channel by name, or try again.
	AudienceBotRoleUnverified = "CHAMPION_ROLE_UNVERIFIED"
)

// audienceMaxMemberChecks bounds the member lookups one evaluation may make; a channel with
// more members added by name than this is left unverified rather than half checked.
const audienceMaxMemberChecks = 10

// audienceMaxNamedRoles bounds the role names reported back to a manager.
const audienceMaxNamedRoles = 5

// StaffAudience is the answer for one channel.
type StaffAudience struct {
	State  string
	Reason string
	// Roles names the roles that are not staff and can see the channel (at most
	// audienceMaxNamedRoles), for the manager who has to fix it. Never logged.
	Roles []string
}

// StaffOnly reports whether sensitive staff content may be posted.
func (a StaffAudience) StaffOnly() bool { return a.State == StaffAudienceStaffOnly }

func audienceUnverified(reason string) StaffAudience {
	return StaffAudience{State: StaffAudienceUnverified, Reason: reason}
}

// StaffAudienceInput is everything one evaluation reads. Nothing in it is trusted beyond what
// its own comment says.
type StaffAudienceInput struct {
	Guild   *discordgo.Guild
	Channel *discordgo.Channel
	// BotID is Champion's own user id: a member overwrite for exactly this id is Champion.
	BotID string
	// BotRoles are the roles Champion holds. They approve nobody. They are read only to tell a
	// managed role that may be Champion's own (identity not proven: UNVERIFIED) from a managed
	// role of some other integration (not staff). BotRolesKnown is false when they could not be
	// read; every managed role may then be Champion's.
	BotRoles      []string
	BotRolesKnown bool
	// OwnRoles are the roles Discord's role tags attribute to this bot (tags.bot_id == BotID).
	// OwnRolesKnown is false when the tags were not read or could not be read.
	OwnRoles      map[string]bool
	OwnRolesKnown bool
	// Approved are the role ids the owner mapped as staff on the Staff page.
	Approved map[string]bool
	// MemberRoles returns the roles of a member added to the channel by name (nil, or an error,
	// leaves such a member unverified).
	MemberRoles func(userID string) ([]string, error)
}

// audienceStaffRole reports whether role is staff: Discord's own Administrator or Manage Server,
// a role the owner mapped on the Staff page, or Champion's own integration role as proven by
// Discord's role tags (own). A role Champion merely holds is not staff.
func audienceStaffRole(role *discordgo.Role, approved, own map[string]bool) bool {
	if role == nil {
		return false
	}
	if role.Permissions&(discordgo.PermissionAdministrator|discordgo.PermissionManageGuild) != 0 || approved[role.ID] {
		return true
	}
	return role.Managed && own[role.ID]
}

// EvaluateStaffAudience decides who can see channel from the guild's roles and the channel's
// own overwrites. approved are the role ids the owner mapped as staff; botRoles are the roles
// Champion holds, which approve nobody (see StaffAudienceInput.BotRoles); memberRoles returns
// the roles of a member added to the channel by name. Champion's own integration role is not
// known to this form: use EvaluateStaffAudienceInput or ResolveStaffAudience for that.
func EvaluateStaffAudience(guild *discordgo.Guild, channel *discordgo.Channel, botID string, botRoles []string, approved map[string]bool, memberRoles func(userID string) ([]string, error)) StaffAudience {
	return EvaluateStaffAudienceInput(StaffAudienceInput{Guild: guild, Channel: channel, BotID: botID, BotRoles: botRoles, BotRolesKnown: botRoles != nil,
		Approved: approved, MemberRoles: memberRoles})
}

// ResolveStaffAudience evaluates in and, only when the answer depends on whether a managed role
// Champion holds is Champion's own integration role, asks ownRoles once and evaluates again.
// ownRoles returns the role ids whose Discord tags name this bot, and false when that could not
// be established. It is not called for a channel whose answer does not depend on it.
func ResolveStaffAudience(in StaffAudienceInput, ownRoles func() (map[string]bool, bool)) StaffAudience {
	if in.MemberRoles != nil {
		// A second evaluation must not look the same members up again.
		type answer struct {
			roles []string
			err   error
		}
		seen, lookup := map[string]answer{}, in.MemberRoles
		in.MemberRoles = func(userID string) ([]string, error) {
			if a, ok := seen[userID]; ok {
				return a.roles, a.err
			}
			roles, err := lookup(userID)
			seen[userID] = answer{roles, err}
			return roles, err
		}
	}
	in.OwnRoles, in.OwnRolesKnown = nil, false
	verdict := EvaluateStaffAudienceInput(in)
	if verdict.Reason != AudienceBotRoleUnverified || ownRoles == nil {
		return verdict
	}
	own, known := ownRoles()
	if !known {
		return verdict
	}
	in.OwnRoles, in.OwnRolesKnown = own, true
	return EvaluateStaffAudienceInput(in)
}

// EvaluateStaffAudienceInput is the one rule. See StaffAudienceInput.
func EvaluateStaffAudienceInput(in StaffAudienceInput) StaffAudience {
	guild, channel, botID, approved, memberRoles := in.Guild, in.Channel, in.BotID, in.Approved, in.MemberRoles
	if guild == nil || guild.ID == "" {
		return audienceUnverified(AudienceGuildLookupFailed)
	}
	if channel == nil {
		return audienceUnverified(AudienceChannelLookupFailed)
	}
	if channel.GuildID != guild.ID {
		return audienceUnverified(AudienceChannelNotInGuild)
	}
	if channel.Type != discordgo.ChannelTypeGuildText && channel.Type != discordgo.ChannelTypeGuildNews {
		return audienceUnverified(AudienceNotTextChannel)
	}
	botHolds := make(map[string]bool, len(in.BotRoles))
	for _, id := range in.BotRoles {
		botHolds[id] = true
	}
	var own map[string]bool
	if in.OwnRolesKnown {
		own = in.OwnRoles
	}
	// mayBeOwn: a managed role whose identity was not established and that could be Champion's
	// own integration role. It is not staff; it only changes "not staff only" into "unverified"
	// when nothing else is wrong, so that the owner is told the right recovery.
	mayBeOwn := func(role *discordgo.Role) bool {
		return !in.OwnRolesKnown && role != nil && role.Managed && (botHolds[role.ID] || !in.BotRolesKnown)
	}
	var everyone *discordgo.Role
	roles := make(map[string]*discordgo.Role, len(guild.Roles))
	for _, role := range guild.Roles {
		if role == nil {
			continue
		}
		roles[role.ID] = role
		if role.ID == guild.ID {
			everyone = role
		}
	}
	if everyone == nil {
		// Without the @everyone role nothing can be said about what an ordinary member sees.
		return audienceUnverified(AudienceGuildLookupFailed)
	}
	if everyone.Permissions&discordgo.PermissionAdministrator != 0 {
		return StaffAudience{State: StaffAudienceNotStaffOnly, Reason: AudienceEveryoneAdministrator}
	}

	const view = int64(discordgo.PermissionViewChannel)
	var everyoneAllow, everyoneDeny int64
	roleOverwrite := map[string]*discordgo.PermissionOverwrite{}
	var memberAllows []string
	for _, ow := range channel.PermissionOverwrites {
		if ow == nil {
			continue
		}
		switch {
		case ow.Type == discordgo.PermissionOverwriteTypeRole && ow.ID == guild.ID:
			everyoneAllow, everyoneDeny = ow.Allow, ow.Deny
		case ow.Type == discordgo.PermissionOverwriteTypeRole:
			roleOverwrite[ow.ID] = ow
		case ow.Type == discordgo.PermissionOverwriteTypeMember && ow.Allow&view != 0:
			memberAllows = append(memberAllows, ow.ID)
		}
	}
	// What a member holding exactly the given base permissions sees after the @everyone overwrite.
	afterEveryone := func(base int64) bool {
		return ((base&^everyoneDeny)|everyoneAllow)&view != 0
	}
	if afterEveryone(everyone.Permissions) {
		return StaffAudience{State: StaffAudienceNotStaffOnly, Reason: AudienceEveryoneCanView}
	}

	// A member holding one role and nothing else: that role's base permissions on top of
	// @everyone's, then the @everyone overwrite, then the role's own. Checking each role alone is
	// complete: a second role can only add an allow (which is then judged for that role) or a deny.
	var open []string
	unproven := false
	for id, role := range roles {
		if id == guild.ID || audienceStaffRole(role, approved, own) {
			continue
		}
		can := afterEveryone(everyone.Permissions | role.Permissions)
		if ow := roleOverwrite[id]; ow != nil {
			if ow.Deny&view != 0 {
				can = false
			}
			if ow.Allow&view != 0 {
				can = true
			}
		}
		if !can {
			continue
		}
		if mayBeOwn(role) {
			unproven = true
			continue
		}
		open = append(open, role.Name)
	}
	// An allow for a role Discord no longer lists cannot be judged.
	for id, ow := range roleOverwrite {
		if roles[id] == nil && ow.Allow&view != 0 {
			return audienceUnverified(AudienceGuildLookupFailed)
		}
	}
	if len(open) > 0 {
		sort.Strings(open)
		if len(open) > audienceMaxNamedRoles {
			open = open[:audienceMaxNamedRoles]
		}
		return StaffAudience{State: StaffAudienceNotStaffOnly, Reason: AudienceRoleCanView, Roles: open}
	}

	// Members added by name. The owner and Champion's own account may always read; anyone else
	// must hold a staff role, and a member who cannot be looked up is not assumed to. Sharing a
	// role with Champion makes nobody staff.
	checks := 0
	for _, userID := range memberAllows {
		if (botID != "" && userID == botID) || (guild.OwnerID != "" && userID == guild.OwnerID) {
			continue
		}
		checks++
		if memberRoles == nil || checks > audienceMaxMemberChecks {
			return audienceUnverified(AudienceMemberUnverified)
		}
		held, err := memberRoles(userID)
		if err != nil {
			return audienceUnverified(AudienceMemberUnverified)
		}
		staff := false
		for _, id := range held {
			if audienceStaffRole(roles[id], approved, own) {
				staff = true
				break
			}
		}
		if !staff {
			return StaffAudience{State: StaffAudienceNotStaffOnly, Reason: AudienceMemberCanView}
		}
	}
	if unproven {
		return audienceUnverified(AudienceBotRoleUnverified)
	}
	return StaffAudience{State: StaffAudienceStaffOnly}
}

// StaffOnlyAudience asks Discord who can see channelID of guildID. fresh reads the channel, the
// guild and (when the answer depends on it) the role tags over REST (a preview, a confirmation,
// a save: the answer must not come from a cache); otherwise the gateway state is used while it is
// current and holds both, which costs no request and is what every single alert send asks.
// Members added by name are asked about over REST in both cases. No verdict is ever kept: each
// call judges again. An answer that cannot be established is UNVERIFIED, never "staff only".
// The requests of one call share ctx and audienceLookupTimeout.
func (c *Client) StaffOnlyAudience(ctx context.Context, guildID, channelID string, approved map[string]bool, fresh bool) StaffAudience {
	if c == nil || c.session == nil || guildID == "" || channelID == "" {
		return audienceUnverified(AudienceCheckUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return audienceUnverified(AudienceCheckUnavailable)
	}
	botID := c.BotID()
	if botID == "" {
		return audienceUnverified(AudienceCheckUnavailable)
	}
	ctx, cancel := context.WithTimeout(ctx, audienceLookupTimeout)
	defer cancel()
	var guild *discordgo.Guild
	var channel *discordgo.Channel
	if !fresh && c.gatewayCurrent() {
		guild, channel = c.stateAudienceCopy(guildID, channelID)
	}
	if channel == nil {
		fetched, err := c.session.Channel(channelID, audienceRequest(ctx)...)
		if err != nil || fetched == nil {
			return audienceUnverified(AudienceChannelLookupFailed)
		}
		channel = fetched
	}
	if guild == nil {
		fetched, err := c.session.Guild(guildID, audienceRequest(ctx)...)
		if err != nil || fetched == nil {
			return audienceUnverified(AudienceGuildLookupFailed)
		}
		guild = fetched
	}
	botRoles, err := c.audienceBotRoles(ctx, guildID, botID)
	return ResolveStaffAudience(StaffAudienceInput{
		Guild: guild, Channel: channel, BotID: botID, BotRoles: botRoles, BotRolesKnown: err == nil, Approved: approved,
		MemberRoles: func(userID string) ([]string, error) { return c.audienceMemberRoles(ctx, guildID, userID) },
	}, func() (map[string]bool, bool) { return c.championOwnRoles(ctx, guildID, botID, fresh) })
}

// stateAudienceCopy copies what the evaluation reads out of the gateway state, under the
// state's lock: the state mutates those slices in place when Discord sends an update.
func (c *Client) stateAudienceCopy(guildID, channelID string) (*discordgo.Guild, *discordgo.Channel) {
	state := c.session.State
	state.RLock()
	defer state.RUnlock()
	var guild *discordgo.Guild
	for _, g := range state.Guilds {
		if g != nil && g.ID == guildID {
			guild = g
			break
		}
	}
	if guild == nil || len(guild.Roles) == 0 {
		return nil, nil
	}
	guildCopy := &discordgo.Guild{ID: guild.ID, OwnerID: guild.OwnerID, Roles: make([]*discordgo.Role, 0, len(guild.Roles))}
	for _, role := range guild.Roles {
		if role != nil {
			r := *role
			guildCopy.Roles = append(guildCopy.Roles, &r)
		}
	}
	for _, ch := range guild.Channels {
		if ch == nil || ch.ID != channelID {
			continue
		}
		channelCopy := &discordgo.Channel{ID: ch.ID, GuildID: guild.ID, Type: ch.Type, ParentID: ch.ParentID, Name: ch.Name}
		for _, ow := range ch.PermissionOverwrites {
			if ow != nil {
				o := *ow
				channelCopy.PermissionOverwrites = append(channelCopy.PermissionOverwrites, &o)
			}
		}
		return guildCopy, channelCopy
	}
	return guildCopy, nil
}
