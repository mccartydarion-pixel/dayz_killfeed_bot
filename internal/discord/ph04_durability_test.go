package discord

// Production hardening PH04: the durability gap, in both delivery modes. Every card has a
// durable intent before its event is answered; the row follows the card to its end; a restart
// recovers what was waiting and nothing else. The tests run the real feed and persistence queue
// on the B09 rig (fake store, fake Discord, fake journal with the repository's semantics); the
// same paths run against PostgreSQL with a killed child process in
// feed_journal_crash_integration_test.go.

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// ph04Rows is the journal rows of a feed by card title: "waiting", "shown" or the drop reason.
func ph04Rows(w *b09World, key string) map[string]string {
	out := map[string]string{}
	w.journal.mu.Lock()
	defer w.journal.mu.Unlock()
	for _, r := range w.journal.rows[key] {
		var e struct{ Title string }
		if json.Unmarshal(r.card.Embed, &e) != nil {
			out["?"+r.card.Nonce] = r.reason
			continue
		}
		switch {
		case r.dropped:
			out[e.Title] = r.reason
		case r.removed:
			out[e.Title] = "removed"
		case r.card.MessageID != "":
			out[e.Title] = "shown"
		default:
			out[e.Title] = "waiting"
		}
	}
	return out
}

func ph04Count(rows map[string]string, state string) (n int) {
	for _, s := range rows {
		if s == state {
			n++
		}
	}
	return n
}

// An event is not answered before its card's intent has committed - in rotating mode too, where
// the card will not be sent for minutes.
func TestPH04EventIsAnsweredOnlyAfterItsCardIsRecorded(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		w := newB09World()
		p := w.start(t, mode, 50)
		p.acceptAll(1, 1) // the feed is running and has read its journal
		gate := make(chan struct{})
		w.mu.Lock()
		w.recordGate = gate
		w.mu.Unlock()
		accepted := make(chan error, 1)
		go func() { accepted <- p.accept(b09ID(2)) }()
		b09Recv(t, "the intent write to begin", w.recordHeld)
		select {
		case err := <-accepted:
			t.Fatalf("the event was answered (%v) while its card's intent was still being written", err)
		case <-time.After(50 * time.Millisecond):
		}
		w.mu.Lock()
		w.recordGate = nil
		w.mu.Unlock()
		close(gate)
		if err := b09Recv(t, "the event's answer", accepted); err != nil {
			t.Fatal(err)
		}
		if got := ph04Rows(w, p.key)[b09ID(2)]; got != "waiting" && got != "shown" {
			t.Fatalf("after the answer the card must be recorded, row = %q", got)
		}
		if h := p.feed.Health(); h.MemoryOnly != 0 || h.Journal != FeedJournalOK {
			t.Fatalf("health = %+v", h)
		}
	})
}

// The journal is down. Cards keep flowing from memory - explicitly: counted, shown as
// memory-only, the journal FAILING - and the events' producer is not made to wait for every
// card. When the journal is back the feed records what it holds, in order, and a forced stop
// after that loses nothing.
func TestPH04JournalOutageIsExplicitAndRecovers(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	p := w.start(t, FeedModeRotating, 50)
	p.acceptAll(1, 1)
	w.journal.mu.Lock()
	w.journal.failAll = true
	w.journal.mu.Unlock()
	began := time.Now()
	p.acceptAll(2, 6)
	if took := time.Since(began); took > time.Second {
		t.Fatalf("five events took %v with the journal down: the producer must not wait per card", took)
	}
	h := p.feed.Health()
	r := hwRecord(hwServer{ID: b09Server})
	if h.Pending != 6 || h.MemoryOnly != 5 || h.Journal != FeedJournalFailing || r.JournalFailures != 1 || r.Journaled != 1 {
		t.Fatalf("health %+v, journal failures %d (one attempt, then the pause), journaled %d", h, r.JournalFailures, r.Journaled)
	}
	// The journal returns. The feed's next pass records the five, in their order.
	w.journal.mu.Lock()
	w.journal.failAll = false
	w.journal.mu.Unlock()
	p.feed.journalPending()
	if h := p.feed.Health(); h.MemoryOnly != 0 || h.Journal != FeedJournalOK {
		t.Fatalf("after the journal returned: %+v", h)
	}
	w.journal.mu.Lock()
	var order []string
	for _, row := range w.journal.rows[p.key] {
		var e struct{ Title string }
		_ = json.Unmarshal(row.card.Embed, &e)
		order = append(order, e.Title)
	}
	w.journal.mu.Unlock()
	if fmt.Sprint(order) != fmt.Sprint(b09IDs(1, 6)) {
		t.Fatalf("journal order = %v", order)
	}
	p.kill()
	p2 := w.start(t, FeedModeRotating, 50)
	p2.stop()
	o := w.reconcile(p.channel, p.key, b09Ledger())
	b09WantClean(t, o)
	if len(o.Posted) != 6 {
		t.Fatalf("all six must be recovered: %s", o)
	}
}

