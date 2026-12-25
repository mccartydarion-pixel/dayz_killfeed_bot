package discord

// Production hardening PH05: a send that was never answered. Confirmed, refused and unknown are
// three outcomes; an unknown one is resolved by the card's nonce while Discord remembers it and,
// after that, by looking for the card in the channel before it is sent again
// (feed_reconcile.go). The tests run the real feed on the B09 rig, whose fake Discord creates the
// message and loses the reply, forgets nonces on request and serves the channel's messages.

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

func embedTitled(title string) *discordgo.MessageEmbed { return &discordgo.MessageEmbed{Title: title} }

// hwMessages is bot messages of one card each, in the order given (as Discord returns: newest first).
func hwMessages(at time.Time, titles ...string) []*discordgo.Message {
	out := make([]*discordgo.Message, len(titles))
	for i, title := range titles {
		out[i] = &discordgo.Message{ID: "m-" + strconv.Itoa(i), Timestamp: at, Author: &discordgo.User{ID: "bot", Bot: true},
			Embeds: []*discordgo.MessageEmbed{embedTitled(title)}}
	}
	return out
}

// ph05Trust sets how long a nonce is trusted. Negative: every uncertain card is looked for.
func ph05Trust(t *testing.T, d time.Duration) {
	t.Helper()
	old := feedNonceTrust
	feedNonceTrust = d
	t.Cleanup(func() { feedNonceTrust = old })
}

// ph05Pass makes the feed deliver what it holds now: a rotating feed's cycle, or an immediate
// feed's retry (which otherwise waits an hour in these tests), and waits for the pass to end.
func ph05Pass(t *testing.T, p *b09Proc, mode string, done func() bool) {
	t.Helper()
	if mode == FeedModeRotating {
		p.feed.flush()
		if !done() {
			t.Fatal("the cycle did not do what was expected")
		}
		return
	}
	p.feed.poke()
	b09Await(t, "the feed's pass", done)
}

func ph05Reads(w *b09World) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.reads
}

// lostThenDown: the first create arrives and its reply is lost; every later attempt of the same
// pass gets no answer and creates nothing.
func ph05LostThenDown(n int, _ string, _ []string) b09Verdict {
	if n == 1 {
		return b09Verdict{kind: b09LostReply}
	}
	return b09Verdict{kind: b09Timeout}
}

// The case the nonce cannot cover. Discord accepted the card, the reply was lost, and by the
// time the feed sends again Discord has forgotten the nonce. The feed finds the card in the
// channel, records it as posted and does not send it: one message, not two.
func TestPH05LostReplyIsProvenBeforeTheCardIsSentAgain(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		ph05Trust(t, -time.Second)
		w := newB09World()
		w.script = ph05LostThenDown
		p := w.start(t, mode, 50)
		p.acceptAll(1, 1)
		if mode == FeedModeRotating {
			p.feed.flush()
		}
		b09Await(t, "the unanswered pass", func() bool { return w.sendCount() == 3 && p.feed.Health().Uncertain == 1 })
		if h := p.feed.Health(); h.Pending != 1 {
			t.Fatalf("an unanswered card stays waiting and visible as uncertain: %+v", h)
		}
		if r := hwRecord(hwServer{ID: b09Server}); r.UnknownOutcomes == 0 {
			t.Fatal("the unknown outcome must be counted")
		}
		w.mu.Lock()
		w.script = nil
		w.mu.Unlock()
		w.forgetNonces() // minutes later: a second create would make a second message

		ph05Pass(t, p, mode, func() bool { return p.feed.Health().Pending == 0 })
		if got := w.sendCount(); got != 3 {
			t.Fatalf("%d create requests, want the 3 of the first pass: the card was in the channel and must not be sent again", got)
		}
		if got := w.visible(p.channel); fmt.Sprint(got) != fmt.Sprint(b09IDs(1, 1)) {
			t.Fatalf("visible = %v, want the card once", got)
		}
		r := hwRecord(hwServer{ID: b09Server})
		if r.Reconciled != 1 || ph05Reads(w) != 1 {
			t.Fatalf("reconciled %d with %d channel reads, want 1 and 1", r.Reconciled, ph05Reads(w))
		}
		if rows := ph04Rows(w, p.key); rows[b09ID(1)] != "shown" {
			t.Fatalf("the journal must hold the card as shown under the message found: %v", rows)
		}
		if h := p.feed.Health(); h.Uncertain != 0 || h.Shown != 1 {
			t.Fatalf("health after the proof: %+v", h)
		}
		// The card is the feed's own again: the next cycle / window removes it like any other.
		p.stop()
		o := w.reconcile(p.channel, p.key, b09Ledger())
		b09WantClean(t, o)
		if len(o.Posted) != 1 || len(o.Ambiguous) != 0 {
			t.Fatalf("want the card posted and known: %s", o)
		}
	})
}

