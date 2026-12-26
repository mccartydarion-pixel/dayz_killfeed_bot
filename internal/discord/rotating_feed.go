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
	// att is the attempt the card is pinned to (feed_attempt.go): while it is set, the card is
	// sent only as part of exactly that message. nil before its first send.
	att *sendAttempt
	// ambiguous counts answers to the card's sends that proved nothing. noAbsence: the card may
	// be in a message another attempt made, in a way a look by text cannot rule out - not
	// finding it does not free it to be sent again.
	ambiguous uint8
	noAbsence bool
	// mustLook: the card was part of a message another process may have sent under another
	// card's nonce, and that card is not this feed's: its own nonce protects nothing, so it is
	// looked for before it is sent, whatever its age. takeover: when it is then sent, its new
	// attempt replaces the one the other process recorded.
	mustLook, takeover bool
	// pinSize, pinAt: for a card of an attempt another process recorded and this one cannot
	// reproduce - how many cards that attempt's message holds and when it was first sent. A
	// message of this installation's with that many cards, written since then and not accounted
	// for, may be it (feed_reconcile.go).
	pinSize int
	pinAt   time.Time
	// timing is the card's stage timestamps for the latency statistics
	// (killfeed.FeedLatency). Measurement only.
	timing killfeed.FeedTiming
	// origin is the producer's label (CardIntent.Origin). Not recorded: a card restored after a
	// restart has none.
	origin string
	// carried: read from the journal at start - a process before this one held the card (Phase
	// 2.2). What that process did with it is known only from what its row records.
	carried bool
	// legacy: the card's row was written by a build that recorded no attempts. Nothing says
	// whether it was sent, or inside which message: it is sent only after the channel was read
	// and the card was established not to be there, and is recognised in a message of this
	// installation's one card at a time, like a rebuilt card.
	legacy bool
	// uncertainRecorded: the card's journal row says that it may be in the channel unprovably
	// (migration 0152). uncertainWhy is the reason a card that is not held carries to that record.
	uncertainRecorded bool
	uncertainWhy      string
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
	// textDifferenceLogged: the content-free note that Discord answers with other card text than
	// it was sent has been written once (logTextDifference). It decides nothing.
	textDifferenceLogged bool
	// textSameSeen: a fresh reply came back with exactly the text sent. Only a feed that has
	// seen this, and never a difference, takes "no message with this text" for "not there".
	textSameSeen bool
	// confirmed are the cards counted as delivered (confirmCards), bounded: a second proof of
	// one of them adds nothing. receipts are confirmations the journal has not taken yet.
	confirmed      map[string]struct{}
	confirmedOrder []string
	receipts       []receipt
	// sendStarted is when the last request began. Feed goroutine only.
	sendStarted time.Time
	// sendUnanswered: one of the requests the last sendGroup made got no answer (or a server
	// error) - whatever the request after it was answered with. Feed goroutine only.
	sendUnanswered bool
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
	// relooking is the unresolved cards a look is under way for (relookUnresolved): out of
	// unresolved for the length of the look, and still counted as unresolved by Health.
	relooking []feedItem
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
	item := feedItem{embed: embed, detectedAt: timing.ParsedAt, enqueuedAt: now, nonce: newCardNonce(), timing: timing, origin: intent.Origin}
	if intent.cardID != "" {
		item.nonce = intent.cardID
	}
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
	// The card belongs to its batch before the publisher can see it: a confirmation can then
	// never arrive for a card its batch does not know.
	killfeed.Batches.CardIntended(item.timing, item.nonce, now)
	f.mu.Lock()
	stopped := f.stopped
	if !stopped {
		f.pending = append(f.pending, item)
	}
	f.mu.Unlock()
	Deliveries.recordQueued(f.scope, f.route, 1)
	if item.origin == OriginPve {
		Deliveries.recordQueuedPve(f.scope, f.route, 1)
	}
	if stopped {
		// Run has returned: nothing will ever post from the queue again.
		f.undeliveredAtStop([]feedItem{item})
		return handoff
	}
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
		for _, it := range items {
			killfeed.Batches.CardClosed(it.timing, it.nonce, closeDeferred)
		}
		if unsaved == 0 {
			slog.Info("component=discord", "msg", "feed stopped with cards waiting; recorded for replay at the next start", "route", f.route, "server_id", f.scope.serverID, "cards", len(items))
			return
		}
		Deliveries.recordDropped(f.scope, f.route, unsaved)
		slog.Error("component=discord", "msg", "feed stopped with cards that could not be recorded for replay", "route", f.route, "server_id", f.scope.serverID, "cards", unsaved)
		return
	}
	Deliveries.recordDropped(f.scope, f.route, len(items))
	for _, it := range items {
		killfeed.Batches.CardClosed(it.timing, it.nonce, closeFeedStopped)
	}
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
	// HeldSince is when the first of the held and unresolved cards was first held (zero when
	// none is). HeldClosesAt is when the oldest of them reaches the end of its replay window
	// and is closed as OUTCOME_UNKNOWN unless it is settled before. (Phase 2.2.)
	HeldSince    time.Time
	HeldClosesAt time.Time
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

