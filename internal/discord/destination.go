package discord

import (
	"errors"
	"time"

	"github.com/bwmarrin/discordgo"
)

// How a feed's destination was chosen the last time the feed looked (RouteDelivery.Destination).
// It is what the feed itself resolved while doing its own work - no request is made to find out.
const (
	// DestinationRoute: an explicit installation route resolved to a channel.
	DestinationRoute = "ROUTE"
	// DestinationLegacy: no route, and the bound guild's legacy channel is used (only a server of
	// the bound guild has one).
	DestinationLegacy = "LEGACY"
	// DestinationNone: no route is configured and there is no legacy channel. Proven absence.
	DestinationNone = "NONE"
	// DestinationLookupFailed: the route could not be read and nothing else gave a channel. Not
	// proof that a route is missing.
	DestinationLookupFailed = "LOOKUP_FAILED"
)

// What a failed Discord request was about, finer than the delivery class: a deleted channel and
// a missing permission are both configuration faults and need different repairs.
const (
	FaultUnknownChannel = "UNKNOWN_CHANNEL" // 404, 10003: the channel is gone
	FaultUnknownGuild   = "UNKNOWN_GUILD"   // 10004: the bot is not in that guild (any more)
	FaultMissingAccess  = "MISSING_ACCESS"  // 403, 50001, 50013: the bot may not post there
	FaultRateLimited    = "RATE_LIMITED"    // 429
	FaultServerError    = "SERVER_ERROR"    // 5xx
	FaultNoResponse     = "NO_RESPONSE"     // timeout, connection error: no answer at all
	FaultRejected       = "REJECTED"        // another 4xx: the request itself is refused
)

// DeliveryFaultKind names what a Discord send error was about. Empty for nil.
func DeliveryFaultKind(err error) string {
	if err == nil {
		return ""
	}
	if _, ok := rateLimitError(err); ok {
		return FaultRateLimited
	}
	var restErr *discordgo.RESTError
	if !errors.As(err, &restErr) {
		return FaultNoResponse
	}
	if restErr.Message != nil {
		switch restErr.Message.Code {
		case discordCodeUnknownChannel:
			return FaultUnknownChannel
		case discordCodeUnknownGuild:
			return FaultUnknownGuild
		case discordCodeMissingAccess, discordCodeMissingPermission:
			return FaultMissingAccess
		}
	}
	if restErr.Response == nil {
		return FaultNoResponse
	}
	switch status := restErr.Response.StatusCode; {
	case status == 429:
		return FaultRateLimited
	case status == 403:
		return FaultMissingAccess
	case status == 404:
		return FaultUnknownChannel
	case status >= 500:
		return FaultServerError
	case status >= 400:
		return FaultRejected
	}
	return FaultNoResponse
}

// Destination health: the one answer to "can this feed's cards reach their channel", for one
// server and one feed, from the evidence the feed's own work left. Every state names a different
// repair (or none), so staff are never told "broken" when the fact is "not checked yet".
const (
	DestinationOK                = "OK"                 // Discord accepted a card in the current destination
	DestinationUnverified        = "UNVERIFIED"         // a destination exists; nothing was posted there yet in this run
	DestinationNoRoute           = "NO_ROUTE"           // proven: no channel is assigned
	DestinationChannelDeleted    = "CHANNEL_DELETED"    // Discord says the channel does not exist
	DestinationMissingPermission = "MISSING_PERMISSION" // Discord refuses the bot in that channel
	DestinationConfigFault       = "CONFIG_FAULT"       // another permanent refusal of the destination
	DestinationRouteLookupFailed = "LOOKUP_FAILED"      // the route could not be read just now; not proof of anything
	DestinationRateLimited       = "RATE_LIMITED"       // Discord is rate limiting the feed; cards are retried
	DestinationFailing           = "FAILING"            // sends are failing for a transient reason; cards are retried
)

// DestinationHealth is r's destination state. A result recorded for another channel than the one
// the feed resolves now (the route was moved since) is not evidence about the current
// destination: the answer is then UNVERIFIED until a card is posted there.
func (r RouteDelivery) DestinationHealth() string {
	switch r.Destination {
	case DestinationLookupFailed:
		return DestinationRouteLookupFailed
	case DestinationNone:
		return DestinationNoRoute
	}
	if r.Destination != "" && r.DestinationChannelID != "" && r.ChannelID != "" && r.ChannelID != r.DestinationChannelID {
		return DestinationUnverified
	}
	switch r.State() {
	case DeliveryConfigFault:
		switch r.LastFaultKind {
		case FaultUnknownChannel, FaultUnknownGuild:
			return DestinationChannelDeleted
		case FaultMissingAccess:
			return DestinationMissingPermission
		}
		return DestinationConfigFault
	case "FAILING":
		if r.LastFaultKind == FaultRateLimited {
			return DestinationRateLimited
		}
		return DestinationFailing
	case "OK":
		return DestinationOK
	}
	return DestinationUnverified
}

// recordDestination notes how scope's feed resolved its destination. Only the server's current
// worker run writes it: a callback that outlived its worker says nothing about the server now.
func (l *DeliveryLedger) recordDestination(scope DeliveryScope, route, how, channelID string) {
	if scope.serverID <= 0 || how == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.gens[scope.serverID] != scope.gen {
		return
	}
	r, _ := l.entry(scope, route)
	r.Destination, r.DestinationChannelID, r.DestinationAt = how, channelID, time.Now()
}
