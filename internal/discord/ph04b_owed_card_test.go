package discord

import (
	"fmt"
	"testing"
	"time"
)

// Production hardening PH04b: the card owed to a stored event (killfeed/card_recovery.go,
// feed_owed.go). The fixtures stop a process at every point between a kill's commit and its
// card being in Discord, in both delivery modes, and follow every stored event to its end.

// ph04bWantEffects fails unless the rewards and deaths of the named events (all stored events
// when none is named) are exactly what they were: making a card must never run them.
func ph04bWantEffects(t *testing.T, w *b09World, rewards, deaths map[string]int, ids ...string) {
	t.Helper()
	nowRewards, nowDeaths := w.store.effects()
	if len(ids) == 0 {
		if len(nowRewards) != len(rewards) {
			t.Fatalf("stored events: %d before, %d after", len(rewards), len(nowRewards))
		}
		for id := range rewards {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		if nowRewards[id] != rewards[id] || nowDeaths[id] != deaths[id] {
			t.Fatalf("%s: rewards ran %d times before and %d after, deaths %d before and %d after", id, rewards[id], nowRewards[id], deaths[id], nowDeaths[id])
		}
	}
}

// ph04bOrphan stores ev-<n> in a process that dies after the commit and the rewards, before the
// card: a stored event with an owed row and no card. It returns the dead process.
func ph04bOrphan(t *testing.T, w *b09World, mode string, n int) *b09Proc {
	t.Helper()
	p := w.start(t, mode, 50)
	p.beforeCard = func(id string) {
		if id == b09ID(n) {
			p.kill()
		}
	}
	_ = p.accept(b09ID(n))
	return p
}

// ph04bAwaitLook waits until p's queue has finished its look at the owed rows and p's feed has
// read the journal (the two things a worker does at its start, on two goroutines).
func ph04bAwaitLook(t *testing.T, p *b09Proc) {
	t.Helper()
	b09Await(t, "the look at the owed cards", func() bool {
		p.feed.mu.Lock()
		restored := p.feed.restored
		p.feed.mu.Unlock()
		return restored && (w04bOff(p) || p.pq.CardRecovery().Looks > 0)
	})
}

func w04bOff(p *b09Proc) bool { return !p.pq.CardRecovery().Enabled }

// ph04bSettle lets the cards a process holds reach Discord: an immediate feed posts on its own,
// a rotating feed at its cycle.
func ph04bSettle(t *testing.T, p *b09Proc) {
	t.Helper()
	if p.mode == FeedModeImmediate {
		p.feed.poke()
		b09Await(t, "the feed to post what it holds", func() bool { return p.feed.Health().Pending == 0 })
		return
	}
	p.feed.flush()
}

// The process dies after the commit and BEFORE the rewards. The card comes back from the owed
// row; the rewards the process never ran are not run by the recovery (that part of a crash is
// outside the card's record, and stays as it was).
func TestPH04bKillBeforeRewardsGetsItsCardAndRunsNoReward(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		w := newB09World()
		p := w.start(t, mode, 50)
		p.beforeRewards = func(id string) {
			if id == b09ID(1) {
				p.kill()
			}
		}
		_ = p.accept(b09ID(1))
		rewards, deaths := w.store.effects()
		if rewards[b09ID(1)] != 0 || deaths[b09ID(1)] != 1 || w.journal.owedCount() != 1 {
			t.Fatalf("the fixture is wrong: rewards %d, deaths %d, owed rows %d", rewards[b09ID(1)], deaths[b09ID(1)], w.journal.owedCount())
		}
		atKill := b09Ledger()
		p2 := w.start(t, mode, 50)
		ph04bAwaitLook(t, p2)
		_ = p2.accept(b09ID(1)) // the line is read again: a duplicate
		ph04bSettle(t, p2)
		p2.stop()
		o := w.reconcile(p.channel, p.key, b09Ledger().since(atKill))
		t.Logf("PH04b|%s|%s", t.Name(), o)
		if !o.clean() || len(o.Posted) != 1 {
			t.Fatalf("want the one stored event posted once: %s", o)
		}
		ph04bWantEffects(t, w, rewards, deaths)
		if s := p2.pq.CardRecovery(); s.Recovered != 1 || w.store.rebuildsOf(b09ID(1)) != 1 || w.journal.owedCount() != 0 {
			t.Fatalf("recovery %+v, rebuilds %d, owed rows %d", s, w.store.rebuildsOf(b09ID(1)), w.journal.owedCount())
		}
		if r := hwRecord(hwServer{ID: b09Server}); r.Recovered != 1 {
			t.Fatalf("the ledger counts %d recovered cards, want 1", r.Recovered)
		}
	})
}

