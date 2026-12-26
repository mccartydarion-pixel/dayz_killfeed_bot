package discord

import (
	"context"
	"encoding/json"
	"log/slog"
	"sort"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// FeedJournal is the durable record of a feed's cards (discord_feed_cards,
// repository.FeedCardRepository). With it, a restart - graceful or a crash -
// replays cards that were queued but never confirmed, and takes back the
// previous process's cards still shown in the channel (so the window stays
// the newest maxItems instead of growing by up to maxItems per restart).
//
// Both delivery modes record (production hardening PH04). A card is written when it is
// queued, before Enqueue returns (recordIntent), so the event's producer is not answered
// before its card has a durable intent. The row then follows the card: posted (message id),
// removed (left the channel), or dropped with the reason - including the two ways a rotating
// cycle leaves a card unposted on purpose (HIDDEN_BY_DISPLAY_CAP, UNROUTED), which are closed
// rows and are therefore never replayed.
type FeedJournal interface {
	Record(ctx context.Context, feedKey string, cards []repository.FeedCard) error
	MarkPosted(ctx context.Context, feedKey, nonce, channelID, messageID string, at time.Time) error
	MarkRemoved(ctx context.Context, feedKey string, messageIDs []string, at time.Time) error
	MarkDropped(ctx context.Context, feedKey string, nonces []string, reason string, at time.Time) error
	Open(ctx context.Context, feedKey string) ([]repository.FeedCard, error)
	Purge(ctx context.Context, cutoff time.Time) (int64, error)
}

// Journal tunables. A queued card older than feedReplayWindow at restart is
// not posted (it would be misleading as a "live" kill); it is marked dropped,
// counted in the ledger and logged - never silently discarded.
var (
	feedReplayWindow   = time.Hour
	feedJournalTimeout = 5 * time.Second
	feedJournalRetain  = 24 * time.Hour
	// feedIntentTimeout bounds the one write a card's producer waits for; after a failure the
	// producer is not asked to wait again for feedIntentBackoff (cards are then recorded by the
	// feed's own goroutine, as before, and count as memory-only until they are).
	feedIntentTimeout = 2 * time.Second
	feedIntentBackoff = 5 * time.Second
)

// Drop reasons stored in discord_feed_cards.drop_reason.
const (
	dropStaleAfterRestart = "STALE_AFTER_RESTART"
	dropUnreadable        = "UNREADABLE"
	dropRejected          = "REJECTED"
	dropBacklogOverflow   = "BACKLOG_OVERFLOW"
	dropHandedToRotating  = "HANDED_TO_ROTATING"
	// A rotating cycle's own decisions (PH04): the card was outside the newest maxItems of
	// its cycle, or the cycle had no channel. Final: such a card is never shown later.
	dropHiddenByDisplayCap = "HIDDEN_BY_DISPLAY_CAP"
	dropUnrouted           = "UNROUTED"
	// dropOutcomeUnknown: the card was sent and never answered, and the channel could not be read
	// to see whether it arrived before the card became too old (feed_reconcile.go).
	dropOutcomeUnknown = "OUTCOME_UNKNOWN"
)

// SetJournal attaches the feed journal under feedKey ("<route>:<server id>").
// Must be called before Run. Both modes record their cards in it; see
// SetRotatingJournal for the way back to a rotating feed that only drains.
func (f *RotatingFeed) SetJournal(j FeedJournal, feedKey string) {
	if f == nil || j == nil || feedKey == "" {
		return
	}
	f.journal = j
	f.journalKey = feedKey
	f.rotatingJournal = true
}

// SetRotatingJournal(false) makes a rotating feed behave as it did before PH04: it writes
// nothing to the journal and only drains what an immediate-mode process left there (its
// waiting cards then live in memory only, and Health says so). Must be called before Run,
// after SetJournal. Immediate mode always records.
func (f *RotatingFeed) SetRotatingJournal(on bool) {
	if f == nil {
		return
	}
	f.rotatingJournal = on
}

func (f *RotatingFeed) journaling() bool {
	return f.journal != nil && (f.mode == FeedModeImmediate || f.rotatingJournal)
}

// recordIntent writes one card's durable intent before it is queued. It is called on the
// producer's goroutine (EnqueueTimed), so that goroutine is answered only after the write has
// committed. It never fails the card: when the journal cannot take it, or is being caught up,
// the card is queued unrecorded (memory-only, visible in Health) and the feed's own goroutine
// records it in order as soon as it can (journalPending).
func (f *RotatingFeed) recordIntent(item *feedItem) {
	if !f.journaling() {
		return
	}
	f.mu.Lock()
	if !f.restored {
		// Run has not read the journal yet: remember this card as our own, or the read
		// would hand it back as one left by an earlier process and it would be queued twice.
		if f.ownNonces == nil {
			f.ownNonces = map[string]bool{}
		}
		if len(f.ownNonces) >= maxPendingCards*8 {
			// A feed whose Run never starts must not collect nonces without end.
			f.mu.Unlock()
			return
		}
		f.ownNonces[item.nonce] = true
	}
	// Cards wait in journal order. While an earlier card is still unrecorded this one must
	// not get ahead of it; and after a failure the producer is not made to wait again at once.
	behind := len(f.pending) > 0 && !f.pending[len(f.pending)-1].journaled
	paused := time.Now().Before(f.intentRetryAt)
	f.mu.Unlock()
	if behind || paused {
		return
	}
	raw, err := json.Marshal(item.embed)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), feedIntentTimeout)
	err = f.journal.Record(ctx, f.journalKey, []repository.FeedCard{{Nonce: item.nonce, Embed: raw, DetectedAt: item.detectedAt, EnqueuedAt: item.enqueuedAt}})
	cancel()
	if err != nil {
		f.journalFailed("record_intent", err)
		f.mu.Lock()
		f.intentRetryAt = time.Now().Add(feedIntentBackoff)
		f.mu.Unlock()
		return
	}
	item.journaled = true
	f.journalOK()
	Deliveries.recordJournaled(f.scope, f.route, 1)
}