// noteHeld takes one held or unresolved card into HeldSince and HeldClosesAt.
func (h *FeedHealth) noteHeld(it feedItem) {
	if !it.heldSince.IsZero() && (h.HeldSince.IsZero() || it.heldSince.Before(h.HeldSince)) {
		h.HeldSince = it.heldSince
	}
	if closes := it.enqueuedAt.Add(feedReplayWindow); !it.enqueuedAt.IsZero() && (h.HeldClosesAt.IsZero() || closes.Before(h.HeldClosesAt)) {
		h.HeldClosesAt = closes
	}
}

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
			h.noteHeld(it)
		}
	}
	h.Unresolved = len(f.unresolved) + len(f.relooking)
	for _, it := range append(f.relooking[:len(f.relooking):len(f.relooking)], f.unresolved...) {
		if h.OldestUnresolvedAt.IsZero() || it.enqueuedAt.Before(h.OldestUnresolvedAt) {
			h.OldestUnresolvedAt = it.enqueuedAt
		}
		if h.HeldReason == "" {
			h.HeldReason = it.heldWhy
		}
		h.noteHeld(it)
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

// nonced reports whether this feed's sender can create a message under an enforced nonce.
func (f *RotatingFeed) nonced() bool {
	if _, ok := f.api.(nonceOptionSender); ok {
		return true
	}
	_, ok := f.api.(nonceSender)
	return ok
}

// sendGroup makes one request for items as one message, under the first item's nonce, and
// returns Discord's answer. It counts what a request is - positions attempted, the request, the
// answer - and nothing else: whether any card was delivered is decided by the caller from the
// answer (judgeReply) and counted once a card (confirmCards).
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
	f.sendStarted = time.Now()
	f.sendUnanswered = false
	// Every attempt (deliver's in-call retries and later re-queues) reuses the card's
	// nonce: Discord returns the existing message for a create that already succeeded.
	nos, withOptions := f.api.(nonceOptionSender)
	ns, withNonce := f.api.(nonceSender)
	bound := f.bound()
	bound.response = true
	err = deliverBounded(f.scope, f.route, channelID, bound, func() error {
		var m *discordgo.Message
		var e error
		// Every request carries every card of the group once more: positions, not cards.
		Deliveries.recordAttempted(f.scope, f.route, len(items))
		for _, it := range items {
			killfeed.Batches.CardsAttempted(it.timing, 1)
		}
		switch {
		case nonce != "" && withOptions:
			m, e = nos.ChannelMessageSendNonceOptions(channelID, data, nonce, f.requestOptions()...)
		case nonce != "" && withNonce:
			m, e = ns.ChannelMessageSendNonce(channelID, data, nonce)
		default:
			m, e = f.api.ChannelMessageSendComplex(channelID, data, f.requestOptions()...)
		}
		msg = m
		if e != nil && unansweredSend(e) {
			// A later request of this call may be refused outright; this one may still have
			// made the message.
			f.sendUnanswered = true
		}
		return e
	})
	if err != nil {
		if !withNonce && !withOptions || nonce == "" {
			msg = nil // as deliverMessageScoped: no message on failure
		}
		return msg, err
	}
	return msg, nil
}

