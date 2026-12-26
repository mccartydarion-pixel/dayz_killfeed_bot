//go:build feedbench

package discord

// Phase 2.1, section 7: owner scenarios under load, the same file on the audited baseline
// (22142df), on what is live (a9c9be3) and on the candidate.
//
//	P21LOAD_TREE=candidate P21LOAD_COMMIT=<hash> P21LOAD_SCALES=1,10,25,50,100 \
//	P21LOAD_SCENARIOS=K100_5M,K100_10M,BURST200 P21LOAD_TEXT=altered P21LOAD_CSV=<file> \
//	P21LOAD_DATABASE_URL=postgres://champion@127.0.0.1:55441/champion_p21_load?sslmode=disable \
//	  go test -tags feedbench -run '^TestP21Load$' -count=1 -timeout 0 -v ./internal/discord
//
// What is real: the feed (queue, grouping, attempts, journal calls, reconciliation, ledger, batch
// tracker), discordgo's session, serialization, decoding and its own rate limiter, HTTP over
// loopback, and - with P21LOAD_DATABASE_URL - the journal on PostgreSQL through the repository.
//
// What is a model (every number that depends on it is labelled so in the results):
//   - Discord: the Phase 2.1 fake (p21_fakediscord_test.go) behind p21Gate, which answers a send
//     after a service time drawn from a fixed table, enforces five sends per five seconds per
//     channel and fifty requests per second for the whole bot, and says so in the X-RateLimit
//     headers and in a 429 with Retry-After, as Discord does.
//   - The path before the feed (provider poll, download, parsing, the database transaction and
//     scoring): one poll hands its cards to the feed one every p21UpstreamPace.
//   - Time between polls: when every queue is empty the wait for the next poll is skipped and
//     the fake's rate-limit windows start afresh, as they would after the real ten seconds.
//
// It uses only API that exists on all three trees. The one difference is the journal wrapper's
// attempt methods (feed_bench_p21_shim_test.go), which the baselines do not have.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"net/http"
	"os"
	"runtime"
	"runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/database"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// ---- the model's fixed numbers (the same for every tree; written into every row) ----------------

const (
	p21Seed            = 20261225
	p21ChannelLimit    = 5               // sends per window, per channel
	p21ChannelWindow   = 5 * time.Second // the window opens with its first send
	p21GlobalLimit     = 50              // requests per second, whole bot
	p21UpstreamPace    = 218 * time.Millisecond
	p21PollInterval    = 10 * time.Second // NITRADO_POLL_INTERVAL default
	p21PollJitter      = 500 * time.Millisecond
	p21DisplayCap      = 50  // rotatingFeedBatchSize
	p21OtherCallMs     = 150 // deletes and reads: fixed service time
	p21CardTextChars   = 820 // with title, fields and footer about 880: six cards fill one message
	p21EventsPerCard   = 2
	p21LostReplyOneIn  = 20
	p21ServerErrOneIn  = 20
	p21RestartAtCard   = 100
	p21JournalOutage   = 3 * time.Second
	p21QuietKillsPolls = 6
)

// p21DrainLimit bounds the wait for the queues to empty after the last card (P21LOAD_DRAIN_LIMIT).
var p21DrainLimit = 8 * time.Minute

// p21ServiceTable is the inverse distribution of a send's service time in milliseconds: the
// request durations of the route that was not rate limited in the 25 December record (36 sends).
var p21ServiceTable = [][2]float64{{0, 220}, {0.05, 220}, {0.10, 227}, {0.25, 255}, {0.50, 288}, {0.75, 373}, {0.90, 568}, {0.95, 792}, {0.99, 864}, {1, 864}}

func p21Service(u float64) time.Duration {
	for i := 1; i < len(p21ServiceTable); i++ {
		a, b := p21ServiceTable[i-1], p21ServiceTable[i]
		if u <= b[0] {
			f := 0.0
			if b[0] > a[0] {
				f = (u - a[0]) / (b[0] - a[0])
			}
			return time.Duration((a[1] + f*(b[1]-a[1])) * float64(time.Millisecond))
		}
	}
	return 864 * time.Millisecond
}

// ---- the rate limits and service time in front of the fake ---------------------------------------

type p21Limits struct {
	mu        sync.Mutex
	windowEnd time.Time // the bot's current second
	count     int
	global    atomic.Int64
}

// take admits a request into the bot's current second, or says how long until the next one.
func (l *p21Limits) take(now time.Time) (wait time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !now.Before(l.windowEnd) {
		l.windowEnd, l.count = now.Add(time.Second), 0
	}
	if l.count >= p21GlobalLimit {
		return l.windowEnd.Sub(now) + time.Millisecond
	}
	l.count++
	return 0
}

type p21Arrival struct {
	at      time.Time
	service time.Duration
}

// p21Gate is one channel of the modelled Discord: limits, service time, then the fake.
type p21Gate struct {
	fake   *p21Discord
	limits *p21Limits
	rng    *rand.Rand

	mu        sync.Mutex
	count     int
	windowEnd time.Time
	arrivals  []p21Arrival // sends that reached the fake, in order
	posts     int          // every send request, refused ones included
	limited   int          // 429 for the channel
	other     int          // deletes and reads
	limit     int
}

func (g *p21Gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	isSend := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages")
	if wait := g.limits.take(now); wait > 0 {
		g.limits.global.Add(1)
		p21TooMany(w, wait, true)
		return
	}
	if !isSend {
		g.mu.Lock()
		g.other++
		g.mu.Unlock()
		time.Sleep(p21OtherCallMs * time.Millisecond)
		g.fake.ServeHTTP(w, r)
		return
	}
	g.mu.Lock()
	g.posts++
	if !now.Before(g.windowEnd) {
		g.count, g.windowEnd = 0, now.Add(p21ChannelWindow)
	}
	if g.count >= g.limit {
		g.limited++
		wait := g.windowEnd.Sub(now)
		g.mu.Unlock()
		w.Header().Set("X-RateLimit-Limit", strconv.Itoa(g.limit))
		w.Header().Set("X-RateLimit-Remaining", "0")
		p21TooMany(w, wait, false)
		return
	}
	g.count++
	remaining, resetAfter := g.limit-g.count, g.windowEnd.Sub(now)
	service := p21Service(g.rng.Float64())
	g.arrivals = append(g.arrivals, p21Arrival{at: now, service: service})
	g.mu.Unlock()
	time.Sleep(service)
	w.Header().Set("X-RateLimit-Limit", strconv.Itoa(g.limit))
	w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
	w.Header().Set("X-RateLimit-Reset-After", strconv.FormatFloat((resetAfter-service).Seconds(), 'f', 3, 64))
	w.Header().Set("X-RateLimit-Bucket", "p21-channel-messages")
	g.fake.ServeHTTP(w, r)
}