// The process is killed after Discord accepted the card and before the reply was recorded. The
// next process holds the card as waiting, Discord has forgotten the nonce - and the card is
// found, not posted twice. The event itself is never touched again.
func TestPH05KilledAfterAcceptanceBeforeConfirmationPostsOnce(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		ph05Trust(t, -time.Second)
		w := newB09World()
		w.script = ph05LostThenDown
		var p *b09Proc
		if mode == FeedModeImmediate {
			// One fixed order: the first card is sent alone (accepted, its answer lost, then two
			// unanswered attempts); the other two are accepted while it is being sent and go out
			// together in the next pass, which first finds the first card in the channel. No
			// request is in flight when the process is killed: a request landing after the next
			// process has looked is a different case, and one a forgotten nonce would duplicate.
			release := w.holdSend(1)
			p = w.start(t, mode, 50)
			p.acceptAll(1, 1)
			b09Recv(t, "the first send to begin", w.held)
			p.acceptAll(2, 3)
			release()
			b09Await(t, "the unanswered passes", func() bool { return w.sendCount() == 6 && p.feed.Health().Uncertain == 2 })
		} else {
			p = w.start(t, mode, 50)
			p.acceptAll(1, 3)
			p.feed.flush()
			b09Await(t, "the unanswered pass", func() bool { return w.sendCount() == 3 && p.feed.Health().Uncertain >= 1 })
		}
		p.kill()
		w.mu.Lock()
		w.script = nil
		w.mu.Unlock()
		w.forgetNonces()

		p2 := w.start(t, mode, 50)
		if mode == FeedModeImmediate {
			b09Await(t, "the restored cards", func() bool { return p2.feed.Health().Pending == 0 && len(w.visible(p.channel)) == 3 })
		}
		p2.stop() // a rotating feed posts its restored cards in the final flush
		o := w.reconcile(p.channel, p.key, b09Ledger())
		t.Logf("PH05|%s|%s", t.Name(), o)
		b09WantClean(t, o)
		if len(o.Posted) != 3 || o.DuplicatePosts != 0 {
			t.Fatalf("want three cards, each once: %s", o)
		}
		// What had arrived was found, not sent again (one card at least: the first message). A
		// card the killed process had found, but whose record it could no longer write, is found
		// again by the next process: the counter can count a card once per process, never more.
		if r := hwRecord(hwServer{ID: b09Server}); r.Reconciled < 1 || r.Reconciled > 2*3 {
			t.Fatalf("reconciled = %d, want the card(s) that had arrived", r.Reconciled)
		}
	})
}

