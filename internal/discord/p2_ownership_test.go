package discord

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Production hardening phase 2, section 2: recovery that knows what is its own. The tests run the
// real feed and the real identity sender (feed_identity.go) against p2Discord, a channel that
// keeps who wrote each message - the bot, one of its webhooks, another bot, a foreign webhook or
// a person - and can lose a reply after it accepted a request.

const (
	p2Self    = "bot-self"
	p2Channel = "chan-p2"
)

type p2Msg struct {
	id, nonce, ch   string
	titles          []string
	author, hook    string
	human           bool
	at              time.Time
	deleted         bool
	deletedThrough  string
	everAnsweredFor bool
}

// p2Verdict is how one request ends.
type p2Verdict int

const (
	p2OK        p2Verdict = iota
	p2LostReply           // accepted by Discord, the reply never arrives
	p2Timeout             // never reaches Discord
	p2Gone                // 404: the webhook does not exist
	p2Limited             // 429
	p2Server              // 502, and Discord did accept it
)

type p2Discord struct {
	mu      sync.Mutex
	msgs    []*p2Msg
	byNonce map[string]*p2Msg
	hooks   []*discordgo.Webhook
	noSelf  bool

	hookScript func(n int) p2Verdict
	botScript  func(n int) p2Verdict
	historyErr error

	hookSends, botSends, reads, hookCreates int
	deleteCalls                             []string // "bot:<id>" or "hook:<hookID>:<id>"
}

func newP2Discord() *p2Discord { return &p2Discord{byNonce: map[string]*p2Msg{}} }

func (d *p2Discord) SelfUserID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.noSelf {
		return ""
	}
	return p2Self
}

func (d *p2Discord) OwnsMessage(_ string, msg *discordgo.Message) (bool, bool) {
	if d.SelfUserID() == "" {
		return false, false
	}
	return msg != nil && msg.WebhookID == "" && msg.Author != nil && msg.Author.ID == p2Self, true
}

func p2Titles(embeds []*discordgo.MessageEmbed) []string {
	out := make([]string, len(embeds))
	for i, e := range embeds {
		out[i] = e.Title
	}
	return out
}

func (d *p2Discord) answer(m *p2Msg) *discordgo.Message {
	embeds := make([]*discordgo.MessageEmbed, len(m.titles))
	for i, t := range m.titles {
		embeds[i] = &discordgo.MessageEmbed{Title: t}
	}
	in := m.ch
	if in == "" {
		in = p2Channel
	}
	msg := &discordgo.Message{ID: m.id, ChannelID: in, Embeds: embeds, Timestamp: m.at, WebhookID: m.hook}
	if !m.human {
		msg.Author = &discordgo.User{ID: m.author, Bot: true, Username: "Champion"}
	} else {
		msg.Author = &discordgo.User{ID: m.author}
	}
	return msg
}

// seed puts a message by someone else into the channel.
func (d *p2Discord) seed(author, hook string, human bool, titles ...string) *p2Msg {
	d.mu.Lock()
	defer d.mu.Unlock()
	m := &p2Msg{id: "m-" + strconv.Itoa(len(d.msgs)+1), titles: titles, author: author, hook: hook, human: human, at: time.Now()}
	d.msgs = append(d.msgs, m)
	return m
}

func p2Fail(v p2Verdict) error {
	switch v {
	case p2Gone:
		return restErr(404, 10015, "")
	case p2Limited:
		return restErr(429, 0, "1")
	case p2Server:
		return restErr(502, 0, "")
	}
	return errB09NoReply
}

func (d *p2Discord) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, options ...discordgo.RequestOption) (*discordgo.Message, error) {
	return d.ChannelMessageSendNonceOptions(channelID, data, "", options...)
}

func (d *p2Discord) ChannelMessageSendNonce(channelID string, data *discordgo.MessageSend, nonce string) (*discordgo.Message, error) {
	return d.ChannelMessageSendNonceOptions(channelID, data, nonce)
}

func (d *p2Discord) ChannelMessageSendNonceOptions(channelID string, data *discordgo.MessageSend, nonce string, options ...discordgo.RequestOption) (*discordgo.Message, error) {
	if err := optionsCancelled(options); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.botSends++
	v := p2OK
	if d.botScript != nil {
		v = d.botScript(d.botSends)
	}
	if v == p2Timeout || v == p2Gone || v == p2Limited {
		return nil, p2Fail(v)
	}
	m := d.byNonce[nonce]
	if m == nil || nonce == "" {
		m = &p2Msg{id: "m-" + strconv.Itoa(len(d.msgs)+1), nonce: nonce, ch: channelID, titles: p2Titles(data.Embeds), author: p2Self, at: time.Now()}
		d.msgs = append(d.msgs, m)
		if nonce != "" {
			d.byNonce[nonce] = m
		}
	}
	if v != p2OK {
		return nil, p2Fail(v)
	}
	return d.answer(m), nil
}

