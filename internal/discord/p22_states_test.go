package discord

// Phase 2.2, section 3: the states of a card a process left behind, kept apart through a restart.
//
//	provably never sent   a row of this build without an attempt; an attempt Discord refused
//	recorded attempted    an attempt is on the row: a request may have been made
//	potentially sent      a row that says nothing (an older build), or one marked "may be posted"
//	confirmed             posted, with its message
//	terminal unknown      closed as OUTCOME_UNKNOWN: never established, never sent again
//
// The reproductions that fail on the audited build are in p22_blind_resend_test.go; this file is
// the rest of the matrix. Every case runs an ordinary fresh card beside the uncertain ones.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

func p22Script(d *p21Discord, script func(p21Send) p21Action) {
	d.mu.Lock()
	d.script = script
	d.mu.Unlock()
}

// p22Restart is the next process on the same journal: an immediate feed, running.
func p22Restart(t *testing.T, d *p21Discord, j *memJournal, ch string, hooked bool, fresh string) *RotatingFeed {
	t.Helper()
	// The next process starts later than the stopped one's last request by more than the time
	// Discord is trusted to remember a nonce (1 ns in these tests) - and by more than this
	// machine's clock can tell apart, or "later" would depend on the clock's resolution.
	time.Sleep(20 * time.Millisecond)
	f := p21Feed(t, d, ch, FeedModeImmediate, 100, hooked)
	f.SetJournal(j, p22Key)
	if fresh != "" {
		f.Enqueue(p21Card(fresh, p21KillText(50)))
	}
	p21Run(t, f)
	return f
}

// p22Pass is one pass of an immediate feed that is not running (a process about to stop).
func p22Pass(f *RotatingFeed) {
	end := f.openSendContext()
	f.postImmediate()
	end()
}

func p22Reason(reason string) int64 {
	return p21Route("KILLFEED").Reasons()[reason]
}

// History is denied at the restart and readable later. While it is denied the three cards of the
// accepted legacy message are held and the fresh card goes out; once it can be read they are
// found in the message Discord holds, recorded as posted under it, and never sent. The message is
// not touched while nothing proves it is the feed's.
func TestP22DeniedThenRestoredHistorySettlesHeldCards(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	ph05Trust(t, time.Nanosecond)
	p2Hold(t, 30*time.Millisecond, 25*time.Millisecond)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-restored")
	j := newMemJournal()
	ids := []string{"L1", "L2", "L3"}
	nonces := p22Rows(t, d, j, ch, true, ids)
	msg := p22Accepted(t, ch, nonces[0], 1, ids...)
	d.forgetNonces()
	p22HistoryDenied(d)

	f := p22Restart(t, d, j, ch, false, "fresh")
	p22Settle(t, d, f, "fresh")
	if h := f.Health(); h.Held+h.Unresolved != 3 || h.HeldReason != lookDenied {
		t.Fatalf("while history is denied: held=%d unresolved=%d reason=%q, want 3 held as %s", h.Held, h.Unresolved, h.HeldReason, lookDenied)
	}
	if got := fmt.Sprint(d.shown(ch)); got != "[L1 L2 L3 fresh]" {
		t.Fatalf("channel shows %s: the unproven message must be left alone", got)
	}
	p22Waiting(t, j, nonces...)

	p22HistoryRestored(d)
	p21Await(t, "the held cards to be found once the channel can be read", func() bool {
		r, _ := j.row(p22Key, nonces[2])
		h := f.Health()
		return r.card.MessageID != "" && h.Held+h.Unresolved+h.Pending == 0
	})
	p21Once(t, d, append(ids, "fresh"))
	for _, n := range nonces {
		r, ok := j.row(p22Key, n)
		if !ok || r.card.MessageID != msg.ID || r.dropped {
			t.Fatalf("a found card is not recorded as posted under the message Discord holds: %+v", r)
		}
	}
	r := p21Route("KILLFEED")
	if r.Delivered != 4 || r.Reconciled != 3 || r.Dropped != 0 {
		t.Fatalf("delivered=%d reconciled=%d dropped=%d, want 4 distinct cards, 3 of them found", r.Delivered, r.Reconciled, r.Dropped)
	}
}

