package discord

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
)

// Rows 1 and 2 at the feed: a card proven twice - by the answer to its send and again by a look,
// or by two answers under one nonce - is one delivery. The second proof is counted as a repeat
// confirmation, writes nothing and moves no batch.
func TestP21ConfirmingACardTwiceCountsItOnce(t *testing.T) {
	freshLedger(t)
	tracker := killfeed.NewBatchTracker()
	old := killfeed.Batches
	killfeed.Batches = tracker
	t.Cleanup(func() { killfeed.Batches = old })
	var mu sync.Mutex
	var reports []killfeed.BatchReport
	t.Cleanup(tracker.SetSink(func(r killfeed.BatchReport) { mu.Lock(); reports = append(reports, r); mu.Unlock() }))

	d := newP21Discord(t)
	ch := d.channel(t, "p21-twice")
	j := newMemJournal()
	f := p21Feed(t, d, ch, FeedModeImmediate, 100, false)
	f.SetJournal(j, "feed-twice")
	read := time.Now()
	timing := killfeed.FeedTiming{ServerID: 91, ReadAt: read, ParsedAt: read}
	items := make([]feedItem, 3)
	for i, id := range p21IDs("t", 1, 3) {
		items[i] = feedItem{embed: p21Card(id, p21KillText(i+1)), enqueuedAt: read, nonce: "nonce-" + id, timing: timing}
		tracker.CardIntended(timing, items[i].nonce, read)
	}
	if fresh := f.confirmCards(items[:2], ch, "m1", read); fresh != 2 {
		t.Fatalf("first proof of two cards: %d fresh", fresh)
	}
	// The same two again (another proof of the same message), with the third.
	if fresh := f.confirmCards(items, ch, "m1", read); fresh != 1 {
		t.Fatalf("second proof: %d fresh, want only the third card", fresh)
	}
	if fresh := f.confirmCards(items, ch, "m2", read); fresh != 0 {
		t.Fatalf("third proof: %d fresh, want none", fresh)
	}
	tracker.BatchFinished(91, read, 3)
	r := p21Route("KILLFEED")
	if r.Delivered != 3 || r.RepeatConfirmations != 5 {
		t.Fatalf("delivered=%d repeat confirmations=%d, want 3 and 5", r.Delivered, r.RepeatConfirmations)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reports) != 1 || reports[0].Cards != 3 || reports[0].Posted != 3 || !reports[0].Complete || reports[0].State != killfeed.BatchFullyDelivered {
		t.Fatalf("batch reports %+v: want one, three cards, three posted", reports)
	}
}