// The process dies right after the card's intent committed, before the card is in the feed's
// queue. The intent took the owed row with it, so this is the journal's case and not the owed
// record's: the next start replays the recorded card, and nothing is rebuilt.
func TestPH04bKillAfterIntentBeforeEnqueueIsReplayedFromTheJournal(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		w := newB09World()
		p := w.start(t, mode, 50)
		p.journal.afterClaim = func(title string) {
			if title == b09ID(1) {
				p.kill()
			}
		}
		_ = p.accept(b09ID(1))
		if rows := ph04Rows(w, p.key); rows[b09ID(1)] != "waiting" || w.journal.owedCount() != 0 {
			t.Fatalf("the fixture is wrong: journal %v, owed rows %d", rows, w.journal.owedCount())
		}
		rewards, deaths := w.store.effects()
		atKill := b09Ledger()
		p2 := w.start(t, mode, 50)
		ph04bAwaitLook(t, p2)
		ph04bSettle(t, p2)
		p2.stop()
		o := w.reconcile(p.channel, p.key, b09Ledger().since(atKill))
		t.Logf("PH04b|%s|%s", t.Name(), o)
		if !o.clean() || len(o.Posted) != 1 {
			t.Fatalf("want the one stored event posted once: %s", o)
		}
		ph04bWantEffects(t, w, rewards, deaths)
		if s := p2.pq.CardRecovery(); s.Recovered != 0 || w.store.rebuildsOf(b09ID(1)) != 0 {
			t.Fatalf("nothing was owed, yet: recovery %+v, rebuilds %d", s, w.store.rebuildsOf(b09ID(1)))
		}
	})
}

// The process dies while the card's send is in flight (the request never reached Discord). The
// card was recorded, so again the journal replays it; the owed record adds no second card.
func TestPH04bKillDuringSendPostsOnce(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		w := newB09World()
		p := w.start(t, mode, 50)
		release := w.holdSend(1)
		p.acceptAll(1, 1)
		if mode == FeedModeRotating {
			go p.feed.flush()
		}
		b09Recv(t, "the send to begin", w.held)
		p.kill()
		release()
		rewards, deaths := w.store.effects()
		atKill := b09Ledger()
		p2 := w.start(t, mode, 50)
		ph04bAwaitLook(t, p2)
		ph04bSettle(t, p2)
		p2.stop()
		o := w.reconcile(p.channel, p.key, b09Ledger().since(atKill))
		t.Logf("PH04b|%s|%s", t.Name(), o)
		if !o.clean() || len(o.Posted) != 1 {
			t.Fatalf("want the one stored event posted once: %s", o)
		}
		ph04bWantEffects(t, w, rewards, deaths)
		if s := p2.pq.CardRecovery(); s.Recovered != 0 || w.store.rebuildsOf(b09ID(1)) != 0 || w.journal.owedCount() != 0 {
			t.Fatalf("recovery %+v, rebuilds %d, owed rows %d", s, w.store.rebuildsOf(b09ID(1)), w.journal.owedCount())
		}
	})
}

// The stale policy. A card owed for longer than the replay window is not posted as if the raid
// were live: its row is closed, and the card is counted as dropped and expired.
func TestPH04bOldOwedCardIsExpiredNotPosted(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		w := newB09World()
		p := ph04bOrphan(t, w, mode, 1)
		w.journal.ageOwed(feedReplayWindow + time.Minute)
		rewards, deaths := w.store.effects()
		atKill := b09Ledger()
		p2 := w.start(t, mode, 50)
		ph04bAwaitLook(t, p2)
		_ = p2.accept(b09ID(1)) // and the old line read again changes nothing
		ph04bSettle(t, p2)
		p2.stop()
		// A later start finds nothing either.
		p3 := w.start(t, mode, 50)
		ph04bAwaitLook(t, p3)
		p3.stop()
		o := w.reconcile(p.channel, p.key, b09Ledger().since(atKill))
		t.Logf("PH04b|%s|%s", t.Name(), o)
		r := hwRecord(hwServer{ID: b09Server})
		if !o.clean() || len(o.Posted) != 0 || w.postCount() != 0 || r.Expired != 1 || r.Dropped != 1 {
			t.Fatalf("want no card, one expired: %s (%d messages, expired %d, dropped %d)", o, w.postCount(), r.Expired, r.Dropped)
		}
		if s := p2.pq.CardRecovery(); s.Expired != 1 || s.Recovered != 0 || w.store.rebuildsOf(b09ID(1)) != 0 || w.journal.owedCount() != 0 {
			t.Fatalf("recovery %+v, rebuilds %d, owed rows %d", s, w.store.rebuildsOf(b09ID(1)), w.journal.owedCount())
		}
		ph04bWantEffects(t, w, rewards, deaths)
	})
}