// The other way a held legacy card ends: it was never sent. While the channel cannot be read it
// is held like one that was; once the channel is read and shows nothing of it, it goes out -
// once, alone, in order. A hold is not a loss.
func TestP22LegacyCardThatWasNeverSentGoesOutOnceTheChannelIsRead(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	ph05Trust(t, time.Nanosecond)
	p2Hold(t, 30*time.Millisecond, 25*time.Millisecond)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-unsent")
	j := newMemJournal()
	ids := []string{"N1", "N2"}
	p22Rows(t, d, j, ch, true, ids)
	p22HistoryDenied(d)

	f := p22Restart(t, d, j, ch, false, "fresh")
	p22Settle(t, d, f, "fresh")
	if got := d.accepted(); got["N1"] != 0 || got["N2"] != 0 {
		t.Fatalf("a legacy card was sent while the channel could not be read: %v", got)
	}
	p22HistoryRestored(d)
	p21Await(t, "the legacy cards to go out", func() bool { got := d.accepted(); return got["N1"] == 1 && got["N2"] == 1 })
	p21Await(t, "the feed to settle", func() bool { h := f.Health(); return h.Held+h.Unresolved+h.Pending == 0 })
	p21Once(t, d, append(ids, "fresh"))
	sends, _ := d.log()
	for _, s := range sends {
		if len(s.Cards) != 1 && s.Cards[0] != "fresh" {
			t.Fatalf("a legacy card was grouped: %+v", s.Cards)
		}
	}
}

// A read that does not reach back to the card's own time establishes nothing: more than three
// pages of other messages lie between now and the accepted message.
func TestP22HistoryThatDoesNotReachTheCardIsNotAbsence(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	ph05Trust(t, time.Nanosecond)
	p2Hold(t, 30*time.Millisecond, time.Hour)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-deep")
	j := newMemJournal()
	nonces := p22Rows(t, d, j, ch, true, []string{"D1"})
	p22Accepted(t, ch, nonces[0], 1, "D1")
	d.forgetNonces()
	for i := 0; i < feedHistoryLimit*feedHistoryPages+1; i++ {
		d.seed(ch, p21OtherBotID, "", p21Card(fmt.Sprintf("other%d", i), "someone else's message"))
	}

	f := p22Restart(t, d, j, ch, false, "fresh")
	p22Settle(t, d, f, "fresh")
	if got := d.accepted()["D1"]; got != 1 {
		t.Fatalf("D1 accepted %d times: a read that stopped short of the card was taken as absence", got)
	}
	if h := f.Health(); h.Held+h.Unresolved != 1 || h.HeldReason != lookIncomplete {
		t.Fatalf("held=%d unresolved=%d reason=%q, want the card held as %s", h.Held, h.Unresolved, h.HeldReason, lookIncomplete)
	}
	p22Waiting(t, j, nonces...)
}

