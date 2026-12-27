package discord

import (
	"fmt"

	"github.com/bwmarrin/discordgo"
)

// RawGuildChannel is an unfiltered channel or category discovered in a
// guild - used only for the SaaS Step 5 one-click auto-setup's own
// category/name matching (internal/app/saas_api_channels.go), never
// returned to a customer directly. See GuildChannelInfo/ListGuildChannels
// for the customer-facing, permission-filtered equivalent.
type RawGuildChannel struct {
	ID       string
	Name     string
	Type     discordgo.ChannelType
	ParentID string
	// Private records an explicit @everyone VIEW_CHANNEL deny on a category.
	Private bool
	// PublicViewOverride detects an explicit @everyone VIEW_CHANNEL allow.
	PublicViewOverride bool
}

// ListAllGuildChannels returns every channel of guildID, including
// categories, unfiltered by the bot's view permission - the raw list
// auto-setup's category/name-based recovery matching needs (section 4).
// Same state-cache-first, single-REST-fallback sourcing as
// ListGuildChannels.
func (c *Client) ListAllGuildChannels(guildID string) ([]RawGuildChannel, error) {
	if c == nil || c.session == nil {
		return nil, fmt.Errorf("discord session not initialized")
	}
	if guildID == "" {
		return nil, fmt.Errorf("guild id is required")
	}

	guild, err := c.resolveGuild(guildID)
	if err != nil {
		return nil, fmt.Errorf("fetch guild: %w", err)
	}
	channels, err := c.resolveGuildChannels(guildID, guild)
	if err != nil {
		return nil, fmt.Errorf("fetch guild channels: %w", err)
	}

	return rawGuildChannels(guildID, channels), nil
}

// rawGuildChannels converts Discord's channels of guildID to RawGuildChannel.
func rawGuildChannels(guildID string, channels []*discordgo.Channel) []RawGuildChannel {
	out := make([]RawGuildChannel, 0, len(channels))
	for _, ch := range channels {
		if ch == nil {
			continue
		}
		private, publicAllow := false, false
		for _, overwrite := range ch.PermissionOverwrites {
			if overwrite.ID == guildID && overwrite.Type == discordgo.PermissionOverwriteTypeRole {
				private = overwrite.Deny&discordgo.PermissionViewChannel != 0
				publicAllow = overwrite.Allow&discordgo.PermissionViewChannel != 0
			}
		}
		out = append(out, RawGuildChannel{ID: ch.ID, Name: ch.Name, Type: ch.Type, ParentID: ch.ParentID, Private: private, PublicViewOverride: publicAllow})
	}
	return out
}

// GuildPermissions returns the bot's own base role permissions in guildID -
// no channel overwrites, since this gates guild-level actions like category/
// channel creation where no target channel exists yet. State-cache-first,
// single-REST-fallback, same as ListGuildChannels.
func (c *Client) GuildPermissions(guildID string) (int64, error) {
	if c == nil || c.session == nil {
		return 0, fmt.Errorf("discord session not initialized")
	}
	if guildID == "" {
		return 0, fmt.Errorf("guild id is required")
	}

	guild, err := c.resolveGuild(guildID)
	if err != nil {
		return 0, fmt.Errorf("fetch guild: %w", err)
	}
	botID := c.BotID()
	if botID != "" && botID == guild.OwnerID {
		return discordgo.PermissionAll, nil
	}
	memberRoles, err := c.botGuildRoles(guildID, botID)
	if err != nil {
		return 0, fmt.Errorf("resolve bot guild membership: %w", err)
	}

	var perms int64
	for _, role := range guild.Roles {
		if role.ID == guild.ID {
			perms |= role.Permissions
			break
		}
	}
	for _, role := range guild.Roles {
		for _, roleID := range memberRoles {
			if role.ID == roleID {
				perms |= role.Permissions
				break
			}
		}
	}
	if perms&discordgo.PermissionAdministrator == discordgo.PermissionAdministrator {
		perms |= discordgo.PermissionAll
	}
	return perms, nil
}

