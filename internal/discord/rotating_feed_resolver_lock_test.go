package discord

import (
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// TestEnqueueNeverWaitsOnRouteLookup: the feed's route lookup can be a slow
// database read. While it is in progress, queuing a card - which happens on
// the persistence path of the ADM pipeline - must return at once.
func TestEnqueueNeverWaitsOnRouteLookup(t *testing.T) {
	freshLedger(t)
	noFaultPause(t)
	api := newScopedFeedAPI()
	entered, release := make(chan struct{}, 8), make(chan struct{})
	f := NewRotatingFeed(api, nil, "", func(*GuildSetup) string { return "" }, time.Hour, 50)
	f.SetRouteChannelResolver(func() string {
		entered <- struct{}{}
		<-release
		return "chan-A"
	})
	f.SetMode(FeedModeImmediate)
	f.SetDeliveryScope(Deliveries.Activate(101))
	f.Enqueue(&discordgo.MessageEmbed{Title: "first"})

	posting := make(chan struct{})
	go func() { defer close(posting); f.postImmediate() }()
	<-entered // the lookup is now blocked

	queued := make(chan struct{})
	go func() {
		defer close(queued)
		f.Enqueue(&discordgo.MessageEmbed{Title: "second"})
	}()
	select {
	case <-queued:
	case <-time.After(time.Second):
		close(release)
		<-posting
		t.Fatal("Enqueue waited on the route lookup: a slow lookup stalls the persistence path")
	}
	close(release)
	select {
	case <-posting:
	case <-time.After(3 * time.Second):
		t.Fatal("postImmediate did not finish")
	}
	// Order is kept and both cards go out, to the channel that was resolved.
	f.postImmediate()
	if r, _ := serverRoute(t, 101, "KILLFEED"); r.Delivered != 2 || r.ChannelID != "chan-A" {
		t.Fatalf("both cards must be delivered in order: %+v", r)
	}
}
