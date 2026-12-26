package discord

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Production hardening phase 2, section 3: a stop is bounded whichever call is stalled when it
// begins. p2Stall is p2Discord with one kind of call that never answers: it returns only when
// the context its request carries ends (a call that carries none is reported, and released after
// p2StallLimit so the test ends).

const p2StallLimit = 4 * time.Second

type p2Stall struct {
	*p2Discord
	sm        sync.Mutex
	kind      string
	began     chan struct{}
	beganOnce sync.Once
	released  bool
	unbounded []string // stalled calls that were not ended by their context
	late      []string // Discord calls that began after the stalled one was released
}

func (s *p2Stall) enter(kind string, options []discordgo.RequestOption) error {
	s.sm.Lock()
	if s.released {
		s.late = append(s.late, kind)
	}
	stall := s.kind == kind && !s.released
	s.sm.Unlock()
	if !stall {
		return nil
	}
	cfg := &discordgo.RequestConfig{Request: httptest.NewRequest(http.MethodPost, "/", nil).WithContext(context.Background())}
	for _, o := range options {
		o(cfg)
	}
	s.beganOnce.Do(func() { close(s.began) })
	var err error
	select {
	case <-cfg.Request.Context().Done():
		err = cfg.Request.Context().Err()
	case <-time.After(p2StallLimit):
		err = errB09NoReply
		s.sm.Lock()
		s.unbounded = append(s.unbounded, kind)
		s.sm.Unlock()
	}
	s.sm.Lock()
	s.released = true
	s.sm.Unlock()
	return err
}

func (s *p2Stall) ChannelWebhooks(c string, o ...discordgo.RequestOption) ([]*discordgo.Webhook, error) {
	if err := s.enter("discovery", o); err != nil {
		return nil, err
	}
	return s.p2Discord.ChannelWebhooks(c, o...)
}

func (s *p2Stall) WebhookCreate(c, n, a string, o ...discordgo.RequestOption) (*discordgo.Webhook, error) {
	if err := s.enter("create", o); err != nil {
		return nil, err
	}
	return s.p2Discord.WebhookCreate(c, n, a, o...)
}

func (s *p2Stall) WebhookExecute(id, tok string, wait bool, d *discordgo.WebhookParams, o ...discordgo.RequestOption) (*discordgo.Message, error) {
	if err := s.enter("webhook", o); err != nil {
		return nil, err
	}
	return s.p2Discord.WebhookExecute(id, tok, wait, d, o...)
}

func (s *p2Stall) ChannelMessageSendNonceOptions(c string, d *discordgo.MessageSend, nonce string, o ...discordgo.RequestOption) (*discordgo.Message, error) {
	if err := s.enter("send", o); err != nil {
		return nil, err
	}
	return s.p2Discord.ChannelMessageSendNonceOptions(c, d, nonce, o...)
}

func (s *p2Stall) ChannelMessageSendComplex(c string, d *discordgo.MessageSend, o ...discordgo.RequestOption) (*discordgo.Message, error) {
	return s.ChannelMessageSendNonceOptions(c, d, "", o...)
}

func (s *p2Stall) ChannelMessages(c string, limit int, before, after, around string, o ...discordgo.RequestOption) ([]*discordgo.Message, error) {
	if err := s.enter("history", o); err != nil {
		return nil, err
	}
	return s.p2Discord.ChannelMessages(c, limit, before, after, around, o...)
}

func (s *p2Stall) ChannelMessageDelete(c, id string, o ...discordgo.RequestOption) error {
	if err := s.enter("delete", o); err != nil {
		return err
	}
	return s.p2Discord.ChannelMessageDelete(c, id, o...)
}

func (s *p2Stall) ChannelMessagesBulkDelete(c string, ids []string, o ...discordgo.RequestOption) error {
	if err := s.enter("delete", o); err != nil {
		return err
	}
	return s.p2Discord.ChannelMessagesBulkDelete(c, ids, o...)
}

func (s *p2Stall) WebhookMessageDelete(h, tok, id string, o ...discordgo.RequestOption) error {
	if err := s.enter("webhook delete", o); err != nil {
		return err
	}
	return s.p2Discord.WebhookMessageDelete(h, tok, id, o...)
}

// p2StalledJournal is a journal whose chosen operation does not answer until its context ends.
type p2StalledJournal struct {
	*memJournal
	sm        sync.Mutex
	op        string
	began     chan struct{}
	beganOnce sync.Once
	waited    []time.Duration
}

