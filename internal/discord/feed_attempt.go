package discord

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Send attempts (Phase 2.1). On 2026-12-25 a reply to six cards was read as carrying one of
// them, because cards were recognised in a reply by their rendered text and Discord had not
// answered with the text it was sent; the other five were sent again, message after message.
//
// A reply now settles cards by what the request was, never by what the cards look like.
//
// The identities that are kept apart:
//
//	occurrence   the game event (the engine's, not the feed's)
//	card         one intended card: its nonce, made when it is queued, the key of its journal row
//	attempt      one message the feed tries to create: the ordered cards it holds, the channel,
//	             the sender, and the nonce Discord knows it by (its first card's)
//	message      what Discord created: an id
//	window       the messages the feed currently shows
//
// An attempt is made before anything is sent and does not change afterwards (it is pinned):
// while its outcome is open, every further request for it carries exactly the same cards in the
// same order under the same nonce, whatever has been queued behind them. So within this
// installation a nonce stands for one membership, and Discord's answer to that nonce - the
// message the nonce made, whether this request made it or an earlier one - holds exactly those
// cards. The attempt is written to the journal first (the cards' rows carry it), so that a
// process that takes the cards over knows what may have been sent, to which channel, by which
// sender, when, and as which group.
//
// What an answer proves (judgeReply):
//
//   - a message with an id, in the channel the request went to (or the channel the attempt was
//     first sent to), written by this installation's own sender, holding as many embeds as the
//     attempt has cards: every card of the attempt is in it;
//   - the same, holding another number of embeds, from the bot's nonce send: the nonce's message
//     was made by another attempt - an older build, or a process that could not see this
//     attempt's record. The first card is in it (its nonce made it). Of the others nothing is
//     assumed: with one embed they are proven not sent and go out in a new attempt; otherwise
//     they are settled only by the history rule applied to this one message (own sender, not
//     older than the cards, the same cards in the same order) and are held when it does not
//     settle them - looked for again, and closed as OUTCOME_UNKNOWN at the end of the replay
//     window, never sent again on a guess;
//   - anything else - no message, no id, no channel, another channel, another author, a foreign
//     webhook, no embeds, a webhook answer of another size - proves nothing: no card is
//     settled, none is sent again on a guess, and the cards are reconciled as an unanswered send
//     is (feed_reconcile.go).
//
// Never: "the first card succeeded" without a valid message, the group's size against an
// unknown membership, an empty reply as proof, a webhook answer trusted like a nonce's.
//
// A card restored after a restart whose row was written by a build before attempt records is
// "may have been sent, how is not known". Phase 2.1 sent it alone under its own nonce - which
// reveals nothing when the card went out as a later card of a group, under another card's nonce.
// Since Phase 2.2 it is looked for first and goes out, alone, only when the channel was read and
// the card is established not to be there (feed_reconcile.go).

// sendAttempt is one message the feed is trying to create. It is shared by the cards it holds
// and is not changed after it was first sent, except for the bookkeeping of its tries.
type sendAttempt struct {
	// nonce is what Discord knows the attempt by: its first card's nonce.
	nonce string
	// members are the cards' nonces, in the order they are sent.
	members []string
	// channelID is where it was first sent; sender who was to send it ("bot:<id>",
	// "hook:<id>", "" when the sender cannot say).
	channelID, sender string
	firstAt, lastAt   time.Time
	// tries is the requests made for it by this process.
	tries int
	// recorded: the journal holds it. An attempt that could not be recorded holds one card only.
	recorded bool
	// restored: read from the journal at start - another process made it.
	restored bool
	// maybeSent: a request for it got no answer, or an answer that proved nothing - or another
	// process made it. Its message may exist; it is never released as refused.
	maybeSent bool
}

func (a *sendAttempt) size() int { return len(a.members) }

// feedOwner names this process in the attempts it records.
var feedOwner = func() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "p" + time.Now().UTC().Format("150405.000000")
	}
	return hex.EncodeToString(b)
}()

// feedPriorSkew is how much older than its attempt a message may be and still be taken as made
// by it. Generous on purpose: this process's clock and Discord's are compared, and reading a
// fresh answer as an older message would hold cards that were delivered.
var feedPriorSkew = 2 * time.Minute

