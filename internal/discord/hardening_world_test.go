package discord

// Production hardening, Phase 0 step 3: the small deterministic world the delivery tests share.
//
// It is the B09 rig (b09_rig_test.go: a fake store, a fake Discord, a fake feed journal, the real
// PersistenceQueue and RotatingFeed wired in the worker's stop order) with several servers side by
// side in one process:
//
//	A, B  two game servers of one Discord guild; their kill cards share one channel
//	C     a server of another guild, with its own channel
//	M     a server of the first guild with no destination at all
//
// Every server uses the same player display names ("Killer", "Victim"), so nothing in the
// fixture can tell servers apart by a name. Each event has a synthetic id that names its server
// ("A-0001"); the id is the kill's weapon (part of the durable key) and the card's title, so one
// event can be followed from the store to the journal to the channel.
//
// Nothing here sleeps. A test moves the world forward by handing events to a queue and waiting
// for its answer (EnqueueAndWait), by barriers (holdSend, holdCommitOf) and by b09Await on a
// condition; the feed's cycle is an hour, so only an explicit stop ever flushes a rotating feed.

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
)

// hwServer is one game server of the fixture.
type hwServer struct {
	Name    string // A, B, C, M
	ID      int64
	Guild   string // fixture guild name; servers of one guild may share channels
	Channel string // "" = no destination
}

// The fixture's servers. Ids and channel names are fixture values only.
var (
	hwA = hwServer{Name: "A", ID: 9101, Guild: "guild-one", Channel: "chan-one-kills"}
	hwB = hwServer{Name: "B", ID: 9102, Guild: "guild-one", Channel: "chan-one-kills"}
	hwC = hwServer{Name: "C", ID: 9201, Guild: "guild-two", Channel: "chan-two-kills"}
	hwM = hwServer{Name: "M", ID: 9103, Guild: "guild-one", Channel: ""}
)

func hwServers() []hwServer { return []hwServer{hwA, hwB, hwC, hwM} }

// hwID is the synthetic id of server s's n-th event.
func hwID(s hwServer, n int) string { return fmt.Sprintf("%s-%04d", s.Name, n) }

// hwWorld is the fixture: one b09World and the running worker of each server.
type hwWorld struct {
	t     *testing.T
	w     *b09World
	mode  string
	cap   int
	procs map[string]*b09Proc
	// servers is each started server as it was started (a test may move its channel).
	servers map[string]hwServer
}

func newHWWorld(t *testing.T, mode string, displayCap int) *hwWorld {
	t.Helper()
	return &hwWorld{t: t, w: newB09World(), mode: mode, cap: displayCap, procs: map[string]*b09Proc{}, servers: map[string]hwServer{}}
}

// start runs (or runs again, after a stop) the worker of server s.
func (h *hwWorld) start(s hwServer) *b09Proc {
	h.t.Helper()
	p := h.w.startServer(h.t, h.mode, h.cap, s.ID, s.Channel)
	h.procs[s.Name] = p
	h.servers[s.Name] = s
	return p
}

// play hands events from..to of server s to its queue, in order, each answered before the next.
func (h *hwWorld) play(s hwServer, from, to int) {
	h.t.Helper()
	p := h.procs[s.Name]
	for n := from; n <= to; n++ {
		if err := p.accept(hwID(s, n)); err != nil {
			h.t.Fatalf("%s: %v", hwID(s, n), err)
		}
	}
}

// settle waits until an immediate feed of s has nothing left to post (rotating feeds post at a
// stop only, so there is nothing to wait for).
func (h *hwWorld) settle(s hwServer) {
	h.t.Helper()
	if h.mode != FeedModeImmediate || s.Channel == "" {
		return
	}
	p := h.procs[s.Name]
	b09Await(h.t, "the feed of "+s.Name+" to post what it holds", func() bool {
		waiting, _ := p.feed.Backlog()
		return waiting == 0
	})
}

func (h *hwWorld) stop(s hwServer) { h.procs[s.Name].stop() }

