package app

import (
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
)

// Delivery accounting (production hardening PH02). The counters a server's status already showed
// (queued, journaled, sent, accepted, ...) are joined by what was missing to tell where a card
// stopped: how many are waiting now and since when, how many were retried, expired, withheld or
// never answered, where the counters start, and one word for what a waiting card is waiting on.
//
// Every added field is optional. A field that is absent means "this process cannot say" - it is
// never a zero. Queued, journaled and accepted are milestones of the same cards and overlap:
// they are never to be added up.

// serverStatusDeliveryExtraDTO is the optional part of a feed's delivery block.
type serverStatusDeliveryExtraDTO struct {
	// Mode is the feed's delivery mode: rotating (cards are posted together at the end of each
	// cycle) or immediate (each card is posted as soon as it is stored).
	Mode *string `json:"mode,omitempty"`
	// Pending is the cards waiting to be posted right now, OldestPendingAt when the oldest was
	// queued. MemoryOnly is how many of them have no durable record yet; Uncertain how many
	// were sent and never answered (Discord may hold them).
	Pending         *int    `json:"pending,omitempty"`
	OldestPendingAt *string `json:"oldestPendingAt,omitempty"`
	MemoryOnly      *int    `json:"memoryOnly,omitempty"`
	Uncertain       *int    `json:"uncertain,omitempty"`
	// Held is how many waiting cards were sent, got no answer and cannot be looked for in the
	// channel right now: they are not sent again. Unresolved is how many such cards have
	// stepped aside so that later cards are shown; OldestUnresolvedAt when the oldest was
	// accepted. HeldReason says why the channel cannot settle them (HISTORY_DENIED,
	// HISTORY_UNREADABLE, HISTORY_INCOMPLETE, OWN_ID_UNKNOWN, NO_HISTORY_READER). All four are
	// absent while the feed holds nothing, and on builds before this one.
	Held               *int    `json:"held,omitempty"`
	HeldReason         *string `json:"heldReason,omitempty"`
	Unresolved         *int    `json:"unresolved,omitempty"`
	OldestUnresolvedAt *string `json:"oldestUnresolvedAt,omitempty"`
	// Journal is the durable card record: OFF | OK | FAILING.
	Journal *string `json:"journal,omitempty"`
	// NextCycleAt is when a rotating feed posts next (waiting until then is intended).
	NextCycleAt *string `json:"nextCycleAt,omitempty"`

	// Counters since CountersSince. Retries and UnknownOutcomes count requests, the rest cards.
	Retries         *int64 `json:"retries,omitempty"`
	Expired         *int64 `json:"expired,omitempty"`    // too old to post as live after a restart (part of dropped)
	Withheld        *int64 `json:"withheld,omitempty"`   // not made on purpose: maintenance mode
	Replayed        *int64 `json:"replayed,omitempty"`   // restored from the record after a restart
	Deferred        *int64 `json:"deferred,omitempty"`   // kept for the next start by a stopping feed
	Reconciled      *int64 `json:"reconciled,omitempty"` // found already posted after an unanswered send
	Recovered       *int64 `json:"recovered,omitempty"`  // rebuilt for a stored event whose card was never recorded
	UnknownOutcomes *int64 `json:"unknownOutcomes,omitempty"`
	JournalFailures *int64 `json:"journalFailures,omitempty"`

	// CountersSince is the counter reset boundary: every count is "since then" (this process's
	// first card for the server). RunSince is when the server's current worker run began to
	// report; the state describes that run. ObservedAt is when Pending and its companions were
	// read.
	CountersSince *string `json:"countersSince,omitempty"`
	RunSince      *string `json:"runSince,omitempty"`
	ObservedAt    *string `json:"observedAt,omitempty"`

	// Evidence says what the block rests on: LIVE (the feed itself was read just now) or
	// COUNTERS_ONLY (the feed could not be read - its worker is not running here - so Pending
	// and its companions are absent, not zero).
	Evidence *string `json:"evidence,omitempty"`
	// Holdup is one word for what a waiting card is waiting on:
	// NONE | CONFIRMED | DELAYED_INPUT | BATCH_DELAY | ROUTE_UNAVAILABLE | BACKLOG |
	// RATE_LIMITED | UNKNOWN_OUTCOME | UNKNOWN.
	Holdup *string `json:"holdup,omitempty"`
}

// Holdups: the one current reason between "a kill was saved" and "its card is in Discord".
const (
	holdupNone             = "NONE"              // nothing is waiting and nothing was posted yet
	holdupConfirmed        = "CONFIRMED"         // nothing is waiting; the last card was accepted by Discord
	holdupDelayedInput     = "DELAYED_INPUT"     // the server log is not arriving: there may be kills Champion has not seen
	holdupBatchDelay       = "BATCH_DELAY"       // rotating mode: cards wait for the end of the cycle, on purpose
	holdupRouteUnavailable = "ROUTE_UNAVAILABLE" // no usable channel: see the destination block
	holdupBacklog          = "BACKLOG"           // cards are waiting longer than the mode intends
	holdupRateLimited      = "RATE_LIMITED"      // Discord is rate limiting the feed
	holdupUnknownOutcome   = "UNKNOWN_OUTCOME"   // a send was never answered: the card may or may not be posted
	holdupUnknown          = "UNKNOWN"           // this process cannot tell
)

const (
	deliveryEvidenceLive     = "LIVE"
	deliveryEvidenceCounters = "COUNTERS_ONLY"
)