// Nothing arrived. The channel is read, the card is not there, and it is sent - once. The feed
// looks once after each unanswered pass (that pass too may have arrived), never once per attempt
// and never for a card whose last look was clean and that was not sent since.
func TestPH05UnansweredSendThatNeverArrivedIsSentAfterOneLook(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		ph05Trust(t, -time.Second)
		w := newB09World()
		// Discord is down for the first three passes (three attempts each), then back.
		w.script = func(n int, _ string, _ []string) b09Verdict {
			if n <= 9 {
				return b09Verdict{kind: b09Timeout}
			}
			return b09Verdict{}
		}
		var p *b09Proc
		if mode == FeedModeImmediate {
			// One fixed order: the first card is sent alone; the second is accepted while that
			// request is out and joins the next pass, which the feed starts by itself, looking
			// first (nothing there) and failing again.
			release := w.holdSend(1)
			p = w.start(t, mode, 50)
			p.acceptAll(1, 1)
			b09Recv(t, "the first send to begin", w.held)
			p.acceptAll(2, 2)
			release()
			b09Await(t, "the two unanswered passes", func() bool { return w.sendCount() == 6 && p.feed.Health().Uncertain == 2 })
		} else {
			p = w.start(t, mode, 50)
			p.acceptAll(1, 2)
			p.feed.flush()
			b09Await(t, "the unanswered pass", func() bool { return w.sendCount() == 3 && p.feed.Health().Uncertain >= 1 })
			// Still down: the next pass looks (nothing there) and fails again.
			ph05Pass(t, p, mode, func() bool { return w.sendCount() == 6 })
		}
		ph05Pass(t, p, mode, func() bool { return w.sendCount() == 9 })
		if got := ph05Reads(w); got != 2 {
			t.Fatalf("%d channel reads before two more failed passes of three attempts each, want 2: one look per pass", got)
		}
		ph05Pass(t, p, mode, func() bool { return p.feed.Health().Pending == 0 })
		if got, sends := ph05Reads(w), w.sendCount(); got != 3 || sends != 9+2 && sends != 9+1 {
			t.Fatalf("%d reads and %d requests", got, sends)
		}
		if got := w.visible(p.channel); fmt.Sprint(got) != fmt.Sprint(b09IDs(1, 2)) {
			t.Fatalf("visible = %v", got)
		}
		if r := hwRecord(hwServer{ID: b09Server}); r.Reconciled != 0 || r.Delivered != 2 {
			t.Fatalf("reconciled %d posted %d, want 0 and 2", r.Reconciled, r.Delivered)
		}
		p.stop()
		b09WantClean(t, w.reconcile(p.channel, p.key, b09Ledger()))
	})
}

// While Discord still remembers the nonce the feed relies on it and reads nothing: no extra
// request on the ordinary retry path.
func TestPH05WithinTheNonceWindowNoChannelReadIsMade(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		w := newB09World() // feedNonceTrust at its real value
		w.script = ph05LostThenDown
		p := w.start(t, mode, 50)
		p.acceptAll(1, 1)
		if mode == FeedModeRotating {
			p.feed.flush()
		}
		b09Await(t, "the unanswered pass", func() bool { return w.sendCount() == 3 && p.feed.Health().Uncertain >= 1 })
		w.mu.Lock()
		w.script = nil
		w.mu.Unlock()
		ph05Pass(t, p, mode, func() bool { return p.feed.Health().Pending == 0 })
		if ph05Reads(w) != 0 {
			t.Fatalf("%d channel reads inside the nonce window, want none", ph05Reads(w))
		}
		if got := w.visible(p.channel); len(got) != 1 || w.sendCount() != 4 {
			t.Fatalf("visible %v after %d requests: the nonce must return the message that exists", got, w.sendCount())
		}
		p.stop()
		b09WantClean(t, w.reconcile(p.channel, p.key, b09Ledger()))
	})
}