// CreateGuildCategory creates a new category channel named name in guildID -
// the "CHAMPION KILLFEED" default category (section 1). Callers must verify
// PermissionManageChannels via GuildPermissions first; Discord's own error
// on a permission failure here is never surfaced raw to the customer (see
// saas_api_channels.go).
func (c *Client) CreateGuildCategory(guildID, name string) (*RawGuildChannel, error) {
	if c == nil || c.session == nil {
		return nil, fmt.Errorf("discord session not initialized")
	}
	ch, err := c.session.GuildChannelCreateComplex(guildID, discordgo.GuildChannelCreateData{
		Name: name,
		Type: discordgo.ChannelTypeGuildCategory,
	})
	if err != nil {
		return nil, fmt.Errorf("create guild category: %w", err)
	}
	return &RawGuildChannel{ID: ch.ID, Name: ch.Name, Type: ch.Type, ParentID: ch.ParentID}, nil
}

// CreateGuildTextChannel creates a new text channel named name in guildID,
// optionally nested under parentCategoryID (empty string means no parent).
func (c *Client) CreateGuildTextChannel(guildID, name, parentCategoryID string) (*RawGuildChannel, error) {
	if c == nil || c.session == nil {
		return nil, fmt.Errorf("discord session not initialized")
	}
	ch, err := c.session.GuildChannelCreateComplex(guildID, discordgo.GuildChannelCreateData{
		Name:     name,
		Type:     discordgo.ChannelTypeGuildText,
		ParentID: parentCategoryID,
	})
	if err != nil {
		return nil, fmt.Errorf("create guild text channel: %w", err)
	}
	return &RawGuildChannel{ID: ch.ID, Name: ch.Name, Type: ch.Type, ParentID: ch.ParentID}, nil
}

// CreatePrivateGuildCategory creates a category hidden from @everyone and
// visible to the bot itself - the staff category (admin logs). Text channels
// created under it without their own overwrites inherit this privacy.
func (c *Client) CreatePrivateGuildCategory(guildID, name string) (*RawGuildChannel, error) {
	if c == nil || c.session == nil {
		return nil, fmt.Errorf("discord session not initialized")
	}
	overwrites := []*discordgo.PermissionOverwrite{
		{ID: guildID, Type: discordgo.PermissionOverwriteTypeRole, Deny: discordgo.PermissionViewChannel},
	}
	if botID := c.BotID(); botID != "" {
		overwrites = append(overwrites, &discordgo.PermissionOverwrite{
			ID:    botID,
			Type:  discordgo.PermissionOverwriteTypeMember,
			Allow: discordgo.PermissionViewChannel | discordgo.PermissionSendMessages | discordgo.PermissionEmbedLinks | discordgo.PermissionReadMessageHistory,
		})
	}
	ch, err := c.session.GuildChannelCreateComplex(guildID, discordgo.GuildChannelCreateData{
		Name:                 name,
		Type:                 discordgo.ChannelTypeGuildCategory,
		PermissionOverwrites: overwrites,
	})
	if err != nil {
		return nil, fmt.Errorf("create private guild category: %w", err)
	}
	return &RawGuildChannel{ID: ch.ID, Name: ch.Name, Type: ch.Type, ParentID: ch.ParentID, Private: true}, nil
}

// SendChannelEmbed posts one embed to channelID - used for a managed
// channel's single starter card.
func (c *Client) SendChannelEmbed(channelID string, embed *discordgo.MessageEmbed) error {
	if c == nil || c.session == nil {
		return fmt.Errorf("discord session not initialized")
	}
	if _, err := c.session.ChannelMessageSendEmbed(channelID, embed); err != nil {
		return fmt.Errorf("send channel embed: %w", err)
	}
	return nil
}

// botMessageScanLimit bounds how many recent messages ChannelHasBotMessage
// reads: enough to find a panel or starter card in a quiet channel without
// paging through a busy feed.
const botMessageScanLimit = 50