// The display limit is final. 120 cards in one rotating cycle: the newest 50 are shown, the 70
// others are closed in the journal as hidden - and no restart, in either mode, shows them.
func TestPH04HiddenCardsAreNeverShownLater(t *testing.T) {
	for _, next := range []string{FeedModeRotating, FeedModeImmediate} {
		t.Run("then "+next, func(t *testing.T) {
			b09Setup(t)
			w := newB09World()
			p := w.start(t, FeedModeRotating, 50)
			p.acceptAll(1, 120)
			p.feed.flush() // the cycle
			rows := ph04Rows(w, p.key)
			if ph04Count(rows, "shown") != 50 || ph04Count(rows, dropHiddenByDisplayCap) != 70 || len(rows) != 120 {
				t.Fatalf("after the cycle: %d shown, %d hidden of %d rows", ph04Count(rows, "shown"), ph04Count(rows, dropHiddenByDisplayCap), len(rows))
			}
			if got := w.visible(p.channel); fmt.Sprint(got) != fmt.Sprint(b09IDs(71, 120)) {
				t.Fatalf("visible = %d cards, want the newest 50", len(got))
			}
			p.kill() // forced stop right after the cycle
			sends := w.sendCount()
			p2 := w.start(t, next, 50)
			p2.acceptAll(121, 121)
			if next == FeedModeImmediate {
				b09Await(t, "the new card", func() bool { return len(w.visible(p.channel)) > 0 && w.sendCount() == sends+1 })
			}
			p2.stop()
			if got := w.sendCount() - sends; got != 1 {
				t.Fatalf("the next process sent %d requests, want 1 (its own card): nothing hidden may be shown", got)
			}
			w.mu.Lock()
			for _, post := range w.posts {
				for _, title := range post.titles {
					var n int
					fmt.Sscanf(title, "ev-%d", &n)
					if n >= 1 && n <= 70 {
						w.mu.Unlock()
						t.Fatalf("%s was hidden by the display limit and is in the channel", title)
					}
				}
			}
			w.mu.Unlock()
			o := w.reconcile(p.channel, p.key, b09Ledger())
			b09WantClean(t, o)
			if len(o.Posted) != 51 || o.Hidden != 70 {
				t.Fatalf("want 51 posted and 70 hidden: %s", o)
			}
		})
	}
}

// A cycle with no channel drops its cards as unrouted - counted, closed in the journal - and a
// route assigned later does not bring them back as if they were live.
func TestPH04UnroutedCardsAreClosedNotReplayed(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	p := w.startServer(t, FeedModeRotating, 50, b09Server, "")
	p.acceptAll(1, 4)
	p.feed.flush()
	rows := ph04Rows(w, p.key)
	if ph04Count(rows, dropUnrouted) != 4 {
		t.Fatalf("rows = %v", rows)
	}
	p.kill()
	p2 := w.startServer(t, FeedModeRotating, 50, b09Server, "chan-now-routed")
	p2.stop()
	if w.sendCount() != 0 {
		t.Fatalf("%d requests: cards of a cycle that had no channel must not be posted later", w.sendCount())
	}
	if r := hwRecord(hwServer{ID: b09Server}); r.Unrouted != 4 || r.Replayed != 0 {
		t.Fatalf("unrouted %d replayed %d", r.Unrouted, r.Replayed)
	}
}

