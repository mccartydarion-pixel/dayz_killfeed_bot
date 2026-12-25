package app

import (
	"github.com/yourname/dayz-killfeed/internal/discord"
)

// Destination status (production hardening PH01): for each feed that posts to a Discord channel,
// whether its cards can reach that channel, said in the terms of the repair. It is built only
// from evidence the feeds' own work left in the delivery ledger and from the bot's in-memory
// channel list. This route still makes no request to Discord: nothing is probed and no test
// message is sent.
//
// The whole block is an added, optional field (discord.destinations). An older website ignores
// it; an older bot does not send it.

// serverStatusDestinationDTO is one feed's destination.
type serverStatusDestinationDTO struct {
	// Feature is the route key staff assign a channel to: KILLFEED | PVE_FEED | ADMIN_LOGS.
	Feature string `json:"feature"`
	// State: OK | UNVERIFIED | NO_ROUTE | CHANNEL_DELETED | MISSING_PERMISSION | WRONG_GUILD |
	// CONFIG_FAULT | LOOKUP_FAILED | RATE_LIMITED | FAILING | PAUSED_MAINTENANCE.
	// UNVERIFIED is not a fault: a destination exists and nothing was posted there yet since the
	// worker started. LOOKUP_FAILED, RATE_LIMITED and FAILING are transient.
	State string `json:"state"`
	// Source is how the channel was chosen: ROUTE (an assigned channel) or LEGACY (the stored
	// channel of the bot's own Discord server). Null when there is none or it is not known.
	Source    *string `json:"source"`
	ChannelID *string `json:"channelId"`
	// Saving is true only when it is proven that the server's events are being stored while
	// posting is not possible. Null means not proven either way - never read it as false.
	Saving *bool `json:"saving"`
	// LastKnown is true while the state is a fault reported before the worker's last restart
	// that nothing has confirmed or cleared since.
	LastKnown bool    `json:"lastKnown"`
	CheckedAt *string `json:"checkedAt"`
	// Message is one plain sentence for staff, set only for a state that needs saying.
	Message *string `json:"message"`
	// Fix names the existing setup step that repairs the state: ASSIGN_CHANNEL (the channel setup
	// page or /setup) or BOT_PERMISSIONS (give the bot View Channel, Send Messages and Embed
	// Links there). Null when nothing needs fixing or waiting is the fix.
	Fix *string `json:"fix"`
}

const (
	destinationWrongGuild        = "WRONG_GUILD"
	destinationPausedMaintenance = "PAUSED_MAINTENANCE"
	destinationFixAssign         = "ASSIGN_CHANNEL"
	destinationFixPermissions    = "BOT_PERMISSIONS"
)

// destinationFeeds maps a delivery-ledger route to the route key staff assign a channel to, with
// the words its sentences use, in the order the block lists them.
var destinationFeeds = []struct {
	LedgerRoute, Feature, Events, Channel string
}{
	{"KILLFEED", "KILLFEED", "Kills", "killfeed"},
	{"DEATH_FEED", "PVE_FEED", "Deaths", "death feed"},
	{"ADMIN_LOGS", "ADMIN_LOGS", "", "admin log"},
}

// destinationInputs is what the block needs beyond the server's delivery records.
type destinationInputs struct {
	// IntakeProven: the server's worker is running and reading the log, so its events are being
	// stored. False means "not proven", not "not saving".
	IntakeProven bool
	// Maintenance: the server's feeds are switched off on purpose (maintenance mode).
	Maintenance bool
	// DiscordGuildID is the installation's own Discord server.
	DiscordGuildID string
	// ChannelGuild returns the Discord server a channel belongs to, from the bot's memory. known
	// is false when the bot does not have the channel in memory, which proves nothing.
	ChannelGuild func(channelID string) (guildID string, known bool)
	// ServerID is the server being described. A record of any other server is skipped.
	ServerID int64
}

