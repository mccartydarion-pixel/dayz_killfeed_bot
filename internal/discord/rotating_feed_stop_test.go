package discord

import (
	"context"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

func stoppedFeed(t *testing.T, f *RotatingFeed) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() { defer close(done); f.Run(ctx) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("feed did not stop")
	}
}

// TestRotatingFeedCountsCardsItCanNoLongerPost: a card that reaches a rotating
// feed after its final flush is never posted (rotating cards live in memory
// only). It must be counted and visible, not silently forgotten.
func TestRotatingFeedCountsCardsItCanNoLongerPost(t *testing.T) {
	freshLedger(t)
	api := newScopedFeedAPI()
	channel := "chan-A"
	f := NewRotatingFeed(api, nil, "", func(*GuildSetup) string { return "" }, time.Hour, 50)
	f.SetRouteChannelResolver(func() string { return channel })
	f.SetDeliveryScope(Deliveries.Activate(101))
	f.Enqueue(&discordgo.MessageEmbed{Title: "before"})
	stoppedFeed(t, f)
	f.Enqueue(&discordgo.MessageEmbed{Title: "late-1"})
	f.Enqueue(&discordgo.MessageEmbed{Title: "late-2"})

	r, _ := serverRoute(t, 101, "KILLFEED")
	if r.Queued != 3 || r.Delivered != 1 || r.Dropped != 2 {
		t.Fatalf("queued=%d delivered=%d dropped=%d, want 3/1/2: every card is either delivered or counted", r.Queued, r.Delivered, r.Dropped)
	}
	if waiting, _ := f.Backlog(); waiting != 0 {
		t.Fatalf("a stopped feed must hold no cards it will never post, got %d", waiting)
	}
}

// TestRotatingFeedFailedFinalFlushIsCounted: cards the final flush could not
// post (Discord failing at shutdown) are counted as dropped.
func TestRotatingFeedFailedFinalFlushIsCounted(t *testing.T) {
	freshLedger(t)
	api := newScopedFeedAPI()
	channel := "chan-A"
	api.fault(channel, restErr(502, 0, ""))
	f := NewRotatingFeed(api, nil, "", func(*GuildSetup) string { return "" }, time.Hour, 50)
	f.SetRouteChannelResolver(func() string { return channel })
	f.SetDeliveryScope(Deliveries.Activate(101))
	f.Enqueue(&discordgo.MessageEmbed{Title: "a"})
	f.Enqueue(&discordgo.MessageEmbed{Title: "b"})
	stoppedFeed(t, f)
	r, _ := serverRoute(t, 101, "KILLFEED")
	if r.Queued != 2 || r.Delivered != 0 || r.Dropped != 2 || r.State() != "FAILING" {
		t.Fatalf("after a failed final flush: %+v", r)
	}
}

// TestImmediateFeedRecordsLateCardsForReplay: with a journal, a card that
// arrives after the feed stopped is recorded and posted by the next start -
// once, and nothing is counted as dropped.
func TestImmediateFeedRecordsLateCardsForReplay(t *testing.T) {
	freshLedger(t)
	noFaultPause(t)
	api := newScopedFeedAPI()
	channel := "chan-A"
	journal := newMemJournal()
	build := func() *RotatingFeed {
		f := NewRotatingFeed(api, nil, "", func(*GuildSetup) string { return "" }, time.Hour, 50)
		f.SetRouteChannelResolver(func() string { return channel })
		f.SetMode(FeedModeImmediate)
		f.SetJournal(journal, "KILLFEED:101")
		f.SetDeliveryScope(Deliveries.Activate(101))
		return f
	}
	first := build()
	stoppedFeed(t, first)
	first.Enqueue(&discordgo.MessageEmbed{Title: "late"})
	if api.posts[channel] != 0 {
		t.Fatal("a stopped feed must not post")
	}
	if r, _ := serverRoute(t, 101, "KILLFEED"); r.Dropped != 0 || r.Journaled != 1 {
		t.Fatalf("the late card must be recorded, not dropped: %+v", r)
	}

	second := build() // the next start
	stoppedFeed(t, second)
	if api.posts[channel] != 1 {
		t.Fatalf("the next start must post the recorded card exactly once, got %d posts", api.posts[channel])
	}
	third := build()
	stoppedFeed(t, third)
	if api.posts[channel] != 1 {
		t.Fatalf("a later start must not post it again, got %d posts", api.posts[channel])
	}
}
