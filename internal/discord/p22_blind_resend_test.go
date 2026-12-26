package discord

// Phase 2.2, section 3: no blind resend after a crash or an upgrade.
//
// Every test here starts from journal rows a process before this one left behind and from what
// the stand-in Discord (p21_fakediscord_test.go, reached over real HTTP) had accepted from that
// process, and then starts the current build's feed on them. What is asserted is the stand-in's
// own record of what it accepted - a card accepted twice is a blind resend - together with the
// journal, the ledger and the feed's health. Each test queues an ordinary fresh card beside the
// uncertain ones: a feed that simply stopped sending would fail them.
//
// The tests of this file use nothing the audited build (9c9841b9) does not have, so the same
// file runs there: evidence/S3-01 is its output on that build.

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

const p22Key = "KILLFEED:p22"

// p22Rows records ids as waiting cards of the feed key, the way a process before this one would
// have (legacy: as a build before attempt records did), and returns their nonces in order. The
// cards are recorded and never sent by the feed that records them.
func p22Rows(t *testing.T, d *p21Discord, j *memJournal, ch string, legacy bool, ids []string) []string {
	t.Helper()
	j.mu.Lock()
	j.legacy = legacy
	j.mu.Unlock()
	old := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	old.SetJournal(j, p22Key)
	for i, id := range ids {
		old.Enqueue(p21Card(id, p21KillText(i+1)))
	}
	j.mu.Lock()
	j.legacy = false
	j.mu.Unlock()
	rows, err := j.Open(context.Background(), p22Key)
	if err != nil {
		t.Fatal(err)
	}
	var nonces []string
	for _, id := range ids {
		for _, r := range rows {
			if strings.Contains(string(r.Embed), p21CardURL+id+`"`) {
				nonces = append(nonces, r.Nonce)
			}
		}
	}
	if len(nonces) != len(ids) {
		t.Fatalf("setup: %d rows recorded for %d cards", len(nonces), len(ids))
	}
	return nonces
}

// p22Accepted makes the stand-in Discord accept one message of the stopped process: the cards
// ids (their texts are those of p22Rows, by position from) under nonce, as the bot. Nothing of
// it is recorded in the journal - the process stopped before it could.
func p22Accepted(t *testing.T, ch, nonce string, from int, ids ...string) *discordgo.Message {
	t.Helper()
	var embeds []*discordgo.MessageEmbed
	for i, id := range ids {
		embeds = append(embeds, p21Card(id, p21KillText(from+i)))
	}
	msg, err := NewFeedSession(newTestSession(t, 5*time.Second)).ChannelMessageSendNonce(ch, &discordgo.MessageSend{Embeds: embeds}, nonce)
	if err != nil || msg == nil {
		t.Fatalf("setup: the stopped process's message was not accepted: %v", err)
	}
	return msg
}

func p22HistoryDenied(d *p21Discord) {
	d.mu.Lock()
	d.historyFault = func(string) p21Action { return p21Action{Status: 403, Code: 50001} }
	d.mu.Unlock()
}

func p22HistoryRestored(d *p21Discord) {
	d.mu.Lock()
	d.historyFault = nil
	d.mu.Unlock()
}

// p22Twice is the cards the stand-in accepted more than once, as "id xN".
func p22Twice(d *p21Discord) string {
	dup := d.duplicates()
	sort.Strings(dup)
	return strings.Join(dup, " ")
}

// p22Settle waits until the fresh card is in the channel (the feed went on) and then gives the
// feed a few more passes, so that a resend the build would make has been made.
func p22Settle(t *testing.T, d *p21Discord, f *RotatingFeed, fresh string) {
	t.Helper()
	p21Await(t, "the fresh card to be delivered beside the uncertain ones", func() bool { return d.accepted()[fresh] >= 1 })
	deadline := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(deadline) {
		f.poke()
		time.Sleep(20 * time.Millisecond)
	}
}

func p22Waiting(t *testing.T, j *memJournal, nonces ...string) {
	t.Helper()
	rows, _ := j.Open(context.Background(), p22Key)
	have := map[string]repository.FeedCard{}
	for _, r := range rows {
		have[r.Nonce] = r
	}
	for _, n := range nonces {
		r, ok := have[n]
		if !ok {
			t.Fatalf("an uncertain card's row was closed: it must stay an open obligation")
		}
		if r.MessageID != "" {
			t.Fatalf("an uncertain card was recorded as posted without proof")
		}
	}
}