// buildDestinations turns one server's delivery records into its destination block. Records of
// any other server never reach this function (SnapshotServer); a feed with no record is left
// out, because nothing is known about it.
func buildDestinations(records []discord.RouteDelivery, in destinationInputs) []serverStatusDestinationDTO {
	out := []serverStatusDestinationDTO{}
	for _, feed := range destinationFeeds {
		for _, r := range records {
			if r.Route != feed.LedgerRoute {
				continue
			}
			if r.ServerID != in.ServerID {
				continue // another server's record (or one with no server) can never describe this one
			}
			d := serverStatusDestinationDTO{Feature: feed.Feature, State: r.DestinationHealth(), LastKnown: r.Carried, CheckedAt: nullableTime(r.DestinationAt)}
			if r.Destination == discord.DestinationRoute || r.Destination == discord.DestinationLegacy {
				d.Source = nullableString(r.Destination)
			}
			channelID := r.DestinationChannelID
			if channelID == "" {
				channelID = r.ChannelID
			}
			d.ChannelID = nullableString(channelID)
			if d.CheckedAt == nil {
				switch {
				case !r.LastFailureAt.IsZero() && r.LastFailureAt.After(r.LastSuccessAt):
					d.CheckedAt = nullableTime(r.LastFailureAt)
				default:
					d.CheckedAt = nullableTime(r.LastSuccessAt)
				}
			}
			// A channel of another Discord server is never a valid destination, whatever was
			// posted there. Only the bot's own memory is asked; an unknown channel proves nothing.
			if channelID != "" && in.ChannelGuild != nil && in.DiscordGuildID != "" {
				if guildID, known := in.ChannelGuild(channelID); known && guildID != "" && guildID != in.DiscordGuildID {
					d.State = destinationWrongGuild
				}
			}
			if in.Maintenance {
				// Deliberately off: not a fault, whatever the last send said.
				d.State = destinationPausedMaintenance
			}
			d.Message, d.Fix, d.Saving = destinationAdvice(d.State, feed.Events, feed.Channel, in.IntakeProven)
			out = append(out, d)
			break
		}
	}
	return out
}

// destinationAdvice is the sentence, the repair and the "saving" fact for one state. The words
// "are being saved" appear only when intake is proven AND the destination fault is proven; a
// transient or unverified state never claims either.
func destinationAdvice(state, events, channel string, intakeProven bool) (message, fix *string, saving *bool) {
	var because, repair string
	switch state {
	case discord.DestinationNoRoute:
		because, repair = "no "+channel+" channel is assigned", destinationFixAssign
	case discord.DestinationChannelDeleted:
		because, repair = "the assigned "+channel+" channel no longer exists", destinationFixAssign
	case discord.DestinationMissingPermission:
		because, repair = "the bot is not allowed to post in the "+channel+" channel", destinationFixPermissions
	case destinationWrongGuild:
		because, repair = "the assigned "+channel+" channel belongs to a different Discord server", destinationFixAssign
	case discord.DestinationConfigFault:
		because, repair = "Discord refuses the "+channel+" channel", destinationFixAssign
	case destinationPausedMaintenance:
		return nullableString("Discord posting is paused while the server is in maintenance mode."), nil, nil
	case discord.DestinationRouteLookupFailed:
		return nullableString("Champion could not read the " + channel + " channel assignment just now; it will look again."), nil, nil
	case discord.DestinationRateLimited:
		return nullableString("Discord is rate limiting the " + channel + " channel; waiting cards are retried."), nil, nil
	case discord.DestinationFailing:
		return nullableString("The last " + channel + " message could not be posted; it is being retried."), nil, nil
	default:
		return nil, nil, nil // OK, UNVERIFIED: nothing to say
	}
	sentence := "Discord posting is paused because " + because + "."
	if intakeProven && events != "" {
		yes := true
		saving = &yes
		sentence = events + " are being saved. " + sentence
	}
	return nullableString(sentence), nullableString(repair), saving
}

// cachedChannelGuild answers which Discord server a channel belongs to from the gateway session's
// own state cache. It makes no request; a channel the cache does not hold is "not known".
func (a *App) cachedChannelGuild(channelID string) (string, bool) {
	if a == nil || a.Discord == nil || channelID == "" {
		return "", false
	}
	session := a.Discord.Session()
	if session == nil || session.State == nil {
		return "", false
	}
	channel, err := session.State.Channel(channelID)
	if err != nil || channel == nil || channel.GuildID == "" {
		return "", false
	}
	return channel.GuildID, true
}

// botUserID is the bot's own Discord user id from the gateway session's state, "" when the
// session is not ready. Memory only.
func (a *App) botUserID() string {
	if a != nil && a.botUserIDFn != nil {
		return a.botUserIDFn()
	}
	if a == nil || a.Discord == nil {
		return ""
	}
	session := a.Discord.Session()
	if session == nil || session.State == nil {
		return ""
	}
	session.State.RLock()
	defer session.State.RUnlock()
	if session.State.User == nil {
		return ""
	}
	return session.State.User.ID
}
