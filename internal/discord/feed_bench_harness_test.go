//go:build feedbench

package discord

// Local load harness for the kill path: persistence queue -> card queue -> Discord.
// Synthetic only: a fake store, a fake Discord and a fake route lookup, no network.
// It uses only API that exists before and after the core cleanup, so the same file
// runs on both checkouts under identical load:
//
//	go test -tags feedbench -run TestFeedBenchHarness -count=1 -v ./internal/discord
//
// Timings from fakes say nothing about production latency. They compare the two
// code versions under the same synthetic load, and check that nothing goes missing.

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

type benchStore struct {
	calls   atomic.Int64
	kills   atomic.Int64
	latency time.Duration
}

func (s *benchStore) UpsertPlayer(context.Context, int64, string, string, time.Time) (int64, error) {
	s.calls.Add(1)
	time.Sleep(s.latency)
	return 1, nil
}

func (s *benchStore) InsertKill(context.Context, repository.KillRecord) error {
	s.calls.Add(1)
	time.Sleep(s.latency)
	s.kills.Add(1)
	return nil
}

func (s *benchStore) InsertDeath(context.Context, repository.DeathRecord) error {
	s.calls.Add(1)
	return nil
}

type benchDiscord struct {
	mu       sync.Mutex
	latency  map[string]time.Duration
	accepted map[string][]string // channel -> card titles in arrival order
	requests atomic.Int64
	next     int
	onAccept func(title string, at time.Time)
}

func (d *benchDiscord) ChannelMessagesBulkDelete(string, []string, ...discordgo.RequestOption) error {
	d.requests.Add(1)
	return nil
}

func (d *benchDiscord) ChannelMessageDelete(string, string, ...discordgo.RequestOption) error {
	d.requests.Add(1)
	return nil
}

func (d *benchDiscord) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	d.requests.Add(1)
	d.mu.Lock()
	lat := d.latency[channelID]
	d.mu.Unlock()
	time.Sleep(lat)
	now := time.Now()
	d.mu.Lock()
	d.next++
	id := "m" + strconv.Itoa(d.next)
	for _, e := range data.Embeds {
		d.accepted[channelID] = append(d.accepted[channelID], e.Title)
	}
	d.mu.Unlock()
	for _, e := range data.Embeds {
		d.onAccept(e.Title, now)
	}
	return &discordgo.Message{ID: id, Embeds: data.Embeds}, nil
}

type benchServer struct {
	id      int64
	guild   int64
	channel string
	store   *benchStore
	pq      *killfeed.PersistenceQueue
	feed    *RotatingFeed
	// enqueueNs is how long each card-queue call took on the persistence path.
	enqMu     sync.Mutex
	enqueueNs []time.Duration
	// commitWall is how long the server took to commit all of its kills.
	commitWall time.Duration
}

type benchScenario struct {
	name        string
	mode        string
	kills       int           // per server
	gap         time.Duration // between kills on one server; 0 = one burst
	slowServer  int           // index of the slow neighbour, -1 for none
	slowDiscord time.Duration
	slowLookup  time.Duration
}

type benchResult struct {
	perServer map[int64][]time.Duration // accepted-card latency, persistence enqueue -> Discord accepted
	enqueue   map[int64][]time.Duration
	committed map[int64]int64
	wall      map[int64]time.Duration
	accepted  map[int64]int
	wrong     int // cards accepted in a channel that is not their server's
	dupes     int
	waiting   int
	storeCall int64
	requests  int64
	worstAge  time.Duration
}

func benchPct(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	i := int(float64(len(s))*p+0.5) - 1
	if i < 0 {
		i = 0
	}
	if i >= len(s) {
		i = len(s) - 1
	}
	return s[i]
}

