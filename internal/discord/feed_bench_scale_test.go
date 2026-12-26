//go:build feedbench

package discord

// Scaled local load harness (production hardening PH11): the kill path of 10, 25, 50 and 100
// simulated servers in both delivery modes - persistence queue -> card queue -> Discord.
//
// Synthetic only: a fake store, a fake Discord, a fake route lookup and a fake card journal with
// a fixed delay. No network and no database. The file uses only API that exists at the base
// revision (9a66f4b) and on the hardening candidate, so the very same file runs on both under
// identical, seeded arrivals:
//
//	FEEDBENCH_BUILD=candidate FEEDBENCH_CSV=<file> FEEDBENCH_SCALES=10,25,50,100 \
//	  go test -tags feedbench -run TestFeedBenchScale -count=1 -timeout 60m -v ./internal/discord
//
// Timings from fakes say nothing about production latency and are no statement of customer
// capacity. They compare two builds under the same synthetic load on the same machine, and
// check that nothing goes missing, is repeated or lands in another server's channel.

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// scaleJournal is a card journal that only waits: one database round trip per call.
type scaleJournal struct {
	delay time.Duration
	calls atomic.Int64
}

func (j *scaleJournal) wait() { j.calls.Add(1); time.Sleep(j.delay) }
func (j *scaleJournal) Record(context.Context, string, []repository.FeedCard) error {
	j.wait()
	return nil
}
func (j *scaleJournal) MarkPosted(context.Context, string, string, string, string, time.Time) error {
	j.wait()
	return nil
}
func (j *scaleJournal) MarkRemoved(context.Context, string, []string, time.Time) error {
	j.wait()
	return nil
}
func (j *scaleJournal) MarkDropped(context.Context, string, []string, string, time.Time) error {
	j.wait()
	return nil
}
func (j *scaleJournal) RecordAttempt(context.Context, string, repository.FeedAttempt, bool) (bool, error) {
	j.wait()
	return true, nil
}
func (j *scaleJournal) ReleaseAttempt(context.Context, string, string, []string) error {
	j.wait()
	return nil
}
func (j *scaleJournal) Open(context.Context, string) ([]repository.FeedCard, error) { return nil, nil }
func (j *scaleJournal) Purge(context.Context, time.Time) (int64, error)             { return 0, nil }

type scaleScenario struct {
	workload string
	mode     string
	servers  int
	// discord is how long every healthy channel's fake Discord takes to answer a send (0: at once).
	discord time.Duration
}

// Fixed settings of every run, the same for both builds. Declared in the CSV header comment.
const (
	scaleSeed            = 20261225
	scaleStoreDelay      = 200 * time.Microsecond // per store call
	scaleJournalDelay    = time.Millisecond       // per journal call
	scaleRotation        = 400 * time.Millisecond // rotating interval: several whole cycles per run
	scaleDisplayCap      = 50
	scaleBusyKills       = 60
	scaleBusyGap         = 20 * time.Millisecond
	scaleIdleKills       = 6
	scaleIdleGap         = 200 * time.Millisecond
	scaleBurstKills      = 200
	scaleSlowProvider    = 400 * time.Millisecond
	scaleSlowServerKills = 12
	scaleDrainLimit      = 120 * time.Second
	scaleWarmups         = 1
	scaleReps            = 3
)

type scaleRow struct {
	committed, accepted, distinct, repeats, wrong, notShown int
	samples                                                 int
	commitP50, commitP95, commitP99                         time.Duration
	enqP50, enqP99, enqMax                                  time.Duration
	cardP50, cardP95, cardP99, cardMax                      time.Duration
	neighbourP50, neighbourP99                              time.Duration // slowest healthy server
	produce, drain                                          time.Duration
	storeCalls, journalCalls, requests                      int64
	goroutines                                              int
	heapMB                                                  float64
	killsPerSec                                             float64
}