// logDelivered writes the one line per settled message a staging run computes its latency
// percentiles from (the ledger keeps only avg/max/last). cards is the cards the answer proved.
func (f *RotatingFeed) logDelivered(items []feedItem, at time.Time) {
	if f.mode != FeedModeImmediate || len(items) == 0 {
		return
	}
	oldest := items[0].enqueuedAt
	for _, it := range items {
		if it.enqueuedAt.Before(oldest) {
			oldest = it.enqueuedAt
		}
	}
	detectMs := int64(-1)
	if !items[0].detectedAt.IsZero() {
		detectMs = at.Sub(items[0].detectedAt).Milliseconds()
	}
	slog.Info("component=discord", "msg", "feed card delivered", "route", f.route, "cards", len(items),
		"queue_ms", f.sendStarted.Sub(oldest).Milliseconds(), "discord_ms", at.Sub(f.sendStarted).Milliseconds(),
		"detect_to_publish_ms", detectMs)
}

// judged is judgeReply for a request of n cards, with one more read of the message when the
// answer named it and lacked what is needed to judge it.
func (f *RotatingFeed) judged(channelID, firstChannel string, n int, nonced bool, since time.Time, msg *discordgo.Message) (replyProof, string, bool, *discordgo.Message) {
	proof, reason, viaHook := f.judgeReply(channelID, firstChannel, n, nonced, since, msg)
	if proof == proofNone && reason == ReasonReplyNoEmbeds {
		if again := f.rereadReply(channelID, msg); again != nil {
			if p, r, h := f.judgeReply(channelID, firstChannel, n, nonced, since, again); p != proofNone {
				return p, r, h || viaHook, again
			}
		}
	}
	return proof, reason, viaHook, msg
}

// ambiguousReply notes an answer that proved nothing about the n cards it was for.
func (f *RotatingFeed) ambiguousReply(channelID, reason string, n int) {
	Deliveries.recordAmbiguous(f.scope, f.route)
	f.noteReason(reason, n)
	slog.Warn("component=discord", "msg", "Discord's answer does not prove the cards were posted; none is counted and none is sent again on a guess",
		"route", f.route, "server_id", f.scope.serverID, "reason", reason, "cards", n)
}

// deliveryAmbiguous is why a pass stopped: an answer that proved nothing.
const deliveryAmbiguous = "AMBIGUOUS_REPLY"