func p21TooMany(w http.ResponseWriter, wait time.Duration, global bool) {
	if wait < time.Millisecond {
		wait = time.Millisecond
	}
	secs := strconv.FormatFloat(wait.Seconds(), 'f', 3, 64)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", secs)
	w.Header().Set("X-RateLimit-Reset-After", secs)
	if global {
		w.Header().Set("X-RateLimit-Global", "true")
	}
	w.WriteHeader(429)
	_, _ = fmt.Fprintf(w, `{"message":"You are being rate limited.","retry_after":%s,"global":%v}`, secs, global)
}

// exhaustedFor is how long this channel's window stays closed to a client that used it up.
func (g *p21Gate) exhaustedFor(now time.Time) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.count >= g.limit && now.Before(g.windowEnd) {
		return g.windowEnd.Sub(now)
	}
	return 0
}

// fresh is the ten seconds between two polls passing at once.
func (g *p21Gate) fresh() {
	g.mu.Lock()
	g.count, g.windowEnd = 0, time.Time{}
	g.mu.Unlock()
}

// ---- the journal on PostgreSQL, counted ---------------------------------------------------------

type p21JournalStats struct {
	mu    sync.Mutex
	calls map[string]int
	took  map[string][]time.Duration
	errs  int
	// failUntil: every call before it fails without reaching the database (the outage scenario).
	failUntil atomic.Int64
}

func (s *p21JournalStats) out() error {
	if until := s.failUntil.Load(); until != 0 && time.Now().UnixNano() < until {
		s.mu.Lock()
		s.errs++
		s.mu.Unlock()
		return fmt.Errorf("p21: the journal is out (scenario)")
	}
	return nil
}

func (s *p21JournalStats) done(op string, began time.Time) {
	d := time.Since(began)
	s.mu.Lock()
	s.calls[op]++
	s.took[op] = append(s.took[op], d)
	s.mu.Unlock()
}

// p21LoadJournal is the repository with its feed calls counted and timed. Everything else the
// feed may ask of a journal is the repository's own (embedded).
type p21LoadJournal struct {
	*repository.FeedCardRepository
	stats *p21JournalStats
}

func (j *p21LoadJournal) Record(ctx context.Context, feedKey string, cards []repository.FeedCard) error {
	if err := j.stats.out(); err != nil {
		return err
	}
	defer j.stats.done("record_intent", time.Now())
	return j.FeedCardRepository.Record(ctx, feedKey, cards)
}

func (j *p21LoadJournal) MarkPosted(ctx context.Context, feedKey, nonce, channelID, messageID string, at time.Time) error {
	if err := j.stats.out(); err != nil {
		return err
	}
	defer j.stats.done("mark_posted", time.Now())
	return j.FeedCardRepository.MarkPosted(ctx, feedKey, nonce, channelID, messageID, at)
}

func (j *p21LoadJournal) MarkRemoved(ctx context.Context, feedKey string, messageIDs []string, at time.Time) error {
	if err := j.stats.out(); err != nil {
		return err
	}
	defer j.stats.done("mark_removed", time.Now())
	return j.FeedCardRepository.MarkRemoved(ctx, feedKey, messageIDs, at)
}

func (j *p21LoadJournal) MarkDropped(ctx context.Context, feedKey string, nonces []string, reason string, at time.Time) error {
	if err := j.stats.out(); err != nil {
		return err
	}
	defer j.stats.done("mark_dropped", time.Now())
	return j.FeedCardRepository.MarkDropped(ctx, feedKey, nonces, reason, at)
}

// ---- the process log, reduced to what the results need ------------------------------------------

type p21BatchSeen struct {
	server                int64
	cards, posted         int
	complete              bool
	state                 string
	distinctAtReport, due int
}

type p21LogSink struct {
	mu      sync.Mutex
	batches []p21BatchSeen
	warns   map[string]int
	onBatch func(server int64, cards int) (distinct, due int)
}

func (s *p21LogSink) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelInfo }
func (s *p21LogSink) WithAttrs([]slog.Attr) slog.Handler           { return s }
func (s *p21LogSink) WithGroup(string) slog.Handler                { return s }
func (s *p21LogSink) Handle(_ context.Context, r slog.Record) error {
	var event string
	vals := map[string]slog.Value{}
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "event":
			event = a.Value.String()
		case "server_id", "cards", "cards_posted", "complete", "state", "class":
			vals[a.Key] = a.Value
		}
		return true
	})
	if event == "batch_processed" {
		b := p21BatchSeen{server: p21Num(vals["server_id"]), cards: int(p21Num(vals["cards"])), posted: int(p21Num(vals["cards_posted"])),
			complete: vals["complete"].String() == "true", state: vals["state"].String()}
		if _, ok := vals["state"]; !ok {
			b.state = ""
		}
		if s.onBatch != nil {
			b.distinctAtReport, b.due = s.onBatch(b.server, b.cards)
		}
		s.mu.Lock()
		s.batches = append(s.batches, b)
		s.mu.Unlock()
		return nil
	}
	if r.Level >= slog.LevelWarn {
		key := event
		if key == "" {
			key = r.Message
		}
		if c, ok := vals["class"]; ok {
			key += "/" + c.String()
		}
		if len(key) > 60 {
			key = key[:60]
		}
		s.mu.Lock()
		if len(s.warns) < 48 || s.warns[key] > 0 {
			s.warns[key]++
		}
		s.mu.Unlock()
	}
	return nil
}

func p21Num(v slog.Value) int64 {
	switch v.Kind() {
	case slog.KindInt64:
		return v.Int64()
	case slog.KindUint64:
		return int64(v.Uint64())
	case slog.KindFloat64:
		return int64(v.Float64())
	}
	n, _ := strconv.ParseInt(v.String(), 10, 64)
	return n
}

// ---- one installation --------------------------------------------------------------------------

type p21CardTruth struct {
	inst              int
	readAt, queuedAt  time.Time
	enqueueTook       time.Duration
	batch             int
	visibleAt         time.Time
	accepted, visible int
}

type p21Inst struct {
	idx      int
	serverID int64
	channel  string
	key      string
	fake     *p21Discord
	gate     *p21Gate
	rng      *rand.Rand

	feedMu sync.Mutex
	feed   *RotatingFeed
	stop   context.CancelFunc

	kills [][]int // per poll: the cards' numbers
	next  int

	mu      sync.Mutex
	batches [][]string // per finished poll: card ids
	seen    int        // batch reports matched so far
}

type p21Scenario struct {
	name    string
	mode    string
	polls   int
	kills   int  // per busy installation
	oneBusy bool // installation 0 has the load, the others a trickle
	// stagger: real time, every installation on its own phase of the poll interval, nothing skipped.
	stagger  bool
	fault    string
	interval time.Duration // rotating cycle
	cycles   int
}

