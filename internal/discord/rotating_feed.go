package discord

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// rotatingFeedAPI is the narrow Discord surface RotatingFeed needs.
// *discordgo.Session satisfies it directly (FeedSession adds the idempotent
// nonce send); tests use a fake.
type rotatingFeedAPI interface {
	ChannelMessagesBulkDelete(channelID string, messages []string, options ...discordgo.RequestOption) error
	ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, options ...discordgo.RequestOption) (*discordgo.Message, error)
}

// singleMessageDeleter is the optional single-message delete used when only
// one card leaves the window (Discord's bulk delete needs 2+) and to recover
// individual cards after a failed bulk delete. *discordgo.Session implements it.
type singleMessageDeleter interface {
	ChannelMessageDelete(channelID, messageID string, options ...discordgo.RequestOption) error
}

// Feed delivery modes (KILLFEED_DELIVERY_MODE). FeedModeRotating is the
// production default and is unchanged; FeedModeImmediate must be enabled
// explicitly (docs/incidents/2026-09-26-P0-reliability.md, killfeed latency).
const (
	FeedModeRotating  = "rotating"
	FeedModeImmediate = "immediate"
)

// Immediate-mode failure pacing. A card that still fails after deliver's
// bounded in-call retries is re-attempted on a doubling timer (first
// feedRetryBase, capped at feedRetryMax) instead of waiting for the next event
// or interval. A configuration fault (unknown channel, missing access) pauses
// posting to that channel for feedFaultPause - no request per event - until
// the pause ends or the route moves to another channel.
var (
	feedRetryBase  = 2 * time.Second
	feedRetryMax   = 60 * time.Second
	feedFaultPause = 5 * time.Minute
)

// maxCleanupAttempts bounds retries of one failed card deletion.
const maxCleanupAttempts = 5

// Immediate-mode grouping. When more than one card is waiting, they go out
// together in one Discord message, newest last, within Discord's limits of 10
// embeds per message and 6000 characters across all of a message's embeds
// (feedMaxMessageChars keeps a margin under that). A single waiting card is
// posted alone at once; only when a burst is already in progress (two or more
// cards waiting, fewer than a full message) does the feed wait feedCoalesceWindow
// for the cards right behind them, so a download of hundreds of kills becomes
// tens of messages instead of hundreds of rate-limited posts.
const (
	feedMaxEmbedsPerMessage = 10
	feedMaxMessageChars     = 5500
)

var feedCoalesceWindow = 150 * time.Millisecond

// feedItem is one queued card with the timestamps the latency ledger needs.
type feedItem struct {
	embed      *discordgo.MessageEmbed
	detectedAt time.Time // when Champion read the ADM line (zero if unknown)
	enqueuedAt time.Time // when the durable write acked and the card was queued
	// nonce identifies this card to Discord for every attempt, so a retry of
	// a create that actually succeeded returns that message, not a duplicate.
	nonce string
	// journaled is set once the card is in the feed journal (immediate mode).
	journaled bool
	// solo keeps the card out of grouped messages: set when a grouped message
	// was rejected, so each of its cards is tried on its own and only a card
	// Discord rejects by itself is dropped.
	solo bool
	// replayed marks a card restored from the journal at start: before it is sent the journal
	// is read again, in case another process on the same feed settled it meanwhile. A card
	// rebuilt from the owed-card record is one too: what the stopped process did with the
	// original is not known.
	replayed bool
	// rebuilt marks a card made again from the owed-card record. Unlike a card restored from the
	// journal it carries a nonce Discord has never seen, so the nonce cannot stand in for a look
	// at the channel (feed_reconcile.go, needsProof).
	rebuilt bool
	// owed names the stored event this card is owed to (feed_owed.go). The card is recorded only
	// by the statement that removes that owed row; nil for every other card.
	owed *repository.OwedCardKey
	// unknown is set when a send of the card ended with no answer from Discord: the message
	// may exist (feed_reconcile.go). unknownAt is when that first happened. proved is set once
	// the channel was read and the card was not in it: it may be sent again.
	unknown   bool
	unknownAt time.Time
	proved    bool
	// viaHook: the unanswered send went through a webhook, which has no nonce.
	viaHook bool
	// attempts are the messages (first card, last card, size) this card was part of when a send
	// was not answered; attemptsLost when there were more than are kept.
	attempts     [4]feedAttempt
	attemptCount uint8
	attemptsLost bool
	// heldSince is when a look first failed to establish whether this unanswered card is in the
	// channel (zero: not held); heldWhy is the reason of the last such look.
	heldSince time.Time
	heldWhy   string
	// timing is the card's stage timestamps for the latency statistics
	// (killfeed.FeedLatency). Measurement only.
	timing killfeed.FeedTiming
}

// postedCard is a message currently shown in the channel (immediate mode):
// one card, or a group of cards posted together. cards is how many it holds
// (0 is read as 1, for cards restored from older journal rows).
type postedCard struct {
	id       string
	postedAt time.Time
	cards    int
}

func (c postedCard) count() int {
	if c.cards <= 0 {
		return 1
	}
	return c.cards
}

// windowCards is the number of cards the window's messages hold.
func windowCards(window []postedCard) int {
	n := 0
	for _, c := range window {
		n += c.count()
	}
	return n
}

// orphanCard is a card whose deletion failed; it is retried, never forgotten.
type orphanCard struct {
	channelID, id string
	attempts      int
}