// The display limit holds for recovered cards. Four events lost their cards; the next rotating
// cycle has those four and one new card, and a limit of two: the newest two are shown, three
// are closed as hidden - and nothing brings them back, in either mode.
func TestPH04bRecoveredCardsRespectTheDisplayLimit(t *testing.T) {
	for _, next := range []string{FeedModeRotating, FeedModeImmediate} {
		t.Run("then "+next, func(t *testing.T) {
			b09Setup(t)
			w := newB09World()
			w.recoveryMinAge = time.Hour // four processes die in turn; none is around long enough to look
			for n := 1; n <= 4; n++ {
				ph04bOrphan(t, w, FeedModeRotating, n)
			}
			if w.journal.owedCount() != 4 {
				t.Fatalf("the fixture is wrong: %d owed rows", w.journal.owedCount())
			}
			rewards, deaths := w.store.effects()
			atKill := b09Ledger()
			w.recoveryMinAge = 0
			p := w.start(t, FeedModeRotating, 2)
			ph04bAwaitLook(t, p)
			if got := p.pq.CardRecovery().Recovered; got != 4 {
				t.Fatalf("%d owed cards recorded, want 4", got)
			}
			p.acceptAll(5, 5)
			p.feed.flush() // the cycle
			rows := ph04Rows(w, p.key)
			if ph04Count(rows, "shown") != 2 || ph04Count(rows, dropHiddenByDisplayCap) != 3 || len(rows) != 5 {
				t.Fatalf("after the cycle: %v", rows)
			}
			if got := w.visible(p.channel); fmt.Sprint(got) != fmt.Sprint(b09IDs(4, 5)) {
				t.Fatalf("visible = %v, want the newest two", got)
			}
			p.kill()
			sends := w.sendCount()
			p2 := w.start(t, next, 2)
			ph04bAwaitLook(t, p2)
			ph04bSettle(t, p2)
			p2.stop()
			if got := w.sendCount() - sends; got != 0 {
				t.Fatalf("the next process sent %d requests: nothing hidden may be shown", got)
			}
			o := w.reconcile(p.channel, p.key, b09Ledger().since(atKill))
			t.Logf("PH04b|%s|%s", t.Name(), o)
			if !o.clean() || len(o.Posted) != 2 || o.Hidden != 3 || w.journal.owedCount() != 0 {
				t.Fatalf("want 2 posted and 3 hidden, no owed row: %s (%d owed)", o, w.journal.owedCount())
			}
			ph04bWantEffects(t, w, rewards, deaths, b09IDs(1, 4)...)
		})
	}
}

