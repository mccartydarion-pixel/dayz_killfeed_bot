package discord

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Cards owed to stored events (production hardening PH04, the gap between an event's commit and
// its card; killfeed/card_recovery.go has the whole of it).
//
// A kill or death is stored together with a row saying its card is owed. The feed's part: when
// such an event's card is queued, its delivery intent is recorded by the statement that removes
// that row (FeedClaimJournal.RecordClaim). So
//
//   - a card is recorded exactly when it took the row: two processes offering a card for the
//     same event - the one that stored it and one that rebuilt it, or two that rebuilt it -
//     record one card, and the other is told so and does not queue its own;
//   - the row is there exactly while the stored event has no delivery record, which is what
//     lets a later start find the events a stopped process left without a card;
//   - no transaction is open across a Discord call: the claim is one statement, finished
//     before the card is queued.
//
// From there the card is an ordinary recorded card: the display limit, the stale policy, the
// destination and the restart replay are the journal's, unchanged.

// CardIntent is what the publisher knows about the event a card belongs to.
type CardIntent struct {
	// Owed names the event's owed row; nil when the event has none (the record is off, or the
	// event was stored by an earlier release).
	Owed *repository.OwedCardKey
	// OwedAt is when the event was stored, for a card rebuilt from its owed row (Recovered).
	OwedAt    time.Time
	Recovered bool
	// Origin says which producer made the card, where the feed carries the cards of more than
	// one (Phase 2.2): OriginPve for a card of the PVE_FEED in the shared death feed, "" for
	// the feed's own. A finite label for counting; it changes nothing about delivery.
	Origin string
	// cardID is the id the card was already registered under with its batch
	// (killfeed.Batches.CardIntended) by a producer that queues it later. The feed keeps it as
	// the card's nonce, so that the confirmation finds the membership that was registered.
	cardID string
}

// OriginPve marks a card the PVE_FEED made (CardIntent.Origin).
const OriginPve = "PVE"

// CardIntentOf is the intent of ev's card.
func CardIntentOf(ev *killfeed.Event) CardIntent {
	if ev == nil {
		return CardIntent{}
	}
	return CardIntent{Owed: ev.CardOwed, OwedAt: ev.CardOwedAt, Recovered: ev.CardRecovered}
}

// FeedClaimJournal is the part of the journal that records a card owed to a stored event
// (repository.FeedCardRepository). A journal without it records cards as before and the feed
// then never takes an owed row.
type FeedClaimJournal interface {
	RecordClaim(ctx context.Context, feedKey string, card repository.FeedCard) (claimed bool, err error)
	SettleOwed(ctx context.Context, key repository.OwedCardKey) (settled bool, err error)
}

// FeedReplayWindow is the stale policy's window: a card that waited longer across a restart is
// not posted as if it were live.
func FeedReplayWindow() time.Duration { return feedReplayWindow }

// claimJournal is the journal's claim surface when this feed records its cards, else nil.
func (f *RotatingFeed) claimJournal() FeedClaimJournal {
	if !f.journaling() {
		return nil
	}
	j, _ := f.journal.(FeedClaimJournal)
	return j
}

// claimIntent is recordIntent for a card with an owed row: one bounded write on the producer's
// goroutine that records the card and removes the row together. When the write cannot be made
// now, the stored event's own card is queued unrecorded as recordIntent would (CardHeld: the
// feed's goroutine claims it in order when it can), while a rebuilt card is not queued at all
// (CardLater: its row stays for the next look) - a rebuilt card is never posted on anything
// less than the claim.
func (f *RotatingFeed) claimIntent(j FeedClaimJournal, item *feedItem, recovered bool) killfeed.CardHandoff {
	unrecorded := killfeed.CardHeld
	if recovered {
		unrecorded = killfeed.CardLater
	}
	f.mu.Lock()
	if !f.restored {
		// As recordIntent: Run has not read the journal yet, so the card is remembered as this
		// process's own, or that read would hand its row back and the card would be queued twice.
		if f.ownNonces == nil {
			f.ownNonces = map[string]bool{}
		}
		if len(f.ownNonces) >= maxPendingCards*8 {
			f.mu.Unlock()
			return unrecorded
		}
		f.ownNonces[item.nonce] = true
	}
	behind := len(f.pending) > 0 && !f.pending[len(f.pending)-1].journaled
	paused := time.Now().Before(f.intentRetryAt)
	f.mu.Unlock()
	if behind || paused {
		return unrecorded
	}
	raw, err := json.Marshal(item.embed)
	if err != nil {
		return unrecorded
	}
	ctx, cancel := context.WithTimeout(context.Background(), feedIntentTimeout)
	claimed, err := j.RecordClaim(ctx, f.journalKey, repository.FeedCard{Nonce: item.nonce, Embed: raw, DetectedAt: item.detectedAt, EnqueuedAt: item.enqueuedAt, Owed: item.owed})
	cancel()
	if err != nil {
		f.journalFailed("record_intent", err)
		f.mu.Lock()
		f.intentRetryAt = time.Now().Add(feedIntentBackoff)
		f.mu.Unlock()
		return unrecorded
	}
	f.journalOK()
	if !claimed {
		slog.Info("component=discord", "msg", "an event's card was already recorded by another process; this one is not queued", "route", f.route, "feed", f.journalKey, "rebuilt", recovered)
		return killfeed.CardElsewhere
	}
	item.journaled = true
	Deliveries.recordJournaled(f.scope, f.route, 1)
	return killfeed.CardRecorded
}

// journalPendingOwed is journalPending when a waiting unrecorded card has an owed row: the
// cards are recorded one by one, in order, each owed card by its claim. A card whose row is
// gone was recorded by another process (or its event passed the stale window): it leaves the
// queue unposted. The first failure ends the pass; what was not recorded is retried next pass.
func (f *RotatingFeed) journalPendingOwed(j FeedClaimJournal, cards []repository.FeedCard) {
	ctx, cancel := f.journalContext()
	defer cancel()
	done := make(map[string]bool, len(cards))
	lost := map[string]bool{}
	var failure error
	for _, c := range cards {
		if c.Owed == nil {
			if failure = f.journal.Record(ctx, f.journalKey, []repository.FeedCard{c}); failure != nil {
				break
			}
			done[c.Nonce] = true
			continue
		}
		claimed, err := j.RecordClaim(ctx, f.journalKey, c)
		if err != nil {
			failure = err
			break
		}
		if claimed {
			done[c.Nonce] = true
		} else {
			lost[c.Nonce] = true
		}
	}
	if failure != nil {
		f.journalFailed("record", failure)
	} else {
		f.journalOK()
	}
	if len(done) > 0 {
		Deliveries.recordJournaled(f.scope, f.route, len(done))
	}
	f.mu.Lock()
	keep := f.pending[:0]
	for _, it := range f.pending {
		if lost[it.nonce] {
			continue
		}
		if done[it.nonce] {
			it.journaled = true
		}
		keep = append(keep, it)
	}
	f.pending = keep
	f.mu.Unlock()
	if len(lost) > 0 {
		Deliveries.recordReconciled(f.scope, f.route, len(lost))
		slog.Info("component=discord", "msg", "waiting cards were already recorded by another process; not sent", "route", f.route, "feed", f.journalKey, "cards", len(lost))
	}
}

// settleUnrecorded closes the owed rows of cards that reached their end - posted, or dropped
// for any reason - without ever having been recorded (the journal was failing all along). Left
// open, such a row would later be taken for an event without a card, and the card - shown
// already, or left out by the display limit - would be made a second time. A row that cannot be
// closed now is kept and closed on a later pass.
func (f *RotatingFeed) settleUnrecorded(items ...feedItem) {
	var keys []repository.OwedCardKey
	for _, it := range items {
		if it.owed != nil && !it.journaled {
			keys = append(keys, *it.owed)
		}
	}
	f.settleOwed(keys)
}

// retryUnsettled closes the owed rows an earlier pass could not close.
func (f *RotatingFeed) retryUnsettled() {
	f.mu.Lock()
	keys := f.owedUnsettled
	f.owedUnsettled = nil
	f.mu.Unlock()
	f.settleOwed(keys)
}

// maxOwedUnsettled bounds the rows remembered for a later close.
const maxOwedUnsettled = 512

func (f *RotatingFeed) settleOwed(keys []repository.OwedCardKey) {
	if len(keys) == 0 {
		return
	}
	j, _ := f.journal.(FeedClaimJournal)
	if j == nil {
		return
	}
	ctx, cancel := f.journalContext()
	defer cancel()
	for i, key := range keys {
		if _, err := j.SettleOwed(ctx, key); err != nil {
			f.journalFailed("settle_owed", err)
			f.mu.Lock()
			f.owedUnsettled = append(f.owedUnsettled, keys[i:]...)
			if over := len(f.owedUnsettled) - maxOwedUnsettled; over > 0 {
				f.owedUnsettled = f.owedUnsettled[over:]
			}
			f.mu.Unlock()
			return
		}
	}
}

// ClaimsOwedCards reports whether this feed records its cards in a journal that can take an
// owed row. Only then may events be stored with one.
func (f *RotatingFeed) ClaimsOwedCards() bool {
	return f != nil && f.claimJournal() != nil
}