// Webhook messages after a restart. The process before this one posted the card through a
// webhook; nothing in this process's memory says which webhooks are the bot's.
func TestP22WebhookAuthorshipAfterARestart(t *testing.T) {
	setup := func(t *testing.T, name string) (*p21Discord, *memJournal, string, []string) {
		freshLedger(t)
		noCoalesce(t)
		p21FastRetry(t)
		p2Hold(t, 30*time.Millisecond, time.Hour)
		d := newP21Discord(t)
		ch := d.channel(t, name)
		j := newMemJournal()
		nonces := p22Rows(t, d, j, ch, false, []string{"W1"})
		return d, j, ch, nonces
	}
	attempt := func(t *testing.T, j *memJournal, ch, nonce, sender string) {
		if ok, err := j.RecordAttempt(context.Background(), p22Key, repository.FeedAttempt{Nonce: nonce, Members: []string{nonce}, ChannelID: ch,
			Sender: sender, Owner: "stopped-process", At: p22Earlier()}, false); err != nil || !ok {
			t.Fatalf("setup: attempt not recorded: %v %v", ok, err)
		}
	}
	t.Run("the bot's own webhook is recognised again", func(t *testing.T) {
		d, j, ch, nonces := setup(t, "p22-hook-own")
		hook := d.addHook(ch, feedWebhookName, p21BotID)
		attempt(t, j, ch, nonces[0], senderHookPrefix+hook.ID)
		msg := d.seed(ch, hook.ID, hook.ID, p21Card("W1", p21KillText(1)))
		f := p22Restart(t, d, j, ch, true, "fresh")
		p22Settle(t, d, f, "fresh")
		p21Once(t, d, []string{"W1", "fresh"})
		if r, _ := j.row(p22Key, nonces[0]); r.card.MessageID != msg.ID {
			t.Fatalf("the card is not recorded under the webhook's message: %+v", r.card)
		}
	})
	t.Run("webhooks that cannot be listed", func(t *testing.T) {
		d, j, ch, nonces := setup(t, "p22-hook-unlisted")
		hook := d.addHook(ch, feedWebhookName, p21BotID)
		attempt(t, j, ch, nonces[0], senderHookPrefix+hook.ID)
		d.seed(ch, hook.ID, hook.ID, p21Card("W1", p21KillText(1)))
		// Manage Webhooks is gone: the list is refused. (The fresh card then goes out as the bot.)
		d.mu.Lock()
		d.hookListFault = func(string) p21Action { return p21Action{Status: 403, Code: 50013} }
		d.mu.Unlock()
		f := p22Restart(t, d, j, ch, true, "fresh")
		p22Settle(t, d, f, "fresh")
		if got := d.accepted()["W1"]; got != 1 {
			t.Fatalf("W1 accepted %d times: webhook messages nobody could attribute were taken as absence", got)
		}
		if h := f.Health(); h.Held+h.Unresolved != 1 || h.HeldReason != lookHooksUnverified {
			t.Fatalf("held=%d unresolved=%d reason=%q, want the card held as %s", h.Held, h.Unresolved, h.HeldReason, lookHooksUnverified)
		}
		p22Waiting(t, j, nonces...)
	})
	t.Run("a webhook that is gone", func(t *testing.T) {
		d, j, ch, nonces := setup(t, "p22-hook-gone")
		attempt(t, j, ch, nonces[0], senderHookPrefix+"770000001")
		// The webhook that posted the card was deleted since: its message is still there, and
		// its author cannot be established.
		d.seed(ch, "770000001", "770000001", p21Card("W1", p21KillText(1)))
		f := p22Restart(t, d, j, ch, true, "fresh")
		p22Settle(t, d, f, "fresh")
		if got := d.accepted()["W1"]; got != 1 {
			t.Fatalf("W1 accepted %d times: a message of an unknown author was taken as absence", got)
		}
		if h := f.Health(); h.Held+h.Unresolved != 1 {
			t.Fatalf("held=%d unresolved=%d, want the card held", h.Held, h.Unresolved)
		}
		p22Waiting(t, j, nonces...)
	})
	t.Run("another installation's webhook proves nothing and blocks nothing", func(t *testing.T) {
		d, j, ch, nonces := setup(t, "p22-hook-foreign")
		ph05Trust(t, time.Nanosecond)
		foreign := d.addHook(ch, feedWebhookName, p21OtherBotID)
		attempt(t, j, ch, nonces[0], "bot:"+p21BotID)
		d.seed(ch, foreign.ID, foreign.ID, p21Card("theirs", p21KillText(1))) // the same text, not ours
		f := p22Restart(t, d, j, ch, true, "fresh")
		p21Await(t, "the card that was never posted to go out", func() bool { return d.accepted()["W1"] == 1 })
		p22Settle(t, d, f, "fresh")
		p21Once(t, d, []string{"W1", "fresh"})
		if got := fmt.Sprint(d.shown(ch)); got != "[theirs W1 fresh]" && got != "[theirs fresh W1]" {
			t.Fatalf("channel shows %s: the foreign message must stay", got)
		}
	})
}