// Two processes overlap (a deploy) and both find the same owed row at the same moment. Both
// rebuild the card; the statement that records a card removes the owed row, so one records it
// and the other is told the event has its card. One card.
func TestPH04bTwoProcessesRecoveringAtOnceMakeOneCard(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		w := newB09World()
		p := ph04bOrphan(t, w, mode, 1)
		rewards, deaths := w.store.effects()
		atKill := b09Ledger()
		gate := make(chan struct{})
		w.mu.Lock()
		w.claimGate = gate
		w.mu.Unlock()
		a := w.start(t, mode, 50)
		b := w.start(t, mode, 50)
		b09Recv(t, "the first process to reach its claim", w.claimHeld)
		b09Recv(t, "the second process to reach its claim", w.claimHeld)
		// Both feeds have read the journal before either claim is recorded. A feed that started
		// after the other's claim would restore that card from the journal as its own waiting
		// card (the overlap the journal re-read is for), and the count of held cards below would
		// then be two for a moment although one card is recorded.
		b09Await(t, "both feeds to have read the journal at start", func() bool {
			for _, f := range []*RotatingFeed{a.feed, b.feed} {
				f.mu.Lock()
				restored := f.restored
				f.mu.Unlock()
				if !restored {
					return false
				}
			}
			return true
		})
		close(gate) // both claims run now
		b09Await(t, "both looks to end", func() bool {
			sa, sb := a.pq.CardRecovery(), b.pq.CardRecovery()
			return sa.Recovered+sa.Elsewhere == 1 && sb.Recovered+sb.Elsewhere == 1
		})
		sa, sb := a.pq.CardRecovery(), b.pq.CardRecovery()
		if sa.Recovered+sb.Recovered != 1 || sa.Elsewhere+sb.Elsewhere != 1 {
			t.Fatalf("want one process to record the card and the other to find it recorded: %+v, %+v", sa, sb)
		}
		// A rotating feed holds the card until its cycle (an immediate one may have posted it).
		if mode == FeedModeRotating && a.feed.Health().Pending+b.feed.Health().Pending != 1 {
			t.Fatalf("the two feeds hold %d and %d cards, want one between them", a.feed.Health().Pending, b.feed.Health().Pending)
		}
		ph04bSettle(t, a)
		ph04bSettle(t, b)
		a.stop()
		b.stop()
		o := w.reconcile(p.channel, p.key, b09Ledger().since(atKill))
		t.Logf("PH04b|%s|%s", t.Name(), o)
		if !o.clean() || len(o.Posted) != 1 || w.postCount() != 1 || w.journal.owedCount() != 0 {
			t.Fatalf("want one card in one message: %s (%d messages, %d owed rows)", o, w.postCount(), w.journal.owedCount())
		}
		if got := w.store.rebuildsOf(b09ID(1)); got != 2 {
			t.Fatalf("the fixture is wrong: %d rebuilds, want both processes to have rebuilt the card", got)
		}
		ph04bWantEffects(t, w, rewards, deaths)
	})
}

// A card goes to its own server's destination. Server 102's owed card is not taken by server
// 101's worker, and is posted to 102's channel when 102's worker starts.
func TestPH04bOwedCardStaysWithItsServer(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		w := newB09World()
		other := w.startServer(t, mode, 50, 102, "chan-102")
		other.beforeCard = func(string) { other.kill() }
		_ = other.accept(b09ID(1))
		rewards, deaths := w.store.effects()

		p := w.start(t, mode, 50)
		ph04bAwaitLook(t, p)
		ph04bSettle(t, p)
		p.stop()
		if w.postCount() != 0 || w.journal.owedCount() != 1 {
			t.Fatalf("server 101 touched server 102's owed card: %d messages, %d owed rows", w.postCount(), w.journal.owedCount())
		}
		other2 := w.startServer(t, mode, 50, 102, "chan-102")
		ph04bAwaitLook(t, other2)
		ph04bSettle(t, other2)
		other2.stop()
		if got := w.postedIn("chan-102"); fmt.Sprint(got) != fmt.Sprint([]string{b09ID(1)}) || len(w.postedIn(p.channel)) != 0 || w.postCount() != 1 {
			t.Fatalf("chan-102 got %v, chan-101 got %v, %d messages", got, w.postedIn(p.channel), w.postCount())
		}
		if w.journal.owedCount() != 0 {
			t.Fatalf("%d owed rows remain", w.journal.owedCount())
		}
		ph04bWantEffects(t, w, rewards, deaths)
	})
}

// A rotating cycle with no destination. The recovered card is recorded like any card, so the
// cycle closes it as unrouted, and a destination set later does not bring it back as if it were
// live. (In production the publisher refuses a card with no destination before the feed sees
// it, and the queue then closes the owed row: TestCardRecoveryClosesRowsNobodyKeeps.)
func TestPH04bOwedCardWithNoDestinationIsNotPostedLater(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	p := ph04bOrphan(t, w, FeedModeRotating, 1)
	rewards, deaths := w.store.effects()
	p2 := w.startServer(t, FeedModeRotating, 50, b09Server, "")
	ph04bAwaitLook(t, p2)
	if got := p2.pq.CardRecovery().Recovered; got != 1 {
		t.Fatalf("%d owed cards recorded, want 1", got)
	}
	p2.feed.flush()
	p2.stop()
	if rows := ph04Rows(w, p.key); rows[b09ID(1)] != dropUnrouted {
		t.Fatalf("journal = %v", rows)
	}
	p3 := w.start(t, FeedModeRotating, 50)
	ph04bAwaitLook(t, p3)
	p3.stop()
	if w.postCount() != 0 || w.journal.owedCount() != 0 {
		t.Fatalf("%d messages, %d owed rows; journal %v", w.postCount(), w.journal.owedCount(), ph04Rows(w, p.key))
	}
	if r := hwRecord(hwServer{ID: b09Server}); r.Unrouted != 1 {
		t.Fatalf("unrouted %d, want 1", r.Unrouted)
	}
	ph04bWantEffects(t, w, rewards, deaths)
}