// PINNED - the limit that remains, stated rather than hidden. The bot cannot read the channel's
// history, Discord accepted the card, the reply was lost and the nonce is forgotten: nothing can
// prove the card arrived. The feed sends it again and the card is in the channel twice. The card
// stays counted as an unknown outcome the whole time; the event is stored and rewarded once.
func TestPH05WithoutHistoryAccessAForgottenNonceCanStillDuplicate(t *testing.T) {
	b09Setup(t)
	ph05Trust(t, -time.Second)
	w := newB09World()
	w.script = ph05LostThenDown
	w.historyErr = restErr(403, discordCodeMissingAccess, "")
	p := w.start(t, FeedModeImmediate, 50)
	p.acceptAll(1, 1)
	b09Await(t, "the unanswered pass", func() bool { return w.sendCount() == 3 && p.feed.Health().Uncertain >= 1 })
	w.mu.Lock()
	w.script = nil
	w.mu.Unlock()
	w.forgetNonces()
	ph05Pass(t, p, FeedModeImmediate, func() bool { return p.feed.Health().Pending == 0 })
	p.stop()
	o := w.reconcile(p.channel, p.key, b09Ledger())
	t.Logf("PH05|%s|%s", t.Name(), o)
	if o.DuplicatePosts != 1 {
		t.Fatalf("the pinned limit changed: %s", o)
	}
	if o.DuplicateRewards != 0 || o.ExtraDeaths != 0 || len(o.Unexplained) != 0 {
		t.Fatalf("a duplicate card must never be a duplicate event: %s", o)
	}
	if r := hwRecord(hwServer{ID: b09Server}); r.UnknownOutcomes == 0 || r.Reconciled != 0 {
		t.Fatalf("unknown outcomes %d reconciled %d", r.UnknownOutcomes, r.Reconciled)
	}
}

// What does not count as proof: a message that only looks like the card. Someone else's message
// with the same text, a bot message older than the card, and a message the feed already holds
// leave the card unproven - it is sent.
func TestPH05OnlyTheFeedsOwnNewMessageProvesACard(t *testing.T) {
	for _, c := range []struct {
		name  string
		plant func(w *b09World, channel string)
	}{
		{"a person's message with the same text", func(w *b09World, ch string) {
			w.posts = append(w.posts, &b09Post{id: "human-1", channel: ch, titles: []string{b09ID(1)}, at: time.Now().Add(time.Minute), byHuman: true})
		}},
		{"a bot message older than the card", func(w *b09World, ch string) {
			w.posts = append(w.posts, &b09Post{id: "old-1", channel: ch, titles: []string{b09ID(1)}, at: time.Now().Add(-time.Hour)})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b09Setup(t)
			ph05Trust(t, -time.Second)
			w := newB09World()
			w.script = func(n int, _ string, _ []string) b09Verdict {
				if n <= 3 {
					return b09Verdict{kind: b09Timeout}
				}
				return b09Verdict{}
			}
			p := w.start(t, FeedModeImmediate, 50)
			p.acceptAll(1, 1)
			b09Await(t, "the unanswered pass", func() bool { return w.sendCount() == 3 && p.feed.Health().Uncertain >= 1 })
			w.mu.Lock()
			c.plant(w, p.channel)
			w.mu.Unlock()
			ph05Pass(t, p, FeedModeImmediate, func() bool { return p.feed.Health().Pending == 0 })
			if got := w.sendCount(); got != 4 {
				t.Fatalf("%d requests, want 4: the look-alike proves nothing and the card is sent", got)
			}
			if r := hwRecord(hwServer{ID: b09Server}); r.Reconciled != 0 || r.Delivered != 1 {
				t.Fatalf("reconciled %d posted %d", r.Reconciled, r.Delivered)
			}
		})
	}
}