func (d *p2Discord) ChannelWebhooks(string, ...discordgo.RequestOption) ([]*discordgo.Webhook, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]*discordgo.Webhook(nil), d.hooks...), nil
}

func (d *p2Discord) WebhookCreate(channelID, name, _ string, _ ...discordgo.RequestOption) (*discordgo.Webhook, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.hookCreates++
	h := &discordgo.Webhook{ID: "hook-own-" + strconv.Itoa(d.hookCreates), Token: "tok", Name: name, ChannelID: channelID, User: &discordgo.User{ID: p2Self}}
	d.hooks = append(d.hooks, h)
	return h, nil
}

func (d *p2Discord) WebhookExecute(id, _ string, _ bool, data *discordgo.WebhookParams, options ...discordgo.RequestOption) (*discordgo.Message, error) {
	if err := optionsCancelled(options); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.hookSends++
	v := p2OK
	if d.hookScript != nil {
		v = d.hookScript(d.hookSends)
	}
	if v == p2Timeout || v == p2Gone || v == p2Limited {
		return nil, p2Fail(v)
	}
	m := &p2Msg{id: "m-" + strconv.Itoa(len(d.msgs)+1), titles: p2Titles(data.Embeds), author: id, hook: id, at: time.Now()}
	d.msgs = append(d.msgs, m)
	if v != p2OK {
		return nil, p2Fail(v)
	}
	return d.answer(m), nil
}

func (d *p2Discord) remove(through string, ids ...string) {
	for _, id := range ids {
		d.deleteCalls = append(d.deleteCalls, through+":"+id)
		for _, m := range d.msgs {
			if m.id == id {
				m.deleted, m.deletedThrough = true, through
			}
		}
	}
}

func (d *p2Discord) WebhookMessageDelete(hookID, _, messageID string, _ ...discordgo.RequestOption) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.remove("hook:"+hookID, messageID)
	return nil
}

func (d *p2Discord) ChannelMessageDelete(_, messageID string, _ ...discordgo.RequestOption) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.remove("bot", messageID)
	return nil
}

func (d *p2Discord) ChannelMessagesBulkDelete(_ string, ids []string, _ ...discordgo.RequestOption) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.remove("bot", ids...)
	return nil
}

func (d *p2Discord) ChannelMessages(_ string, limit int, before, _, _ string, _ ...discordgo.RequestOption) ([]*discordgo.Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reads++
	if d.historyErr != nil {
		return nil, d.historyErr
	}
	start := len(d.msgs) - 1
	if before != "" {
		for i, m := range d.msgs {
			if m.id == before {
				start = i - 1
				break
			}
		}
	}
	var out []*discordgo.Message
	for i := start; i >= 0 && len(out) < limit; i-- {
		if !d.msgs[i].deleted {
			out = append(out, d.answer(d.msgs[i]))
		}
	}
	return out, nil
}

// shown is every card in the channel, oldest first, with who wrote it: "title@author".
func (d *p2Discord) shown() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, m := range d.msgs {
		if m.deleted {
			continue
		}
		for _, t := range m.titles {
			out = append(out, t+"@"+m.author)
		}
	}
	return out
}

// shownIn is the cards the bot itself sent to one channel that are still there, oldest first.
func (d *p2Discord) shownIn(channelID string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, m := range d.msgs {
		if !m.deleted && m.ch == channelID {
			out = append(out, m.titles...)
		}
	}
	return out
}

func (d *p2Discord) counts() (hook, bot, reads int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.hookSends, d.botSends, d.reads
}

func (d *p2Discord) set(f func()) {
	d.mu.Lock()
	f()
	d.mu.Unlock()
}

func p2Card(n int) *discordgo.MessageEmbed {
	return &discordgo.MessageEmbed{Title: fmt.Sprintf("card-%02d", n)}
}

// p2Feed is an immediate (or rotating) feed on d, with or without a feed identity, recording in
// j. It is driven pass by pass by the test (pass), not by its own goroutine.
func p2Feed(t *testing.T, d *p2Discord, mode string, identity bool, j *memJournal) *RotatingFeed {
	t.Helper()
	var api rotatingFeedAPI = d
	if identity {
		store := &fakeIdentityStore{identity: repository.FeedIdentitySettings{Enabled: true, Name: "Server One"}, ok: true}
		api = NewFeedIdentity(store).Sender(d, 1).(rotatingFeedAPI)
	}
	f := NewRotatingFeed(api, nil, "", func(*GuildSetup) string { return "" }, time.Hour, 50)
	f.SetRouteChannelResolver(func() string { return p2Channel })
	f.SetMode(mode)
	f.SetDeliveryScope(Deliveries.Activate(1))
	if j != nil {
		f.SetJournal(j, "KILLFEED:1")
	}
	t.Cleanup(f.stopRetryTimer)
	return f
}

func p2Pass(f *RotatingFeed) {
	if f.mode == FeedModeRotating {
		f.flush()
		return
	}
	f.postImmediate()
}

