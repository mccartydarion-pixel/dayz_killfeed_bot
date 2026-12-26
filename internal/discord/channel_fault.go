package discord

import (
	"context"
	"errors"
	"net"
	"net/http"

	"github.com/bwmarrin/discordgo"
)

// Channel fault reasons: what one failed Discord call on a routed channel says about the channel,
// as finely as the error allows. They refine the two standing fault classes
// (CounterFaultUnknownChannel, CounterFaultMissingPermissions), which keep their names and
// meaning; a reason is diagnostic detail and never decides whether a panel is recreated.
//
// A Discord error alone cannot tell a deleted channel from an id that never existed, nor a
// channel of another server from one the bot simply may not see: those stay the coarser reason,
// and the diagnosis adds what the guild's own channel list proves (docs/SAAS_RUNTIME_ROUTING.md).
const (
	// ChannelReasonNotFound: Discord does not know the channel (10003). Deleted, or never existed.
	ChannelReasonNotFound = "CHANNEL_NOT_FOUND"
	// ChannelReasonGuildNotFound: Discord does not know the server (10004): the bot is not in it.
	ChannelReasonGuildNotFound = "GUILD_NOT_FOUND"
	// ChannelReasonMissingAccess: the bot may not see the channel (50001).
	ChannelReasonMissingAccess = "MISSING_ACCESS"
	// ChannelReasonMissingPermission: the bot sees the channel and lacks a permission in it (50013):
	// Send Messages, Embed Links, Attach Files or Read Message History.
	ChannelReasonMissingPermission = "MISSING_PERMISSION"
	// ChannelReasonWrongType: the channel cannot hold a message (50008, 50024): a voice channel
	// without text, a category, a forum.
	ChannelReasonWrongType = "WRONG_CHANNEL_TYPE"
	// ChannelReasonNotFoundUnspecified: a 404 that does not say what is missing.
	ChannelReasonNotFoundUnspecified = "NOT_FOUND_UNSPECIFIED"
	// ChannelReasonForbiddenUnspecified: a 403 that does not say why.
	ChannelReasonForbiddenUnspecified = "FORBIDDEN_UNSPECIFIED"
	// ChannelReasonRateLimited: Discord asked the bot to wait (429). Transient.
	ChannelReasonRateLimited = "RATE_LIMITED"
	// ChannelReasonTransient: a 5xx answer, a timeout or a network failure. Says nothing about the
	// channel.
	ChannelReasonTransient = "TRANSIENT"
	// ChannelReasonUnknown: none of the above. Never guessed into another reason.
	ChannelReasonUnknown = "UNKNOWN"
)

// Discord JSON error codes read by ChannelFaultReason beyond the three in counter.go.
const (
	channelCodeUnknownGuild     = 10004
	channelCodeNonTextChannel   = 50008 // Cannot send messages in a non-text channel
	channelCodeWrongChannelType = 50024 // Cannot execute action on this channel type
)

// ChannelFaultReason classifies one failed Discord call on a channel. nil is "".
func ChannelFaultReason(err error) string {
	if err == nil {
		return ""
	}
	var rateErr *discordgo.RateLimitError
	if errors.As(err, &rateErr) {
		return ChannelReasonRateLimited
	}
	var rest *discordgo.RESTError
	if errors.As(err, &rest) {
		if rest.Message != nil {
			switch rest.Message.Code {
			case discordCodeUnknownChannel:
				return ChannelReasonNotFound
			case channelCodeUnknownGuild:
				return ChannelReasonGuildNotFound
			case discordCodeMissingAccess:
				return ChannelReasonMissingAccess
			case discordCodeMissingPermission:
				return ChannelReasonMissingPermission
			case channelCodeNonTextChannel, channelCodeWrongChannelType:
				return ChannelReasonWrongType
			}
		}
		if rest.Response != nil {
			switch code := rest.Response.StatusCode; {
			case code == http.StatusTooManyRequests:
				return ChannelReasonRateLimited
			case code == http.StatusNotFound:
				return ChannelReasonNotFoundUnspecified
			case code == http.StatusForbidden:
				return ChannelReasonForbiddenUnspecified
			case code >= 500:
				return ChannelReasonTransient
			}
		}
		return ChannelReasonUnknown
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return ChannelReasonTransient
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return ChannelReasonTransient
	}
	return ChannelReasonUnknown
}

// ChannelReasonTransientKind reports whether a reason is one that waiting can clear on its own.
func ChannelReasonTransientKind(reason string) bool {
	return reason == ChannelReasonRateLimited || reason == ChannelReasonTransient
}