// The case of the brief: an older build sent three cards as one message, Discord accepted it,
// and the process stopped before any confirmation was stored. The rows carry no attempt (the
// build did not record one) - the second and third card were never sent under their own nonce.
// The next start cannot read the channel's history, and Discord no longer remembers the nonce.
func TestP22LegacyGroupAcceptedBeforeCrashIsNotResentWhenHistoryIsDenied(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	ph05Trust(t, time.Nanosecond)
	p2Hold(t, 30*time.Millisecond, time.Hour)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-legacy-group")
	j := newMemJournal()
	ids := []string{"L1", "L2", "L3"}
	nonces := p22Rows(t, d, j, ch, true, ids)
	p22Accepted(t, ch, nonces[0], 1, ids...)
	d.forgetNonces()
	p22HistoryDenied(d)

	f := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	f.SetJournal(j, p22Key)
	f.Enqueue(p21Card("fresh", p21KillText(50)))
	p21Run(t, f)
	p22Settle(t, d, f, "fresh")

	if dup := p22Twice(d); dup != "" {
		t.Fatalf("BLIND RESEND: cards Discord had accepted before the crash were sent again: %s", dup)
	}
	got := d.accepted()
	for _, id := range append(ids, "fresh") {
		if got[id] != 1 {
			t.Fatalf("card %s accepted %d times, want exactly once (%v)", id, got[id], got)
		}
	}
	p22Waiting(t, j, nonces...)
	h := f.Health()
	if h.Held+h.Unresolved != 3 {
		t.Fatalf("held=%d unresolved=%d, want the three uncertain cards visible as held", h.Held, h.Unresolved)
	}
	if r := p21Route("KILLFEED"); r.Delivered != 1 {
		t.Fatalf("delivered=%d: only the fresh card was proven", r.Delivered)
	}
}

// The same message, and the crash came one step later: the first card's confirmation was stored,
// the other two were not. They are non-leading cards of a message Discord holds; their own
// nonces were never used. History can be read here - the audited build still sends them again,
// because the message that holds them is one the feed already knows.
func TestP22LegacyFollowersOfAPostedCardAreNotResent(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	p2Hold(t, 30*time.Millisecond, time.Hour)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-legacy-followers")
	j := newMemJournal()
	ids := []string{"M1", "M2", "M3"}
	nonces := p22Rows(t, d, j, ch, true, ids)
	msg := p22Accepted(t, ch, nonces[0], 1, ids...)
	if err := j.MarkPosted(context.Background(), p22Key, nonces[0], ch, msg.ID, time.Now()); err != nil {
		t.Fatal(err)
	}

	f := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	f.SetJournal(j, p22Key)
	f.Enqueue(p21Card("fresh", p21KillText(50)))
	p21Run(t, f)
	p22Settle(t, d, f, "fresh")

	if dup := p22Twice(d); dup != "" {
		t.Fatalf("BLIND RESEND: non-leading cards of an accepted message were sent again: %s", dup)
	}
	if got := d.accepted(); got["M2"] != 1 || got["M3"] != 1 || got["fresh"] != 1 {
		t.Fatalf("accepted %v, want every card exactly once", got)
	}
}

// A card of this build: its attempt was recorded, Discord accepted the message, the answer never
// came and the process stopped. After the restart the channel cannot be read and Discord has
// forgotten the nonce. The audited build's look "established nothing" and cleared the cards for
// sending, because a restored card carries no unknown flag.
func TestP22RecordedAttemptIsNotResentAfterADeniedHistoryRead(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	ph05Trust(t, time.Nanosecond)
	p2Hold(t, 30*time.Millisecond, time.Hour)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-attempted")
	j := newMemJournal()
	ids := []string{"A1", "A2"}
	nonces := p22Rows(t, d, j, ch, false, ids)
	if ok, err := j.RecordAttempt(context.Background(), p22Key, repository.FeedAttempt{Nonce: nonces[0], Members: nonces, ChannelID: ch,
		Sender: "bot:" + p21BotID, Owner: "stopped-process", At: p22Earlier()}, false); err != nil || !ok {
		t.Fatalf("setup: attempt not recorded: %v %v", ok, err)
	}
	p22Accepted(t, ch, nonces[0], 1, ids...)
	d.forgetNonces()
	p22HistoryDenied(d)

	f := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	f.SetJournal(j, p22Key)
	f.Enqueue(p21Card("fresh", p21KillText(50)))
	p21Run(t, f)
	p22Settle(t, d, f, "fresh")

	if dup := p22Twice(d); dup != "" {
		t.Fatalf("BLIND RESEND: a recorded attempt Discord had accepted was sent again: %s", dup)
	}
	if got := d.accepted(); got["A1"] != 1 || got["A2"] != 1 || got["fresh"] != 1 {
		t.Fatalf("accepted %v, want every card exactly once", got)
	}
	p22Waiting(t, j, nonces...)
}