// The kill switch. With the owed-card record off (FEED_CARD_RECOVERY=off) a kill is stored with
// no owed row and nothing is looked for: exactly the behaviour before the record existed, which
// is the result TestPH04KillCommittedBeforeItsCardExistsLeavesNoCard pinned.
func TestPH04bRecoveryOffLeavesNoCard(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		w := newB09World()
		w.cardRecoveryOff = true
		p := w.start(t, mode, 50)
		p.acceptAll(1, 1)
		p.beforeCard = func(id string) {
			if id == b09ID(2) {
				p.kill()
			}
		}
		_ = p.accept(b09ID(2))
		atKill := b09Ledger()
		if w.journal.owedCount() != 0 {
			t.Fatalf("%d owed rows were written with the record off", w.journal.owedCount())
		}
		p2 := w.start(t, mode, 50)
		_ = p2.accept(b09ID(2))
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
		t.Logf("PH04b|%s|%s", t.Name(), o)
		if o.Accepted != 3 || fmt.Sprint(o.Unexplained) != fmt.Sprint([]string{b09ID(2)}) {
			t.Fatalf("want exactly ev-0002 stored with no card and no record: %s", o)
		}
		if o.DuplicateRewards != 0 || o.ExtraDeaths != 0 || o.DuplicatePosts != 0 || o.WrongChannel != 0 {
			t.Fatalf("the replay must not reward, kill or post anything twice: %s", o)
		}
		if s := p2.pq.CardRecovery(); s.Enabled || w.journal.claims != 0 {
			t.Fatalf("the record is off, yet: %+v, %d claims", s, w.journal.claims)
		}
	})
}

// The journal is down when the card is made, and the process dies with the card in memory.
// Before, that card was gone ("feed stopped with cards that could not be recorded"). The owed
// row was written with the kill and nothing took it, so the next start makes the card.
func TestPH04bCardHeldInMemoryThroughAJournalOutageSurvivesAKill(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		w := newB09World()
		w.script = func(int, string, []string) b09Verdict { return b09Verdict{kind: b09Timeout} } // Discord is unreachable too
		p := w.start(t, mode, 50)
		w.journal.mu.Lock()
		w.journal.failAll = true
		w.journal.mu.Unlock()
		p.acceptAll(1, 1)
		if h := p.feed.Health(); h.MemoryOnly != 1 || w.journal.owedCount() != 1 {
			t.Fatalf("the fixture is wrong: %+v, %d owed rows", h, w.journal.owedCount())
		}
		p.kill()
		w.mu.Lock()
		w.script = nil
		w.mu.Unlock()
		w.journal.mu.Lock()
		w.journal.failAll = false
		w.journal.mu.Unlock()
		rewards, deaths := w.store.effects()
		atKill := b09Ledger()
		if w.postCount() != 0 {
			t.Fatalf("the fixture is wrong: %d messages exist", w.postCount())
		}
		p2 := w.start(t, mode, 50)
		ph04bAwaitLook(t, p2)
		ph04bSettle(t, p2)
		p2.stop()
		o := w.reconcile(p.channel, p.key, b09Ledger().since(atKill))
		t.Logf("PH04b|%s|%s", t.Name(), o)
		if !o.clean() || len(o.Posted) != 1 || w.postCount() != 1 || w.journal.owedCount() != 0 {
			t.Fatalf("want the card posted once by the new process: %s (%d messages, %d owed rows)", o, w.postCount(), w.journal.owedCount())
		}
		ph04bWantEffects(t, w, rewards, deaths)
	})
}

