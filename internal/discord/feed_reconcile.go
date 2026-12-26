package discord

import (
	"log/slog"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Uncertain sends (production hardening PH05). A send has three outcomes, and they are kept
// apart:
//
//   - confirmed: Discord answered with the message. The card is posted.
//   - refused: Discord answered with an error. Nothing was created.
//   - unknown: no answer (a timeout, a cut connection, the process killed mid-request) or a
//     server error. The message may exist.
//
// An unknown outcome is first covered by the card's nonce: every later attempt carries it, and
// Discord answers a nonce it remembers with the message that already exists. Discord remembers a
// nonce for a few minutes only. Past that (feedNonceTrust), sending again could create the card
// a second time - so before it sends such a card again the feed looks for it: it reads the
// channel's recent messages once and, if a message written by a bot after the card was queued
// carries exactly this card (and is not a message the feed already knows), the card is recorded
// as posted under that message and is not sent. Only when the channel was read and the card is
// not there is it sent again.
//
// A card rebuilt from the owed-card record (feed_owed.go) is looked for the same way, and at
// once: its nonce is new, so there is no nonce to trust. This covers a process that posted a
// card while it could not write to the journal and stopped before it could: its owed row is
// still there, and the next process would otherwise post the card a second time.
//
// Phase 2 made three things stricter.
//
// Ownership: a message settles a card only when this installation's own sender wrote it - the
// bot itself or a webhook verified as the bot's (feed_owner.go). Another bot's identical card,
// a person's message or a foreign webhook proves nothing, and is never taken into the feed's
// window, so the feed never deletes it.
//
// The group: cards sent together are settled together only by a message that is exactly an
// attempt this process made (same first and last card, same size); every card of it must itself
// be uncertain. Cards restored after a restart carry no record of how they were grouped and are
// matched by their text, in order, as before.
//
// No blind second send: when the look cannot settle the question - the channel cannot be read,
// the bot's own id is not known, or the card would lie further back than feedHistoryPages pages
// - a card this process sent and got no answer for is NOT sent again. It waits at the head of
// its feed for feedUncertainHold, then steps aside (unresolved) so the cards behind it can go;
// it is looked for again every feedUnresolvedLook and, once the channel can be read, is either
// recorded as posted or sent. After feedReplayWindow it is closed as OUTCOME_UNKNOWN and
// counted. A send through a webhook has no nonce, so it is looked for at once.
//
// What is still sent without proof, as before: a card restored from the journal or rebuilt from
// the owed-card record in a channel that cannot be read. Nothing records whether the process
// before this one ever sent it; most were never sent, and withholding them would hide kills in
// every channel the bot cannot read. That case - a crash between Discord's acceptance and the
// journal's confirmation, in an unreadable channel - can still show a card twice. This is not
// exactly-once delivery to Discord, and does not claim to be.
//
// Nothing here touches the event: a card is looked for, recorded or sent again - the kill, its
// rewards, its ledger entries and its deaths are never replayed to repair a card.

var (
	// feedNonceTrust is how long after an unanswered send (or, for a card restored after a
	// restart, after it was queued) the card's nonce alone is trusted to prevent a duplicate.
	feedNonceTrust = 2 * time.Minute
	// feedProofSkew allows for clock difference between this process and Discord when deciding
	// that a message is younger than the card.
	feedProofSkew = 5 * time.Second
)

// feedHistoryLimit is how many messages one request reads (the most Discord returns), and
// feedHistoryPages how many requests one look may make going back in the channel. A look that
// has not reached the card's own time by then has not established that the card is absent.
const (
	feedHistoryLimit = 100
	feedHistoryPages = 3
)

var (
	// feedUncertainHold is how long a card whose send was not answered, and which cannot be
	// looked for, keeps its place at the head of the feed before it steps aside.
	feedUncertainHold = 2 * time.Minute
	// feedUnresolvedLook is how often the cards that stepped aside are looked for again.
	feedUnresolvedLook = time.Minute
)

// maxUnresolvedCards bounds the cards that stepped aside; beyond it the oldest is closed as
// OUTCOME_UNKNOWN and counted.
const maxUnresolvedCards = 200

// deliveryUncertainHeld is why a pass stopped: the card at the head was sent, not answered, and
// cannot be looked for yet.
const deliveryUncertainHeld = "OUTCOME_UNKNOWN_HELD"

// Reasons a look could not settle anything.
const (
	lookNoReader     = "NO_HISTORY_READER"
	lookOwnerUnknown = "OWN_ID_UNKNOWN"
	lookDenied       = "HISTORY_DENIED"
	lookFailed       = "HISTORY_UNREADABLE"
	lookIncomplete   = "HISTORY_INCOMPLETE"
	lookStopping     = "STOPPING"
)

// historyReader reads a channel's recent messages. *discordgo.Session implements it; a sender
// without it cannot prove anything and the feed falls back to the nonce.
type historyReader interface {
	ChannelMessages(channelID string, limit int, beforeID, afterID, aroundID string, options ...discordgo.RequestOption) ([]*discordgo.Message, error)
}

// uncertainSince is when the card became uncertain: zero when it is not.
func (it feedItem) uncertainSince() time.Time {
	switch {
	case it.proved:
		return time.Time{}
	case it.unknown:
		return it.unknownAt
	case it.replayed:
		// Restored after a restart: the process before this one may have sent it.
		return it.enqueuedAt
	}
	return time.Time{}
}

func (it feedItem) needsProof(now time.Time) bool {
	since := it.uncertainSince()
	if since.IsZero() {
		return false
	}
	if it.noAbsence || it.ambiguous >= feedAmbiguousLimit {
		// May be in a message that its nonce cannot reveal (another attempt made it), or its
		// sends were answered again and again with nothing that proves them: looked for, never
		// sent again on the strength of the nonce.
		return true
	}
	if it.rebuilt || it.viaHook || it.mustLook {
		// A rebuilt card has a new nonce: if the stopped process posted the original (and could
		// not record it), Discord would not recognise this one, however soon it is sent. A card
		// whose unanswered send went through a webhook has no nonce at all. Both are looked for
		// before they are sent, whatever their age.
		return true
	}
	return now.Sub(since) > feedNonceTrust
}

// feedAttempt is one message this process sent and got no answer for: its first and last card
// and how many it held.
type feedAttempt struct {
	head, tail string
	size       int
}

// markUnknown notes on the first n waiting cards that their send - one message - was not
// answered. viaHook: the request went through a webhook, which no nonce protects.
func markUnknown(items []feedItem, n int, at time.Time, viaHook bool) {
	if n > len(items) {
		n = len(items)
	}
	if n <= 0 {
		return
	}
	attempt := feedAttempt{head: items[0].nonce, tail: items[n-1].nonce, size: n}
	for i := 0; i < n; i++ {
		if !items[i].unknown {
			items[i].unknown, items[i].unknownAt = true, at
		}
		items[i].proved = false
		items[i].heldSince = time.Time{}
		if viaHook {
			items[i].viaHook = true
		}
		items[i].noteAttempt(attempt)
	}
}

func (it *feedItem) noteAttempt(a feedAttempt) {
	for _, have := range it.attempts[:it.attemptCount] {
		if have == a {
			return
		}
	}
	if int(it.attemptCount) == len(it.attempts) {
		it.attemptsLost = true // more groupings than are remembered: fall back to the text
		copy(it.attempts[:], it.attempts[1:])
		it.attemptCount--
	}
	it.attempts[it.attemptCount] = a
	it.attemptCount++
}

// sentTogether reports whether the n cards from i on are a message this process is known to have
// sent and got no answer for - or cards about which nothing of the kind is known (restored after
// a restart), which are matched by their text alone.
func sentTogether(items []feedItem, i, n int) bool {
	first := items[i]
	if first.attemptCount == 0 || first.replayed || first.attemptsLost {
		return true
	}
	for _, a := range first.attempts[:first.attemptCount] {
		if a.size == n && a.head == first.nonce && a.tail == items[i+n-1].nonce {
			return true
		}
	}
	return false
}

// unansweredSend reports whether err leaves the outcome of a send unknown.
func unansweredSend(err error) bool {
	if isWebhookUnknown(err) {
		return true
	}
	kind := DeliveryFaultKind(err)
	return kind == FaultNoResponse || kind == FaultServerError
}

// cardText is what a card is recognised by: the text Discord stores as sent.
func cardText(e *discordgo.MessageEmbed) string {
	if e == nil {
		return ""
	}
	var b strings.Builder
	part := func(s string) {
		b.WriteString(strings.TrimSpace(s))
		b.WriteByte(0)
	}
	part(e.Title)
	part(e.Description)
	for _, f := range e.Fields {
		if f != nil {
			part(f.Name)
			part(f.Value)
		}
	}
	if e.Footer != nil {
		part(e.Footer.Text)
	}
	if e.Author != nil {
		part(e.Author.Name)
	}
	return b.String()
}

// provenCard is a message found to hold the first cards of items[at:].
type provenCard struct {
	at, cards int
	message   *discordgo.Message
	// embed is which of the message's embeds proved a rebuilt card; -1 for a card or group
	// proved by the whole message.
	embed int
}

// findProven looks in msgs (as Discord returns them, newest first) for the uncertain cards of
// items. known are message ids the feed already holds; they prove nothing. own says whether this
// installation's sender wrote a message. A message proves the cards from position i on when it
// is our own, no older than the first of them, and its embeds are, in order, exactly those cards
// - each of them uncertain itself, and together a message this process is known to have sent
// (sentTogether). A message proves one run of cards, once.
func findProven(items []feedItem, msgs []*discordgo.Message, known map[string]bool, own func(*discordgo.Message) bool, now time.Time) []provenCard {
	var out []provenCard
	used := map[string]bool{}
	for i := 0; i < len(items); {
		if items[i].rebuilt || !items[i].needsProof(now) {
			i++ // a rebuilt card is looked for on its own (findRebuilt)
			continue
		}
		found := false
		for m := len(msgs) - 1; m >= 0 && !found; m-- { // oldest first
			msg := msgs[m]
			if msg == nil || known[msg.ID] || used[msg.ID] || !own(msg) {
				continue
			}
			n := len(msg.Embeds)
			if n == 0 || i+n > len(items) || msg.Timestamp.Before(items[i].enqueuedAt.Add(-feedProofSkew)) {
				continue
			}
			same := true
			for k := 0; k < n && same; k++ {
				same = !items[i+k].rebuilt && items[i+k].needsProof(now) && canonText(cardText(msg.Embeds[k])) == canonText(cardText(items[i+k].embed))
			}
			if !same || !sentTogether(items, i, n) {
				continue
			}
			out = append(out, provenCard{at: i, cards: n, message: msg, embed: -1})
			used[msg.ID] = true
			i += n
			found = true
		}
		if !found {
			i++
		}
	}
	return out
}

// findRebuilt looks in msgs for the rebuilt cards of items, one card at a time: a rebuilt card is
// proved by one embed of a message of our own, written no earlier than its event was stored. It is not
// matched as a group, because the cards of one event batch are rebuilt one by one and may reach
// the feed in other groups than the stopped process posted them in. known are message ids the
// feed already holds; they prove nothing, except a message this feed came to hold by proving a
// rebuilt card - taken says which of its embeds are spoken for, and the others may still prove
// another card. An embed proves one card only.
func findRebuilt(items []feedItem, msgs []*discordgo.Message, known map[string]bool, taken map[string]map[int]bool, own func(*discordgo.Message) bool, now time.Time) []provenCard {
	var out []provenCard
	used := map[string]map[int]bool{}
	for i := range items {
		if !items[i].rebuilt || !items[i].needsProof(now) {
			continue
		}
		text := cardText(items[i].embed)
		found := false
		for m := len(msgs) - 1; m >= 0 && !found; m-- { // oldest first
			msg := msgs[m]
			if msg == nil || (known[msg.ID] && taken[msg.ID] == nil) || !own(msg) {
				continue
			}
			if msg.Timestamp.Before(items[i].enqueuedAt.Add(-feedProofSkew)) {
				continue
			}
			for k, e := range msg.Embeds {
				if taken[msg.ID][k] || used[msg.ID][k] || cardText(e) != text {
					continue
				}
				if used[msg.ID] == nil {
					used[msg.ID] = map[int]bool{}
				}
				used[msg.ID][k] = true
				out = append(out, provenCard{at: i, cards: 1, message: msg, embed: k})
				found = true
				break
			}
		}
	}
	return out
}

// maxRebuiltProofs bounds the messages remembered as having proved rebuilt cards.
const maxRebuiltProofs = 256

// readForProof reads channelID back to since for a look. why is "" when what it returns is
// enough to say that a card is or is not in the channel; otherwise nothing was established.
func (f *RotatingFeed) readForProof(channelID string, since time.Time) (msgs []*discordgo.Message, own func(*discordgo.Message) bool, why string) {
	reader, ok := f.api.(historyReader)
	if !ok {
		return nil, nil, lookNoReader
	}
	owner, ok := f.api.(messageOwner)
	if !ok {
		return nil, nil, lookOwnerUnknown
	}
	if _, known := owner.OwnsMessage(channelID, nil); !known {
		return nil, nil, lookOwnerUnknown
	}
	before := ""
	for page := 0; ; page++ {
		if f.pastStopDeadline() {
			return nil, nil, lookStopping
		}
		if page == feedHistoryPages {
			return nil, nil, lookIncomplete
		}
		batch, err := reader.ChannelMessages(channelID, feedHistoryLimit, before, "", "", f.requestOptions()...)
		if err != nil {
			why = lookFailed
			if ClassifyDeliveryError(err) == DeliveryConfigFault {
				why = lookDenied
			}
			slog.Warn("component=discord", "msg", "could not read the channel to check an unanswered send",
				"route", f.route, "channel_id", channelID, "reason", why, "class", ClassifyDeliveryError(err), "err", truncateErr(err))
			return nil, nil, why
		}
		msgs = append(msgs, batch...)
		if len(batch) < feedHistoryLimit {
			break // the whole channel
		}
		oldest := batch[len(batch)-1]
		if oldest == nil || oldest.Timestamp.Before(since.Add(-feedProofSkew)) {
			break // back past the card's own time
		}
		before = oldest.ID
	}
	return msgs, func(m *discordgo.Message) bool { owned, _ := owner.OwnsMessage(channelID, m); return owned }, ""
}

// unproven is what a look that established nothing does to items. A card this process sent and
// got no answer for is held: it is not sent again on a guess. A card about which no attempt is
// known (restored, or rebuilt from its owed row) goes out as it did before - except while the
// bot does not know its own id: that passes, and until then every card that needs a look waits.
func (f *RotatingFeed) unproven(items []feedItem, now time.Time, why string) []feedItem {
	out := append([]feedItem(nil), items...)
	held := 0
	for i := range out {
		if !out[i].needsProof(now) {
			continue
		}
		if out[i].unknown || why == lookOwnerUnknown {
			if out[i].heldSince.IsZero() {
				out[i].heldSince = now
			}
			out[i].heldWhy = why
			held++
			continue
		}
		out[i].proved = true
	}
	if held > 0 {
		slog.Warn("component=discord", "msg", "an unanswered send cannot be checked; the card is held, not sent again",
			"route", f.route, "server_id", f.scope.serverID, "channel_id", f.lastChannelIDForLog(), "reason", why, "cards", held,
			"action", "give the bot Read Message History in the feed channel; held cards are looked for again and settled then")
	}
	return out
}

// proveUncertain settles the uncertain cards among items before they are sent again: those found
// in channelID are recorded as posted and returned as shown messages; the rest come back. With
// nothing uncertain past the nonce's trust it does nothing and reads nothing. A card that comes
// back still needing proof (needsProof) is held and must not be sent.
func (f *RotatingFeed) proveUncertain(channelID string, items []feedItem, known map[string]bool) (rest []feedItem, shown []postedCard) {
	now := time.Now()
	var since time.Time
	for _, it := range items {
		if it.needsProof(now) && (since.IsZero() || it.enqueuedAt.Before(since)) {
			since = it.enqueuedAt
		}
	}
	if since.IsZero() || channelID == "" {
		return items, nil
	}
	msgs, own, why := f.readForProof(channelID, since)
	if why != "" {
		return f.unproven(items, now, why), nil
	}
	f.mu.Lock()
	taken := make(map[string]map[int]bool, len(f.rebuiltProofs))
	for id, embeds := range f.rebuiltProofs {
		taken[id] = make(map[int]bool, len(embeds))
		for k := range embeds {
			taken[id][k] = true
		}
	}
	f.mu.Unlock()
	proven := findRebuilt(items, msgs, known, taken, own, now)
	if len(proven) > 0 {
		// A message that proved a rebuilt card is not also read as an unanswered group.
		held := make(map[string]bool, len(known)+len(proven))
		for id := range known {
			held[id] = true
		}
		for _, p := range proven {
			held[p.message.ID] = true
		}
		known = held
	}
	proven = append(proven, findProven(items, msgs, known, own, now)...)
	settled := map[int]bool{}
	shownAt := map[string]int{}
	for _, p := range proven {
		postedAt := p.message.Timestamp
		if postedAt.IsZero() {
			postedAt = now
		}
		for k := 0; k < p.cards; k++ {
			settled[p.at+k] = true
		}
		f.confirmCards(items[p.at:p.at+p.cards], channelID, p.message.ID, postedAt)
		if at, ok := shownAt[p.message.ID]; ok {
			shown[at].cards += p.cards // several rebuilt cards in one message
		} else {
			shownAt[p.message.ID] = len(shown)
			shown = append(shown, postedCard{id: p.message.ID, postedAt: postedAt, cards: p.cards})
		}
		Deliveries.recordReconciled(f.scope, f.route, p.cards)
		if p.embed >= 0 {
			f.mu.Lock()
			if f.rebuiltProofs == nil || len(f.rebuiltProofs) >= maxRebuiltProofs && f.rebuiltProofs[p.message.ID] == nil {
				f.rebuiltProofs = map[string]map[int]bool{}
			}
			if f.rebuiltProofs[p.message.ID] == nil {
				f.rebuiltProofs[p.message.ID] = map[int]bool{}
			}
			f.rebuiltProofs[p.message.ID][p.embed] = true
			f.mu.Unlock()
			slog.Info("component=discord", "msg", "a rebuilt card was already in the channel; it is recorded as posted and not sent again",
				"route", f.route, "channel_id", channelID, "message_id", p.message.ID)
			continue
		}
		slog.Info("component=discord", "msg", "an unanswered send had arrived; the card is recorded as posted and not sent again",
			"route", f.route, "channel_id", channelID, "message_id", p.message.ID, "cards", p.cards)
	}
	rest = items[:0:0]
	inconclusive := 0
	defer func() { f.noteReason(ReasonLookInconclusive, inconclusive) }()
	f.mu.Lock()
	textTrusted := f.textSameSeen && !f.textDifferenceLogged
	f.mu.Unlock()
	nonced := f.nonced()
	accounted := make(map[string]bool, len(proven))
	for _, p := range proven {
		accounted[p.message.ID] = true
	}
	for i, it := range items {
		if settled[i] {
			continue
		}
		switch {
		case !it.needsProof(now):
		case it.noAbsence || it.ambiguous >= feedAmbiguousLimit:
			// The channel was read and the card was not recognised in it - which, for this
			// card, does not show that it is not there. It is held, not sent again.
			if it.heldSince.IsZero() {
				it.heldSince = now
			}
			if it.heldWhy == "" || !it.noAbsence {
				it.heldWhy = ReasonLookInconclusive
			}
			if !it.unknown {
				it.unknown, it.unknownAt = true, now
			}
			inconclusive++
		case !textTrusted && !(nonced && it.att != nil && !it.viaHook && !it.mustLook && !it.rebuilt && now.Sub(it.att.firstAt) <= feedNonceTrust) &&
			unaccountedMessage(msgs, known, accounted, own, it):
			// No message was recognised as this card's by its text - and Discord is not known
			// to store the text as sent. A message of ours with as many cards as the card's
			// attempt, written since that attempt and held by nobody, may be it: the card is
			// not sent again on a guess. (While Discord still knows the attempt's nonce, sending
			// the attempt again is no guess: it returns that message.)
			if it.heldSince.IsZero() {
				it.heldSince = now
			}
			it.heldWhy = ReasonLookInconclusive
			if !it.unknown {
				it.unknown, it.unknownAt = true, now
			}
			it.noAbsence = true
			inconclusive++
		default:
			// The channel was read and the card is not in it: it may be sent again.
			it.proved = true
			it.heldSince, it.heldWhy = time.Time{}, ""
		}
		rest = append(rest, it)
	}
	return rest, shown
}

// unaccountedMessage reports whether msgs holds a message that may be the one it's attempt made,
// going by structure alone: written by this installation, held by no card of this feed (known)
// and not just used as a proof (accounted), with exactly as many cards as the attempt, and no
// older than the attempt. A card whose attempt is not known has no such message.
func unaccountedMessage(msgs []*discordgo.Message, known, accounted map[string]bool, own func(*discordgo.Message) bool, it feedItem) bool {
	size, at := it.pinSize, it.pinAt
	if it.att != nil {
		size, at = it.att.size(), it.att.firstAt
	}
	if size <= 0 || at.IsZero() {
		return false
	}
	for _, msg := range msgs {
		if msg == nil || known[msg.ID] || accounted[msg.ID] || !own(msg) {
			continue
		}
		if len(msg.Embeds) == size && !msg.Timestamp.Before(at.Add(-feedProofSkew)) {
			return true
		}
	}
	return false
}

// proveUncertainPending is proveUncertain for an immediate feed's queue: cards found in the
// channel leave the queue and join the window; cards held too long step aside. It reports whether
// the card now at the head may be sent (or the queue is empty).
func (f *RotatingFeed) proveUncertainPending(channelID string) (headFree bool) {
	now := time.Now()
	f.mu.Lock()
	need := false
	for _, it := range f.pending {
		if it.needsProof(now) {
			need = true
			break
		}
	}
	if !need {
		f.mu.Unlock()
		return true
	}
	items := append([]feedItem(nil), f.pending...)
	known := f.knownIDsLocked()
	f.mu.Unlock()

	rest, shown := f.proveUncertain(channelID, items, known)
	state := make(map[string]feedItem, len(rest))
	for _, it := range rest {
		state[it.nonce] = it
	}
	f.mu.Lock()
	// Only this goroutine removes cards; producers may have added some behind those read.
	keep := f.pending[:0]
	for i, it := range f.pending {
		if i < len(items) {
			kept, ok := state[it.nonce]
			if !ok {
				continue // found in the channel
			}
			it.proved, it.heldSince, it.heldWhy = kept.proved, kept.heldSince, kept.heldWhy
			it.unknown, it.unknownAt = kept.unknown, kept.unknownAt
		}
		keep = append(keep, it)
	}
	f.pending = keep
	f.mergeShownLocked(shown)
	closed := f.shelveHeldLocked(time.Now())
	headFree = len(f.pending) == 0 || !f.pending[0].needsProof(time.Now())
	f.mu.Unlock()
	f.closeUnknown(closed)
	return headFree
}

// knownIDsLocked is the messages the feed already holds: they prove nothing new. Caller holds f.mu.
func (f *RotatingFeed) knownIDsLocked() map[string]bool {
	known := make(map[string]bool, len(f.window)+len(f.orphans)+len(f.lastMsgIDs))
	for _, c := range f.window {
		known[c.id] = true
	}
	for _, o := range f.orphans {
		known[o.id] = true
	}
	for _, id := range f.lastMsgIDs {
		known[id] = true
	}
	return known
}

// mergeShownLocked takes messages found by a look into the immediate window. Caller holds f.mu.
func (f *RotatingFeed) mergeShownLocked(shown []postedCard) {
	for _, c := range shown {
		merged := false
		for i := range f.window {
			if f.window[i].id == c.id {
				// The message is held already: another of its cards was proved in an earlier pass.
				f.window[i].cards = f.window[i].count() + c.cards
				merged = true
				break
			}
		}
		if !merged {
			f.window = append(f.window, c)
		}
	}
}

// shelveHeldLocked moves the cards that have been held for feedUncertainHold out of the queue,
// so the cards behind them can go. It returns the cards pushed out of the bounded shelf, to be
// closed by the caller without the lock. Caller holds f.mu.
func (f *RotatingFeed) shelveHeldLocked(now time.Time) (closed []feedItem) {
	keep := f.pending[:0]
	for _, it := range f.pending {
		if it.unknown && !it.proved && !it.heldSince.IsZero() && now.Sub(it.heldSince) >= feedUncertainHold {
			f.unresolved = append(f.unresolved, it)
			continue
		}
		keep = append(keep, it)
	}
	f.pending = keep
	if over := len(f.unresolved) - maxUnresolvedCards; over > 0 {
		closed = append(closed, f.unresolved[:over]...)
		f.unresolved = append([]feedItem(nil), f.unresolved[over:]...)
	}
	return closed
}

// closeUnknown closes cards whose outcome was never established: recorded as OUTCOME_UNKNOWN in
// the journal (no later start sends them) and counted. The event is stored; only whether its
// card is in the channel is not known.
func (f *RotatingFeed) closeUnknown(items []feedItem) {
	if len(items) == 0 {
		return
	}
	f.journalDropped(items, dropOutcomeUnknown)
	Deliveries.recordDropped(f.scope, f.route, len(items))
	Deliveries.recordExpired(f.scope, f.route, len(items))
	slog.Error("component=discord", "msg", "cards closed with an unknown outcome: sent, never answered, and the channel could not be read in time",
		"route", f.route, "server_id", f.scope.serverID, "cards", len(items), "reason", dropOutcomeUnknown,
		"action", "check the feed channel for these cards; give the bot Read Message History so this can be settled automatically")
}

// relookUnresolved looks again for the cards that stepped aside, at most every
// feedUnresolvedLook. Found: recorded as posted (returned as shown messages). Channel read and
// not there: back at the head of the queue to be sent. Still not readable: they wait, until
// feedReplayWindow after they were queued, then they are closed as OUTCOME_UNKNOWN.
func (f *RotatingFeed) relookUnresolved(channelID string) (shown []postedCard) {
	now := time.Now()
	f.mu.Lock()
	if len(f.unresolved) == 0 || now.Before(f.unresolvedLookAt) || channelID == "" {
		f.mu.Unlock()
		return nil
	}
	items := f.unresolved
	f.unresolved = nil
	f.unresolvedLookAt = now.Add(feedUnresolvedLook)
	known := f.knownIDsLocked()
	f.mu.Unlock()

	rest, shown := f.proveUncertain(channelID, items, known)
	var back, still, closed []feedItem
	for _, it := range rest {
		switch {
		case !it.needsProof(now):
			back = append(back, it)
		case now.Sub(it.enqueuedAt) > feedReplayWindow:
			closed = append(closed, it)
		default:
			still = append(still, it)
		}
	}
	f.mu.Lock()
	f.unresolved = append(still, f.unresolved...)
	f.pending = append(back, f.pending...)
	f.mu.Unlock()
	f.closeUnknown(closed)
	if len(back) > 0 {
		slog.Info("component=discord", "msg", "held cards were not in the channel; they are sent now", "route", f.route, "server_id", f.scope.serverID, "cards", len(back))
	}
	return shown
}

func (f *RotatingFeed) lastChannelIDForLog() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastChannelID
}