// Cards that were sent together are found together: the message that holds the three cards
// settles the three, in their order, and the card behind them is sent on its own.
//
// The feed is stopped at its look at the channel (the rig's read gate), so what the test checks
// there is a state the feed is standing in, not one it passes through: until Phase 2 the test
// waited for "four requests and three uncertain cards" and timed out on main CI when a wake
// left over from queueing the cards let the feed look, settle the three and send the fifth
// before the test sampled it.
func TestPH05AGroupSentTogetherIsProvenTogether(t *testing.T) {
	b09Setup(t)
	ph05Trust(t, -time.Second)
	w := newB09World()
	w.cardsPerMessage = 3 // before the feed runs
	// Request 1 posts the first card. Request 2 is the next three together: they arrive and the
	// reply is lost; its two retries (requests 3 and 4) get no answer.
	w.script = func(n int, _ string, _ []string) b09Verdict {
		switch n {
		case 1:
			return b09Verdict{}
		case 2:
			return b09Verdict{kind: b09LostReply}
		}
		return b09Verdict{kind: b09Timeout} // 3 and 4; nothing more is answered until the test says so
	}
	look := make(chan struct{})
	var lookOnce sync.Once
	letLook := func() { lookOnce.Do(func() { close(look) }) } // a failed test: the rig's cleanup opens the gate
	w.mu.Lock()
	w.readGate, w.readHeld = look, make(chan struct{}, 4)
	w.mu.Unlock()
	release := w.holdSend(1)
	t.Cleanup(release)
	p := w.start(t, FeedModeImmediate, 50)
	p.acceptAll(1, 1)
	b09Recv(t, "the first send to begin", w.held)
	p.acceptAll(2, 5) // queued together while the first card is being sent
	release()
	b09Await(t, "the group's three attempts", func() bool { return w.sendCount() >= 4 })
	// The pass that sent the group has ended or is ending; the next one (a wake left over from
	// queueing, or this one) looks at the channel first, and waits there.
	p.feed.poke()
	b09Recv(t, "the feed's look at the channel", w.readHeld)
	h := p.feed.Health()
	w.mu.Lock()
	sends, posts := w.sends, len(w.posts)
	var group []string
	if posts == 2 {
		group = append(group, w.posts[1].titles...)
	}
	w.mu.Unlock()
	if sends != 4 || h.Pending != 4 || h.Uncertain != 3 || fmt.Sprint(group) != fmt.Sprint(b09IDs(2, 4)) {
		t.Fatalf("at the look: %d requests, %d waiting, %d uncertain, second message %v; want 4, 4, 3 and cards 2-4 together\n%s",
			sends, h.Pending, h.Uncertain, group, ph05FeedState(p))
	}
	// Discord answers again, and no longer remembers the nonces.
	w.mu.Lock()
	w.script = nil
	w.readGate = nil
	w.mu.Unlock()
	w.forgetNonces()
	letLook()
	b09Await(t, "the feed to settle the group and send the fifth card", func() bool { return p.feed.Health().Pending == 0 })
	p.stop()
	if got := w.sendCount(); got != 5 {
		t.Fatalf("%d requests, want exactly 5: the group was in the channel; only the fifth card is sent\n%s", got, ph05FeedState(p))
	}
	if got := w.visible(p.channel); fmt.Sprint(got) != fmt.Sprint(b09IDs(1, 5)) {
		t.Fatalf("visible = %v, want cards 1-5 once, in order", got)
	}
	if r := hwRecord(hwServer{ID: b09Server}); r.Reconciled != 3 {
		t.Fatalf("reconciled = %d, want exactly 3", r.Reconciled)
	}
	rows, _ := w.journal.Open(context.Background(), p.key)
	for _, r := range rows {
		if r.MessageID == "" {
			t.Fatalf("a card is still waiting in the journal after it was shown: %+v", r)
		}
	}
	o := w.reconcile(p.channel, p.key, b09Ledger())
	t.Logf("PH05|%s|%s", t.Name(), o)
	b09WantClean(t, o)
	if len(o.Posted) != 5 || len(o.Waiting) != 0 || len(o.Ambiguous) != 0 || o.DuplicatePosts != 0 {
		t.Fatalf("want 5 posted, none waiting or ambiguous: %s", o)
	}
}

// ph05FeedState is the feed's queue as a test failure should show it.
func ph05FeedState(p *b09Proc) string {
	p.feed.mu.Lock()
	defer p.feed.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "feed: %d waiting, %d shown messages", len(p.feed.pending), len(p.feed.window))
	for _, it := range p.feed.pending {
		fmt.Fprintf(&b, "\n  %s unknown=%v proved=%v replayed=%v journaled=%v", it.embed.Title, it.unknown, it.proved, it.replayed, it.journaled)
	}
	return b.String()
}