// feedAmbiguousLimit is how many answers that prove nothing one attempt may get before its cards
// are no longer sent again even when a look does not find them: they are held and, at the end of
// the replay window, closed as OUTCOME_UNKNOWN.
const feedAmbiguousLimit = 3

// Reason codes (Phase 2.1): why an answer did not settle its whole attempt, or why a card is
// held. A short fixed list - they are counted per server and route (RouteDelivery.Reasons) and
// logged; none carries a name, a channel, a message or any text of a card.
const (
	ReasonReplyMissing       = "REPLY_MISSING"        // no message in the answer
	ReasonReplyNoID          = "REPLY_NO_ID"          // a message without an id
	ReasonReplyWrongChannel  = "REPLY_WRONG_CHANNEL"  // a message in a channel the attempt was never sent to
	ReasonReplyForeignAuthor = "REPLY_FOREIGN_AUTHOR" // a message this installation's sender did not write
	ReasonReplyNoEmbeds      = "REPLY_NO_EMBEDS"      // a message without cards
	ReasonReplyCountMismatch = "REPLY_COUNT_MISMATCH" // a fresh message with another number of cards than was sent
	// The nonce's message was made by another attempt:
	ReasonPriorHeadOnly     = "PRIOR_MESSAGE_HEAD_ONLY"       // it holds the first card alone; the others are proven unsent
	ReasonPriorRecorded     = "PRIOR_GROUP_RECORDED"          // its cards are the ones the journal records for the attempt that made it
	ReasonPriorCorroborated = "PRIOR_GROUP_TEXT_CORROBORATED" // unrecorded cards recognised in it by the history rule
	ReasonPriorUnproven     = "PRIOR_GROUP_UNPROVEN"          // its other cards could not be established; the candidates are held
	ReasonAttemptElsewhere  = "DELIVERED_TO_FIRST_CHANNEL"    // the attempt's message is in the channel it was first sent to
	ReasonAttemptUnrecorded = "ATTEMPT_NOT_RECORDED"          // the journal could not take the attempt; the card goes alone
	ReasonAttemptPinned     = "ATTEMPT_PINNED_ELSEWHERE"      // another process holds these cards in another attempt
	ReasonAttemptBroken     = "ATTEMPT_MEMBERS_CHANGED"       // an attempt's cards are no longer all waiting together
	ReasonLookInconclusive  = "LOOK_INCONCLUSIVE"             // the channel was read; a message may be the card's, unprovably
	ReasonAmbiguousLimit    = "AMBIGUOUS_REPLY_LIMIT"         // too many answers that prove nothing
	ReasonReceiptUnrecorded = "RECEIPT_NOT_RECORDED"          // delivery proven, the journal write failed; retried, never re-sent
	ReasonReplyTextDiffers  = "REPLY_TEXT_DIFFERS"            // diagnostic only: the answer's text is not the text sent
	// Phase 2.2:
	ReasonLegacyMessageGone = "LEGACY_MESSAGE_GONE"     // a card of a build without attempt records followed a posted card whose message can no longer be looked at
	ReasonLegacyHeld        = "LEGACY_UNPROVEN"         // such a card could not be established as absent; it is held, not sent
	ReasonAttemptRefused    = "ATTEMPT_REFUSED"         // every request of an attempt was refused with an answer; its cards are unsent again
	ReasonCarriedUnknown    = "CARRIED_OUTCOME_UNKNOWN" // a card another process may have posted was too old to settle at start
)

// replyProof is what one answer establishes about the attempt it answers.
type replyProof int

const (
	proofNone     replyProof = iota // nothing
	proofGroup                      // the message holds exactly the attempt's cards
	proofHeadOnly                   // the nonce's message was made by another attempt: the first card is in it
)

// messageReader reads one message by id (optional). An answer that names a message but lacks
// what is needed to judge it is read once more this way before it is given up as ambiguous.
type messageReader interface {
	ChannelMessage(channelID, messageID string, options ...discordgo.RequestOption) (*discordgo.Message, error)
}

// senderNamer tells who will send a feed message in a channel (optional): "bot:<user id>" or
// "hook:<webhook id>", "" when not known. It is asked before the request and recorded with the
// attempt, so that a later process can tell the feed's own message from another's.
type senderNamer interface {
	FeedSenderRef(channelID string, options ...discordgo.RequestOption) string
}

