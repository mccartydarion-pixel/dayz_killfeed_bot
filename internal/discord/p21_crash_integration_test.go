//go:build integration

package discord

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Phase 2.1, section 3. Real processes killed with SIGKILL at the points of a grouped send, on
// real PostgreSQL, against the Discord emulator over HTTP - and the rollback rehearsal: the
// binaries of the releases before this one (their own test binaries, built from their commits
// and named in P21_OLD_BINARIES as "22142df=<path>,9a66f4b=<path>") run on the schema this
// build leaves, with what this build left in the journal.

const p21ChildEnv = "P21_CRASH_CHILD"

// TestP21CrashChildProcess is the process that gets killed: this build, one feed, groups of up
// to six, P21_CRASH_COUNT cards from number P21_CRASH_FROM.
func TestP21CrashChildProcess(t *testing.T) {
	if os.Getenv(p21ChildEnv) != "1" {
		t.Skip("child process of the TestP21Crash and TestP21Rollback tests")
	}
	discordgo.EndpointChannels = os.Getenv("FEED_CRASH_ENDPOINT")
	db := crashDB(t)
	ch := os.Getenv("FEED_CRASH_CHANNEL")
	s := newTestSession(t, time.Minute)
	store := NewInMemorySetupStore()
	_ = store.Save(GuildSetup{GuildID: "g1", KillfeedChannelID: ch})
	f := NewRotatingFeed(NewFeedSession(s), store, "g1", func(g *GuildSetup) string { return g.KillfeedChannelID }, time.Hour, 50)
	f.SetMode(FeedModeImmediate)
	f.SetMaxCardsPerMessage(6)
	f.SetJournal(repository.NewFeedCardRepository(db.Pool), os.Getenv("FEED_CRASH_KEY"))
	from, _ := strconv.Atoi(os.Getenv("P21_CRASH_FROM"))
	count, _ := strconv.Atoi(os.Getenv("P21_CRASH_COUNT"))
	// Every card's intent is committed before the feed runs, so the first pass sends them
	// together: one attempt of six.
	for n := from; n < from+count; n++ {
		f.EnqueueDetected(card(n), time.Now())
	}
	go f.Run(context.Background())
	_ = os.WriteFile(os.Getenv("FEED_CRASH_MARKER"), []byte("running"), 0o600)
	select {} // killed by the parent
}

type p21Rig struct {
	t   *testing.T
	j   *repository.FeedCardRepository
	emu *discordEmu
	ch  string
	key string
}

