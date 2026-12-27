package discord

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"

	"github.com/bwmarrin/discordgo"
)

// Channels a Discord server itself points at. The retired-channel cleanup never deletes one: the
// rules and community-updates channels are required while Community is on (Discord refuses the
// delete with code 50074), and the others are in use by a server setting. Protection is read from
// the guild object's own channel references, never from a channel's name.
const (
	ProtectedRulesChannel         = "RULES"          // rules_channel_id
	ProtectedPublicUpdatesChannel = "PUBLIC_UPDATES" // public_updates_channel_id
	ProtectedSafetyAlertsChannel  = "SAFETY_ALERTS"  // safety_alerts_channel_id
	ProtectedSystemChannel        = "SYSTEM"         // system_channel_id
	ProtectedWidgetChannel        = "WIDGET"         // widget_channel_id
	ProtectedAFKChannel           = "AFK"            // afk_channel_id
	// ProtectedCommunityRequired is Discord's own refusal (code 50074) for a channel the guild
	// object did not show as referenced when it was read.
	ProtectedCommunityRequired = "COMMUNITY_REQUIRED"
)

// guildChannelReferences is the part of Discord's guild object that names channels. It is decoded
// from the raw response because discordgo v0.29.0's Guild has no safety_alerts_channel_id.
type guildChannelReferences struct {
	ID                     string  `json:"id"`
	RulesChannelID         *string `json:"rules_channel_id"`
	PublicUpdatesChannelID *string `json:"public_updates_channel_id"`
	SafetyAlertsChannelID  *string `json:"safety_alerts_channel_id"`
	SystemChannelID        *string `json:"system_channel_id"`
	WidgetChannelID        *string `json:"widget_channel_id"`
	AfkChannelID           *string `json:"afk_channel_id"`
}

// protectedChannelsFromGuild decodes a guild object into channel ID -> the settings that point at
// it. A body that is not the asked guild's object is an error: nothing can be concluded from it.
func protectedChannelsFromGuild(guildID string, body []byte) (map[string][]string, error) {
	var refs guildChannelReferences
	if err := json.Unmarshal(body, &refs); err != nil {
		return nil, fmt.Errorf("decode guild: %w", err)
	}
	if refs.ID == "" || refs.ID != guildID {
		return nil, fmt.Errorf("guild response does not describe guild %s", guildID)
	}
	out := map[string][]string{}
	add := func(id *string, why string) {
		if id != nil && *id != "" {
			out[*id] = append(out[*id], why)
		}
	}
	add(refs.RulesChannelID, ProtectedRulesChannel)
	add(refs.PublicUpdatesChannelID, ProtectedPublicUpdatesChannel)
	add(refs.SafetyAlertsChannelID, ProtectedSafetyAlertsChannel)
	add(refs.SystemChannelID, ProtectedSystemChannel)
	add(refs.WidgetChannelID, ProtectedWidgetChannel)
	add(refs.AfkChannelID, ProtectedAFKChannel)
	for id := range out {
		sort.Strings(out[id])
	}
	return out, nil
}

// GuildProtectedChannels returns the channels guildID's own settings point at, by channel ID. It
// always asks Discord (one GET of the guild, never the state cache) and changes nothing. An error
// means protection is unknown, never that no channel is protected.
func (c *Client) GuildProtectedChannels(guildID string) (map[string][]string, error) {
	if c == nil || c.session == nil {
		return nil, fmt.Errorf("discord session not initialized")
	}
	if guildID == "" {
		return nil, fmt.Errorf("guild id is required")
	}
	endpoint := discordgo.EndpointGuild(guildID)
	body, err := c.session.RequestWithBucketID(http.MethodGet, endpoint, nil, endpoint)
	if err != nil {
		return nil, fmt.Errorf("fetch guild: %w", err)
	}
	return protectedChannelsFromGuild(guildID, body)
}

// ListAllGuildChannelsFresh is ListAllGuildChannels read from Discord itself (one REST call),
// bypassing the state cache: the listing a deletion is rechecked against.
func (c *Client) ListAllGuildChannelsFresh(guildID string) ([]RawGuildChannel, error) {
	if c == nil || c.session == nil {
		return nil, fmt.Errorf("discord session not initialized")
	}
	if guildID == "" {
		return nil, fmt.Errorf("guild id is required")
	}
	channels, err := c.session.GuildChannels(guildID)
	if err != nil {
		return nil, fmt.Errorf("fetch guild channels: %w", err)
	}
	return rawGuildChannels(guildID, channels), nil
}

// ChannelConfirmedGone reports whether Discord itself says channelID no longer exists (Unknown
// Channel, code 10003, on a direct lookup). A channel that is merely missing from a listing,
// hidden from the bot or unreachable right now is not gone: that is (false, nil) when Discord
// returned the channel and an error for every other failure.
func (c *Client) ChannelConfirmedGone(channelID string) (bool, error) {
	if c == nil || c.session == nil {
		return false, fmt.Errorf("discord session not initialized")
	}
	if channelID == "" {
		return false, fmt.Errorf("channel id is required")
	}
	if _, err := c.session.Channel(channelID); err != nil {
		if restErrorCode(err) == discordgo.ErrCodeUnknownChannel {
			return true, nil
		}
		return false, fmt.Errorf("look up channel: %w", err)
	}
	return false, nil
}

// restErrorCode is the structured Discord error code carried by err, or 0.
func restErrorCode(err error) int {
	var rest *discordgo.RESTError
	if errors.As(err, &rest) && rest != nil && rest.Message != nil {
		return rest.Message.Code
	}
	return 0
}

// IsCommunityRequiredChannelError reports Discord's structured refusal to delete a channel a
// Community server requires (JSON error code 50074). Only the code is read, never the message.
func IsCommunityRequiredChannelError(err error) bool {
	return restErrorCode(err) == discordgo.ErrCodeCannotDeleteAChannelRequiredForCommunityGuilds
}

// IsUnknownChannelError reports Discord's structured Unknown Channel answer (JSON error code 10003)
// to a request addressed at that channel.
func IsUnknownChannelError(err error) bool {
	return restErrorCode(err) == discordgo.ErrCodeUnknownChannel
}