// deliverItems posts items strictly in order, one message a card (the rotating cycle), and
// returns the posted message IDs, the items still to deliver (the failed one and everything
// after it, in order) and the failure class that stopped it ("" when all were handled). A
// payload Discord rejects outright (400) is dropped - retrying cannot fix it - and recorded in
// the ledger. A card counts as posted only on an answer that proves it (judgeReply).
func (f *RotatingFeed) deliverItems(channelID string, items []feedItem) (ids []string, retry []feedItem, stopClass string) {
	// held are cards this cycle found it must look for before they may be sent (another card's
	// answer showed they may be posted already): they are not sent by it.
	var held []feedItem
	rest := func(i int) []feedItem { return append(held, items[i:]...) }
	for i := 0; i < len(items); i++ {
		it := items[i]
		if it.needsProof(time.Now()) {
			held = append(held, it)
			continue
		}
		if f.pastStopDeadline() {
			// Stopping, and out of time: nothing more is sent by this feed.
			return ids, rest(i), deliveryDeferred
		}
		if ok, _ := f.awaitRateLimit(); !ok {
			return ids, rest(i), DeliveryRateLimited
		}
		// The attempt - this one card, under its own nonce - is recorded before the request is
		// made (Phase 2.2): a card this cycle sends and gets no answer for is then, to whoever
		// reads its row next, a card that may be posted, not one that was never sent.
		if !f.pinSolo(channelID, &items[i]) {
			f.noteReason(ReasonAttemptPinned, 1)
			if items[i].journaled {
				items[i].replayed = true // another process has it: the journal is read again first
			}
			return ids, rest(i), deliveryAttemptElsewhere
		}
		it = items[i]
		msg, err := f.send(channelID, it)
		if err != nil {
			class := ClassifyDeliveryError(err)
			slog.Warn("component=discord", "msg", "feed publish failed", "route", f.route, "channel_id", channelID, "class", class, "err", err.Error())
			if class == DeliveryRejected {
				f.journalDropped([]feedItem{it}, dropRejected)
				continue
			}
			if unansweredSend(err) || f.sendUnanswered {
				markUnknown(items[i:], 1, time.Now(), isWebhookUnknown(err))
				if it.att != nil {
					it.att.maybeSent = true
					if !it.att.recorded && f.attemptJournal() != nil {
						items[i].uncertainWhy = ReasonAttemptUnrecorded
					}
				}
			} else {
				f.releaseRefused(it.att, 1)
			}
			return ids, rest(i), class
		}
		proof, reason, viaHook, msg := f.judged(channelID, "", 1, it.nonce != "" && f.nonced(), time.Time{}, msg)
		if proof == proofNone {
			f.ambiguousReply(channelID, reason, 1)
			now := time.Now()
			markUnknown(items[i:], 1, now, viaHook)
			if items[i].ambiguous < 255 {
				items[i].ambiguous++
			}
			if it.att != nil {
				it.att.maybeSent = true
			}
			return ids, rest(i), deliveryAmbiguous
		}
		now := time.Now()
		done := 1
		if k := len(msg.Embeds); proof == proofHeadOnly || (it.att != nil && it.att.restored) {
			// The nonce's message was made by another attempt - an immediate feed's group, or an
			// older build's - or the nonce is one another process recorded an attempt under. The
			// first card is in the message. Its other cards are settled with it only when the
			// journal records them as that attempt's or the history rule recognises them; a card
			// that may be in it unprovably is held, never sent again on a guess.
			done = f.settleSoloGroup(items[i:], msg, k, now)
		} else {
			f.logTextDifference(channelID, []feedItem{it}, msg)
		}
		f.confirmCards(items[i:i+done], channelID, msg.ID, now)
		ids = append(ids, msg.ID)
		i += done - 1
	}
	return ids, held, ""
}

// settleSoloGroup decides, in a rotating cycle, what the answer to the first card of waiting
// proves about the cards behind it when the message that came back - msg, of k cards - is not
// the one-card message this cycle asked for. It returns how many of waiting, from the first, are
// in the message. The cards that may be in it without proof are marked - in the journal first -
// and the cycle does not send them.
func (f *RotatingFeed) settleSoloGroup(waiting []feedItem, msg *discordgo.Message, k int, now time.Time) (done int) {
	done = 1
	head := waiting[0]
	reason := ReasonPriorHeadOnly
	var members map[string]bool
	var uncertain []string
	hold := 0
	if k > 1 {
		switch members = f.recordedMembers(head.nonce, k); {
		case members != nil:
			// The journal records exactly k cards under this nonce: they are the message's. Those
			// waiting right behind the first are settled with it here; the others by their rows
			// (settleBySibling), which keep the attempt.
			reason = ReasonPriorRecorded
			for done < len(waiting) && members[waiting[done].nonce] {
				done++
			}
		case corroborated(msg, waiting):
			done, reason = k, ReasonPriorCorroborated
		default:
			// Which cards the message holds beside the first cannot be established. The cards
			// that may be among them - those of a build that recorded no attempts, queued right
			// behind it, and whatever the journal has under this nonce - are not sent again.
			reason = ReasonPriorUnproven
			for hold < k-1 && 1+hold < len(waiting) && waiting[1+hold].legacy {
				uncertain = append(uncertain, waiting[1+hold].nonce)
				hold++
			}
			uncertain = append(uncertain, f.attemptRows(head.nonce, head.nonce)...)
		}
	}
	marked := len(uncertain) > 0 && f.markUncertain(uncertain, ReasonPriorUnproven, now)
	for i := 1; i <= hold; i++ {
		it := &waiting[i]
		if !it.unknown {
			it.unknown, it.unknownAt = true, now
		}
		it.proved, it.noAbsence, it.mustLook = false, true, true
		it.uncertainRecorded = it.uncertainRecorded || marked
		if it.heldSince.IsZero() {
			it.heldSince = now
		}
		it.heldWhy = ReasonPriorUnproven
	}
	if f.attemptJournal() != nil && (len(uncertain) == 0 || marked) {
		// Before the first card is recorded as posted, no other waiting row may read as posted
		// with it (settleBySibling) unless the message was established to hold its card.
		keep := make([]string, 0, done+len(members))
		for i := 0; i < done; i++ {
			keep = append(keep, waiting[i].nonce)
		}
		for nonce := range members {
			keep = append(keep, nonce)
		}
		f.releaseAttempt(&sendAttempt{nonce: head.nonce}, keep)
	}
	f.noteReason(reason, 1)
	return done
}