// findProven on its own: order, one message per card, and no reuse of a message.
func TestPH05FindProven(t *testing.T) {
	now := time.Now()
	card := func(title string, unknown bool) feedItem {
		return feedItem{embed: embedTitled(title), enqueuedAt: now.Add(-10 * time.Minute), unknown: unknown, unknownAt: now.Add(-9 * time.Minute)}
	}
	items := []feedItem{card("a", true), card("a", true), card("b", false), card("c", true)}
	msgs := hwMessages(now.Add(-8*time.Minute), "c", "a") // newest first: c, then one a
	got := findProven(items, msgs, nil, now)
	if len(got) != 2 || got[0].at != 0 || got[1].at != 3 {
		t.Fatalf("proven = %+v: one message proves one of two identical cards, and never a card that is not uncertain", got)
	}
	if again := findProven(items, msgs, map[string]bool{msgs[0].ID: true, msgs[1].ID: true}, now); len(again) != 0 {
		t.Fatalf("messages the feed already holds prove nothing: %+v", again)
	}
}

// ph05Dispositions lists every stored synthetic event with its state after the restart.
func ph05Dispositions(o b09Outcome) string {
	state := map[string]string{}
	for name, ids := range map[string][]string{
		"POSTED_ONCE": o.Posted, "WAITING_JOURNALLED": o.Waiting, "EXPIRED_STALE": o.Expired,
		"FAILED_RECORDED": o.FailedRow, "IN_CHANNEL_UNCONFIRMED": o.Ambiguous, "NO_CARD_NO_RECORD": o.Unexplained,
	} {
		for _, id := range ids {
			state[id] = name
		}
	}
	out := ""
	for n := 1; n <= o.Accepted+8; n++ {
		if s, ok := state[b09ID(n)]; ok {
			out += fmt.Sprintf(" %s=%s", b09ID(n), s)
		}
	}
	return out
}

// ph05KilledBeforeCard: four kills go through, and the process is killed after the fifth kill's
// commit and rewards, before that kill's card has any record.
func ph05KilledBeforeCard(t *testing.T, w *b09World, mode string) {
	release := w.holdSend(1)
	t.Cleanup(release)
	p := w.start(t, mode, 50)
	p.acceptAll(1, 4)
	p.beforeCard = func(id string) {
		if id == b09ID(5) {
			p.kill()
		}
	}
	_ = p.accept(b09ID(5))
	release()
}