func (j *p2StalledJournal) stall(ctx context.Context, op string) error {
	j.sm.Lock()
	on := j.op == op
	j.sm.Unlock()
	if !on {
		return nil
	}
	j.beganOnce.Do(func() { close(j.began) })
	began := time.Now()
	select {
	case <-ctx.Done():
	case <-time.After(p2StallLimit):
	}
	j.sm.Lock()
	j.waited = append(j.waited, time.Since(began))
	j.sm.Unlock()
	return ctx.Err()
}

func (j *p2StalledJournal) Record(ctx context.Context, key string, cards []repository.FeedCard) error {
	if err := j.stall(ctx, "record"); err != nil {
		return err
	}
	return j.memJournal.Record(ctx, key, cards)
}

// RecordAttempt: the record of a send attempt (Phase 2.1) is one more journal write on the way to
// a send, bounded like the others.
func (j *p2StalledJournal) RecordAttempt(ctx context.Context, key string, a repository.FeedAttempt, takeover bool) (bool, error) {
	if err := j.stall(ctx, "attempt"); err != nil {
		return false, err
	}
	return j.memJournal.RecordAttempt(ctx, key, a, takeover)
}

func (j *p2StalledJournal) MarkPosted(ctx context.Context, key, nonce, ch, id string, at time.Time) error {
	if err := j.stall(ctx, "posted"); err != nil {
		return err
	}
	return j.memJournal.MarkPosted(ctx, key, nonce, ch, id, at)
}

func (j *p2StalledJournal) MarkRemoved(ctx context.Context, key string, ids []string, at time.Time) error {
	if err := j.stall(ctx, "removed"); err != nil {
		return err
	}
	return j.memJournal.MarkRemoved(ctx, key, ids, at)
}

func p2StopBudget(t *testing.T, budget, grace time.Duration) {
	t.Helper()
	oldBudget, oldGrace := FeedStopBudget, feedStopJournalGrace
	FeedStopBudget, feedStopJournalGrace = budget, grace
	SetShutdownDeadline(time.Time{})
	t.Cleanup(func() { FeedStopBudget, feedStopJournalGrace = oldBudget, oldGrace })
}

// Each Discord call of a feed, stalled when the stop begins: the stop ends within its budget,
// the stalled call is ended by its own context, no Discord request starts afterwards, and the
// card that was not shown is still recorded for the next start.
func TestP2StopIsBoundedWhicheverDiscordCallIsStalled(t *testing.T) {
	cases := []struct {
		kind     string
		identity bool
		window   int // the feed's window; 1 makes the second card evict the first
		lostSend bool
	}{
		{kind: "discovery", identity: true, window: 50},
		{kind: "create", identity: true, window: 50},
		{kind: "webhook", identity: true, window: 50},
		{kind: "send", window: 50},
		{kind: "history", window: 50, lostSend: true},
		{kind: "delete", window: 1},
		{kind: "webhook delete", identity: true, window: 1},
	}
	for _, c := range cases {
		t.Run(c.kind, func(t *testing.T) {
			p2Setup(t)
			p2StopBudget(t, 150*time.Millisecond, 50*time.Millisecond)
			d := &p2Stall{p2Discord: newP2Discord(), began: make(chan struct{})}
			if c.lostSend {
				d.botScript = func(int) p2Verdict { return p2Timeout } // every send unanswered: the next pass looks
			}
			var api rotatingFeedAPI = d
			if c.identity {
				store := &fakeIdentityStore{identity: repository.FeedIdentitySettings{Enabled: true, Name: "Server One"}, ok: true}
				api = NewFeedIdentity(store).Sender(d, 1).(rotatingFeedAPI)
			}
			j := newMemJournal()
			f := NewRotatingFeed(api, nil, "", func(*GuildSetup) string { return "" }, time.Hour, c.window)
			f.SetRouteChannelResolver(func() string { return p2Channel })
			f.SetMode(FeedModeImmediate)
			f.SetDeliveryScope(Deliveries.Activate(1))
			f.SetJournal(j, "KILLFEED:1")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go f.Run(ctx)
			b09Recv(t, "the feed to start", f.Started())

			if c.window == 1 {
				// The first card is shown before anything stalls; the second must evict it.
				f.EnqueueDetected(p2Card(1), time.Now())
				b09Await(t, "the first card", func() bool { return len(d.shown()) == 1 })
			}
			d.sm.Lock()
			d.kind = c.kind
			d.sm.Unlock()
			f.EnqueueDetected(p2Card(2), time.Now())
			if c.lostSend {
				// The unanswered pass ends; the next one (here asked for, in production on the
				// retry timer) looks at the channel before sending again.
				b09Await(t, "the unanswered pass", func() bool { return f.Health().Uncertain == 1 })
				f.poke()
			}
			b09Recv(t, "the "+c.kind+" call to stall", d.began)

			began := time.Now()
			cancel()
			done := make(chan struct{})
			go func() { f.WaitDone(); close(done) }()
			select {
			case <-done:
			case <-time.After(p2StallLimit + 2*time.Second):
				t.Fatalf("the feed did not stop: a stalled %s call held it", c.kind)
			}
			if took := time.Since(began); took > 2*time.Second {
				t.Fatalf("the stop took %v with a budget of %v", took, FeedStopBudget)
			}
			d.sm.Lock()
			unbounded, late := d.unbounded, d.late
			d.sm.Unlock()
			if len(unbounded) != 0 {
				t.Fatalf("stalled calls that carried no deadline: %v", unbounded)
			}
			if len(late) != 0 {
				t.Fatalf("Discord requests began after the deadline: %v", late)
			}
			for _, s := range d.shown() {
				if s[:7] == "card-02" {
					t.Fatalf("card 2 was shown although its pass was stalled: %v", d.shown())
				}
			}
			open, _ := j.Open(context.Background(), "KILLFEED:1")
			waiting := 0
			for _, r := range open {
				if r.MessageID == "" {
					waiting++
				}
			}
			if waiting != 1 {
				t.Fatalf("%d cards recorded as waiting, want card 2 kept for the next start: %+v", waiting, open)
			}
		})
	}
}

