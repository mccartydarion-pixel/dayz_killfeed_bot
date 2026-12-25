package discord

import (
	"encoding/csv"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// One synthetic event per row, followed from its card to the card's final (or current)
// disposition on the fake channel. Every row is checked; with P2_RECONCILIATION_CSV set the rows
// are also written there (the phase 2 evidence file DELIVERY_RECONCILIATION.csv is this output).
type p2ReconRow struct {
	scenario, mode, event, card, sender string
	botRequests, hookRequests, reads    int
	recovery, disposition               string
	visible                             int
	visibleAuthor                       string
	foreignVisible, foreignDeleted      int
	cleanup                             string
}

var p2ReconHeader = []string{"scenario", "delivery_mode", "event_id", "card_id", "route", "channel", "intended_sender",
	"bot_requests", "webhook_requests", "channel_reads", "recovery", "disposition", "times_visible", "visible_written_by",
	"foreign_identical_messages_visible", "foreign_messages_deleted", "cleanup_decision"}

func (r p2ReconRow) record() []string {
	return []string{r.scenario, r.mode, r.event, r.card, "KILLFEED", p2Channel, r.sender, strconv.Itoa(r.botRequests), strconv.Itoa(r.hookRequests),
		strconv.Itoa(r.reads), r.recovery, r.disposition, strconv.Itoa(r.visible), r.visibleAuthor, strconv.Itoa(r.foreignVisible),
		strconv.Itoa(r.foreignDeleted), r.cleanup}
}

// p2Observe counts what the channel holds of one card: ours and other senders'.
func p2Observe(d *p2Discord, title string) (ours int, author string, foreign, foreignDeleted int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, m := range d.msgs {
		for _, t := range m.titles {
			if t != title {
				continue
			}
			own := m.author == p2Self || strings.HasPrefix(m.author, "hook-own")
			switch {
			case own && !m.deleted:
				ours++
				author = m.author
			case !own && m.deleted:
				foreignDeleted++
			case !own:
				foreign++
			}
		}
	}
	return
}

func TestP2DeliveryReconciliation(t *testing.T) {
	var rows []p2ReconRow
	lostOnce := func(first p2Verdict) func(int) p2Verdict {
		return func(n int) p2Verdict {
			if n == 1 {
				return first
			}
			return p2Timeout
		}
	}
	type scenario struct {
		name     string
		identity bool
		run      func(t *testing.T, d *p2Discord, f *RotatingFeed, j *memJournal) (recovery, disposition, cleanup string)
		want     p2ReconRow // visible, visibleAuthor, foreignVisible checked; foreignDeleted must be 0 always
	}
	forget := func(d *p2Discord) {
		d.set(func() { d.botScript, d.hookScript = nil, nil; d.byNonce = map[string]*p2Msg{} })
	}
	scenarios := []scenario{
		{name: "sent and answered", run: func(t *testing.T, d *p2Discord, f *RotatingFeed, _ *memJournal) (string, string, string) {
			p2Queue(f, 1, 1)
			p2Pass(f)
			return "none needed", "POSTED", "kept in the feed's window"
		}, want: p2ReconRow{visible: 1, visibleAuthor: p2Self}},
		{name: "sent through the feed identity and answered", identity: true, run: func(t *testing.T, d *p2Discord, f *RotatingFeed, _ *memJournal) (string, string, string) {
			p2Queue(f, 1, 1)
			p2Pass(f)
			return "none needed", "POSTED", "kept in the feed's window"
		}, want: p2ReconRow{visible: 1, visibleAuthor: "hook-own-1"}},
		{name: "accepted, reply lost, found by the look", run: func(t *testing.T, d *p2Discord, f *RotatingFeed, _ *memJournal) (string, string, string) {
			d.botScript = lostOnce(p2LostReply)
			p2Queue(f, 1, 1)
			p2Pass(f)
			forget(d)
			p2Pass(f)
			return "found in the channel, recorded, not sent again", "POSTED (reconciled)", "kept in the feed's window"
		}, want: p2ReconRow{visible: 1, visibleAuthor: p2Self}},
		{name: "webhook accepted, reply lost, found by the look", identity: true, run: func(t *testing.T, d *p2Discord, f *RotatingFeed, _ *memJournal) (string, string, string) {
			d.hookScript = lostOnce(p2LostReply)
			p2Queue(f, 1, 1)
			p2Pass(f)
			forget(d)
			p2Pass(f)
			return "found in the channel as our webhook's message; no bot send", "POSTED (reconciled)", "kept in the feed's window"
		}, want: p2ReconRow{visible: 1, visibleAuthor: "hook-own-1"}},
		{name: "never arrived, looked for, then sent", run: func(t *testing.T, d *p2Discord, f *RotatingFeed, _ *memJournal) (string, string, string) {
			d.botScript = lostOnce(p2Timeout)
			p2Queue(f, 1, 1)
			p2Pass(f)
			forget(d)
			p2Pass(f)
			return "looked for, absent, sent once", "POSTED", "kept in the feed's window"
		}, want: p2ReconRow{visible: 1, visibleAuthor: p2Self}},
		{name: "webhook refused (404), bot posts once", identity: true, run: func(t *testing.T, d *p2Discord, f *RotatingFeed, _ *memJournal) (string, string, string) {
			d.hookScript = func(int) p2Verdict { return p2Gone }
			p2Queue(f, 1, 1)
			p2Pass(f)
			return "definite refusal: fallback to the bot", "POSTED", "kept in the feed's window"
		}, want: p2ReconRow{visible: 1, visibleAuthor: p2Self}},
		{name: "another bot posted the identical card", run: func(t *testing.T, d *p2Discord, f *RotatingFeed, _ *memJournal) (string, string, string) {
			d.botScript = func(n int) p2Verdict {
				if n <= 3 {
					return p2Timeout
				}
				return p2OK
			}
			p2Queue(f, 1, 1)
			p2Pass(f)
			d.seed("bot-other", "", false, p2Card(1).Title)
			p2Pass(f)
			f.expireImmediate(time.Now().Add(2 * time.Hour))
			return "the other bot's message is not proof; ours is sent", "POSTED, then expired from the window", "our message deleted at expiry; the other bot's left alone"
		}, want: p2ReconRow{visible: 0, foreignVisible: 1}},
		{name: "a person posted the identical card", run: func(t *testing.T, d *p2Discord, f *RotatingFeed, _ *memJournal) (string, string, string) {
			d.botScript = func(n int) p2Verdict {
				if n <= 3 {
					return p2Timeout
				}
				return p2OK
			}
			p2Queue(f, 1, 1)
			p2Pass(f)
			d.seed("user-1", "", true, p2Card(1).Title)
			p2Pass(f)
			return "the person's message is not proof; ours is sent", "POSTED", "the person's message left alone"
		}, want: p2ReconRow{visible: 1, visibleAuthor: p2Self, foreignVisible: 1}},
		{name: "a foreign webhook with our webhook's name posted the identical card", identity: true, run: func(t *testing.T, d *p2Discord, f *RotatingFeed, _ *memJournal) (string, string, string) {
			d.hooks = []*discordgo.Webhook{{ID: "hook-foreign", Token: "x", Name: feedWebhookName, ChannelID: p2Channel, User: &discordgo.User{ID: "user-1"}}}
			d.hookScript = lostOnce(p2Timeout)
			p2Queue(f, 1, 1)
			p2Pass(f)
			d.seed("hook-foreign", "hook-foreign", false, p2Card(1).Title)
			forget(d)
			p2Pass(f)
			return "foreign webhook neither used nor taken as proof; ours is sent", "POSTED", "the foreign webhook's message left alone"
		}, want: p2ReconRow{visible: 1, visibleAuthor: "hook-own-1", foreignVisible: 1}},
		{name: "accepted, reply lost, history denied, access returns", run: func(t *testing.T, d *p2Discord, f *RotatingFeed, _ *memJournal) (string, string, string) {
			d.botScript = lostOnce(p2LostReply)
			p2Queue(f, 1, 1)
			p2Pass(f)
			forget(d)
			d.set(func() { d.historyErr = restErr(403, discordCodeMissingAccess, "") })
			p2Pass(f)
			p2Pass(f)
			if h := f.Health(); h.Held != 1 {
				t.Fatalf("want the card held: %+v", h)
			}
			d.set(func() { d.historyErr = nil })
			p2Pass(f)
			return "held (HISTORY_DENIED), not sent again; found when the channel could be read", "POSTED (reconciled)", "kept in the feed's window"
		}, want: p2ReconRow{visible: 1, visibleAuthor: p2Self}},
		{name: "never arrived, history denied, access returns", run: func(t *testing.T, d *p2Discord, f *RotatingFeed, _ *memJournal) (string, string, string) {
			d.botScript = lostOnce(p2Timeout)
			p2Queue(f, 1, 1)
			p2Pass(f)
			forget(d)
			d.set(func() { d.historyErr = restErr(403, discordCodeMissingAccess, "") })
			p2Pass(f)
			d.set(func() { d.historyErr = nil })
			p2Pass(f)
			return "held (HISTORY_DENIED); read when access returned, absent, sent once", "POSTED", "kept in the feed's window"
		}, want: p2ReconRow{visible: 1, visibleAuthor: p2Self}},
		{name: "accepted, reply lost, history never readable", run: func(t *testing.T, d *p2Discord, f *RotatingFeed, _ *memJournal) (string, string, string) {
			p2Hold(t, 0, 0)
			d.botScript = lostOnce(p2LostReply)
			d.historyErr = restErr(403, discordCodeMissingAccess, "")
			p2Queue(f, 1, 1)
			p2Pass(f)
			forget(d)
			p2Pass(f)
			old := feedReplayWindow
			feedReplayWindow = -time.Second
			t.Cleanup(func() { feedReplayWindow = old })
			p2Pass(f)
			return "held, stepped aside, closed at the replay window", "CLOSED: OUTCOME_UNKNOWN (never sent a second time)", "the message Discord kept is not in the feed's window: it stays until removed by hand"
		}, want: p2ReconRow{visible: 1, visibleAuthor: p2Self}},
		{name: "never arrived, history never readable", run: func(t *testing.T, d *p2Discord, f *RotatingFeed, _ *memJournal) (string, string, string) {
			p2Hold(t, 0, 0)
			d.botScript = lostOnce(p2Timeout)
			d.historyErr = restErr(403, discordCodeMissingAccess, "")
			p2Queue(f, 1, 1)
			p2Pass(f)
			forget(d)
			p2Pass(f)
			old := feedReplayWindow
			feedReplayWindow = -time.Second
			t.Cleanup(func() { feedReplayWindow = old })
			p2Pass(f)
			return "held, stepped aside, closed at the replay window", "CLOSED: OUTCOME_UNKNOWN (the card was never shown)", "nothing to clean up"
		}, want: p2ReconRow{visible: 0}},
		{name: "event that makes no card", run: func(t *testing.T, d *p2Discord, f *RotatingFeed, _ *memJournal) (string, string, string) {
			p2Pass(f) // nothing was queued for this event: the pass has nothing to do
			return "none", "NO CARD (by design)", "nothing to clean up"
		}, want: p2ReconRow{visible: 0}},
	}
	for i, sc := range scenarios {
		for _, mode := range []string{FeedModeImmediate, FeedModeRotating} {
			if mode == FeedModeRotating && strings.Contains(sc.name, "another bot") {
				continue // that row ends with the immediate window's expiry
			}
			t.Run(mode+"/"+sc.name, func(t *testing.T) {
				p2Setup(t)
				p2Hold(t, time.Hour, 0)
				d := newP2Discord()
				j := newMemJournal()
				f := p2Feed(t, d, mode, sc.identity, j)
				recovery, disposition, cleanup := sc.run(t, d, f, j)
				ours, author, foreign, foreignDeleted := p2Observe(d, p2Card(1).Title)
				hook, bot, reads := d.counts()
				sender := "bot"
				if sc.identity {
					sender = "feed identity (bot-created webhook)"
				}
				row := p2ReconRow{scenario: sc.name, mode: mode, event: fmt.Sprintf("evt-%02d", i+1), card: p2Card(1).Title, sender: sender,
					botRequests: bot, hookRequests: hook, reads: reads, recovery: recovery, disposition: disposition, visible: ours,
					visibleAuthor: author, foreignVisible: foreign, foreignDeleted: foreignDeleted, cleanup: cleanup}
				if strings.HasPrefix(disposition, "NO CARD") {
					row.card = "(none)"
				}
				if ours != sc.want.visible || author != sc.want.visibleAuthor || foreign != sc.want.foreignVisible {
					t.Fatalf("visible %d by %q, foreign %d; want %d by %q, foreign %d\nrow: %+v", ours, author, foreign, sc.want.visible, sc.want.visibleAuthor, sc.want.foreignVisible, row)
				}
				if ours > 1 {
					t.Fatalf("the card is visible %d times: %+v", ours, row)
				}
				if foreignDeleted != 0 {
					t.Fatalf("a message the feed did not write was deleted: %+v", row)
				}
				rows = append(rows, row)
			})
		}
	}
	path := os.Getenv("P2_RECONCILIATION_CSV")
	if path == "" || t.Failed() {
		return
	}
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	w := csv.NewWriter(out)
	_ = w.Write(p2ReconHeader)
	for _, r := range rows {
		_ = w.Write(r.record())
	}
	w.Flush()
	if err := w.Error(); err != nil {
		t.Fatal(err)
	}
}