// judgeReply says what msg, the answer to a request of n cards sent to channelID, proves. nonced:
// the request carried an enforced nonce, so the message may be one an earlier request made.
// firstChannel is where the attempt was first sent (a nonce outlives a route change). viaHook
// reports that a webhook wrote the message.
//
// since is when the attempt was pinned (zero: not known). A message of several cards that was
// created well before that (feedPriorSkew) was not made by this attempt, whatever its size: it
// is the nonce's message from another attempt, and only its first card is taken from it. This is
// a second line only: what keeps two attempts from sharing a nonce is that an attempt is pinned,
// recorded before it is sent, and that a card with no recorded attempt goes out alone.
func (f *RotatingFeed) judgeReply(channelID, firstChannel string, n int, nonced bool, since time.Time, msg *discordgo.Message) (proof replyProof, reason string, viaHook bool) {
	if msg == nil {
		return proofNone, ReasonReplyMissing, false
	}
	viaHook = msg.WebhookID != ""
	switch {
	case msg.ID == "":
		return proofNone, ReasonReplyNoID, viaHook
	case msg.ChannelID != "" && msg.ChannelID != channelID && (!nonced || viaHook || firstChannel == "" || msg.ChannelID != firstChannel):
		return proofNone, ReasonReplyWrongChannel, viaHook
	}
	in := msg.ChannelID
	if in == "" {
		// A create answers with the message of the request's own path. An answer that leaves
		// the channel out names no other: it is judged by its id, its author and its cards.
		in = channelID
	}
	if owner, ok := f.api.(messageOwner); ok {
		if owned, known := owner.OwnsMessage(in, msg); known && !owned {
			return proofNone, ReasonReplyForeignAuthor, viaHook
		}
	}
	switch k := len(msg.Embeds); {
	case k == 0:
		return proofNone, ReasonReplyNoEmbeds, viaHook
	case k == n && n > 1 && nonced && !viaHook && !since.IsZero() && createdBefore(msg, since.Add(-feedPriorSkew)):
		return proofHeadOnly, ReasonPriorUnproven, viaHook
	case k == n:
		if in != channelID {
			return proofGroup, ReasonAttemptElsewhere, viaHook
		}
		return proofGroup, "", viaHook
	case !nonced || viaHook:
		// A message this very request made, of another size than the request: not a reply to trust.
		return proofNone, ReasonReplyCountMismatch, viaHook
	case k == 1:
		return proofHeadOnly, ReasonPriorHeadOnly, viaHook
	default:
		return proofHeadOnly, ReasonPriorUnproven, viaHook
	}
}

// createdBefore reports whether msg is known to have been created before t: by its id (a
// snowflake carries its creation time) or, failing that, its timestamp. Unknown is false.
func createdBefore(msg *discordgo.Message, t time.Time) bool {
	if at, err := discordgo.SnowflakeTimestamp(msg.ID); err == nil && at.Year() > 2015 {
		return at.Before(t)
	}
	return !msg.Timestamp.IsZero() && msg.Timestamp.Before(t)
}

// recordedMembers is the cards the journal records under attempt nonce, when it records exactly
// size of them (the message's number of cards): the membership of the message that attempt
// made. nil when the journal cannot say.
func (f *RotatingFeed) recordedMembers(nonce string, size int) map[string]bool {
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
	members := map[string]bool{}
	for _, c := range cards {
		if c.AttemptNonce == nonce && c.AttemptSize == size {
			members[c.Nonce] = true
		}
	}
	if len(members) != size {
		return nil
	}
	return members
}

// rereadReply reads the message an answer named once more, when the answer itself did not hold
// what is needed to judge it (no embeds, no channel). nil when it cannot be read.
func (f *RotatingFeed) rereadReply(channelID string, msg *discordgo.Message) *discordgo.Message {
	reader, ok := f.api.(messageReader)
	if !ok || msg == nil || msg.ID == "" || f.pastStopDeadline() {
		return nil
	}
	got, err := reader.ChannelMessage(channelID, msg.ID, f.requestOptions()...)
	if err != nil || got == nil {
		return nil
	}
	return got
}

// noteReason counts one reason code for this feed's server and route.
func (f *RotatingFeed) noteReason(reason string, n int) {
	if reason != "" && n > 0 {
		Deliveries.recordReason(f.scope, f.route, reason, n)
	}
}