func (h *hwWorld) stopAll() {
	for _, s := range hwServers() {
		if p := h.procs[s.Name]; p != nil {
			p.stop()
		}
	}
}

// Card dispositions: the one final or current state of each intended card. They are states of a
// card, never counts of attempts and never the event's own accounting (stored, rewarded, death).
const (
	hwPosted    = "POSTED"    // in the server's channel, and a process received Discord's reply
	hwUncertain = "UNCERTAIN" // in the channel, but no process ever received Discord's reply
	hwWaiting   = "WAITING"   // recorded for delivery, not yet in the channel
	hwHidden    = "HIDDEN"    // left out on purpose by the display limit of a rotating cycle
	hwExpired   = "EXPIRED"   // recorded, too old to post as live after a restart
	hwDropped   = "DROPPED"   // given up with a recorded or counted reason (refused, backlog bound)
	hwUnrouted  = "UNROUTED"  // had no destination when its cycle ran
	hwLost      = "LOST"      // stored event, no card, no record, no count: must never happen
)

// Journal drop reasons that are dispositions of their own (the journal's drop_reason column).
const (
	hwReasonHidden   = "HIDDEN_BY_DISPLAY_CAP"
	hwReasonUnrouted = "UNROUTED"
)

// hwCard is one stored event and where its card ended.
type hwCard struct {
	Server, ID  string
	Disposition string
	Channel     string // where the card is (POSTED, UNCERTAIN)
	Rewards     int    // times the kill's awards ran: must be 1
	Deaths      int    // victim deaths written: must be 1
}

// hwLedger is the fixture's ledger: one row per stored event, plus what must be zero.
type hwLedger struct {
	Cards          []hwCard
	DuplicatePosts int
	WrongChannel   int // a card in a channel that is not its server's
	NotStored      int // a card for an event the store does not have
}

// ledger follows every stored event to its card's disposition. Cards that only ever lived in
// memory leave a count and not a record; those counts are taken from each server's own delivery
// record (hidden, unrouted, dropped) and given to that server's oldest unrecorded cards, hidden
// first - the same order a rotating cycle uses. A card nothing explains is LOST.
func (h *hwWorld) ledger() hwLedger {
	out := hwLedger{}
	byName := map[string]hwServer{}
	for _, s := range hwServers() {
		byName[s.Name] = s
	}
	for name, s := range h.servers {
		byName[name] = s
	}
	stored := h.w.store.stored()
	isStored := map[string]bool{}
	for _, id := range stored {
		isStored[id] = true
	}

	type seen struct {
		posts     int
		confirmed bool
		channel   string
	}
	inChannel := map[string]*seen{}
	h.w.mu.Lock()
	for _, p := range h.w.posts {
		for _, title := range p.titles {
			s := inChannel[title]
			if s == nil {
				s = &seen{channel: p.channel}
				inChannel[title] = s
			}
			s.posts++
			s.confirmed = s.confirmed || p.confirmed
			if !isStored[title] {
				out.NotStored++
			}
			if owner, ok := byName[strings.SplitN(title, "-", 2)[0]]; ok && owner.Channel != p.channel {
				out.WrongChannel++
			}
		}
	}
	h.w.mu.Unlock()
	for _, s := range inChannel {
		if s.posts > 1 {
			out.DuplicatePosts += s.posts - 1
		}
	}

	type row struct {
		open   bool
		reason string
	}
	journal := map[string]row{}
	h.w.journal.mu.Lock()
	for _, rows := range h.w.journal.rows {
		for _, r := range rows {
			var e discordgo.MessageEmbed
			if json.Unmarshal(r.card.Embed, &e) != nil {
				continue
			}
			journal[e.Title] = row{open: !r.dropped && r.card.MessageID == "", reason: r.reason}
		}
	}
	h.w.journal.mu.Unlock()

	counts := map[string]*RouteDelivery{}
	for _, r := range Deliveries.SnapshotAll() {
		if r.Route == "KILLFEED" {
			c := r
			counts[fmt.Sprint(r.ServerID)] = &c
		}
	}

	h.w.store.mu.Lock()
	rewards, deaths := map[string]int{}, map[string]int{}
	for id, n := range h.w.store.rewards {
		rewards[id] = n
	}
	for id, n := range h.w.store.deaths {
		deaths[id] = n
	}
	h.w.store.mu.Unlock()

	memoryOnly := map[string][]int{} // server name -> indexes into out.Cards
	for _, id := range stored {
		name := strings.SplitN(id, "-", 2)[0]
		c := hwCard{Server: name, ID: id, Rewards: rewards[id], Deaths: deaths[id]}
		s, j := inChannel[id], journal[id]
		switch {
		case s != nil && s.confirmed:
			c.Disposition, c.Channel = hwPosted, s.channel
		case s != nil:
			c.Disposition, c.Channel = hwUncertain, s.channel
		case j.reason == dropStaleAfterRestart:
			c.Disposition = hwExpired
		case j.reason == hwReasonHidden:
			c.Disposition = hwHidden
		case j.reason == hwReasonUnrouted:
			c.Disposition = hwUnrouted
		case j.reason != "":
			c.Disposition = hwDropped
		case j.open:
			c.Disposition = hwWaiting
		default:
			memoryOnly[name] = append(memoryOnly[name], len(out.Cards))
		}
		out.Cards = append(out.Cards, c)
	}
	for name, idx := range memoryOnly {
		r := counts[fmt.Sprint(byName[name].ID)]
		hidden, unrouted, dropped := int64(0), int64(0), int64(0)
		if r != nil {
			hidden, unrouted, dropped = r.Hidden, r.Unrouted, r.Dropped
		}
		for _, i := range idx {
			switch {
			case hidden > 0:
				out.Cards[i].Disposition = hwHidden
				hidden--
			case unrouted > 0:
				out.Cards[i].Disposition = hwUnrouted
				unrouted--
			case dropped > 0:
				out.Cards[i].Disposition = hwDropped
				dropped--
			default:
				out.Cards[i].Disposition = hwLost
			}
		}
	}
	sort.Slice(out.Cards, func(i, j int) bool { return out.Cards[i].ID < out.Cards[j].ID })
	return out
}

