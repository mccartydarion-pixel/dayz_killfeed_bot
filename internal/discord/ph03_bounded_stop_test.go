package discord

// Production hardening PH03: a stopping feed's last pass has one deadline. Waits that fit are
// waited in full, waits that do not are not begun, nothing is sent at or after the deadline,
// and what was not sent stays with the next owner.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// ph03FakeClock is the clock deadlines are read against in a test: deliverySleep moves it, so a
// test of many seconds of waiting runs in none.
type ph03FakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *ph03FakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// ph03Clock installs the fake clock. deliverySleep keeps whatever it did before (recording, in
// the B09 rig) and also moves the clock.
func ph03Clock(t *testing.T) *ph03FakeClock {
	t.Helper()
	c := &ph03FakeClock{t: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)}
	oldNow, oldSleep, oldBudget := deliveryNow, deliverySleep, FeedStopBudget
	deliveryNow = c.now
	deliverySleep = func(d time.Duration) {
		oldSleep(d)
		c.mu.Lock()
		c.t = c.t.Add(d)
		c.mu.Unlock()
	}
	SetShutdownDeadline(time.Time{})
	t.Cleanup(func() {
		deliveryNow, deliverySleep, FeedStopBudget = oldNow, oldSleep, oldBudget
		SetShutdownDeadline(time.Time{})
	})
	return c
}

func ph03Sum(waits []time.Duration) (total time.Duration) {
	for _, d := range waits {
		total += d
	}
	return total
}

// A Retry-After that fits before the deadline is waited in full; the first one that does not fit
// ends the pass. Rotating and immediate, with the deadline from the feed's own budget.
func TestPH03WaitsThatFitAreKeptAndTheRestDeferred(t *testing.T) {
	for _, mode := range []string{FeedModeRotating, FeedModeImmediate} {
		t.Run(mode, func(t *testing.T) {
			slept := b09Setup(t)
			clock := ph03Clock(t)
			w := newB09World()
			var sentAt []time.Time
			// Every card is rate limited once (Retry-After 2s) and accepted on the next try.
			w.script = func(n int, _ string, _ []string) b09Verdict {
				sentAt = append(sentAt, clock.now())
				if n%2 == 1 {
					return b09Verdict{kind: b09RateLimited, retryAfter: "2"}
				}
				return b09Verdict{}
			}
			w.cardsPerMessage = 1
			p := w.start(t, mode, 50)
			hold := w.holdSend(1)
			if mode == FeedModeRotating {
				hold() // a rotating feed sends nothing before its flush
			}
			p.acceptAll(1, 6)
			stopAt := clock.now()
			done := make(chan struct{})
			go func() { p.stop(); close(done) }()
			b09Await(t, "the stop to begin", func() bool { return !p.feed.stopDeadlineNow().IsZero() })
			hold()
			<-done

			// Budget 5s: card 1 waits 2s (t=2), card 2 waits 2s (t=4), card 3's wait would end at
			// t=6 - it does not fit, and nothing after it is tried.
			if got := ph03Sum(*slept); got != 4*time.Second {
				t.Fatalf("waited %v, want exactly 4s (two Retry-After of 2s): %v", got, *slept)
			}
			for _, at := range sentAt {
				if !at.Before(stopAt.Add(FeedStopBudget)) {
					t.Fatalf("a request at +%v, past the deadline", at.Sub(stopAt))
				}
			}
			if len(sentAt) != 5 {
				t.Fatalf("%d requests, want 5 (two cards in two tries each, one try of the third)", len(sentAt))
			}
			if got := w.visible(p.channel); len(got) != 2 || got[0] != b09ID(1) || got[1] != b09ID(2) {
				t.Fatalf("visible = %v, want the first two cards in order", got)
			}
			o := w.reconcile(p.channel, p.key, b09Ledger())
			b09WantClean(t, o)
			r := hwRecord(hwServer{ID: b09Server})
			if mode == FeedModeImmediate {
				// The four that did not fit are recorded and go out at the next start, in order,
				// each exactly once.
				if len(o.Waiting) != 4 || r.Deferred != 4 || r.Dropped != 0 {
					t.Fatalf("waiting %v, deferred %d, dropped %d", o.Waiting, r.Deferred, r.Dropped)
				}
				w.script = nil
				p2 := w.start(t, mode, 50)
				b09Await(t, "the deferred cards", func() bool { return len(w.visible(p2.channel)) == 6 })
				p2.stop()
				got := w.visible(p2.channel)
				for i, id := range got {
					if id != b09ID(i+1) {
						t.Fatalf("after the restart: %v", got)
					}
				}
				b09WantClean(t, w.reconcile(p2.channel, p2.key, b09Ledger()))
			} else if len(o.Posted)+len(o.Waiting)+o.Counted != 6 {
				t.Fatalf("6 cards: %s", o)
			}
		})
	}
}