// settleReplayed looks at the journal again before cards restored from it are sent (PH04,
// overlap): another process on the same feed - the one being replaced, or one replacing this -
// may have posted or closed them meanwhile. A restored card whose row is no longer waiting is
// taken out of the queue, not sent. One read per pass, only while restored cards are waiting;
// if the read fails the cards go out under their original nonce as before.
func (f *RotatingFeed) settleReplayed() {
	if !f.journaling() {
		return
	}
	// Only the cards waiting now are judged by the read that follows. A card rebuilt from the
	// owed-card record can be recorded and queued while that read is under way: its row is not
	// in what was read, and it must not be taken for a card someone else settled.
	f.mu.Lock()
	asked := map[string]bool{}
	for _, it := range f.pending {
		if it.replayed {
			asked[it.nonce] = true
		}
	}
	f.mu.Unlock()
	if len(asked) == 0 {
		return
	}
	ctx, cancel := f.journalContext()
	cards, err := f.journal.Open(ctx, f.journalKey)
	cancel()
	if err != nil {
		f.journalFailed("open", err)
		return
	}
	cards = f.settleBySibling(cards)
	waiting := make(map[string]bool, len(cards))
	rows := make(map[string]repository.FeedCard, len(cards))
	for _, c := range cards {
		if c.MessageID == "" {
			waiting[c.Nonce] = true
			rows[c.Nonce] = c
		}
	}
	settled := 0
	f.mu.Lock()
	keep := f.pending[:0]
	for _, it := range f.pending {
		if it.replayed && asked[it.nonce] && !waiting[it.nonce] {
			settled++
			continue
		}
		keep = append(keep, it)
	}
	f.pending = keep
	// A card another process pinned to an attempt meanwhile is sent only as that attempt.
	f.pinFromJournalLocked(rows)
	f.mu.Unlock()
	if settled > 0 {
		Deliveries.recordReconciled(f.scope, f.route, settled)
		slog.Info("component=discord", "msg", "restored feed cards were already settled by another process; not sent again", "route", f.route, "feed", f.journalKey, "cards", settled)
	}
}

// recording reports whether this feed keeps a durable record of its waiting cards.
func (f *RotatingFeed) recording() bool { return f.journaling() }