// RotatingFeed batches embeds and flushes them to a channel on a fixed
// interval: delete the previous cycle's messages, then post up to maxItems
// of the most recently enqueued embeds. A quiet cycle (nothing enqueued)
// still deletes the previous batch on schedule and posts nothing - the
// channel can sit empty until the next item arrives, a deliberate
// consequence of a fixed-interval cycle rather than a "post once N
// accumulate" one.
//
// Immediate mode (SetMode(FeedModeImmediate)) keeps the same presentation -
// at most maxItems cards, none older than about one interval, the channel
// empty after a quiet interval - but posts each card as soon as it is queued
// and removes the oldest cards when the window is full, so a kill reaches
// Discord in seconds instead of waiting up to a whole interval. Cards that are
// waiting together are posted together, in one message (up to
// feedMaxEmbedsPerMessage of them, feedMaxMessageChars in all), still in
// order; a single waiting card is posted alone at once. The window counts
// cards, not messages, and removes whole messages: with maxItems cards shown
// and a group of n arriving, the oldest messages holding at least n cards are
// deleted first.
//
// Delivery guarantees (both modes): cards are posted in queue order, from
// this feed's own goroutine (never the ADM pipeline). A transient failure
// stops the batch and keeps the failed card and everything after it, in
// order, for the next attempt. Each message carries a Discord nonce (the first
// card's), so a retried create never produces a second message - and a
// retried group returns the message with the cards it already holds, which
// the feed then marks posted without re-sending. A card is counted delivered
// only after Discord confirms it. In immediate mode with a journal
// (SetJournal) every card is also recorded in the database before it is
// posted, so a crash does not lose it: the next start replays it (see
// restore). Without a journal - and in rotating mode, which never journals -
// undelivered cards live in memory only and a crash (not a graceful shutdown,
// which flushes) loses them; the events themselves are durable either way.
type RotatingFeed struct {
	api         rotatingFeedAPI
	store       SetupStore
	guildID     string
	channelIDFn func(*GuildSetup) string
	interval    time.Duration
	maxItems    int
	route       string // delivery-ledger route name (KILLFEED, DEATH_FEED)
	// scope is the game server this feed's delivery results belong to in the
	// ledger (SetDeliveryScope). Unset, results carry no server binding.
	scope DeliveryScope
	mode  string
	// maxCardsPerMessage caps an immediate-mode grouped message (default
	// feedMaxEmbedsPerMessage; 1 posts every card on its own).
	maxCardsPerMessage int

	mu            sync.Mutex
	pending       []feedItem
	stopped       bool // Run has returned; see undeliveredAtStop
	lastMsgIDs    []string
	lastChannelID string
	window        []postedCard // immediate mode: cards currently shown, oldest first
	orphans       []orphanCard // cards whose deletion failed, retried each attempt
	retryDelay    time.Duration
	retryTimer    *time.Timer
	faultChannel  string
	faultUntil    time.Time
	// replyTextDiffers: Discord has answered this feed with a card whose text was not the text
	// that was sent (carriedBy). From then on a reply is taken by its number of cards.
	replyTextDiffers bool
	// lastCycleAt is when the last rotating cycle ran (zero before the first).
	lastCycleAt time.Time
	// journalFailedAt is when a journal operation last failed, journalOKAt when one last
	// succeeded: the journal is FAILING while the failure is the more recent of the two.
	journalFailedAt, journalOKAt time.Time

	journal    FeedJournal // optional; see SetJournal
	journalKey string
	// rotatingJournal: a rotating feed records its cards too (SetRotatingJournal).
	rotatingJournal bool
	// intentRetryAt: after a failed intent write, producers are not made to wait again before this.
	intentRetryAt time.Time
	// owedUnsettled: owed rows of cards that ended (posted or dropped) without ever being
	// recorded and whose row could not be closed then; closed on a later pass (feed_owed.go).
	owedUnsettled []repository.OwedCardKey
	// rebuiltProofs is, per message, the embeds that have proved a rebuilt card
	// (feed_reconcile.go, findRebuilt). Guarded by mu.
	rebuiltProofs map[string]map[int]bool
	// unresolved are cards that were sent, never answered, could not be looked for and have
	// stepped aside (feed_reconcile.go); unresolvedLookAt is when they are looked for next.
	unresolved       []feedItem
	unresolvedLookAt time.Time
	// restored is set once Run has read the journal (restore). Until then ownNonces holds the
	// nonces of cards this process recorded itself, so that the read does not hand one of
	// them back as a card left by an earlier process.
	restored  bool
	ownNonces map[string]bool
	// latencyServerID names the server in the latency statistics for cards that
	// do not carry one (cards restored from the journal after a restart).
	latencyServerID int64

	// routeChannelFn, when set, is consulted first each flush (the
	// installation route model - see KillfeedPublisher.RouteChannelID); an
	// empty result falls back to the legacy GuildSetup field below, so
	// guilds without a configured route behave exactly as before.
	routeChannelFn func() string
	// routeLookupFn is routeChannelFn with the lookup's own outcome kept apart: found false means
	// no route is configured, an error means the route could not be read. When set it is used
	// instead of routeChannelFn, and the feed can then tell "no route" from "could not look".
	routeLookupFn func() (channelID string, found bool, err error)

	wake chan struct{}
	done chan struct{}
	// journalParent is the parent of every journal operation's context; a stop cancels it
	// feedStopJournalGrace after its deadline (journalContext).
	journalParent context.Context
	cancelJournal context.CancelFunc
	journalTimer  *time.Timer
	// started closes when Run has read the journal and recorded what was queued before it
	// (Started). Nil for a feed not built by NewRotatingFeed.
	started     chan struct{}
	startedOnce sync.Once

	// Bounded stop (feed_stop.go). stopCh closes when the stop begins; stopDeadline is when the
	// last pass must have ended (zero until then); sendCtx is carried by every request and is
	// cancelled at the deadline.
	stopCh       chan struct{}
	stopOnce     sync.Once
	stopDeadline time.Time
	// rateLimitedUntil is the end of a Retry-After the feed has not waited out yet (zero: none).
	rateLimitedUntil time.Time
	sendCtx          context.Context
	cancelSend       context.CancelFunc
	stopTimer        *time.Timer
}

// SetRouteChannelResolver attaches the installation-route lookup that takes
// priority over the legacy GuildSetup channel. Optional.
func (f *RotatingFeed) SetRouteChannelResolver(fn func() string) {
	if f == nil {
		return
	}
	f.routeChannelFn = fn
}

// SetRouteLookup attaches the installation-route lookup in the form that keeps its outcome:
// found false is "no route configured", an error is "the route could not be read". The channel
// is chosen exactly as with SetRouteChannelResolver (a route first, the legacy channel when the
// lookup gives none); the outcome is only recorded as destination evidence. Optional.
func (f *RotatingFeed) SetRouteLookup(fn func() (channelID string, found bool, err error)) {
	if f == nil {
		return
	}
	f.routeLookupFn = fn
}

// SetLatencyServerID names the game server this feed belongs to in the latency
// statistics. Optional; measurement only.
func (f *RotatingFeed) SetLatencyServerID(serverID int64) {
	if f != nil {
		f.latencyServerID = serverID
	}
}

// SetDeliveryScope binds this feed's delivery results (success, failure,
// cleanup, replay) to one server's worker run, so they are read as evidence
// about that server only. Must be called before Run.
func (f *RotatingFeed) SetDeliveryScope(scope DeliveryScope) {
	if f != nil {
		f.scope = scope
	}
}

// SetRoute names this feed in the delivery ledger (default KILLFEED).
func (f *RotatingFeed) SetRoute(route string) {
	if f == nil || route == "" {
		return
	}
	f.route = route
}

// SetMaxCardsPerMessage caps how many waiting cards an immediate-mode message
// may carry (1..feedMaxEmbedsPerMessage; 1 disables grouping). Must be called
// before Run.
func (f *RotatingFeed) SetMaxCardsPerMessage(n int) {
	if f == nil {
		return
	}
	if n < 1 {
		n = 1
	}
	if n > feedMaxEmbedsPerMessage {
		n = feedMaxEmbedsPerMessage
	}
	f.maxCardsPerMessage = n
}

// SetMode selects FeedModeRotating (default) or FeedModeImmediate. Must be
// called before Run.
func (f *RotatingFeed) SetMode(mode string) {
	if f == nil {
		return
	}
	if mode == FeedModeImmediate {
		f.mode = FeedModeImmediate
		return
	}
	f.mode = FeedModeRotating
}

// Mode returns the active delivery mode.
func (f *RotatingFeed) Mode() string {
	if f == nil {
		return ""
	}
	return f.mode
}

// NewRotatingFeed creates a feed. channelIDFn extracts the relevant channel
// field from GuildSetup (e.g. KillfeedChannelID or DeathChannelID) so the
// same type serves both channels.
func NewRotatingFeed(api rotatingFeedAPI, store SetupStore, guildID string, channelIDFn func(*GuildSetup) string, interval time.Duration, maxItems int) *RotatingFeed {
	return &RotatingFeed{api: api, store: store, guildID: guildID, channelIDFn: channelIDFn, interval: interval, maxItems: maxItems,
		route: "KILLFEED", mode: FeedModeRotating, maxCardsPerMessage: feedMaxEmbedsPerMessage, wake: make(chan struct{}, 1), done: make(chan struct{}), started: make(chan struct{}),
		stopCh: make(chan struct{})}
}

// Enqueue appends an embed to the current cycle's pending batch. Safe to
// call concurrently with Run's ticker goroutine.
func (f *RotatingFeed) Enqueue(embed *discordgo.MessageEmbed) {
	f.EnqueueDetected(embed, time.Time{})
}

