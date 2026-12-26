package discord

import (
	"errors"
	"log/slog"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Delivery error classes. Only TRANSIENT and RATE_LIMITED are retried: a
// permanent failure (the channel is gone, the bot may not post there, the
// payload is rejected) needs configuration repair, and retrying it only
// burns rate limit and hides the fault.
const (
	DeliveryTransient   = "TRANSIENT"    // 5xx, network, timeouts
	DeliveryRateLimited = "RATE_LIMITED" // 429 beyond discordgo's own handling
	DeliveryConfigFault = "CONFIG_FAULT" // 404/10003 unknown channel, 403/50001/50013 access
	DeliveryRejected    = "REJECTED"     // other 4xx: payload/request will never succeed as-is
)

// deliveryDeferred is the reason a stopping feed gives for cards it did not send because its
// last pass ran out of time (feed_stop.go). Not an error class: nothing failed.
const deliveryDeferred = "DEFERRED"

const (
	discordCodeUnknownGuild = 10004
)

// deliveryAttempts bounds attempts per message (1 try + 2 retries).
// deliveryBackoffBase doubles per retry; deliveryMaxRetryAfter caps how long
// a 429 Retry-After may block the calling feed goroutine.
var (
	deliveryAttempts      = 3
	deliveryBackoffBase   = 500 * time.Millisecond
	deliveryMaxRetryAfter = 10 * time.Second
	deliverySleep         = time.Sleep
	// deliveryNow is the clock deadlines are read against (tests move it with deliverySleep).
	deliveryNow = time.Now
)

// ErrDeliveryDeferred is returned by a send that was not finished because the wait it needed (a
// Retry-After, a backoff) does not fit before the caller's stop deadline. The wait was not
// shortened and the request was not repeated early: the work is the caller's to keep for the
// next owner.
var ErrDeliveryDeferred = errors.New("discord: delivery deferred: the wait does not fit before the stop deadline")

// deliveryBound is the limit a stopping caller puts on a send. deadline is read before every
// attempt and every wait (zero: no limit yet); interrupt, when it closes, ends a wait that
// began before the stop so the deadline is applied to what is left of it.
type deliveryBound struct {
	deadline  func() time.Time
	interrupt <-chan struct{}
	// notBefore is told the moment before which Discord asked for no further request, when a
	// send returns without having waited that Retry-After out (the last attempt, a wait above
	// the cap, a wait that did not fit). The caller holds its next request until then.
	notBefore func(time.Time)
	// response: the caller counts deliveries itself, card by card, when it has proof of them
	// (a feed, feed_attempt.go). An answered request is then recorded as an answer
	// (RouteDelivery.Responses) and as the route's state - not as something delivered.
	response bool
}

func (b deliveryBound) hold(class string, err error, askedAt time.Time) {
	if b.notBefore == nil || class != DeliveryRateLimited {
		return
	}
	if ra := retryAfter(err); ra > 0 {
		b.notBefore(askedAt.Add(ra))
	}
}

func (b deliveryBound) until() time.Time {
	if b.deadline == nil {
		return time.Time{}
	}
	return b.deadline()
}

// deliveryPause waits d. A wait that began before interrupt closed ends when it closes and
// reports true; the caller decides about the rest.
func deliveryPause(d time.Duration, interrupt <-chan struct{}) (interrupted bool) {
	if interrupt == nil {
		deliverySleep(d)
		return false
	}
	select {
	case <-interrupt:
		// Already stopping: the caller has checked that d fits.
		deliverySleep(d)
		return false
	default:
	}
	done := make(chan struct{})
	// Read here, not in the goroutine: an interrupted pause returns before that goroutine ends.
	sleep := deliverySleep
	go func() { sleep(d); close(done) }()
	select {
	case <-done:
		return false
	case <-interrupt:
		return true
	}
}

// rateLimitError is the 429 discordgo returns when it was told not to wait for it itself
// (WithRetryOnRatelimit(false), which a stopping feed sets).
func rateLimitError(err error) (*discordgo.RateLimitError, bool) {
	var rl *discordgo.RateLimitError
	if errors.As(err, &rl) && rl != nil {
		return rl, true
	}
	return nil, false
}

// ClassifyDeliveryError maps a Discord send error to a delivery class.
func ClassifyDeliveryError(err error) string {
	if err == nil {
		return ""
	}
	if _, ok := rateLimitError(err); ok {
		return DeliveryRateLimited
	}
	var restErr *discordgo.RESTError
	if !errors.As(err, &restErr) {
		return DeliveryTransient // network/transport: no response at all
	}
	if restErr.Message != nil {
		switch restErr.Message.Code {
		case discordCodeUnknownChannel, discordCodeUnknownGuild, discordCodeMissingAccess, discordCodeMissingPermission:
			return DeliveryConfigFault
		}
	}
	if restErr.Response == nil {
		return DeliveryTransient
	}
	switch status := restErr.Response.StatusCode; {
	case status == 429:
		return DeliveryRateLimited
	case status == 403 || status == 404:
		return DeliveryConfigFault
	case status >= 500:
		return DeliveryTransient
	case status >= 400:
		return DeliveryRejected
	}
	return DeliveryTransient
}

func retryAfter(err error) time.Duration {
	if rl, ok := rateLimitError(err); ok && rl.RateLimit != nil && rl.TooManyRequests != nil {
		return rl.TooManyRequests.RetryAfter
	}
	var restErr *discordgo.RESTError
	if errors.As(err, &restErr) && restErr.Response != nil {
		if h := restErr.Response.Header.Get("Retry-After"); h != "" {
			if secs, perr := strconv.ParseFloat(h, 64); perr == nil && secs > 0 {
				return time.Duration(secs * float64(time.Second))
			}
		}
	}
	return 0
}

// messageSender is the send surface every feed publisher already uses.
type messageSender interface {
	ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, options ...discordgo.RequestOption) (*discordgo.Message, error)
}