// journalOK notes a journal operation that succeeded (FeedHealth.Journal).
func (f *RotatingFeed) journalOK() {
	f.mu.Lock()
	f.journalOKAt = time.Now()
	if !f.journalOKAt.After(f.journalFailedAt) {
		f.journalOKAt = f.journalFailedAt.Add(time.Nanosecond) // a coarse clock must not hide a recovery
	}
	f.mu.Unlock()
}

func (f *RotatingFeed) journalFailed(op string, err error) {
	f.mu.Lock()
	f.journalFailedAt = time.Now()
	f.mu.Unlock()
	Deliveries.recordJournalFailure(f.scope, f.route)
	slog.Error("component=discord", "msg", "feed journal operation failed; delivery continues from memory", "route", f.route, "feed", f.journalKey, "op", op, "err", err.Error())
}

// journalPending records queued cards not yet journaled. A failure leaves
// them unjournaled (retried next pass) and never blocks delivery.
func (f *RotatingFeed) journalPending() {
	if !f.journaling() {
		return
	}
	f.retryUnsettled()
	f.mu.Lock()
	var cards []repository.FeedCard
	owed := false
	for _, it := range f.pending {
		if it.journaled {
			continue
		}
		raw, err := json.Marshal(it.embed)
		if err != nil {
			continue
		}
		owed = owed || it.owed != nil
		cards = append(cards, repository.FeedCard{Nonce: it.nonce, Embed: raw, DetectedAt: it.detectedAt, EnqueuedAt: it.enqueuedAt, Owed: it.owed})
	}
	f.mu.Unlock()
	if len(cards) == 0 {
		return
	}
	if claims := f.claimJournal(); owed && claims != nil {
		f.journalPendingOwed(claims, cards) // feed_owed.go
		return
	}
	ctx, cancel := f.journalContext()
	defer cancel()
	if err := f.journal.Record(ctx, f.journalKey, cards); err != nil {
		f.journalFailed("record", err)
		return
	}
	f.journalOK()
	Deliveries.recordJournaled(f.scope, f.route, len(cards))
	done := make(map[string]bool, len(cards))
	for _, c := range cards {
		done[c.Nonce] = true
	}
	f.mu.Lock()
	for i := range f.pending {
		if done[f.pending[i].nonce] {
			f.pending[i].journaled = true
		}
	}
	f.mu.Unlock()
}

func (f *RotatingFeed) journalPosted(it feedItem, channelID, messageID string, at time.Time) {
	if !f.journaling() {
		return
	}
	f.settleUnrecorded(it)
	ctx, cancel := f.journalContext()
	defer cancel()
	if err := f.journal.MarkPosted(ctx, f.journalKey, it.nonce, channelID, messageID, at); err != nil {
		f.journalFailed("mark_posted", err)
		// The card is delivered. The journal is brought up to that later (retryReceipts).
		Deliveries.recordReceiptUnrecorded(f.scope, f.route)
		f.noteReason(ReasonReceiptUnrecorded, 1)
		f.mu.Lock()
		if len(f.receipts) < maxReceipts {
			f.receipts = append(f.receipts, receipt{nonce: it.nonce, channelID: channelID, messageID: messageID, at: at})
		}
		f.mu.Unlock()
	}
}

func (f *RotatingFeed) journalRemoved(ids []string) {
	if !f.journaling() || len(ids) == 0 {
		return
	}
	ctx, cancel := f.journalContext()
	defer cancel()
	if err := f.journal.MarkRemoved(ctx, f.journalKey, ids, time.Now()); err != nil {
		f.journalFailed("mark_removed", err)
	}
}

func (f *RotatingFeed) journalDropped(items []feedItem, reason string) {
	for _, it := range items {
		// Every card that ends without a delivery ends here: its batch learns why.
		killfeed.Batches.CardClosed(it.timing, it.nonce, reason)
	}
	if f.journal == nil || len(items) == 0 {
		return
	}
	f.settleUnrecorded(items...)
	nonces := make([]string, len(items))
	for i, it := range items {
		nonces[i] = it.nonce
	}
	f.journalDroppedNonces(nonces, reason)
}

