package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/nitrado"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/routing"
	"github.com/yourname/dayz-killfeed/internal/server"
)

// Production hardening phase 2, section 4: one synthetic ADM record followed through every
// stage an operator can ask about - source read, parser, persistence, scoring, routing, journal,
// Discord acknowledgement, GET /api/runtime/status, the server status and the voice counter -
// on the production engine, persistence queue, kill publisher, route resolver and rotating feed.
// Only the edges are fakes: the provider's file server, the store, the route table, the journal
// table and Discord. Nothing leaves the process.
//
// The fixture is two servers of one guild row with the same two player names on both, each with
// its own KILLFEED route. Three delays are created on purpose and must be told apart from the
// status surfaces alone:
//
//	provider lag      the game wrote the line p2ProviderLag before the provider exposed it
//	rotation delay    the card waits for the end of the feed's cycle (p2Cycle), on purpose
//	processing delay  parse, store, score and queue: what the bot itself spends

const (
	p2ProviderLag = 90 * time.Second
	p2Cycle       = 700 * time.Millisecond
	p2DiscordTime = 25 * time.Millisecond
)

// p2Source is the provider's file server for one game server.
type p2Source struct {
	mu      sync.Mutex
	content string
	mtime   time.Time
	reads   int
}

func (s *p2Source) ListLogs(context.Context, string) ([]nitrado.LogFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return []nitrado.LogFile{{Name: "DayZServer_x64.ADM", Path: "/logs/DayZServer_x64.ADM", Size: int64(len(s.content)), Modified: s.mtime, Type: "ADM"}}, nil
}

func (s *p2Source) ReadLog(context.Context, string, string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	return []byte(s.content), nil
}

func (s *p2Source) grow(lines string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.content += lines
	s.mtime = time.Now()
	return s.mtime
}

// p2Store is the durable store and the scorer: a kill is stored once per fingerprint and scored
// once per stored kill, as the kills table and the post-processor do.
type p2Store struct {
	mu      sync.Mutex
	players map[string]int64
	kills   map[string]repository.KillRecord
	points  map[int64]int
}

func newP2Store() *p2Store {
	return &p2Store{players: map[string]int64{}, kills: map[string]repository.KillRecord{}, points: map[int64]int{}}
}

func (s *p2Store) UpsertPlayer(_ context.Context, _ int64, dayzID, _ string, _ time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id, ok := s.players[dayzID]; ok {
		return id, nil
	}
	id := int64(len(s.players) + 1)
	s.players[dayzID] = id
	return id, nil
}

func (s *p2Store) InsertKill(ctx context.Context, k repository.KillRecord) error {
	_, err := s.InsertKillReturning(ctx, k)
	return err
}

// InsertKillReturning stores the kill and returns its row id; the queue scores only a kill that
// has one.
func (s *p2Store) InsertKillReturning(_ context.Context, k repository.KillRecord) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := fmt.Sprintf("%d|%s", k.ServerID, k.Fingerprint)
	if _, seen := s.kills[key]; seen {
		return 0, repository.ErrDuplicate
	}
	s.kills[key] = k
	return int64(len(s.kills)), nil
}

func (s *p2Store) InsertDeath(context.Context, repository.DeathRecord) error { return nil }

func (s *p2Store) ProcessPersistedKill(_ context.Context, _ int64, record repository.KillRecord, _ *killfeed.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.points[record.KillerPlayerID]++
}

func (s *p2Store) totals() (kills, points int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.points {
		points += n
	}
	return len(s.kills), points
}

// p2Routes is the installation route table: (server, route key) -> channel.
type p2Routes struct {
	mu      sync.Mutex
	channel map[string]string
	err     error
	lookups int
}

func (r *p2Routes) ResolveChannel(_ context.Context, _, serverID int64, routeKey string) (string, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lookups++
	if r.err != nil {
		return "", false, r.err
	}
	id := r.channel[fmt.Sprintf("%d|%s", serverID, routeKey)]
	return id, id != "", nil
}