func p21Scenarios() map[string]p21Scenario {
	return map[string]p21Scenario{
		"K100_5M_SYNC":      {name: "K100_5M_SYNC", mode: FeedModeImmediate, polls: 30, kills: 100},
		"K100_5M_STAG":      {name: "K100_5M_STAG", mode: FeedModeImmediate, polls: 30, kills: 100, stagger: true},
		"K100_10M_STAG":     {name: "K100_10M_STAG", mode: FeedModeImmediate, polls: 60, kills: 100, stagger: true},
		"K100_10M_SYNC":     {name: "K100_10M_SYNC", mode: FeedModeImmediate, polls: 60, kills: 100},
		"BURST200":          {name: "BURST200", mode: FeedModeImmediate, polls: 1, kills: 200},
		"BURST94":           {name: "BURST94", mode: FeedModeImmediate, polls: 1, kills: 94},
		"BUSY1_QUIET":       {name: "BUSY1_QUIET", mode: FeedModeImmediate, polls: p21QuietKillsPolls, kills: 200, oneBusy: true},
		"F_LOST_REPLY":      {name: "F_LOST_REPLY", mode: FeedModeImmediate, polls: 1, kills: 200, fault: "lost_reply"},
		"F_SERVER_ERROR":    {name: "F_SERVER_ERROR", mode: FeedModeImmediate, polls: 1, kills: 200, fault: "server_error"},
		"F_TIGHT_LIMIT":     {name: "F_TIGHT_LIMIT", mode: FeedModeImmediate, polls: 1, kills: 200, fault: "tight_limit"},
		"F_JOURNAL_OUT":     {name: "F_JOURNAL_OUT", mode: FeedModeImmediate, polls: 1, kills: 200, fault: "journal_out"},
		"F_RESTART":         {name: "F_RESTART", mode: FeedModeImmediate, polls: 1, kills: 200, fault: "restart"},
		"F_DENIED_READS":    {name: "F_DENIED_READS", mode: FeedModeImmediate, polls: 1, kills: 200, fault: "denied_reads"},
		"ROT100":            {name: "ROT100", mode: FeedModeRotating, kills: 100, cycles: 2},
		"ROT200":            {name: "ROT200", mode: FeedModeRotating, kills: 200, cycles: 2},
		"ROT200_OVERLAP":    {name: "ROT200_OVERLAP", mode: FeedModeRotating, kills: 200, cycles: 2, fault: "short_interval"},
		"K100_5M_SYNC_REAL": {name: "K100_5M_SYNC_REAL", mode: FeedModeImmediate, polls: 30, kills: 100, fault: "real_gap"},
	}
}

type p21LoadRun struct {
	sc       p21Scenario
	scale    int
	text     string
	rep      int
	insts    []*p21Inst
	limits   *p21Limits
	journal  *p21LoadJournal
	db       *database.DB
	session  *discordgo.Session
	cardMu   sync.Mutex
	cards    map[string]*p21CardTruth
	sink     *p21LogSink
	interval time.Duration
}

func p21Text(n int) string {
	emoji := "<:skull:112233445566778899> "
	if n%9 == 0 {
		emoji = ""
	}
	head := fmt.Sprintf("%sSynthKiller%04d eliminated SynthVictim%04d\n", emoji, n, n)
	pad := strings.Repeat("Range long. Weapon synthetic. Zone synthetic.\n", 20)
	body := head + pad
	if len(body) > p21CardTextChars {
		body = body[:p21CardTextChars]
	}
	return strings.TrimRight(body, "\n ")
}

func (r *p21LoadRun) newFeed(in *p21Inst) {
	store := NewInMemorySetupStore()
	_ = store.Save(GuildSetup{GuildID: "g-" + in.channel, KillfeedChannelID: in.channel})
	interval := r.interval
	f := NewRotatingFeed(NewFeedSession(r.session), store, "g-"+in.channel, func(g *GuildSetup) string { return g.KillfeedChannelID }, interval, p21DisplayCap)
	f.SetMode(r.sc.mode)
	f.SetLatencyServerID(in.serverID)
	f.SetDeliveryScope(Deliveries.Activate(in.serverID))
	if r.journal != nil {
		f.SetJournal(r.journal, in.key)
	}
	ctx, cancel := context.WithCancel(context.Background())
	in.feedMu.Lock()
	in.feed, in.stop = f, cancel
	in.feedMu.Unlock()
	go f.Run(ctx)
}

func (in *p21Inst) current() *RotatingFeed {
	in.feedMu.Lock()
	defer in.feedMu.Unlock()
	return in.feed
}

func p21HealthNums(f *RotatingFeed) map[string]float64 {
	raw, _ := json.Marshal(f.Health())
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	out := map[string]float64{}
	for k, v := range m {
		if n, ok := v.(float64); ok {
			out[k] = n
		}
	}
	return out
}

// quiet: nothing waits in any feed.
func (r *p21LoadRun) quiet() (bool, int) {
	total := 0
	for _, in := range r.insts {
		f := in.current()
		h := f.Health()
		total += h.Pending
		if h.Pending > 0 {
			continue
		}
		total += int(p21HealthNums(f)["Unresolved"])
	}
	return total == 0, total
}

// enqueue hands installation in's cards of one poll to its feed, one every p21UpstreamPace.
func (r *p21LoadRun) enqueue(in *p21Inst, poll int, numbers []int, readAt time.Time, pace time.Duration) {
	ids := make([]string, 0, len(numbers))
	for j, n := range numbers {
		if due := readAt.Add(time.Duration(j+1) * pace); time.Until(due) > 0 {
			time.Sleep(time.Until(due))
		}
		if r.sc.fault == "restart" && in.idx == 0 && n == p21RestartAtCard {
			// The process ends mid-burst and starts again: a new feed on the same journal key.
			old := in.current()
			in.stop()
			old.WaitDone()
			r.newFeed(in)
		}
		if r.sc.fault == "journal_out" && n == p21RestartAtCard && in.idx == 0 {
			r.journal.stats.failUntil.Store(time.Now().Add(p21JournalOutage).UnixNano())
		}
		id := fmt.Sprintf("i%03d-p%02d-c%04d", in.idx, poll, n)
		ids = append(ids, id)
		truth := &p21CardTruth{inst: in.idx, readAt: readAt, batch: poll}
		r.cardMu.Lock()
		r.cards[id] = truth
		r.cardMu.Unlock()
		card := p21Card(id, p21Text(n))
		// The card's own detection: its line is parsed now, and it is handed to the feed at once.
		t0 := time.Now()
		in.current().EnqueueTimed(card, killfeed.FeedTiming{ServerID: in.serverID, ReadAt: readAt, ParsedAt: t0})
		took := time.Since(t0)
		r.cardMu.Lock()
		truth.queuedAt, truth.enqueueTook = t0, took
		r.cardMu.Unlock()
	}
	in.mu.Lock()
	in.batches = append(in.batches, ids)
	in.mu.Unlock()
	killfeed.Batches.BatchFinished(in.serverID, readAt, len(numbers)*p21EventsPerCard)
}