// holdupInputs is everything the holdup is decided from.
type holdupInputs struct {
	Now time.Time
	// InputArriving: the worker is running and the log source is healthy or merely quiet.
	InputArriving bool
	// Destination is the feed's destination state ("" when there is no record).
	Destination string
	// Feed is the live reading of the feed; nil when it could not be read.
	Feed *discord.FeedHealth
	// Record is the server's delivery record for the route; HasRecord false when there is none.
	Record    discord.RouteDelivery
	HasRecord bool
}

// deliveryHoldup names what a card of this feed is waiting on. The order is the order of
// certainty: a missing input or a missing channel explains everything behind it.
func deliveryHoldup(in holdupInputs) string {
	if !in.InputArriving {
		return holdupDelayedInput
	}
	switch in.Destination {
	case discord.DestinationNoRoute, discord.DestinationChannelDeleted, discord.DestinationMissingPermission,
		discord.DestinationConfigFault, destinationWrongGuild, destinationPausedMaintenance:
		return holdupRouteUnavailable
	}
	if in.Feed == nil {
		return holdupUnknown
	}
	f := in.Feed
	if f.Uncertain > 0 || f.Unresolved > 0 {
		return holdupUnknownOutcome
	}
	if f.Pending > 0 {
		if in.Destination == discord.DestinationRateLimited {
			return holdupRateLimited
		}
		if f.Mode == discord.FeedModeRotating {
			// A rotating feed posts at the end of its cycle. Waiting inside the cycle is the
			// mode working; waiting past it is not.
			start := f.LastCycleAt
			if start.IsZero() {
				start = f.OldestPendingAt
			}
			if in.Now.Sub(start) <= f.Interval+rotatingCycleSlack {
				return holdupBatchDelay
			}
		}
		return holdupBacklog
	}
	if in.HasRecord && in.Record.State() == "OK" {
		return holdupConfirmed
	}
	if in.HasRecord && in.Record.State() == "FAILING" {
		if in.Destination == discord.DestinationRateLimited {
			return holdupRateLimited
		}
		return holdupUnknown
	}
	return holdupNone
}

// rotatingCycleSlack is how far past its cycle a rotating feed may be before waiting cards are
// called a backlog (the flush itself takes time).
const rotatingCycleSlack = 30 * time.Second

// deliveryExtra builds the optional block for one feed. feed is nil when the feed could not be
// read; hasRecord false when the ledger has nothing for the server and route - then only the
// holdup (which may still be decidable) is returned.
func deliveryExtra(now time.Time, r discord.RouteDelivery, hasRecord bool, feed *discord.FeedHealth, inputArriving bool, destination string) serverStatusDeliveryExtraDTO {
	var out serverStatusDeliveryExtraDTO
	if !hasRecord && feed == nil {
		return out
	}
	i64 := func(v int64) *int64 { return &v }
	num := func(v int) *int { return &v }
	if hasRecord {
		out.Retries, out.Expired, out.Withheld, out.Replayed = i64(r.Retries), i64(r.Expired), i64(r.Withheld), i64(r.Replayed)
		out.Deferred, out.Reconciled, out.UnknownOutcomes, out.JournalFailures = i64(r.Deferred), i64(r.Reconciled), i64(r.UnknownOutcomes), i64(r.JournalFailures)
		if r.Recovered > 0 {
			out.Recovered = i64(r.Recovered) // absent until a card was recovered: older responses are unchanged
		}
		out.CountersSince, out.RunSince = nullableTime(r.Since), nullableTime(r.RunSince)
	}
	evidence := deliveryEvidenceCounters
	if feed != nil {
		evidence = deliveryEvidenceLive
		out.Mode = nullableString(feed.Mode)
		out.Pending, out.MemoryOnly, out.Uncertain = num(feed.Pending), num(feed.MemoryOnly), num(feed.Uncertain)
		out.OldestPendingAt = nullableTime(feed.OldestPendingAt)
		if feed.Held > 0 {
			out.Held = num(feed.Held)
		}
		if feed.Unresolved > 0 {
			out.Unresolved = num(feed.Unresolved)
			out.OldestUnresolvedAt = nullableTime(feed.OldestUnresolvedAt)
		}
		if feed.Held > 0 || feed.Unresolved > 0 {
			out.HeldReason = nullableString(feed.HeldReason)
		}
		out.Journal = nullableString(feed.Journal)
		out.ObservedAt = nullableTime(feed.ObservedAt)
		if feed.Mode == discord.FeedModeRotating && !feed.LastCycleAt.IsZero() {
			out.NextCycleAt = nullableTime(feed.LastCycleAt.Add(feed.Interval))
		}
	}
	out.Evidence = nullableString(evidence)
	out.Holdup = nullableString(deliveryHoldup(holdupInputs{Now: now, InputArriving: inputArriving, Destination: destination, Feed: feed, Record: r, HasRecord: hasRecord}))
	return out
}

// feedHealthFor reads the live feed of one server and ledger route, if this process runs it.
// Feeds are registered when their worker starts, so the newest registration is the worker that
// owns the server now: while a replaced worker is still finishing, its feed is not the reading.
func (a *App) feedHealthFor(serverID int64, route string) *discord.FeedHealth {
	if a == nil || serverID <= 0 {
		return nil
	}
	feeds := a.allRotatingFeeds()
	for i := len(feeds) - 1; i >= 0; i-- {
		if h := feeds[i].Health(); h.ServerID == serverID && h.Route == route && !h.Stopped {
			return &h
		}
	}
	return nil
}