func p2Queue(f *RotatingFeed, from, to int) {
	for n := from; n <= to; n++ {
		f.EnqueueDetected(p2Card(n), time.Now())
	}
}

func p2Want(t *testing.T, d *p2Discord, want ...string) {
	t.Helper()
	if got := d.shown(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("the channel shows %v, want %v", got, want)
	}
}

func p2Setup(t *testing.T) {
	t.Helper()
	b09Setup(t)
	ph05Trust(t, -time.Second) // every unanswered send is past the nonce's trust
}

func p2Hold(t *testing.T, hold, look time.Duration) {
	t.Helper()
	oldHold, oldLook := feedUncertainHold, feedUnresolvedLook
	feedUncertainHold, feedUnresolvedLook = hold, look
	t.Cleanup(func() { feedUncertainHold, feedUnresolvedLook = oldHold, oldLook })
}

// 2A. A card whose send was not answered and never arrived, and a channel in which someone else
// has posted the identical card. Until phase 2 any bot's message with the card's text settled it:
// the feed recorded the stranger's message as its own post - the card was never shown by us, and
// the stranger's message was later deleted as "our" expired card.
func TestP2AnotherSendersIdenticalCardIsNeitherProofNorOurs(t *testing.T) {
	cases := []struct {
		name         string
		author, hook string
		human        bool
	}{
		{name: "another bot", author: "bot-other"},
		{name: "a person", author: "user-1", human: true},
		{name: "a webhook that is not ours, with our webhook's name", author: "hook-foreign", hook: "hook-foreign"},
	}
	for _, mode := range []string{FeedModeImmediate, FeedModeRotating} {
		for _, c := range cases {
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				p2Setup(t)
				d := newP2Discord()
				d.botScript = func(n int) p2Verdict {
					if n <= 3 {
						return p2Timeout // the first pass: nothing arrives
					}
					return p2OK
				}
				f := p2Feed(t, d, mode, false, newMemJournal())
				p2Queue(f, 1, 1)
				p2Pass(f)
				if f.Health().Uncertain != 1 {
					t.Fatalf("the fixture must leave one unanswered card: %+v", f.Health())
				}
				foreign := d.seed(c.author, c.hook, c.human, p2Card(1).Title)
				p2Pass(f)
				p2Want(t, d, "card-01@"+c.author, "card-01@"+p2Self)
				if r := hwRecord(hwServer{ID: 1}); r.Reconciled != 0 {
					t.Fatalf("a message we did not write was taken as proof: reconciled = %d", r.Reconciled)
				}
				// Everything the feed can later clean up: the window expires, the cycle turns, the feed stops.
				if mode == FeedModeImmediate {
					f.expireImmediate(time.Now().Add(2 * time.Hour))
				} else {
					f.flush()
				}
				d.mu.Lock()
				defer d.mu.Unlock()
				if foreign.deleted {
					t.Fatalf("the feed deleted a message it did not write (through %s); deletes: %v", foreign.deletedThrough, d.deleteCalls)
				}
				for _, call := range d.deleteCalls {
					if call == "bot:"+foreign.id {
						t.Fatalf("the feed asked to delete a message it did not write: %v", d.deleteCalls)
					}
				}
			})
		}
	}
}

// 2A. Our own card is still found (the positive control for the test above), through the bot and
// through the installation's verified webhook.
func TestP2OurOwnUnansweredCardIsFoundOnce(t *testing.T) {
	for _, mode := range []string{FeedModeImmediate, FeedModeRotating} {
		for _, identity := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/identity=%v", mode, identity), func(t *testing.T) {
				p2Setup(t)
				d := newP2Discord()
				lost := func(n int) p2Verdict {
					if n == 1 {
						return p2LostReply // Discord has the card; we never hear of it
					}
					return p2Timeout
				}
				d.botScript, d.hookScript = lost, lost
				f := p2Feed(t, d, mode, identity, newMemJournal())
				p2Queue(f, 1, 1)
				p2Pass(f)
				d.set(func() { d.botScript, d.hookScript = nil, nil; d.byNonce = map[string]*p2Msg{} })
				hookBefore, botBefore, _ := d.counts()
				p2Pass(f)
				hook, bot, reads := d.counts()
				if hook != hookBefore || bot != botBefore || reads == 0 {
					t.Fatalf("the card was in the channel: no request may follow the look (webhook %d->%d, bot %d->%d, reads %d)", hookBefore, hook, botBefore, bot, reads)
				}
				if got := d.shown(); len(got) != 1 {
					t.Fatalf("the channel shows %v, want the card once", got)
				}
				h := f.Health()
				if h.Pending != 0 || h.Shown != 1 {
					t.Fatalf("pending %d shown %d, want 0 and 1", h.Pending, h.Shown)
				}
				if r := hwRecord(hwServer{ID: 1}); r.Reconciled != 1 {
					t.Fatalf("reconciled = %d, want 1", r.Reconciled)
				}
			})
		}
	}
}