// deliverMessage sends one message with bounded retry, recorded without a
// server binding (see deliverMessageScoped). Only for guild-level sends.
func deliverMessage(s messageSender, route, channelID string, data *discordgo.MessageSend) (*discordgo.Message, error) {
	return deliverMessageScoped(DeliveryScope{}, s, route, channelID, data)
}

// deliverMessageScoped sends one message with bounded retry (see
// deliverScoped) and records the outcome under scope's server.
func deliverMessageScoped(scope DeliveryScope, s messageSender, route, channelID string, data *discordgo.MessageSend) (*discordgo.Message, error) {
	var msg *discordgo.Message
	err := deliverScoped(scope, route, channelID, func() error {
		m, err := s.ChannelMessageSendComplex(channelID, data)
		msg = m
		return err
	})
	if err != nil {
		return nil, err
	}
	return msg, nil
}

// deliver is deliverScoped without a server binding: the outcome counts in
// the route's process totals and never in any one server's health.
func deliver(route, channelID string, call func() error) error {
	return deliverScoped(DeliveryScope{}, route, channelID, call)
}

// deliverScoped runs one Discord call with bounded retry: transient failures
// back off exponentially, a 429 waits its Retry-After (capped), and a
// configuration fault or rejected request returns immediately. The outcome is
// recorded in the process-wide delivery ledger under (scope's server, route),
// so one server's result never changes another server's state. It blocks the
// calling goroutine for at most a few seconds.
func deliverScoped(scope DeliveryScope, route, channelID string, call func() error) error {
	return deliverBounded(scope, route, channelID, deliveryBound{}, call)
}

// deliverBounded is deliverScoped under a stop deadline (production hardening PH03). No attempt
// starts at or after the deadline, and no wait is begun, or continued after the stop began,
// unless all of it fits before the deadline. A wait is never shortened: a send whose wait does
// not fit returns ErrDeliveryDeferred (wrapping the failure that asked for the wait) and the
// work stays with the caller.
func deliverBounded(scope DeliveryScope, route, channelID string, bound deliveryBound, call func() error) error {
	var lastErr error
	deferred := func(class string, err error) error {
		if err == nil {
			return ErrDeliveryDeferred
		}
		Deliveries.recordFailure(scope, route, channelID, class, err)
		return errors.Join(ErrDeliveryDeferred, err)
	}
	for attempt := 1; attempt <= deliveryAttempts; attempt++ {
		if dl := bound.until(); !dl.IsZero() && !deliveryNow().Before(dl) {
			return deferred(ClassifyDeliveryError(lastErr), lastErr)
		}
		Deliveries.recordSent(scope, route)
		err := call()
		if err == nil {
			if bound.response {
				Deliveries.recordResponse(scope, route, channelID)
			} else {
				Deliveries.recordSuccess(scope, route, channelID)
			}
			return nil
		}
		answeredAt := deliveryNow()
		lastErr = err
		class := ClassifyDeliveryError(err)
		if kind := DeliveryFaultKind(err); kind == FaultNoResponse || kind == FaultServerError {
			// No answer, or a server error: Discord may have created the message all the same.
			Deliveries.recordUnknownOutcome(scope, route)
		}
		// An unanswered webhook send has no nonce behind it: a second request could post the
		// card twice, so it is never retried here (feed_owner.go).
		if class == DeliveryConfigFault || class == DeliveryRejected || attempt == deliveryAttempts || isWebhookUnknown(err) {
			bound.hold(class, err, answeredAt)
			Deliveries.recordFailure(scope, route, channelID, class, err)
			if class == DeliveryConfigFault {
				slog.Error("component=discord_delivery", "event", "config_fault", "route", route, "server_id", scope.serverID, "channel_id", channelID,
					"err", truncateErr(err), "action", "repair the channel route or bot permissions (/setup repair)")
			}
			return err
		}
		wait := deliveryBackoffBase << (attempt - 1)
		if class == DeliveryRateLimited {
			if ra := retryAfter(err); ra > 0 {
				wait = ra
			}
			if wait > deliveryMaxRetryAfter {
				bound.hold(class, err, answeredAt)
				Deliveries.recordFailure(scope, route, channelID, class, err)
				return err
			}
		}
		if dl := bound.until(); !dl.IsZero() && deliveryNow().Add(wait).After(dl) {
			bound.hold(class, err, answeredAt)
			slog.Warn("component=discord_delivery", "event", "deferred", "route", route, "server_id", scope.serverID, "channel_id", channelID,
				"class", class, "attempt", attempt, "needs", wait.String(), "reason", "the wait does not fit before the stop deadline")
			return deferred(class, err)
		}
		slog.Warn("component=discord_delivery", "event", "retry", "route", route, "server_id", scope.serverID, "channel_id", channelID,
			"class", class, "attempt", attempt, "retry_in", wait.String(), "err", truncateErr(err))
		Deliveries.recordRetry(scope, route)
		began := deliveryNow()
		if deliveryPause(wait, bound.interrupt) {
			// The stop began during the wait. What is left of it is waited only if it fits.
			left := wait - deliveryNow().Sub(began)
			if left > 0 {
				if dl := bound.until(); !dl.IsZero() && deliveryNow().Add(left).After(dl) {
					bound.hold(class, err, answeredAt)
					return deferred(class, err)
				}
				deliverySleep(left)
			}
		}
	}
	return lastErr
}

