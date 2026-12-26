package app

import (
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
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

	// Phase 2.2 (all optional; absent on older builds and where this process cannot say).
	//
	// HeldSince is when the first held or unresolved card was first held; HeldClosesAt when the
	// oldest of them is closed as an unknown outcome unless it is settled first. RecoveryAction
	// is what settles them: GRANT_READ_HISTORY | GRANT_MANAGE_WEBHOOKS | WAIT | CHECK_CHANNEL.
	// All three are present only while Held or Unresolved is.
	HeldSince      *string `json:"heldSince,omitempty"`
	HeldClosesAt   *string `json:"heldClosesAt,omitempty"`
	RecoveryAction *string `json:"recoveryAction,omitempty"`
	// TerminalUnknown is cards closed as OUTCOME_UNKNOWN since CountersSince: never established
	// as posted or not, never sent again (a part of dropped and of expired).
	TerminalUnknown *int64 `json:"terminalUnknown,omitempty"`
	// Accounting says where the cards counted in accepted were counted.
	Accounting *serverStatusCardAccountingDTO `json:"accounting,omitempty"`
}

// serverStatusCardAccountingDTO reconciles a feed's confirmed cards with the batches they came
// from, for one server, one route, this process, since CountersSince. Every number is distinct
// cards. InBatch + AfterBatchReport + CarriedIn + Unattributed + Unclassified = accepted, and
// Balanced says that the first four alone account for it. Requests, messages, attempted
// positions, retries and repeated confirmations are other units (sent, retries ...): they are
// not here and are never to be added to these.
type serverStatusCardAccountingDTO struct {
	// InBatch: confirmed as a member of a log read of this process, inside that read's batch.
	InBatch int64 `json:"inBatch"`
	// AfterBatchReport: a member confirmed after its batch had been reported without it.
	AfterBatchReport int64 `json:"afterBatchReport"`
	// CarriedIn: cards of events an earlier process stored - Replayed (restored from the card
	// record) plus Recovered (rebuilt from the owed-card record). CarriedIn = Replayed + Recovered.
	CarriedIn int64 `json:"carriedIn"`
	Replayed  int64 `json:"replayed"`
	Recovered int64 `json:"recovered"`
	// Unattributed: confirmed with no batch known for it. UnattributedReason is NO_READ_CLOCK
	// (the only cause this process can name) and is present only when Unattributed is not zero.
	Unattributed       int64   `json:"unattributed"`
	UnattributedReason *string `json:"unattributedReason,omitempty"`
	// Unclassified: confirmed by a path that does not classify (a publisher sending without a
	// feed). Present only when not zero.
	Unclassified *int64 `json:"unclassified,omitempty"`
	Balanced     bool   `json:"balanced"`
	// QueuedPve and ConfirmedPve: how many of queued and of accepted were PvE cards (the death
	// feed carries both). Present only on a feed that has carried one. A PvE card restored after
	// a restart is counted under Replayed and not here.
	QueuedPve    *int64 `json:"queuedPve,omitempty"`
	ConfirmedPve *int64 `json:"confirmedPve,omitempty"`
	// Batches is the server's log reads (all its feeds together). Present on the killfeed block
	// only, and only when this process has read one.
	Batches *serverStatusBatchesDTO `json:"batches,omitempty"`
}

// serverStatusBatchesDTO is the server's batches since Since. Cards are distinct cards of all
// feeds of the server. A batch is in exactly one of the four states once reported; Open ones are
// in none of them yet.
type serverStatusBatchesDTO struct {
	Since          *string `json:"since"`
	FullyDelivered int64   `json:"fullyDelivered"`
	NoCards        int64   `json:"noCards"`
	WithExceptions int64   `json:"withExceptions"`
	TimedOut       int64   `json:"timedOut"`
	// Cards of the reported batches. CardsTimedOut were still without a final state when their
	// batch was given up; LateConfirmations of them were confirmed afterwards.
	CardsIntended     int64 `json:"cardsIntended"`
	CardsConfirmed    int64 `json:"cardsConfirmed"`
	CardsExcepted     int64 `json:"cardsExcepted"`
	CardsTimedOut     int64 `json:"cardsTimedOut"`
	LateConfirmations int64 `json:"lateConfirmations"`
	// Open is the batches not reported yet, OpenWaiting their cards without a final state,
	// OldestOpenAt when the oldest was read (absent when none is open).
	Open         int     `json:"open"`
	OpenWaiting  int     `json:"openWaiting"`
	OldestOpenAt *string `json:"oldestOpenAt,omitempty"`
}

