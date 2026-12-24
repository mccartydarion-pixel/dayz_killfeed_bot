package discord

import (
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// scopedFeedAPI is a fake Discord whose channels can each be given a fault.
// Concurrency-safe; one instance stands for one bot session shared by every
// server in the process.
type scopedFeedAPI struct {
	mu     sync.Mutex
	faults map[string]error // channel id -> error every send returns
	posts  map[string]int   // channel id -> messages accepted
	next   int
}

func newScopedFeedAPI() *scopedFeedAPI {
	return &scopedFeedAPI{faults: map[string]error{}, posts: map[string]int{}}
}

func (f *scopedFeedAPI) fault(channelID string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.faults, channelID)
		return
	}
	f.faults[channelID] = err
}

func (f *scopedFeedAPI) ChannelMessagesBulkDelete(string, []string, ...discordgo.RequestOption) error {
	return nil
}

func (f *scopedFeedAPI) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.faults[channelID]; err != nil {
		return nil, err
	}
	f.next++
	f.posts[channelID]++
	return &discordgo.Message{ID: "m" + time.Duration(f.next).String(), Embeds: data.Embeds}, nil
}

// scopedFeed is one server's immediate-mode kill feed posting to channel (a
// pointer, so a test can move the route).
func scopedFeed(api rotatingFeedAPI, serverID int64, channel *string) *RotatingFeed {
	f := NewRotatingFeed(api, nil, "", func(*GuildSetup) string { return "" }, time.Hour, 50)
	f.SetRouteChannelResolver(func() string { return *channel })
	f.SetMode(FeedModeImmediate)
	f.SetDeliveryScope(Deliveries.Activate(serverID))
	return f
}

func kill(f *RotatingFeed, title string) {
	f.Enqueue(&discordgo.MessageEmbed{Title: title})
	f.postImmediate()
}

func serverRoute(t *testing.T, serverID int64, route string) (RouteDelivery, bool) {
	t.Helper()
	for _, r := range Deliveries.SnapshotServer(serverID) {
		if r.Route == route {
			return r, true
		}
	}
	return RouteDelivery{}, false
}

func noFaultPause(t *testing.T) {
	t.Helper()
	oldPause, oldRetry := feedFaultPause, feedRetryBase
	feedFaultPause, feedRetryBase = 0, time.Hour
	t.Cleanup(func() { feedFaultPause, feedRetryBase = oldPause, oldRetry })
}

