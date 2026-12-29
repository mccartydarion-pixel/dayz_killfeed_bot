package discord

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/linking"
	"github.com/yourname/dayz-killfeed/internal/presentation"
)

// VerifiedRoleAssigner adds the guild's configured @Verified role to a member
// once their /link request completes (either the ADM disconnect/reconnect
// challenge or an admin's manual approval). Unlike auto-created channels, the
// role is admin-supplied (/setup verified-role) rather than bot-created:
// a bot-created role would need correct hierarchy position to actually be
// assignable, which is a common failure mode best left to an admin who
// controls role order.
type VerifiedRoleAssigner struct {
	client *Client
	store  SetupStore
	// discordGuild resolves a guild row to its Discord guild ID: links are verified in every
	// customer guild, and each has its own Verified role.
	discordGuild func(ctx context.Context, guildRowID int64) (string, error)
}

// NewVerifiedRoleAssigner creates an assigner reading each guild's role from the setup store.
func NewVerifiedRoleAssigner(client *Client, store SetupStore, discordGuild func(ctx context.Context, guildRowID int64) (string, error)) *VerifiedRoleAssigner {
	return &VerifiedRoleAssigner{client: client, store: store, discordGuild: discordGuild}
}

// AssignVerifiedRole adds the configured verified role to discordUserID. If no
// role is configured, this returns a clear error but callers must treat that
// as non-fatal - a guild without a role set up still gets a verified link.
func (a *VerifiedRoleAssigner) AssignVerifiedRole(ctx context.Context, guildRowID int64, discordUserID string) error {
	if a == nil || a.client == nil || a.client.Session() == nil {
		return fmt.Errorf("discord client not ready")
	}
	if a.store == nil || a.discordGuild == nil {
		return fmt.Errorf("verified role store not configured")
	}
	discordGuildID, err := a.discordGuild(ctx, guildRowID)
	if err != nil {
		return fmt.Errorf("resolve guild %d: %w", guildRowID, err)
	}
	if discordGuildID == "" {
		return fmt.Errorf("guild %d has no Discord server", guildRowID)
	}
	setup, err := a.store.Get(discordGuildID)
	if err != nil {
		return fmt.Errorf("load guild setup: %w", err)
	}
	if setup == nil || setup.VerifiedRoleID == "" {
		return fmt.Errorf("%w; run /setup verified-role", linking.ErrRoleNotConfigured)
	}
	if err := deliver("VERIFIED_ROLE", "", func() error {
		return a.client.Session().GuildMemberRoleAdd(discordGuildID, discordUserID, setup.VerifiedRoleID)
	}); err != nil {
		refused := verifiedRoleError(err)
		if errors.Is(refused, linking.ErrRoleNotAssignable) {
			// Discord answers a missing permission and a role above Champion's with the same code.
			// The server's roles tell them apart; the caller probes a refused role at most once
			// per interval, so this is asked as rarely.
			return &linking.RoleNotAssignableError{Reason: a.refusalReason(discordGuildID, setup.VerifiedRoleID), Err: refused}
		}
		return refused
	}
	return nil
}

// RemoveVerifiedRole takes the configured Verified role from discordUserID, whose link ended. No
// other role is touched.
func (a *VerifiedRoleAssigner) RemoveVerifiedRole(ctx context.Context, guildRowID int64, discordUserID string) error {
	role, err := a.ConfiguredVerifiedRole(ctx, guildRowID)
	if err != nil {
		return err
	}
	if role == "" {
		return linking.ErrRoleNotConfigured
	}
	if a.client == nil || a.client.Session() == nil {
		return fmt.Errorf("discord client not ready")
	}
	discordGuildID, err := a.discordGuild(ctx, guildRowID)
	if err != nil || discordGuildID == "" {
		return fmt.Errorf("resolve guild %d: %v", guildRowID, err)
	}
	if err := deliver("VERIFIED_ROLE", "", func() error {
		return a.client.Session().GuildMemberRoleRemove(discordGuildID, discordUserID, role)
	}); err != nil {
		return verifiedRoleError(err)
	}
	return nil
}

// refusalReason reads the server's roles and Champion's own to say why roleID was refused.
// "" when they cannot be read or do not explain it.
func (a *VerifiedRoleAssigner) refusalReason(discordGuildID, roleID string) string {
	botID := a.client.BotID()
	if botID == "" {
		return ""
	}
	roles, err := a.client.Session().GuildRoles(discordGuildID)
	if err != nil {
		return ""
	}
	member, err := a.client.Session().GuildMember(discordGuildID, botID)
	if err != nil || member == nil {
		return ""
	}
	return roleRefusalReason(roles, member.Roles, discordGuildID, roleID)
}

// roleRefusalReason explains a refused assignment of roleID by a member holding held.
func roleRefusalReason(roles []*discordgo.Role, held []string, discordGuildID, roleID string) string {
	mine := map[string]bool{discordGuildID: true} // @everyone has the server's id
	for _, id := range held {
		mine[id] = true
	}
	var target *discordgo.Role
	var permissions int64
	highest := 0
	for _, r := range roles {
		if r == nil {
			continue
		}
		if r.ID == roleID {
			target = r
		}
		if mine[r.ID] {
			permissions |= r.Permissions
			if r.Position > highest {
				highest = r.Position
			}
		}
	}
	switch {
	case target == nil:
		return ""
	case target.Managed || target.ID == discordGuildID:
		return linking.RoleReasonManaged
	case permissions&(discordgo.PermissionManageRoles|discordgo.PermissionAdministrator) == 0:
		return linking.RoleReasonMissingManageRoles
	case target.Position >= highest:
		return linking.RoleReasonAboveChampion
	}
	return ""
}

