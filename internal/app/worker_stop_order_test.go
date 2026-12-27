package app

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// slowKillStore commits kills slowly, so a stop always finds events still queued.
type slowKillStore struct {
	mu    sync.Mutex
	kills int
	delay time.Duration
}

func (s *slowKillStore) UpsertPlayer(context.Context, int64, string, string, time.Time) (int64, error) {
	return 1, nil
}

func (s *slowKillStore) InsertKill(context.Context, repository.KillRecord) error {
	time.Sleep(s.delay)
	s.mu.Lock()
	s.kills++
	s.mu.Unlock()
	return nil
}

func (s *slowKillStore) InsertDeath(context.Context, repository.DeathRecord) error { return nil }

// stopOrderRun runs a persistence queue and a rotating kill feed the way a server worker does,
// stops them while kills are still queued, and returns committed kills, posted cards and the
// feed's ledger record. feedsStopAfterDrain selects the worker's stop order.
func stopOrderRun(t *testing.T, feedsStopAfterDrain bool) (committed, posted int, rec discord.RouteDelivery) {
	t.Helper()
	old := discord.Deliveries
	discord.Deliveries = &discord.DeliveryLedger{}
	t.Cleanup(func() { discord.Deliveries = old })

	const kills = 8
	api := &scopeTestDiscord{}
	store := &slowKillStore{delay: 15 * time.Millisecond}
	workerCtx, cancelWorker := context.WithCancel(context.Background())
	feedCtx, stopFeeds := context.WithCancel(context.WithoutCancel(workerCtx))
	if !feedsStopAfterDrain {
		feedCtx = workerCtx // the old wiring: the feed stops with the worker
	}
	feed := discord.NewRotatingFeed(api, nil, "", func(*discord.GuildSetup) string { return "" }, time.Hour, rotatingFeedBatchSize)
	feed.SetRouteChannelResolver(func() string { return "chan-A" })
	feed.SetDeliveryScope(discord.Deliveries.Activate(101))
	pq := killfeed.NewPersistenceQueueWithServerID(store, 1, 101, "svc")
	pq.SetKillPersistedHook(func(*killfeed.Event) { feed.Enqueue(&discordgo.MessageEmbed{Title: "kill"}) })

	feedDone, queueDone := make(chan struct{}), make(chan struct{})
	go func() { defer close(feedDone); feed.Run(feedCtx) }()
	for i := 0; i < kills; i++ {
		ev := &killfeed.Event{Type: killfeed.EventPlayerKill, Timestamp: time.Now().Add(time.Duration(i) * time.Second),
			Killer: &killfeed.PlayerRef{ID: "k", Name: "K"}, Victim: &killfeed.PlayerRef{ID: "v", Name: "V"}}
		if !pq.Enqueue(ev) {
			t.Fatalf("enqueue %d refused", i)
		}
	}
	go func() { defer close(queueDone); pq.Run(workerCtx) }()

	// The worker is stopped while most kills are still queued.
	time.Sleep(20 * time.Millisecond)
	cancelWorker()
	pq.Close()
	<-queueDone
	stopFeeds()
	select {
	case <-feedDone:
	case <-time.After(5 * time.Second):
		t.Fatal("feed did not stop")
	}
	store.mu.Lock()
	committed = store.kills
	store.mu.Unlock()
	api.mu.Lock()
	posted = api.n
	api.mu.Unlock()
	for _, r := range discord.Deliveries.SnapshotServer(101) {
		if r.Route == "KILLFEED" {
			rec = r
		}
	}
	return committed, posted, rec
}

// TestWorkerStopFlushesFeedsAfterPersistenceDrain: kills still queued when a worker stops are
// committed by the drain. Their cards must reach the feed's final flush. With the feed stopping
// at the same moment as the worker (the old order) the flush ran first and those cards were
// never posted.
func TestWorkerStopFlushesFeedsAfterPersistenceDrain(t *testing.T) {
	committed, posted, rec := stopOrderRun(t, true)
	if committed != 8 {
		t.Fatalf("the drain must commit every accepted kill, got %d of 8", committed)
	}
	if posted != committed || rec.Delivered != int64(committed) || rec.Dropped != 0 {
		t.Fatalf("committed %d kills but posted %d cards (ledger delivered=%d dropped=%d)", committed, posted, rec.Delivered, rec.Dropped)
	}
}

// TestOldStopOrderLosesCardsAndNowSaysSo documents the fault the order fixes: with the feed
// stopping together with the worker, cards for kills committed during the drain are not posted.
// They are at least counted as dropped now, so the loss is visible.
func TestOldStopOrderLosesCardsAndNowSaysSo(t *testing.T) {
	committed, posted, rec := stopOrderRun(t, false)
	if committed != 8 {
		t.Fatalf("the drain must commit every accepted kill, got %d of 8", committed)
	}
	if posted >= committed {
		t.Skipf("the race did not show this run (posted %d of %d)", posted, committed)
	}
	if rec.Delivered+rec.Dropped != int64(committed) {
		t.Fatalf("every card must be delivered or counted: delivered=%d dropped=%d committed=%d", rec.Delivered, rec.Dropped, committed)
	}
	t.Logf("old order: %d kills committed, %d cards posted, %d counted as dropped", committed, posted, rec.Dropped)
}

// TestFeedsStopByTheLimitWhenTheDrainIsSlow: a drain held up by a slow database must not keep
// the feeds from their final flush past the limit (a shutdown closes Discord soon after), and a
// quick drain still comes first.
func TestFeedsStopByTheLimitWhenTheDrainIsSlow(t *testing.T) {
	// Slow drain: stop fires at the limit, while the drain is still running.
	release := make(chan struct{})
	stopped := make(chan time.Time, 2)
	done := make(chan struct{})
	started := time.Now()
	go func() {
		defer close(done)
		stopFeedsAfter(30*time.Millisecond, func() { <-release }, func() { stopped <- time.Now() })
	}()
	select {
	case at := <-stopped:
		if d := at.Sub(started); d < 25*time.Millisecond {
			t.Fatalf("the feeds stopped after %v, before the limit: the drain was not given its time", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a drain that does not finish kept the feeds from ever stopping")
	}
	select {
	case <-done:
		t.Fatal("stopFeedsAfter must still wait for the drain itself")
	default:
	}
	close(release)
	<-done

	// Quick drain: stop comes after it, and the limit never fires early.
	var order []string
	stopFeedsAfter(time.Hour, func() { order = append(order, "drain") }, func() { order = append(order, "stop") })
	if len(order) != 2 || order[0] != "drain" || order[1] != "stop" {
		t.Fatalf("a quick drain must finish before the feeds stop, got %v", order)
	}
}

// TestLocationDrainNeverDelaysTheFeeds: the feeds stop as soon as the persistence drain is done,
// even while the location queue is still draining, and the worker still waits for that queue.
func TestLocationDrainNeverDelaysTheFeeds(t *testing.T) {
	release := make(chan struct{})
	stopped := make(chan struct{})
	done := make(chan struct{})
	var once sync.Once
	go func() {
		defer close(done)
		stopWorkerInOrder(time.Hour, func() {}, func() { once.Do(func() { close(stopped) }) }, func() { <-release })
	}()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("a location queue that is still draining held back the feeds' final flush")
	}
	select {
	case <-done:
		t.Fatal("the worker must still wait for the location queue")
	default:
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the worker did not stop after the location drain")
	}
}
