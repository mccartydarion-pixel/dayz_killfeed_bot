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
// Phase 2.2 closed what phase 2 still sent without proof: a card restored from the journal in a
// channel that could not be read. What a row records about its card is now read as evidence
// (feed_journal.go, cardEvidence), and only a card that was provably never sent goes out after a
// look that established nothing:
//
//   - a recorded attempt: the request may have been made. While Discord still knows the nonce and
//     the bot itself would send, the same attempt is sent again (Discord answers with the message
//     that exists). After that - or at once when a webhook is or was the sender - the card is
//     looked for, and held when the look establishes nothing;
//   - a row of a build that recorded no attempts: nothing says whether the card was sent, or
//     inside which message. It is looked for before anything is sent, recognised one card at a
//     time in a message of this installation's, and held when the look establishes nothing or
//     the channel holds a message of ours that no record accounts for;
//   - a row marked "may be posted" by the process before (migration 0152): as that process held it;
//   - a row this build wrote with no attempt on it: never sent - an attempt is recorded before its
//     request is made, and taken off again only when every request was refused with an answer.
//
// A held card of a process before this one steps aside at once, so that the cards queued since
// go on; it is looked for again every feedUnresolvedLook and closed as OUTCOME_UNKNOWN at the
// end of feedReplayWindow.
//
// Residual risk, stated exactly. "Provably never sent" rests on the journal having been writable
// when the card was sent. If the journal could not be written at all (the attempt could not be
// recorded, and the card went out alone, as a feed without a journal sends it), Discord accepted
// the request without answering, the process died before the journal came back, the next start
// came after Discord forgot the nonce, and the channel cannot be read - then the row, or the
// owed row a card is rebuilt from, reads "never sent" and the card is sent a second time. Every
// one of those conditions is needed. As soon as the journal takes writes again the process
// records such a card as "may be posted" (recordUncertain). This is not exactly-once delivery to
// Discord, and does not claim to be.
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
	// lookHooksUnverified: the channel holds webhook messages and the channel's webhooks could not
	// be listed, so it is not known which of them are this installation's own.
	lookHooksUnverified = "WEBHOOKS_UNVERIFIED"
)

// hookVerifier is a sender that may post through a webhook (feed_identity.go). After a restart
// nothing in memory says which webhooks are this installation's: before a look judges webhook
// messages, the channel's webhooks are listed once more.
type hookVerifier interface {
	// FeedUsesHook reports whether this sender would post the next card through a webhook.
	FeedUsesHook() bool
	// VerifyFeedHooks lists the channel's webhooks and notes which are the bot's own. false: the
	// list could not be read.
	VerifyFeedHooks(channelID string, options ...discordgo.RequestOption) bool
	// FeedHookListed reports whether the webhook was in the channel's list when it was last read.
	// A webhook message whose webhook is not listed has an author that cannot be established.
	FeedHookListed(channelID, hookID string) bool
}

// usesHook reports whether this feed's sender would post through a webhook now.
func (f *RotatingFeed) usesHook() bool {
	v, ok := f.api.(hookVerifier)
	return ok && v.FeedUsesHook()
}

// perEmbed reports whether the card is recognised in a message one card at a time: nothing
// records the message it was part of - a card rebuilt from its owed row, a card of a build
// without attempt records, a card restored with nothing but "may be posted".
func (it feedItem) perEmbed() bool { return it.rebuilt || it.legacy || it.uncertainRecorded }