// 2A. A webhook with the feed's name that the bot did not create is never used, and its messages
// are never ours: the feed creates its own.
func TestP2AForeignWebhookOfTheSameNameIsNotAdopted(t *testing.T) {
	p2Setup(t)
	d := newP2Discord()
	d.hooks = []*discordgo.Webhook{{ID: "hook-foreign", Token: "stolen", Name: feedWebhookName, ChannelID: p2Channel, User: &discordgo.User{ID: "user-1"}}}
	f := p2Feed(t, d, FeedModeImmediate, true, nil)
	p2Queue(f, 1, 1)
	p2Pass(f)
	p2Want(t, d, "card-01@hook-own-1")
	if d.hookCreates != 1 {
		t.Fatalf("webhooks created = %d, want our own one", d.hookCreates)
	}
	// And while the bot does not know its own id, nothing can be verified: it sends as itself.
	d2 := newP2Discord()
	d2.noSelf = true
	d2.hooks = []*discordgo.Webhook{{ID: "hook-any", Token: "t", Name: feedWebhookName, ChannelID: p2Channel, User: &discordgo.User{ID: p2Self}}}
	f2 := p2Feed(t, d2, FeedModeImmediate, true, nil)
	p2Queue(f2, 1, 1)
	p2Pass(f2)
	p2Want(t, d2, "card-01@"+p2Self)
	if d2.hookCreates != 0 || d2.hookSends != 0 {
		t.Fatalf("a webhook was used without the bot knowing who it is: creates %d sends %d", d2.hookCreates, d2.hookSends)
	}
}