func (r *p2Routes) set(serverID int64, routeKey, channelID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if channelID == "" {
		delete(r.channel, fmt.Sprintf("%d|%s", serverID, routeKey))
		return
	}
	r.channel[fmt.Sprintf("%d|%s", serverID, routeKey)] = channelID
}

func (r *p2Routes) fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

// p2Journal is the feed journal table.
type p2Journal struct {
	mu       sync.Mutex
	recorded map[string][]string // feed key -> nonces, in order
	posted   map[string]string   // nonce -> message id
}

func newP2Journal() *p2Journal {
	return &p2Journal{recorded: map[string][]string{}, posted: map[string]string{}}
}

func (j *p2Journal) Record(_ context.Context, feedKey string, cards []repository.FeedCard) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, c := range cards {
		j.recorded[feedKey] = append(j.recorded[feedKey], c.Nonce)
	}
	return nil
}

func (j *p2Journal) MarkPosted(_ context.Context, _ string, nonce, _ string, messageID string, _ time.Time) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.posted[nonce] = messageID
	return nil
}

func (j *p2Journal) MarkRemoved(context.Context, string, []string, time.Time) error { return nil }
func (j *p2Journal) MarkDropped(context.Context, string, []string, string, time.Time) error {
	return nil
}
func (j *p2Journal) Open(context.Context, string) ([]repository.FeedCard, error) { return nil, nil }
func (j *p2Journal) Purge(context.Context, time.Time) (int64, error)             { return 0, nil }

func (j *p2Journal) counts(feedKey string) (recorded, posted int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, n := range j.recorded[feedKey] {
		if j.posted[n] != "" {
			posted++
		}
	}
	return len(j.recorded[feedKey]), posted
}

// p2Discord is Discord: every accepted card with its channel and the time of the answer. fault,
// when set for a channel, is the error every send to it gets.
type p2Discord struct {
	mu    sync.Mutex
	next  int
	posts []p2Post
	fault map[string]error
	sends int
}

type p2Post struct {
	channel, title string
	at             time.Time
}

func (d *p2Discord) ChannelMessagesBulkDelete(string, []string, ...discordgo.RequestOption) error {
	return nil
}

func (d *p2Discord) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	time.Sleep(p2DiscordTime)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sends++
	if err := d.fault[channelID]; err != nil {
		return nil, err
	}
	d.next++
	for _, e := range data.Embeds {
		d.posts = append(d.posts, p2Post{channel: channelID, title: e.Title, at: time.Now()})
	}
	return &discordgo.Message{ID: fmt.Sprintf("m%d", d.next), ChannelID: channelID, Embeds: data.Embeds}, nil
}

func (d *p2Discord) in(channelID string) []p2Post {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []p2Post
	for _, p := range d.posts {
		if p.channel == channelID {
			out = append(out, p)
		}
	}
	return out
}

func (d *p2Discord) setFault(channelID string, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fault == nil {
		d.fault = map[string]error{}
	}
	if err == nil {
		delete(d.fault, channelID)
		return
	}
	d.fault[channelID] = err
}

// p2ServerIDs hands every test run its own servers: the delivery ledger and the latency registry
// are process-wide and keep their totals, so a repeated run must not meet an earlier run's.
var p2ServerIDs atomic.Int64

func p2ServerID() int64 { return 4250000 + p2ServerIDs.Add(1) }

// p2Server is one server's worker, wired as runServerWorker wires it.
type p2Server struct {
	id      int64
	src     *p2Source
	engine  *killfeed.Engine
	feed    *discord.RotatingFeed
	scope   discord.DeliveryScope
	feedKey string
	stop    func()
}

type p2World struct {
	t       *testing.T
	app     *App
	store   *p2Store
	routes  *p2Routes
	resolve *routing.Resolver
	journal *p2Journal
	api     *p2Discord
	client  *discord.Client
	// channelGuild, when set, is the bot's memory of which Discord server a channel is in.
	channelGuild func(channelID string) (string, bool)
}

func newP2World(t *testing.T) *p2World { return newP2WorldTTL(t, time.Hour) }