func truncateErr(err error) string {
	if err == nil {
		return ""
	}
	m := err.Error()
	if len(m) > 200 {
		m = m[:200]
	}
	return m
}

// RouteDelivery is one route's delivery record: for one server (ServerID > 0),
// for sends that carry no server binding (ServerID 0 in SnapshotAll), or the
// route's process total (Snapshot).
type RouteDelivery struct {
	Route string `json:"route"`
	// ServerID is the game server the record belongs to; 0 for a record without
	// a server binding and for a process total.
	ServerID            int64     `json:"server_id,omitempty"`
	ChannelID           string    `json:"channel_id,omitempty"`
	Delivered           int64     `json:"delivered"`
	Failed              int64     `json:"failed"`
	ConsecutiveFailures int64     `json:"consecutive_failures"`
	LastSuccessAt       time.Time `json:"last_success_at,omitempty"`
	LastFailureAt       time.Time `json:"last_failure_at,omitempty"`
	LastErrorClass      string    `json:"last_error_class,omitempty"`
	LastError           string    `json:"last_error,omitempty"`
	// LastFaultKind names what the last failure was about (FaultUnknownChannel, ...), finer than
	// LastErrorClass. Kept with LastErrorClass: read it only while the route is failing.
	LastFaultKind string `json:"last_fault_kind,omitempty"`

	// Destination is how the feed resolved its channel the last time it looked (DestinationRoute,
	// DestinationLegacy, DestinationNone, DestinationLookupFailed), DestinationChannelID that
	// channel and DestinationAt when. Empty until the current worker run has looked.
	Destination          string    `json:"destination,omitempty"`
	DestinationChannelID string    `json:"destination_channel_id,omitempty"`
	DestinationAt        time.Time `json:"destination_at,omitempty"`

	// Stages of a card's trip, so "queued", "recorded", "sent" and "accepted"
	// are never confused: Queued counts cards handed to a feed queue, Journaled
	// the cards recorded in the feed journal, Sent the Discord requests made
	// (retries included). Delivered above counts cards Discord accepted and
	// Failed the cards (or requests) given up on. Zero for feeds that do not
	// queue or journal.
	Queued    int64 `json:"queued,omitempty"`
	Journaled int64 `json:"journaled,omitempty"`
	Sent      int64 `json:"sent,omitempty"`

	// Latency of delivered queued cards (feeds that record it):
	// queue wait = persisted/enqueued -> posted; detect-to-deliver = ADM line
	// read by Champion -> posted. Milliseconds; 0 when never measured.
	LatencySamples        int64 `json:"latency_samples,omitempty"`
	LastQueueWaitMs       int64 `json:"last_queue_wait_ms,omitempty"`
	MaxQueueWaitMs        int64 `json:"max_queue_wait_ms,omitempty"`
	AvgQueueWaitMs        int64 `json:"avg_queue_wait_ms,omitempty"`
	LastDetectToDeliverMs int64 `json:"last_detect_to_deliver_ms,omitempty"`
	MaxDetectToDeliverMs  int64 `json:"max_detect_to_deliver_ms,omitempty"`
	totalQueueWaitMs      int64

	// Card cleanup (feeds that remove old cards): failed deletions, cards
	// currently awaiting a delete retry, and cards given up on.
	CleanupFailures  int64 `json:"cleanup_failures,omitempty"`
	OrphanedCards    int64 `json:"orphaned_cards,omitempty"`
	AbandonedCleanup int64 `json:"abandoned_cleanup,omitempty"`
	// Dropped counts undelivered cards discarded by a backlog bound or, after
	// a restart, left out of the replay because they were too old.
	Dropped int64 `json:"dropped,omitempty"`
	// Hidden counts cards left out on purpose by the display limit: a rotating
	// cycle shows only the newest cards. Policy, not loss - the events are stored.
	Hidden int64 `json:"hidden,omitempty"`
	// Unrouted counts cards that had no channel to go to when their cycle ran
	// (no route configured, or the route could not be read at that moment).
	Unrouted int64 `json:"unrouted,omitempty"`
	// Replayed counts queued cards restored from the feed journal after a
	// restart (immediate mode).
	Replayed int64 `json:"replayed,omitempty"`
	// JournalFailures counts feed-journal writes/reads that failed. Delivery
	// continues from memory; a failure only weakens restart recovery.
	JournalFailures int64 `json:"journal_failures,omitempty"`

	// Retries counts Discord requests that were repeated inside one send after a transient
	// failure or a rate limit (a subset of Sent, never cards).
	Retries int64 `json:"retries,omitempty"`
	// Expired counts cards that waited past the replay window across a restart and were not
	// posted as if live. They are also in Dropped: Expired says how many of Dropped were this.
	Expired int64 `json:"expired,omitempty"`
	// Withheld counts cards not made on purpose because the server's feeds were switched off
	// (maintenance mode). The events themselves are stored. Policy, not loss.
	Withheld int64 `json:"withheld,omitempty"`
	// UnknownOutcomes counts sends that ended with no answer from Discord (a timeout or a broken
	// connection): Discord may or may not have created the message. Attempts, not cards.
	UnknownOutcomes int64 `json:"unknown_outcomes,omitempty"`
	// Deferred counts cards a stopping feed kept for the next start instead of waiting out a
	// retry that could not fit in the time the stop had left.
	Deferred int64 `json:"deferred,omitempty"`
	// Reconciled counts cards found already in the channel after an unknown outcome and marked
	// posted without a second send.
	Reconciled int64 `json:"reconciled,omitempty"`
	// Recovered counts cards rebuilt for a stored event whose process stopped before its card
	// had a delivery record (the owed-card record, killfeed/card_recovery.go), and recorded.
	Recovered int64 `json:"recovered,omitempty"`

	// Phase 2.1. For a feed, Delivered above is distinct cards proven to be in the channel: a
	// card is counted once, when it is confirmed, however often it was sent or answered for.
	// The counters below are other units and are never to be added to it or compared with it:
	//
	// Responses counts requests Discord answered with success (a feed's requests only).
	// AttemptedPositions counts card positions in the requests made: a card sent in three
	// requests is three positions. AmbiguousReplies counts answered requests that proved
	// nothing about their cards (no message, no id, a foreign author, another channel, no
	// cards). RepeatConfirmations counts proofs of a card that was already confirmed.
	// ReceiptsUnrecorded counts confirmed cards whose journal row could not be marked at once
	// (the write is retried; the card is not sent again).
	Responses           int64 `json:"responses,omitempty"`
	AttemptedPositions  int64 `json:"attempted_positions,omitempty"`
	AmbiguousReplies    int64 `json:"ambiguous_replies,omitempty"`
	RepeatConfirmations int64 `json:"repeat_confirmations,omitempty"`
	ReceiptsUnrecorded  int64 `json:"receipts_unrecorded,omitempty"`

	// Phase 2.2: where each confirmed card of a feed was counted (delivery_attribution.go).
	// The five are mutually exclusive and, for a route whose cards all go through a feed, add
	// up to Delivered:
	//
	//	ConfirmedInBatch       a member of a batch this process read, confirmed inside it
	//	ConfirmedAfterReport   a member confirmed after its batch was reported without it
	//	ConfirmedReplayed      carried in: restored from the journal after a restart
	//	ConfirmedRecovered     carried in: rebuilt from the owed-card record
	//	ConfirmedUnattributed  no batch is known for it (no read clock, or beyond a bound)
	//
	// QueuedPve and ConfirmedPve are another dimension - the producer: how many of Queued and
	// of Delivered were PVE_FEED cards in the shared death feed. A PvE card restored after a
	// restart is not known as one any more and is not in ConfirmedPve.
	ConfirmedInBatch      int64 `json:"confirmed_in_batch,omitempty"`
	ConfirmedAfterReport  int64 `json:"confirmed_after_report,omitempty"`
	ConfirmedReplayed     int64 `json:"confirmed_replayed,omitempty"`
	ConfirmedRecovered    int64 `json:"confirmed_recovered,omitempty"`
	ConfirmedUnattributed int64 `json:"confirmed_unattributed,omitempty"`
	QueuedPve             int64 `json:"queued_pve,omitempty"`
	ConfirmedPve          int64 `json:"confirmed_pve,omitempty"`
	// TerminalUnknown counts cards closed as OUTCOME_UNKNOWN: they may or may not be in the
	// channel, that was never established, and they are never sent again. They are in Dropped
	// and Expired too; this says how many of those ended this way.
	TerminalUnknown int64 `json:"terminal_unknown,omitempty"`
	// reasons counts the reason codes of feed_attempt.go, by their position in reasonCodes.
	reasons [reasonCodeCount]int64

	// Since is when this record's counters started (the process started counting for this
	// server and route); every counter above is "since then". RunSince is when the server's
	// current worker run first wrote here: the state fields describe that run only.
	Since    time.Time `json:"since,omitempty"`
	RunSince time.Time `json:"run_since,omitempty"`

	// Carried is true while the state shown is a configuration fault an earlier
	// run of the server's worker reported and the current run has not yet had a
	// result for this route: last-known evidence, not a fresh observation.
	Carried bool `json:"carried,omitempty"`

	// retired marks a record whose state belongs to a worker that has stopped
	// (or was replaced): its totals still count, its state is not evidence
	// about the server now. Cleared by the next result of the current worker.
	retired bool
}