// Rows that are too old to post as live when the next process starts are closed by what they
// record: never sent - expired; anything that may have been sent - an unknown outcome. Nothing is
// sent, and the fresh card is delivered.
func TestP22QueueExpirationClosesEachCardByItsEvidence(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-expired")
	j := newMemJournal()
	legacy := p22Rows(t, d, j, ch, true, []string{"old-legacy"})
	aware := p22Rows(t, d, j, ch, false, []string{"old-unsent", "old-attempted", "old-marked"})
	ctx := context.Background()
	if ok, err := j.RecordAttempt(ctx, p22Key, repository.FeedAttempt{Nonce: aware[1], Members: aware[1:2], ChannelID: ch, Sender: "bot:" + p21BotID, Owner: "stopped", At: p22Earlier()}, false); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := j.MarkUncertain(ctx, p22Key, aware[2:3], ReasonPriorUnproven, time.Now()); err != nil {
		t.Fatal(err)
	}
	j.mu.Lock()
	for _, r := range j.rows[p22Key] {
		r.card.EnqueuedAt = time.Now().Add(-2 * feedReplayWindow)
	}
	j.mu.Unlock()

	f := p22Restart(t, d, j, ch, false, "fresh")
	p22Settle(t, d, f, "fresh")
	if got := d.accepted(); len(got) != 1 || got["fresh"] != 1 {
		t.Fatalf("accepted %v, want the fresh card only", got)
	}
	want := map[string]string{legacy[0]: dropOutcomeUnknown, aware[0]: dropStaleAfterRestart, aware[1]: dropOutcomeUnknown, aware[2]: dropOutcomeUnknown}
	for nonce, reason := range want {
		if r, _ := j.row(p22Key, nonce); !r.dropped || r.reason != reason {
			t.Fatalf("row closed=%v as %q, want %s", r.dropped, r.reason, reason)
		}
	}
	if r := p21Route("KILLFEED"); r.Dropped != 4 || r.Expired != 4 || r.Delivered != 1 {
		t.Fatalf("dropped=%d expired=%d delivered=%d, want 4, 4 and 1", r.Dropped, r.Expired, r.Delivered)
	}
}

// What Discord answered decides what the next process may do. A request that was refused with an
// answer created nothing: its card is provably unsent, the journal says so, and the next process
// sends it even where it cannot read the channel. A request that got no answer, or a server
// error, may have created the message: the next process does not send it again.
func TestP22TheAnswerDecidesWhatTheNextProcessMayDo(t *testing.T) {
	cases := []struct {
		name     string
		action   func(n int) p21Action
		refused  bool
		accepted int // how often Discord accepted the card before the restart
		// stopping: the pass is a stopping feed's last (a 429 then comes back to the feed instead
		// of being waited out inside the client).
		stopping bool
	}{
		{"429 rate limited", func(int) p21Action { return p21Action{Status: 429, RetryAfter: 0.001} }, true, 0, true},
		{"403 missing permission", func(int) p21Action { return p21Action{Status: 403, Code: 50013} }, true, 0, false},
		{"404 unknown channel", func(int) p21Action { return p21Action{Status: 404, Code: 10003} }, true, 0, false},
		{"503 and the message exists", func(int) p21Action { return p21Action{Status: 503, Accept: true} }, false, 1, false},
		{"503 and nothing was created", func(int) p21Action { return p21Action{Status: 503} }, false, 0, false},
		{"no answer and the message exists", func(int) p21Action { return p21Action{Accept: true, LoseReply: true} }, false, 1, false},
		{"no answer, then refused", func(n int) p21Action {
			if n == 1 {
				return p21Action{Accept: true, LoseReply: true}
			}
			return p21Action{Status: 403, Code: 50013}
		}, false, 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			freshLedger(t)
			noCoalesce(t)
			p21FastRetry(t)
			p22FastBackoff(t)
			p2Hold(t, 30*time.Millisecond, time.Hour)
			d := newP21Discord(t)
			ch := d.channel(t, "p22-answer")
			j := newMemJournal()
			n := 0
			p22Script(d, func(p21Send) p21Action { n++; return tc.action(n) })
			a := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
			a.SetJournal(j, p22Key)
			a.restore()
			p21Enqueue(a, []string{"C1", "C2"}, p21KillText)
			end := a.openSendContext()
			if tc.stopping {
				a.beginStop()
			}
			a.postImmediate() // one pass, then the process is gone
			end()
			if got := d.accepted()["C1"]; got != tc.accepted {
				t.Fatalf("setup: C1 accepted %d times before the restart, want %d", got, tc.accepted)
			}
			rows, _ := j.Open(context.Background(), p22Key)
			for _, r := range rows {
				if tc.refused && (r.AttemptNonce != "" || !r.AttemptAware || !r.UncertainAt.IsZero()) {
					t.Fatalf("after a refusal the row must read as never sent: %+v", r)
				}
				if !tc.refused && r.AttemptNonce == "" {
					t.Fatalf("after an unanswered request the row must keep its attempt: %+v", r)
				}
			}
			if tc.refused != (p22Reason(ReasonAttemptRefused) == 2) {
				t.Fatalf("reason %s counted %d times", ReasonAttemptRefused, p22Reason(ReasonAttemptRefused))
			}

			p22Script(d, nil)
			d.forgetNonces()
			p22HistoryDenied(d)
			ph05Trust(t, time.Nanosecond)
			f := p22Restart(t, d, j, ch, false, "fresh")
			p22Settle(t, d, f, "fresh")
			got := d.accepted()
			if tc.refused {
				p21Await(t, "the refused cards to be delivered", func() bool { g := d.accepted(); return g["C1"] == 1 && g["C2"] == 1 })
				p21Once(t, d, []string{"C1", "C2", "fresh"})
				return
			}
			if got["C1"] != tc.accepted || got["C2"] != tc.accepted {
				t.Fatalf("accepted %v: a card whose request was not answered was sent again without proof (want %d each)", got, tc.accepted)
			}
			if h := f.Health(); h.Held+h.Unresolved != 2 {
				t.Fatalf("held=%d unresolved=%d, want both cards held", h.Held, h.Unresolved)
			}
		})
	}
}