// count is the number of cards of server name ("" for all) in disposition d.
func (l hwLedger) count(name, d string) int {
	n := 0
	for _, c := range l.Cards {
		if (name == "" || c.Server == name) && c.Disposition == d {
			n++
		}
	}
	return n
}

// faults lists everything in the ledger that must never be: a lost card, a second reward or
// victim death, a card in another server's channel, a card twice, a card without an event.
func (l hwLedger) faults() []string {
	var out []string
	for _, c := range l.Cards {
		if c.Disposition == hwLost {
			out = append(out, c.ID+": stored, and its card is nowhere and counted nowhere")
		}
		if c.Rewards != 1 {
			out = append(out, fmt.Sprintf("%s: rewards ran %d times", c.ID, c.Rewards))
		}
		if c.Deaths != 1 {
			out = append(out, fmt.Sprintf("%s: %d victim deaths", c.ID, c.Deaths))
		}
	}
	if l.DuplicatePosts != 0 {
		out = append(out, fmt.Sprintf("%d duplicate posts", l.DuplicatePosts))
	}
	if l.WrongChannel != 0 {
		out = append(out, fmt.Sprintf("%d cards in another server's channel", l.WrongChannel))
	}
	if l.NotStored != 0 {
		out = append(out, fmt.Sprintf("%d cards without a stored event", l.NotStored))
	}
	return out
}