// senderRef is who will send to channelID, "" when the sender cannot say.
func (f *RotatingFeed) senderRef(channelID string) string {
	if namer, ok := f.api.(senderNamer); ok {
		return namer.FeedSenderRef(channelID, f.requestOptions()...)
	}
	if si, ok := f.api.(selfIdentifier); ok {
		if id := si.SelfUserID(); id != "" {
			return "bot:" + id
		}
	}
	return ""
}

// FeedAttemptJournal is the part of the journal that records attempts (migration 0150,
// repository.FeedCardRepository). A journal without it records cards as before; the feed's
// attempts then live in memory only and every card goes out alone while the feed records.
type FeedAttemptJournal interface {
	// RecordAttempt pins the attempt's cards to it, all of them or none. recorded is false when
	// a card is not waiting any more or is pinned to another attempt by another process.
	RecordAttempt(ctx context.Context, feedKey string, a repository.FeedAttempt, takeover bool) (recorded bool, err error)
	// ReleaseAttempt takes the attempt off every still waiting card of it except the cards
	// except.
	ReleaseAttempt(ctx context.Context, feedKey, attemptNonce string, except []string) error
}

func (f *RotatingFeed) attemptJournal() FeedAttemptJournal {
	if !f.journaling() {
		return nil
	}
	j, _ := f.journal.(FeedAttemptJournal)
	return j
}

// groups reports whether this feed may put several cards in one message. A feed whose cards are
// shared with other processes through a journal that cannot record attempts may not: only a
// message of one card is unambiguous to a process that did not make it.
func (f *RotatingFeed) groups() bool {
	return !f.journaling() || f.attemptJournal() != nil
}

// releaseAttempt takes the attempt recorded under a's nonce off every waiting journal row of it
// except the cards keep: those rows no longer say that their card is in that attempt's message.
// It reports whether the journal has it so - true as well when there is no such journal.
func (f *RotatingFeed) releaseAttempt(a *sendAttempt, keep []string) bool {
	j := f.attemptJournal()
	if j == nil {
		return true
	}
	ctx, cancel := f.journalContext()
	defer cancel()
	if err := j.ReleaseAttempt(ctx, f.journalKey, a.nonce, keep); err != nil {
		f.journalFailed("release_attempt", err)
		return false
	}
	f.journalOK()
	return true
}

// recordAttempt writes a to the journal before it is first sent. It reports whether the attempt
// may go out: false when another process holds its cards otherwise (the caller then looks at the
// journal again and sends nothing now). An attempt the journal could not take is reported
// through recorded=false; the caller decides (a single card may still go).
func (f *RotatingFeed) recordAttempt(a *sendAttempt, takeover bool) (ok bool) {
	j := f.attemptJournal()
	if j == nil || a.recorded {
		return true
	}
	ctx, cancel := f.journalContext()
	defer cancel()
	recorded, err := j.RecordAttempt(ctx, f.journalKey, repository.FeedAttempt{Nonce: a.nonce, Members: a.members, ChannelID: a.channelID,
		// The owner is this feed of this process: only it may replace the attempt on its own.
		Sender: a.sender, Owner: f.ownerRef(), At: a.firstAt}, takeover)
	if err != nil {
		f.journalFailed("record_attempt", err)
		return true // not recorded; a.recorded stays false
	}
	f.journalOK()
	if !recorded {
		return false
	}
	a.recorded = true
	return true
}

// confirmedMemory bounds the cards remembered as confirmed, so that a second proof of the same
// card - a repeated answer, a look that finds what an answer already settled - adds nothing.
const confirmedMemory = 4096

// markConfirmedLocked notes nonce as confirmed and reports whether it was not before. Caller
// holds f.mu.
func (f *RotatingFeed) markConfirmedLocked(nonce string) (first bool) {
	if nonce == "" {
		return true // a card without an identity cannot be recognised a second time
	}
	if f.confirmed == nil {
		f.confirmed = map[string]struct{}{}
	}
	if _, seen := f.confirmed[nonce]; seen {
		return false
	}
	if len(f.confirmedOrder) >= confirmedMemory {
		delete(f.confirmed, f.confirmedOrder[0])
		f.confirmedOrder = f.confirmedOrder[1:]
	}
	f.confirmed[nonce] = struct{}{}
	f.confirmedOrder = append(f.confirmedOrder, nonce)
	return true
}