// One failure does not repost a batch. A cycle posts two cards and the third request gets no
// answer; the process is killed. The next start sends only what was not confirmed.
func TestPH04RestartDoesNotRepostConfirmedCards(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	w.script = func(n int, _ string, _ []string) b09Verdict {
		if n >= 3 {
			return b09Verdict{kind: b09Timeout}
		}
		return b09Verdict{}
	}
	p := w.start(t, FeedModeRotating, 50)
	p.acceptAll(1, 5)
	p.feed.flush()
	rows := ph04Rows(w, p.key)
	if ph04Count(rows, "shown") != 2 || ph04Count(rows, "waiting") != 3 {
		t.Fatalf("after the failed cycle: %v", rows)
	}
	p.kill()
	w.mu.Lock()
	w.script = nil
	sends := w.sends
	w.mu.Unlock()
	p2 := w.start(t, FeedModeRotating, 50)
	p2.stop()
	if got := w.sendCount() - sends; got != 3 {
		t.Fatalf("the next start sent %d requests, want 3: confirmed cards are not posted again", got)
	}
	o := w.reconcile(p.channel, p.key, b09Ledger())
	b09WantClean(t, o)
	if len(o.Posted) != 5 {
		t.Fatalf("want five posted, each once: %s", o)
	}
	// The two cards of the old batch were taken back and replaced by the new cycle, as a
	// rotating feed does; the three are what is shown.
	if got := w.visible(p.channel); fmt.Sprint(got) != fmt.Sprint(b09IDs(3, 5)) {
		t.Fatalf("visible = %v, want the new batch", got)
	}
}

// A rotating feed takes the batch its predecessor left showing back as its own: it stays until
// the next cycle and is removed by it. A batch older than one interval is removed at the start.
func TestPH04RotatingRestartTakesItsBatchBack(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	p := w.start(t, FeedModeRotating, 50)
	p.acceptAll(1, 3)
	p.feed.flush()
	p.kill()

	p2 := w.start(t, FeedModeRotating, 50)
	b09Await(t, "the batch to be taken back", func() bool { return p2.feed.Health().Shown == 3 })
	if got := w.visible(p.channel); len(got) != 3 {
		t.Fatalf("the batch must stay visible until the next cycle: %v", got)
	}
	p2.acceptAll(4, 4)
	p2.feed.flush()
	if got := w.visible(p.channel); fmt.Sprint(got) != fmt.Sprint(b09IDs(4, 4)) {
		t.Fatalf("after the next cycle visible = %v, want only the new card", got)
	}
	rows := ph04Rows(w, p.key)
	if ph04Count(rows, "removed") != 3 || rows[b09ID(4)] != "shown" {
		t.Fatalf("rows = %v", rows)
	}
	p2.kill()

	// A batch older than the interval is not "current" any more.
	w.journal.mu.Lock()
	for _, r := range w.journal.rows[p.key] {
		r.card.PostedAt = time.Now().Add(-2 * time.Hour)
	}
	w.journal.mu.Unlock()
	p3 := w.start(t, FeedModeRotating, 50)
	b09Await(t, "the stale batch to be removed at the start", func() bool { return len(w.visible(p.channel)) == 0 })
	p3.stop()
	b09WantClean(t, w.reconcile(p.channel, p.key, b09Ledger()))
}