// attemptRows is the nonces of the waiting journal rows recorded under attempt nonce, except
// the card except. nil when the journal cannot say.
func (f *RotatingFeed) attemptRows(nonce, except string) (out []string) {
	if f.attemptJournal() == nil {
		return nil
	}
	ctx, cancel := f.journalContext()
	cards, err := f.journal.Open(ctx, f.journalKey)
	cancel()
	if err != nil {
		f.journalFailed("open", err)
		return nil
	}
	for _, c := range cards {
		if c.AttemptNonce == nonce && c.MessageID == "" && c.Nonce != except {
			out = append(out, c.Nonce)
		}
	}
	return out
}

// pinSolo pins it - a card a rotating cycle is about to send alone - to an attempt of its own and
// records it. It reports false when another process holds the card in an attempt of its own:
// nothing is sent then. A card the journal cannot take an attempt for goes out all the same, as a
// card always did; what is then not recorded is noted on the card (uncertainWhy) if its send is
// not answered.
func (f *RotatingFeed) pinSolo(channelID string, it *feedItem) bool {
	if f.attemptJournal() == nil || !it.journaled {
		return true
	}
	a := it.att
	if a != nil && (a.recorded || a.restored) && a.nonce == it.nonce {
		// Its own attempt, or the first card of a group another process recorded: what the
		// journal says may be in the channel under this nonce stays as it is.
		a.tries++
		a.lastAt = time.Now()
		return true
	}
	now := time.Now()
	a = &sendAttempt{nonce: it.nonce, members: []string{it.nonce}, channelID: channelID, sender: f.senderRef(channelID), firstAt: now, lastAt: now}
	if !f.recordAttempt(a, it.takeover) {
		return false
	}
	a.tries = 1
	it.att = a
	return true
}

// ownerRef names this feed of this process in the attempts it records.
func (f *RotatingFeed) ownerRef() string { return fmt.Sprintf("%s/%p", feedOwner, f) }

// releaseRefused takes attempt a off its n cards' journal rows after Discord refused it with an
// answer - a rate limit, a missing permission, an unknown channel: nothing exists under its nonce.
// Only an attempt this process recorded and every request of which was answered is released; one
// that got no answer even once, or that another process made, stays: its message may exist.
func (f *RotatingFeed) releaseRefused(a *sendAttempt, n int) {
	if a == nil || !a.recorded || a.restored || a.maybeSent {
		return
	}
	j := f.uncertainJournal()
	if j == nil {
		return
	}
	ctx, cancel := f.journalContext()
	defer cancel()
	released, err := j.ReleaseRefusedAttempt(ctx, f.journalKey, a.nonce, f.ownerRef())
	if err != nil {
		f.journalFailed("release_refused_attempt", err)
		return
	}
	f.journalOK()
	// Recorded again before its next request.
	a.recorded, a.tries = false, 0
	if released > 0 {
		f.noteReason(ReasonAttemptRefused, n)
	}
}