func runBenchScenario(t *testing.T, sc benchScenario) benchResult {
	t.Helper()
	old := Deliveries
	Deliveries = &DeliveryLedger{}
	defer func() { Deliveries = old }()
	oldWindow := feedCoalesceWindow
	defer func() { feedCoalesceWindow = oldWindow }()

	var mu sync.Mutex
	started := map[string]time.Time{}
	latency := map[int64][]time.Duration{}
	seen := map[string]int{}
	api := &benchDiscord{latency: map[string]time.Duration{}, accepted: map[string][]string{}}
	api.onAccept = func(title string, at time.Time) {
		var sid int64
		fmt.Sscanf(title, "s%d-", &sid)
		mu.Lock()
		seen[title]++
		if st, ok := started[title]; ok && seen[title] == 1 {
			latency[sid] = append(latency[sid], at.Sub(st))
		}
		mu.Unlock()
	}

	// Two servers of one guild, one of a second guild, each with its own channel.
	servers := []*benchServer{{id: 101, guild: 1, channel: "chan-101"}, {id: 102, guild: 1, channel: "chan-102"}, {id: 201, guild: 2, channel: "chan-201"}}
	ctx, cancel := context.WithCancel(context.Background())
	feedCtx, stopFeeds := context.WithCancel(context.Background())
	var feedsDone, queuesDone sync.WaitGroup
	for i, s := range servers {
		s := s
		s.store = &benchStore{latency: 200 * time.Microsecond}
		lookup := time.Duration(0)
		if i == sc.slowServer {
			api.latency[s.channel] = sc.slowDiscord
			lookup = sc.slowLookup
		}
		s.feed = NewRotatingFeed(api, nil, "", func(*GuildSetup) string { return "" }, time.Hour, 50)
		s.feed.SetRouteChannelResolver(func() string { time.Sleep(lookup); return s.channel })
		s.feed.SetMode(sc.mode)
		s.pq = killfeed.NewPersistenceQueueWithServerID(s.store, s.guild, s.id, "svc")
		s.pq.SetKillPersistedHook(func(ev *killfeed.Event) {
			t0 := time.Now()
			s.feed.Enqueue(&discordgo.MessageEmbed{Title: ev.Weapon})
			d := time.Since(t0)
			s.enqMu.Lock()
			s.enqueueNs = append(s.enqueueNs, d)
			s.enqMu.Unlock()
		})
		feedsDone.Add(1)
		go func() { defer feedsDone.Done(); s.feed.Run(feedCtx) }()
		queuesDone.Add(1)
		go func() { defer queuesDone.Done(); s.pq.Run(ctx) }()
	}

	// Traffic: every server at once (simultaneous), each kill acknowledged in order like the engine.
	var producers sync.WaitGroup
	for _, s := range servers {
		s := s
		producers.Add(1)
		go func() {
			defer producers.Done()
			t0 := time.Now()
			defer func() { s.commitWall = time.Since(t0) }()
			for k := 0; k < sc.kills; k++ {
				title := fmt.Sprintf("s%d-k%d", s.id, k)
				ev := &killfeed.Event{Type: killfeed.EventPlayerKill, Timestamp: time.Date(2026, 9, 21, 0, 0, k, 0, time.UTC), Weapon: title,
					Killer: &killfeed.PlayerRef{ID: "k", Name: "K"}, Victim: &killfeed.PlayerRef{ID: fmt.Sprintf("v%d", k), Name: "V"}}
				mu.Lock()
				started[title] = time.Now()
				mu.Unlock()
				if err := s.pq.EnqueueAndWait(context.Background(), ev); err != nil {
					t.Errorf("server %d kill %d: %v", s.id, k, err)
				}
				if sc.gap > 0 {
					time.Sleep(sc.gap)
				}
			}
		}()
	}
	producers.Wait()

	// Drain in the worker's stop order: queues first, then the feeds' final flush.
	cancel()
	for _, s := range servers {
		s.pq.Close()
	}
	queuesDone.Wait()
	if sc.mode == FeedModeImmediate {
		// Let immediate posting finish what is queued before the stop (bounded).
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			total := 0
			api.mu.Lock()
			for _, c := range api.accepted {
				total += len(c)
			}
			api.mu.Unlock()
			if total >= sc.kills*len(servers) {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	stopFeeds()
	feedsDone.Wait()

	res := benchResult{perServer: latency, enqueue: map[int64][]time.Duration{}, committed: map[int64]int64{}, wall: map[int64]time.Duration{}, accepted: map[int64]int{}, requests: api.requests.Load()}
	for _, s := range servers {
		res.committed[s.id] = s.store.kills.Load()
		res.wall[s.id] = s.commitWall
		res.storeCall += s.store.calls.Load()
		res.enqueue[s.id] = s.enqueueNs
		res.accepted[s.id] = len(api.accepted[s.channel])
		prefix := fmt.Sprintf("s%d-", s.id)
		for _, title := range api.accepted[s.channel] {
			if len(title) < len(prefix) || title[:len(prefix)] != prefix {
				res.wrong++
			}
		}
		for _, d := range latency[s.id] {
			if d > res.worstAge {
				res.worstAge = d
			}
		}
	}
	for _, n := range seen {
		if n > 1 {
			res.dupes += n - 1
		}
	}
	return res
}

func TestFeedBenchHarness(t *testing.T) {
	scenarios := []benchScenario{
		{name: "normal traffic (immediate)", mode: FeedModeImmediate, kills: 300, gap: 2 * time.Millisecond, slowServer: -1},
		{name: "simultaneous bursts (immediate)", mode: FeedModeImmediate, kills: 300, slowServer: -1},
		{name: "slow neighbour (immediate)", mode: FeedModeImmediate, kills: 150, gap: 2 * time.Millisecond, slowServer: 0, slowDiscord: 40 * time.Millisecond, slowLookup: 25 * time.Millisecond},
		{name: "quiet hour (immediate)", mode: FeedModeImmediate, kills: 0, slowServer: -1},
		{name: "burst over the display limit (rotating)", mode: FeedModeRotating, kills: 300, slowServer: -1},
	}
	const reps = 3
	for _, sc := range scenarios {
		for rep := 1; rep <= reps; rep++ {
			r := runBenchScenario(t, sc)
			var all []time.Duration
			kills, cards := int64(0), 0
			for id, d := range r.perServer {
				_ = id
				all = append(all, d...)
			}
			for id := range r.committed {
				kills += r.committed[id]
				cards += r.accepted[id]
			}
			perKill := 0.0
			if kills > 0 {
				perKill = float64(r.storeCall) / float64(kills)
			}
			t.Logf("%-40s rep %d | kills committed %4d | cards accepted %4d | samples %4d | p50 %8s p95 %8s p99 %8s | worst queue age %8s | store calls/kill %.1f | discord requests %4d | wrong-channel %d | duplicates %d",
				sc.name, rep, kills, cards, len(all), benchPct(all, 0.50).Round(10*time.Microsecond), benchPct(all, 0.95).Round(10*time.Microsecond), benchPct(all, 0.99).Round(10*time.Microsecond),
				r.worstAge.Round(10*time.Microsecond), perKill, r.requests, r.wrong, r.dupes)
			for _, id := range []int64{101, 102, 201} {
				t.Logf("    server %d: committed %3d in %8s, accepted %3d | card p50 %8s p99 %8s | card-queue call on the persistence path p50 %8s p99 %8s max %8s",
					id, r.committed[id], r.wall[id].Round(time.Millisecond), r.accepted[id], benchPct(r.perServer[id], 0.5).Round(10*time.Microsecond), benchPct(r.perServer[id], 0.99).Round(10*time.Microsecond),
					benchPct(r.enqueue[id], 0.5).Round(time.Microsecond), benchPct(r.enqueue[id], 0.99).Round(time.Microsecond), benchPct(r.enqueue[id], 1).Round(time.Microsecond))
			}
			if r.wrong != 0 || r.dupes != 0 {
				t.Errorf("%s: wrong-channel=%d duplicates=%d", sc.name, r.wrong, r.dupes)
			}
			if kills != int64(sc.kills*3) {
				t.Errorf("%s: committed %d kills, want %d", sc.name, kills, sc.kills*3)
			}
			if sc.mode == FeedModeImmediate && cards != sc.kills*3 {
				t.Errorf("%s: accepted %d cards, want %d (pending after drain %d)", sc.name, cards, sc.kills*3, sc.kills*3-cards)
			}
			if sc.mode == FeedModeRotating && cards != 3*50 {
				t.Errorf("%s: accepted %d cards, want the display limit of 50 per server", sc.name, cards)
			}
		}
	}
}