func (f *RotatingFeed) journalDroppedNonces(nonces []string, reason string) {
	if f.journal == nil || len(nonces) == 0 {
		return
	}
	ctx, cancel := f.journalContext()
	defer cancel()
	if err := f.journal.MarkDropped(ctx, f.journalKey, nonces, reason, time.Now()); err != nil {
		f.journalFailed("mark_dropped", err)
	}
}

// purgeJournal deletes closed journal rows past retention.
func (f *RotatingFeed) purgeJournal() {
	if f.journal == nil {
		return
	}
	ctx, cancel := f.journalContext()
	defer cancel()
	if _, err := f.journal.Purge(ctx, time.Now().Add(-feedJournalRetain)); err != nil {
		f.journalFailed("purge", err)
	}
}

// restore runs once at the start of Run. It reads the cards an earlier
// process left open for this feed:
//
//   - queued, never confirmed: replayed in their original order with their
//     original nonce (so a create that did succeed just before a crash is
//     returned by Discord, not posted twice), unless older than
//     feedReplayWindow - then dropped, counted and logged. A rotating feed
//     puts them in its next cycle, under that cycle's display limit;
//   - still shown: immediate mode takes them back as its window (the newest
//     maxItems within one interval on the current channel; the rest are
//     deleted), so a restart never leaves extra cards behind. A rotating feed
//     takes the messages of the last channel that are younger than one
//     interval back as its current batch - its next cycle replaces them, as
//     it would have - and deletes the rest.
//
// A rotating feed with its journal switched off (SetRotatingJournal(false))
// keeps the older rollback behaviour: it deletes every shown card, closes the
// rows and hands the queued cards to its cycle unrecorded.
func (f *RotatingFeed) restore() {
	if f.journal == nil {
		return
	}
	ctx, cancel := f.journalContext()
	cards, err := f.journal.Open(ctx, f.journalKey)
	cancel()
	// Whatever was read, the read is over: cards recorded from here on cannot be in it.
	f.mu.Lock()
	own := f.ownNonces
	f.restored, f.ownNonces = true, nil
	f.mu.Unlock()
	if err != nil {
		f.journalFailed("open", err)
		return
	}
	f.purgeJournal()
	if len(own) > 0 {
		kept := cards[:0]
		for _, c := range cards {
			if !own[c.Nonce] {
				kept = append(kept, c)
			}
		}
		cards = kept
	}
	if len(cards) == 0 {
		return
	}
	now := time.Now()
	var queued []feedItem
	var stale, unreadable []string
	var shown []repository.FeedCard
	cards = f.settleBySibling(cards)
	rows := make(map[string]repository.FeedCard, len(cards))
	for _, c := range cards {
		if c.MessageID == "" {
			rows[c.Nonce] = c
		}
	}
	for _, c := range cards {
		if c.MessageID != "" {
			shown = append(shown, c)
			continue
		}
		if now.Sub(c.EnqueuedAt) > feedReplayWindow {
			stale = append(stale, c.Nonce)
			continue
		}
		var e discordgo.MessageEmbed
		if err := json.Unmarshal(c.Embed, &e); err != nil {
			unreadable = append(unreadable, c.Nonce)
			continue
		}
		// A row with no attempt that a build before this one wrote may have been sent in a
		// message nothing records: it goes out alone, under its own nonce - the one request whose
		// answer cannot be mistaken (feed_attempt.go). A row of this build without an attempt
		// was never sent.
		queued = append(queued, feedItem{embed: &e, detectedAt: c.DetectedAt, enqueuedAt: c.EnqueuedAt, nonce: c.Nonce, journaled: true, replayed: true,
			solo: c.AttemptNonce == "" && !c.AttemptAware})
	}
	recording := f.journaling()
	if n := len(stale) + len(unreadable); n > 0 {
		f.journalDroppedNonces(stale, dropStaleAfterRestart)
		f.journalDroppedNonces(unreadable, dropUnreadable)
		Deliveries.recordDropped(f.scope, f.route, n)
		Deliveries.recordExpired(f.scope, f.route, len(stale))
		slog.Error("component=discord", "msg", "feed cards queued before restart were not replayed", "route", f.route, "feed", f.journalKey, "too_old", len(stale), "unreadable", len(unreadable), "replay_window", feedReplayWindow.String())
	}

	// Cards still shown, as messages (the rows of a grouped message share
	// its id and are consecutive in queue order), grouped for deletion by
	// channel.
	remove := map[string][]postedCard{}
	var window []postedCard
	lastChannel := ""
	if len(shown) > 0 {
		lastChannel = shown[len(shown)-1].ChannelID
	}
	type shownMessage struct {
		postedCard
		channelID string
	}
	var messages []shownMessage
	for _, c := range shown {
		if n := len(messages); n > 0 && messages[n-1].id == c.MessageID {
			messages[n-1].cards++
			continue
		}
		messages = append(messages, shownMessage{postedCard{id: c.MessageID, postedAt: c.PostedAt, cards: 1}, c.ChannelID})
	}
	for _, m := range messages {
		if !recording || m.channelID != lastChannel || now.Sub(m.postedAt) >= f.interval {
			remove[m.channelID] = append(remove[m.channelID], m.postedCard)
			continue
		}
		window = append(window, m.postedCard)
	}
	// The window keeps at most maxItems cards, in whole messages, newest.
	for over := windowCards(window) - f.maxItems; over > 0 && len(window) > 0; {
		remove[lastChannel] = append(remove[lastChannel], window[0])
		over -= window[0].count()
		window = window[1:]
	}

	f.mu.Lock()
	switch {
	case f.mode == FeedModeImmediate:
		f.window = window
		if len(window) > 0 {
			f.lastChannelID = lastChannel
		}
	case recording && len(window) > 0:
		// The batch the previous process left showing is this feed's current batch.
		ids := make([]string, len(window))
		for i, m := range window {
			ids[i] = m.id
		}
		f.lastMsgIDs, f.lastChannelID = ids, lastChannel
	}
	if !recording {
		for i := range queued {
			queued[i].journaled, queued[i].replayed = false, false
		}
	}
	f.pending = append(queued, f.pending...)
	if recording {
		f.pinFromJournalLocked(rows)
	}
	f.mu.Unlock()

	for ch, cs := range remove {
		f.deleteCards(ch, cs)
		if !recording {
			// This feed does not journal; close these rows now (a
			// failed delete is still retried in memory as an orphan).
			ids := make([]string, len(cs))
			for i, c := range cs {
				ids[i] = c.id
			}
			ctx, cancel := f.journalContext()
			if err := f.journal.MarkRemoved(ctx, f.journalKey, ids, time.Now()); err != nil {
				f.journalFailed("mark_removed", err)
			}
			cancel()
		}
	}
	if !recording {
		f.journalDropped(queued, dropHandedToRotating)
	}
	if len(queued) > 0 {
		Deliveries.recordReplayed(f.scope, f.route, len(queued))
	}
	slog.Info("component=discord", "msg", "feed journal restored", "route", f.route, "feed", f.journalKey, "mode", f.mode,
		"replayed", len(queued), "window", windowCards(window), "removed_shown", len(shown)-windowCards(window))
}