// Recovery actions: what settles held cards.
const (
	recoveryGrantHistory  = "GRANT_READ_HISTORY"    // give the bot Read Message History in the feed channel
	recoveryGrantWebhooks = "GRANT_MANAGE_WEBHOOKS" // give the bot Manage Webhooks in the feed channel
	recoveryWait          = "WAIT"                  // nothing to do: it settles when Discord answers again
	recoveryCheckChannel  = "CHECK_CHANNEL"         // look at the channel: the cards are not sent again
)

// recoveryActionFor names what settles cards held for reason.
func recoveryActionFor(reason string) string {
	switch reason {
	case "HISTORY_DENIED":
		return recoveryGrantHistory
	case "WEBHOOKS_UNVERIFIED":
		return recoveryGrantWebhooks
	case "HISTORY_UNREADABLE", "OWN_ID_UNKNOWN", "STOPPING":
		return recoveryWait
	}
	return recoveryCheckChannel
}

// cardAccounting builds the accounting block of one route's record.
func cardAccounting(r discord.RouteDelivery) *serverStatusCardAccountingDTO {
	if r.Delivered == 0 && r.QueuedPve == 0 {
		return nil // nothing was confirmed: there is nothing to reconcile
	}
	out := &serverStatusCardAccountingDTO{InBatch: r.ConfirmedInBatch, AfterBatchReport: r.ConfirmedAfterReport,
		CarriedIn: r.ConfirmedReplayed + r.ConfirmedRecovered, Replayed: r.ConfirmedReplayed, Recovered: r.ConfirmedRecovered,
		Unattributed: r.ConfirmedUnattributed}
	if r.ConfirmedUnattributed > 0 {
		out.UnattributedReason = nullableString("NO_READ_CLOCK")
	}
	if u := r.ConfirmedUnclassified(); u != 0 {
		out.Unclassified = &u
	}
	out.Balanced = r.ConfirmedUnclassified() == 0
	if r.QueuedPve > 0 || r.ConfirmedPve > 0 {
		q, c := r.QueuedPve, r.ConfirmedPve
		out.QueuedPve, out.ConfirmedPve = &q, &c
	}
	return out
}

// batchesDTO is the server's batch totals, nil when this process has read no batch of it.
func batchesDTO(t *killfeed.BatchTotals) *serverStatusBatchesDTO {
	if t == nil {
		return nil
	}
	out := &serverStatusBatchesDTO{Since: nullableTime(t.Since), FullyDelivered: t.FullyDelivered, NoCards: t.NoCards, WithExceptions: t.WithExceptions,
		TimedOut: t.TimedOut, CardsIntended: t.CardsIntended, CardsConfirmed: t.CardsConfirmed, CardsExcepted: t.CardsExcepted, CardsTimedOut: t.CardsTimedOut,
		LateConfirmations: t.LateConfirmations, Open: t.Open, OpenWaiting: t.OpenWaiting}
	if t.Open > 0 {
		out.OldestOpenAt = nullableTime(t.OldestOpenReadAt)
	}
	return out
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
		if r.TerminalUnknown > 0 {
			out.TerminalUnknown = i64(r.TerminalUnknown)
		}
		out.Accounting = cardAccounting(r)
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
			out.HeldSince, out.HeldClosesAt = nullableTime(feed.HeldSince), nullableTime(feed.HeldClosesAt)
			out.RecoveryAction = nullableString(recoveryActionFor(feed.HeldReason))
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