// The journal is down when the card is made and stays down while the card is posted, so the
// card is shown without ever having been recorded and its owed row is still there. The feed
// closes that row on its next pass after the journal returns; a later start then makes nothing.
func TestPH04bCardPostedDuringAJournalOutageIsNotMadeAgain(t *testing.T) {
	b09Modes(t, func(t *testing.T, mode string) {
		b09Setup(t)
		w := newB09World()
		p := w.start(t, mode, 50)
		w.journal.mu.Lock()
		w.journal.failAll = true
		w.journal.mu.Unlock()
		p.acceptAll(1, 1)
		if mode == FeedModeImmediate {
			b09Await(t, "the card to be posted from memory", func() bool { return len(w.visible(p.channel)) == 1 && p.feed.Health().Pending == 0 })
		} else {
			p.feed.flush()
		}
		if got := w.visible(p.channel); len(got) != 1 || w.journal.owedCount() != 1 {
			t.Fatalf("the fixture is wrong: visible %v, %d owed rows", got, w.journal.owedCount())
		}
		// The feed tried to close the row when the card was posted, could not, and remembers it.
		b09Await(t, "the feed to remember the row it could not close", func() bool {
			p.feed.mu.Lock()
			defer p.feed.mu.Unlock()
			return len(p.feed.owedUnsettled) == 1
		})
		w.journal.mu.Lock()
		w.journal.failAll = false
		w.journal.mu.Unlock()
		p.feed.journalPending() // the feed's next pass
		if w.journal.owedCount() != 0 {
			t.Fatalf("%d owed rows remain after the journal returned", w.journal.owedCount())
		}
		p.kill()
		rewards, deaths := w.store.effects()
		p2 := w.start(t, mode, 50)
		ph04bAwaitLook(t, p2)
		ph04bSettle(t, p2)
		p2.stop()
		if w.postCount() != 1 {
			t.Fatalf("%d messages: the card was made again", w.postCount())
		}
		if s := p2.pq.CardRecovery(); s.Recovered != 0 || w.store.rebuildsOf(b09ID(1)) != 0 {
			t.Fatalf("recovery %+v, rebuilds %d", s, w.store.rebuildsOf(b09ID(1)))
		}
		ph04bWantEffects(t, w, rewards, deaths)
	})
}

// A card rebuilt while the feed is reading its journal. Before a restored card is sent the feed
// reads the journal again, and a restored card whose row is not waiting is taken for one that
// another process settled. A rebuilt card is a restored card too, and it can be recorded and
// queued between that read and its use: its row was not in what was read. It was dropped from
// the queue - not posted by this process, with its row still waiting (seen as one event without
// a card in TestB09ReconciliationRuns' overlap run, about 1 run in 60). Only the cards that were
// waiting when the read began are judged by it now.
func TestPH04CardRebuiltDuringTheJournalReadIsKept(t *testing.T) {
	b09Setup(t)
	w := newB09World()
	// Two stored events whose cards were never shown or recorded: the journal failed and
	// Discord did not answer, and the process stopped.
	w.journal.failAll = true
	w.script = func(int, string, []string) b09Verdict { return b09Verdict{kind: b09Timeout} }
	p := w.start(t, FeedModeImmediate, 50)
	p.acceptAll(1, 2)
	p.stop()
	if got := w.visible(p.channel); len(got) != 0 {
		t.Fatalf("the fixture must leave the channel empty, visible = %v", got)
	}

	w.journal.failAll = false
	claims := make(chan struct{})
	w.mu.Lock()
	w.script = nil
	w.claimGate, w.claimHeld = claims, make(chan struct{}, 4)
	w.mu.Unlock()
	p2 := w.start(t, FeedModeImmediate, 50)
	b09Recv(t, "the first rebuilt card to reach its claim", w.claimHeld)
	b09Await(t, "the feed to have read its journal at start", func() bool {
		p2.feed.mu.Lock()
		defer p2.feed.mu.Unlock()
		return p2.feed.restored
	})
	reads := make(chan struct{})
	w.mu.Lock()
	w.openGate, w.openHeld = reads, make(chan struct{}, 4)
	w.mu.Unlock()
	claims <- struct{}{} // the first card is recorded and queued; the feed starts its pass
	b09Recv(t, "the feed's read of the journal before it sends a restored card", w.openHeld)
	b09Recv(t, "the second rebuilt card to reach its claim", w.claimHeld)
	w.mu.Lock()
	w.claimGate = nil
	w.mu.Unlock()
	claims <- struct{}{} // recorded and queued while the read is on its way back
	b09Await(t, "the second card to be queued", func() bool { return p2.feed.Health().Pending == 2 })
	w.mu.Lock()
	w.openGate = nil
	w.mu.Unlock()
	close(reads)

	b09Await(t, "both rebuilt cards to be posted", func() bool { return len(w.visible(p2.channel)) == 2 && p2.feed.Health().Pending == 0 })
	p2.stop()
	if got := w.visible(p.channel); fmt.Sprint(got) != fmt.Sprint(b09IDs(1, 2)) {
		t.Fatalf("visible = %v, want both cards once", got)
	}
}