func newP21Rig(t *testing.T, label string) *p21Rig {
	db := crashDB(t)
	freshLedger(t)
	r := &p21Rig{t: t, j: repository.NewFeedCardRepository(db.Pool), emu: newDiscordEmu()}
	r.key = fmt.Sprintf("KILLFEED:p21-%s-%d", label, time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM discord_feed_cards WHERE feed_key=$1`, r.key)
	})
	r.ch = testChannel(t, r.emu, "p21-"+label)
	return r
}

func (r *p21Rig) wait(what string, cond func() bool) {
	r.t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			r.t.Fatalf("timed out waiting for %s: channel %v, %d creates, %d posts, journal %s", what, r.emu.messages(r.ch), r.emu.count(r.emu.creates, r.ch), r.emu.count(r.emu.posts, r.ch), r.rows())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// rows is the journal's waiting and shown rows of the feed, without any content: per row its
// card's place, whether it is posted, and its attempt as size and position.
func (r *p21Rig) rows() string {
	cards := openCards(r.t, r.j, r.key)
	var b strings.Builder
	posted, pinned, aware := 0, 0, 0
	for _, c := range cards {
		if c.MessageID != "" {
			posted++
		}
		if c.AttemptNonce != "" {
			pinned++
		}
		if c.AttemptAware {
			aware++
		}
	}
	fmt.Fprintf(&b, "rows=%d posted=%d pinned_to_an_attempt=%d written_by_this_build=%d", len(cards), posted, pinned, aware)
	return b.String()
}

// start runs bin (this test binary when "") as a feed process and returns once it runs: it wrote
// its marker file, or - a release whose child process writes none (9a66f4b) - the journal holds
// the three cards it takes when it starts, on top of the rows there were.
func (r *p21Rig) start(bin, test string, rowsBefore int, env ...string) (kill func()) {
	r.t.Helper()
	if bin == "" {
		bin = os.Args[0]
	}
	marker := r.t.TempDir() + "/marker"
	child := exec.Command(bin, "-test.run=^"+test+"$", "-test.count=1")
	child.Env = append(os.Environ(), "FEED_CRASH_ENDPOINT="+discordgo.EndpointChannels, "FEED_CRASH_CHANNEL="+r.ch, "FEED_CRASH_KEY="+r.key,
		"FEED_CRASH_MARKER="+marker, "FEED_CRASH_MODE="+FeedModeImmediate)
	child.Env = append(child.Env, env...)
	if err := child.Start(); err != nil {
		r.t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- child.Wait() }()
	killed := false
	kill = func() {
		if !killed {
			killed = true
			_ = child.Process.Kill() // SIGKILL: no shutdown, no final flush, no deferred code
			<-exited
		}
	}
	r.t.Cleanup(kill)
	deadline := time.Now().Add(60 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			return kill
		}
		if rowsBefore >= 0 && len(openCards(r.t, r.j, r.key)) >= rowsBefore+3 {
			return kill
		}
		select {
		case err := <-exited:
			killed = true
			r.t.Fatalf("the process ended before it ran a feed: %v (a binary that cannot start on this schema)", err)
		default:
		}
		if time.Now().After(deadline) {
			r.t.Fatal("the process never reported that it runs")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (r *p21Rig) candidate(from, count int) (kill func()) {
	return r.start("", "TestP21CrashChildProcess", -1, p21ChildEnv+"=1", "P21_CRASH_FROM="+strconv.Itoa(from), "P21_CRASH_COUNT="+strconv.Itoa(count))
}

// restart runs this build's feed in this process on the same journal.
func (r *p21Rig) restart() *RotatingFeed {
	s := newTestSession(r.t, 5*time.Second)
	store := NewInMemorySetupStore()
	_ = store.Save(GuildSetup{GuildID: "g1", KillfeedChannelID: r.ch})
	f := NewRotatingFeed(NewFeedSession(s), store, "g1", func(g *GuildSetup) string { return g.KillfeedChannelID }, time.Hour, 50)
	f.SetMode(FeedModeImmediate)
	f.SetMaxCardsPerMessage(6)
	f.SetJournal(r.j, r.key)
	ctx, cancel := context.WithCancel(context.Background())
	go f.Run(ctx)
	r.t.Cleanup(func() { cancel(); f.WaitDone() })
	return f
}

// once reports how often each card is visible in the channel, and fails when the cards want
// are not each there exactly once.
func (r *p21Rig) once(step string, want []string) {
	r.t.Helper()
	seen := map[string]int{}
	for _, title := range r.emu.titles(r.ch) {
		seen[title]++
	}
	var bad []string
	for _, w := range want {
		if seen[w] != 1 {
			bad = append(bad, fmt.Sprintf("%s x%d", w, seen[w]))
		}
	}
	for title, n := range seen {
		if n > 1 && !strings.Contains(strings.Join(bad, " "), title+" ") {
			bad = append(bad, fmt.Sprintf("%s x%d", title, n))
		}
	}
	sort.Strings(bad)
	r.t.Logf("P21|%s|messages=%d cards_visible=%d creates=%d posts=%d history_reads=%d journal: %s", step, len(r.emu.messages(r.ch)), len(r.emu.titles(r.ch)),
		r.emu.count(r.emu.creates, r.ch), r.emu.count(r.emu.posts, r.ch), r.reads(), r.rows())
	if len(bad) > 0 {
		r.t.Fatalf("%s: cards not visible exactly once: %v (messages %v)", step, bad, r.emu.messages(r.ch))
	}
}

func (r *p21Rig) reads() int {
	r.emu.mu.Lock()
	defer r.emu.mu.Unlock()
	return r.emu.reads
}

func (r *p21Rig) visible(want []string) bool {
	seen := map[string]int{}
	for _, title := range r.emu.titles(r.ch) {
		seen[title]++
	}
	for _, w := range want {
		if seen[w] < 1 {
			return false
		}
	}
	return true
}

func (r *p21Rig) allPosted(n int) bool {
	cards := openCards(r.t, r.j, r.key)
	if len(cards) != n {
		return false
	}
	for _, c := range cards {
		if c.MessageID == "" {
			return false
		}
	}
	return true
}

// attemptOfSix kills this build with six cards in one message: sent (landed when lands) and
// never answered. It checks what the kill leaves: six waiting rows pinned to one attempt.
func (r *p21Rig) attemptOfSix(lands bool) {
	r.t.Helper()
	r.emu.mu.Lock()
	if lands {
		r.emu.hangFor = time.Hour // the create lands, its reply never arrives
	} else {
		// Discord creates nothing: every request is answered with a server error.
		faults := make([]discordFault, 200)
		for i := range faults {
			faults[i] = discordFault{status: 503}
		}
		r.emu.postFault[r.ch] = faults
	}
	r.emu.mu.Unlock()
	kill := r.candidate(11, 6)
	r.wait("the attempt to be recorded", func() bool {
		cards := openCards(r.t, r.j, r.key)
		if len(cards) != 6 {
			return false
		}
		for i, c := range cards {
			if c.AttemptNonce != cards[0].Nonce || c.AttemptSize != 6 || c.AttemptPos != i || !c.AttemptAware {
				return false
			}
		}
		return true
	})
	if lands {
		r.wait("the message to land", func() bool { return r.emu.count(r.emu.creates, r.ch) == 1 })
	} else {
		r.wait("a request to have been refused", func() bool { return r.emu.count(r.emu.posts, r.ch) >= 1 })
	}
	kill()
	for _, c := range openCards(r.t, r.j, r.key) {
		if c.MessageID != "" {
			r.t.Fatalf("setup: no card may be confirmed before the kill")
		}
	}
	r.t.Logf("P21|killed with the attempt recorded, landed=%v|creates=%d journal: %s", lands, r.emu.count(r.emu.creates, r.ch), r.rows())
	r.emu.mu.Lock()
	r.emu.hangFor = 0
	r.emu.postFault[r.ch] = nil
	r.emu.mu.Unlock()
}

// The crash points of a grouped send. Whatever the kill interrupted, the next process sends the
// recorded attempt again as it was - same nonce, same six cards - or finds its message; no card
// is created twice and every row ends posted under the one message.
func TestP21CrashPointsOfAGroupedSend(t *testing.T) {
	if os.Getenv(p21ChildEnv) == "1" || os.Getenv(crashChildEnv) == "1" {
		t.Skip("parent only")
	}
	for _, c := range []struct {
		name             string
		lands, forgotten bool
	}{
		{"attempt recorded, killed while Discord refused the request (nothing created)", false, false},
		{"accepted by Discord, killed before the answer", true, false},
		{"accepted by Discord, killed before the answer, nonce forgotten at the restart", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newP21Rig(t, "crash")
			r.attemptOfSix(c.lands)
			if c.forgotten {
				r.emu.mu.Lock()
				r.emu.nonces = map[string]string{}
				r.emu.mu.Unlock()
				old := feedNonceTrust
				feedNonceTrust = -time.Second
				t.Cleanup(func() { feedNonceTrust = old })
			}
			f := r.restart()
			r.wait("the six cards to be settled", func() bool { return r.allPosted(6) && f.Health().Pending == 0 })
			r.once("after the restart", titlesRange(11, 16))
			if got := r.emu.messages(r.ch); len(got) != 1 || len(got[0]) != 6 || r.emu.count(r.emu.creates, r.ch) != 1 {
				t.Fatalf("want one message of six, created once: %v, %d creates", got, r.emu.count(r.emu.creates, r.ch))
			}
			cards := openCards(t, r.j, r.key)
			for _, card := range cards {
				if card.MessageID != cards[0].MessageID {
					t.Fatalf("the six rows are not recorded under one message")
				}
			}
			led := ledger("KILLFEED")
			if led.Delivered != 6 || led.Dropped != 0 {
				t.Fatalf("delivered %d dropped %d, want 6 and 0", led.Delivered, led.Dropped)
			}
			if c.forgotten && (r.reads() != 1 || led.Reconciled != 6) {
				t.Fatalf("%d channel reads, %d found: want the message found by one read", r.reads(), led.Reconciled)
			}
			if !c.forgotten && r.reads() != 0 {
				t.Fatalf("%d channel reads inside the nonce window, want none", r.reads())
			}
		})
	}
}

func p21OldBinaries(t *testing.T) map[string]string {
	out := map[string]string{}
	for _, pair := range strings.Split(os.Getenv("P21_OLD_BINARIES"), ",") {
		if name, path, ok := strings.Cut(strings.TrimSpace(pair), "="); ok {
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("P21_OLD_BINARIES names %s, which is not there: %v", name, err)
			}
			out[name] = path
		}
	}
	if len(out) == 0 {
		t.Skip("P21_OLD_BINARIES is not set: the rollback rehearsal needs the test binaries of the previous releases")
	}
	return out
}

// The rollback rehearsal. The previous release's binary is its own crash-test child: one
// immediate feed on the journal, which restores what waits, sends one card per message and takes
// three new cards of its own (kill-01..03) - the arrivals during the drain.
func TestP21RollbackRehearsal(t *testing.T) {
	if os.Getenv(p21ChildEnv) == "1" || os.Getenv(crashChildEnv) == "1" {
		t.Skip("parent only")
	}
	bins := p21OldBinaries(t)
	names := make([]string, 0, len(bins))
	for name := range bins {
		names = append(names, name)
	}
	sort.Strings(names)
	old := func(r *p21Rig, bin string) (kill func()) {
		return r.start(bin, "TestJournalCrashChildProcess", len(openCards(r.t, r.j, r.key)), crashChildEnv+"=1")
	}
	for _, name := range names {
		bin := bins[name]
		t.Run(name+"/empty queue", func(t *testing.T) {
			r := newP21Rig(t, "rb-empty")
			kill := old(r, bin)
			r.wait("the previous release to deliver its three cards", func() bool { return r.visible(titlesRange(1, 3)) && r.allPosted(3) })
			kill()
			r.once("previous release on this schema, empty queue", titlesRange(1, 3))
			f := r.restart() // and forward again
			f.EnqueueDetected(card(21), time.Now())
			r.wait("this build to deliver a new card after the rollback", func() bool { return r.allPosted(4) && f.Health().Pending == 0 })
			r.once("this build again", append(titlesRange(1, 3), titlesRange(21, 21)...))
		})
		t.Run(name+"/waiting cards never sent", func(t *testing.T) {
			r := newP21Rig(t, "rb-waiting")
			r.attemptOfSix(false)
			kill := old(r, bin)
			want := append(titlesRange(11, 16), titlesRange(1, 3)...)
			r.wait("the previous release to drain the queue and its own arrivals", func() bool { return r.visible(want) && r.allPosted(9) })
			kill()
			r.once("previous release drained this build's queue", want)
			f := r.restart()
			f.EnqueueDetected(card(21), time.Now())
			r.wait("this build to deliver a new card after the rollback", func() bool { return r.allPosted(10) && f.Health().Pending == 0 })
			r.once("this build again", append(want, "kill-21"))
		})
		t.Run(name+"/uncertain grouped send", func(t *testing.T) {
			r := newP21Rig(t, "rb-uncertain")
			r.attemptOfSix(true)
			kill := old(r, bin)
			want := append(titlesRange(11, 16), titlesRange(1, 3)...)
			r.wait("the previous release to settle the queue and its own arrivals", func() bool { return r.visible(want) && r.allPosted(9) })
			kill()
			r.once("previous release settled this build's uncertain group", want)
			f := r.restart()
			f.EnqueueDetected(card(21), time.Now())
			r.wait("this build to deliver a new card after the rollback", func() bool { return r.allPosted(10) && f.Health().Pending == 0 })
			r.once("this build again", append(want, "kill-21"))
		})
		t.Run(name+"/rollback interrupted", func(t *testing.T) {
			r := newP21Rig(t, "rb-interrupted")
			r.attemptOfSix(true)
			before := r.emu.count(r.emu.posts, r.ch)
			r.emu.mu.Lock()
			r.emu.hangFor = time.Hour // the previous release's sends land and are never answered
			r.emu.mu.Unlock()
			kill := old(r, bin)
			r.wait("the previous release to have a request out", func() bool { return r.emu.count(r.emu.posts, r.ch) > before })
			kill()
			t.Logf("P21|previous release killed with a request out|creates=%d posts=%d journal: %s", r.emu.count(r.emu.creates, r.ch), r.emu.count(r.emu.posts, r.ch), r.rows())
			r.emu.mu.Lock()
			r.emu.hangFor = 0
			r.emu.mu.Unlock()
			f := r.restart()
			want := append(titlesRange(11, 16), titlesRange(1, 3)...)
			r.wait("this build to settle everything both left", func() bool { return r.visible(want) && r.allPosted(9) && f.Health().Pending == 0 })
			r.once("this build after the interrupted rollback", want)
		})
	}
}