// TestP21WriteDeliveryReconciliation writes S2-DELIVERY_RECONCILIATION.csv (path in
// P21_RECONCILIATION_CSV): one row per synthetic event of a set of deterministic scenarios, with
// what the fake Discord accepted, what the journal holds and the one disposition the card ended
// with. It fails when a row is not what the scenario expects. Nothing in it is production data.
func TestP21WriteDeliveryReconciliation(t *testing.T) {
	path := os.Getenv("P21_RECONCILIATION_CSV")
	if path == "" {
		t.Skip("P21_RECONCILIATION_CSV is not set")
	}
	noCoalesce(t)
	p21FastRetry(t)
	header := []string{"scenario", "synthetic_event", "card", "first_group_request", "group_size", "route", "sender", "requests_carrying_card",
		"fake_accepted_times", "fake_message", "recovery", "disposition", "cleanup", "batch_state", "expected", "ok",
		"expected_game_effect", "actual_game_effect"}
	var rows [][]string
	const game = "one stored event; none from delivery"
	const gameActual = "not measured here: the feed writes no game state (events are stored before a card exists; see killfeed tests)"

	type scenario struct {
		name    string
		hooked  bool
		max     int
		ids     []string
		events  int // events of the read, cards included
		script  func(p21Send) p21Action
		store   func(*discordgo.MessageEmbed)
		expect  func(id string) string
		recover string
	}
	rejected := func(s p21Send) p21Action {
		for _, c := range s.Cards {
			if c == "x003" {
				return p21Action{Status: 400, Code: 50035}
			}
		}
		return p21Action{}
	}
	firstOnly := func(a p21Action) func(p21Send) p21Action {
		return func(s p21Send) p21Action {
			if s.N == 1 {
				return a
			}
			return p21Action{}
		}
	}
	delivered := func(string) string { return "DELIVERED" }
	scenarios := []scenario{
		{name: "burst of 94, groups of six, text altered", max: 6, ids: p21IDs("b", 1, 94), events: 189, store: p21StoreEmojiFallback, expect: delivered},
		{name: "32 cards, groups of six, text altered", max: 6, ids: p21IDs("c", 1, 32), events: 32, store: p21StoreEvery, expect: delivered},
		{name: "single card", max: 6, ids: p21IDs("s", 1, 1), events: 1, expect: delivered},
		{name: "through the feed identity webhook", hooked: true, max: 6, ids: p21IDs("h", 1, 7), events: 7, store: p21StoreEmojiFallback, expect: delivered},
		{name: "response lost after acceptance", max: 6, ids: p21IDs("l", 1, 6), events: 6, script: firstOnly(p21Action{Accept: true, LoseReply: true}), store: p21StoreEvery,
			expect: delivered, recover: "same attempt sent again under its nonce; Discord returned the message"},
		{name: "server error after acceptance", max: 6, ids: p21IDs("e", 1, 6), events: 6, script: firstOnly(p21Action{Status: 503, Accept: true}), store: p21StoreEvery,
			expect: delivered, recover: "same attempt sent again under its nonce; Discord returned the message"},
		{name: "rate limited", max: 6, ids: p21IDs("r", 1, 6), events: 6, script: firstOnly(p21Action{Status: 429, RetryAfter: 0.05}),
			expect: delivered, recover: "waited Retry-After; same attempt sent again"},
		{name: "reply without cards", max: 6, ids: p21IDs("n", 1, 3), events: 3, script: firstOnly(p21Action{NoEmbeds: true}), store: p21StoreEvery,
			expect: delivered, recover: "answer proved nothing (REPLY_NO_EMBEDS); same attempt sent again"},
		{name: "one card rejected by Discord", max: 6, ids: p21IDs("x", 1, 4), events: 9, script: rejected,
			expect: func(id string) string {
				if id == "x003" {
					return "CLOSED:" + dropRejected
				}
				return "DELIVERED"
			}, recover: "group refused; cards tried one by one"},
		{name: "read with no eligible card", max: 6, events: 3, expect: delivered},
	}
	for n, sc := range scenarios {
		freshLedger(t)
		tracker := killfeed.NewBatchTracker()
		old := killfeed.Batches
		killfeed.Batches = tracker
		var mu sync.Mutex
		var reports []killfeed.BatchReport
		restore := tracker.SetSink(func(r killfeed.BatchReport) { mu.Lock(); reports = append(reports, r); mu.Unlock() })
		d := newP21Discord(t)
		d.store, d.script = sc.store, sc.script
		ch := d.channel(t, fmt.Sprintf("p21-recon-%d", n))
		if sc.hooked {
			d.addHook(ch, feedWebhookName, p21BotID)
		}
		j := newMemJournal()
		key := fmt.Sprintf("feed-recon-%d", n)
		f := p21Feed(t, d, ch, FeedModeImmediate, 200, sc.hooked)
		f.SetJournal(j, key)
		f.SetMaxCardsPerMessage(sc.max)
		read := time.Now()
		server := int64(1000 + n)
		for i, id := range sc.ids {
			f.EnqueueTimed(p21Card(id, p21KillText(i+1)), killfeed.FeedTiming{ServerID: server, ReadAt: read, ParsedAt: read})
		}
		tracker.BatchFinished(server, read, sc.events)
		stop := p21Run(t, f)
		p21Await(t, sc.name+": the batch to reach a final state", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(reports) == 1 && f.Health().Pending == 0
		})
		stop()
		restore()
		killfeed.Batches = old
		mu.Lock()
		report := reports[0]
		mu.Unlock()

		sends, msgs := d.log()
		accepted := d.accepted()
		firstReq, size, carrying, via := map[string]int{}, map[string]int{}, map[string]int{}, map[string]string{}
		for _, s := range sends {
			for _, c := range s.Cards {
				carrying[c]++
				if firstReq[c] == 0 {
					firstReq[c], size[c], via[c] = s.N, len(s.Cards), s.Via
				}
			}
		}
		message := map[string]string{}
		for i, m := range msgs {
			for _, c := range m.Cards {
				message[c] = fmt.Sprintf("message-%d", i+1)
			}
		}
		state := map[string]string{}
		j.mu.Lock()
		for _, row := range j.rows[key] {
			var e discordgo.MessageEmbed
			_ = json.Unmarshal(row.card.Embed, &e)
			id := p21CardID(&e)
			switch {
			case row.dropped:
				state[id] = "CLOSED:" + row.reason
			case row.card.MessageID != "":
				state[id] = "DELIVERED"
			default:
				state[id] = "WAITING"
			}
		}
		j.mu.Unlock()
		led := p21Route("KILLFEED")
		reasons := make([]string, 0, 4)
		for reason, count := range led.Reasons() {
			reasons = append(reasons, fmt.Sprintf("%s:%d", reason, count))
		}
		sort.Strings(reasons)
		recovery := sc.recover
		if recovery == "" {
			recovery = "none needed"
		}
		if len(reasons) > 0 {
			recovery += " [" + strings.Join(reasons, " ") + "]"
		}
		batch := fmt.Sprintf("%s cards=%d posted=%d positions=%d", report.State, report.Cards, report.Posted, report.AttemptedPositions)
		for i, id := range sc.ids {
			want := sc.expect(id)
			times := 1
			if want != "DELIVERED" {
				times = 0
			}
			ok := state[id] == want && accepted[id] == times
			if !ok {
				t.Errorf("%s: card %s is %s, accepted %d times; want %s, %d", sc.name, id, state[id], accepted[id], want, times)
			}
			cleanup := "in the window; not due for removal"
			if want != "DELIVERED" {
				cleanup = "nothing to remove"
			}
			rows = append(rows, []string{sc.name, fmt.Sprintf("event-%03d", i+1), id, fmt.Sprint(firstReq[id]), fmt.Sprint(size[id]), "KILLFEED", via[id],
				fmt.Sprint(carrying[id]), fmt.Sprint(accepted[id]), message[id], recovery, state[id], cleanup, batch, want, fmt.Sprint(ok), game, gameActual})
		}
		// The events of the read that made no card: nothing to deliver, nothing owed.
		for i := len(sc.ids); i < sc.events && i < len(sc.ids)+5; i++ {
			rows = append(rows, []string{sc.name, fmt.Sprintf("event-%03d", i+1), "(no card)", "", "", "KILLFEED", "", "0", "0", "", "none needed",
				"NO_CARD_FOR_EVENT", "nothing to remove", batch, "NO_CARD_FOR_EVENT", "true", game, gameActual})
		}
		if more := sc.events - len(sc.ids) - 5; more > 0 {
			rows = append(rows, []string{sc.name, fmt.Sprintf("(%d more events without a card)", more), "(no card)", "", "", "KILLFEED", "", "0", "0", "", "none needed",
				"NO_CARD_FOR_EVENT", "nothing to remove", batch, "NO_CARD_FOR_EVENT", "true", game, gameActual})
		}
		wantCards := len(sc.ids)
		if report.Cards != wantCards || report.Events != sc.events || len(d.duplicates()) != 0 {
			t.Errorf("%s: batch %+v, duplicates %v", sc.name, report, d.duplicates())
		}
	}
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := csv.NewWriter(out)
	_ = w.Write(header)
	_ = w.WriteAll(rows)
	w.Flush()
	if err := out.Close(); err != nil || w.Error() != nil {
		t.Fatal(err, w.Error())
	}
	t.Logf("P21|reconciliation rows=%d scenarios=%d", len(rows), len(scenarios))
}