// Rotating mode, one card a message: a legacy row whose card Discord accepted, history denied,
// the nonce forgotten. The cycle must show the fresh card and must not send the old one again.
func TestP22RotatingLegacyCardIsNotResentWhenHistoryIsDenied(t *testing.T) {
	freshLedger(t)
	ph05Trust(t, time.Nanosecond)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-rotating")
	j := newMemJournal()
	nonces := p22Rows(t, d, j, ch, true, []string{"R1"})
	p22Accepted(t, ch, nonces[0], 1, "R1")
	d.forgetNonces()
	p22HistoryDenied(d)

	f := p21Feed(t, d, ch, FeedModeRotating, 10, false)
	f.SetJournal(j, p22Key)
	defer f.openSendContext()()
	f.restore()
	f.Enqueue(p21Card("fresh", p21KillText(50)))
	f.flush()
	f.flush()

	if dup := p22Twice(d); dup != "" {
		t.Fatalf("BLIND RESEND in a rotating cycle: %s", dup)
	}
	if got := d.accepted(); got["R1"] != 1 || got["fresh"] != 1 {
		t.Fatalf("accepted %v, want every card exactly once", got)
	}
	p22Waiting(t, j, nonces...)
}

// p22FastBackoff shortens the pause between the requests of one send.
func p22FastBackoff(t *testing.T) {
	t.Helper()
	old := deliveryBackoffBase
	deliveryBackoffBase = time.Millisecond
	t.Cleanup(func() { deliveryBackoffBase = old })
}

// A feed with an identity posts through a webhook, and a webhook has no nonce. The stopped
// process's two cards are in the channel as the webhook's message; its attempt is recorded (the
// audited build records "bot:" as the sender whatever sent). The restart comes at once - well
// inside the time a nonce is trusted - and the channel can be read. The audited build trusted the
// nonce, sent the attempt again, and the webhook posted the cards a second time.
func TestP22WebhookAttemptIsLookedForBeforeItIsSentAgain(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	p21FastRetry(t)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-hook")
	hook := d.addHook(ch, feedWebhookName, p21BotID)
	j := newMemJournal()
	ids := []string{"H1", "H2"}
	nonces := p22Rows(t, d, j, ch, false, ids)
	if ok, err := j.RecordAttempt(context.Background(), p22Key, repository.FeedAttempt{Nonce: nonces[0], Members: nonces, ChannelID: ch,
		Sender: "bot:" + p21BotID, Owner: "stopped-process", At: p22Earlier()}, false); err != nil || !ok {
		t.Fatalf("setup: attempt not recorded: %v %v", ok, err)
	}
	d.seed(ch, hook.ID, hook.ID, p21Card("H1", p21KillText(1)), p21Card("H2", p21KillText(2)))

	f := p21Feed(t, d, ch, FeedModeImmediate, 100, true)
	f.SetJournal(j, p22Key)
	f.Enqueue(p21Card("fresh", p21KillText(50)))
	p21Run(t, f)
	p22Settle(t, d, f, "fresh")

	if dup := p22Twice(d); dup != "" {
		t.Fatalf("BLIND RESEND through the webhook: %s", dup)
	}
	if got := d.accepted(); got["H1"] != 1 || got["H2"] != 1 || got["fresh"] != 1 {
		t.Fatalf("accepted %v, want every card exactly once", got)
	}
}

// A card of this build in a rotating feed: its one request was accepted and never answered, and
// the process stopped. The audited build's rotating cycle recorded no attempt, so the row read
// "never sent"; with the nonce forgotten and the channel unreadable the next cycle sent it again.
func TestP22RotatingUnansweredCardIsNotResentAfterRestart(t *testing.T) {
	freshLedger(t)
	p22FastBackoff(t)
	d := newP21Discord(t)
	ch := d.channel(t, "p22-rotating-own")
	j := newMemJournal()
	d.script = func(p21Send) p21Action { return p21Action{Accept: true, LoseReply: true} }
	a := p21Feed(t, d, ch, FeedModeRotating, 10, false)
	a.SetJournal(j, p22Key)
	end := a.openSendContext()
	a.restore()
	a.Enqueue(p21Card("Q1", p21KillText(1)))
	a.flush() // accepted by Discord, never answered; the process stops here
	end()
	if got := d.accepted()["Q1"]; got != 1 {
		t.Fatalf("setup: Q1 accepted %d times, want once", got)
	}
	d.mu.Lock()
	d.script = nil
	d.mu.Unlock()
	d.forgetNonces()
	p22HistoryDenied(d)
	ph05Trust(t, time.Nanosecond)

	f := p21Feed(t, d, ch, FeedModeRotating, 10, false)
	f.SetJournal(j, p22Key)
	defer f.openSendContext()()
	f.restore()
	f.Enqueue(p21Card("fresh", p21KillText(50)))
	f.flush()
	f.flush()

	if dup := p22Twice(d); dup != "" {
		t.Fatalf("BLIND RESEND in a rotating cycle: %s", dup)
	}
	if got := d.accepted(); got["Q1"] != 1 || got["fresh"] != 1 {
		t.Fatalf("accepted %v, want every card exactly once", got)
	}
}

// p22Earlier is when the stopped process made an attempt these tests record by hand: long enough
// ago that Discord no longer remembers its nonce (feedNonceTrust), whatever the clock's resolution.
func p22Earlier() time.Time { return time.Now().Add(-10 * time.Minute) }