// A late acknowledgment: the request was accepted, the answer was lost, the process stopped.
// The next process can read the channel: the cards are found in the message that did arrive,
// recorded under it and counted once - and the stopped process's own later pass (a worker that
// was not dead after all) adds nothing and sends nothing.
func TestP22LateAcknowledgmentAndAStaleWorker(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	p22FastBackoff(t)
	ph05Trust(t, time.Nanosecond)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-late")
	j := newMemJournal()
	p22Script(d, func(p21Send) p21Action { return p21Action{Accept: true, LoseReply: true} })
	a := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	a.SetJournal(j, p22Key)
	a.restore()
	p21Enqueue(a, []string{"C1", "C2"}, p21KillText)
	p22Pass(a)
	p22Script(d, nil)
	d.forgetNonces()

	f := p22Restart(t, d, j, ch, false, "fresh")
	p22Settle(t, d, f, "fresh")
	p21Await(t, "the feed to settle", func() bool { h := f.Health(); return h.Held+h.Unresolved+h.Pending == 0 })
	p21Once(t, d, []string{"C1", "C2", "fresh"})
	if r := p21Route("KILLFEED"); r.Delivered != 3 || r.Reconciled != 2 {
		t.Fatalf("delivered=%d reconciled=%d, want 3 distinct cards, 2 of them found", r.Delivered, r.Reconciled)
	}
	before := d.sendCount()
	p22Pass(a) // the stale worker comes back
	p22Pass(a)
	if d.sendCount() != before {
		t.Fatalf("the stale worker sent %d more requests", d.sendCount()-before)
	}
	p21Once(t, d, []string{"C1", "C2", "fresh"})
	if h := a.Health(); h.Pending+h.Held+h.Unresolved != 0 {
		t.Fatalf("the stale worker still holds cards: %+v", h)
	}
}

// An interrupted shutdown: the stopping feed's last pass makes its request, Discord creates the
// message, the answer is lost, and the stop deadline leaves no time for another request. What the
// pass reports is "deferred" - and the row keeps its attempt all the same: the next process holds
// the cards where it cannot read the channel.
func TestP22StopDuringARequestLeavesTheCardsUncertain(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	p2Hold(t, 30*time.Millisecond, time.Hour)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-stop")
	j := newMemJournal()
	p22Script(d, func(p21Send) p21Action { return p21Action{Accept: true, LoseReply: true} })
	oldBudget := FeedStopBudget
	FeedStopBudget = 100 * time.Millisecond // less than the pause before a second request
	t.Cleanup(func() { FeedStopBudget = oldBudget })
	a := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	a.SetJournal(j, p22Key)
	a.restore()
	p21Enqueue(a, []string{"C1", "C2"}, p21KillText)
	end := a.openSendContext()
	a.beginStop()
	a.postImmediate()
	end()
	if got, sends := d.accepted(), d.sendCount(); got["C1"] != 1 || got["C2"] != 1 || sends != 1 {
		t.Fatalf("setup: accepted %v in %d requests, want the one request accepted", got, sends)
	}
	rows, _ := j.Open(context.Background(), p22Key)
	if len(rows) != 2 || rows[0].AttemptNonce == "" || rows[1].AttemptNonce == "" || rows[0].MessageID != "" {
		t.Fatalf("after the interrupted stop the rows must still wait under their attempt: %+v", rows)
	}

	p22Script(d, nil)
	d.forgetNonces()
	p22HistoryDenied(d)
	ph05Trust(t, time.Nanosecond)
	f := p22Restart(t, d, j, ch, false, "fresh")
	p22Settle(t, d, f, "fresh")
	p21Once(t, d, []string{"C1", "C2", "fresh"})
	if h := f.Health(); h.Held+h.Unresolved != 2 {
		t.Fatalf("held=%d unresolved=%d, want both cards held", h.Held, h.Unresolved)
	}
}