// settleBySibling records as posted every waiting row whose attempt has a row that is posted:
// an attempt is one message, and a card of it is recorded as posted with the attempt only when
// the message was proven to hold all of them (a process that stopped between those writes left
// the others waiting). It returns cards with those rows as posted.
func (f *RotatingFeed) settleBySibling(cards []repository.FeedCard) []repository.FeedCard {
	posted := map[string]repository.FeedCard{}
	for _, c := range cards {
		if c.MessageID != "" && c.AttemptNonce != "" {
			posted[c.AttemptNonce] = c
		}
	}
	if len(posted) == 0 {
		return cards
	}
	settled := 0
	for i, c := range cards {
		sib, ok := posted[c.AttemptNonce]
		if c.MessageID != "" || c.AttemptNonce == "" || !ok {
			continue
		}
		ctx, cancel := f.journalContext()
		err := f.journal.MarkPosted(ctx, f.journalKey, c.Nonce, sib.ChannelID, sib.MessageID, sib.PostedAt)
		cancel()
		if err != nil {
			f.journalFailed("mark_posted", err)
		}
		cards[i].ChannelID, cards[i].MessageID, cards[i].PostedAt = sib.ChannelID, sib.MessageID, sib.PostedAt
		f.mu.Lock()
		first := f.markConfirmedLocked(c.Nonce)
		f.mu.Unlock()
		if first {
			Deliveries.recordConfirmed(f.scope, f.route, sib.ChannelID)
			settled++
		}
	}
	if settled > 0 {
		Deliveries.recordReconciled(f.scope, f.route, settled)
		slog.Info("component=discord", "msg", "cards of a message already recorded as posted are recorded with it; not sent again", "route", f.route, "feed", f.journalKey, "cards", settled)
	}
	return cards
}