// State is the route's delivery state: OK, FAILING (consecutive transient
// failures) or CONFIG_FAULT (last attempt hit a permanent configuration error).
// IDLE means no evidence either way - not healthy, not failing.
func (r RouteDelivery) State() string {
	switch {
	case r.ConsecutiveFailures > 0 && r.LastErrorClass == DeliveryConfigFault:
		return DeliveryConfigFault
	case r.ConsecutiveFailures > 0:
		return "FAILING"
	case r.Delivered > 0 && !r.LastSuccessAt.IsZero():
		return "OK"
	}
	return "IDLE"
}

// DeliveryScope names the game server a delivery result belongs to, and which
// run of that server's worker produced it. The zero value carries no server
// binding: such results count in route totals only and are never read as
// evidence about any one server.
type DeliveryScope struct {
	serverID int64
	gen      uint64
}

// ServerID is the scope's game server (0 when unbound).
func (s DeliveryScope) ServerID() int64 { return s.serverID }

// channelOwners tracks, for a guild-wide feed's batch, which servers each
// destination channel's cards belong to, so a message is recorded under every
// server it carries: a fault in a channel two servers share is evidence about
// both, never about neither.
type channelOwners map[string][]int64

func (o channelOwners) add(channelID string, serverID int64) {
	if serverID <= 0 {
		if _, seen := o[channelID]; !seen {
			o[channelID] = nil
		}
		return
	}
	for _, id := range o[channelID] {
		if id == serverID {
			return
		}
	}
	o[channelID] = append(o[channelID], serverID)
}