// verifiedRoleError names what a refused role assignment means. A member who left, a role that
// no longer exists and a role Champion may not assign are three different owner situations;
// anything else stays the plain error (retried per link). No other role is ever tried.
func verifiedRoleError(err error) error {
	var rest *discordgo.RESTError
	if errors.As(err, &rest) && rest.Message != nil {
		switch rest.Message.Code {
		case discordCodeUnknownMember:
			return fmt.Errorf("assign verified role: %w: %v", linking.ErrMemberNotInGuild, err)
		case discordgo.ErrCodeUnknownRole:
			return fmt.Errorf("assign verified role: %w; choose a role again with /setup verified-role: %v", linking.ErrRoleMissing, err)
		case discordgo.ErrCodeMissingPermissions, discordgo.ErrCodeMissingAccess:
			return fmt.Errorf("assign verified role: %w; it needs Manage Roles and a role above the Verified role: %v", linking.ErrRoleNotAssignable, err)
		}
	}
	return fmt.Errorf("assign verified role: %w", err)
}

// ConfiguredVerifiedRole is the Verified role configured for the Discord server of guildRowID
// ("" = none). It asks the setup store only, never Discord.
func (a *VerifiedRoleAssigner) ConfiguredVerifiedRole(ctx context.Context, guildRowID int64) (string, error) {
	if a == nil || a.store == nil || a.discordGuild == nil {
		return "", fmt.Errorf("verified role store not configured")
	}
	discordGuildID, err := a.discordGuild(ctx, guildRowID)
	if err != nil || discordGuildID == "" {
		return "", fmt.Errorf("resolve guild %d: %v", guildRowID, err)
	}
	setup, err := a.store.Get(discordGuildID)
	if err != nil {
		return "", fmt.Errorf("load guild setup: %w", err)
	}
	if setup == nil {
		return "", nil
	}
	return setup.VerifiedRoleID, nil
}

// SetLinkedNickname renames discordUserID to their gamertag in the Discord server of guildRowID.
// Discord refuses to rename the server owner and members whose top role is above Champion's;
// the error says so and the link stands.
func (a *VerifiedRoleAssigner) SetLinkedNickname(ctx context.Context, guildRowID int64, discordUserID, gamertag string) error {
	if a == nil || a.client == nil || a.client.Session() == nil || a.discordGuild == nil {
		return fmt.Errorf("discord client not ready")
	}
	nick := linkedNickname(gamertag)
	if nick == "" {
		return nil
	}
	discordGuildID, err := a.discordGuild(ctx, guildRowID)
	if err != nil || discordGuildID == "" {
		return fmt.Errorf("resolve guild %d: %v", guildRowID, err)
	}
	if err := deliver("LINK_NICKNAME", "", func() error {
		return a.client.Session().GuildMemberNickname(discordGuildID, discordUserID, nick)
	}); err != nil {
		var rest *discordgo.RESTError
		if errors.As(err, &rest) && rest.Message != nil && (rest.Message.Code == discordgo.ErrCodeMissingPermissions || rest.Message.Code == discordgo.ErrCodeMissingAccess) {
			return fmt.Errorf("set nickname: %w: %v", linking.ErrNicknameNotAllowed, err)
		}
		return fmt.Errorf("set nickname (needs Manage Nicknames, and Champion's role above the member's): %w", err)
	}
	return nil
}

// linkedNickname is a gamertag as a Discord nickname: trimmed, at most Discord's 32 characters.
func linkedNickname(gamertag string) string {
	r := []rune(strings.TrimSpace(gamertag))
	if len(r) > 32 {
		r = r[:32]
	}
	return string(r)
}

// discordCodeUnknownMember is Discord's "Unknown Member" (the user left the guild).
const discordCodeUnknownMember = 10007

func isUnknownMember(err error) bool {
	var restErr *discordgo.RESTError
	return errors.As(err, &restErr) && restErr.Message != nil && restErr.Message.Code == discordCodeUnknownMember
}

// NotifyVerified DMs the player that their link finished verifying. Link
// completion can happen from background ADM log processing (the disconnect/
// reconnect challenge) with no active Discord interaction to reply to, so a
// DM is the only way to reach the player at that point.
func (a *VerifiedRoleAssigner) NotifyVerified(ctx context.Context, discordUserID string, roleAssigned bool) error {
	if a == nil || a.client == nil || a.client.Session() == nil {
		return fmt.Errorf("discord client not ready")
	}
	channel, err := a.client.Session().UserChannelCreate(discordUserID)
	if err != nil {
		return fmt.Errorf("open DM channel: %w", err)
	}
	if err := deliver("VERIFICATION_DM", "", func() error {
		_, err := a.client.Session().ChannelMessageSendComplex(channel.ID, VerifiedMessage(roleAssigned, time.Now()))
		return err
	}); err != nil {
		return fmt.Errorf("send verification DM: %w", err)
	}
	return nil
}

// VerifiedMessage is the "your link is verified" DM: a success card, mentions disabled.
func VerifiedMessage(roleAssigned bool, at time.Time) *discordgo.MessageSend {
	body := "Your PlayStation account is now verified with Champion."
	if roleAssigned {
		body += " Your Verified role has been assigned."
	}
	return presentation.NoticeMessage(presentation.NoticeEmbed("✅ Verification complete", body, presentation.NoticeSuccess, at))
}