// TestServerDeliveryHealthIsNotSharedBetweenServers is the first regression
// test of the core cleanup: two servers A and B in one guild and one process,
// each with its own killfeed channel. A has a permanent delivery fault, then B
// delivers. A must stay degraded with only its own channel and timestamps, and
// B must be healthy - in either order, through A's recovery, with a second
// guild's server alongside, and when both post to one shared channel.
func TestServerDeliveryHealthIsNotSharedBetweenServers(t *testing.T) {
	const serverA, serverB, serverOtherGuild = int64(101), int64(102), int64(201)
	unknownChannel := restErr(404, 10003, "")

	assertAFaultBHealthy := func(t *testing.T, chanA, chanB string) {
		t.Helper()
		a, ok := serverRoute(t, serverA, "KILLFEED")
		if !ok || a.State() != DeliveryConfigFault {
			t.Fatalf("server A must stay CONFIG_FAULT, got %+v (found=%v)", a, ok)
		}
		if a.ChannelID != chanA || a.Delivered != 0 || !a.LastSuccessAt.IsZero() || a.LastFailureAt.IsZero() {
			t.Fatalf("server A must carry only its own channel and timestamps, got %+v", a)
		}
		b, ok := serverRoute(t, serverB, "KILLFEED")
		if !ok || b.State() != "OK" {
			t.Fatalf("server B must be OK, got %+v (found=%v)", b, ok)
		}
		if b.ChannelID != chanB || b.Failed != 0 || b.ConsecutiveFailures != 0 || !b.LastFailureAt.IsZero() || b.LastError != "" || b.LastErrorClass != "" {
			t.Fatalf("server B must carry nothing of A's fault, got %+v", b)
		}
	}

	t.Run("A faults then B succeeds", func(t *testing.T) {
		freshLedger(t)
		noFaultPause(t)
		api := newScopedFeedAPI()
		chanA, chanB := "chan-A", "chan-B"
		api.fault(chanA, unknownChannel)
		feedA, feedB := scopedFeed(api, serverA, &chanA), scopedFeed(api, serverB, &chanB)
		kill(feedA, "a1")
		kill(feedB, "b1")
		assertAFaultBHealthy(t, chanA, chanB)
	})

	t.Run("B succeeds then A faults", func(t *testing.T) {
		freshLedger(t)
		noFaultPause(t)
		api := newScopedFeedAPI()
		chanA, chanB := "chan-A", "chan-B"
		api.fault(chanA, unknownChannel)
		feedA, feedB := scopedFeed(api, serverA, &chanA), scopedFeed(api, serverB, &chanB)
		kill(feedB, "b1")
		kill(feedA, "a1")
		assertAFaultBHealthy(t, chanA, chanB)
		// B keeps delivering; A keeps failing: still no leak either way.
		kill(feedB, "b2")
		kill(feedA, "a2")
		assertAFaultBHealthy(t, chanA, chanB)
	})

	t.Run("A recovers on its own evidence only", func(t *testing.T) {
		freshLedger(t)
		noFaultPause(t)
		api := newScopedFeedAPI()
		chanA, chanB := "chan-A", "chan-B"
		api.fault(chanA, unknownChannel)
		feedA, feedB := scopedFeed(api, serverA, &chanA), scopedFeed(api, serverB, &chanB)
		kill(feedA, "a1")
		for i := 0; i < 5; i++ {
			kill(feedB, "b")
		}
		assertAFaultBHealthy(t, chanA, chanB)
		api.fault(chanA, nil) // the owner repairs A's channel
		feedA.postImmediate() // A's waiting card goes out
		a, _ := serverRoute(t, serverA, "KILLFEED")
		if a.State() != "OK" || a.ChannelID != chanA || a.Delivered != 1 || a.Failed != 1 || a.LastSuccessAt.IsZero() {
			t.Fatalf("server A must recover from its own delivery, got %+v", a)
		}
		if b, _ := serverRoute(t, serverB, "KILLFEED"); b.Delivered != 5 || b.Failed != 0 {
			t.Fatalf("server B totals changed by A's recovery: %+v", b)
		}
	})

	t.Run("a second guild's server is untouched", func(t *testing.T) {
		freshLedger(t)
		noFaultPause(t)
		api := newScopedFeedAPI()
		chanA, chanB, chanC := "chan-A", "chan-B", "chan-C"
		api.fault(chanA, unknownChannel)
		feedA, feedB, feedC := scopedFeed(api, serverA, &chanA), scopedFeed(api, serverB, &chanB), scopedFeed(api, serverOtherGuild, &chanC)
		kill(feedA, "a1")
		kill(feedC, "c1")
		kill(feedB, "b1")
		assertAFaultBHealthy(t, chanA, chanB)
		c, ok := serverRoute(t, serverOtherGuild, "KILLFEED")
		if !ok || c.State() != "OK" || c.ChannelID != chanC || c.Failed != 0 || c.Delivered != 1 {
			t.Fatalf("other guild's server: %+v", c)
		}
		// And the fault moves to the other guild: A and B (first guild) recover
		// and stay healthy on their own evidence.
		api.fault(chanA, nil)
		api.fault(chanC, restErr(403, 50013, ""))
		feedA.postImmediate()
		kill(feedC, "c2")
		kill(feedB, "b2")
		if a, _ := serverRoute(t, serverA, "KILLFEED"); a.State() != "OK" {
			t.Fatalf("server A: %+v", a)
		}
		if b, _ := serverRoute(t, serverB, "KILLFEED"); b.State() != "OK" || b.Failed != 0 {
			t.Fatalf("server B: %+v", b)
		}
		if c, _ := serverRoute(t, serverOtherGuild, "KILLFEED"); c.State() != DeliveryConfigFault || c.ChannelID != chanC {
			t.Fatalf("other guild's server must now be the faulted one: %+v", c)
		}
	})

	t.Run("shared destination", func(t *testing.T) {
		// Both servers post to one channel. A posts through a sender that is
		// refused there (its own feed identity); B's is accepted.
		freshLedger(t)
		noFaultPause(t)
		shared := "chan-shared"
		apiA, apiB := newScopedFeedAPI(), newScopedFeedAPI()
		apiA.fault(shared, restErr(403, 50001, ""))
		feedA, feedB := scopedFeed(apiA, serverA, &shared), scopedFeed(apiB, serverB, &shared)
		kill(feedA, "a1")
		kill(feedB, "b1")
		assertAFaultBHealthy(t, shared, shared)
		kill(feedB, "b2")
		kill(feedA, "a2")
		assertAFaultBHealthy(t, shared, shared)
	})
}

