package discord

import (
	"errors"

	"github.com/bwmarrin/discordgo"
)

// CounterChannelMissing reports which permissions Champion lacks to keep the online-players
// voice counter on channelID of guildID: it must see the channel, connect to it (Discord does
// not let a member manage a voice channel it cannot connect to) and manage it (a rename). It
// reads Discord and changes nothing. An error means the question could not be answered.
func (c *Client) CounterChannelMissing(guildID, channelID string) ([]string, error) {
	if c == nil || c.session == nil || guildID == "" || channelID == "" {
		return nil, errors.New("discord session unavailable")
	}
	channel, err := c.session.Channel(channelID)
	if err != nil {
		return nil, err
	}
	if channel == nil || channel.GuildID != guildID {
		return nil, errors.New("channel is not in this server")
	}
	guild, err := c.session.Guild(guildID)
	if err != nil {
		return nil, err
	}
	botID := c.BotID()
	if botID == "" {
		return nil, errors.New("bot identity unavailable")
	}
	roles, err := c.botGuildRoles(guildID, botID)
	if err != nil {
		return nil, err
	}
	return counterChannelMissing(memberChannelPermissions(guild, channel, botID, roles)), nil
}

// counterChannelMissing names the permissions absent from perms that the voice counter needs.
func counterChannelMissing(perms int64) []string {
	var missing []string
	if perms&discordgo.PermissionViewChannel == 0 {
		missing = append(missing, "View Channel")
	}
	if perms&discordgo.PermissionVoiceConnect == 0 {
		missing = append(missing, "Connect")
	}
	if perms&discordgo.PermissionManageChannels == 0 {
		missing = append(missing, "Manage Channels")
	}
	return missing
}