// newP2WorldTTL is newP2World with the route cache's lifetime chosen by the test.
func newP2WorldTTL(t *testing.T, routeTTL time.Duration) *p2World {
	t.Helper()
	client, err := discord.New("p2-trace-token") // never connected: the feeds post through p2Discord
	if err != nil {
		t.Fatal(err)
	}
	routes := &p2Routes{channel: map[string]string{}}
	return &p2World{t: t, app: &App{State: server.NewState()}, store: newP2Store(), routes: routes,
		resolve: routing.NewResolver(routes, routeTTL), journal: newP2Journal(), api: &p2Discord{}, client: client}
}

// p2Header starts an ADM file whose clock is the wall clock in UTC, so a line's own time can be
// compared with the time it was read.
func p2Header(at time.Time) string {
	at = at.UTC()
	return fmt.Sprintf("AdminLog started on %s at %s\n", at.Format("2006-01-02"), at.Format("15:04:05"))
}

func p2Kill(at time.Time, victim, killer string) string {
	return fmt.Sprintf(`%s | Player "%s" (DEAD) (id=id-%s pos=<4500.0, 9800.0, 12.0>) killed by Player "%s" (id=id-%s pos=<4520.0, 9810.0, 12.0>) with M4-A1 from 61.5 meters`+"\n",
		at.UTC().Format("15:04:05"), victim, strings.ReplaceAll(victim, " ", "-"), killer, strings.ReplaceAll(killer, " ", "-"))
}

// server starts one server's pipeline. guildRowID is shared by the servers of one guild.
func (w *p2World) server(id, guildRowID int64, mode string) *p2Server {
	w.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s := &p2Server{id: id, src: &p2Source{content: p2Header(time.Now().Add(-time.Hour)), mtime: time.Now()}, feedKey: fmt.Sprintf("KILLFEED:%d", id)}
	s.scope = discord.Deliveries.Activate(id)

	s.engine = killfeed.NewEngine(s.src, fmt.Sprintf("%d", id), killfeed.NewADMParser())
	s.engine.SetDiagnostics(killfeed.NewRuntimeDiagnostics(id))
	s.engine.SetServerUTCOffset(func() (int, bool) { return 0, true })
	w.app.registerPresenceEngine(id, s.engine)

	publisher := discord.NewKillfeedPublisher(w.client, "")
	publisher.SetRouting(w.resolve, guildRowID, id)
	s.feed = discord.NewRotatingFeed(w.api, nil, "", func(*discord.GuildSetup) string { return "" }, p2Cycle, 50)
	s.feed.SetRouteChannelResolver(publisher.RouteChannelID)
	s.feed.SetRouteLookup(publisher.RouteLookup)
	s.feed.SetMode(mode)
	s.feed.SetLatencyServerID(id)
	s.feed.SetDeliveryScope(s.scope)
	s.feed.SetJournal(w.journal, s.feedKey)
	publisher.SetFeed(s.feed)
	s.engine.SetKillPublisher(publisher)

	pq := killfeed.NewPersistenceQueueWithServerID(w.store, guildRowID, id, fmt.Sprintf("%d", id))
	pq.SetKillPostProcessor(w.store)
	s.engine.SetPersistence(pq)
	queueDone := make(chan struct{})
	go func() { defer close(queueDone); pq.Run(ctx) }()
	go s.feed.Run(ctx)
	w.app.addRotatingFeed(s.feed)

	var once sync.Once
	s.stop = func() {
		once.Do(func() {
			pq.Close()
			cancel()
			<-queueDone
			s.feed.WaitDone()
			w.app.removeRotatingFeeds(s.feed)
			discord.Deliveries.Retire(s.scope)
		})
	}
	w.t.Cleanup(s.stop)
	for i := 0; i < 2; i++ { // discovery, then the baseline read
		s.poll(w.t)
	}
	return s
}