// scopes returns the current scope of every server with cards in channelID,
// lowest server id first; one unbound scope when none is known. The first is
// the one the send is counted under (deliverMessageShared).
func (o channelOwners) scopes(channelID string) []DeliveryScope {
	ids := append([]int64(nil), o[channelID]...)
	if len(ids) == 0 {
		return []DeliveryScope{{}}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	out := make([]DeliveryScope, 0, len(ids))
	for _, id := range ids {
		out = append(out, Deliveries.ScopeFor(id))
	}
	return out
}

// deliverMessageShared sends one message that carries cards of every server in
// scopes. The request is counted once, under the first scope, so process totals
// stay exact; the outcome (channel, success or fault) is then written as state
// on the others too, so each server's health shows it.
func deliverMessageShared(scopes []DeliveryScope, s messageSender, route, channelID string, data *discordgo.MessageSend) (*discordgo.Message, error) {
	if len(scopes) == 0 {
		scopes = []DeliveryScope{{}}
	}
	msg, err := deliverMessageScoped(scopes[0], s, route, channelID, data)
	Deliveries.shareState(scopes[0], scopes[1:], route)
	return msg, err
}

type deliveryKey struct {
	serverID int64
	route    string
}

// DeliveryLedger records Discord delivery outcomes per (server, route) so
// failures are visible in health output instead of only in logs, and so one
// server's result can never mark another server healthy or failing.
type DeliveryLedger struct {
	mu     sync.Mutex
	routes map[deliveryKey]*RouteDelivery
	// gens is each server's current worker run. A result stamped with an older
	// run (a callback that outlived its worker) adds to totals only.
	gens map[int64]uint64
}

// Deliveries is the process-wide ledger.
var Deliveries = &DeliveryLedger{}

// Activate starts a new run for serverID's worker and returns its scope.
// Records left by an earlier run keep their totals but stop counting as
// evidence about the server until the new run reports a result of its own.
func (l *DeliveryLedger) Activate(serverID int64) DeliveryScope {
	if serverID <= 0 {
		return DeliveryScope{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return DeliveryScope{serverID: serverID, gen: l.advanceLocked(serverID)}
}

// Retire ends scope's run (the worker stopped): its records stop counting as
// evidence about the server. A scope that is no longer current is ignored, so
// a late Retire from a replaced worker cannot retire its successor.
func (l *DeliveryLedger) Retire(scope DeliveryScope) {
	if scope.serverID <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.gens[scope.serverID] != scope.gen {
		return
	}
	l.advanceLocked(scope.serverID)
}

func (l *DeliveryLedger) advanceLocked(serverID int64) uint64 {
	if l.gens == nil {
		l.gens = map[int64]uint64{}
	}
	l.gens[serverID]++
	for k, r := range l.routes {
		if k.serverID == serverID {
			r.retired = true
		}
	}
	return l.gens[serverID]
}

// ScopeFor returns serverID's current scope, for senders that are not owned
// by one worker run (guild-wide feeds posting on a server's behalf).
func (l *DeliveryLedger) ScopeFor(serverID int64) DeliveryScope {
	if serverID <= 0 {
		return DeliveryScope{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return DeliveryScope{serverID: serverID, gen: l.gens[serverID]}
}

// entry returns scope's record for route and whether scope is the server's
// current run. A current run's first write after a restart clears the state
// the earlier run left. Caller holds l.mu.
func (l *DeliveryLedger) entry(scope DeliveryScope, route string) (r *RouteDelivery, current bool) {
	if l.routes == nil {
		l.routes = map[deliveryKey]*RouteDelivery{}
	}
	if scope.serverID < 0 {
		scope = DeliveryScope{}
	}
	key := deliveryKey{serverID: scope.serverID, route: route}
	current = scope.serverID == 0 || l.gens[scope.serverID] == scope.gen
	r, ok := l.routes[key]
	if !ok {
		// A record first written by a run that is no longer current holds
		// totals only, until the current run reports.
		now := time.Now()
		r = &RouteDelivery{Route: route, ServerID: scope.serverID, retired: !current, Since: now}
		if current {
			r.RunSince = now
		}
		l.routes[key] = r
	}
	if current {
		r.fresh()
	}
	return r, current
}

// shareState copies from's current state for route (never its counters) to the
// records of the other servers a shared message carried.
func (l *DeliveryLedger) shareState(from DeliveryScope, to []DeliveryScope, route string) {
	if len(to) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	src, srcCurrent := l.entry(from, route)
	if !srcCurrent {
		return
	}
	for _, scope := range to {
		if scope.serverID <= 0 || scope.serverID == from.serverID {
			continue
		}
		dst, current := l.entry(scope, route)
		if !current {
			continue
		}
		dst.Carried = false
		dst.ChannelID = src.ChannelID
		dst.ConsecutiveFailures = src.ConsecutiveFailures
		dst.LastSuccessAt, dst.LastFailureAt = src.LastSuccessAt, src.LastFailureAt
		dst.LastErrorClass, dst.LastError, dst.LastFaultKind = src.LastErrorClass, src.LastError, src.LastFaultKind
	}
}

// configFault reports whether r's last result was a permanent configuration
// fault (a deleted channel, a missing permission).
func (r *RouteDelivery) configFault() bool {
	return r.ConsecutiveFailures > 0 && r.LastErrorClass == DeliveryConfigFault
}

// fresh makes r the current run's record: state left by an earlier run is
// cleared (its totals stay). One thing is kept: a configuration fault. A worker
// restart repairs nothing in Discord, so the fault stays as last-known evidence
// (Carried) until this run's own first result for the route replaces it.
// Caller holds l.mu.
func (r *RouteDelivery) fresh() {
	if !r.retired {
		return
	}
	r.retired = false
	r.RunSince = time.Now()
	r.OrphanedCards = 0
	// Where the earlier run's feed pointed is not where this run's does until it has looked.
	r.Destination, r.DestinationChannelID, r.DestinationAt = "", "", time.Time{}
	if r.configFault() {
		r.Carried = true
		return
	}
	r.ChannelID = ""
	r.ConsecutiveFailures = 0
	r.LastSuccessAt, r.LastFailureAt = time.Time{}, time.Time{}
	r.LastErrorClass, r.LastError, r.LastFaultKind = "", "", ""
}

func (l *DeliveryLedger) recordSuccess(scope DeliveryScope, route, channelID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, current := l.entry(scope, route)
	r.Delivered++
	if !current {
		return // a stale callback: counted, never evidence about the server now
	}
	r.Carried = false
	r.ChannelID = channelID
	r.ConsecutiveFailures = 0
	r.LastSuccessAt = time.Now()
}

// recordResponse notes that Discord answered a feed's request with success. It is the route's
// state (the channel answers), and no delivery: cards are counted by recordConfirmed.
func (l *DeliveryLedger) recordResponse(scope DeliveryScope, route, channelID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, current := l.entry(scope, route)
	r.Responses++
	if !current {
		return
	}
	r.Carried = false
	r.ChannelID = channelID
	r.ConsecutiveFailures = 0
	r.LastSuccessAt = time.Now()
}

// recordConfirmed counts one card proven to be in the channel. The caller calls it once a card
// (RotatingFeed.confirmCards).
func (l *DeliveryLedger) recordConfirmed(scope DeliveryScope, route, channelID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.Delivered++
}

func (l *DeliveryLedger) recordAttempted(scope DeliveryScope, route string, positions int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.AttemptedPositions += int64(positions)
}

func (l *DeliveryLedger) recordAmbiguous(scope DeliveryScope, route string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.AmbiguousReplies++
}

func (l *DeliveryLedger) recordRepeatConfirmations(scope DeliveryScope, route string, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.RepeatConfirmations += int64(n)
}

func (l *DeliveryLedger) recordReceiptUnrecorded(scope DeliveryScope, route string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.ReceiptsUnrecorded++
}

// recordReason counts n occurrences of a reason code. A code that is not in reasonCodes is
// counted under the last of them (OTHER): the set is fixed, whatever is passed.
func (l *DeliveryLedger) recordReason(scope DeliveryScope, route, reason string, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.reasons[reasonIndex(reason)] += int64(n)
}

// Reasons is the reason codes counted for this record (feed_attempt.go), without the zeros.
func (r RouteDelivery) Reasons() map[string]int64 {
	out := map[string]int64{}
	for i, n := range r.reasons {
		if n != 0 {
			out[reasonCodes[i]] = n
		}
	}
	return out
}

func (l *DeliveryLedger) recordFailure(scope DeliveryScope, route, channelID, class string, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, current := l.entry(scope, route)
	r.Failed++
	if !current {
		return
	}
	if r.Carried {
		// The first result of this run: the count starts with it.
		r.Carried, r.ConsecutiveFailures = false, 0
	}
	r.ChannelID = channelID
	r.ConsecutiveFailures++
	r.LastFailureAt = time.Now()
	r.LastErrorClass = class
	r.LastError = truncateErr(err)
	r.LastFaultKind = DeliveryFaultKind(err)
}

// recordSent counts one Discord request (each retry is a request).
func (l *DeliveryLedger) recordSent(scope DeliveryScope, route string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.Sent++
}

// recordRetry counts one repeated request inside a send.
func (l *DeliveryLedger) recordRetry(scope DeliveryScope, route string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.Retries++
}

// recordUnknownOutcome counts one send Discord never answered.
func (l *DeliveryLedger) recordUnknownOutcome(scope DeliveryScope, route string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.UnknownOutcomes++
}

// recordExpired counts cards too old to replay after a restart (they are counted as dropped
// too, by the caller: Expired is the part of Dropped that was this).
func (l *DeliveryLedger) recordExpired(scope DeliveryScope, route string, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.Expired += int64(n)
}

// recordTerminalUnknown counts cards closed with an unknown outcome.
func (l *DeliveryLedger) recordTerminalUnknown(scope DeliveryScope, route string, n int) {
	if n <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.TerminalUnknown += int64(n)
}

// recordDeferred counts cards kept for the next start by a stopping feed.
func (l *DeliveryLedger) recordDeferred(scope DeliveryScope, route string, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.Deferred += int64(n)
}

// recordReconciled counts cards found in the channel and marked posted without a second send.
func (l *DeliveryLedger) recordReconciled(scope DeliveryScope, route string, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.Reconciled += int64(n)
}

// RecordWithheld counts one card that was not made on purpose for serverID's route (its feeds
// are switched off). Recorded under the server's current worker run.
func (l *DeliveryLedger) RecordWithheld(serverID int64, route string) {
	if serverID <= 0 {
		return
	}
	scope := l.ScopeFor(serverID)
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.Withheld++
}

// recordQueued counts cards handed to a feed's queue.
func (l *DeliveryLedger) recordQueued(scope DeliveryScope, route string, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.Queued += int64(n)
}

// recordJournaled counts cards recorded in the feed journal.
func (l *DeliveryLedger) recordJournaled(scope DeliveryScope, route string, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.Journaled += int64(n)
}

// recordLatency records one delivered card's stage timings.
func (l *DeliveryLedger) recordLatency(scope DeliveryScope, route string, detectedAt, enqueuedAt, deliveredAt time.Time) {
	if enqueuedAt.IsZero() {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	wait := deliveredAt.Sub(enqueuedAt).Milliseconds()
	r.LatencySamples++
	r.LastQueueWaitMs = wait
	r.totalQueueWaitMs += wait
	r.AvgQueueWaitMs = r.totalQueueWaitMs / r.LatencySamples
	if wait > r.MaxQueueWaitMs {
		r.MaxQueueWaitMs = wait
	}
	if !detectedAt.IsZero() {
		d := deliveredAt.Sub(detectedAt).Milliseconds()
		r.LastDetectToDeliverMs = d
		if d > r.MaxDetectToDeliverMs {
			r.MaxDetectToDeliverMs = d
		}
	}
}

// recordCleanup counts failed card deletions and the current orphan backlog.
func (l *DeliveryLedger) recordCleanup(scope DeliveryScope, route string, failed, orphaned int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, current := l.entry(scope, route)
	r.CleanupFailures += int64(failed)
	if current {
		r.OrphanedCards = int64(orphaned)
	}
}

// recordDropped counts undelivered cards a backlog bound discarded.
func (l *DeliveryLedger) recordDropped(scope DeliveryScope, route string, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.Dropped += int64(n)
}

// recordHidden counts cards a display limit left out on purpose.
func (l *DeliveryLedger) recordHidden(scope DeliveryScope, route string, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.Hidden += int64(n)
}

// recordUnrouted counts cards that had no channel to go to.
func (l *DeliveryLedger) recordUnrouted(scope DeliveryScope, route string, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.Unrouted += int64(n)
}

// recordRecovered counts cards rebuilt from the owed-card record and recorded by their feed.
func (l *DeliveryLedger) recordRecovered(scope DeliveryScope, route string, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.Recovered += int64(n)
}

// RecordOwedExpired counts one card that was owed to a stored event of serverID for longer than
// the replay window and was therefore not posted as if it were live: dropped, and expired.
func (l *DeliveryLedger) RecordOwedExpired(serverID int64, route string) {
	if l == nil || serverID <= 0 || route == "" {
		return
	}
	scope := l.ScopeFor(serverID)
	l.recordDropped(scope, route, 1)
	l.recordExpired(scope, route, 1)
}

// recordReplayed counts cards restored from the journal after a restart.
func (l *DeliveryLedger) recordReplayed(scope DeliveryScope, route string, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.Replayed += int64(n)
}

// recordJournalFailure counts a failed feed-journal operation.
func (l *DeliveryLedger) recordJournalFailure(scope DeliveryScope, route string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, _ := l.entry(scope, route)
	r.JournalFailures++
}

// recordCleanupState updates the orphan backlog after a retry pass.
func (l *DeliveryLedger) recordCleanupState(scope DeliveryScope, route string, orphaned, abandoned int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, current := l.entry(scope, route)
	if current {
		r.OrphanedCards = int64(orphaned)
	}
	r.AbandonedCleanup += int64(abandoned)
}

// RecordFailure lets callers outside this package (e.g. role assignment in
// the link service) report a delivery failure against a route. It carries no
// server binding.
func (l *DeliveryLedger) RecordFailure(route string, err error) {
	l.recordFailure(DeliveryScope{}, route, "", ClassifyDeliveryError(err), err)
}

// RecordSuccess is RecordFailure's counterpart.
func (l *DeliveryLedger) RecordSuccess(route string) { l.recordSuccess(DeliveryScope{}, route, "") }

// SnapshotServer returns the records that are evidence about serverID now:
// the results its current worker run reported, plus a configuration fault an
// earlier run left that nothing has replaced yet (Carried), sorted by route. Results
// without a server binding, another server's results and a stopped worker's
// leftovers are never included, so no channel or error of another server can
// appear here. Empty means "no evidence", which is not the same as healthy.
func (l *DeliveryLedger) SnapshotServer(serverID int64) []RouteDelivery {
	out := []RouteDelivery{}
	if serverID <= 0 {
		return out
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, r := range l.routes {
		if k.serverID != serverID {
			continue
		}
		switch {
		case !r.retired:
			out = append(out, *r)
		case r.configFault():
			// The worker stopped or is restarting: its configuration fault is
			// still the last thing known about this channel.
			c := *r
			c.Carried, c.OrphanedCards = true, 0
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Route < out[j].Route })
	return out
}

// SnapshotUnbound returns the records of sends that carry no server binding
// (guild-level work such as role assignment), sorted by route.
func (l *DeliveryLedger) SnapshotUnbound() []RouteDelivery {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []RouteDelivery{}
	for k, r := range l.routes {
		if k.serverID == 0 {
			out = append(out, *r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Route < out[j].Route })
	return out
}

// SnapshotAll returns every record as kept - one per (server, route), retired
// ones included - sorted by route then server. For operators of the whole
// process only: it spans installations.
func (l *DeliveryLedger) SnapshotAll() []RouteDelivery {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]RouteDelivery, 0, len(l.routes))
	for _, r := range l.routes {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Route != out[j].Route {
			return out[i].Route < out[j].Route
		}
		return out[i].ServerID < out[j].ServerID
	})
	return out
}

// SnapshotTotals returns one process total per route, sorted by route: the counters
// of every server's record (and the unbound one) added once each. A total is
// failing while any current record of the route is failing; its channel and
// last error are the most recent failing record's. For operators of the whole
// process only; never use it to describe one server (SnapshotServer).
func (l *DeliveryLedger) SnapshotTotals() []RouteDelivery {
	l.mu.Lock()
	defer l.mu.Unlock()
	totals := map[string]*RouteDelivery{}
	shownFailureAt := map[string]time.Time{}
	for k, r := range l.routes {
		t, ok := totals[k.route]
		if !ok {
			t = &RouteDelivery{Route: k.route}
			totals[k.route] = t
		}
		t.Delivered += r.Delivered
		t.Failed += r.Failed
		t.Queued += r.Queued
		t.Journaled += r.Journaled
		t.Sent += r.Sent
		t.LatencySamples += r.LatencySamples
		t.totalQueueWaitMs += r.totalQueueWaitMs
		t.MaxQueueWaitMs = max(t.MaxQueueWaitMs, r.MaxQueueWaitMs)
		t.MaxDetectToDeliverMs = max(t.MaxDetectToDeliverMs, r.MaxDetectToDeliverMs)
		t.CleanupFailures += r.CleanupFailures
		t.AbandonedCleanup += r.AbandonedCleanup
		t.Dropped += r.Dropped
		t.Hidden += r.Hidden
		t.Unrouted += r.Unrouted
		t.Replayed += r.Replayed
		t.JournalFailures += r.JournalFailures
		t.Retries += r.Retries
		t.Expired += r.Expired
		t.Withheld += r.Withheld
		t.UnknownOutcomes += r.UnknownOutcomes
		t.Deferred += r.Deferred
		t.Reconciled += r.Reconciled
		t.Recovered += r.Recovered
		t.Responses += r.Responses
		t.AttemptedPositions += r.AttemptedPositions
		t.AmbiguousReplies += r.AmbiguousReplies
		t.RepeatConfirmations += r.RepeatConfirmations
		t.ReceiptsUnrecorded += r.ReceiptsUnrecorded
		t.ConfirmedInBatch += r.ConfirmedInBatch
		t.ConfirmedAfterReport += r.ConfirmedAfterReport
		t.ConfirmedReplayed += r.ConfirmedReplayed
		t.ConfirmedRecovered += r.ConfirmedRecovered
		t.ConfirmedUnattributed += r.ConfirmedUnattributed
		t.QueuedPve += r.QueuedPve
		t.ConfirmedPve += r.ConfirmedPve
		t.TerminalUnknown += r.TerminalUnknown
		for i, n := range r.reasons {
			t.reasons[i] += n
		}
		if t.Since.IsZero() || (!r.Since.IsZero() && r.Since.Before(t.Since)) {
			t.Since = r.Since
		}
		if r.retired {
			continue // totals only: a stopped worker's state is not current
		}
		t.OrphanedCards += r.OrphanedCards
		if r.LastSuccessAt.After(t.LastSuccessAt) {
			t.LastSuccessAt = r.LastSuccessAt
			t.LastQueueWaitMs, t.LastDetectToDeliverMs = r.LastQueueWaitMs, r.LastDetectToDeliverMs
			if t.ConsecutiveFailures == 0 {
				t.ChannelID = r.ChannelID
			}
		}
		if r.ConsecutiveFailures > 0 {
			// The total shows the most recent failing record; a configuration
			// fault anywhere outranks a transient failure.
			rFault, tFault := r.LastErrorClass == DeliveryConfigFault, t.LastErrorClass == DeliveryConfigFault
			first := t.ConsecutiveFailures == 0
			if first || (rFault && !tFault) || (rFault == tFault && r.LastFailureAt.After(shownFailureAt[k.route])) {
				t.LastErrorClass, t.LastError, t.ChannelID = r.LastErrorClass, r.LastError, r.ChannelID
				t.LastFaultKind = r.LastFaultKind
				shownFailureAt[k.route] = r.LastFailureAt
			}
			t.ConsecutiveFailures += r.ConsecutiveFailures
		}
		if r.LastFailureAt.After(t.LastFailureAt) {
			t.LastFailureAt = r.LastFailureAt
		}
	}
	out := make([]RouteDelivery, 0, len(totals))
	for _, t := range totals {
		if t.LatencySamples > 0 {
			t.AvgQueueWaitMs = t.totalQueueWaitMs / t.LatencySamples
		}
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Route < out[j].Route })
	return out
}