// noteUnrecordedLocked notes on the first n waiting cards that their unanswered send is one the
// journal holds no attempt for (it could not be written): recordUncertain writes that as soon as
// the journal takes it. Caller holds f.mu.
func (f *RotatingFeed) noteUnrecordedLocked(a *sendAttempt, n int) {
	if a == nil || a.recorded || f.attemptJournal() == nil {
		return
	}
	for i := 0; i < n && i < len(f.pending); i++ {
		if f.pending[i].uncertainWhy == "" {
			f.pending[i].uncertainWhy = ReasonAttemptUnrecorded
		}
	}
}

// flush deletes the previous batch, then posts up to maxItems of the most
// recently enqueued embeds as the new batch.
func (f *RotatingFeed) flush() {
	if f.api == nil {
		return
	}
	// Cards restored from the journal that another process settled meanwhile are not sent,
	// and every card of the cycle is recorded before the cycle decides about it.
	f.retryReceipts()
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
	f.recordUncertain()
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
	f.retryReceipts()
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
		group := f.nextGroupLocked(channelID)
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
		// The attempt is recorded before anything is sent, so that whoever takes these cards
		// over knows what may be in the channel and as which message (feed_attempt.go).
		att := group[0].att
		if att.tries == 0 && !att.recorded {
			if att.sender == "" {
				att.sender = f.senderRef(channelID)
			}
			takeover, journaled := false, true
			for _, it := range group {
				takeover = takeover || it.takeover
				journaled = journaled && it.journaled // a card the journal could not take has no row to pin
			}
			if journaled && !f.recordAttempt(att, takeover) {
				// Another process holds these cards in an attempt of its own: nothing is sent
				// now, and the next pass reads the journal again (settleReplayed).
				f.noteReason(ReasonAttemptPinned, len(group))
				f.unpin(att, false)
				f.markReplayed(group)
				stopClass = deliveryAttemptElsewhere
				break
			}
			if !att.recorded && f.attemptJournal() != nil && len(group) > 1 {
				// The record could not be written. Without it only a message of one card is
				// unambiguous to a later process: the cards go one by one.
				f.noteReason(ReasonAttemptUnrecorded, len(group))
				f.unpin(att, true)
				continue
			}
		}
		att.tries++
		att.lastAt = time.Now()
		msg, err := f.sendGroup(channelID, group)
		if err != nil {
			class := ClassifyDeliveryError(err)
			slog.Warn("component=discord", "msg", "feed publish failed", "route", f.route, "channel_id", channelID, "class", class, "cards", len(group), "err", err.Error())
			if class == DeliveryRejected {
				if len(group) > 1 {
					// The message as a whole was refused - nothing was created under its
					// nonce: try its cards one by one, so only a card refused on its own is lost.
					f.unpin(att, true)
					continue
				}
				f.mu.Lock()
				f.pending = f.pending[1:] // cannot ever succeed; recorded in the ledger
				f.mu.Unlock()
				f.journalDropped(group, dropRejected)
				continue
			}
			if unansweredSend(err) || f.sendUnanswered {
				att.maybeSent = true
				f.mu.Lock()
				markUnknown(f.pending, len(group), time.Now(), isWebhookUnknown(err))
				f.noteUnrecordedLocked(att, len(group))
				f.mu.Unlock()
			} else {
				// Discord answered every request for this attempt with a refusal: nothing was
				// created under its nonce. Its cards are, again, cards that were never sent - and
				// the journal says so, or a later start would have to treat them as possibly posted.
				f.releaseRefused(att, len(group))
			}
			stopClass = class // keep these cards first, in order
			break
		}
		if !f.settleReply(channelID, group, msg) {
			stopClass = deliveryAmbiguous
			break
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
	f.recordUncertain()
	if rerouted {
		f.poke()
	}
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

// nextGroupLocked returns the cards at the head of the queue that go out in the next message.
//
// A head that is pinned to an attempt goes out as exactly that attempt - the same cards, in the
// same order - or, when the attempt's cards are no longer all waiting together, alone: a nonce is
// never used again for another set of cards. An unpinned head starts a new attempt: as many
// unpinned cards as fit under maxCardsPerMessage, maxItems (a message never holds more than the
// window) and feedMaxMessageChars, in order; always at least the first card. A card marked solo
// goes alone. The group is empty when the first card must be looked for before it is sent
// (needsProof); such a card further back ends a new group. Caller holds f.mu.
func (f *RotatingFeed) nextGroupLocked(channelID string) []feedItem {
	limit := f.maxCardsPerMessage
	if limit < 1 {
		limit = 1
	}
	if f.maxItems > 0 && f.maxItems < limit {
		limit = f.maxItems
	}
	if !f.groups() {
		limit = 1
	}
	now := time.Now()
	if len(f.pending) == 0 || f.pending[0].needsProof(now) {
		return nil // not before it was looked for; the caller looks and asks again
	}
	if a := f.pending[0].att; a != nil {
		n := a.size()
		whole := n <= len(f.pending) && a.nonce == f.pending[0].nonce
		for i := 0; whole && i < n; i++ {
			whole = f.pending[i].att == a && f.pending[i].nonce == a.members[i] && !f.pending[i].needsProof(now)
		}
		if whole {
			return append([]feedItem(nil), f.pending[:n]...)
		}
		// Some of its cards were settled or closed otherwise, or must be looked for.
		Deliveries.recordReason(f.scope, f.route, ReasonAttemptBroken, 1)
		f.unpinLocked(a, a.tries > 0)
	}
	n, chars := 0, 0
	for n < len(f.pending) && n < limit {
		it := f.pending[n]
		if it.att != nil || it.needsProof(now) {
			break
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
	if n == 0 {
		n = 1 // a head pinned behind a broken attempt cannot happen; never return nothing to send
	}
	a := &sendAttempt{nonce: f.pending[0].nonce, members: make([]string, n), channelID: channelID, firstAt: now}
	for i := 0; i < n; i++ {
		a.members[i] = f.pending[i].nonce
		f.pending[i].att = a
	}
	return append([]feedItem(nil), f.pending[:n]...)
}

// unpinLocked releases the waiting cards of attempt a. alone: the attempt's nonce may have made
// a message, so its first card goes out alone from now on - the one request under that nonce
// whose answer cannot be mistaken for another set of cards. Caller holds f.mu.
func (f *RotatingFeed) unpinLocked(a *sendAttempt, alone bool) {
	for i := range f.pending {
		if f.pending[i].att != a {
			continue
		}
		f.pending[i].att = nil
		if alone && f.pending[i].nonce == a.nonce {
			f.pending[i].solo = true
		}
	}
}

func (f *RotatingFeed) unpin(a *sendAttempt, alone bool) {
	f.mu.Lock()
	f.unpinLocked(a, alone)
	f.mu.Unlock()
}

// markReplayed makes the waiting cards of group be checked against the journal before they are
// sent (settleReplayed): another process has them.
func (f *RotatingFeed) markReplayed(group []feedItem) {
	nonces := make(map[string]bool, len(group))
	for _, it := range group {
		nonces[it.nonce] = true
	}
	f.mu.Lock()
	for i := range f.pending {
		if nonces[f.pending[i].nonce] && f.pending[i].journaled {
			f.pending[i].replayed = true
		}
	}
	f.mu.Unlock()
}

// deliveryAttemptElsewhere is why a pass stopped: the cards at the head are pinned to an attempt
// another process recorded.
const deliveryAttemptElsewhere = "ATTEMPT_PINNED_ELSEWHERE"

// Why a card left its batch without a delivery when its feed stopped (killfeed.BatchTracker).
const (
	closeDeferred    = "DEFERRED_TO_NEXT_START"
	closeFeedStopped = "FEED_STOPPED"
)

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