// confirmCards is the one transition from "attempted" to "delivered" (Phase 2.1). Every path that
// has proof of a card in the channel - the answer to a send, a look after an unanswered one -
// ends here, and nothing else counts a delivery. For each card, once: the ledger's distinct-card
// count, the latency sample, the batch's confirmation, the journal row (posted, with the message)
// and, for a card that was never recorded, its owed row. A card confirmed before adds nothing,
// and is counted as a repeat. It returns how many cards were confirmed for the first time; the
// caller adds exactly those to its window.
//
// A journal that cannot take the confirmation does not undo it: the card is not sent again, and
// the write is retried on later passes (retryReceipts).
func (f *RotatingFeed) confirmCards(items []feedItem, channelID, messageID string, at time.Time) (fresh int) {
	if len(items) == 0 {
		return 0
	}
	first := make([]bool, len(items))
	f.mu.Lock()
	for i, it := range items {
		first[i] = f.markConfirmedLocked(it.nonce)
	}
	f.mu.Unlock()
	repeats := 0
	for i, it := range items {
		if !first[i] {
			repeats++
			continue
		}
		fresh++
		Deliveries.recordConfirmed(f.scope, f.route, channelID)
		Deliveries.recordLatency(f.scope, f.route, it.detectedAt, it.enqueuedAt, at)
		timing := it.timing
		if timing.ParsedAt.IsZero() {
			timing.ParsedAt = it.detectedAt
		}
		if timing.ServerID == 0 {
			timing.ServerID = f.latencyServerID
		}
		killfeed.FeedLatency.Record(f.route, timing, it.enqueuedAt, at)
		Deliveries.recordAttribution(f.scope, f.route, cardMembership(killfeed.Batches.CardConfirmed(it.timing, it.nonce, at), it), it.origin)
		f.journalPosted(it, channelID, messageID, at)
	}
	if repeats > 0 {
		Deliveries.recordRepeatConfirmations(f.scope, f.route, repeats)
	}
	return fresh
}

// receipt is a confirmation the journal has not taken yet.
type receipt struct {
	nonce, channelID, messageID string
	at                          time.Time
}

// maxReceipts bounds the confirmations remembered for a later journal write.
const maxReceipts = 1024

// retryReceipts writes the confirmations an earlier pass could not record. The cards are
// delivered either way; this only brings the journal up to what Discord holds, so that a later
// start neither sends them again nor has to look for them.
func (f *RotatingFeed) retryReceipts() {
	f.mu.Lock()
	pending := f.receipts
	f.receipts = nil
	f.mu.Unlock()
	if len(pending) == 0 || !f.journaling() {
		return
	}
	ctx, cancel := f.journalContext()
	defer cancel()
	for i, r := range pending {
		if err := f.journal.MarkPosted(ctx, f.journalKey, r.nonce, r.channelID, r.messageID, r.at); err != nil {
			f.journalFailed("mark_posted", err)
			f.mu.Lock()
			f.receipts = append(append([]receipt(nil), pending[i:]...), f.receipts...)
			if over := len(f.receipts) - maxReceipts; over > 0 {
				f.receipts = f.receipts[over:]
			}
			f.mu.Unlock()
			return
		}
	}
	f.journalOK()
}

// ---- recognising a card by its text (supporting evidence only) ---------------------------------

var customEmojiMarkup = regexp.MustCompile(`<a?:([A-Za-z0-9_]+):[0-9]+>`)