// A card that may be inside a message another attempt made is recorded as such before its attempt
// is taken off its row, so that the next process does not read the row as "never sent". The next
// process reads the channel, does not recognise the card - and still does not send it: for this
// card, not finding it is not absence. It ends as OUTCOME_UNKNOWN, counted.
func TestP22AnUnprovableCardStaysUnprovableAcrossARestart(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	p2Hold(t, 30*time.Millisecond, 25*time.Millisecond)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-unprovable")
	j := newMemJournal()
	ids := []string{"X1", "X2", "X3"}
	nonces := p22Rows(t, d, j, ch, false, ids)
	// Under X1's nonce Discord holds a message of two cards whose second is not recognisable as
	// X2 (what Discord stored is not what was sent).
	if _, err := NewFeedSession(newTestSession(t, 5*time.Second)).ChannelMessageSendNonce(ch, &discordgo.MessageSend{Embeds: []*discordgo.MessageEmbed{
		p21Card("X1", p21KillText(1)), p21Card("X2", "stored otherwise")}}, nonces[0]); err != nil {
		t.Fatal(err)
	}
	a := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	a.SetJournal(j, p22Key)
	a.restore()
	p22Pass(a)
	r2, _ := j.row(p22Key, nonces[1])
	if r2.card.UncertainReason != ReasonPriorUnproven || r2.card.UncertainAt.IsZero() || r2.card.MessageID != "" {
		t.Fatalf("the card that may be in the other attempt's message is not recorded as such: %+v", r2.card)
	}
	if got := d.accepted(); got["X1"] != 1 || got["X2"] != 1 || got["X3"] != 1 {
		t.Fatalf("after the first process: %v, want X1 and X2 in the earlier message and X3 delivered", got)
	}

	d.forgetNonces()
	ph05Trust(t, time.Nanosecond)
	time.Sleep(20 * time.Millisecond) // as p22Restart: later than the clock can tell apart
	f := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	f.SetJournal(j, p22Key)
	f.Enqueue(p21Card("fresh", p21KillText(50)))
	stop := p21Run(t, f)
	p22Settle(t, d, f, "fresh")
	p21Once(t, d, []string{"X1", "X2", "X3", "fresh"})
	p21Await(t, "the unprovable card to be held", func() bool { h := f.Health(); return h.Held+h.Unresolved == 1 })
	if h := f.Health(); h.HeldSince.IsZero() || h.HeldClosesAt.IsZero() {
		t.Fatalf("a held card with no age and no end: %+v", h)
	}
	stop()

	// A third process, after the end of the card's replay window: closed as an unknown outcome,
	// counted as that, never sent.
	oldWindow := feedReplayWindow
	feedReplayWindow = time.Nanosecond
	t.Cleanup(func() { feedReplayWindow = oldWindow })
	p22Restart(t, d, j, ch, false, "")
	p21Await(t, "the card to be closed as an unknown outcome", func() bool {
		r, _ := j.row(p22Key, nonces[1])
		return r.dropped
	})
	if r, _ := j.row(p22Key, nonces[1]); r.reason != dropOutcomeUnknown {
		t.Fatalf("closed as %q, want %s", r.reason, dropOutcomeUnknown)
	}
	p21Once(t, d, []string{"X1", "X2", "X3", "fresh"})
	if r := p21Route("KILLFEED"); r.Dropped != 1 || r.Expired != 1 || r.TerminalUnknown != 1 {
		t.Fatalf("dropped=%d expired=%d terminal unknown=%d, want the closed card counted once in each", r.Dropped, r.Expired, r.TerminalUnknown)
	}
}

