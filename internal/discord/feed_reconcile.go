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
// The limits, stated plainly: the search covers the channel's last feedHistoryLimit messages; it
// needs the bot to be able to read the channel's history; and a card is recognised by its text.
// When the channel cannot be read the card is sent under its nonce as before, and stays counted
// as an unknown outcome. This is not exactly-once delivery to Discord, and does not claim to be.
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

// feedHistoryLimit is how many of a channel's most recent messages one search reads (the most
// Discord returns in one request).
const feedHistoryLimit = 100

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
	if it.rebuilt {
		// A rebuilt card has a new nonce: if the stopped process posted the original (and could
		// not record it), Discord would not recognise this one, however soon it is sent. It is
		// looked for before it is sent, whatever its age.
		return true
	}
	return now.Sub(since) > feedNonceTrust
}

// markUnknown notes on the first n waiting cards that their send was not answered.
func markUnknown(items []feedItem, n int, at time.Time) {
	for i := 0; i < n && i < len(items); i++ {
		if !items[i].unknown {
			items[i].unknown, items[i].unknownAt = true, at
		}
		items[i].proved = false
	}
}

// unansweredSend reports whether err leaves the outcome of a send unknown.
func unansweredSend(err error) bool {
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
// items. known are message ids the feed already holds; they prove nothing. A message proves the
// card at position i when a bot wrote it no earlier than the card was queued and its embeds are,
// in order, exactly the cards from i on (one card, or the group that was sent together).
func findProven(items []feedItem, msgs []*discordgo.Message, known map[string]bool, now time.Time) []provenCard {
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
			if msg == nil || known[msg.ID] || used[msg.ID] || msg.Author == nil || !msg.Author.Bot {
				continue
			}
			n := len(msg.Embeds)
			if n == 0 || i+n > len(items) || msg.Timestamp.Before(items[i].enqueuedAt.Add(-feedProofSkew)) {
				continue
			}
			same := true
			for k := 0; k < n && same; k++ {
				same = cardText(msg.Embeds[k]) == cardText(items[i+k].embed)
			}
			if !same {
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
// proved by one embed of a message a bot wrote no earlier than its event was stored. It is not
// matched as a group, because the cards of one event batch are rebuilt one by one and may reach
// the feed in other groups than the stopped process posted them in. known are message ids the
// feed already holds; they prove nothing, except a message this feed came to hold by proving a
// rebuilt card - taken says which of its embeds are spoken for, and the others may still prove
// another card. An embed proves one card only.
func findRebuilt(items []feedItem, msgs []*discordgo.Message, known map[string]bool, taken map[string]map[int]bool, now time.Time) []provenCard {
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
			if msg == nil || msg.Author == nil || !msg.Author.Bot || (known[msg.ID] && taken[msg.ID] == nil) {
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

// proveUncertain settles the uncertain cards among items before they are sent again: those found
// in channelID are recorded as posted and returned as shown messages; the rest come back to be
// sent. With nothing uncertain past the nonce's trust it does nothing and reads nothing. When
// the channel cannot be read, every card comes back unchanged (and still uncertain).
func (f *RotatingFeed) proveUncertain(channelID string, items []feedItem, known map[string]bool) (rest []feedItem, shown []postedCard) {
	now := time.Now()
	need := false
	for _, it := range items {
		if it.needsProof(now) {
			need = true
			break
		}
	}
	if !need || channelID == "" {
		return items, nil
	}
	reader, ok := f.api.(historyReader)
	if !ok {
		return items, nil
	}
	if f.pastStopDeadline() {
		return items, nil
	}
	msgs, err := reader.ChannelMessages(channelID, feedHistoryLimit, "", "", "", f.requestOptions()...)
	if err != nil {
		slog.Warn("component=discord", "msg", "could not read the channel to check an unanswered send; the card goes out under its nonce",
			"route", f.route, "channel_id", channelID, "class", ClassifyDeliveryError(err), "err", truncateErr(err))
		return items, nil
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
	proven := findRebuilt(items, msgs, known, taken, now)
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
	proven = append(proven, findProven(items, msgs, known, now)...)
	settled := map[int]bool{}
	shownAt := map[string]int{}
	for _, p := range proven {
		postedAt := p.message.Timestamp
		if postedAt.IsZero() {
			postedAt = now
		}
		for k := 0; k < p.cards; k++ {
			settled[p.at+k] = true
			f.journalPosted(items[p.at+k], channelID, p.message.ID, postedAt)
		}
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
	for i, it := range items {
		if settled[i] {
			continue
		}
		if it.needsProof(now) {
			// The channel was read and the card is not in it: it may be sent again.
			it.proved = true
		}
		rest = append(rest, it)
	}
	return rest, shown
}

// proveUncertainPending is proveUncertain for an immediate feed's queue: cards found in the
// channel leave the queue and join the window.
func (f *RotatingFeed) proveUncertainPending(channelID string) {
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
		for i := range f.pending {
			f.pending[i].looked = true
		}
		f.mu.Unlock()
		return
	}
	items := append([]feedItem(nil), f.pending...)
	known := make(map[string]bool, len(f.window)+len(f.orphans))
	for _, c := range f.window {
		known[c.id] = true
	}
	for _, o := range f.orphans {
		known[o.id] = true
	}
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
			it.proved = kept.proved
			// Looked for, or the channel could not be read: either way it may go out now.
			it.looked = true
		}
		keep = append(keep, it)
	}
	f.pending = keep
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
	f.mu.Unlock()
}