// pinFromJournalLocked pins the waiting cards to the attempts their journal rows record - an
// attempt of a process before this one, or of one running beside it - so that they are sent only
// as exactly those messages. rows are the waiting rows by nonce. The cards of an attempt are
// brought together in the queue, in the attempt's order. An attempt this feed holds whole is
// reproduced as it was. Of one it holds in part, the first card goes out alone under the
// attempt's nonce - which returns the attempt's message if there is one, and the journal's
// record then says which cards that message holds (settleReply) - and the others are uncertain
// from when the attempt was made: looked for, never sent on the strength of their own nonce.
// Caller holds f.mu.
func (f *RotatingFeed) pinFromJournalLocked(rows map[string]repository.FeedCard) {
	eligible := func(it *feedItem) (repository.FeedCard, bool) {
		if it.att != nil && it.att.recorded {
			return repository.FeedCard{}, false // this feed's own record, or one it already took from the journal
		}
		c, ok := rows[it.nonce]
		return c, ok && c.AttemptNonce != ""
	}
	seen := map[string]bool{}
	for {
		nonce := ""
		var idx []int
		for i := range f.pending {
			c, ok := eligible(&f.pending[i])
			if !ok || seen[c.AttemptNonce] {
				continue
			}
			if nonce == "" {
				nonce = c.AttemptNonce
			}
			if c.AttemptNonce == nonce {
				idx = append(idx, i)
			}
		}
		if nonce == "" {
			return
		}
		seen[nonce] = true
		// Together, in the attempt's order, where the first of them stood.
		picked := make([]feedItem, len(idx))
		at := map[int]bool{}
		for k, i := range idx {
			picked[k] = f.pending[i]
			at[i] = true
		}
		sort.SliceStable(picked, func(a, b int) bool { return rows[picked[a].nonce].AttemptPos < rows[picked[b].nonce].AttemptPos })
		queue := make([]feedItem, 0, len(f.pending))
		for i := range f.pending {
			if i == idx[0] {
				queue = append(queue, picked...)
			}
			if !at[i] {
				queue = append(queue, f.pending[i])
			}
		}
		f.pending = queue
		base := idx[0]
		first := rows[f.pending[base].nonce]
		whole := len(picked) == first.AttemptSize && f.pending[base].nonce == nonce
		for k := range picked {
			whole = whole && rows[f.pending[base+k].nonce].AttemptPos == k
		}
		if whole {
			a := &sendAttempt{nonce: nonce, members: make([]string, len(picked)), channelID: first.AttemptChannelID, sender: first.AttemptSender,
				firstAt: first.AttemptAt, lastAt: first.AttemptAt, tries: 1, recorded: true, restored: true}
			for k := range picked {
				a.members[k] = f.pending[base+k].nonce
				f.pending[base+k].att, f.pending[base+k].solo = a, false
			}
			continue
		}
		Deliveries.recordReason(f.scope, f.route, ReasonAttemptBroken, 1)
		for k := range picked {
			it := &f.pending[base+k]
			it.att = nil
			if it.nonce == nonce {
				// The attempt's first card: sent alone under the attempt's nonce. Nothing new
				// is recorded - what the journal says may be in the channel under this nonce
				// stays true.
				it.solo = true
				it.att = &sendAttempt{nonce: nonce, members: []string{nonce}, channelID: first.AttemptChannelID, sender: first.AttemptSender,
					firstAt: first.AttemptAt, lastAt: first.AttemptAt, tries: 1, restored: true}
				continue
			}
			it.mustLook, it.takeover = true, true
			it.pinSize, it.pinAt = first.AttemptSize, first.AttemptAt
			if !it.unknown {
				it.unknown, it.unknownAt = true, first.AttemptAt
			}
		}
	}
}