// The process's shutdown deadline is the one clock: it replaces the feed's own budget, whether
// it is stricter or leaves more room.
func TestPH03ShutdownDeadlineIsTheOneClock(t *testing.T) {
	cases := []struct {
		name      string
		left      time.Duration
		wantWaits time.Duration
		wantShown int
	}{
		{"stricter than the feed's budget", time.Second, 0, 0},
		{"already passed", -time.Second, 0, 0},
		{"more room than the feed's budget", 11 * time.Second, 10 * time.Second, 5},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			slept := b09Setup(t)
			clock := ph03Clock(t)
			w := newB09World()
			requests := 0
			w.script = func(n int, _ string, _ []string) b09Verdict {
				requests++
				if n%2 == 1 {
					return b09Verdict{kind: b09RateLimited, retryAfter: "2"}
				}
				return b09Verdict{}
			}
			p := w.start(t, FeedModeRotating, 50)
			p.acceptAll(1, 6)
			SetShutdownDeadline(clock.now().Add(c.left))
			p.stop()
			if got := ph03Sum(*slept); got != c.wantWaits {
				t.Fatalf("waited %v, want %v", got, c.wantWaits)
			}
			if got := len(w.visible(p.channel)); got != c.wantShown {
				t.Fatalf("%d cards shown, want %d", got, c.wantShown)
			}
			if c.left < 0 && requests != 0 {
				t.Fatalf("%d requests after the deadline had passed", requests)
			}
			b09WantClean(t, w.reconcile(p.channel, p.key, b09Ledger()))
		})
	}
}

// ph03API is a Discord whose send blocks until the request's own context ends, as a hung HTTP
// request would.
type ph03API struct {
	mu       sync.Mutex
	started  chan struct{}
	contexts []context.Context
	retry    []bool
	sends    int
	block    bool
}

func (a *ph03API) config(options []discordgo.RequestOption) *discordgo.RequestConfig {
	cfg := &discordgo.RequestConfig{Request: httptest.NewRequest(http.MethodPost, "/", nil).WithContext(context.Background()), ShouldRetryOnRateLimit: true}
	for _, o := range options {
		o(cfg)
	}
	return cfg
}

func (a *ph03API) ChannelMessagesBulkDelete(string, []string, ...discordgo.RequestOption) error {
	return nil
}