// The feed's own budget while cards are held: the channel is read once at the start and then no
// more often than the unresolved look allows, whatever is queued meanwhile; fresh cards are not
// slowed by the held ones.
func TestP22HeldCardsDoNotSpendTheChannelBudget(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	ph05Trust(t, time.Nanosecond)
	p2Hold(t, 30*time.Millisecond, time.Hour)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-budget")
	j := newMemJournal()
	nonces := p22Rows(t, d, j, ch, true, []string{"L1", "L2", "L3"})
	p22Accepted(t, ch, nonces[0], 1, "L1", "L2", "L3")
	d.forgetNonces()
	p22HistoryDenied(d)

	f := p22Restart(t, d, j, ch, false, "fresh0")
	p22Settle(t, d, f, "fresh0")
	for i := 1; i <= 20; i++ {
		id := fmt.Sprintf("fresh%d", i)
		f.Enqueue(p21Card(id, p21KillText(60+i)))
		p21Await(t, "a fresh card behind held ones", func() bool { return d.accepted()[id] == 1 })
	}
	d.mu.Lock()
	reads := d.reads
	d.mu.Unlock()
	if reads > 2 {
		t.Fatalf("%d history reads for three held cards and 21 fresh ones: the held cards are looked for on every pass", reads)
	}
	if dup := p22Twice(d); dup != "" {
		t.Fatalf("accepted twice: %s", dup)
	}
	p21Await(t, "the last fresh card's answer to be taken", func() bool { return f.Health().Pending == 0 })
	if h := f.Health(); h.Unresolved != 3 || h.Pending != 0 {
		t.Fatalf("unresolved=%d pending=%d, want the three cards aside and nothing waiting", h.Unresolved, h.Pending)
	}
}

// A legacy card that directly follows a posted card whose message is about to be taken down (it
// is older than the display interval): once the message is gone, whether the card was in it can
// never be established. It is recorded as that before the message is deleted, is not sent, and a
// second restart - which no longer sees the posted row at all - does not send it either.
func TestP22LegacyCardBehindAMessageThatIsTakenDown(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	p2Hold(t, 30*time.Millisecond, time.Hour)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-gone")
	j := newMemJournal()
	ids := []string{"G1", "G2"}
	nonces := p22Rows(t, d, j, ch, true, ids)
	msg := p22Accepted(t, ch, nonces[0], 1, ids...)
	if err := j.MarkPosted(context.Background(), p22Key, nonces[0], ch, msg.ID, time.Now().Add(-2*time.Hour)); err != nil { // shown for longer than the interval
		t.Fatal(err)
	}
	for round := 1; round <= 2; round++ {
		fresh := fmt.Sprintf("fresh%d", round)
		f := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
		f.SetJournal(j, p22Key)
		f.Enqueue(p21Card(fresh, p21KillText(50+round)))
		stop := p21Run(t, f)
		p22Settle(t, d, f, fresh)
		if got := d.accepted(); got["G2"] != 1 || got["G1"] != 1 {
			t.Fatalf("start %d: accepted %v - a card shown in a message that was taken down was sent again", round, got)
		}
		r, _ := j.row(p22Key, nonces[1])
		if r.card.UncertainReason != ReasonLegacyMessageGone || r.dropped || r.card.MessageID != "" {
			t.Fatalf("start %d: the card is not recorded as unprovable: %+v", round, r)
		}
		stop()
	}
	if got := fmt.Sprint(d.shown(ch)); got != "[fresh1 fresh2]" {
		t.Fatalf("channel shows %s, want the expired message gone and the fresh cards there", got)
	}
}

