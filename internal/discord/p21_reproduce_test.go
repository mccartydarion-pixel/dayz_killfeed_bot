package discord

// Phase 2.1, section 1: what production showed on 2026-12-25, reproduced against the fake Discord
// (p21_fakediscord_test.go) through the real session, serialization and decoding. These tests use
// only what the audited revision 22142df also has, so the same file runs on an untouched copy of
// it: there they fail, and the failure is the production pattern.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
)

// p21Logs captures the process log for one test, as JSON lines.
type p21Logs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *p21Logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func p21CaptureLogs(t *testing.T) *p21Logs {
	t.Helper()
	l := &p21Logs{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(l, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return l
}

// lines returns the captured records that have every key=value of want.
func (l *p21Logs) lines(want map[string]string) []map[string]any {
	l.mu.Lock()
	raw := l.buf.String()
	l.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(raw, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		ok := true
		for k, v := range want {
			if fmt.Sprint(rec[k]) != v {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, rec)
		}
	}
	return out
}

func p21Await(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// p21Run starts feed and stops it when the test ends.
func p21Run(t *testing.T, f *RotatingFeed) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	go f.Run(ctx)
	var once sync.Once
	stop = func() { once.Do(func() { cancel(); f.WaitDone() }) }
	t.Cleanup(stop)
	return stop
}

// p21KillText is a card's text in the shape of a customised kill card. Most cards carry a custom
// emoji; every ninth does not (a weapon the design has no emoji for).
func p21KillText(n int) string {
	emoji := "<:skull:112233445566778899> "
	if n%9 == 0 {
		emoji = ""
	}
	return fmt.Sprintf("%sSynthKiller%03d eliminated SynthVictim%03d\nRange: long", emoji, n, n)
}

// Production, first burst: one download of 189 events queued 94 cards. Every message of more
// than one KILLFEED card was read as carrying one of them (sometimes two), the rest were sent
// again, and the batch was reported complete with 148 cards posted for 94 queued.
//
// Here: 94 cards, groups of at most six, and a Discord that stores a custom emoji the sender may
// not use as its name - so the text of most replies is not the text sent. Four cards arrive one
// by one, then ninety together, as a download does.
//
// Required: every card is accepted by Discord once; the batch is reported complete only when
// Discord holds every one of its cards; it never reports more cards posted than it has.
func TestP21ProductionPatternNinetyFourCards(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	logs := p21CaptureLogs(t)
	d := newP21Discord(t)
	d.store = p21StoreEmojiFallback
	ch := d.channel(t, "p21-kf")

	// Two barriers. The fourth card's send waits while the other ninety are queued behind it, so
	// they are waiting together when the feed looks again. And once 148 card positions have been
	// sent, the next send waits: a feed that sends each card once never gets there.
	fourth, fourthHeld := make(chan struct{}), make(chan int, 1)
	gate, held := make(chan struct{}), make(chan int, 1)
	var gateOnce, fourthOnce sync.Once
	release := func() { gateOnce.Do(func() { close(gate) }) }
	releaseFourth := func() { fourthOnce.Do(func() { close(fourth) }) }
	t.Cleanup(release)
	t.Cleanup(releaseFourth)
	var scriptMu sync.Mutex
	positions := 0
	d.script = func(s p21Send) p21Action {
		scriptMu.Lock()
		defer scriptMu.Unlock()
		before := positions
		positions += len(s.Cards)
		switch {
		case s.N == 4:
			return p21Action{Hold: fourth, Held: fourthHeld}
		case before >= 148:
			return p21Action{Hold: gate, Held: held}
		}
		return p21Action{}
	}

	const serverID = int64(990021)
	readAt := time.Now()
	feed := p21Feed(t, d, ch, FeedModeImmediate, 200, false)
	feed.SetMaxCardsPerMessage(6)
	p21Run(t, feed)
	ids := p21IDs("k", 1, 94)
	enqueue := func(n int) {
		feed.EnqueueTimed(p21Card(ids[n-1], p21KillText(n)), killfeed.FeedTiming{ServerID: serverID, ReadAt: readAt, ParsedAt: readAt})
	}
	for n := 1; n <= 3; n++ {
		enqueue(n)
		p21Await(t, fmt.Sprintf("card %d to be sent alone", n), func() bool { return d.sendCount() >= n && feed.Health().Pending == 0 })
	}
	enqueue(4)
	select {
	case <-fourthHeld:
	case <-time.After(20 * time.Second):
		t.Fatal("the fourth card was not sent")
	}
	for n := 5; n <= 94; n++ {
		enqueue(n)
	}
	releaseFourth()

	// The engine reports the batch finished (189 events) either when the barrier is reached -
	// 148 positions sent - or when the queue has emptied, whichever a build gets to.
	drained := func() bool { return feed.Health().Pending == 0 }
	atBarrier := false
	deadline := time.Now().Add(60 * time.Second)
wait:
	for {
		select {
		case <-held:
			atBarrier = true
			break wait
		default:
		}
		if drained() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("neither the barrier nor an empty queue was reached")
		}
		time.Sleep(2 * time.Millisecond)
	}
	distinctAtFinish := len(d.accepted())
	positionsAtFinish := d.positions()
	killfeed.Batches.BatchFinished(serverID, readAt, 189)
	p21Await(t, "the batch report", func() bool {
		return len(logs.lines(map[string]string{"event": "batch_processed", "server_id": fmt.Sprint(serverID)})) > 0 || (!atBarrier && drained())
	})
	reports := logs.lines(map[string]string{"event": "batch_processed", "server_id": fmt.Sprint(serverID)})
	release()
	p21Await(t, "the queue to empty", drained)
	p21Await(t, "the batch report after the queue emptied", func() bool {
		return len(logs.lines(map[string]string{"event": "batch_processed", "server_id": fmt.Sprint(serverID)})) > 0
	})
	if len(reports) == 0 {
		reports = logs.lines(map[string]string{"event": "batch_processed", "server_id": fmt.Sprint(serverID)})
	}

	sends, _ := d.log()
	sizes := make([]int, len(sends))
	for i, s := range sends {
		sizes[i] = len(s.Cards)
	}
	partial := logs.lines(map[string]string{"msg": "the message for this nonce already existed and carries only some of the cards sent; the others stay queued"})
	carried := map[string]int{}
	for _, p := range partial {
		carried[fmt.Sprint(p["carried"])]++
	}
	t.Logf("P21|requests=%d|positions=%d|distinct_cards_accepted=%d|cards_accepted_more_than_once=%d", len(sends), d.positions(), len(d.accepted()), len(d.duplicates()))
	t.Logf("P21|request_sizes=%v", sizes)
	t.Logf("P21|partial_match_lines=%d|by_carried=%v", len(partial), carried)
	t.Logf("P21|at_batch_finish: barrier_reached=%v positions_sent=%d distinct_cards_accepted=%d", atBarrier, positionsAtFinish, distinctAtFinish)
	for _, r := range reports {
		t.Logf("P21|batch_report events=%v cards=%v cards_posted=%v complete=%v", r["events"], r["cards"], r["cards_posted"], r["complete"])
	}

	if dup := d.duplicates(); len(dup) > 0 {
		t.Errorf("%d cards were accepted by Discord more than once (first: %s)", len(dup), dup[0])
	}
	if got := len(d.accepted()); got != 94 {
		t.Errorf("Discord accepted %d distinct cards, want 94", got)
	}
	if want := 4 + 15; len(sends) != want {
		t.Errorf("%d requests, want %d (four single cards, then ninety in fifteen messages of six)", len(sends), want)
	}
	if len(reports) == 0 {
		t.Fatal("no batch report")
	}
	r := reports[0]
	cards, posted := p21Int(r["cards"]), p21Int(r["cards_posted"])
	if cards != 94 {
		t.Errorf("the batch reports %d cards, want 94", cards)
	}
	if posted > cards {
		t.Errorf("the batch reports %d cards posted for %d queued", posted, cards)
	}
	if fmt.Sprint(r["complete"]) == "true" && distinctAtFinish < 94 && atBarrier {
		t.Errorf("the batch was reported complete while Discord held %d of its 94 cards", distinctAtFinish)
	}
}

func p21Int(v any) int {
	f, _ := v.(float64)
	return int(f)
}

// Which of the suspected causes produce "one card credited, sometimes two, the rest sent again"?
// Each row is one way Discord might answer with a card other than the one sent, or one other
// suspected cause; thirty cards waiting together, groups of six. The required result is the same
// for every row: thirty cards, each accepted once, in five requests. On the audited revision the
// rows that fail are the hypotheses that can explain production; the log line of each row says how
// many replies were read as partial and how many cards each was credited with.
func TestP21WhichCauseReproducesThePartialMatches(t *testing.T) {
	type row struct {
		name   string
		store  func(*discordgo.MessageEmbed)
		text   func(n int) string
		hooked bool
		// soloFirst sends the first card alone and loses its reply before the others arrive: the
		// nonce of the first group then already has a message of one card.
		soloFirst bool
	}
	plain := func(n int) string { return fmt.Sprintf("SynthKiller%03d eliminated SynthVictim%03d", n, n) }
	rows := []row{
		{name: "reply text as sent (control row)", text: plain},
		{name: "every card stored with changed text", store: p21StoreEvery, text: plain},
		{name: "custom emoji stored as its name; one card in nine has none", store: p21StoreEmojiFallback, text: p21KillText},
		{name: "spaces at line ends not stored; one card in nine has none", store: p21StoreLineTrim, text: func(n int) string {
			if n%9 == 0 {
				return plain(n) + "\nRange: long"
			}
			return plain(n) + " \nRange: long"
		}},
		{name: "CR LF stored as LF", store: p21StoreLF, text: func(n int) string { return plain(n) + "\r\nRange: long" }},
		{name: "zero-width characters not stored", store: p21StoreNoZeroWidth, text: func(n int) string { return plain(n) + "\n\u200b\nRange: long" }},
		{name: "through the feed identity webhook, text as sent", text: plain, hooked: true},
		{name: "through the feed identity webhook, custom emoji stored as its name", store: p21StoreEmojiFallback, text: p21KillText, hooked: true},
		{name: "first card already posted alone, its reply lost", text: plain, soloFirst: true},
	}
	for _, c := range rows {
		t.Run(c.name, func(t *testing.T) {
			freshLedger(t)
			noCoalesce(t)
			logs := p21CaptureLogs(t)
			d := newP21Discord(t)
			d.store = c.store
			ch := d.channel(t, "p21-h")
			if c.hooked {
				d.addHook(ch, feedWebhookName, p21BotID)
			}
			if c.soloFirst {
				d.script = func(s p21Send) p21Action {
					if s.N == 1 {
						return p21Action{Accept: true, LoseReply: true}
					}
					return p21Action{}
				}
			}
			feed := p21Feed(t, d, ch, FeedModeImmediate, 200, c.hooked)
			feed.SetMaxCardsPerMessage(6)
			ids := p21IDs("h", 1, 30)
			wantSends := 5
			if c.soloFirst {
				// Card 1 alone (reply lost), its in-call retries, then the groups.
				stop := p21Run(t, feed)
				feed.EnqueueDetected(p21Card(ids[0], c.text(1)), time.Now())
				p21Await(t, "the first card to have been tried", func() bool { return d.sendCount() >= 1 })
				for n := 2; n <= 30; n++ {
					feed.EnqueueDetected(p21Card(ids[n-1], c.text(n)), time.Now())
				}
				p21Await(t, "the queue to empty", func() bool { return feed.Health().Pending == 0 })
				stop()
				wantSends = 0 // not compared: how the retries group is the feed's own business
			} else {
				for n := 1; n <= 30; n++ {
					feed.EnqueueDetected(p21Card(ids[n-1], c.text(n)), time.Now())
				}
				stop := p21Run(t, feed)
				p21Await(t, "the queue to empty", func() bool { return feed.Health().Pending == 0 })
				stop()
			}
			partial := logs.lines(map[string]string{"msg": "the message for this nonce already existed and carries only some of the cards sent; the others stay queued"})
			carried := map[string]int{}
			for _, p := range partial {
				carried[fmt.Sprint(p["carried"])]++
			}
			sends, _ := d.log()
			t.Logf("P21H|%s|requests=%d|positions=%d|distinct=%d|accepted_more_than_once=%d|partial_replies=%d|credited=%v",
				c.name, len(sends), d.positions(), len(d.accepted()), len(d.duplicates()), len(partial), carried)
			if dup := d.duplicates(); len(dup) > 0 {
				t.Errorf("%d cards accepted more than once (first: %s)", len(dup), dup[0])
			}
			if got := len(d.accepted()); got != 30 {
				t.Errorf("%d distinct cards accepted, want 30", got)
			}
			if wantSends > 0 && len(sends) != wantSends {
				t.Errorf("%d requests, want %d", len(sends), wantSends)
			}
		})
	}
}

// The request the feed serialises is the request Discord receives, and the reply the feed decodes
// is the reply Discord wrote: text with line endings, Unicode, markup, optional parts left out
// and field order all survive the trip unchanged when Discord stores them unchanged. (So the
// feed's own serialization is not what changed the text in production.)
func TestP21SerializationRoundTripKeepsCardText(t *testing.T) {
	freshLedger(t)
	noCoalesce(t)
	d := newP21Discord(t)
	ch := d.channel(t, "p21-rt")
	cards := []*discordgo.MessageEmbed{
		p21Card("rt1", "plain"),
		p21Card("rt2", "line one\nline two\n\nline four"),
		p21Card("rt3", "caf\u00e9 \u00fcber \u65e5\u672c\u8a9e \U0001F480 <:skull:112233445566778899> <a:fire:998877665544332211> <t:1798243200:R>"),
		p21Card("rt4", "a < b & c > d \"quoted\" 'single' \\ back\\slash **bold** __u__ `code` ||spoiler||"),
		p21Card("rt5", "  leading and trailing spaces  "),
		p21Card("rt6", "tab\there\u200bzero\u00a0nbsp"),
		{URL: p21CardURL + "rt7", Description: "no title, no fields, no footer"},
		{URL: p21CardURL + "rt8", Title: "author and footer", Author: &discordgo.MessageEmbedAuthor{Name: "Synthetic Author"}, Footer: &discordgo.MessageEmbedFooter{Text: "Synthetic Footer"},
			Fields: []*discordgo.MessageEmbedField{{Name: "b", Value: "2"}, {Name: "a", Value: "1"}}},
	}
	feed := p21Feed(t, d, ch, FeedModeImmediate, 50, false)
	feed.SetMaxCardsPerMessage(4)
	for _, c := range cards {
		feed.EnqueueDetected(c, time.Now())
	}
	stop := p21Run(t, feed)
	p21Await(t, "the queue to empty", func() bool { return feed.Health().Pending == 0 })
	stop()
	sends, msgs := d.log()
	if len(sends) != 2 || len(msgs) != 2 {
		t.Fatalf("%d requests, %d messages, want 2 and 2", len(sends), len(msgs))
	}
	k := 0
	for _, s := range sends {
		for i := range s.Embeds {
			if got, want := cardText(&s.Embeds[i]), cardText(cards[k]); got != want {
				t.Errorf("card %d: the text Discord received differs from the text queued", k+1)
			}
			if got, want := len(s.Embeds[i].Fields), len(cards[k].Fields); got != want {
				t.Errorf("card %d: %d fields received, %d queued", k+1, got, want)
			}
			k++
		}
	}
	if dup := d.duplicates(); len(dup) > 0 || len(d.accepted()) != len(cards) {
		t.Fatalf("accepted %d distinct cards (%d more than once), want %d once each", len(d.accepted()), len(dup), len(cards))
	}
}