// The stale replay policy holds in rotating mode: a card that waited longer than the replay
// window is not posted as if it were live; it is closed, counted and never sent.
func TestPH04RotatingRestartExpiresOldWaitingCards(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	p := w.start(t, FeedModeRotating, 50)
	p.acceptAll(1, 3)
	p.kill()
	oldWindow := feedReplayWindow
	feedReplayWindow = -time.Second
	t.Cleanup(func() { feedReplayWindow = oldWindow })
	p2 := w.start(t, FeedModeRotating, 50)
	p2.stop()
	o := w.reconcile(p.channel, p.key, b09Ledger())
	b09WantClean(t, o)
	r := hwRecord(hwServer{ID: b09Server})
	if len(o.Expired) != 3 || w.sendCount() != 0 || r.Expired != 3 || r.Dropped != 3 {
		t.Fatalf("want 3 expired, nothing sent: %s (%d requests, expired %d, dropped %d)", o, w.sendCount(), r.Expired, r.Dropped)
	}
}

// A row that cannot be read back is closed as unreadable and counted; the cards around it are
// replayed.
func TestPH04UnreadableCardIsClosedAndTheRestReplayed(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		w := newB09World()
		w.script = func(int, string, []string) b09Verdict { return b09Verdict{kind: b09Timeout} }
		p := w.start(t, mode, 50)
		p.acceptAll(1, 3)
		p.kill()
		w.journal.mu.Lock()
		w.journal.rows[p.key][1].card.Embed = []byte(`{"title": 7`)
		w.journal.mu.Unlock()
		w.mu.Lock()
		w.script = nil
		w.mu.Unlock()
		p2 := w.start(t, mode, 50)
		if mode == FeedModeImmediate {
			b09Await(t, "the two readable cards", func() bool { return len(w.visible(p.channel)) == 2 })
		}
		p2.stop()
		if got := w.visible(p.channel); fmt.Sprint(got) != fmt.Sprint([]string{b09ID(1), b09ID(3)}) {
			t.Fatalf("visible = %v", got)
		}
		w.journal.mu.Lock()
		reason := w.journal.rows[p.key][1].reason
		w.journal.mu.Unlock()
		if r := hwRecord(hwServer{ID: b09Server}); reason != dropUnreadable || r.Dropped != 1 || r.Replayed != 2 {
			t.Fatalf("reason %q, dropped %d, replayed %d", reason, r.Dropped, r.Replayed)
		}
	})
}

// Mode changes keep what was waiting, in order, and keep each mode's own rule: a rotating feed's
// waiting cards go out at once under an immediate feed; an immediate feed's waiting cards go out
// with a rotating feed's cycle, under its display limit.
func TestPH04WaitingCardsCrossAModeChange(t *testing.T) {
	down := func(int, string, []string) b09Verdict { return b09Verdict{kind: b09Timeout} }
	t.Run("rotating to immediate", func(t *testing.T) {
		b09Setup(t)
		w := newB09World()
		w.script = down
		p := w.start(t, FeedModeRotating, 50)
		p.acceptAll(1, 10)
		p.stop() // Discord is down through the stop: the ten wait
		w.mu.Lock()
		w.script = nil
		w.mu.Unlock()
		p2 := w.start(t, FeedModeImmediate, 50)
		b09Await(t, "the ten cards, without waiting for a cycle", func() bool { return len(w.visible(p.channel)) == 10 })
		p2.stop()
		if got := w.visible(p.channel); fmt.Sprint(got) != fmt.Sprint(b09IDs(1, 10)) {
			t.Fatalf("order after the change: %v", got)
		}
		b09WantClean(t, w.reconcile(p.channel, p.key, b09Ledger()))
	})
	t.Run("immediate to rotating", func(t *testing.T) {
		b09Setup(t)
		w := newB09World()
		w.script = down
		p := w.start(t, FeedModeImmediate, 5)
		p.acceptAll(1, 8)
		b09Await(t, "the first failed pass", func() bool { return w.sendCount() >= 3 })
		p.stop()
		w.mu.Lock()
		w.script = nil
		sends := w.sends
		w.mu.Unlock()
		p2 := w.start(t, FeedModeRotating, 5)
		time.Sleep(50 * time.Millisecond)
		if w.sendCount() != sends {
			t.Fatal("a rotating feed must not post restored cards before its cycle")
		}
		p2.feed.flush()
		// The rotating rule: the newest 5 of the cycle are shown, the other 3 hidden - and closed.
		if got := w.visible(p.channel); fmt.Sprint(got) != fmt.Sprint(b09IDs(4, 8)) {
			t.Fatalf("visible = %v, want the newest five", got)
		}
		rows := ph04Rows(w, p.key)
		if ph04Count(rows, dropHiddenByDisplayCap) != 3 || ph04Count(rows, "shown") != 5 {
			t.Fatalf("rows = %v", rows)
		}
		p2.stop()
		o := w.reconcile(p.channel, p.key, b09Ledger())
		b09WantClean(t, o)
		if len(o.Posted) != 5 || o.Hidden != 3 {
			t.Fatalf("want 5 posted, 3 hidden: %s", o)
		}
	})
}