type p21Result struct {
	wall, simulated, drain                             time.Duration
	requested, distinct, positions, dupAccepted        int
	dupVisible, wrong, pendingEnd, heldEnd, unresolved int
	uncertainEnd, hiddenByCap                          int
	sendPosts, sendProcessed, limited, limitedGlobal   int
	otherCalls, messages, deletedMsgs                  int
	d2v, q2v, r2v, waitBefore, service, enq, quietD2V  []time.Duration
	first, last                                        time.Duration
	queuePeak, queuePeakOne                            int
	batchReports, batchComplete, batchFalse, batchOver int
	batchIncomplete, batchMissing                      int
	states                                             map[string]int
	ledger                                             map[string]float64
	journalCalls                                       map[string]int
	journalP50, journalP95                             map[string]time.Duration
	journalErrs                                        int
	poolAcquires, poolWaits, poolMax                   int64
	poolWaitTime                                       time.Duration
	cpu                                                float64
	heapMB, heapPeakMB                                 float64
	goBefore, goPeak, goAfter                          int
	warns                                              string
	cycleTook                                          []time.Duration
	notes                                              string
}

func p21CPU() float64 {
	s := []metrics.Sample{{Name: "/cpu/classes/total:cpu-seconds"}, {Name: "/cpu/classes/idle:cpu-seconds"}}
	metrics.Read(s)
	if s[0].Value.Kind() != metrics.KindFloat64 || s[1].Value.Kind() != metrics.KindFloat64 {
		return math.NaN()
	}
	return s[0].Value.Float64() - s[1].Value.Float64()
}