// canonText is s as it is compared when a card is looked for by its text: what Discord is known
// or suspected to change between the text it is sent and the text it stores is taken out of both
// sides - a custom emoji is its name, white space, characters without width and combining
// marks are dropped (production, 2026-12-26: a U+0336 that was sent was not in the reply).
// Letters, digits and punctuation stay, in order: two cards that read differently stay different.
func canonText(s string) string {
	if strings.Contains(s, "<") {
		s = customEmojiMarkup.ReplaceAllString(s, ":$1:")
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Variation_Selector, r) || unicode.IsControl(r) ||
			unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// logTextDifference notes, once per feed, that Discord answered with card text that is not the
// text sent, and where it first departs - never the text. The cards are settled all the same:
// what settles them is the attempt, not the text.
func (f *RotatingFeed) logTextDifference(channelID string, sent []feedItem, msg *discordgo.Message) {
	if msg == nil || len(msg.Embeds) != len(sent) {
		return
	}
	differing := 0
	first := ""
	for i, it := range sent {
		if cardText(msg.Embeds[i]) != cardText(it.embed) {
			differing++
			if first == "" {
				first = describeTextDifference(it.embed, msg.Embeds[i])
			}
		}
	}
	if differing == 0 {
		f.mu.Lock()
		f.textSameSeen = true
		f.mu.Unlock()
		return
	}
	f.noteReason(ReasonReplyTextDiffers, differing)
	f.mu.Lock()
	seen := f.textDifferenceLogged
	f.textDifferenceLogged = true
	f.mu.Unlock()
	if seen {
		return
	}
	slog.Warn("component=discord", "msg", "Discord answered with card text that differs from the text sent; the cards are settled by their attempt, not their text",
		"route", f.route, "server_id", f.scope.serverID, "reason", ReasonReplyTextDiffers, "cards", differing, "difference", first)
}

// reasonCodes is every reason code that is counted, in a fixed order; the last stands for a code
// that is not in the list.
var reasonCodes = [...]string{ReasonReplyMissing, ReasonReplyNoID, ReasonReplyWrongChannel, ReasonReplyForeignAuthor,
	ReasonReplyNoEmbeds, ReasonReplyCountMismatch, ReasonPriorHeadOnly, ReasonPriorRecorded, ReasonPriorCorroborated, ReasonPriorUnproven, ReasonAttemptElsewhere,
	ReasonAttemptUnrecorded, ReasonAttemptPinned, ReasonAttemptBroken, ReasonLookInconclusive, ReasonAmbiguousLimit, ReasonReceiptUnrecorded,
	ReasonReplyTextDiffers, ReasonLegacyMessageGone, ReasonLegacyHeld, ReasonAttemptRefused, ReasonCarriedUnknown, "OTHER"}

const reasonCodeCount = 23

var _ = [1]struct{}{}[len(reasonCodes)-reasonCodeCount] // the two agree

func reasonIndex(reason string) int {
	for i, r := range reasonCodes {
		if r == reason {
			return i
		}
	}
	return len(reasonCodes) - 1
}

// corroborated reports whether msg - the message a nonce made, already judged to be this
// installation's own - holds, in order and by their text as canonText compares it, the first
// len(msg.Embeds) cards of waiting, and is not older than the first of them. It is the history
// rule (findProven) applied to one message, and is used only for cards about which no attempt of
// this build is recorded.
func corroborated(msg *discordgo.Message, waiting []feedItem) bool {
	k := len(msg.Embeds)
	if k == 0 || k > len(waiting) {
		return false
	}
	if !msg.Timestamp.IsZero() && msg.Timestamp.Before(waiting[0].enqueuedAt.Add(-feedProofSkew)) {
		return false
	}
	for i := 0; i < k; i++ {
		if canonText(cardText(msg.Embeds[i])) != canonText(cardText(waiting[i].embed)) {
			return false
		}
	}
	return true
}

// showLocked puts message id, holding cards cards, in the immediate window - once. Caller holds f.mu.
func (f *RotatingFeed) showLocked(id string, at time.Time, cards int) {
	for i := range f.window {
		if f.window[i].id == id {
			if cards > f.window[i].count() {
				f.window[i].cards = cards
			}
			return
		}
	}
	f.window = append(f.window, postedCard{id: id, postedAt: at, cards: cards})
}

// settleReply applies Discord's answer to the request for group - the cards at the head of the
// queue, one pinned attempt (immediate mode). It reports false when the answer proved nothing:
// the cards then stay where they are, uncertain, and the pass ends.
func (f *RotatingFeed) settleReply(channelID string, group []feedItem, msg *discordgo.Message) bool {
	att := group[0].att
	n := len(group)
	proof, reason, viaHook, msg := f.judged(channelID, att.channelID, n, group[0].nonce != "" && f.nonced(), att.firstAt, msg)
	now := time.Now()
	if proof == proofNone {
		f.ambiguousReply(channelID, reason, n)
		att.maybeSent = true
		f.mu.Lock()
		markUnknown(f.pending, n, now, viaHook)
		f.noteUnrecordedLocked(att, n)
		limit := false
		for i := 0; i < n && i < len(f.pending); i++ {
			if f.pending[i].ambiguous < 255 {
				f.pending[i].ambiguous++
			}
			limit = limit || f.pending[i].ambiguous == feedAmbiguousLimit
		}
		f.mu.Unlock()
		if limit {
			f.noteReason(ReasonAmbiguousLimit, n)
		}
		return false
	}
	done := 1
	cards := len(msg.Embeds)
	if proof == proofGroup {
		done = n
		if reason != "" {
			f.noteReason(reason, n)
		}
		f.logTextDifference(channelID, group, msg)
	} else {
		// The nonce's message was made by another attempt. The first card is in it.
		f.mu.Lock()
		waiting := append([]feedItem(nil), f.pending...)
		f.mu.Unlock()
		hold := 0
		var members map[string]bool
		switch {
		case cards == 1:
		case !att.recorded && f.attemptJournal() != nil:
			// This attempt is not the one the journal records for the nonce: that one says
			// which cards the message holds.
			if members = f.recordedMembers(att.nonce, cards); members != nil {
				reason = ReasonPriorRecorded
				for done < len(waiting) && members[waiting[done].nonce] {
					done++
				}
				break
			}
			fallthrough
		case corroborated(msg, waiting):
			if members == nil && corroborated(msg, waiting) {
				done, reason = cards, ReasonPriorCorroborated
				break
			}
			fallthrough
		default:
			hold, reason = min(cards, len(waiting))-1, ReasonPriorUnproven
		}
		// The waiting cards the journal has under this nonce's attempt and that the message
		// is not known to hold are released from it - in the journal first: the first card is
		// recorded as posted only once no other waiting row can be read as posted with it
		// (settleBySibling). With a recorded membership the rows of its cards stay.
		keep := make([]string, 0, done+len(members))
		for i := 0; i < done && i < len(waiting); i++ {
			keep = append(keep, waiting[i].nonce)
		}
		for nonce := range members {
			keep = append(keep, nonce)
		}
		// The cards that may be in the message without proof are recorded as that before the
		// attempt is taken off their rows (Phase 2.2): between the two writes a row must never
		// read as a card of this build that was not sent.
		marked := false
		if hold > 0 && f.uncertainJournal() != nil {
			nonces := make([]string, 0, hold)
			for i := done; i < done+hold && i < len(waiting); i++ {
				nonces = append(nonces, waiting[i].nonce)
			}
			if marked = f.markUncertain(nonces, ReasonPriorUnproven, now); !marked {
				f.noteReason(ReasonReceiptUnrecorded, n)
				return false
			}
		}
		if !f.releaseAttempt(att, keep) {
			f.noteReason(ReasonReceiptUnrecorded, n)
			return false
		}
		f.noteReason(reason, n)
		slog.Info("component=discord", "msg", "the message for this nonce was made by another attempt; only what it proves is recorded",
			"route", f.route, "server_id", f.scope.serverID, "reason", reason, "sent", n, "message_cards", cards, "settled", done, "held", hold)
		f.mu.Lock()
		f.unpinLocked(att, false)
		for i := done; i < done+hold && i < len(f.pending); i++ {
			// May be in that message, unprovably: not sent again, looked for, and closed as
			// OUTCOME_UNKNOWN if never established.
			it := &f.pending[i]
			it.att = nil
			if !it.unknown {
				it.unknown, it.unknownAt = true, now
			}
			it.proved, it.noAbsence = false, true
			it.uncertainRecorded = it.uncertainRecorded || marked
			if it.heldSince.IsZero() {
				it.heldSince = now
			}
			it.heldWhy = ReasonPriorUnproven
		}
		f.mu.Unlock()
	}
	f.mu.Lock()
	settled := append([]feedItem(nil), f.pending[:done]...)
	f.pending = append(f.pending[:0], f.pending[done:]...)
	in := msg.ChannelID
	if in == "" {
		in = channelID
	}
	elsewhere := in != channelID
	if !elsewhere {
		f.showLocked(msg.ID, now, cards)
	}
	f.mu.Unlock()
	f.confirmCards(settled, in, msg.ID, now)
	f.logDelivered(settled, now)
	if elsewhere {
		// The message is in the channel the attempt was first sent to, and the route has moved
		// since: it is delivered, and is taken down there as that channel's other cards were.
		f.deleteCards(in, []postedCard{{id: msg.ID, postedAt: now, cards: cards}})
	}
	return true
}