func (a *ph03API) ChannelMessageSendComplex(_ string, data *discordgo.MessageSend, options ...discordgo.RequestOption) (*discordgo.Message, error) {
	cfg := a.config(options)
	ctx := cfg.Request.Context()
	a.mu.Lock()
	a.sends++
	a.contexts = append(a.contexts, ctx)
	a.retry = append(a.retry, cfg.ShouldRetryOnRateLimit)
	block := a.block
	a.mu.Unlock()
	if !block {
		return &discordgo.Message{ID: "m", Embeds: data.Embeds}, nil
	}
	select {
	case a.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (a *ph03API) ChannelMessageSendNonceOptions(channelID string, data *discordgo.MessageSend, _ string, options ...discordgo.RequestOption) (*discordgo.Message, error) {
	return a.ChannelMessageSendComplex(channelID, data, options...)
}

func (a *ph03API) ChannelMessageSendNonce(channelID string, data *discordgo.MessageSend, _ string) (*discordgo.Message, error) {
	return a.ChannelMessageSendComplex(channelID, data)
}

// A request that hangs is cancelled at the deadline, the feed stops on time, the card is kept
// (journalled), and the feed's context is over when Run returns: nothing can be sent late.
func TestPH03HungRequestIsCancelledAtTheDeadline(t *testing.T) {
	freshLedger(t)
	noFaultPause(t)
	old := FeedStopBudget
	FeedStopBudget = 150 * time.Millisecond
	SetShutdownDeadline(time.Time{})
	t.Cleanup(func() { FeedStopBudget = old })

	api := &ph03API{started: make(chan struct{}, 1), block: true}
	journal := newMemJournal()
	feed := NewRotatingFeed(api, nil, "", func(*GuildSetup) string { return "chan" }, time.Hour, 50)
	feed.SetRouteChannelResolver(func() string { return "chan" })
	feed.SetMode(FeedModeImmediate)
	feed.SetJournal(journal, "KILLFEED:1")
	feed.SetDeliveryScope(Deliveries.Activate(1))
	ctx, cancel := context.WithCancel(context.Background())
	go feed.Run(ctx)
	feed.Enqueue(&discordgo.MessageEmbed{Title: "hung"})
	b09Recv(t, "the request to start", api.started)

	began := time.Now()
	cancel()
	done := make(chan struct{})
	go func() { feed.WaitDone(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the feed did not stop: a hung request held it past its deadline")
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("the stop took %v with a budget of %v", took, FeedStopBudget)
	}
	if feed.Running() {
		t.Fatal("Running after Run returned")
	}
	api.mu.Lock()
	sends, contexts := api.sends, api.contexts
	api.mu.Unlock()
	if sends != 1 {
		t.Fatalf("%d requests: the hung one must not be repeated after the deadline", sends)
	}
	if contexts[0].Err() == nil {
		t.Fatal("the request's context was not cancelled")
	}
	// The card is still recorded as waiting, and counted as kept for the next start.
	open, _ := journal.Open(context.Background(), "KILLFEED:1")
	if len(open) != 1 || open[0].MessageID != "" {
		t.Fatalf("journal = %+v, want the card still waiting", open)
	}
	if r, _ := serverRoute(t, 1, "KILLFEED"); r.Deferred != 1 || r.Dropped != 0 || r.UnknownOutcomes != 1 {
		t.Fatalf("deferred %d dropped %d unknown outcomes %d", r.Deferred, r.Dropped, r.UnknownOutcomes)
	}
	// Nothing can leave late: the context any further request would carry is over.
	if cfg := api.config(feed.requestOptions()); cfg.Request.Context().Err() == nil {
		t.Fatal("after Run returned the feed's send context must be over")
	}
}

// While it runs, a feed leaves discordgo's own rate-limit handling alone; once it is stopping, a
// 429 must come back to it, so the deadline applies to that wait too.
func TestPH03StoppingFeedTakesRateLimitsItself(t *testing.T) {
	freshLedger(t)
	old := FeedStopBudget
	FeedStopBudget = 100 * time.Millisecond
	SetShutdownDeadline(time.Time{})
	t.Cleanup(func() { FeedStopBudget = old })
	api := &ph03API{started: make(chan struct{}, 1)}
	feed := NewRotatingFeed(api, nil, "", func(*GuildSetup) string { return "chan" }, time.Hour, 50)
	feed.SetRouteChannelResolver(func() string { return "chan" })
	feed.SetMode(FeedModeImmediate)
	ctx, cancel := context.WithCancel(context.Background())
	go feed.Run(ctx)
	feed.Enqueue(&discordgo.MessageEmbed{Title: "one"})
	b09Await(t, "the first card", func() bool { api.mu.Lock(); defer api.mu.Unlock(); return api.sends == 1 })
	if cfg := api.config(feed.requestOptions()); !cfg.ShouldRetryOnRateLimit || cfg.Request.Context().Err() != nil {
		t.Fatal("a running feed must not change discordgo's rate-limit handling")
	}
	api.mu.Lock()
	first := api.retry[0]
	api.mu.Unlock()
	if !first {
		t.Fatal("the running feed's request must leave discordgo's rate-limit handling on")
	}
	// Stopping: hold the last pass inside a request, and look at what that request carries.
	api.mu.Lock()
	api.block = true
	api.mu.Unlock()
	feed.Enqueue(&discordgo.MessageEmbed{Title: "two"})
	b09Recv(t, "the second request", api.started)
	cancel()
	b09Await(t, "the stop to begin", func() bool { return !feed.stopDeadlineNow().IsZero() })
	if cfg := api.config(feed.requestOptions()); cfg.ShouldRetryOnRateLimit {
		t.Fatal("a stopping feed must take a 429 itself, not let discordgo sleep on it")
	}
	feed.WaitDone()
}

// A wait that began before the stop is not sat through: it ends when the stop begins, and what
// is left of it is waited only if it fits.
func TestPH03WaitInProgressIsInterruptedByTheStop(t *testing.T) {
	freshLedger(t)
	noFaultPause(t)
	oldSleep, oldBudget, oldWindow := deliverySleep, FeedStopBudget, feedCoalesceWindow
	block := make(chan struct{})
	sleeping := make(chan time.Duration, 4)
	deliverySleep = func(d time.Duration) { sleeping <- d; <-block }
	FeedStopBudget = time.Second
	feedCoalesceWindow = 0
	SetShutdownDeadline(time.Time{})
	t.Cleanup(func() {
		close(block)
		deliverySleep, FeedStopBudget, feedCoalesceWindow = oldSleep, oldBudget, oldWindow
	})

	w := newB09World()
	w.script = func(int, string, []string) b09Verdict { return b09Verdict{kind: b09RateLimited, retryAfter: "9"} }
	p := w.start(t, FeedModeImmediate, 50)
	p.acceptAll(1, 1)
	if d := b09Recv(t, "the Retry-After wait", sleeping); d != 9*time.Second {
		t.Fatalf("waiting %v", d)
	}
	began := time.Now()
	done := make(chan struct{})
	go func() { p.stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stop sat through a wait that began before it")
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Fatalf("the stop took %v", took)
	}
	if w.sendCount() != 1 {
		t.Fatalf("%d requests: the card must not be sent again before its Retry-After", w.sendCount())
	}
	o := w.reconcile(p.channel, p.key, b09Ledger())
	b09WantClean(t, o)
	if len(o.Waiting) != 1 {
		t.Fatalf("the card must be kept for the next start: %s", o)
	}
}

// discordgo's own rate-limit error (what a 429 is when discordgo does not wait for it) is a rate
// limit with its Retry-After - never "no response".
func TestPH03RateLimitErrorIsARateLimit(t *testing.T) {
	err := error(&discordgo.RateLimitError{RateLimit: &discordgo.RateLimit{TooManyRequests: &discordgo.TooManyRequests{RetryAfter: 7 * time.Second}}})
	if got := ClassifyDeliveryError(err); got != DeliveryRateLimited {
		t.Fatalf("class = %s", got)
	}
	if got := DeliveryFaultKind(err); got != FaultRateLimited {
		t.Fatalf("kind = %s", got)
	}
	if got := retryAfter(err); got != 7*time.Second {
		t.Fatalf("retry after = %v", got)
	}
	joined := errors.Join(ErrDeliveryDeferred, err)
	if !errors.Is(joined, ErrDeliveryDeferred) || ClassifyDeliveryError(joined) != DeliveryRateLimited || retryAfter(joined) != 7*time.Second {
		t.Fatal("a deferred send keeps the failure that asked for the wait")
	}
}

// deliverBounded on its own: no attempt at or after the deadline, no wait that does not fit.
func TestPH03DeliverBounded(t *testing.T) {
	freshLedger(t)
	clock := ph03Clock(t)
	deadline := clock.now().Add(3 * time.Second)
	bound := deliveryBound{deadline: func() time.Time { return deadline }}
	calls := 0
	err := deliverBounded(DeliveryScope{}, "KILLFEED", "chan", bound, func() error {
		calls++
		return restErr(429, 0, "2")
	})
	// t=0 try, wait 2s; t=2 try, the next 2s would end at t=4: deferred.
	if !errors.Is(err, ErrDeliveryDeferred) || calls != 2 || clock.now().Sub(deadline) != -time.Second {
		t.Fatalf("err %v, calls %d, clock at deadline%+v", err, calls, clock.now().Sub(deadline))
	}
	calls = 0
	deadline = clock.now()
	if err := deliverBounded(DeliveryScope{}, "KILLFEED", "chan", bound, func() error { calls++; return nil }); !errors.Is(err, ErrDeliveryDeferred) || calls != 0 {
		t.Fatalf("at the deadline: err %v, calls %d", err, calls)
	}
	// No deadline: exactly the behaviour before.
	calls = 0
	if err := deliverBounded(DeliveryScope{}, "KILLFEED", "chan", deliveryBound{}, func() error { calls++; return restErr(429, 0, "9") }); err == nil || errors.Is(err, ErrDeliveryDeferred) || calls != 3 {
		t.Fatalf("unbounded: err %v, calls %d", err, calls)
	}
}

// Respect Retry-After while running too: a feed that was told "not for 30 seconds" sends nothing
// to Discord until they have passed, whatever wakes it, and then posts what it holds.
func TestPH03RunningFeedHoldsRequestsUntilRetryAfterHasPassed(t *testing.T) {
	b09Setup(t)
	clock := ph03Clock(t)
	w := newB09World()
	w.script = func(n int, _ string, _ []string) b09Verdict {
		if n == 1 {
			return b09Verdict{kind: b09RateLimited, retryAfter: "30"} // above the cap a send may block for
		}
		return b09Verdict{}
	}
	p := w.start(t, FeedModeImmediate, 50)
	p.acceptAll(1, 2)
	b09Await(t, "the refused request", func() bool { return hwRecord(hwServer{ID: b09Server}).Failed == 1 })
	for i := 0; i < 3; i++ {
		p.feed.poke()
		time.Sleep(20 * time.Millisecond)
	}
	if w.sendCount() != 1 {
		t.Fatalf("%d requests inside the Retry-After, want only the one that was refused", w.sendCount())
	}
	clock.mu.Lock()
	clock.t = clock.t.Add(31 * time.Second)
	clock.mu.Unlock()
	p.feed.poke()
	b09Await(t, "the cards after the Retry-After", func() bool { return len(w.visible(p.channel)) == 2 })
	p.stop()
	b09WantClean(t, w.reconcile(p.channel, p.key, b09Ledger()))
}