// EnqueueDetected is Enqueue with the time Champion read the source ADM line,
// so the ledger can report detect->deliver latency. It never blocks: in
// immediate mode it only wakes Run's goroutine.
func (f *RotatingFeed) EnqueueDetected(embed *discordgo.MessageEmbed, detectedAt time.Time) {
	f.EnqueueTimed(embed, killfeed.FeedTiming{ParsedAt: detectedAt})
}

// EnqueueTimed is EnqueueDetected with every stage timestamp the engine knows
// for the card's event (killfeed.TimingOf), so the latency statistics can
// split the trip into its stages. It never waits for Discord. With a journal
// it waits for one bounded write - the card's durable intent (recordIntent) -
// so the caller is answered only after its card can survive a crash.
func (f *RotatingFeed) EnqueueTimed(embed *discordgo.MessageEmbed, timing killfeed.FeedTiming) {
	f.EnqueueCard(embed, timing, CardIntent{})
}

// EnqueueCard is EnqueueTimed for the card of a stored event that has an owed row (feed_owed.go):
// the card's intent is recorded by the statement that removes that row, so the event gets one
// recorded card whoever asks, and the answer says what became of this one. A card that was not
// queued (CardElsewhere, CardLater) is not this feed's any more. With no owed row in the intent
// it is EnqueueTimed.
func (f *RotatingFeed) EnqueueCard(embed *discordgo.MessageEmbed, timing killfeed.FeedTiming, intent CardIntent) killfeed.CardHandoff {
	if f == nil || embed == nil {
		return killfeed.CardNotTaken
	}
	now := time.Now()
	if intent.Recovered {
		// As a card replayed from the journal: it keeps when its event was detected, and it is
		// not a sample of this process's read-to-post latency or of any batch it read.
		timing = killfeed.FeedTiming{ParsedAt: timing.ParsedAt}
	}
	item := feedItem{embed: embed, detectedAt: timing.ParsedAt, enqueuedAt: now, nonce: newCardNonce(), timing: timing}
	if intent.Recovered {
		item.timing = killfeed.FeedTiming{}
	}
	handoff := killfeed.CardNotTaken
	claims := f.claimJournal()
	switch {
	case intent.Owed != nil && claims != nil:
		item.owed = intent.Owed
		if intent.Recovered {
			item.replayed, item.rebuilt = true, true
			if !intent.OwedAt.IsZero() {
				item.enqueuedAt = intent.OwedAt // the stale policy counts from when the event was stored
			}
		}
		handoff = f.claimIntent(claims, &item, intent.Recovered)
		if handoff == killfeed.CardElsewhere || handoff == killfeed.CardLater {
			return handoff
		}
	case intent.Recovered:
		// A rebuilt card is only ever queued under the one claim of its owed row. This feed
		// cannot make it (no record): the row stays as it is.
		return killfeed.CardLater
	default:
		f.recordIntent(&item)
	}
	if intent.Recovered {
		Deliveries.recordRecovered(f.scope, f.route, 1)
	}
	f.mu.Lock()
	stopped := f.stopped
	if !stopped {
		f.pending = append(f.pending, item)
	}
	f.mu.Unlock()
	Deliveries.recordQueued(f.scope, f.route, 1)
	if stopped {
		// Run has returned: nothing will ever post from the queue again.
		f.undeliveredAtStop([]feedItem{item})
		return handoff
	}
	killfeed.Batches.CardQueued(timing, now)
	if f.mode == FeedModeImmediate {
		f.poke()
	}
	return handoff
}