// hookInvolved reports whether a webhook may have posted the card.
func (it feedItem) hookInvolved() bool { return it.viaHook || it.legacy || it.uncertainRecorded }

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
		if items[i].perEmbed() || !items[i].needsProof(now) {
			i++ // a rebuilt or legacy card is looked for on its own (findRebuilt)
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
				same = !items[i+k].perEmbed() && items[i+k].needsProof(now) && canonText(cardText(msg.Embeds[k])) == canonText(cardText(items[i+k].embed))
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
//
// A card of a build without attempt records, and a card restored as "may be posted", are looked
// for the same way (Phase 2.2) - compared as canonText compares, since what Discord stores is not
// always the text it was sent. used is the embeds this look took, by message.
func findRebuilt(items []feedItem, msgs []*discordgo.Message, known map[string]bool, taken map[string]map[int]bool, own func(*discordgo.Message) bool, now time.Time) (out []provenCard, used map[string]map[int]bool) {
	used = map[string]map[int]bool{}
	for i := range items {
		if !items[i].perEmbed() || !items[i].needsProof(now) {
			continue
		}
		text := cardText(items[i].embed)
		same := func(e *discordgo.MessageEmbed) bool { return cardText(e) == text }
		if !items[i].rebuilt {
			canon := canonText(text)
			same = func(e *discordgo.MessageEmbed) bool { return canonText(cardText(e)) == canon }
		}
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
				if taken[msg.ID][k] || used[msg.ID][k] || !same(e) {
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
	return out, used
}

// unexplainedMessage reports whether msgs holds a message of this installation's, no older than
// the card, with a card in it that nothing accounts for: not a message the feed holds whole
// (known, with no per-card claims), not one a group was just proved by (accounted), and with more
// cards than are claimed in it (claims). Such a message may hold the card under a text Discord
// changed: the card is not established as absent.
func unexplainedMessage(msgs []*discordgo.Message, known, accounted map[string]bool, claims func(id string) int, own func(*discordgo.Message) bool, it feedItem) bool {
	for _, msg := range msgs {
		if msg == nil || accounted[msg.ID] || !own(msg) || msg.Timestamp.Before(it.enqueuedAt.Add(-feedProofSkew)) {
			continue
		}
		c := claims(msg.ID)
		if known[msg.ID] && c < 0 {
			continue
		}
		if c < len(msg.Embeds) {
			return true
		}
	}
	return false
}

// maxRebuiltProofs bounds the messages remembered as having proved rebuilt cards.
const maxRebuiltProofs = 256

// readForProof reads channelID back to since for a look. why is "" when what it returns is
// enough to say that a card is or is not in the channel; otherwise nothing was established.
//
// hooks: a webhook may have posted one of the cards looked for. Then the channel's webhooks are
// listed when it holds webhook messages (a process that has just started knows none as its own),
// and strange says of a message that its author cannot be established - a webhook that is no
// longer in the channel. Without hooks, strange is never true.
func (f *RotatingFeed) readForProof(channelID string, since time.Time, hooks bool) (msgs []*discordgo.Message, own, strange func(*discordgo.Message) bool, why string) {
	strange = func(*discordgo.Message) bool { return false }
	reader, ok := f.api.(historyReader)
	if !ok {
		return nil, nil, strange, lookNoReader
	}
	owner, ok := f.api.(messageOwner)
	if !ok {
		return nil, nil, strange, lookOwnerUnknown
	}
	if _, known := owner.OwnsMessage(channelID, nil); !known {
		return nil, nil, strange, lookOwnerUnknown
	}
	before := ""
	for page := 0; ; page++ {
		if f.pastStopDeadline() {
			return nil, nil, strange, lookStopping
		}
		if page == feedHistoryPages {
			return nil, nil, strange, lookIncomplete
		}
		batch, err := reader.ChannelMessages(channelID, feedHistoryLimit, before, "", "", f.requestOptions()...)
		if err != nil {
			why = lookFailed
			if ClassifyDeliveryError(err) == DeliveryConfigFault {
				why = lookDenied
			}
			slog.Warn("component=discord", "msg", "could not read the channel to check an unanswered send",
				"route", f.route, "channel_id", channelID, "reason", why, "class", ClassifyDeliveryError(err), "err", truncateErr(err))
			return nil, nil, strange, why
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
	if v, ok := f.api.(hookVerifier); ok && hooks {
		fromHook := false
		for _, m := range msgs {
			if m != nil && m.WebhookID != "" && !m.Timestamp.Before(since.Add(-feedProofSkew)) {
				fromHook = true
				break
			}
		}
		if fromHook {
			if f.pastStopDeadline() {
				return nil, nil, strange, lookStopping
			}
			if !v.VerifyFeedHooks(channelID, f.requestOptions()...) {
				slog.Warn("component=discord", "msg", "could not list the channel's webhooks to check an unanswered send",
					"route", f.route, "channel_id", channelID, "reason", lookHooksUnverified)
				return nil, nil, strange, lookHooksUnverified
			}
			strange = func(m *discordgo.Message) bool {
				return m != nil && m.WebhookID != "" && !v.FeedHookListed(channelID, m.WebhookID)
			}
		}
	}
	return msgs, func(m *discordgo.Message) bool { owned, _ := owner.OwnsMessage(channelID, m); return owned }, strange, ""
}

// unproven is what a look that established nothing does to items. A card that may have been sent
// is held: it is not sent again on a guess. That is a card this process sent and got no answer
// for, and (Phase 2.2) every card a process before this one may have sent: one with a recorded
// attempt, one of a build that recorded no attempts, one recorded as "may be posted". A look that
// could not be made - no permission, a failed or cut-short read, an author that cannot be
// established - is never the reason such a card goes out.
//
// What still goes out after such a look is a card that was provably never sent: a row this build
// wrote that carries no attempt (an attempt is recorded before its request is made), and a card
// rebuilt from its owed row (the row is removed by the statement that records the card). Both
// rest on the journal having been writable when the card was sent; see the note on residual risk
// at the top of this file. While the bot does not know its own id every card that needs a look
// waits: that passes.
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
	hooks := false
	for _, it := range items {
		if !it.needsProof(now) {
			continue
		}
		if since.IsZero() || it.enqueuedAt.Before(since) {
			since = it.enqueuedAt
		}
		hooks = hooks || it.hookInvolved()
	}
	if since.IsZero() || channelID == "" {
		return items, nil
	}
	msgs, own, strange, why := f.readForProof(channelID, since, hooks || f.usesHook())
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
	proven, used := findRebuilt(items, msgs, known, taken, own, now)
	claims := func(id string) int {
		if taken[id] == nil && used[id] == nil {
			return -1
		}
		return len(taken[id]) + len(used[id])
	}
	wasKnown := known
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
			slog.Info("component=discord", "msg", "a card was already in the channel; it is recorded as posted and not sent again",
				"route", f.route, "channel_id", channelID, "message_id", p.message.ID, "rebuilt", items[p.at].rebuilt, "legacy", items[p.at].legacy)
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
	whole := make(map[string]bool, len(proven))
	for _, p := range proven {
		accounted[p.message.ID] = true
		if p.embed < 0 {
			whole[p.message.ID] = true
		}
	}
	// A webhook message whose webhook is no longer in the channel, written since the card was
	// queued: its author cannot be established. It may be this installation's - a webhook that
	// was deleted since - holding the card.
	strangeSince := func(it feedItem) bool {
		for _, msg := range msgs {
			if msg != nil && !wasKnown[msg.ID] && strange(msg) && !msg.Timestamp.Before(it.enqueuedAt.Add(-feedProofSkew)) {
				return true
			}
		}
		return false
	}
	legacyHeld := 0
	defer func() { f.noteReason(ReasonLegacyHeld, legacyHeld) }()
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
		case (it.legacy || it.uncertainRecorded) && unexplainedMessage(msgs, wasKnown, whole, claims, own, it),
			it.hookInvolved() && strangeSince(it):
			// A card nothing records the sending of was not recognised - and the channel holds a
			// message that may be its own all the same: one of this installation's with a card
			// no record accounts for, or one whose author cannot be established. Not sent on a
			// guess; looked for again, since such a message may be settled by a later pass.
			if it.heldSince.IsZero() {
				it.heldSince = now
			}
			it.heldWhy = ReasonLegacyHeld
			if !it.unknown {
				it.unknown, it.unknownAt = true, now
			}
			legacyHeld++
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
		// A card a process before this one left behind does not keep the head: the cards queued
		// since - which nothing makes uncertain - go on at once (Phase 2.2).
		if it.unknown && !it.proved && !it.heldSince.IsZero() && (it.carried && it.heldWhy != lookOwnerUnknown || now.Sub(it.heldSince) >= feedUncertainHold) {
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
	Deliveries.recordTerminalUnknown(f.scope, f.route, len(items))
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
	// While they are looked for they are still unresolved to whoever reads the feed's state
	// (Health): a look is a request to Discord, and a status read during it must not find a
	// feed that holds nothing.
	f.relooking = items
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
			if it.heldSince.IsZero() {
				it.heldSince = now
			}
			still = append(still, it)
		}
	}
	f.mu.Lock()
	f.relooking = nil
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