// championWroteAny reports whether Champion wrote any of msgs: the bot's own account did, or a
// webhook the bot created did. A feed of a server with its own identity (name and avatar) is
// posted through such a webhook, and its author is then the webhook, not the bot. The channel's
// webhooks are listed only when no message is the bot's own and at least one came from a
// webhook; a webhook somebody else made is not counted, whatever it is called (ownedWebhook).
func championWroteAny(msgs []*discordgo.Message, botID string, listHooks func() ([]*discordgo.Webhook, error)) (bool, error) {
	fromHook := map[string]bool{}
	for _, m := range msgs {
		if m == nil {
			continue
		}
		if m.WebhookID != "" {
			fromHook[m.WebhookID] = true
			continue
		}
		if m.Author != nil && m.Author.ID == botID {
			return true, nil
		}
	}
	if len(fromHook) == 0 || listHooks == nil {
		return false, nil
	}
	hooks, err := listHooks()
	if err != nil {
		return false, fmt.Errorf("list channel webhooks: %w", err)
	}
	for _, h := range hooks {
		if h != nil && fromHook[h.ID] && ownedWebhook(h, botID) {
			return true, nil
		}
	}
	return false, nil
}

// ChannelHasBotMessage reports whether any of channelID's most recent
// messages was posted by Champion (as the bot or under a server's own feed
// identity) - the "visible Champion content" check.
func (c *Client) ChannelHasBotMessage(channelID string) (bool, error) {
	if c == nil || c.session == nil {
		return false, fmt.Errorf("discord session not initialized")
	}
	botID := c.BotID()
	if botID == "" {
		return false, fmt.Errorf("bot identity unavailable")
	}
	msgs, err := c.session.ChannelMessages(channelID, botMessageScanLimit, "", "", "")
	if err != nil {
		return false, fmt.Errorf("read channel messages: %w", err)
	}
	return championWroteAny(msgs, botID, func() ([]*discordgo.Webhook, error) {
		return c.session.ChannelWebhooks(channelID)
	})
}

// CreateGuildVoiceCounter creates the display-only online-players voice
// channel: everyone can see it, nobody can connect or speak, and the bot can
// view and rename it (the same overwrites the legacy counter used).
func (c *Client) CreateGuildVoiceCounter(guildID, name, parentCategoryID string) (*RawGuildChannel, error) {
	if c == nil || c.session == nil {
		return nil, fmt.Errorf("discord session not initialized")
	}
	overwrites := []*discordgo.PermissionOverwrite{{
		ID: guildID, Type: discordgo.PermissionOverwriteTypeRole,
		Allow: discordgo.PermissionViewChannel,
		Deny:  discordgo.PermissionVoiceConnect | discordgo.PermissionVoiceSpeak,
	}}
	if botID := c.BotID(); botID != "" {
		overwrites = append(overwrites, &discordgo.PermissionOverwrite{
			ID: botID, Type: discordgo.PermissionOverwriteTypeMember,
			Allow: discordgo.PermissionViewChannel | discordgo.PermissionManageChannels,
		})
	}
	ch, err := c.session.GuildChannelCreateComplex(guildID, discordgo.GuildChannelCreateData{
		Name: name, Type: discordgo.ChannelTypeGuildVoice, ParentID: parentCategoryID, PermissionOverwrites: overwrites,
	})
	if err != nil {
		return nil, fmt.Errorf("create voice counter: %w", err)
	}
	return &RawGuildChannel{ID: ch.ID, Name: ch.Name, Type: ch.Type, ParentID: ch.ParentID}, nil
}

// panelBotPermissions is what Champion needs in a channel it keeps a panel in.
const panelBotPermissions = discordgo.PermissionViewChannel | discordgo.PermissionSendMessages | discordgo.PermissionEmbedLinks | discordgo.PermissionReadMessageHistory