// The order of the two journal writes when a card may be in another attempt's message: "may be
// posted" first, the attempt off its row second. When the first cannot be written nothing else
// happens - the row keeps its attempt, the first card is not recorded as posted, nothing is sent
// - and the next pass, with the journal back, settles it.
func TestP22TheUncertainMarkIsWrittenBeforeTheAttemptIsReleased(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-order")
	j := newMemJournal()
	ids := []string{"X1", "X2", "X3"}
	nonces := p22Rows(t, d, j, ch, false, ids)
	if _, err := NewFeedSession(newTestSession(t, 5*time.Second)).ChannelMessageSendNonce(ch, &discordgo.MessageSend{Embeds: []*discordgo.MessageEmbed{
		p21Card("X1", p21KillText(1)), p21Card("X2", "stored otherwise")}}, nonces[0]); err != nil {
		t.Fatal(err)
	}
	j.mu.Lock()
	j.failUncertain = true
	j.mu.Unlock()
	a := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	a.SetJournal(j, p22Key)
	a.restore()
	p22Pass(a)
	for i, n := range nonces {
		r, _ := j.row(p22Key, n)
		if r.card.AttemptNonce != nonces[0] || r.card.MessageID != "" || r.dropped {
			t.Fatalf("card %d after the failed write: %+v; want it waiting under its recorded attempt", i+1, r.card)
		}
	}
	if got := d.accepted(); got["X3"] != 0 {
		t.Fatalf("a card was sent past the failed write: %v", got)
	}
	j.mu.Lock()
	j.failUncertain = false
	j.mu.Unlock()
	p22Pass(a)
	r1, _ := j.row(p22Key, nonces[0])
	r2, _ := j.row(p22Key, nonces[1])
	if r1.card.MessageID == "" || r2.card.UncertainReason != ReasonPriorUnproven || r2.card.AttemptNonce != "" {
		t.Fatalf("after the journal came back: first %+v, second %+v", r1.card, r2.card)
	}
	p21Once(t, d, ids)
}

// The channel can be read, and what Discord stored of the legacy card is not the text that was
// sent, in a way no normalisation covers: the card is not recognised. A message of this
// installation's that no record accounts for is in the channel all the same, written since the
// card was queued - the card may be it. It is held, not sent again; no text match is needed to
// hold, and none is invented to settle.
func TestP22LegacyCardIsHeldBesideAMessageNothingAccountsFor(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	p2Hold(t, 30*time.Millisecond, time.Hour)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-unexplained")
	j := newMemJournal()
	nonces := p22Rows(t, d, j, ch, true, []string{"U1", "U2"})
	d.mu.Lock()
	d.store = func(e *discordgo.MessageEmbed) { e.Description += " (edited by the platform)" }
	d.mu.Unlock()
	p22Accepted(t, ch, nonces[0], 1, "U1", "U2")
	d.mu.Lock()
	d.store = nil
	d.mu.Unlock()
	d.forgetNonces()

	f := p22Restart(t, d, j, ch, false, "fresh")
	p22Settle(t, d, f, "fresh")
	p21Once(t, d, []string{"U1", "U2", "fresh"})
	if h := f.Health(); h.Held+h.Unresolved != 2 || h.HeldReason != ReasonLegacyHeld {
		t.Fatalf("held=%d unresolved=%d reason=%q, want both cards held as %s", h.Held, h.Unresolved, h.HeldReason, ReasonLegacyHeld)
	}
	p22Waiting(t, j, nonces...)
	if got := fmt.Sprint(d.shown(ch)); got != "[U1 U2 fresh]" {
		t.Fatalf("channel shows %s: the unexplained message must be left alone", got)
	}
}

// A status read while the unresolved cards are being looked for again still finds them: the look
// is a request to Discord, and for its length the feed must not read as holding nothing.
func TestP22CardsBeingLookedForAgainStayVisible(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	ph05Trust(t, time.Nanosecond)
	p2Hold(t, 30*time.Millisecond, time.Millisecond)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-visible")
	j := newMemJournal()
	nonces := p22Rows(t, d, j, ch, true, []string{"L1", "L2"})
	p22Accepted(t, ch, nonces[0], 1, "L1", "L2")
	d.forgetNonces()
	p22HistoryDenied(d)
	f := p22Restart(t, d, j, ch, false, "fresh")
	p22Settle(t, d, f, "fresh")
	p21Await(t, "the cards to step aside", func() bool { return f.Health().Unresolved == 2 })
	// From here the feed looks again every millisecond, each look a refused history read.
	for i := 0; i < 300; i++ {
		f.poke()
		if h := f.Health(); h.Unresolved != 2 {
			t.Fatalf("read %d: unresolved=%d held=%d pending=%d while two cards are unresolved", i, h.Unresolved, h.Held, h.Pending)
		}
		time.Sleep(200 * time.Microsecond)
	}
	p21Once(t, d, []string{"L1", "L2", "fresh"})
}