// 2A. Cards sent together are settled together only by a message that is exactly that attempt.
func TestP2OnlyTheExactGroupThatWasSentIsProof(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	item := func(n int) feedItem {
		return feedItem{embed: p2Card(n), nonce: "n" + strconv.Itoa(n), enqueuedAt: old}
	}
	sent := func(items []feedItem, from, n int) { markUnknown(items[from:], n, old, false) }
	msg := func(id string, author string, cards ...int) *discordgo.Message {
		m := &discordgo.Message{ID: id, Timestamp: now, Author: &discordgo.User{ID: author, Bot: true}}
		for _, c := range cards {
			m.Embeds = append(m.Embeds, p2Card(c))
		}
		return m
	}
	own := func(m *discordgo.Message) bool { return m.Author != nil && m.Author.ID == p2Self }
	ph05Trust(t, -time.Second)

	t.Run("the group as it was sent", func(t *testing.T) {
		items := []feedItem{item(1), item(2), item(3), item(4)}
		sent(items, 0, 3)
		got := findProven(items, []*discordgo.Message{msg("a", p2Self, 1, 2, 3)}, nil, own, now)
		if len(got) != 1 || got[0].at != 0 || got[0].cards != 3 {
			t.Fatalf("got %+v, want the three cards settled by the one message", got)
		}
	})
	t.Run("a shorter message is not that attempt", func(t *testing.T) {
		items := []feedItem{item(1), item(2), item(3)}
		sent(items, 0, 3)
		if got := findProven(items, []*discordgo.Message{msg("a", p2Self, 1, 2)}, nil, own, now); len(got) != 0 {
			t.Fatalf("a partial message settled cards: %+v", got)
		}
	})
	t.Run("a reordered message is not that attempt", func(t *testing.T) {
		items := []feedItem{item(1), item(2), item(3)}
		sent(items, 0, 3)
		if got := findProven(items, []*discordgo.Message{msg("a", p2Self, 2, 1, 3)}, nil, own, now); len(got) != 0 {
			t.Fatalf("a reordered message settled cards: %+v", got)
		}
	})
	t.Run("a card that was never sent is not settled by its neighbour's message", func(t *testing.T) {
		// Cards 1 and 2: only card 1 was sent and not answered. A message [1 2] exists (someone
		// re-posted both through our bot's identity is not possible; this is the old rule's hole:
		// the first card's uncertainty used to carry the whole message).
		items := []feedItem{item(1), item(2)}
		sent(items, 0, 1)
		if got := findProven(items, []*discordgo.Message{msg("a", p2Self, 1, 2)}, nil, own, now); len(got) != 0 {
			t.Fatalf("a card that is not uncertain was settled: %+v", got)
		}
	})
	t.Run("two attempts, mixed: each message settles its own", func(t *testing.T) {
		items := []feedItem{item(1), item(2), item(3)}
		sent(items, 0, 2)
		sent(items, 2, 1)
		got := findProven(items, []*discordgo.Message{msg("b", p2Self, 3), msg("a", p2Self, 1, 2)}, nil, own, now)
		if len(got) != 2 || got[0].cards != 2 || got[1].at != 2 {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("two identical cards of one attempt need two embeds; one message is used once", func(t *testing.T) {
		twin := func(nonce string) feedItem { return feedItem{embed: p2Card(7), nonce: nonce, enqueuedAt: old} }
		items := []feedItem{twin("x"), twin("y")}
		sent(items, 0, 2)
		if got := findProven(items, []*discordgo.Message{msg("a", p2Self, 7)}, nil, own, now); len(got) != 0 {
			t.Fatalf("one embed settled two cards: %+v", got)
		}
		if got := findProven(items, []*discordgo.Message{msg("a", p2Self, 7, 7)}, nil, own, now); len(got) != 1 || got[0].cards != 2 {
			t.Fatalf("got %+v, want both settled by the message that holds both", got)
		}
		solo := []feedItem{twin("x"), twin("y")}
		sent(solo, 0, 1)
		sent(solo, 1, 1)
		if got := findProven(solo, []*discordgo.Message{msg("a", p2Self, 7)}, nil, own, now); len(got) != 1 {
			t.Fatalf("got %+v, want exactly one of the twins settled by the one message", got)
		}
	})
	t.Run("an old message, a known message and another sender's message prove nothing", func(t *testing.T) {
		items := []feedItem{item(1)}
		items[0].enqueuedAt = now
		sent(items, 0, 1)
		stale := msg("old", p2Self, 1)
		stale.Timestamp = now.Add(-time.Hour)
		msgs := []*discordgo.Message{msg("other", "bot-other", 1), msg("known", p2Self, 1), stale}
		if got := findProven(items, msgs, map[string]bool{"known": true}, own, now); len(got) != 0 {
			t.Fatalf("got %+v, want nothing", got)
		}
	})
	t.Run("restored after a restart: no attempt is known, the text in order decides", func(t *testing.T) {
		items := []feedItem{item(1), item(2)}
		for i := range items {
			items[i].replayed = true
		}
		if got := findProven(items, []*discordgo.Message{msg("a", p2Self, 1, 2)}, nil, own, now); len(got) != 1 || got[0].cards != 2 {
			t.Fatalf("got %+v", got)
		}
	})
}

// 2B. A webhook send Discord accepted whose reply never arrives. Until phase 2 the identity
// sender took the missing reply for a failure and sent the card again as the bot at once: two
// cards. Now nothing follows the webhook request; the card is looked for and found.
func TestP2AcceptedWebhookSendWithLostReplyIsNotSentAgain(t *testing.T) {
	for _, mode := range []string{FeedModeImmediate, FeedModeRotating} {
		for _, v := range []p2Verdict{p2LostReply, p2Server} {
			t.Run(fmt.Sprintf("%s/verdict=%d", mode, v), func(t *testing.T) {
				p2Setup(t)
				d := newP2Discord()
				d.hookScript = func(n int) p2Verdict {
					if n == 1 {
						return v
					}
					return p2OK
				}
				f := p2Feed(t, d, mode, true, newMemJournal())
				p2Queue(f, 1, 2)
				p2Pass(f)
				if hook, bot, _ := d.counts(); hook != 1 || bot != 0 {
					t.Fatalf("after the unanswered webhook request: %d webhook and %d bot requests, want 1 and 0 - no retry, no fallback", hook, bot)
				}
				p2Pass(f)
				got := d.shown()
				want := []string{"card-01@hook-own-1", "card-02@hook-own-1"}
				if mode == FeedModeImmediate {
					want = []string{"card-01@hook-own-1", "card-02@hook-own-1"}
				}
				if fmt.Sprint(got) != fmt.Sprint(want) {
					t.Fatalf("the channel shows %v, want each card once: %v", got, want)
				}
				if _, bot, _ := d.counts(); bot != 0 {
					t.Fatalf("%d bot requests, want none", bot)
				}
				if h := f.Health(); h.Pending != 0 {
					t.Fatalf("pending = %d", h.Pending)
				}
			})
		}
	}
}

// 2B. A definite answer still falls back at once: the webhook is gone (404) or rate limited
// (429), nothing was created, and the bot posts the card once.
func TestP2RefusedWebhookFallsBackToTheBotOnce(t *testing.T) {
	for _, v := range []p2Verdict{p2Gone, p2Limited} {
		t.Run(fmt.Sprintf("verdict=%d", v), func(t *testing.T) {
			p2Setup(t)
			d := newP2Discord()
			d.hookScript = func(int) p2Verdict { return v }
			f := p2Feed(t, d, FeedModeImmediate, true, nil)
			p2Queue(f, 1, 1)
			p2Pass(f)
			p2Want(t, d, "card-01@"+p2Self)
			if hook, bot, _ := d.counts(); hook != 1 || bot != 1 {
				t.Fatalf("%d webhook and %d bot requests, want 1 and 1", hook, bot)
			}
		})
	}
}

// 2B. A webhook request that never reached Discord: the look reads the whole channel, the card
// is not there, and it is sent - once.
func TestP2UnansweredWebhookSendThatNeverArrivedIsSentAfterTheLook(t *testing.T) {
	p2Setup(t)
	d := newP2Discord()
	d.hookScript = func(n int) p2Verdict {
		if n == 1 {
			return p2Timeout
		}
		return p2OK
	}
	f := p2Feed(t, d, FeedModeImmediate, true, nil)
	p2Queue(f, 1, 1)
	p2Pass(f)
	if got := d.shown(); len(got) != 0 {
		t.Fatalf("fixture: nothing may have arrived, shows %v", got)
	}
	p2Pass(f)
	p2Want(t, d, "card-01@hook-own-1")
	if _, _, reads := d.counts(); reads != 1 {
		t.Fatalf("reads = %d, want one look before the second send", reads)
	}
}

// 2B. The channel cannot be read (no Read Message History), or the bot does not know its own id:
// whether the unanswered card arrived cannot be established. It is not sent again. It keeps its
// place for feedUncertainHold, then steps aside so the cards behind it are shown; it stays
// visible in the feed's health with its reason, and when the channel can be read it is settled.
func TestP2UnansweredSendInAnUnreadableChannelIsHeldNotResent(t *testing.T) {
	type fixture struct {
		name     string
		identity bool
		arrived  bool
		block    func(d *p2Discord)
		unblock  func(d *p2Discord)
		reason   string
	}
	denied := func(d *p2Discord) { d.historyErr = restErr(403, discordCodeMissingAccess, "") }
	readable := func(d *p2Discord) { d.historyErr = nil }
	var cases []fixture
	for _, identity := range []bool{false, true} {
		for _, arrived := range []bool{true, false} {
			cases = append(cases,
				fixture{fmt.Sprintf("history denied/identity=%v/arrived=%v", identity, arrived), identity, arrived, denied, readable, lookDenied},
				fixture{fmt.Sprintf("history fails/identity=%v/arrived=%v", identity, arrived), identity, arrived,
					func(d *p2Discord) { d.historyErr = errB09NoReply }, readable, lookFailed},
				fixture{fmt.Sprintf("own id unknown/identity=%v/arrived=%v", identity, arrived), identity, arrived,
					func(d *p2Discord) { d.noSelf = true }, func(d *p2Discord) { d.noSelf = false }, lookOwnerUnknown})
		}
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p2Setup(t)
			p2Hold(t, time.Hour, 0)
			d := newP2Discord()
			first := p2Timeout
			if c.arrived {
				first = p2LostReply
			}
			script := func(n int) p2Verdict {
				if n == 1 {
					return first
				}
				return p2Timeout
			}
			d.botScript, d.hookScript = script, script
			j := newMemJournal()
			f := p2Feed(t, d, FeedModeImmediate, c.identity, j)
			p2Queue(f, 1, 1)
			p2Pass(f) // the webhook is found and verified here, while the bot knows who it is
			d.set(func() { d.botScript, d.hookScript = nil, nil; d.byNonce = map[string]*p2Msg{}; c.block(d) })
			p2Queue(f, 2, 2)
			hookBefore, botBefore, _ := d.counts()
			for i := 0; i < 3; i++ {
				p2Pass(f)
			}
			hook, bot, _ := d.counts()
			if hook != hookBefore || bot != botBefore {
				t.Fatalf("a request was made while the outcome was unknown (webhook %d->%d, bot %d->%d)", hookBefore, hook, botBefore, bot)
			}
			h := f.Health()
			if h.Pending != 2 || h.Held != 1 || h.HeldReason != c.reason {
				t.Fatalf("health %+v: want both cards waiting, one held for %s", h, c.reason)
			}

			// Held long enough: it steps aside, and the card behind it is shown.
			feedUncertainHold = 0
			p2Pass(f)
			h = f.Health()
			if h.Pending != 0 || h.Unresolved != 1 || h.HeldReason != c.reason || h.OldestUnresolvedAt.IsZero() {
				t.Fatalf("health %+v: want the held card aside (unresolved 1) and nothing waiting", h)
			}
			count := func(title string) int {
				n := 0
				for _, s := range d.shown() {
					if len(s) >= len(title) && s[:len(title)] == title {
						n++
					}
				}
				return n
			}
			if count("card-02") != 1 {
				t.Fatalf("the card behind the held one must be shown once: %v", d.shown())
			}
			wantFirst := 0
			if c.arrived {
				wantFirst = 1
			}
			if count("card-01") != wantFirst {
				t.Fatalf("card 1 is in the channel %d times, want %d (it was never sent a second time): %v", count("card-01"), wantFirst, d.shown())
			}

			// Access returns: found and recorded, or read and absent and then sent. Once either way.
			d.set(func() { c.unblock(d) })
			p2Pass(f)
			p2Pass(f)
			if count("card-01") != 1 || count("card-02") != 1 {
				t.Fatalf("after access returned the channel shows %v, want each card once", d.shown())
			}
			h = f.Health()
			if h.Pending != 0 || h.Unresolved != 0 || h.Held != 0 {
				t.Fatalf("health %+v: want nothing waiting, held or aside", h)
			}
			rows, _ := j.Open(context.Background(), "KILLFEED:1")
			for _, r := range rows {
				if r.MessageID == "" {
					t.Fatalf("a shown card is still waiting in the journal: %+v", r)
				}
			}
			r := hwRecord(hwServer{ID: 1})
			if c.arrived && r.Reconciled != 1 {
				t.Fatalf("reconciled = %d, want 1", r.Reconciled)
			}
		})
	}
}

// 2B. The bound. A held card whose channel never becomes readable is closed after
// feedReplayWindow as OUTCOME_UNKNOWN: recorded, counted, never sent again - also after a restart.
func TestP2HeldCardIsClosedAsOutcomeUnknownAtTheBound(t *testing.T) {
	p2Setup(t)
	p2Hold(t, 0, 0)
	d := newP2Discord()
	d.botScript = func(n int) p2Verdict {
		if n == 1 {
			return p2LostReply
		}
		return p2Timeout
	}
	d.historyErr = restErr(403, discordCodeMissingAccess, "")
	j := newMemJournal()
	f := p2Feed(t, d, FeedModeImmediate, false, j)
	p2Queue(f, 1, 1)
	p2Pass(f)
	d.set(func() { d.botScript = nil; d.byNonce = map[string]*p2Msg{} })
	p2Pass(f)
	if h := f.Health(); h.Unresolved != 1 {
		t.Fatalf("health %+v, want the card aside", h)
	}
	before := hwRecord(hwServer{ID: 1})
	oldWindow := feedReplayWindow
	feedReplayWindow = -time.Second
	t.Cleanup(func() { feedReplayWindow = oldWindow })
	p2Pass(f)
	if h := f.Health(); h.Unresolved != 0 || h.Pending != 0 {
		t.Fatalf("health %+v, want the card closed", h)
	}
	j.mu.Lock()
	var reasons []string
	for _, r := range j.rows["KILLFEED:1"] {
		if r.dropped {
			reasons = append(reasons, r.reason)
		}
	}
	j.mu.Unlock()
	if fmt.Sprint(reasons) != fmt.Sprint([]string{dropOutcomeUnknown}) {
		t.Fatalf("journal reasons %v, want the card closed as %s", reasons, dropOutcomeUnknown)
	}
	after := hwRecord(hwServer{ID: 1})
	if after.Dropped != before.Dropped+1 {
		t.Fatalf("dropped %d -> %d, want the closed card counted", before.Dropped, after.Dropped)
	}
	p2Want(t, d, "card-01@"+p2Self)
	if _, bot, _ := d.counts(); bot != 3 {
		t.Fatalf("%d bot requests, want the 3 of the first pass and none after", bot)
	}
}

// 2B. More messages since the card than a look reads (feedHistoryPages pages): the look has not
// reached the card's own time, so "not found" is not "not there". The card is held. A look that
// does reach back settles it.
func TestP2ALookThatDoesNotReachTheCardEstablishesNothing(t *testing.T) {
	for _, between := range []int{feedHistoryLimit*feedHistoryPages + 1, feedHistoryLimit + 50} {
		t.Run(strconv.Itoa(between)+" messages since", func(t *testing.T) {
			p2Setup(t)
			p2Hold(t, time.Hour, 0)
			d := newP2Discord()
			d.botScript = func(n int) p2Verdict {
				if n == 1 {
					return p2LostReply
				}
				return p2Timeout
			}
			f := p2Feed(t, d, FeedModeImmediate, false, nil)
			p2Queue(f, 1, 1)
			p2Pass(f)
			for i := 0; i < between; i++ {
				d.seed("user-1", "", true, "chatter")
			}
			d.set(func() { d.botScript = nil; d.byNonce = map[string]*p2Msg{} })
			p2Pass(f)
			_, bot, reads := d.counts()
			if bot != 3 {
				t.Fatalf("%d bot requests, want the 3 of the first pass: the card must not be sent again", bot)
			}
			h := f.Health()
			if between > feedHistoryLimit*feedHistoryPages {
				if reads != feedHistoryPages || h.Held != 1 || h.HeldReason != lookIncomplete {
					t.Fatalf("reads %d health %+v: want %d pages read and the card held as %s", reads, h, feedHistoryPages, lookIncomplete)
				}
				return
			}
			if reads != 2 || h.Pending != 0 || h.Shown != 1 {
				t.Fatalf("reads %d health %+v: want the second page to reach the card and settle it", reads, h)
			}
		})
	}
}

// 3. A stopping feed: once its deadline has passed no new request starts - the bot send that
// would follow a refused webhook included.
func TestP2NoFallbackSendAfterTheStopDeadline(t *testing.T) {
	p2Setup(t)
	d := newP2Discord()
	ctx, cancel := context.WithCancel(context.Background())
	d.hookScript = func(int) p2Verdict {
		cancel() // the deadline passes while the webhook request is under way
		return p2Gone
	}
	store := &fakeIdentityStore{identity: repository.FeedIdentitySettings{Enabled: true, Name: "Server One"}, ok: true}
	sender := NewFeedIdentity(store).Sender(d, 1).(nonceOptionSender)
	msg, err := sender.ChannelMessageSendNonceOptions(p2Channel, &discordgo.MessageSend{Embeds: []*discordgo.MessageEmbed{p2Card(1)}}, "n-1", discordgo.WithContext(ctx))
	if msg != nil || err == nil {
		t.Fatalf("msg=%v err=%v, want no message and the cancellation", msg, err)
	}
	if hook, bot, _ := d.counts(); hook != 1 || bot != 0 {
		t.Fatalf("%d webhook and %d bot requests, want 1 and 0", hook, bot)
	}
	if got := d.shown(); len(got) != 0 {
		t.Fatalf("a card was posted after the deadline: %v", got)
	}
}

// A route that moves while a pass is under way. The pass resolved its channel when it began; a
// card accepted after the move was sent to the old channel by that same pass, where it stayed
// beside the old window until the next event (TestImmediateFailureRecovery's route change case
// failed about 1 run in 40 on this). The pass now ends at the move and the next one, which
// clears the old channel, sends the card to the new one.
func TestP2RouteMovedDuringAPassSendsTheNextCardToTheNewChannel(t *testing.T) {
	p2Setup(t)
	d := newP2Discord()
	var mu sync.Mutex
	route := "chan-old"
	f := p2Feed(t, d, FeedModeImmediate, false, nil)
	f.SetRouteChannelResolver(func() string {
		mu.Lock()
		defer mu.Unlock()
		return route
	})
	d.botScript = func(n int) p2Verdict {
		if n == 1 {
			// While card 1 is being sent: the route moves and the next event arrives.
			mu.Lock()
			route = "chan-new"
			mu.Unlock()
			f.EnqueueDetected(p2Card(2), time.Now())
		}
		return p2OK
	}
	p2Queue(f, 1, 1)
	p2Pass(f)
	if got := d.shownIn("chan-old"); fmt.Sprint(got) != fmt.Sprint([]string{"card-01"}) {
		t.Fatalf("the old channel shows %v after the pass in which the route moved, want only the card sent before the move", got)
	}
	select {
	case <-f.wake:
	default:
		t.Fatalf("the pass ended at the move without asking for the next one: card 2 would wait for another event")
	}
	p2Pass(f)
	if old, moved := d.shownIn("chan-old"), d.shownIn("chan-new"); len(old) != 0 || fmt.Sprint(moved) != fmt.Sprint([]string{"card-02"}) {
		t.Fatalf("old channel %v, new channel %v: want the old window cleared and card 2 in the new channel", old, moved)
	}
}

// After a restart, with the bot's own id not yet known: a restored card cannot be looked for
// (no message can be told to be ours). It waits - it is not sent on a guess, as an unreadable
// channel would still allow - and is settled as soon as the bot knows who it is.
func TestP2RestoredCardWaitsWhileTheBotDoesNotKnowItsOwnID(t *testing.T) {
	p2Setup(t)
	p2Hold(t, time.Hour, 0)
	d := newP2Discord()
	d.botScript = func(n int) p2Verdict {
		if n == 1 {
			return p2LostReply // in the channel; the process dies without hearing of it
		}
		return p2Timeout
	}
	j := newMemJournal()
	first := p2Feed(t, d, FeedModeImmediate, false, j)
	p2Queue(first, 1, 1)
	p2Pass(first)
	p2Want(t, d, "card-01@"+p2Self)

	d.set(func() { d.botScript = nil; d.byNonce = map[string]*p2Msg{}; d.noSelf = true })
	_, sentBefore, _ := d.counts()
	second := p2Feed(t, d, FeedModeImmediate, false, j)
	second.restore()
	if h := second.Health(); h.Pending != 1 {
		t.Fatalf("fixture: the card must be restored from the journal: %+v", h)
	}
	for i := 0; i < 3; i++ {
		p2Pass(second)
	}
	if _, sent, _ := d.counts(); sent != sentBefore {
		t.Fatalf("%d requests while the bot did not know its own id, want none", sent-sentBefore)
	}
	if h := second.Health(); h.Pending != 1 || h.Held != 1 || h.HeldReason != lookOwnerUnknown {
		t.Fatalf("health %+v: want the card waiting, held as %s", h, lookOwnerUnknown)
	}
	d.set(func() { d.noSelf = false })
	p2Pass(second)
	p2Want(t, d, "card-01@"+p2Self)
	if _, sent, _ := d.counts(); sent != sentBefore {
		t.Fatalf("the card was in the channel: %d requests followed, want none", sent-sentBefore)
	}
	if h := second.Health(); h.Pending != 0 || h.Shown != 1 {
		t.Fatalf("health %+v: want the card settled as shown", h)
	}
}