// Two processes on one feed, without help from any lock. The new one restores the cards the old
// one still holds; the old one posts them; the new one then looks at the journal again before
// sending and sends nothing. (Were it to send, the card's nonce would still protect it for as
// long as Discord keeps a nonce.)
func TestPH04OverlappingProcessesDoNotBothSend(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		w := newB09World()
		w.script = func(int, string, []string) b09Verdict { return b09Verdict{kind: b09Timeout} }
		old := w.start(t, mode, 50)
		old.acceptAll(1, 4)
		quiet := func() int {
			// Both feeds retry on an hour's timer here: once the count stops moving, it has stopped.
			for last := -1; ; {
				n := w.sendCount()
				if n == last {
					return n
				}
				last = n
				time.Sleep(60 * time.Millisecond)
			}
		}
		before := 0
		if mode == FeedModeImmediate {
			b09Await(t, "the old process's failed pass", func() bool { return w.sendCount() >= 3 })
			before = quiet()
		}
		// The new process starts while the old one is alive, and holds the same four cards.
		// Discord is still down, so its first pass fails too and it waits for its retry.
		newer := w.start(t, mode, 50)
		b09Await(t, "the new process to restore the four", func() bool { return newer.feed.Health().Pending == 4 })
		if mode == FeedModeImmediate {
			b09Await(t, "the new process's failed pass", func() bool { return w.sendCount() >= before+3 })
			quiet()
		}
		// Discord is back, and the old process gets through first.
		w.mu.Lock()
		w.script = nil
		w.mu.Unlock()
		if mode == FeedModeImmediate {
			old.feed.poke()
			// ... and to have recorded it. (Between Discord's answer and that record, only the
			// card's nonce keeps a second process from creating it again.)
			b09Await(t, "the old process to post and record", func() bool {
				return len(w.visible(old.channel)) == 4 && ph04Count(ph04Rows(w, old.key), "shown") == 4
			})
		} else {
			old.feed.flush()
		}
		sends := w.sendCount()
		if mode == FeedModeImmediate {
			newer.feed.poke()
			b09Await(t, "the new process to settle its restored cards", func() bool { return newer.feed.Health().Pending == 0 })
		} else {
			newer.feed.settleReplayed()
		}
		if got := w.sendCount() - sends; got != 0 {
			t.Fatalf("the new process sent %d requests for cards the old one had posted", got)
		}
		if h := newer.feed.Health(); h.Pending != 0 {
			t.Fatalf("the new process still holds %d cards", h.Pending)
		}
		old.stop()
		newer.stop()
		o := w.reconcile(old.channel, old.key, b09Ledger())
		b09WantClean(t, o)
		if len(o.Posted) != 4 {
			t.Fatalf("want four posted, each once: %s", o)
		}
	})
}