func runP21(t *testing.T, sc p21Scenario, scale int, text string, rep int, db *database.DB) p21Result {
	t.Helper()
	oldLedger, oldSleep, oldLog := Deliveries, deliverySleep, slog.Default()
	Deliveries = &DeliveryLedger{}
	deliverySleep = time.Sleep // the product's own waits are real here
	defer func() { Deliveries, deliverySleep = oldLedger, oldSleep; slog.SetDefault(oldLog) }()

	r := &p21LoadRun{sc: sc, scale: scale, text: text, rep: rep, limits: &p21Limits{}, cards: map[string]*p21CardTruth{}, db: db, interval: time.Hour}
	if sc.mode == FeedModeRotating {
		r.interval = sc.interval
	}
	r.session = newTestSession(t, 30*time.Second)
	r.session.Client.Transport = &http.Transport{MaxIdleConns: 1024, MaxIdleConnsPerHost: 512, IdleConnTimeout: 90 * time.Second}
	defer r.session.Client.CloseIdleConnections()
	if db != nil {
		r.journal = &p21LoadJournal{FeedCardRepository: repository.NewFeedCardRepository(db.Pool), stats: &p21JournalStats{calls: map[string]int{}, took: map[string][]time.Duration{}}}
	}
	base := (time.Now().UnixMilli()%1_000_000_000)*1000 + int64(os.Getpid()%900)*1_000_000_000_000
	keys := make([]string, 0, scale)
	for i := 0; i < scale; i++ {
		in := &p21Inst{idx: i, serverID: base + int64(i) + 1, rng: rand.New(rand.NewSource(p21Seed + int64(i)*7919))}
		in.fake = newP21Discord(t)
		if text == "altered" {
			in.fake.store = p21StoreEmojiFallback
		}
		in.gate = &p21Gate{fake: in.fake, limits: r.limits, rng: rand.New(rand.NewSource(p21Seed + 104729 + int64(i))), limit: p21ChannelLimit}
		if sc.fault == "tight_limit" && i == 0 {
			in.gate.limit = 2
		}
		in.channel = testChannel(t, in.gate, fmt.Sprintf("p21load-%d", i))
		in.key = fmt.Sprintf("KILLFEED:%d", in.serverID)
		keys = append(keys, in.key)
		faultRng := rand.New(rand.NewSource(p21Seed + 15485863 + int64(i)))
		var fm sync.Mutex
		switch sc.fault {
		case "lost_reply", "denied_reads":
			in.fake.script = func(p21Send) p21Action {
				fm.Lock()
				defer fm.Unlock()
				if faultRng.Intn(p21LostReplyOneIn) == 0 {
					return p21Action{Accept: true, LoseReply: true}
				}
				return p21Action{}
			}
			if sc.fault == "denied_reads" {
				in.fake.historyFault = func(string) p21Action { return p21Action{Status: 403, Code: 50001} }
			}
		case "server_error":
			in.fake.script = func(p21Send) p21Action {
				fm.Lock()
				defer fm.Unlock()
				if faultRng.Intn(p21ServerErrOneIn) == 0 {
					return p21Action{Status: 503}
				}
				return p21Action{}
			}
		}
		// The cards of each poll, from the seed: the same on every tree.
		kills, polls := sc.kills, sc.polls
		if sc.mode == FeedModeRotating {
			polls = sc.cycles
			kills = sc.kills * sc.cycles
		}
		if sc.oneBusy && i > 0 {
			kills = polls // one card a poll
		}
		in.kills = make([][]int, polls)
		for k := 1; k <= kills; k++ {
			p := 0
			switch {
			case sc.mode == FeedModeRotating:
				p = (k - 1) / sc.kills
			case sc.oneBusy && i > 0:
				p = k - 1
			case sc.oneBusy:
				p = 0
			case polls > 1:
				p = in.rng.Intn(polls)
			}
			in.kills[p] = append(in.kills[p], k)
		}
		r.insts = append(r.insts, in)
	}
	if db != nil {
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, _ = db.Pool.Exec(ctx, `DELETE FROM discord_feed_cards WHERE feed_key = ANY($1)`, keys)
		}()
	}
	byServer := map[int64]*p21Inst{}
	for _, in := range r.insts {
		byServer[in.serverID] = in
	}
	r.sink = &p21LogSink{warns: map[string]int{}}
	r.sink.onBatch = func(server int64, cards int) (int, int) {
		in := byServer[server]
		if in == nil {
			return 0, 0
		}
		in.mu.Lock()
		var ids []string
		for k := in.seen; k < len(in.batches); k++ {
			if len(in.batches[k]) == cards || k == len(in.batches)-1 {
				ids = in.batches[k]
				in.seen = k + 1
				break
			}
		}
		in.mu.Unlock()
		acc := in.fake.accepted()
		n := 0
		for _, id := range ids {
			if acc[id] > 0 {
				n++
			}
		}
		return n, len(ids)
	}
	slog.SetDefault(slog.New(r.sink))

	var res p21Result
	res.goBefore = runtime.NumGoroutine()
	var pool0Acq, pool0Empty int64
	var pool0Wait time.Duration
	if db != nil {
		st := db.Pool.Stat()
		pool0Acq, pool0Empty, pool0Wait = st.AcquireCount(), st.EmptyAcquireCount(), st.AcquireDuration()
		res.poolMax = int64(st.MaxConns())
	}
	cpu0 := p21CPU()
	for _, in := range r.insts {
		r.newFeed(in)
	}
	for _, in := range r.insts {
		<-in.current().Started()
	}

	// Sampler: queue depth, goroutines, heap.
	var peakAll, peakOne, goPeak atomic.Int64
	var heapPeak atomic.Uint64
	sampleDone := make(chan struct{})
	var sampler sync.WaitGroup
	sampler.Add(1)
	go func() {
		defer sampler.Done()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		n := 0
		for {
			select {
			case <-sampleDone:
				return
			case <-tick.C:
			}
			all, one := 0, 0
			for _, in := range r.insts {
				p := in.current().Health().Pending
				all += p
				if p > one {
					one = p
				}
			}
			if int64(all) > peakAll.Load() {
				peakAll.Store(int64(all))
			}
			if int64(one) > peakOne.Load() {
				peakOne.Store(int64(one))
			}
			if g := int64(runtime.NumGoroutine()); g > goPeak.Load() {
				goPeak.Store(g)
			}
			if n++; n%10 == 0 {
				var ms runtime.MemStats
				runtime.ReadMemStats(&ms)
				if ms.HeapInuse > heapPeak.Load() {
					heapPeak.Store(ms.HeapInuse)
				}
			}
		}
	}()

	began := time.Now()
	var simulated time.Duration
	lastEnqueue := began
	if sc.mode == FeedModeRotating {
		// Each cycle's cards arrive at the start of its interval; the feed posts at its tick.
		for c := 0; c < sc.cycles; c++ {
			cycleStart := began.Add(time.Duration(c) * r.interval)
			if d := time.Until(cycleStart.Add(500 * time.Millisecond)); d > 0 {
				time.Sleep(d)
			}
			var wg sync.WaitGroup
			for _, in := range r.insts {
				in := in
				wg.Add(1)
				go func() { defer wg.Done(); r.enqueue(in, c, in.kills[c], time.Now(), 20*time.Millisecond) }()
			}
			wg.Wait()
		}
		lastEnqueue = time.Now()
		// Both ticks, and the second cycle's posting.
		end := began.Add(time.Duration(sc.cycles)*r.interval + 2*time.Second)
		if d := time.Until(end); d > 0 {
			time.Sleep(d)
		}
		// A cycle in progress holds its cards outside the queue: wait for what the cycles are
		// due to show (the newest p21DisplayCap of each), bounded.
		due := sc.kills
		if due > p21DisplayCap {
			due = p21DisplayCap
		}
		due *= sc.cycles
		deadline := time.Now().Add(r.interval + 3*time.Minute)
		for time.Now().Before(deadline) {
			done := true
			for _, in := range r.insts {
				if len(in.fake.accepted()) < due {
					done = false
					break
				}
			}
			if ok, _ := r.quiet(); ok && done {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	} else if sc.stagger {
		var wg sync.WaitGroup
		for _, in := range r.insts {
			in := in
			phase := time.Duration(in.rng.Int63n(int64(p21PollInterval)))
			wg.Add(1)
			go func() {
				defer wg.Done()
				var polls sync.WaitGroup
				for p := 0; p < sc.polls; p++ {
					if len(in.kills[p]) == 0 {
						continue
					}
					if d := time.Until(began.Add(phase + time.Duration(p)*p21PollInterval)); d > 0 {
						time.Sleep(d)
					}
					p := p
					polls.Add(1)
					go func() { defer polls.Done(); r.enqueue(in, p, in.kills[p], time.Now(), p21UpstreamPace) }()
				}
				polls.Wait()
			}()
		}
		wg.Wait()
		lastEnqueue = time.Now()
		deadline := time.Now().Add(p21DrainLimit)
		for time.Now().Before(deadline) {
			if ok, _ := r.quiet(); ok {
				time.Sleep(200 * time.Millisecond)
				if ok2, _ := r.quiet(); ok2 {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	} else {
		for p := 0; p < sc.polls; p++ {
			pollAt := time.Now()
			var wg sync.WaitGroup
			some := false
			for _, in := range r.insts {
				if len(in.kills[p]) == 0 {
					continue
				}
				some = true
				in := in
				wg.Add(1)
				jitter := time.Duration(in.rng.Int63n(int64(p21PollJitter)))
				go func() {
					defer wg.Done()
					time.Sleep(jitter)
					r.enqueue(in, p, in.kills[p], time.Now(), p21UpstreamPace)
				}()
			}
			if !some {
				simulated += p21PollInterval
				continue
			}
			producersDone := make(chan struct{})
			go func() { wg.Wait(); close(producersDone) }()
			last := p == sc.polls-1
			// The next poll comes ten seconds after this one - or at once, when nothing is left
			// to do before it (then the skipped wait is simulated time).
			next := pollAt.Add(p21PollInterval)
			idle := false
			for {
				select {
				case <-producersDone:
					lastEnqueue = time.Now()
					producersDone = nil
				default:
				}
				if producersDone == nil && !idle {
					if ok, _ := r.quiet(); ok {
						time.Sleep(200 * time.Millisecond)
						if ok2, _ := r.quiet(); ok2 {
							idle = true
						}
					}
				}
				if last {
					if idle || time.Since(lastEnqueue) > p21DrainLimit && producersDone == nil {
						break
					}
				} else if sc.fault == "real_gap" {
					if !time.Now().Before(next) {
						break
					}
				} else if idle || !time.Now().Before(next) {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if !last && idle && sc.fault != "real_gap" {
				// A window a client used up stays closed for the client until it ends.
				var wait time.Duration
				now := time.Now()
				for _, in := range r.insts {
					if w := in.gate.exhaustedFor(now); w > wait {
						wait = w
					}
				}
				if left := time.Until(next); wait > left {
					wait = left
				}
				if wait > 0 {
					time.Sleep(wait + 300*time.Millisecond)
				}
				if left := time.Until(next); left > 0 {
					simulated += left
					for _, in := range r.insts {
						in.gate.fresh()
					}
				}
			}
			if producersDone != nil && !last {
				// The next poll began while this one's cards were still being handed over.
				go func(c chan struct{}) { <-c }(producersDone)
			}
		}
	}
	drained := time.Now()
	time.Sleep(700 * time.Millisecond) // the ledger and the journal are written a moment after the queue empties
	res.wall, res.simulated, res.drain = time.Since(began), simulated, drained.Sub(lastEnqueue)
	close(sampleDone)
	sampler.Wait()
	res.cpu = p21CPU() - cpu0
	res.queuePeak, res.queuePeakOne, res.goPeak = int(peakAll.Load()), int(peakOne.Load()), int(goPeak.Load())

	// Ground truth: what the fake accepted, against what was handed to the feeds.
	for _, in := range r.insts {
		h := p21HealthNums(in.current())
		res.pendingEnd += int(h["Pending"])
		res.heldEnd += int(h["Held"])
		res.unresolved += int(h["Unresolved"])
		res.uncertainEnd += int(h["Uncertain"])
		sends, msgs := in.fake.log()
		in.gate.mu.Lock()
		arrivals := append([]p21Arrival(nil), in.gate.arrivals...)
		res.sendPosts += in.gate.posts
		res.limited += in.gate.limited
		res.otherCalls += in.gate.other
		in.gate.mu.Unlock()
		res.sendProcessed += len(sends)
		for _, s := range sends {
			res.positions += len(s.Cards)
		}
		for _, m := range msgs {
			res.messages++
			if m.Deleted {
				res.deletedMsgs++
			}
			k := sort.Search(len(arrivals), func(i int) bool { return arrivals[i].at.After(m.At) }) - 1
			for _, id := range m.Cards {
				r.cardMu.Lock()
				c := r.cards[id]
				r.cardMu.Unlock()
				if c == nil || c.inst != in.idx {
					res.wrong++
					continue
				}
				c.accepted++
				if !m.Deleted {
					c.visible++
				}
				if c.accepted == 1 {
					c.visibleAt = m.At
					if k >= 0 {
						res.waitBefore = append(res.waitBefore, arrivals[k].at.Sub(c.queuedAt))
						res.service = append(res.service, arrivals[k].service)
					}
				}
			}
		}
	}
	res.limitedGlobal = int(r.limits.global.Load())
	for _, c := range r.cards {
		res.requested++
		res.enq = append(res.enq, c.enqueueTook)
		if c.accepted == 0 {
			continue
		}
		res.distinct++
		res.dupAccepted += c.accepted - 1
		if c.visible > 1 {
			res.dupVisible += c.visible - 1
		}
		d := c.visibleAt.Sub(c.readAt)
		res.d2v = append(res.d2v, c.visibleAt.Sub(c.queuedAt))
		res.q2v = append(res.q2v, c.visibleAt.Sub(c.queuedAt))
		res.r2v = append(res.r2v, d)
		if sc.oneBusy && c.inst > 0 {
			res.quietD2V = append(res.quietD2V, c.visibleAt.Sub(c.queuedAt))
		}
		if off := c.visibleAt.Sub(began); res.first == 0 || off < res.first {
			res.first = off
		}
		if off := c.visibleAt.Sub(began); off > res.last {
			res.last = off
		}
	}

	// The batch reports, each judged against the fake at the moment it was written.
	res.states = map[string]int{}
	r.sink.mu.Lock()
	for _, b := range r.sink.batches {
		res.batchReports++
		if b.state != "" {
			res.states[b.state]++
		}
		switch {
		case b.posted > b.cards:
			res.batchOver++
			if b.complete && b.distinctAtReport < b.due {
				res.batchFalse++
			}
		case b.complete && b.distinctAtReport < b.due:
			res.batchFalse++
		case b.complete:
			res.batchComplete++
		default:
			res.batchIncomplete++
		}
	}
	var warns []string
	for k, n := range r.sink.warns {
		warns = append(warns, fmt.Sprintf("%s=%d", strings.NewReplacer(",", ";", "\n", " ", "\"", "'").Replace(k), n))
	}
	r.sink.mu.Unlock()
	sort.Strings(warns)
	res.warns = strings.Join(warns, " | ")
	want := 0
	for _, in := range r.insts {
		in.mu.Lock()
		want += len(in.batches)
		in.mu.Unlock()
	}
	res.batchMissing = want - res.batchReports

	// The bot's own counters, whatever this tree has of them.
	res.ledger = map[string]float64{}
	raw, _ := json.Marshal(Deliveries.SnapshotAll())
	var rows []map[string]any
	_ = json.Unmarshal(raw, &rows)
	for _, row := range rows {
		for k, v := range row {
			if n, ok := v.(float64); ok && k != "server_id" {
				if strings.HasPrefix(k, "max_") {
					if n > res.ledger[k] {
						res.ledger[k] = n
					}
					continue
				}
				res.ledger[k] += n
			}
		}
	}
	res.hiddenByCap = int(res.ledger["hidden"])
	if r.journal != nil {
		st := r.journal.stats
		st.mu.Lock()
		res.journalCalls, res.journalP50, res.journalP95 = map[string]int{}, map[string]time.Duration{}, map[string]time.Duration{}
		for op, n := range st.calls {
			res.journalCalls[op] = n
			res.journalP50[op], res.journalP95[op] = benchPct(st.took[op], 0.50), benchPct(st.took[op], 0.95)
		}
		res.journalErrs = st.errs
		st.mu.Unlock()
		ps := db.Pool.Stat()
		res.poolAcquires, res.poolWaits, res.poolWaitTime = ps.AcquireCount()-pool0Acq, ps.EmptyAcquireCount()-pool0Empty, ps.AcquireDuration()-pool0Wait
	}

	// Stop every feed (bounded by the product's own stop budget).
	var stops sync.WaitGroup
	for _, in := range r.insts {
		in := in
		stops.Add(1)
		go func() { defer stops.Done(); f := in.current(); in.stop(); f.WaitDone() }()
	}
	stops.Wait()
	r.session.Client.CloseIdleConnections()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	res.heapMB, res.heapPeakMB = float64(ms.HeapAlloc)/(1<<20), float64(heapPeak.Load())/(1<<20)
	time.Sleep(200 * time.Millisecond)
	res.goAfter = runtime.NumGoroutine()
	return res
}

func p21Ms(d time.Duration) string {
	return strconv.FormatFloat(float64(d)/float64(time.Millisecond), 'f', 1, 64)
}

func p21Dist(d []time.Duration) string {
	return fmt.Sprintf("%s,%s,%s,%s", p21Ms(benchPct(d, 0.50)), p21Ms(benchPct(d, 0.95)), p21Ms(benchPct(d, 0.99)), p21Ms(benchPct(d, 1)))
}

const p21Header = "scenario,scale_installations,delivery_mode,tree,tree_commit,baseline_label,reply_text,seed,repetition,kind," +
	"cards_requested,cards_eligible,distinct_cards_delivered,cards_missing_at_end,pending_at_end,held_at_end,unresolved_at_end,uncertain_at_end,hidden_by_display_cap," +
	"duplicate_acceptances,duplicate_visible_cards,wrong_destination_cards," +
	"send_requests,send_requests_processed,card_positions,messages_created,messages_deleted,rate_limited_429_channel,rate_limited_429_global,other_discord_calls," +
	"detect_to_visible_p50_ms,detect_to_visible_p95_ms,detect_to_visible_p99_ms,detect_to_visible_max_ms," +
	"read_to_visible_p50_ms,read_to_visible_p95_ms,read_to_visible_p99_ms,read_to_visible_max_ms," +
	"wait_before_accepting_request_p50_ms,wait_before_accepting_request_p95_ms,wait_before_accepting_request_p99_ms,wait_before_accepting_request_max_ms," +
	"discord_service_p50_ms,discord_service_p95_ms,discord_service_p99_ms,discord_service_max_ms," +
	"intent_write_call_p50_ms,intent_write_call_p95_ms,intent_write_call_p99_ms,intent_write_call_max_ms," +
	"quiet_neighbour_detect_to_visible_p50_ms,quiet_neighbour_detect_to_visible_p95_ms,quiet_neighbour_detect_to_visible_p99_ms,quiet_neighbour_detect_to_visible_max_ms," +
	"first_card_visible_ms,last_card_visible_ms,drain_after_last_card_queued_ms,queue_peak_all,queue_peak_one_installation,throughput_cards_per_s," +
	"batch_reports,batch_true_complete,batch_false_complete,batch_posted_over_cards,batch_not_complete,batch_reports_missing,batch_states," +
	"bot_sent_requests,bot_delivered,bot_attempted_positions,bot_latency_samples,bot_retries,bot_failed,bot_unknown_outcomes,bot_dropped,bot_repeat_confirmations,bot_ambiguous_replies,bot_reconciled," +
	"journal_calls_total,journal_calls_per_card,journal_record_intent,journal_record_attempt,journal_mark_posted,journal_release_attempt,journal_mark_removed,journal_mark_dropped,journal_errors," +
	"journal_record_intent_p50_ms,journal_record_intent_p95_ms,journal_record_attempt_p50_ms,journal_record_attempt_p95_ms,journal_mark_posted_p50_ms,journal_mark_posted_p95_ms," +
	"db_pool_max,db_pool_acquires,db_pool_acquires_that_waited,db_pool_wait_total_ms," +
	"cpu_seconds,heap_mb_after_gc,heap_peak_mb,goroutines_before,goroutines_peak,goroutines_after," +
	"elapsed_real_s,simulated_skipped_s,measured_vs_modelled,warn_log_kinds,machine_note,environment"

func TestP21Load(t *testing.T) {
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	tree, commit, label := env("P21LOAD_TREE", "unlabelled"), env("P21LOAD_COMMIT", "unknown"), env("P21LOAD_BASELINE", "")
	text := env("P21LOAD_TEXT", "altered")
	reps, _ := strconv.Atoi(env("P21LOAD_REPS", "3"))
	warmups, _ := strconv.Atoi(env("P21LOAD_WARMUPS", "1"))
	rotation, err := time.ParseDuration(env("P21LOAD_ROTATION", "75s"))
	if err != nil {
		t.Fatal(err)
	}
	if v := os.Getenv("P21LOAD_DRAIN_LIMIT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			t.Fatal(err)
		}
		p21DrainLimit = d
	}
	var scales []int
	for _, p := range strings.Split(env("P21LOAD_SCALES", "1"), ",") {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || n <= 0 {
			t.Fatalf("P21LOAD_SCALES: %q", p)
		}
		scales = append(scales, n)
	}
	all := p21Scenarios()
	var scenarios []p21Scenario
	for _, name := range strings.Split(env("P21LOAD_SCENARIOS", "BURST200"), ",") {
		sc, ok := all[strings.TrimSpace(name)]
		if !ok {
			t.Fatalf("P21LOAD_SCENARIOS: unknown %q", name)
		}
		if sc.mode == FeedModeRotating {
			sc.interval = rotation
			if sc.fault == "short_interval" {
				sc.interval = 12 * time.Second
			}
		}
		scenarios = append(scenarios, sc)
	}

	var db *database.DB
	journalNote := "journal=none(memory only)"
	if url := os.Getenv("P21LOAD_DATABASE_URL"); url != "" {
		for _, k := range []string{"DATABASE_URL", "PGPASSWORD", "PGHOST", "PGUSER", "PGDATABASE"} {
			if os.Getenv(k) != "" {
				t.Fatalf("%s is set: clear inherited database settings before a load run", k)
			}
		}
		var err error
		db, err = database.Connect(context.Background(), url)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var port int
		var name, user, version string
		if err := db.Pool.QueryRow(context.Background(), `select inet_server_port(), current_database(), current_user, current_setting('server_version')`).Scan(&port, &name, &user, &version); err != nil {
			t.Fatal(err)
		}
		if port != 55441 || !strings.HasPrefix(name, "champion_p21_load") || user != "champion" {
			t.Fatalf("not the disposable load database: port %d database %s user %s", port, name, user)
		}
		if err := db.Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
		journalNote = fmt.Sprintf("journal=PostgreSQL %s 127.0.0.1:%d/%s pool_max=%d", version, port, name, db.Pool.Stat().MaxConns())
	}

	var out *os.File
	if path := os.Getenv("P21LOAD_CSV"); path != "" {
		_, statErr := os.Stat(path)
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		out = f
		if statErr != nil {
			fmt.Fprintln(out, p21Header)
		}
	}
	machine := strings.NewReplacer(",", ";").Replace(env("P21LOAD_MACHINE", "not stated"))
	environment := fmt.Sprintf("%s/%s %s cpus=%d; %s; model: channel limit %d sends per %s; global limit %d requests per one-second window; send service time from the fixed table (p50 288ms p95 792ms max 864ms); other calls %dms; upstream pace %s per card; poll %s jitter<%s; display cap %d; coalesce window %s; cards about 880 chars; drain limit %s",
		runtime.GOOS, runtime.GOARCH, runtime.Version(), runtime.NumCPU(), journalNote, p21ChannelLimit, p21ChannelWindow, p21GlobalLimit, p21OtherCallMs, p21UpstreamPace, p21PollInterval, p21PollJitter, p21DisplayCap, feedCoalesceWindow, p21DrainLimit)

	for _, sc := range scenarios {
		for _, scale := range scales {
			for rep := 1 - warmups; rep <= reps; rep++ {
				r := runP21(t, sc, scale, text, rep, db)
				kind := "measured"
				if rep < 1 {
					kind = "warmup"
				}
				missing := r.requested - r.distinct - r.hiddenByCap
				if missing < 0 {
					missing = 0
				}
				eligible := r.requested - r.hiddenByCap
				thr := 0.0
				if r.last > r.first {
					thr = float64(r.distinct) / (r.last - r.first).Seconds()
				}
				var states []string
				for k, n := range r.states {
					states = append(states, fmt.Sprintf("%s=%d", k, n))
				}
				sort.Strings(states)
				jTotal := 0
				for _, n := range r.journalCalls {
					jTotal += n
				}
				perCard := 0.0
				if r.requested > 0 {
					perCard = float64(jTotal) / float64(r.requested)
				}
				note := "measured: counts; requests; journal and pool; cpu and memory of this process (fake Discord included). modelled: Discord service time and rate limits; the path before the feed (one card per 218ms after the read - read_to_visible includes it; detect_to_visible starts when the card is parsed and handed to the feed); every installation's read falls in the same half second (worst case for shared limits); idle time between polls skipped."
				if sc.mode == FeedModeRotating {
					note = fmt.Sprintf("measured: counts; requests; posting time of a cycle. accelerated: rotation interval %s instead of the production 10m; the wait for the tick is by design and scales with the interval.", sc.interval)
				}
				if sc.stagger {
					note = "measured in real time: every installation reads on its own phase of the ten-second poll; nothing skipped. modelled: Discord service time and rate limits; the path before the feed (one card per 218ms after the read)."
				}
				if sc.fault == "real_gap" {
					note = "measured in real time: every installation's read in the same half second; polls ten real seconds apart; nothing skipped. modelled: Discord service time and rate limits; the path before the feed."
				}
				jc := func(op string) int { return r.journalCalls[op] }
				jp := func(m map[string]time.Duration, op string) string {
					if r.journalCalls[op] == 0 {
						return ""
					}
					return p21Ms(m[op])
				}
				quiet := ",,,"
				if len(r.quietD2V) > 0 {
					quiet = p21Dist(r.quietD2V)
				}
				line := fmt.Sprintf("%s,%d,%s,%s,%s,%s,%s,%d,%d,%s,", sc.name, scale, sc.mode, tree, commit, label, text, p21Seed, rep, kind) +
					fmt.Sprintf("%d,%d,%d,%d,%d,%d,%d,%d,%d,", r.requested, eligible, r.distinct, missing, r.pendingEnd, r.heldEnd, r.unresolved, r.uncertainEnd, r.hiddenByCap) +
					fmt.Sprintf("%d,%d,%d,", r.dupAccepted, r.dupVisible, r.wrong) +
					fmt.Sprintf("%d,%d,%d,%d,%d,%d,%d,%d,", r.sendPosts, r.sendProcessed, r.positions, r.messages, r.deletedMsgs, r.limited, r.limitedGlobal, r.otherCalls) +
					p21Dist(r.d2v) + "," + p21Dist(r.r2v) + "," + p21Dist(r.waitBefore) + "," + p21Dist(r.service) + "," + p21Dist(r.enq) + "," + quiet + "," +
					fmt.Sprintf("%s,%s,%s,%d,%d,%.2f,", p21Ms(r.first), p21Ms(r.last), p21Ms(r.drain), r.queuePeak, r.queuePeakOne, thr) +
					fmt.Sprintf("%d,%d,%d,%d,%d,%d,%s,", r.batchReports, r.batchComplete, r.batchFalse, r.batchOver, r.batchIncomplete, r.batchMissing, strings.Join(states, " ")) +
					fmt.Sprintf("%.0f,%.0f,%.0f,%.0f,%.0f,%.0f,%.0f,%.0f,%.0f,%.0f,%.0f,", r.ledger["sent"], r.ledger["delivered"], r.ledger["attempted_positions"], r.ledger["latency_samples"], r.ledger["retries"], r.ledger["failed"],
						r.ledger["unknown_outcomes"], r.ledger["dropped"], r.ledger["repeat_confirmations"], r.ledger["ambiguous_replies"], r.ledger["reconciled"]) +
					fmt.Sprintf("%d,%.2f,%d,%d,%d,%d,%d,%d,%d,", jTotal, perCard, jc("record_intent"), jc("record_attempt"), jc("mark_posted"), jc("release_attempt"), jc("mark_removed"), jc("mark_dropped"), r.journalErrs) +
					fmt.Sprintf("%s,%s,%s,%s,%s,%s,", jp(r.journalP50, "record_intent"), jp(r.journalP95, "record_intent"), jp(r.journalP50, "record_attempt"), jp(r.journalP95, "record_attempt"), jp(r.journalP50, "mark_posted"), jp(r.journalP95, "mark_posted")) +
					fmt.Sprintf("%d,%d,%d,%s,", r.poolMax, r.poolAcquires, r.poolWaits, p21Ms(r.poolWaitTime)) +
					fmt.Sprintf("%.2f,%.1f,%.1f,%d,%d,%d,", r.cpu, r.heapMB, r.heapPeakMB, r.goBefore, r.goPeak, r.goAfter) +
					fmt.Sprintf("%.1f,%.1f,%s,%s,%s,%s", r.wall.Seconds(), r.simulated.Seconds(), note, r.warns, machine, environment)
				if out != nil {
					fmt.Fprintln(out, line)
				}
				t.Logf("P21LOAD|%s|scale=%d|%s|%s|%s|rep=%d(%s)|requested=%d distinct=%d missing=%d pending=%d held=%d unresolved=%d hidden=%d|dup_accepted=%d dup_visible=%d wrong=%d|send_requests=%d positions=%d 429=%d/%d other=%d|detect_to_visible p50/p95/p99/max ms=%s|read_to_visible=%s|batches reports=%d true=%d false=%d over=%d notcomplete=%d missing=%d %v|journal calls=%d (%.2f/card) %v|pool waits=%d/%d|cpu=%.2fs heap=%.1fMB goroutines %d/%d/%d|real=%.1fs simulated=%.1fs|warn=%s",
					sc.name, scale, sc.mode, tree, text, rep, kind, r.requested, r.distinct, missing, r.pendingEnd, r.heldEnd, r.unresolved, r.hiddenByCap, r.dupAccepted, r.dupVisible, r.wrong,
					r.sendPosts, r.positions, r.limited, r.limitedGlobal, r.otherCalls, p21Dist(r.d2v), p21Dist(r.r2v), r.batchReports, r.batchComplete, r.batchFalse, r.batchOver, r.batchIncomplete, r.batchMissing, states,
					jTotal, perCard, r.journalCalls, r.poolWaits, r.poolAcquires, r.cpu, r.heapMB, r.goBefore, r.goPeak, r.goAfter, r.wall.Seconds(), r.simulated.Seconds(), r.warns)
			}
		}
	}
}