// The journal does not answer. While the feed runs an operation is given feedJournalTimeout; a
// stop cuts that to its own deadline (plus feedStopJournalGrace), for the operation under way
// when it begins and for each one after it - until phase 2 every operation of a stopping feed
// could wait feedJournalTimeout in full.
func TestP2StopIsBoundedWhenTheJournalDoesNotAnswer(t *testing.T) {
	for _, op := range []string{"record", "attempt", "posted", "removed"} {
		t.Run(op, func(t *testing.T) {
			p2Setup(t)
			p2StopBudget(t, 150*time.Millisecond, 50*time.Millisecond)
			d := newP2Discord()
			j := &p2StalledJournal{memJournal: newMemJournal(), began: make(chan struct{})}
			window := 50
			if op == "removed" {
				window = 1
			}
			f := NewRotatingFeed(d, nil, "", func(*GuildSetup) string { return "" }, time.Hour, window)
			f.SetRouteChannelResolver(func() string { return p2Channel })
			f.SetMode(FeedModeImmediate)
			f.SetDeliveryScope(Deliveries.Activate(1))
			f.SetJournal(j, "KILLFEED:1")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go f.Run(ctx)
			b09Recv(t, "the feed to start", f.Started())
			if op == "removed" {
				f.Enqueue(p2Card(1))
				b09Await(t, "the first card", func() bool { return len(d.shown()) == 1 })
			}
			j.sm.Lock()
			j.op = op
			j.sm.Unlock()
			f.Enqueue(p2Card(2))
			b09Recv(t, "the journal's "+op+" to stall", j.began)

			// Only what is waited from here on is the stop's: an operation that ended before it
			// (the producer's own bounded attempt to record the card) is not.
			j.sm.Lock()
			j.waited = nil
			j.sm.Unlock()
			began := time.Now()
			cancel()
			done := make(chan struct{})
			go func() { f.WaitDone(); close(done) }()
			select {
			case <-done:
			case <-time.After(3 * p2StallLimit):
				t.Fatal("the feed did not stop")
			}
			took := time.Since(began)
			j.sm.Lock()
			waited := append([]time.Duration(nil), j.waited...)
			j.sm.Unlock()
			if took > 2*time.Second {
				t.Fatalf("the stop took %v with a budget of %v and a journal grace of %v; journal waits: %v", took, FeedStopBudget, feedStopJournalGrace, waited)
			}
			for _, w := range waited {
				if w > time.Second {
					t.Fatalf("a journal operation waited %v during the stop: %v", w, waited)
				}
			}
			t.Log(fmt.Sprintf("stop took %v; journal waits %v", took.Round(time.Millisecond), waited))
		})
	}
}