// String is the canonical form two runs are compared by: every event with its accounting and
// its card's disposition and destination, then the totals per server.
func (l hwLedger) String() string {
	var b strings.Builder
	for _, c := range l.Cards {
		fmt.Fprintf(&b, "%s rewards=%d deaths=%d card=%s", c.ID, c.Rewards, c.Deaths, c.Disposition)
		if c.Channel != "" {
			fmt.Fprintf(&b, " channel=%s", c.Channel)
		}
		b.WriteByte('\n')
	}
	for _, s := range hwServers() {
		fmt.Fprintf(&b, "server %s:", s.Name)
		for _, d := range []string{hwPosted, hwUncertain, hwWaiting, hwHidden, hwExpired, hwDropped, hwUnrouted, hwLost} {
			if n := l.count(s.Name, d); n > 0 {
				fmt.Fprintf(&b, " %s=%d", d, n)
			}
		}
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "duplicate_posts=%d wrong_channel=%d not_stored=%d\n", l.DuplicatePosts, l.WrongChannel, l.NotStored)
	return b.String()
}

// hwSeed plays the fixture's whole story and returns its ledger:
//
//	normal play   A and C take a handful of kills
//	no traffic    nothing happens on C for the rest of the run after its first kills
//	a burst       B takes 120 kills, far above the display limit of 50
//	a restart     A's worker is stopped and started again, then takes two more kills
//	slow neighbor a send of B is held while A keeps taking and posting kills
//	no route      M takes kills with no destination
func hwSeed(t *testing.T, mode string) hwLedger {
	t.Helper()
	b09Setup(t)
	h := newHWWorld(t, mode, 50)
	for _, s := range hwServers() {
		h.start(s)
	}
	// Normal play.
	h.play(hwA, 1, 5)
	h.settle(hwA)
	h.play(hwC, 1, 3)
	h.settle(hwC)
	// No destination.
	h.play(hwM, 1, 4)
	// A restart of A between two stretches of play.
	h.stop(hwA)
	h.start(hwA)
	h.play(hwA, 6, 7)
	h.settle(hwA)
	// A slow neighbor: B's next send is held while A goes on.
	h.w.mu.Lock()
	next := h.w.sends + 1
	h.w.mu.Unlock()
	var release func()
	if mode == FeedModeImmediate {
		release = h.w.holdSend(next)
		h.play(hwB, 1, 1)
		b09Recv(t, "B's send to begin", h.w.held)
		h.play(hwA, 8, 9) // A is not behind B: it posts while B is held
		h.settle(hwA)
		release()
		h.settle(hwB)
	} else {
		h.play(hwB, 1, 1)
		h.play(hwA, 8, 9)
	}
	// A burst on B.
	h.play(hwB, 2, 121)
	h.settle(hwB)
	h.stopAll()
	return h.ledger()
}

// The Phase 0 exit test: the same fixture run twice from identical starting state gives the same
// logical events, the same accounting and the same destinations, in both delivery modes.
func TestHardeningWorldIsDeterministic(t *testing.T) {
	for _, mode := range []string{FeedModeRotating, FeedModeImmediate} {
		t.Run(mode, func(t *testing.T) {
			var first, second string
			var ledger hwLedger
			t.Run("run 1", func(t *testing.T) { ledger = hwSeed(t, mode); first = ledger.String() })
			t.Run("run 2", func(t *testing.T) { second = hwSeed(t, mode).String() })
			if first != second {
				t.Fatalf("two runs from the same state differ:\n--- run 1\n%s--- run 2\n%s", first, second)
			}
			t.Logf("P0|%s|ledger\n%s", mode, first)
			if len(ledger.Cards) != 9+121+3+4 {
				t.Fatalf("stored events = %d, want 137", len(ledger.Cards))
			}
			if ledger.DuplicatePosts != 0 || ledger.WrongChannel != 0 || ledger.NotStored != 0 {
				t.Fatalf("the fixture must not duplicate or misplace a card:\n%s", first)
			}
			for _, c := range ledger.Cards {
				if c.Rewards != 1 || c.Deaths != 1 {
					t.Fatalf("%s: rewards %d, deaths %d, want 1 and 1", c.ID, c.Rewards, c.Deaths)
				}
			}
			// C is another guild's server: its cards are in its own channel and nowhere else.
			for _, c := range ledger.Cards {
				if c.Server == "C" && c.Channel != hwC.Channel {
					t.Fatalf("%s is in %q", c.ID, c.Channel)
				}
			}
		})
	}
}