func (s *p2Server) poll(t *testing.T) {
	t.Helper()
	if err := s.engine.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// status is the server status an owner sees for s, built by the production builder from the same
// readings its handler gathers.
func (w *p2World) status(s *p2Server, now time.Time) serverStatusResponse {
	in := ph01Inputs(now, discord.Deliveries.SnapshotServer(s.id)...)
	in.Fact.ServerID = s.id
	in.Watch.Sample.LastLogCheckAt = s.engine.SourceHealth().LastCycleAt
	in.Watch.Sample.LastLogLineAt = s.engine.Diagnostics().Snapshot().LastSourceGrowthAt
	in.ChannelGuild = w.channelGuild
	in.Feeds = map[string]*discord.FeedHealth{}
	if h := w.app.feedHealthFor(s.id, killfeedDeliveryRoute); h != nil {
		in.Feeds[killfeedDeliveryRoute] = h
	}
	return buildServerStatus(in)
}

func p2Wait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestP2TraceOneKillFromTheSourceToEveryStatusSurface(t *testing.T) {
	w := newP2World(t)
	const guildRow = 77
	serverA, serverB := p2ServerID(), p2ServerID()
	w.routes.set(serverA, routing.RouteKillfeed, "kills-a")
	w.routes.set(serverB, routing.RouteKillfeed, "kills-b")
	a := w.server(serverA, guildRow, discord.FeedModeRotating)
	b := w.server(serverB, guildRow, discord.FeedModeRotating)

	// Before the record exists: nothing is claimed.
	before := w.status(a, time.Now())
	if before.Discord.Killfeed.Accepted != 0 || before.LastKillPostedAt != nil {
		t.Fatalf("before the record: %+v", before.Discord.Killfeed)
	}
	if got := killfeed.FeedLatency.SnapshotServer(serverA); len(got) != 0 {
		t.Fatalf("before the record the latency block must be absent, got %+v", got)
	}

	// 1. Source. The game wrote the line p2ProviderLag ago; the provider exposes it only now.
	loggedAt := time.Now().Add(-p2ProviderLag)
	line := p2Kill(loggedAt, "Shared Victim", "Shared Killer")
	availableAt := a.src.grow(line)

	// 2-5. Source read, parser, persistence, scoring, routing, journal: one poll.
	a.poll(t)
	readAt := time.Now()
	p2Wait(t, "the kill to be stored and scored", func() bool { kills, points := w.store.totals(); return kills == 1 && points == 1 })
	kills, points := w.store.totals()
	if kills != 1 || points != 1 {
		t.Fatalf("after the poll: %d kill(s) stored, %d point(s) scored; want 1 and 1", kills, points)
	}
	diag := a.engine.Diagnostics().Snapshot()
	if diag.LastDownloadSuccess.Before(availableAt) || diag.LastParsedEventAt.IsZero() || diag.LastPersistenceResult != "SUCCESS" || diag.LastPersistenceAt.IsZero() {
		t.Fatalf("pipeline diagnostics after the poll: read %v parsed %v persisted %v (%s)", diag.LastDownloadSuccess, diag.LastParsedEventAt, diag.LastPersistenceAt, diag.LastPersistenceResult)
	}
	if rec, posted := w.journal.counts(a.feedKey); rec != 1 || posted != 0 {
		t.Fatalf("journal after the poll: %d recorded, %d posted; want the card recorded before it is posted", rec, posted)
	}

	// The card now waits for the end of the cycle. The status says so, in the feed's own terms.
	waiting := w.status(a, time.Now())
	k := waiting.Discord.Killfeed
	if k.Queued != 1 || k.Journaled != 1 || k.Accepted != 0 || k.Sent != 0 {
		t.Fatalf("waiting card: queued %d journaled %d sent %d accepted %d; want 1 1 0 0", k.Queued, k.Journaled, k.Sent, k.Accepted)
	}
	if k.Pending == nil || *k.Pending != 1 || k.MemoryOnly == nil || *k.MemoryOnly != 0 || k.Uncertain == nil || *k.Uncertain != 0 {
		t.Fatalf("waiting card: pending %v memoryOnly %v uncertain %v; want 1 0 0", k.Pending, k.MemoryOnly, k.Uncertain)
	}
	if k.Holdup == nil || *k.Holdup != holdupBatchDelay || k.Mode == nil || *k.Mode != discord.FeedModeRotating || k.Journal == nil || *k.Journal != discord.FeedJournalOK {
		t.Fatalf("waiting card: holdup %v mode %v journal %v; want %s, rotating, OK", k.Holdup, k.Mode, k.Journal, holdupBatchDelay)
	}
	if k.OldestPendingAt == nil || k.ObservedAt == nil || k.CountersSince == nil || k.Evidence == nil || *k.Evidence != deliveryEvidenceLive {
		t.Fatalf("waiting card: oldestPendingAt %v observedAt %v countersSince %v evidence %v", k.OldestPendingAt, k.ObservedAt, k.CountersSince, k.Evidence)
	}
	if waiting.LastKillPostedAt != nil {
		t.Fatalf("a waiting card was reported as posted at %v", *waiting.LastKillPostedAt)
	}
	// The other server of the guild has no card and no evidence borrowed from this one.
	if other := w.status(b, time.Now()).Discord.Killfeed; other.Queued != 0 || other.Accepted != 0 || (other.Pending != nil && *other.Pending != 0) {
		t.Fatalf("server B shows server A's card: %+v", other)
	}

	// 6. Discord acknowledgement, at the end of the cycle, in server A's channel only.
	p2Wait(t, "the card in kills-a", func() bool { return len(w.api.in("kills-a")) == 1 })
	post := w.api.in("kills-a")[0]
	if n := len(w.api.in("kills-b")); n != 0 {
		t.Fatalf("%d card(s) of server A reached server B's channel", n)
	}
	p2Wait(t, "the journal to mark the card posted", func() bool { _, posted := w.journal.counts(a.feedKey); return posted == 1 })
	p2Wait(t, "the latency sample", func() bool { return len(killfeed.FeedLatency.SnapshotServer(serverA)) == 1 })

	// 7. GET /api/runtime/status: the health block and the latency block of this server.
	health := w.app.runtimeHealth(serverA, "BOUND")
	if len(health.Deliveries) != 1 || health.Deliveries[0].Route != "KILLFEED" || health.Deliveries[0].ServerID != serverA {
		t.Fatalf("runtime health deliveries = %+v", health.Deliveries)
	}
	d := health.Deliveries[0]
	if d.Queued != 1 || d.Journaled != 1 || d.Sent != 1 || d.Delivered != 1 || d.Failed != 0 || d.State() != "OK" || d.ChannelID != "kills-a" {
		t.Fatalf("runtime health delivery record = %+v", d)
	}
	if health.LastSourceReadAt == nil || health.LastSourceGrowthAt == nil || health.LastPersistedEventAt == nil || health.LastDiscordDeliveryAt == nil {
		t.Fatalf("runtime health times: read %v growth %v persisted %v delivered %v", health.LastSourceReadAt, health.LastSourceGrowthAt, health.LastPersistedEventAt, health.LastDiscordDeliveryAt)
	}
	// Server B's own record says where its feed points and nothing else: no card, no channel
	// and no delivery time of server A.
	got := w.app.runtimeHealth(serverB, "BOUND")
	if got.LastDiscordDeliveryAt != nil || got.FailedDeliveries != 0 {
		t.Fatalf("server B's runtime health carries server A's delivery: %+v", got.Deliveries)
	}
	for _, r := range got.Deliveries {
		if r.ServerID != serverB || r.Delivered != 0 || r.Queued != 0 || r.Sent != 0 || r.ChannelID == "kills-a" || r.DestinationChannelID == "kills-a" {
			t.Fatalf("server B's runtime health carries server A's delivery: %+v", r)
		}
	}

	// The three delays, from the latency block alone.
	lat := killfeed.FeedLatency.SnapshotServer(serverA)[0]
	hour := lat.LastHour
	if lat.Feed != "KILLFEED" || lat.DeliveredSinceStart != 1 || hour.Cards != 1 || lat.CardsWithoutServerClock != 0 || lat.CardsWithImplausibleServerClock != 0 {
		t.Fatalf("latency block = %+v", lat)
	}
	provider := time.Duration(hour.GameLogToBotReadMs.P50Ms) * time.Millisecond
	processing := time.Duration(hour.BotReadToQueuedMs.P50Ms) * time.Millisecond
	rotation := time.Duration(hour.QueuedToDiscordAcceptedMs.P50Ms) * time.Millisecond
	// The line's clock has whole seconds, so the provider lag is exact to a second either way.
	if provider < p2ProviderLag-2*time.Second || provider > p2ProviderLag+10*time.Second {
		t.Fatalf("provider lag reported as %v, want about %v", provider, p2ProviderLag)
	}
	if processing < 0 || processing > 5*time.Second {
		t.Fatalf("processing delay reported as %v", processing)
	}
	// The card was queued inside a cycle and accepted after it ended: at least the Discord
	// request, at most one cycle and the request (with room for a loaded machine).
	if rotation < p2DiscordTime || rotation > p2Cycle+5*time.Second {
		t.Fatalf("rotation delay reported as %v, want between %v and a cycle of %v", rotation, p2DiscordTime, p2Cycle)
	}
	if whole := time.Duration(hour.GameLogToDiscordAcceptedMs.P50Ms) * time.Millisecond; whole < provider+rotation-time.Second || whole > provider+processing+rotation+time.Second {
		t.Fatalf("whole trip %v is not provider %v + processing %v + rotation %v", whole, provider, processing, rotation)
	}
	if got := post.at.Sub(readAt); got > p2Cycle+5*time.Second {
		t.Fatalf("the card was accepted %v after the read", got)
	}
	t.Logf("delays told apart from the status alone: provider %v, processing %v, rotation %v (cycle %v)", provider, processing, rotation, p2Cycle)

	// The same block as JSON carries no player, name or channel: numbers and the feed's name.
	raw, err := json.Marshal(RuntimeStatusResponse{OK: true, FeedLatency: killfeed.FeedLatency.SnapshotServer(serverA)})
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"Shared Victim", "Shared Killer", "kills-a", "id-Shared"} {
		if strings.Contains(string(raw), private) {
			t.Fatalf("runtime status latency block leaks %q: %s", private, raw)
		}
	}

	// 8. The owner's server status after the acknowledgement.
	done := w.status(a, time.Now())
	k = done.Discord.Killfeed
	if k.State != "OK" || k.Queued != 1 || k.Journaled != 1 || k.Sent != 1 || k.Accepted != 1 || k.Failed != 0 || k.Dropped != 0 || k.Hidden != 0 || k.Unrouted != 0 {
		t.Fatalf("delivered card: %+v", k)
	}
	if *k.Pending != 0 || *k.Holdup != holdupConfirmed || k.LastAcceptedAt == nil || done.LastKillPostedAt == nil || k.NextCycleAt == nil {
		t.Fatalf("delivered card: pending %d holdup %s lastAccepted %v nextCycle %v", *k.Pending, *k.Holdup, k.LastAcceptedAt, k.NextCycleAt)
	}
	if dest := ph01Dest(t, done, "KILLFEED"); dest.State != discord.DestinationOK || dest.ChannelID == nil || *dest.ChannelID != "kills-a" || dest.Source == nil || *dest.Source != discord.DestinationRoute {
		t.Fatalf("destination after the acknowledgement = %+v", dest)
	}

	// 9. A replay of the same line (the provider serves the file again, the line is re-read) is
	// stored, scored and posted once.
	a.src.grow(line)
	a.poll(t)
	time.Sleep(p2Cycle + 200*time.Millisecond)
	if kills, points := w.store.totals(); kills != 1 || points != 1 {
		t.Fatalf("after the replayed line: %d kill(s), %d point(s); want 1 and 1", kills, points)
	}
	if n := len(w.api.in("kills-a")); n != 1 {
		t.Fatalf("after the replayed line: %d card(s) in kills-a, want 1", n)
	}

	// 10. The same names on the other server are that server's own kill, card and channel.
	b.src.grow(p2Kill(time.Now().Add(-5*time.Second), "Shared Victim", "Shared Killer"))
	b.poll(t)
	p2Wait(t, "server B's card in kills-b", func() bool { return len(w.api.in("kills-b")) == 1 })
	if kills, _ := w.store.totals(); kills != 2 {
		t.Fatalf("two servers, one line each: %d kills stored, want 2", kills)
	}
	if n := len(w.api.in("kills-a")); n != 1 {
		t.Fatalf("server B's kill added a card to server A's channel (%d there)", n)
	}

	// 11. The voice counter and the count in the runtime status: one authority, never a guess.
	if h := w.app.runtimeHealth(serverA, "BOUND"); h.PlayersOnline != nil || h.PlayersSource != counterSourceUnknown {
		t.Fatalf("no presence evidence yet, but the status shows %v from %s", *h.PlayersOnline, h.PlayersSource)
	}
	live := &fakeLive{}
	voice := &fakeVoiceChannel{name: "", edited: make(chan string, 16)}
	counter := discord.NewVoiceChannelCounter(voice, "vc-online")
	counter.SetDebounce(0)
	counter.SetMinRenameInterval(0)
	w.app.publicCounterServerID = serverA
	w.app.registerCounterSource(serverA, counterSource{serviceID: fmt.Sprintf("%d", serverA), live: live, engine: a.engine})
	// A provider answer about another service is never this server's count.
	live.set(started(9), nil)
	w.app.evaluateOnlineCounter(context.Background(), counter)
	if h := w.app.runtimeHealth(serverA, "BOUND"); h.PlayersOnline != nil {
		t.Fatalf("another service's answer became this server's count: %d", *h.PlayersOnline)
	}
	live.set(nitrado.GameserverLive{ServiceID: serverA, Status: "started", Slots: 18, PlayerCurrent: intp(3), PlayerMax: 18}, nil)
	w.app.evaluateOnlineCounter(context.Background(), counter)
	p2Wait(t, "the voice channel name", func() bool { name, _ := voice.current(); return name == discord.OnlineCounterName(3, 18) })
	h := w.app.runtimeHealth(serverA, "BOUND")
	if h.PlayersOnline == nil || *h.PlayersOnline != 3 || h.PlayersSource != counterSourceNitrado {
		t.Fatalf("runtime status count after the counter evaluated: %v from %s; want 3 from %s", h.PlayersOnline, h.PlayersSource, counterSourceNitrado)
	}
	if hb := w.app.runtimeHealth(serverB, "BOUND"); hb.PlayersOnline != nil {
		t.Fatalf("server B shows server A's player count %d", *hb.PlayersOnline)
	}

	// No request was made per kill beyond the send itself, and the route was read from the
	// resolver's cache: two servers, one KILLFEED lookup each.
	w.api.mu.Lock()
	sends := w.api.sends
	w.api.mu.Unlock()
	w.routes.mu.Lock()
	lookups := w.routes.lookups
	w.routes.mu.Unlock()
	if sends != 2 || lookups != 2 {
		t.Fatalf("%d Discord request(s) and %d route read(s) for two cards; want 2 and 2", sends, lookups)
	}
}

