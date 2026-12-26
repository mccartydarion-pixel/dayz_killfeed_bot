package app

// Production hardening PH03: the shutdown has one deadline. These tests run App.shutdownWithin
// with a small budget against real feeds on a fake Discord.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
)

// ph03Discord accepts sends; with stuck set, a send never returns (a request that ignores its
// context, as one asleep inside the HTTP client's rate limiter would).
type ph03Discord struct {
	mu      sync.Mutex
	sent    []time.Time
	stuck   chan struct{}
	entered chan struct{}
}

func (d *ph03Discord) ChannelMessagesBulkDelete(string, []string, ...discordgo.RequestOption) error {
	return nil
}

func (d *ph03Discord) ChannelMessageSendComplex(_ string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	d.mu.Lock()
	d.sent = append(d.sent, time.Now())
	stuck := d.stuck
	d.mu.Unlock()
	if stuck != nil {
		select {
		case d.entered <- struct{}{}:
		default:
		}
		<-stuck
	}
	return &discordgo.Message{ID: "m", Embeds: data.Embeds}, nil
}

func ph03Feed(t *testing.T, a *App, api *ph03Discord, mode string) (*discord.RotatingFeed, context.CancelFunc) {
	t.Helper()
	feed := discord.NewRotatingFeed(api, nil, "", func(*discord.GuildSetup) string { return "chan" }, time.Hour, 50)
	feed.SetRouteChannelResolver(func() string { return "chan" })
	feed.SetMode(mode)
	ctx, cancel := context.WithCancel(context.Background())
	go feed.Run(ctx)
	a.addRotatingFeed(feed)
	return feed, cancel
}

func TestPH03ShutdownEndsAtItsOneDeadline(t *testing.T) {
	t.Cleanup(func() { discord.SetShutdownDeadline(time.Time{}) })

	t.Run("a healthy feed is flushed and reported so", func(t *testing.T) {
		a := &App{}
		api := &ph03Discord{}
		feed, stop := ph03Feed(t, a, api, discord.FeedModeRotating)
		feed.Enqueue(&discordgo.MessageEmbed{Title: "one"})
		a.cancel = stop
		report := a.shutdownWithin(3*time.Second, 2*time.Second)
		if !report.FeedsFlushed || report.FeedsStillRunning != 0 || report.OverBudget || len(api.sent) != 1 {
			t.Fatalf("report %+v, sends %d", report, len(api.sent))
		}
	})

	t.Run("a feed that cannot finish does not hold the process and is not reported as flushed", func(t *testing.T) {
		a := &App{}
		api := &ph03Discord{stuck: make(chan struct{}), entered: make(chan struct{}, 1)}
		t.Cleanup(func() { close(api.stuck) })
		feed, stop := ph03Feed(t, a, api, discord.FeedModeImmediate)
		feed.Enqueue(&discordgo.MessageEmbed{Title: "stuck"})
		select {
		case <-api.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the request never started")
		}
		a.cancel = stop
		const budget = 400 * time.Millisecond
		began := time.Now()
		report := a.shutdownWithin(budget, 300*time.Millisecond)
		took := time.Since(began)
		// Measured: the whole call, not just the waits it made.
		if took > budget+time.Second {
			t.Fatalf("the shutdown took %v with a budget of %v", took, budget)
		}
		if report.FeedsFlushed || report.FeedsStillRunning != 1 || report.OverBudget {
			t.Fatalf("an unfinished flush must be reported as unfinished, with the feed still running: %+v", report)
		}
		if !feed.Running() {
			t.Fatal("the fixture's feed should still be inside its request")
		}
	})

	t.Run("the feeds get their deadline from the shutdown's own start", func(t *testing.T) {
		a := &App{}
		began := time.Now()
		a.shutdownWithin(1500*time.Millisecond, shutdownFeedMargin+200*time.Millisecond)
		// A feed stopping now would read the process deadline: before the worker stop ran out.
		api := &ph03Discord{}
		feed, stop := ph03Feed(t, &App{}, api, discord.FeedModeRotating)
		feed.Enqueue(&discordgo.MessageEmbed{Title: "late"})
		time.Sleep(250 * time.Millisecond) // past the feeds' deadline of that shutdown
		stop()
		feed.WaitDone()
		if len(api.sent) != 0 {
			t.Fatalf("a feed stopping after the shutdown's feed deadline (%v ago) must send nothing", time.Since(began))
		}
	})
}

// Queue closes are waited for together, against the deadline, and a wait that runs out says so.
func TestPH03WaitAllBounded(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	var mu sync.Mutex
	called := map[int]bool{}
	began := time.Now()
	ok := waitAllBounded(3, 100*time.Millisecond, func(i int) {
		mu.Lock()
		called[i] = true
		mu.Unlock()
		if i == 0 {
			<-block // one that never returns must not keep the others from being asked
		}
	})
	if ok || time.Since(began) > time.Second {
		t.Fatalf("ok %v after %v", ok, time.Since(began))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(called) != 3 {
		t.Fatalf("every one must be asked even when the first blocks: %v", called)
	}
	if !waitAllBounded(0, 0, nil) {
		t.Fatal("nothing to wait for is done")
	}
}