// The gap PH04 left, closed (hardening/evidence/PH04-residual-gap.md, PH04b-before.txt). A kill
// is committed, its rewards run, and the process dies before the card's intent exists. The event
// is stored and rewarded exactly once; when the log line is read again after the restart it is a
// duplicate, so nothing is rewarded twice.
//
// This test was TestPH04KillCommittedBeforeItsCardExistsLeavesNoCard and pinned that nothing
// built the card either: "accepted 3 = posted 2 ...; unexplained 1" in both modes. The kill is
// now stored with a row saying its card is owed (killfeed/card_recovery.go), and the next start
// builds the card from it: the pinned assertion is replaced by the guarantee that the event's
// card is posted, once. With the record switched off the old result is still what happens
// (TestPH04bRecoveryOffLeavesNoCard keeps that assertion).
func TestPH04KillCommittedBeforeItsCardExistsGetsItsCardAfterRestart(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		w := newB09World()
		p := w.start(t, mode, 50)
		p.acceptAll(1, 1)
		p.beforeCard = func(id string) {
			if id == b09ID(2) {
				p.kill() // the process dies after the commit and the rewards, before the card
			}
		}
		_ = p.accept(b09ID(2))
		atKill := b09Ledger()
		// The fixture: the kill is stored and its card has no delivery record.
		if _, recorded := ph04Rows(w, p.key)[b09ID(2)]; recorded {
			t.Fatal("the fixture is wrong: the card was recorded")
		}
		rewards, deaths := w.store.effects()

		p2 := w.start(t, mode, 50)
		_ = p2.accept(b09ID(2)) // the ADM line is read again after the restart: a duplicate
		p2.acceptAll(3, 3)
		if mode == FeedModeImmediate {
			b09Await(t, "the new card", func() bool {
				for _, title := range w.visible(p.channel) {
					if title == b09ID(3) {
						return true
					}
				}
				return false
			})
		}
		p2.stop()
		o := w.reconcile(p.channel, p.key, b09Ledger().since(atKill))
		t.Logf("PH04|%s|%s", t.Name(), o)
		if o.Accepted != 3 || len(o.Posted) != 3 || len(o.Unexplained) != 0 {
			t.Fatalf("want all three stored events posted, ev-0002 from its owed row: %s", o)
		}
		if o.DuplicateRewards != 0 || o.ExtraDeaths != 0 || o.DuplicatePosts != 0 || o.WrongChannel != 0 {
			t.Fatalf("the replay must not reward, kill or post anything twice: %s", o)
		}
		ph04bWantEffects(t, w, rewards, deaths, b09ID(2))
		if got := w.store.rebuildsOf(b09ID(2)); got != 1 {
			t.Fatalf("the card was rebuilt %d times, want once", got)
		}
		if n := w.journal.owedCount(); n != 0 {
			t.Fatalf("%d owed rows remain", n)
		}
	})
}

// Rows are bounded: a closed row is purged after retention by the feed's own tick in both modes
// (the repository deletes only removed or dropped rows older than the cutoff).
func TestPH04ClosedRowsArePurgedInBothModes(t *testing.T) {
	for _, mode := range []string{FeedModeRotating, FeedModeImmediate} {
		j := &ph04PurgeJournal{memJournal: newMemJournal()}
		freshLedger(t)
		feed := NewRotatingFeed(&ph03API{}, nil, "", func(*GuildSetup) string { return "chan" }, 20*time.Millisecond, 50)
		feed.SetRouteChannelResolver(func() string { return "chan" })
		feed.SetMode(mode)
		feed.SetJournal(j, "KILLFEED:1")
		ctx, cancel := context.WithCancel(context.Background())
		go feed.Run(ctx)
		b09Await(t, mode+": a purge on the feed's tick", func() bool { return j.purges() >= 2 })
		cancel()
		feed.WaitDone()
		if cutoff := j.lastCutoff(); time.Since(cutoff) < feedJournalRetain-time.Minute {
			t.Fatalf("%s: purge cutoff %v ago, want the retention of %v", mode, time.Since(cutoff), feedJournalRetain)
		}
	}
}

type ph04PurgeJournal struct {
	*memJournal
	n      int
	cutoff time.Time
}

func (j *ph04PurgeJournal) Purge(_ context.Context, cutoff time.Time) (int64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.n++
	j.cutoff = cutoff
	return 0, nil
}

func (j *ph04PurgeJournal) purges() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.n
}

func (j *ph04PurgeJournal) lastCutoff() time.Time {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.cutoff
}

var _ = repository.FeedCard{}