// TestUnboundDeliveryNeverDescribesAServer: a result recorded without a server
// binding (guild-level sends, legacy callers) is visible in the process totals
// but can mark no server healthy or failing.
func TestUnboundDeliveryNeverDescribesAServer(t *testing.T) {
	freshLedger(t)
	noFaultPause(t)
	api := newScopedFeedAPI()
	chanA := "chan-A"
	api.fault(chanA, restErr(404, 10003, ""))
	feedA := scopedFeed(api, 101, &chanA)
	kill(feedA, "a1")

	// An unbound KILLFEED success, exactly what every publisher recorded before.
	if _, err := deliverMessage(&scriptedSender{}, "KILLFEED", "chan-legacy", &discordgo.MessageSend{}); err != nil {
		t.Fatal(err)
	}
	Deliveries.RecordSuccess("VERIFIED_ROLE")

	a, _ := serverRoute(t, 101, "KILLFEED")
	if a.State() != DeliveryConfigFault || a.ChannelID != chanA {
		t.Fatalf("an unbound success must not heal server A: %+v", a)
	}
	if got := Deliveries.SnapshotServer(102); len(got) != 0 {
		t.Fatalf("a server with no evidence must have none (unknown), got %+v", got)
	}
	if got := Deliveries.SnapshotServer(0); len(got) != 0 {
		t.Fatalf("server 0 is not a server: %+v", got)
	}
	for _, r := range Deliveries.SnapshotServer(101) {
		if r.Route == "VERIFIED_ROLE" || r.ChannelID == "chan-legacy" {
			t.Fatalf("unbound evidence leaked into a server's results: %+v", r)
		}
	}
	unbound := Deliveries.SnapshotUnbound()
	if len(unbound) != 2 || unbound[0].Route != "KILLFEED" || unbound[0].Delivered != 1 || unbound[1].Route != "VERIFIED_ROLE" {
		t.Fatalf("unbound records: %+v", unbound)
	}
}

// TestDeliveryTotalsCountEachDeliveryOnce: the per-route process total is the
// sum of every server's record, counted once, and is failing while any current
// record is.
func TestDeliveryTotalsCountEachDeliveryOnce(t *testing.T) {
	freshLedger(t)
	noFaultPause(t)
	api := newScopedFeedAPI()
	chanA, chanB := "chan-A", "chan-B"
	api.fault(chanA, restErr(404, 10003, ""))
	feedA, feedB := scopedFeed(api, 101, &chanA), scopedFeed(api, 102, &chanB)
	kill(feedA, "a1")
	kill(feedB, "b1")
	kill(feedB, "b2")
	if _, err := deliverMessage(&scriptedSender{}, "KILLFEED", "chan-legacy", &discordgo.MessageSend{}); err != nil {
		t.Fatal(err)
	}

	totals := Deliveries.SnapshotTotals()
	if len(totals) != 1 {
		t.Fatalf("one total per route, got %+v", totals)
	}
	k := totals[0]
	if k.Route != "KILLFEED" || k.ServerID != 0 || k.Delivered != 3 || k.Failed != 1 {
		t.Fatalf("total must count 3 delivered (2 B + 1 unbound) and 1 failed, got %+v", k)
	}
	if k.State() != DeliveryConfigFault || k.ChannelID != chanA {
		t.Fatalf("the total must show the failing record, got state=%s %+v", k.State(), k)
	}
	if k.Queued != 3 || k.Sent != 4 {
		t.Fatalf("stages: queued=%d sent=%d, want 3 queued and 4 requests", k.Queued, k.Sent)
	}
	if all := Deliveries.SnapshotAll(); len(all) != 3 || all[0].ServerID != 0 || all[1].ServerID != 101 || all[2].ServerID != 102 {
		t.Fatalf("SnapshotAll must keep one record per (server, route): %+v", all)
	}
}