func runScale(t *testing.T, sc scaleScenario) scaleRow {
	t.Helper()
	old := Deliveries
	Deliveries = &DeliveryLedger{}
	defer func() { Deliveries = old }()

	rng := rand.New(rand.NewSource(scaleSeed + int64(sc.servers)))
	var mu sync.Mutex
	started := map[string]time.Time{}
	cardLat := map[int64][]time.Duration{}
	seen := map[string]int{}
	api := &benchDiscord{latency: map[string]time.Duration{}, accepted: map[string][]string{}}
	api.onAccept = func(title string, at time.Time) {
		var sid int64
		fmt.Sscanf(title, "s%d-", &sid)
		mu.Lock()
		seen[title]++
		if st, ok := started[title]; ok && seen[title] == 1 {
			cardLat[sid] = append(cardLat[sid], at.Sub(st))
		}
		mu.Unlock()
	}

	type srv struct {
		*benchServer
		kills    int
		gap      time.Duration
		slow     bool
		commitNs []time.Duration
	}
	journal := &scaleJournal{delay: scaleJournalDelay}
	servers := make([]*srv, sc.servers)
	ctx, cancel := context.WithCancel(context.Background())
	feedCtx, stopFeeds := context.WithCancel(context.Background())
	var feedsDone, queuesDone sync.WaitGroup
	want := 0
	for i := range servers {
		// Two servers per guild, each with its own channel.
		s := &srv{benchServer: &benchServer{id: int64(1000 + i), guild: int64(1 + i/2), channel: "chan-" + strconv.Itoa(1000+i)}}
		servers[i] = s
		// Traffic mix: 30% busy, 70% nearly idle, drawn from the seed.
		s.kills, s.gap = scaleIdleKills, scaleIdleGap
		if rng.Float64() < 0.30 {
			s.kills, s.gap = scaleBusyKills, scaleBusyGap
		}
		switch strings.SplitN(sc.workload, "_", 2)[0] {
		case "burst200":
			if i%5 == 1 { // every fifth server is raided: 200 kills at once
				s.kills, s.gap = scaleBurstKills, 0
			}
		case "slow400":
			if i == 0 {
				s.slow, s.kills, s.gap = true, scaleSlowServerKills, scaleBusyGap
			}
		}
		want += s.kills
		s.store = &benchStore{latency: scaleStoreDelay}
		lookup := time.Duration(0)
		api.latency[s.channel] = sc.discord
		if s.slow {
			api.latency[s.channel] = scaleSlowProvider
			lookup = scaleSlowProvider
		}
		s.feed = NewRotatingFeed(api, nil, "", func(*GuildSetup) string { return "" }, scaleRotation, scaleDisplayCap)
		ch := s.channel
		s.feed.SetRouteChannelResolver(func() string { time.Sleep(lookup); return ch })
		s.feed.SetMode(sc.mode)
		s.feed.SetJournal(journal, "bench:"+ch)
		s.pq = killfeed.NewPersistenceQueueWithServerID(s.store, s.guild, s.id, "svc")
		bs := s.benchServer
		s.pq.SetKillPersistedHook(func(ev *killfeed.Event) {
			t0 := time.Now()
			bs.feed.Enqueue(&discordgo.MessageEmbed{Title: ev.Weapon})
			d := time.Since(t0)
			bs.enqMu.Lock()
			bs.enqueueNs = append(bs.enqueueNs, d)
			bs.enqMu.Unlock()
		})
		feedsDone.Add(1)
		go func() { defer feedsDone.Done(); bs.feed.Run(feedCtx) }()
		queuesDone.Add(1)
		go func() { defer queuesDone.Done(); bs.pq.Run(ctx) }()
	}

	var peak atomic.Int64
	sampleDone := make(chan struct{})
	go func() {
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			if n := int64(runtime.NumGoroutine()); n > peak.Load() {
				peak.Store(n)
			}
			select {
			case <-sampleDone:
				return
			case <-tick.C:
			}
		}
	}()

	t0 := time.Now()
	var producers sync.WaitGroup
	for _, s := range servers {
		s := s
		producers.Add(1)
		go func() {
			defer producers.Done()
			for k := 0; k < s.kills; k++ {
				title := fmt.Sprintf("s%d-k%d", s.id, k)
				ev := &killfeed.Event{Type: killfeed.EventPlayerKill, Timestamp: time.Date(2026, 9, 21, 0, 0, k, 0, time.UTC), Weapon: title,
					Killer: &killfeed.PlayerRef{ID: "k", Name: "K"}, Victim: &killfeed.PlayerRef{ID: fmt.Sprintf("v%d", k), Name: "V"}}
				at := time.Now()
				mu.Lock()
				started[title] = at
				mu.Unlock()
				if err := s.pq.EnqueueAndWait(context.Background(), ev); err != nil {
					t.Errorf("server %d kill %d: %v", s.id, k, err)
				}
				d := time.Since(at)
				s.enqMu.Lock()
				s.commitNs = append(s.commitNs, d)
				s.enqMu.Unlock()
				if s.gap > 0 {
					time.Sleep(s.gap)
				}
			}
		}()
	}
	producers.Wait()
	produce := time.Since(t0)

	// Drain in the worker's stop order: queues first, then the feeds.
	drainStart := time.Now()
	cancel()
	for _, s := range servers {
		s.pq.Close()
	}
	queuesDone.Wait()
	if sc.mode == FeedModeImmediate {
		deadline := time.Now().Add(scaleDrainLimit)
		for time.Now().Before(deadline) {
			mu.Lock()
			n := len(seen)
			mu.Unlock()
			if n >= want {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	} else {
		time.Sleep(scaleRotation + scaleRotation/2) // one more whole cycle before the stop
	}
	stopFeeds()
	feedsDone.Wait()
	drain := time.Since(drainStart)
	close(sampleDone)

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	row := scaleRow{produce: produce, drain: drain, requests: api.requests.Load(), journalCalls: journal.calls.Load(),
		goroutines: int(peak.Load()), heapMB: float64(ms.HeapAlloc) / (1 << 20)}
	var commits, enq, cards []time.Duration
	for _, s := range servers {
		row.committed += int(s.store.kills.Load())
		row.storeCalls += s.store.calls.Load()
		commits = append(commits, s.commitNs...)
		enq = append(enq, s.enqueueNs...)
		prefix := fmt.Sprintf("s%d-", s.id)
		for _, title := range api.accepted[s.channel] {
			row.accepted++
			if !strings.HasPrefix(title, prefix) {
				row.wrong++
			}
		}
		lat := cardLat[s.id]
		cards = append(cards, lat...)
		if !s.slow {
			if p := benchPct(lat, 0.99); p > row.neighbourP99 {
				row.neighbourP99, row.neighbourP50 = p, benchPct(lat, 0.50)
			}
		}
	}
	for _, n := range seen {
		row.distinct++
		row.repeats += n - 1
	}
	row.notShown = row.committed - row.distinct
	row.samples = len(cards)
	row.commitP50, row.commitP95, row.commitP99 = benchPct(commits, 0.50), benchPct(commits, 0.95), benchPct(commits, 0.99)
	row.enqP50, row.enqP99, row.enqMax = benchPct(enq, 0.50), benchPct(enq, 0.99), benchPct(enq, 1)
	row.cardP50, row.cardP95, row.cardP99, row.cardMax = benchPct(cards, 0.50), benchPct(cards, 0.95), benchPct(cards, 0.99), benchPct(cards, 1)
	if produce > 0 {
		row.killsPerSec = float64(row.committed) / produce.Seconds()
	}

	if row.committed != want {
		t.Errorf("%s %s %d servers: committed %d kills, want %d", sc.workload, sc.mode, sc.servers, row.committed, want)
	}
	if row.wrong != 0 {
		t.Errorf("%s %s %d servers: %d cards in another server's channel", sc.workload, sc.mode, sc.servers, row.wrong)
	}
	if sc.mode == FeedModeImmediate && (row.repeats != 0 || row.notShown != 0) {
		t.Errorf("%s immediate %d servers: repeated %d, missing %d of %d", sc.workload, sc.servers, row.repeats, row.notShown, want)
	}
	return row
}

func scaleMs(d time.Duration) string {
	return strconv.FormatFloat(float64(d)/float64(time.Millisecond), 'f', 3, 64)
}

const scaleHeader = "workload,scale_servers,delivery_mode,build,repetition,kind,kills_committed,cards_accepted,card_samples,kills_per_sec," +
	"commit_p50_ms,commit_p95_ms,commit_p99_ms,card_queue_call_p50_ms,card_queue_call_p99_ms,card_queue_call_max_ms," +
	"card_age_p50_ms,card_age_p95_ms,card_age_p99_ms,oldest_card_age_ms,slowest_healthy_neighbour_p50_ms,slowest_healthy_neighbour_p99_ms," +
	"produce_ms,time_to_drain_ms,pending_after_drain,duplicate_cards,wrong_channel_cards,cards_not_shown,store_calls_per_kill,journal_calls,discord_requests," +
	"peak_goroutines,heap_mb_after,cpu,db_pool_wait,provider_reads,home_requests,environment"

func TestFeedBenchScale(t *testing.T) {
	build := os.Getenv("FEEDBENCH_BUILD")
	if build == "" {
		build = "unlabelled"
	}
	scales := []int{10}
	if v := os.Getenv("FEEDBENCH_SCALES"); v != "" {
		scales = nil
		for _, p := range strings.Split(v, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(p))
			if err != nil || n <= 0 {
				t.Fatalf("FEEDBENCH_SCALES: %q", v)
			}
			scales = append(scales, n)
		}
	}
	var out *os.File
	if path := os.Getenv("FEEDBENCH_CSV"); path != "" {
		_, statErr := os.Stat(path)
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		out = f
		if statErr != nil {
			fmt.Fprintln(out, scaleHeader)
		}
	}
	env := fmt.Sprintf("%s/%s %s cpus=%d fakes-only store=%s/call journal=%s/call rotation=%s cap=%d seed=%d",
		runtime.GOOS, runtime.GOARCH, runtime.Version(), runtime.NumCPU(), scaleStoreDelay, scaleJournalDelay, scaleRotation, scaleDisplayCap, scaleSeed)
	for _, n := range scales {
		workloads := []string{"normal", "burst200", "slow400"}
		if v := os.Getenv("FEEDBENCH_WORKLOADS"); v != "" {
			workloads = strings.Split(v, ",")
		}
		// FEEDBENCH_DISCORD_MS gives every healthy channel's fake Discord an answer time; the
		// workload's name then says so.
		discordMs, _ := strconv.Atoi(os.Getenv("FEEDBENCH_DISCORD_MS"))
		for _, workload := range workloads {
			if discordMs > 0 {
				workload = fmt.Sprintf("%s_discord%dms", workload, discordMs)
			}
			for _, mode := range []string{FeedModeImmediate, FeedModeRotating} {
				sc := scaleScenario{workload: workload, mode: mode, servers: n, discord: time.Duration(discordMs) * time.Millisecond}
				for rep := 1 - scaleWarmups; rep <= scaleReps; rep++ {
					r := runScale(t, sc)
					kind := "measured"
					if rep < 1 {
						kind = "warmup"
					}
					perKill := 0.0
					if r.committed > 0 {
						perKill = float64(r.storeCalls) / float64(r.committed)
					}
					pending := 0
					dupes := strconv.Itoa(r.repeats)
					if mode == FeedModeImmediate {
						pending = r.notShown
					}
					t.Logf("%-9s %-9s %3d servers %s rep %d | kills %5d cards %5d | commit p50 %s p99 %s ms | card age p50 %s p99 %s max %s ms | neighbour p99 %s ms | drain %s ms | not shown %d repeats %d",
						workload, mode, n, kind, rep, r.committed, r.accepted, scaleMs(r.commitP50), scaleMs(r.commitP99), scaleMs(r.cardP50), scaleMs(r.cardP99), scaleMs(r.cardMax), scaleMs(r.neighbourP99), scaleMs(r.drain), r.notShown, r.repeats)
					if out != nil {
						fmt.Fprintf(out, "%s,%d,%s,%s,%d,%s,%d,%d,%d,%.1f,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%d,%s,%d,%d,%.2f,%d,%d,%d,%.1f,unavailable (not sampled),unavailable (fake store; no pool),unavailable (no provider in this harness),unavailable (bot-only harness),%s\n",
							workload, n, mode, build, rep, kind, r.committed, r.accepted, r.samples, r.killsPerSec,
							scaleMs(r.commitP50), scaleMs(r.commitP95), scaleMs(r.commitP99), scaleMs(r.enqP50), scaleMs(r.enqP99), scaleMs(r.enqMax),
							scaleMs(r.cardP50), scaleMs(r.cardP95), scaleMs(r.cardP99), scaleMs(r.cardMax), scaleMs(r.neighbourP50), scaleMs(r.neighbourP99),
							scaleMs(r.produce), scaleMs(r.drain), pending, dupes, r.wrong, r.notShown, perKill, r.journalCalls, r.requests, r.goroutines, r.heapMB, env)
					}
				}
			}
		}
	}
}