// A card that cannot be posted stays visible and explained: the owner's status names the
// destination fault of that server only, and a second server's success in the same process and
// guild does not clear it.
func TestP2TraceAFaultedDestinationStaysVisibleBesideAHealthyServer(t *testing.T) {
	w := newP2World(t)
	const guildRow = 78
	serverA, serverB := p2ServerID(), p2ServerID()
	w.routes.set(serverA, routing.RouteKillfeed, "gone-a")
	w.routes.set(serverB, routing.RouteKillfeed, "kills-b")
	w.api.setFault("gone-a", &discordgo.RESTError{Response: &http.Response{StatusCode: 404, Header: http.Header{}}, Message: &discordgo.APIErrorMessage{Code: discordgo.ErrCodeUnknownChannel, Message: "Unknown Channel"}})
	a := w.server(serverA, guildRow, discord.FeedModeImmediate)
	b := w.server(serverB, guildRow, discord.FeedModeImmediate)

	a.src.grow(p2Kill(time.Now().Add(-3*time.Second), "Victim One", "Killer One"))
	a.poll(t)
	p2Wait(t, "server A's fault", func() bool {
		rec := discord.Deliveries.SnapshotServer(serverA)
		return len(rec) == 1 && rec[0].State() == discord.DeliveryConfigFault
	})
	b.src.grow(p2Kill(time.Now().Add(-2*time.Second), "Victim Two", "Killer Two"))
	b.poll(t)
	p2Wait(t, "server B's card", func() bool { return len(w.api.in("kills-b")) == 1 })
	// The card is in the channel a moment before its delivery is recorded; the status reads the record.
	p2Wait(t, "server B's delivery to be recorded", func() bool {
		rec := discord.Deliveries.SnapshotServer(serverB)
		return len(rec) == 1 && rec[0].State() == "OK"
	})

	sa, sb := w.status(a, time.Now()), w.status(b, time.Now())
	if dest := ph01Dest(t, sa, "KILLFEED"); dest.State != discord.DestinationChannelDeleted || dest.Fix == nil || *dest.Fix != destinationFixAssign || dest.Saving == nil || !*dest.Saving {
		t.Fatalf("server A's destination after server B's success = %+v", dest)
	}
	if sa.Discord.Killfeed.Accepted != 0 || sa.LastKillPostedAt != nil || *sa.Discord.Killfeed.Holdup != holdupRouteUnavailable {
		t.Fatalf("server A's delivery after server B's success: %+v holdup %s", sa.Discord.Killfeed, *sa.Discord.Killfeed.Holdup)
	}
	if len(sa.Discord.Problems) != 1 || sa.Discord.Problems[0].Problem != "CHANNEL_OR_PERMISSION" || *sa.Discord.Problems[0].ChannelID != "gone-a" {
		t.Fatalf("server A's problems = %+v", sa.Discord.Problems)
	}
	if dest := ph01Dest(t, sb, "KILLFEED"); dest.State != discord.DestinationOK || len(sb.Discord.Problems) != 0 || sb.Discord.Killfeed.Accepted != 1 {
		t.Fatalf("server B beside a faulted neighbour: %+v problems %+v", dest, sb.Discord.Problems)
	}
	if ha := w.app.runtimeHealth(serverA, "BOUND"); ha.FailedDeliveries == 0 || ha.LastDiscordDeliveryAt != nil {
		t.Fatalf("server A's runtime health: failed %d, last delivery %v", ha.FailedDeliveries, ha.LastDiscordDeliveryAt)
	}
	// The kill itself is stored and scored whatever became of the card.
	p2Wait(t, "both kills to be scored", func() bool { _, points := w.store.totals(); return points == 2 })
	if kills, points := w.store.totals(); kills != 2 || points != 2 {
		t.Fatalf("%d kills stored and %d scored, want 2 and 2", kills, points)
	}

	// A route table that cannot be read is not "no route", and is not answered from another server.
	w.resolve.InvalidateAll()
	w.routes.fail(errors.New("route table unavailable"))
	a.src.grow(p2Kill(time.Now().Add(-time.Second), "Victim Three", "Killer Three"))
	a.poll(t)
	p2Wait(t, "the failed lookup in server A's record", func() bool {
		rec := discord.Deliveries.SnapshotServer(serverA)
		return len(rec) == 1 && rec[0].Destination == discord.DestinationLookupFailed
	})
	if dest := ph01Dest(t, w.status(a, time.Now()), "KILLFEED"); dest.State != discord.DestinationRouteLookupFailed || dest.Fix != nil {
		t.Fatalf("destination while the route table is unreadable = %+v", dest)
	}
	if n := len(w.api.in("kills-b")); n != 1 {
		t.Fatalf("server A's card went to server B's channel while its route could not be read (%d there)", n)
	}
}