// TestRouteChangeKeepsEvidenceWithItsServer: when a server's route moves to
// another channel, its record follows it; a neighbour is untouched.
func TestRouteChangeKeepsEvidenceWithItsServer(t *testing.T) {
	freshLedger(t)
	noFaultPause(t)
	api := newScopedFeedAPI()
	chanA, chanB := "chan-A-old", "chan-B"
	api.fault("chan-A-old", restErr(404, 10003, ""))
	feedA, feedB := scopedFeed(api, 101, &chanA), scopedFeed(api, 102, &chanB)
	kill(feedA, "a1")
	kill(feedB, "b1")
	if a, _ := serverRoute(t, 101, "KILLFEED"); a.State() != DeliveryConfigFault || a.ChannelID != "chan-A-old" {
		t.Fatalf("before the move: %+v", a)
	}
	chanA = "chan-A-new" // the owner re-routes A's killfeed
	feedA.postImmediate()
	a, _ := serverRoute(t, 101, "KILLFEED")
	if a.State() != "OK" || a.ChannelID != "chan-A-new" || a.Delivered != 1 || a.Failed != 1 {
		t.Fatalf("after the move A must be OK on its new channel with its history kept: %+v", a)
	}
	if b, _ := serverRoute(t, 102, "KILLFEED"); b.ChannelID != chanB || b.Delivered != 1 || b.Failed != 0 {
		t.Fatalf("server B: %+v", b)
	}
}

// TestStoppedWorkerLeavesNoHealthEvidence: once a server's worker has stopped,
// what it recorded is no longer evidence about the server (unknown, neither
// healthy nor failing), a callback that outlives it changes nothing, and the
// next run starts from its own results. Totals are never lost.
func TestStoppedWorkerLeavesNoHealthEvidence(t *testing.T) {
	freshLedger(t)
	unavailable := restErr(503, 0, "")

	first := Deliveries.Activate(101)
	Deliveries.recordSuccess(first, "KILLFEED", "chan-A")
	Deliveries.recordFailure(first, "KILLFEED", "chan-A", DeliveryTransient, unavailable)
	Deliveries.recordCleanup(first, "KILLFEED", 1, 3)
	if a, ok := serverRoute(t, 101, "KILLFEED"); !ok || a.State() != "FAILING" || a.OrphanedCards != 3 {
		t.Fatalf("running worker: %+v", a)
	}

	Deliveries.Retire(first) // the worker stops
	if got := Deliveries.SnapshotServer(101); len(got) != 0 {
		t.Fatalf("a stopped worker must leave no evidence, got %+v", got)
	}
	// A send still in flight when the worker stopped reports late.
	Deliveries.recordSuccess(first, "KILLFEED", "chan-A")
	Deliveries.recordFailure(first, "HITFEED", "chan-hit", DeliveryTransient, unavailable)
	if got := Deliveries.SnapshotServer(101); len(got) != 0 {
		t.Fatalf("a stale callback must not revive the record, got %+v", got)
	}
	total := Deliveries.SnapshotTotals()
	if len(total) != 2 || total[1].Route != "KILLFEED" || total[1].Delivered != 2 || total[1].Failed != 1 || total[1].State() != "IDLE" {
		t.Fatalf("totals must keep the counts without a current state: %+v", total)
	}

	second := Deliveries.Activate(101) // the worker starts again
	if got := Deliveries.SnapshotServer(101); len(got) != 0 {
		t.Fatalf("a new run has no evidence until it reports, got %+v", got)
	}
	// The old run's callback arrives after the new run started.
	Deliveries.recordFailure(first, "KILLFEED", "chan-A", DeliveryTransient, unavailable)
	Deliveries.Retire(first) // and so does its (late) retirement
	if got := Deliveries.SnapshotServer(101); len(got) != 0 {
		t.Fatalf("the old run must not write the new run's state, got %+v", got)
	}
	Deliveries.recordSuccess(second, "KILLFEED", "chan-A2")
	a, ok := serverRoute(t, 101, "KILLFEED")
	if !ok || a.State() != "OK" || a.ChannelID != "chan-A2" || a.ConsecutiveFailures != 0 || a.LastError != "" || !a.LastFailureAt.IsZero() || a.OrphanedCards != 0 {
		t.Fatalf("the new run's record must hold only its own state: %+v", a)
	}
	if a.Delivered != 3 || a.Failed != 2 {
		t.Fatalf("the server's totals must span runs: %+v", a)
	}
	if _, ok := serverRoute(t, 101, "HITFEED"); ok {
		t.Fatal("a route the new run never used must stay absent")
	}
}