// The exit test of PH04/PH05 in one table: five synthetic events, a process killed without any
// cleanup at each point after the event was answered, a restart (Discord has forgotten every
// nonce by then), and the state of every event afterwards - logged id by id. Every row must
// reconcile: each event stored once, rewarded once, one death, its card in the right channel
// once. The path that was still open after PH04 (PH04-residual-gap.md) is closed by the owed-card record
// (PH04b); the last row keeps it as it is with that record switched off.
func TestPH05EveryEventHasItsDispositionAfterAForcedStop(t *testing.T) {
	type crash func(t *testing.T, w *b09World, mode string)
	sendNow := func(p *b09Proc, mode string) {
		if mode == FeedModeRotating {
			go p.feed.flush()
		}
	}
	rows := []struct {
		name  string
		crash crash
		// blocked: the ids expected to have no card and no record (the open path).
		blocked []string
		// recoveryOff runs the row without the owed-card record (FEED_CARD_RECOVERY=off).
		recoveryOff bool
	}{
		{name: "after the intent committed, before any send", crash: func(t *testing.T, w *b09World, mode string) {
			release := w.holdSend(1) // an immediate feed is stopped at the door of its first send
			t.Cleanup(release)
			p := w.start(t, mode, 50)
			p.acceptAll(1, 5)
			p.kill()
			release()
		}},
		{name: "while sending", crash: func(t *testing.T, w *b09World, mode string) {
			release := w.holdSend(2)
			t.Cleanup(release)
			w.cardsPerMessage = 1
			p := w.start(t, mode, 50)
			p.acceptAll(1, 5)
			sendNow(p, mode)
			b09Recv(t, "the second send to begin", w.held)
			p.kill() // one card confirmed, one in the air, three waiting
			release()
		}},
		{name: "after Discord accepted, before the reply was recorded", crash: func(t *testing.T, w *b09World, mode string) {
			w.script = ph05LostThenDown
			w.cardsPerMessage = 1
			p := w.start(t, mode, 50)
			p.acceptAll(1, 5)
			sendNow(p, mode)
			b09Await(t, "the unanswered pass", func() bool { return w.sendCount() >= 3 && p.feed.Health().Uncertain >= 1 })
			p.kill()
		}},
		{name: "during restart recovery", crash: func(t *testing.T, w *b09World, mode string) {
			w.script = func(int, string, []string) b09Verdict { return b09Verdict{kind: b09Timeout} }
			p := w.start(t, mode, 50)
			p.acceptAll(1, 5)
			sendNow(p, mode)
			b09Await(t, "the failed pass", func() bool { return w.sendCount() >= 3 })
			p.kill()
			w.mu.Lock()
			w.script = nil
			next := w.sends + 2
			w.mu.Unlock()
			release := w.holdSend(next) // the recovering process is killed inside its second send
			t.Cleanup(release)
			w.cardsPerMessage = 1
			p2 := w.start(t, mode, 50)
			b09Await(t, "the second process to restore", func() bool { return p2.feed.Health().Pending > 0 || w.sendCount() >= next-1 })
			sendNow(p2, mode)
			b09Recv(t, "the recovery's second send to begin", w.held)
			p2.kill()
			release()
		}},
		{name: "journal down when the events arrive, back before the kill", crash: func(t *testing.T, w *b09World, mode string) {
			release := w.holdSend(1)
			t.Cleanup(release)
			p := w.start(t, mode, 50)
			w.journal.mu.Lock()
			w.journal.failAll = true
			w.journal.mu.Unlock()
			p.acceptAll(1, 5)
			w.journal.mu.Lock()
			w.journal.failAll = false
			w.journal.mu.Unlock()
			p.feed.journalPending()
			p.kill()
			release()
		}},
		// PH04b closed this path: the kill is stored with a row saying its card is owed, and the
		// next start makes the card (killfeed/card_recovery.go). The row above this comment used
		// to be "OPEN: ..." with blocked ev-0005; it is now the guarantee ...
		{name: "kill committed, process killed before its card exists", crash: ph05KilledBeforeCard},
		// ... and the open path is what remains with the record switched off, pinned as it was.
		{name: "OPEN with FEED_CARD_RECOVERY=off: kill committed, process killed before its card exists", blocked: []string{b09ID(5)}, recoveryOff: true, crash: ph05KilledBeforeCard},
	}
	for _, row := range rows {
		b09Modes(t, func(t *testing.T, mode string) {
			b09Setup(t)
			ph05Trust(t, -time.Second)
			w := newB09World()
			w.cardRecoveryOff = row.recoveryOff
			row.crash(t, w, mode)
			atKill := b09Ledger()
			w.mu.Lock()
			w.script = nil
			w.mu.Unlock()
			w.forgetNonces()

			last := w.start(t, mode, 50)
			for n := 1; n <= 5; n++ {
				_ = last.accept(b09ID(n)) // the log is read again after the restart: all duplicates
			}
			if mode == FeedModeImmediate {
				b09Await(t, "the restored cards", func() bool { return last.feed.Health().Pending == 0 })
			}
			last.stop()
			o := w.reconcile(last.channel, last.key, b09Ledger().since(atKill))
			t.Logf("PH05-DISPOSITION|%s|%s|%s|%s", row.name, mode, ph05Dispositions(o), o)
			if o.Accepted != 5 {
				t.Fatalf("5 events were answered, %d are stored", o.Accepted)
			}
			if o.DuplicatePosts != 0 || o.WrongChannel != 0 || o.DuplicateRewards != 0 || o.ExtraDeaths != 0 || o.NotStored != 0 {
				t.Fatalf("%s: %s", row.name, o)
			}
			if fmt.Sprint(o.Unexplained) != fmt.Sprint(row.blocked) {
				t.Fatalf("%s: events with no card and no record = %v, want %v", row.name, o.Unexplained, row.blocked)
			}
			if want := 5 - len(row.blocked); len(o.Posted) != want {
				t.Fatalf("%s: %d cards posted once and known, want %d: %s", row.name, len(o.Posted), want, o)
			}
		})
	}
}