func (f *RotatingFeed) poke() {
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// newCardNonce returns a 20-character random nonce (Discord allows up to 25).
func newCardNonce() string {
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// Run ticks flush() on the configured interval until ctx is done, then does
// one final flush before returning so a graceful shutdown/redeploy never
// silently drops whatever was enqueued since the last cycle (up to
// interval's worth of kills/deaths would otherwise vanish - never posted,
// even though they were already persisted to the database). Intended to be
// started as its own goroutine for the lifetime of a server worker.
func (f *RotatingFeed) Run(ctx context.Context) {
	if f == nil {
		return
	}
	defer close(f.done)
	defer f.stopRetryTimer()
	// Every request carries the feed's send context; it ends with Run, and at the stop deadline.
	defer f.openSendContext()()
	defer context.AfterFunc(ctx, f.beginStop)()
	f.restore()
	f.journalPending()
	if f.started != nil {
		f.startedOnce.Do(func() { close(f.started) })
	}
	if f.mode == FeedModeImmediate {
		f.poke() // replayed cards go out now, not on the next event
	}
	ticker := time.NewTicker(f.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// The last pass is bounded (feed_stop.go): what does not fit before its deadline
			// is kept for the next start, not waited for and not sent late.
			f.beginStop()
			if f.mode == FeedModeImmediate {
				f.postImmediate()
			} else {
				f.flush()
			}
			// From here nothing posts. Whatever is still queued - a card that failed
			// in the final attempt, or one that arrived during it - is accounted
			// for, never silently forgotten.
			f.mu.Lock()
			f.stopped = true
			left := append(f.unresolved, f.pending...) // held cards stay recorded for the next start
			f.pending, f.unresolved = nil, nil
			f.mu.Unlock()
			f.undeliveredAtStop(left)
			return
		case <-f.wake:
			f.postImmediate()
		case <-ticker.C:
			if f.mode == FeedModeImmediate {
				f.expireImmediate(time.Now())
				f.channelID()     // refresh the destination evidence of a quiet feed, once per interval
				f.postImmediate() // anything a failed post left pending
				f.purgeJournal()
			} else {
				f.flush()
				if f.journaling() {
					f.purgeJournal()
				}
			}
		}
	}
}

// undeliveredAtStop accounts for cards this feed can no longer post because Run
// has ended. With a journal (immediate mode) they are recorded there, so the
// next start replays them. Otherwise they are counted as dropped and logged:
// the events themselves are stored, only their cards are not shown.
func (f *RotatingFeed) undeliveredAtStop(items []feedItem) {
	if len(items) == 0 {
		return
	}
	if f.journaling() {
		f.mu.Lock()
		f.pending = append(f.pending, items...)
		f.mu.Unlock()
		f.journalPending()
		f.mu.Lock()
		unsaved := 0
		for _, it := range f.pending {
			if !it.journaled {
				unsaved++
			}
		}
		f.pending = nil
		f.mu.Unlock()
		Deliveries.recordDeferred(f.scope, f.route, len(items)-unsaved)
		if unsaved == 0 {
			slog.Info("component=discord", "msg", "feed stopped with cards waiting; recorded for replay at the next start", "route", f.route, "server_id", f.scope.serverID, "cards", len(items))
			return
		}
		Deliveries.recordDropped(f.scope, f.route, unsaved)
		slog.Error("component=discord", "msg", "feed stopped with cards that could not be recorded for replay", "route", f.route, "server_id", f.scope.serverID, "cards", unsaved)
		return
	}
	Deliveries.recordDropped(f.scope, f.route, len(items))
	slog.Warn("component=discord", "msg", "feed stopped with undelivered cards; the events are stored, their cards will not be posted", "route", f.route, "server_id", f.scope.serverID, "cards", len(items))
}

// Backlog reports the cards waiting to be posted and when the oldest of them
// was queued (zero when none). Memory only.
func (f *RotatingFeed) Backlog() (waiting int, oldest time.Time) {
	if f == nil {
		return 0, time.Time{}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, it := range f.pending {
		if oldest.IsZero() || it.enqueuedAt.Before(oldest) {
			oldest = it.enqueuedAt
		}
	}
	return len(f.pending), oldest
}

// FeedHealth is what one feed holds right now: a reading, not a count since some start. Every
// number is about this feed's own cards in this process's memory.
type FeedHealth struct {
	Route    string
	ServerID int64
	Mode     string // FeedModeRotating | FeedModeImmediate
	// Pending is the cards waiting to be posted, OldestPendingAt when the oldest of them was
	// queued (zero when none).
	Pending         int
	OldestPendingAt time.Time
	// MemoryOnly is how many of Pending have no durable record yet: a forced stop now would lose
	// their cards (never their events). Zero when every waiting card is recorded.
	MemoryOnly int
	// Uncertain is how many of Pending were sent and never answered: Discord may hold them.
	Uncertain int
	// Held is how many of Uncertain cannot be looked for now (the channel cannot be read) and
	// are therefore not sent again; HeldReason is why. Unresolved is the cards that stepped
	// aside for that reason so the feed could go on, OldestUnresolvedAt when the oldest of them
	// was queued. They are looked for again and settled when the channel can be read.
	Held               int
	HeldReason         string
	Unresolved         int
	OldestUnresolvedAt time.Time
	// Shown is the cards this feed currently has in its channel.
	Shown int
	// Journal is the durable card record's state: OFF (none attached, or this mode does not
	// record), OK, or FAILING (its last operation failed; delivery continues from memory).
	Journal         string
	JournalFailedAt time.Time
	// Interval is the feed's cycle; LastCycleAt when the last rotating cycle ran (zero before
	// the first). A rotating feed posts at LastCycleAt+Interval: waiting until then is intended.
	Interval    time.Duration
	LastCycleAt time.Time
	// PausedUntil is set while posting to the current channel is paused after a configuration
	// fault, NextRetry while a transient failure is waiting for its retry.
	PausedUntil time.Time
	Stopped     bool
	ObservedAt  time.Time
}

// Feed journal states (FeedHealth.Journal).
const (
	FeedJournalOff     = "OFF"
	FeedJournalOK      = "OK"
	FeedJournalFailing = "FAILING"
)

// Health reads what the feed holds now. Memory only; safe from any goroutine.
func (f *RotatingFeed) Health() FeedHealth {
	if f == nil {
		return FeedHealth{}
	}
	h := FeedHealth{Route: f.route, ServerID: f.scope.serverID, Mode: f.mode, Interval: f.interval, Journal: FeedJournalOff, ObservedAt: time.Now()}
	f.mu.Lock()
	defer f.mu.Unlock()
	h.Pending, h.Stopped, h.LastCycleAt = len(f.pending), f.stopped, f.lastCycleAt
	recording := f.recording()
	for _, it := range f.pending {
		if h.OldestPendingAt.IsZero() || it.enqueuedAt.Before(h.OldestPendingAt) {
			h.OldestPendingAt = it.enqueuedAt
		}
		if !recording || !it.journaled {
			h.MemoryOnly++
		}
		if it.unknown {
			h.Uncertain++
		}
		if !it.heldSince.IsZero() && !it.proved {
			h.Held++
			h.HeldReason = it.heldWhy
		}
	}
	h.Unresolved = len(f.unresolved)
	for _, it := range f.unresolved {
		if h.OldestUnresolvedAt.IsZero() || it.enqueuedAt.Before(h.OldestUnresolvedAt) {
			h.OldestUnresolvedAt = it.enqueuedAt
		}
		if h.HeldReason == "" {
			h.HeldReason = it.heldWhy
		}
	}
	if f.mode == FeedModeImmediate {
		h.Shown = windowCards(f.window)
	} else {
		h.Shown = len(f.lastMsgIDs)
	}
	if recording {
		h.Journal = FeedJournalOK
		// A failure at the same clock reading as the last success is the later of the two: a
		// journal is not reported healthy on a tie.
		if !f.journalFailedAt.IsZero() && !f.journalFailedAt.Before(f.journalOKAt) {
			h.Journal, h.JournalFailedAt = FeedJournalFailing, f.journalFailedAt
		}
	}
	if !f.faultUntil.IsZero() && h.ObservedAt.Before(f.faultUntil) {
		h.PausedUntil = f.faultUntil
	}
	return h
}

// Started is closed once Run has finished starting: the journal was read and the cards queued
// before that are recorded. From then on the feed's journal operations are those of its passes.
func (f *RotatingFeed) Started() <-chan struct{} {
	if f == nil {
		return nil
	}
	return f.started
}

// WaitDone blocks until Run has returned, including its final on-shutdown
// flush. Callers must only call this after Run's ctx is cancelled (or about
// to be) - see App.shutdown, which mirrors the same pattern already used to
// drain PersistenceQueue before the process exits.
func (f *RotatingFeed) WaitDone() {
	if f == nil {
		return
	}
	<-f.done
}

// channelID resolves where this feed posts now and records how it was resolved as the server's
// destination evidence (delivery ledger). The lookups are the ones the feed already made before
// that evidence existed: nothing is asked of Discord.
func (f *RotatingFeed) channelID() string {
	id, how := f.destination()
	Deliveries.recordDestination(f.scope, f.route, how, id)
	return id
}

// destination is the channel this feed posts to and how it was chosen: the installation route
// first, the legacy stored channel when the route gives none (only a feed bound to a guild has
// one). how is DestinationRoute, DestinationLegacy, DestinationNone, or - when the route could
// not be read and no legacy channel answered - DestinationLookupFailed.
func (f *RotatingFeed) destination() (channelID, how string) {
	lookupFailed := false
	switch {
	case f.routeLookupFn != nil:
		id, found, err := f.routeLookupFn()
		if err == nil && found && id != "" {
			return id, DestinationRoute
		}
		lookupFailed = err != nil
	case f.routeChannelFn != nil:
		if id := f.routeChannelFn(); id != "" {
			return id, DestinationRoute
		}
	}
	if f.store != nil && f.guildID != "" {
		if setup, err := f.store.Get(f.guildID); err == nil && setup != nil {
			if id := f.channelIDFn(setup); id != "" {
				return id, DestinationLegacy
			}
		} else if err != nil {
			lookupFailed = true
		}
	}
	if lookupFailed {
		return "", DestinationLookupFailed
	}
	return "", DestinationNone
}

func (f *RotatingFeed) send(channelID string, it feedItem) (*discordgo.Message, error) {
	return f.sendGroup(channelID, []feedItem{it})
}

// sendGroup posts items together as one message, under the first item's
// nonce, and records every item as delivered when Discord accepts it. The
// caller checks the returned message's embed count: a message that already
// existed (nonce) holds the cards of the attempt that created it.
func (f *RotatingFeed) sendGroup(channelID string, items []feedItem) (*discordgo.Message, error) {
	embeds := make([]*discordgo.MessageEmbed, len(items))
	for i, it := range items {
		embeds[i] = it.embed
	}
	data := &discordgo.MessageSend{
		Embeds: embeds,
		AllowedMentions: &discordgo.MessageAllowedMentions{
			Parse: []discordgo.AllowedMentionType{},
		},
	}
	nonce := items[0].nonce
	var msg *discordgo.Message
	var err error
	callStart := time.Now()
	// Every attempt (deliver's in-call retries and later re-queues) reuses the card's
	// nonce: Discord returns the existing message for a create that already succeeded.
	nos, withOptions := f.api.(nonceOptionSender)
	ns, withNonce := f.api.(nonceSender)
	err = deliverBounded(f.scope, f.route, channelID, f.bound(), func() error {
		var m *discordgo.Message
		var e error
		switch {
		case nonce != "" && withOptions:
			m, e = nos.ChannelMessageSendNonceOptions(channelID, data, nonce, f.requestOptions()...)
		case nonce != "" && withNonce:
			m, e = ns.ChannelMessageSendNonce(channelID, data, nonce)
		default:
			m, e = f.api.ChannelMessageSendComplex(channelID, data, f.requestOptions()...)
		}
		msg = m
		return e
	})
	if err != nil {
		if !withNonce && !withOptions || nonce == "" {
			msg = nil // as deliverMessageScoped: no message on failure
		}
		return msg, err
	}
	now := time.Now()
	oldest := items[0].enqueuedAt
	for i, it := range items {
		if i > 0 {
			// deliver counted the request; the ledger counts cards delivered.
			Deliveries.recordSuccess(f.scope, f.route, channelID)
		}
		Deliveries.recordLatency(f.scope, f.route, it.detectedAt, it.enqueuedAt, now)
		timing := it.timing
		if timing.ParsedAt.IsZero() {
			timing.ParsedAt = it.detectedAt
		}
		if timing.ServerID == 0 {
			timing.ServerID = f.latencyServerID
		}
		killfeed.FeedLatency.Record(f.route, timing, it.enqueuedAt, now)
		killfeed.Batches.CardPosted(timing, now)
		if it.enqueuedAt.Before(oldest) {
			oldest = it.enqueuedAt
		}
	}
	if f.mode == FeedModeImmediate {
		// One line per message so a staging run can compute p50/p95/p99 per
		// stage from the logs (the ledger keeps only avg/max/last).
		detectMs := int64(-1)
		if !items[0].detectedAt.IsZero() {
			detectMs = now.Sub(items[0].detectedAt).Milliseconds()
		}
		slog.Info("component=discord", "msg", "feed card delivered", "route", f.route, "cards", len(items),
			"queue_ms", callStart.Sub(oldest).Milliseconds(), "discord_ms", now.Sub(callStart).Milliseconds(),
			"detect_to_publish_ms", detectMs)
	}
	return msg, nil
}

// deliverItems posts items strictly in order and returns the posted message
// IDs, the items still to deliver (the failed one and everything after it, in
// order) and the failure class that stopped it ("" when all were handled). A
// payload Discord rejects outright (400) is dropped - retrying cannot fix it -
// and recorded in the ledger.
func (f *RotatingFeed) deliverItems(channelID string, items []feedItem) (ids []string, retry []feedItem, stopClass string) {
	for i, it := range items {
		if f.pastStopDeadline() {
			// Stopping, and out of time: nothing more is sent by this feed.
			return ids, items[i:], deliveryDeferred
		}
		if ok, _ := f.awaitRateLimit(); !ok {
			return ids, items[i:], DeliveryRateLimited
		}
		msg, err := f.send(channelID, it)
		if err != nil {
			class := ClassifyDeliveryError(err)
			slog.Warn("component=discord", "msg", "feed publish failed", "route", f.route, "channel_id", channelID, "class", class, "err", err.Error())
			if class == DeliveryRejected {
				f.journalDropped([]feedItem{it}, dropRejected)
				continue
			}
			if unansweredSend(err) {
				markUnknown(items[i:], 1, time.Now(), isWebhookUnknown(err))
			}
			return ids, items[i:], class
		}
		ids = append(ids, msg.ID)
		f.journalPosted(it, channelID, msg.ID, time.Now())
	}
	return ids, nil, ""
}

// flush deletes the previous batch, then posts up to maxItems of the most
// recently enqueued embeds as the new batch.
func (f *RotatingFeed) flush() {
	if f.api == nil {
		return
	}
	// Cards restored from the journal that another process settled meanwhile are not sent,
	// and every card of the cycle is recorded before the cycle decides about it.
	f.settleReplayed()
	f.journalPending()
	f.mu.Lock()
	items := f.pending
	f.pending = nil
	lastIDs := f.lastMsgIDs
	lastChannel := f.lastChannelID
	f.lastCycleAt = time.Now()
	f.mu.Unlock()

	f.retryOrphans()
	if len(lastIDs) > 0 && lastChannel != "" {
		cards := make([]postedCard, len(lastIDs))
		for i, id := range lastIDs {
			cards[i] = postedCard{id: id}
		}
		f.deleteCards(lastChannel, cards)
	}

	channelID := f.channelID()
	if channelID == "" {
		f.mu.Lock()
		f.lastMsgIDs = nil
		f.lastChannelID = ""
		f.mu.Unlock()
		if len(items) > 0 {
			// Nowhere to post this cycle. Counted, so it is never mistaken for
			// a delivery or for a card still waiting.
			Deliveries.recordUnrouted(f.scope, f.route, len(items))
			f.journalDropped(items, dropUnrouted)
		}
		return
	}

	// A card whose earlier send was never answered may be in the channel already: it is
	// looked for before it is sent again, and if found it is part of this batch as it is.
	known := make(map[string]bool, len(lastIDs))
	for _, id := range lastIDs {
		known[id] = true // the batch just taken down (or not yet, if its delete failed)
	}
	f.mu.Lock()
	for _, o := range f.orphans {
		known[o.id] = true
	}
	f.mu.Unlock()
	proven := f.relookUnresolved(channelID) // cards that stepped aside earlier (they re-queue for the next cycle)
	items, found := f.proveUncertain(channelID, items, known)
	proven = append(proven, found...)
	// A card that was sent, not answered and cannot be looked for is not part of this cycle:
	// it is not sent again on a guess (feed_reconcile.go).
	var held []feedItem
	now := time.Now()
	sendable := items[:0:0]
	for _, it := range items {
		if it.needsProof(now) {
			held = append(held, it)
			continue
		}
		sendable = append(sendable, it)
	}
	items = sendable
	limit := f.maxItems - windowCards(proven)
	if limit < 0 {
		limit = 0
	}
	if len(items) > limit {
		// The display limit: only the newest maxItems cards of a cycle are
		// shown. The rest are hidden by policy and counted as such - and
		// closed in the journal, so no later start shows them.
		Deliveries.recordHidden(f.scope, f.route, len(items)-limit)
		f.journalDropped(items[:len(items)-limit], dropHiddenByDisplayCap)
		items = items[len(items)-limit:]
	}

	newIDs, retry, _ := f.deliverItems(channelID, items)
	for _, p := range proven {
		newIDs = append(newIDs, p.id)
	}

	f.mu.Lock()
	f.lastMsgIDs = newIDs
	f.lastChannelID = channelID
	if len(held)+len(retry) > 0 {
		// Undelivered items go ahead of anything enqueued meanwhile; the
		// next flush still trims to the newest maxItems.
		f.pending = append(append(held, retry...), f.pending...)
	}
	closed := f.shelveHeldLocked(time.Now())
	f.mu.Unlock()
	f.closeUnknown(closed)
}

// postImmediate (immediate mode) posts every pending card, strictly in order,
// grouping the cards that are waiting together into one message (nextGroup),
// and keeps the channel at most maxItems managed cards by deleting the oldest
// messages before posting the next one. If deletion fails, the pending cards
// stay in order (and in the journal) until cleanup succeeds. Unlike the
// rotating cycle it never skips a card because others are waiting: every
// event is delivered (bounded only by maxPendingCards, whose overflow is
// counted, never silent).
func (f *RotatingFeed) postImmediate() {
	if f.api == nil {
		return
	}
	f.retryOrphans()
	f.settleReplayed()
	f.journalPending()
	f.mu.Lock()
	waiting := len(f.pending)
	relook := len(f.unresolved) > 0 && !time.Now().Before(f.unresolvedLookAt)
	f.mu.Unlock()
	if waiting == 0 && !relook {
		return
	}
	// The route lookup can be a database read. It runs without f.mu, which
	// EnqueueTimed needs: a slow lookup must never stall the persistence path.
	// The destination is resolved afresh on every pass, right before posting,
	// and only this goroutine posts, so order is unchanged.
	channelID := f.channelID()
	if relook && channelID != "" {
		// Cards that stepped aside: found ones join the window, absent ones re-queue in front.
		shown := f.relookUnresolved(channelID)
		f.mu.Lock()
		f.mergeShownLocked(shown)
		if len(f.unresolved) > 0 && len(f.pending) == 0 {
			f.scheduleRetryLocked(feedUnresolvedLook)
		}
		f.mu.Unlock()
	}
	f.mu.Lock()
	if len(f.pending) == 0 {
		f.mu.Unlock()
		return
	}
	if channelID == "" {
		dropped := f.boundPendingLocked()
		f.mu.Unlock()
		f.journalDropped(dropped, dropBacklogOverflow)
		return // nowhere to post yet: cards wait
	}
	if channelID == f.faultChannel && time.Now().Before(f.faultUntil) {
		// Configuration fault on this channel: no request per event. Cards
		// wait for the channel to be repaired or re-routed.
		dropped := f.boundPendingLocked()
		f.mu.Unlock()
		f.journalDropped(dropped, dropBacklogOverflow)
		return
	}
	var moved []postedCard
	oldChannel := f.lastChannelID
	if oldChannel != "" && oldChannel != channelID {
		// The route moved: cards in the old channel are no longer this
		// feed's window. Delete them like the rotating cycle would.
		moved, f.window = f.window, nil
	}
	f.lastChannelID = channelID
	f.mu.Unlock()
	f.deleteCards(oldChannel, moved)
	headHeld := !f.proveUncertainPending(channelID)

	stopClass := ""
	coalesced := false
	rerouted := false
	var owed time.Duration // a Retry-After still to wait before the next request
	for round := 0; ; round++ {
		if headHeld {
			// The card at the head was sent, not answered, and cannot be looked for now: it
			// is not sent again, and the cards behind it wait for it (feed_reconcile.go).
			stopClass = deliveryUncertainHeld
			break
		}
		// A burst in progress (more than one card waiting, fewer than a full
		// message): give the cards right behind them a moment to arrive, so
		// they share the message - once per pass. A single card never waits.
		f.mu.Lock()
		waiting := len(f.pending)
		f.mu.Unlock()
		if f.pastStopDeadline() {
			stopClass = deliveryDeferred // stopping and out of time: the cards stay recorded
			break
		}
		if !coalesced && waiting > 1 && waiting < f.maxCardsPerMessage && feedCoalesceWindow > 0 && f.stopDeadlineNow().IsZero() {
			coalesced = true
			time.Sleep(feedCoalesceWindow)
		}
		if round > 0 && waiting > 0 && f.stopDeadlineNow().IsZero() {
			// This pass has been at work since it resolved its channel, and more cards wait
			// (a pass with nothing left costs no lookup). If the route has moved meanwhile,
			// what is still waiting belongs in the new channel: the pass ends
			// here, and the next one - which clears the old channel first - sends it there.
			// (Not while stopping: there is no next pass, and the cards go where this one began.)
			if id, _ := f.destination(); id != "" && id != channelID {
				rerouted = true
				break
			}
		}
		// A card enqueued while this loop runs must be journaled before it
		// is posted, or a restart would replay it (no-op when all are).
		f.journalPending()
		f.mu.Lock()
		if len(f.pending) == 0 {
			f.mu.Unlock()
			break
		}
		group := f.nextGroupLocked()
		if len(group) == 0 {
			// The card at the head must be looked for before it is sent: rebuilt from the
			// owed-card record after this pass looked at the channel, or sent earlier and not
			// answered. If the look cannot settle it, the pass ends here and the card waits.
			f.mu.Unlock()
			if f.proveUncertainPending(channelID) {
				continue
			}
			stopClass = deliveryUncertainHeld
			break
		}
		// An earlier expiration or route cleanup may have failed. Such a
		// card is still visible even if no longer in window; do not create
		// another card on this channel until the orphan is actually gone.
		blocked := false
		for _, o := range f.orphans {
			if o.channelID == channelID {
				blocked = true
				break
			}
		}
		// Room for the group: the oldest whole messages whose cards make up
		// the overflow.
		var evict []postedCard
		if f.maxItems > 0 {
			over := windowCards(f.window) + len(group) - f.maxItems
			for _, c := range f.window {
				if over <= 0 {
					break
				}
				evict = append(evict, c)
				over -= c.count()
			}
		}
		f.mu.Unlock()
		if blocked {
			stopClass = "CLEANUP_PENDING"
			break
		}
		if len(evict) > 0 {
			// Delete first, *then* publish. A failed deletion must neither
			// remove the message from our window nor mark its journal rows
			// removed. The pending cards stay queued, preserving both order
			// and crash replay. This is a hard per-channel capacity gate.
			ids := make([]string, len(evict))
			for i, c := range evict {
				ids[i] = c.id
			}
			failed := f.deleteIDs(channelID, ids)
			gone := without(ids, failed)
			f.journalRemoved(gone)
			f.mu.Lock()
			f.window = withoutCards(f.window, gone)
			f.mu.Unlock()
			if len(failed) != 0 {
				Deliveries.recordCleanup(f.scope, f.route, len(failed), len(failed))
				stopClass = "CLEANUP_FAILED"
				break
			}
		}

		if ok, wait := f.awaitRateLimit(); !ok {
			stopClass, owed = DeliveryRateLimited, wait // Discord asked for no request yet
			break
		}
		msg, err := f.sendGroup(channelID, group)
		if err != nil {
			class := ClassifyDeliveryError(err)
			slog.Warn("component=discord", "msg", "feed publish failed", "route", f.route, "channel_id", channelID, "class", class, "cards", len(group), "err", err.Error())
			if class == DeliveryRejected {
				if len(group) > 1 {
					// The message as a whole was refused: try its cards one
					// by one, so only a card refused on its own is lost.
					f.mu.Lock()
					for i := range f.pending[:len(group)] {
						f.pending[i].solo = true
					}
					f.mu.Unlock()
					continue
				}
				f.mu.Lock()
				f.pending = f.pending[1:] // cannot ever succeed; recorded in the ledger
				f.mu.Unlock()
				f.journalDropped(group, dropRejected)
				continue
			}
			if unansweredSend(err) {
				f.mu.Lock()
				markUnknown(f.pending, len(group), time.Now(), isWebhookUnknown(err))
				f.mu.Unlock()
			}
			stopClass = class // keep these cards first, in order
			break
		}
		// The message Discord answered with is compared with the cards that were sent
		// (carriedBy): a nonce that already made a message returns that message, and it
		// holds the cards of the attempt that created it - which may be fewer than this
		// group, or other cards behind the same first one (another process that holds the
		// same waiting card during a deploy). Only the cards it carries are recorded under
		// it; the rest stay queued, in order, and go out under their own nonce.
		//
		// That comparison is by text, and Discord does not always answer with the text it was
		// sent. The first card says whether it does: when its own text differs, the reply is
		// taken by its number of cards, for this message and for the feed from then on.
		postedAt := time.Now()
		f.mu.Lock()
		carried, differs := carriedBy(msg, f.pending, len(group), f.replyTextDiffers)
		firstSeen := differs && !f.replyTextDiffers
		var difference string
		if firstSeen {
			f.replyTextDiffers = true
			difference = describeTextDifference(f.pending[0].embed, msg.Embeds[0])
		}
		var done []feedItem
		keep := f.pending[:0]
		for i, it := range f.pending {
			if carried[i] {
				done = append(done, it)
				continue
			}
			keep = append(keep, it)
		}
		f.pending = keep
		f.window = append(f.window, postedCard{id: msg.ID, postedAt: postedAt, cards: len(done)})
		f.mu.Unlock()
		if firstSeen {
			slog.Warn("component=discord", "msg", "Discord answered with card text that differs from the text sent; replies are taken by their number of cards",
				"route", f.route, "channel_id", channelID, "message_id", msg.ID, "difference", difference)
		}
		if len(done) != len(group) {
			slog.Info("component=discord", "msg", "the message for this nonce already existed and carries only some of the cards sent; the others stay queued",
				"route", f.route, "channel_id", channelID, "message_id", msg.ID, "sent", len(group), "carried", len(done))
		}
		for _, it := range done {
			f.journalPosted(it, channelID, msg.ID, postedAt)
		}
	}

	f.mu.Lock()
	switch {
	case stopClass == DeliveryConfigFault:
		f.faultChannel, f.faultUntil = channelID, time.Now().Add(feedFaultPause)
		f.scheduleRetryLocked(feedFaultPause)
	case stopClass != "":
		// Transient: retry on a doubling timer instead of waiting for the
		// next event or interval.
		if f.retryDelay <= 0 {
			f.retryDelay = feedRetryBase
		} else if f.retryDelay *= 2; f.retryDelay > feedRetryMax {
			f.retryDelay = feedRetryMax
		}
		if owed > f.retryDelay {
			f.scheduleRetryLocked(owed) // not before the Retry-After has passed
		} else {
			f.scheduleRetryLocked(f.retryDelay)
		}
	default:
		f.retryDelay = 0
		f.faultChannel, f.faultUntil = "", time.Time{}
		if len(f.unresolved) > 0 {
			f.scheduleRetryLocked(feedUnresolvedLook) // the cards that stepped aside are looked for again
		}
	}
	dropped := f.boundPendingLocked()
	f.mu.Unlock()
	f.journalDropped(dropped, dropBacklogOverflow)
	if rerouted {
		f.poke()
	}
}

// carriedBy says which of the waiting cards the message Discord answered with carries; the
// first sent of them were this request's group. A message made by this request carries exactly
// that group. A message that already existed under the group's nonce was made by an earlier
// attempt, whose group may have been shorter, longer or - behind the same first card - made of
// other cards: each of its embeds accounts for the next waiting card with the same text, in
// order. The first card is always carried: its nonce is what made the message. A reply without
// embeds (a sender that returns none) is taken as the group that was sent.
//
// Text can only tell cards apart where Discord answers with the text it was sent, and it does
// not always (production, 2026-12-25: six cards sent, one recognised, five sent again). The
// first card is the test, because it is certainly in the message: differs reports that its text
// is not the text sent. Then, or when the caller already knows this of the feed
// (textDiffers), the message is taken by its number of cards: its embeds are the first
// waiting cards, in order.
func carriedBy(msg *discordgo.Message, waiting []feedItem, sent int, textDiffers bool) (carried []bool, differs bool) {
	carried = make([]bool, len(waiting))
	if sent > len(waiting) {
		sent = len(waiting)
	}
	if msg == nil || len(msg.Embeds) == 0 {
		for i := 0; i < sent; i++ {
			carried[i] = true
		}
		return carried, false
	}
	if len(waiting) == 0 {
		return carried, false
	}
	differs = cardText(msg.Embeds[0]) != cardText(waiting[0].embed)
	if differs || textDiffers {
		for i := 0; i < len(msg.Embeds) && i < len(waiting); i++ {
			carried[i] = true
		}
		return carried, differs
	}
	next := 0
	for _, e := range msg.Embeds {
		text := cardText(e)
		for i := next; i < len(waiting); i++ {
			if cardText(waiting[i].embed) == text {
				carried[i] = true
				next = i + 1
				break
			}
		}
	}
	carried[0] = true
	return carried, false
}

// describeTextDifference says where the text of the card Discord answered with (got) first
// departs from the card that was sent: the part, both lengths, the position and the two
// characters there as code points. It never quotes the card. Empty when the texts are the same.
func describeTextDifference(sent, got *discordgo.MessageEmbed) string {
	type part struct{ name, sent, got string }
	var parts []part
	add := func(name, a, b string) {
		parts = append(parts, part{name, strings.TrimSpace(a), strings.TrimSpace(b)})
	}
	if sent == nil {
		sent = &discordgo.MessageEmbed{}
	}
	if got == nil {
		got = &discordgo.MessageEmbed{}
	}
	add("title", sent.Title, got.Title)
	add("description", sent.Description, got.Description)
	if len(sent.Fields) != len(got.Fields) {
		return fmt.Sprintf("part=fields sent_count=%d reply_count=%d", len(sent.Fields), len(got.Fields))
	}
	for i := range sent.Fields {
		if sent.Fields[i] == nil || got.Fields[i] == nil {
			continue
		}
		add(fmt.Sprintf("field_%d_name", i), sent.Fields[i].Name, got.Fields[i].Name)
		add(fmt.Sprintf("field_%d_value", i), sent.Fields[i].Value, got.Fields[i].Value)
	}
	footer := func(e *discordgo.MessageEmbed) string {
		if e.Footer == nil {
			return ""
		}
		return e.Footer.Text
	}
	author := func(e *discordgo.MessageEmbed) string {
		if e.Author == nil {
			return ""
		}
		return e.Author.Name
	}
	add("footer", footer(sent), footer(got))
	add("author", author(sent), author(got))
	for _, p := range parts {
		if p.sent == p.got {
			continue
		}
		a, b := []rune(p.sent), []rune(p.got)
		at := 0
		for at < len(a) && at < len(b) && a[at] == b[at] {
			at++
		}
		point := func(r []rune) string {
			if at < len(r) {
				return fmt.Sprintf("U+%04X", r[at])
			}
			return "end"
		}
		return fmt.Sprintf("part=%s sent_len=%d reply_len=%d at=%d sent_char=%s reply_char=%s", p.name, len(a), len(b), at, point(a), point(b))
	}
	return ""
}

// nextGroupLocked returns the cards at the head of the queue that go out in
// the next message: as many as fit under maxCardsPerMessage, maxItems (a
// message never holds more than the window) and feedMaxMessageChars, in
// order; always at least the first card - unless the first card must be
// looked for before it is sent (needsProof), when the group is empty; such a
// card further back ends the group. A card marked solo goes alone. Caller
// holds f.mu.
func (f *RotatingFeed) nextGroupLocked() []feedItem {
	limit := f.maxCardsPerMessage
	if limit < 1 {
		limit = 1
	}
	if f.maxItems > 0 && f.maxItems < limit {
		limit = f.maxItems
	}
	n, chars := 0, 0
	now := time.Now()
	for n < len(f.pending) && n < limit {
		it := f.pending[n]
		if it.needsProof(now) {
			break // not before it was looked for; the caller looks and asks again
		}
		if it.solo && n > 0 {
			break
		}
		c := embedChars(it.embed)
		if n > 0 && chars+c > feedMaxMessageChars {
			break
		}
		chars += c
		n++
		if it.solo {
			break
		}
	}
	return append([]feedItem(nil), f.pending[:n]...)
}

// embedChars counts the characters Discord counts towards a message's 6000:
// title, description, every field's name and value, the footer and the
// author name.
func embedChars(e *discordgo.MessageEmbed) int {
	if e == nil {
		return 0
	}
	n := utf8.RuneCountInString(e.Title) + utf8.RuneCountInString(e.Description)
	for _, fld := range e.Fields {
		if fld != nil {
			n += utf8.RuneCountInString(fld.Name) + utf8.RuneCountInString(fld.Value)
		}
	}
	if e.Footer != nil {
		n += utf8.RuneCountInString(e.Footer.Text)
	}
	if e.Author != nil {
		n += utf8.RuneCountInString(e.Author.Name)
	}
	return n
}

// withoutCards returns window minus the messages with the given ids, in order.
func withoutCards(window []postedCard, ids []string) []postedCard {
	if len(ids) == 0 {
		return window
	}
	drop := make(map[string]bool, len(ids))
	for _, id := range ids {
		drop[id] = true
	}
	keep := window[:0]
	for _, c := range window {
		if !drop[c.id] {
			keep = append(keep, c)
		}
	}
	return keep
}

// maxPendingCards bounds an immediate-mode backlog (a long Discord outage or
// broken route). Overflow drops the OLDEST cards and is counted in the ledger.
const maxPendingCards = 500

// boundPendingLocked enforces maxPendingCards and returns the cards it
// dropped (the caller journals them after releasing f.mu). Caller holds f.mu.
func (f *RotatingFeed) boundPendingLocked() []feedItem {
	over := len(f.pending) - maxPendingCards
	if over <= 0 {
		return nil
	}
	dropped := append([]feedItem(nil), f.pending[:over]...)
	f.pending = append([]feedItem(nil), f.pending[over:]...)
	Deliveries.recordDropped(f.scope, f.route, over)
	slog.Error("component=discord", "msg", "feed backlog overflow; oldest undelivered cards dropped", "route", f.route, "dropped", over)
	return dropped
}

// scheduleRetryLocked arms a single wake-up. Caller holds f.mu.
func (f *RotatingFeed) scheduleRetryLocked(d time.Duration) {
	if f.retryTimer != nil {
		f.retryTimer.Stop()
	}
	f.retryTimer = time.AfterFunc(d, f.poke)
}

// scheduleOrphanRetryLocked (immediate mode) retries failed card deletions
// on the feed's retry timer, so a quiet channel does not keep an extra card
// until the next event or interval. Rotating mode retries on its next cycle.
// Caller holds f.mu.
func (f *RotatingFeed) scheduleOrphanRetryLocked() {
	if f.mode != FeedModeImmediate || len(f.orphans) == 0 {
		return
	}
	delay := feedRetryBase << min(f.orphans[0].attempts, 5)
	if delay > feedRetryMax {
		delay = feedRetryMax
	}
	f.scheduleRetryLocked(delay)
}

func (f *RotatingFeed) stopRetryTimer() {
	f.mu.Lock()
	if f.retryTimer != nil {
		f.retryTimer.Stop()
	}
	f.mu.Unlock()
}

// expireImmediate (immediate mode) removes cards shown for longer than one
// interval, so a quiet period empties the channel exactly as the rotating
// cycle does.
func (f *RotatingFeed) expireImmediate(now time.Time) {
	f.mu.Lock()
	channelID := f.lastChannelID
	var expired []postedCard
	keep := f.window[:0]
	for _, c := range f.window {
		if now.Sub(c.postedAt) >= f.interval {
			expired = append(expired, c)
		} else {
			keep = append(keep, c)
		}
	}
	f.window = keep
	f.mu.Unlock()
	f.deleteCards(channelID, expired)
}

// deleteCards removes cards from a channel. Anything that could not be
// deleted is kept as an orphan and retried - never forgotten, which would
// leave the channel above maxItems cards forever.
func (f *RotatingFeed) deleteCards(channelID string, cards []postedCard) {
	if channelID == "" || len(cards) == 0 {
		return
	}
	ids := make([]string, len(cards))
	for i, c := range cards {
		ids[i] = c.id
	}
	failed := f.deleteIDs(channelID, ids)
	f.journalRemoved(without(ids, failed))
	if len(failed) == 0 {
		return
	}
	f.mu.Lock()
	for _, id := range failed {
		f.orphans = append(f.orphans, orphanCard{channelID: channelID, id: id, attempts: 1})
	}
	orphaned := len(f.orphans)
	f.scheduleOrphanRetryLocked()
	f.mu.Unlock()
	Deliveries.recordCleanup(f.scope, f.route, len(failed), orphaned)
}

// deleteIDs deletes ids from channelID and returns the IDs still present.
// A bulk delete that fails falls back to one-by-one deletes; a message (or
// channel) that no longer exists counts as deleted (isUnknownMessage).
func (f *RotatingFeed) deleteIDs(channelID string, ids []string) []string {
	if f.pastStopDeadline() {
		return ids // stopping and out of time: no request; the cards are still there
	}
	options := f.requestOptions()
	single, canSingle := f.api.(singleMessageDeleter)
	if len(ids) >= 2 || !canSingle {
		err := f.api.ChannelMessagesBulkDelete(channelID, ids, options...)
		if err == nil || isUnknownMessage(err) {
			return nil
		}
		slog.Warn("component=discord", "msg", "feed card cleanup failed", "route", f.route, "channel_id", channelID, "cards", len(ids), "err", err.Error())
		if !canSingle {
			return ids
		}
	}
	var failed []string
	for _, id := range ids {
		if f.pastStopDeadline() {
			failed = append(failed, id)
			continue
		}
		if err := single.ChannelMessageDelete(channelID, id, options...); err != nil && !isUnknownMessage(err) {
			slog.Warn("component=discord", "msg", "feed card delete failed", "route", f.route, "channel_id", channelID, "message_id", id, "err", err.Error())
			failed = append(failed, id)
		}
	}
	return failed
}

// retryOrphans re-attempts failed deletions, up to maxCleanupAttempts each.
func (f *RotatingFeed) retryOrphans() {
	f.mu.Lock()
	orphans := f.orphans
	f.orphans = nil
	f.mu.Unlock()
	if len(orphans) == 0 {
		return
	}
	var still []orphanCard
	var closed []string // deleted, or abandoned: no longer this feed's card
	abandoned := 0
	for _, o := range orphans {
		if len(f.deleteIDs(o.channelID, []string{o.id})) == 0 {
			closed = append(closed, o.id)
			continue
		}
		o.attempts++
		if o.attempts >= maxCleanupAttempts {
			if f.mode == FeedModeImmediate {
				// A visible orphan must remain a capacity blocker. Giving
				// up would allow the next send to exceed maxItems.
				o.attempts = maxCleanupAttempts
				if o.attempts == maxCleanupAttempts {
					slog.Error("component=discord", "msg", "feed cleanup still failing; immediate publication paused on this channel", "route", f.route, "channel_id", o.channelID, "message_id", o.id)
				}
				still = append(still, o)
				continue
			}
			abandoned++
			closed = append(closed, o.id)
			slog.Error("component=discord", "msg", "feed card could not be removed; manual cleanup needed", "route", f.route, "channel_id", o.channelID, "message_id", o.id)
			continue
		}
		still = append(still, o)
	}
	f.journalRemoved(closed)
	f.mu.Lock()
	f.orphans = append(still, f.orphans...)
	orphaned := len(f.orphans)
	f.scheduleOrphanRetryLocked()
	f.mu.Unlock()
	Deliveries.recordCleanupState(f.scope, f.route, orphaned, abandoned)
}

// without returns ids minus drop, in order.
func without(ids, drop []string) []string {
	if len(drop) == 0 {
		return ids
	}
	skip := make(map[string]bool, len(drop))
	for _, id := range drop {
		skip[id] = true
	}
	var out []string
	for _, id := range ids {
		if !skip[id] {
			out = append(out, id)
		}
	}
	return out
}