// TestDeliveryStagesAreDistinct: queued, recorded in the journal, sent and
// accepted are separate counts, so a waiting card is never read as delivered.
func TestDeliveryStagesAreDistinct(t *testing.T) {
	freshLedger(t)
	noFaultPause(t)
	api := newScopedFeedAPI()
	chanA := "chan-A"
	api.fault(chanA, restErr(502, 0, "")) // transient: every attempt is a request
	journal := newMemJournal()
	feedA := scopedFeed(api, 101, &chanA)
	feedA.SetJournal(journal, "KILLFEED:101")
	feedA.SetMaxCardsPerMessage(1)
	oldWindow := feedCoalesceWindow
	feedCoalesceWindow = 0
	defer func() { feedCoalesceWindow = oldWindow }()

	feedA.Enqueue(&discordgo.MessageEmbed{Title: "a1"})
	feedA.Enqueue(&discordgo.MessageEmbed{Title: "a2"})
	feedA.postImmediate()
	a, _ := serverRoute(t, 101, "KILLFEED")
	if a.Queued != 2 || a.Journaled != 2 || a.Sent != int64(deliveryAttempts) || a.Delivered != 0 || a.Failed != 1 || a.State() != "FAILING" {
		t.Fatalf("while failing: %+v", a)
	}
	api.fault(chanA, nil)
	feedA.postImmediate()
	a, _ = serverRoute(t, 101, "KILLFEED")
	if a.Queued != 2 || a.Journaled != 2 || a.Delivered != 2 || a.Sent != int64(deliveryAttempts)+2 || a.State() != "OK" {
		t.Fatalf("after recovery: %+v", a)
	}
}

// TestGuildWideFeedBindsOnlySingleServerMessages: a guild-wide feed's message
// about one server is recorded under that server; one mixing servers under none.
func TestGuildWideFeedRecordsAMessageUnderEveryServerItCarries(t *testing.T) {
	freshLedger(t)
	owners := channelOwners{}
	owners.add("chan-one", 101)
	owners.add("chan-one", 101)
	owners.add("chan-mixed", 102)
	owners.add("chan-mixed", 101)
	owners.add("chan-none", 0)
	ids := func(scopes []DeliveryScope) []int64 {
		out := []int64{}
		for _, s := range scopes {
			out = append(out, s.ServerID())
		}
		return out
	}
	if got := ids(owners.scopes("chan-one")); len(got) != 1 || got[0] != 101 {
		t.Fatalf("single-server channel: %v", got)
	}
	if got := ids(owners.scopes("chan-mixed")); len(got) != 2 || got[0] != 101 || got[1] != 102 {
		t.Fatalf("a shared channel belongs to both servers, lowest first: %v", got)
	}
	for _, ch := range []string{"chan-none", "chan-unseen"} {
		if got := owners.scopes(ch); len(got) != 1 || got[0] != (DeliveryScope{}) {
			t.Fatalf("%s must carry no server binding, got %+v", ch, got)
		}
	}
}