// panelOverwrites are the permission overwrites of a new read-only panel channel: the category's
// own (so a category only some roles can see stays that way), with members' messages and threads
// switched off and Champion's own access added. Discord lets a role or member that is allowed to
// write win over an @everyone that is not, so what the category allows them is taken out too.
// Buttons and menus need no permission to press, so a read-only channel stays usable.
func panelOverwrites(parent []*discordgo.PermissionOverwrite, guildID, botID string) []*discordgo.PermissionOverwrite {
	const talk = discordgo.PermissionSendMessages | discordgo.PermissionCreatePublicThreads | discordgo.PermissionCreatePrivateThreads | discordgo.PermissionSendMessagesInThreads
	out := make([]*discordgo.PermissionOverwrite, 0, len(parent)+2)
	for _, o := range parent {
		if o != nil {
			c := *o
			c.Allow &^= talk
			out = append(out, &c)
		}
	}
	at := func(id string, kind discordgo.PermissionOverwriteType) *discordgo.PermissionOverwrite {
		for _, o := range out {
			if o.ID == id && o.Type == kind {
				return o
			}
		}
		o := &discordgo.PermissionOverwrite{ID: id, Type: kind}
		out = append(out, o)
		return o
	}
	everyone := at(guildID, discordgo.PermissionOverwriteTypeRole)
	everyone.Deny |= talk
	if botID != "" {
		bot := at(botID, discordgo.PermissionOverwriteTypeMember)
		bot.Allow |= panelBotPermissions
		bot.Deny &^= panelBotPermissions
	}
	return out
}

// CreateGuildPanelChannel creates a text channel members can read and press buttons in but not
// write in, under parentCategoryID.
func (c *Client) CreateGuildPanelChannel(guildID, name, topic, parentCategoryID string) (*RawGuildChannel, error) {
	if c == nil || c.session == nil {
		return nil, fmt.Errorf("discord session not initialized")
	}
	var parent []*discordgo.PermissionOverwrite
	if parentCategoryID != "" {
		category, err := c.session.Channel(parentCategoryID)
		if err != nil {
			// Without the category's permissions the new channel could be open to people the
			// category is closed to.
			return nil, fmt.Errorf("read panel category: %w", err)
		}
		parent = category.PermissionOverwrites
	}
	ch, err := c.session.GuildChannelCreateComplex(guildID, discordgo.GuildChannelCreateData{
		Name: name, Type: discordgo.ChannelTypeGuildText, Topic: topic, ParentID: parentCategoryID,
		PermissionOverwrites: panelOverwrites(parent, guildID, c.BotID()),
	})
	if err != nil {
		return nil, fmt.Errorf("create panel channel: %w", err)
	}
	return &RawGuildChannel{ID: ch.ID, Name: ch.Name, Type: ch.Type, ParentID: ch.ParentID}, nil
}

// GrantBotChannelAccess gives Champion itself the permissions a panel needs in channelID. Only
// Champion's own overwrite is written; every other role's and member's stays as it is.
func (c *Client) GrantBotChannelAccess(channelID string) error {
	if c == nil || c.session == nil {
		return fmt.Errorf("discord session not initialized")
	}
	botID := c.BotID()
	if botID == "" {
		return fmt.Errorf("bot identity unavailable")
	}
	ch, err := c.session.Channel(channelID)
	if err != nil {
		return fmt.Errorf("read channel: %w", err)
	}
	var allow, deny int64
	for _, o := range ch.PermissionOverwrites {
		if o != nil && o.ID == botID && o.Type == discordgo.PermissionOverwriteTypeMember {
			allow, deny = o.Allow, o.Deny
		}
	}
	if err := c.session.ChannelPermissionSet(channelID, botID, discordgo.PermissionOverwriteTypeMember, allow|panelBotPermissions, deny&^panelBotPermissions); err != nil {
		return fmt.Errorf("grant channel access: %w", err)
	}
	return nil
}

// DeleteGuildChannel deletes one channel or category. Only the explicit,
// customer-confirmed retired-channel cleanup calls it, and only for channels
// Champion has proven it owns.
func (c *Client) DeleteGuildChannel(channelID string) error {
	if c == nil || c.session == nil {
		return fmt.Errorf("discord session not initialized")
	}
	if _, err := c.session.ChannelDelete(channelID); err != nil {
		return fmt.Errorf("delete channel: %w", err)
	}
	return nil
}