// TestSharedChannelFaultShowsOnBothServers: two servers of one guild post an
// economy batch to one channel the bot can no longer use. Both servers' health
// must show the fault (it used to be recorded under no server at all), the
// process totals must count the request once, and a later success clears both.
func TestSharedChannelFaultShowsOnBothServers(t *testing.T) {
	freshLedger(t)
	api := newScopedFeedAPI()
	api.fault("chan-shared", restErr(403, 50013, ""))
	owners := channelOwners{}
	owners.add("chan-shared", 101)
	owners.add("chan-shared", 102)
	send := func() {
		_, _ = deliverMessageShared(owners.scopes("chan-shared"), api, "ECONOMY_FEED", "chan-shared", &discordgo.MessageSend{})
	}
	send()
	for _, id := range []int64{101, 102} {
		r, ok := serverRoute(t, id, "ECONOMY_FEED")
		if !ok || r.State() != DeliveryConfigFault || r.ChannelID != "chan-shared" {
			t.Fatalf("server %d must show the shared channel's fault: %+v", id, r)
		}
	}
	if got := Deliveries.SnapshotUnbound(); len(got) != 0 {
		t.Fatalf("nothing may be recorded under no server: %+v", got)
	}
	totals := Deliveries.SnapshotTotals()
	if len(totals) != 1 || totals[0].Failed != 1 || totals[0].Sent != 1 {
		t.Fatalf("the request must be counted once in the totals: %+v", totals)
	}
	api.fault("chan-shared", nil)
	send()
	for _, id := range []int64{101, 102} {
		if r, _ := serverRoute(t, id, "ECONOMY_FEED"); r.ConsecutiveFailures != 0 || r.State() == DeliveryConfigFault || r.LastSuccessAt.IsZero() {
			t.Fatalf("server %d must be clear after the channel works again: %+v", id, r)
		}
	}
	if totals := Deliveries.SnapshotTotals(); totals[0].Delivered != 1 {
		t.Fatalf("the delivery must be counted once: %+v", totals)
	}
}

// TestConfigFaultOutlivesAWorkerRestart: a deleted killfeed channel stays
// deleted when the server's worker restarts. The fault remains the server's
// evidence, marked as carried, through the stop, the new start and cards being
// queued, until the new run's own first result: a success clears it, a failure
// replaces it and starts its own count.
func TestConfigFaultOutlivesAWorkerRestart(t *testing.T) {
	freshLedger(t)
	unknownChannel := restErr(404, 10003, "")
	first := Deliveries.Activate(101)
	Deliveries.recordFailure(first, "KILLFEED", "chan-A", DeliveryConfigFault, unknownChannel)
	Deliveries.recordFailure(first, "KILLFEED", "chan-A", DeliveryConfigFault, unknownChannel)
	Deliveries.recordFailure(first, "HITFEED", "chan-hit", DeliveryTransient, restErr(503, 0, ""))

	carried := func(when string) RouteDelivery {
		t.Helper()
		got := Deliveries.SnapshotServer(101)
		if len(got) != 1 || got[0].Route != "KILLFEED" || got[0].State() != DeliveryConfigFault || !got[0].Carried || got[0].ChannelID != "chan-A" {
			t.Fatalf("%s: only the configuration fault must remain, marked carried: %+v", when, got)
		}
		return got[0]
	}
	Deliveries.Retire(first)
	carried("worker stopped")
	second := Deliveries.Activate(101)
	carried("worker restarted")
	Deliveries.recordQueued(second, "KILLFEED", 1)
	Deliveries.recordSent(second, "KILLFEED")
	carried("a card is queued and a request is on its way")
	for _, total := range Deliveries.SnapshotTotals() {
		if total.Route == "KILLFEED" && total.State() != DeliveryConfigFault {
			t.Fatalf("the process total must show the carried fault too: %+v", total)
		}
	}

	Deliveries.recordFailure(second, "KILLFEED", "chan-A", DeliveryConfigFault, unknownChannel)
	r, _ := serverRoute(t, 101, "KILLFEED")
	if r.Carried || r.ConsecutiveFailures != 1 || r.State() != DeliveryConfigFault {
		t.Fatalf("the new run's failure must replace the carried one and count from one: %+v", r)
	}

	third := func() DeliveryScope { Deliveries.Retire(second); return Deliveries.Activate(101) }()
	carried("second restart")
	Deliveries.recordSuccess(third, "KILLFEED", "chan-B")
	r, _ = serverRoute(t, 101, "KILLFEED")
	if r.Carried || r.State() != "OK" || r.ChannelID != "chan-B" || r.ConsecutiveFailures != 0 {
		t.Fatalf("a delivery by the new run must clear the carried fault: %+v", r)
	}
}
