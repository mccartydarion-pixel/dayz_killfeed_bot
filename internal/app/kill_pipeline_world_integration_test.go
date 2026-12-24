//go:build integration

package app

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/bounties"
	"github.com/yourname/dayz-killfeed/internal/database"
	competitiveevents "github.com/yourname/dayz-killfeed/internal/events"
	"github.com/yourname/dayz-killfeed/internal/factionstats"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/linking"
	"github.com/yourname/dayz-killfeed/internal/nitrado"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// killWorld is the fixture of the core-optimization phase 6 tests (B10 awards, B08 stages): one
// fresh guild with its servers on the disposable PostgreSQL, and the PRODUCTION persistence store
// adapter over the real repositories, on a connection pool that records every SQL statement.
//
// What the guild has: an active SERVER ranked season per server (100 RP a kill), one active
// MOST_KILLS event, the bounty service, streaks, lives, the anti-farming pair check, the profile
// and head-to-head reads, the tournament service (with no live tournament: its lookup runs and
// finds nothing), and the Faction Hub lookup (with no faction members: its query runs and finds
// nothing). What it does not have: a Faction Hub faction or war, a live tournament, a VIP badge,
// the ranked-tag automation, Discord (the card "queue" is a recorder) and the life-recap DM.
type killWorld struct {
	t       *testing.T
	ctx     context.Context
	pool    *pgxpool.Pool
	trace   *sqlTrace
	guildID int64
	servers []int64
	seasons []int64
	eventID int64
	adapter *persistenceStoreAdapter
	bounty  *bounties.Service
	label   string
}

// sqlTrace records every statement the pool sends: text, start and duration. It is a pgx
// QueryTracer, so BEGIN and COMMIT count as the round trips they are.
type sqlTrace struct {
	mu    sync.Mutex
	on    bool
	stmts []tracedStmt
}

// tracedStmt is one statement: Start and End are p6Now readings, Conn tells the connections of
// one moment apart (a transaction's BEGIN and COMMIT belong with the statements between them).
type tracedStmt struct {
	SQL        string
	Start, End int64
	Conn       *pgx.Conn
	Err        error
}

func (s tracedStmt) Dur() time.Duration { return time.Duration(s.End - s.Start) }

type sqlTraceKey struct{}

type sqlTraceStart struct {
	sql string
	at  int64
}

func (s *sqlTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, sqlTraceKey{}, sqlTraceStart{sql: data.SQL, at: p6Now()})
}

func (s *sqlTrace) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	start, ok := ctx.Value(sqlTraceKey{}).(sqlTraceStart)
	if !ok {
		return
	}
	end := p6Now()
	s.mu.Lock()
	if s.on {
		s.stmts = append(s.stmts, tracedStmt{SQL: start.sql, Start: start.at, End: end, Conn: conn, Err: data.Err})
	}
	s.mu.Unlock()
}

func (s *sqlTrace) record(on bool) {
	s.mu.Lock()
	s.on = on
	s.mu.Unlock()
}

// take returns what was recorded and starts over.
func (s *sqlTrace) take() []tracedStmt {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.stmts
	s.stmts = nil
	return out
}

func newKillWorld(t *testing.T, label string, servers int) *killWorld {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		if os.Getenv("REQUIRE_INTEGRATION_DB") == "1" {
			t.Fatal("TEST_DATABASE_URL is required")
		}
		t.Skip("TEST_DATABASE_URL is not set")
	}
	if os.Getenv("ALLOW_INTEGRATION_DB_TESTS") != "true" {
		t.Fatal("set ALLOW_INTEGRATION_DB_TESTS=true for a non-production database")
	}
	ctx := context.Background()
	db, err := database.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	trace := &sqlTrace{}
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	w := &killWorld{t: t, ctx: ctx, pool: pool, trace: trace, label: label}
	suffix := time.Now().UnixNano()
	w.guildID, err = repository.NewGuildRepository(pool).UpsertGuild(ctx, repository.GuildRecord{DiscordGuildID: fmt.Sprintf("p6-%s-%d", label, suffix)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Only this test's guild and what hangs off it.
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, id := range w.seasons {
			if _, err := pool.Exec(c, `DELETE FROM ranked_awards WHERE season_id=$1`, id); err != nil {
				t.Logf("cleanup of the awards of ranked season %d: %v", id, err)
			}
			if _, err := pool.Exec(c, `DELETE FROM ranked_seasons WHERE id=$1`, id); err != nil {
				t.Logf("cleanup of ranked season %d: %v", id, err)
			}
		}
		if _, err := pool.Exec(c, `DELETE FROM guilds WHERE id=$1`, w.guildID); err != nil {
			t.Logf("cleanup of guild %d: %v", w.guildID, err)
		}
	})
	seasonStart := time.Now().UTC().Add(-48 * time.Hour)
	for i := 0; i < servers; i++ {
		server, err := repository.NewServerRepository(pool).UpsertGameServer(ctx, repository.GameServer{GuildID: w.guildID, Provider: "fixture",
			ProviderServiceID: fmt.Sprintf("p6-%s-%d-%d", label, suffix, i), Game: "dayz", Platform: "PLAYSTATION", Status: "CONNECTED", Active: true})
		if err != nil {
			t.Fatal(err)
		}
		w.servers = append(w.servers, server.ID)
		var seasonID int64
		if err := pool.QueryRow(ctx, `INSERT INTO ranked_seasons(scope,platform,server_id,status,rp_per_kill,thresholds,starts_at)
VALUES('SERVER','PLAYSTATION',$1,'ACTIVE',100,ARRAY[100,300,600,1000,1500,2100,2800]::bigint[],$2) RETURNING id`, server.ID, seasonStart).Scan(&seasonID); err != nil {
			t.Fatal(err)
		}
		w.seasons = append(w.seasons, seasonID)
	}
	events := repository.NewEventRepository(pool)
	event, err := events.CreateEvent(ctx, repository.CompetitiveEvent{GuildID: w.guildID, Type: competitiveevents.TypeMostKills, Name: "P6 most kills",
		Status: competitiveevents.StatusActive, StartsAt: &seasonStart, Config: []byte(`{}`)}, "p6-test")
	if err != nil {
		t.Fatal(err)
	}
	w.eventID = event.ID

	bountyRepo := repository.NewBountyRepository(pool)
	w.bounty = bounties.NewService(bountyRepo, nil)
	tournaments := (&App{Tournaments: repository.NewTournamentRepository(pool)}).newTournamentService()
	w.adapter = &persistenceStoreAdapter{
		players: repository.NewPlayerRepository(pool), kills: repository.NewKillRepository(pool), deaths: repository.NewDeathRepository(pool),
		seasons: repository.NewSeasonRepository(pool), ranked: repository.NewRankedRepository(pool), factions: repository.NewFactionRepository(pool),
		hubFactions: repository.NewFactionHubMembershipRepository(pool), wars: repository.NewPostgresWarRepository(pool), events: events,
		vip: repository.NewVIPRepository(pool), bounties: bountyRepo, bountySvc: w.bounty, streaks: repository.NewStreakRepository(pool),
		anomalies: repository.NewAnomalyRepository(pool), activity: repository.NewActivityRepository(pool), servers: repository.NewServerRepository(pool),
		stats: repository.NewStatsRepository(pool), analytics: repository.NewAnalyticsRepository(pool),
		factionStats: factionstats.NewService(repository.NewHubStatsRepository(pool), factionstats.Options{}),
		lives:        repository.NewLifeRepository(pool), tournaments: tournaments,
	}
	return w
}

// player makes sure a player exists and returns its row id.
func (w *killWorld) player(dayzID, name string) int64 {
	w.t.Helper()
	id, err := w.adapter.players.UpsertPlayer(w.ctx, w.guildID, dayzID, name, time.Now())
	if err != nil {
		w.t.Fatal(err)
	}
	return id
}

// link gives the player a VERIFIED Discord link, as a linked player has.
func (w *killWorld) link(playerID int64, discordUserID string) {
	w.t.Helper()
	links := repository.NewLinkRepository(w.pool)
	if err := links.CreatePending(w.ctx, linking.LinkRecord{GuildID: w.guildID, DiscordUserID: discordUserID, PlayerID: playerID,
		RequestedName: discordUserID, Status: linking.StatusPending, ChallengeHash: "p6", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		w.t.Fatal(err)
	}
	if err := links.Verify(w.ctx, w.guildID, discordUserID, playerID); err != nil {
		w.t.Fatal(err)
	}
}

// placeBounty puts a manual bounty on the player on one server.
func (w *killWorld) placeBounty(serverIdx int, target int64, amount int64) {
	w.t.Helper()
	if _, err := w.bounty.Place(w.ctx, bounties.PlaceRequest{GuildID: w.guildID, ServerID: w.servers[serverIdx], TargetPlayerID: target, Amount: amount, PlacedBy: "p6-admin"}); err != nil {
		w.t.Fatal(err)
	}
}

// cardRecorder stands where the Discord feed's queue stands: PublishKill/PublishDeath is the
// "card queued" moment. It keeps every event so a test can read what the card would have shown.
type cardRecorder struct {
	mu     sync.Mutex
	kills  []*killfeed.Event
	deaths []*killfeed.Event
	at     []int64 // p6Now reading when each kill card was queued
	// onKill, when set, runs inside the hook, on the persistence queue's goroutine.
	onKill func(*killfeed.Event)
}

func (c *cardRecorder) PublishKill(ev *killfeed.Event) error {
	c.mu.Lock()
	c.kills = append(c.kills, ev)
	c.at = append(c.at, p6Now())
	hook := c.onKill
	c.mu.Unlock()
	if hook != nil {
		hook(ev)
	}
	return nil
}

func (c *cardRecorder) PublishDeath(ev *killfeed.Event) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deaths = append(c.deaths, ev)
	return nil
}

func (c *cardRecorder) counts() (kills, deaths int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.kills), len(c.deaths)
}

func (c *cardRecorder) killCards() []*killfeed.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*killfeed.Event(nil), c.kills...)
}

func (c *cardRecorder) queuedAt() []int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]int64(nil), c.at...)
}

// queue starts a production persistence queue for one server over the production adapter, with
// both post-processors and the two publish hooks, as runServerWorker wires them.
func (w *killWorld) queue(serverIdx int, cards *cardRecorder) (*killfeed.PersistenceQueue, func()) {
	w.t.Helper()
	q := killfeed.NewPersistenceQueueWithServerID(w.adapter, w.guildID, w.servers[serverIdx], fmt.Sprintf("p6-%s-%d", w.label, serverIdx))
	q.SetKillPostProcessor(w.adapter)
	q.SetDeathPostProcessor(w.adapter)
	q.SetKillPersistedHook(func(ev *killfeed.Event) { _ = cards.PublishKill(ev) })
	q.SetDeathPersistedHook(func(ev *killfeed.Event) { _ = cards.PublishDeath(ev) })
	ctx, cancel := context.WithCancel(context.Background())
	go q.Run(ctx)
	var once sync.Once
	stop := func() { once.Do(func() { cancel(); q.Close() }) }
	w.t.Cleanup(stop)
	return q, stop
}

// killTotals is every durable effect of the guild's kills, counted from the tables.
type killTotals struct {
	Kills, PvPDeaths, OtherDeaths int
	KillsWithoutVictimDeath       int
	RankedAwards                  int   // ranked_awards rows of the guild's kills
	RankedRP                      int64 // their summed amount
	KillsWithoutRankedAward       int
	StreakRows                    int   // player_combat_stats rows
	StreakSum                     int64 // sum of current_streak
	BestStreakSum                 int64
	BountiesActive                int
	BountiesClaimed               int
	BountyPayouts                 int   // point_transactions of type BOUNTY_CLAIM
	BountyPoints                  int64 // their summed amount
	EventKills                    int   // event_kills rows of the guild's event
	EventScore                    float64
	EventScoreKills               int64
	Lives                         int // player_lives rows (ended lives)
	AnomalyFlags                  int
}

func (w *killWorld) totals() killTotals {
	w.t.Helper()
	var k killTotals
	err := w.pool.QueryRow(w.ctx, `SELECT
 (SELECT COUNT(*) FROM kills WHERE guild_id=$1),
 (SELECT COUNT(*) FROM deaths WHERE guild_id=$1 AND death_type='PVP'),
 (SELECT COUNT(*) FROM deaths WHERE guild_id=$1 AND death_type<>'PVP'),
 (SELECT COUNT(*) FROM kills k WHERE k.guild_id=$1 AND k.victim_player_id IS DISTINCT FROM k.killer_player_id AND NOT EXISTS (
    SELECT 1 FROM deaths d WHERE d.guild_id=k.guild_id AND d.player_id=k.victim_player_id AND d.event_fingerprint='pvp:'||k.event_fingerprint)),
 (SELECT COUNT(*) FROM ranked_awards a JOIN kills k ON k.id=a.kill_id WHERE k.guild_id=$1),
 (SELECT COALESCE(SUM(a.amount),0) FROM ranked_awards a JOIN kills k ON k.id=a.kill_id WHERE k.guild_id=$1),
 (SELECT COUNT(*) FROM kills k WHERE k.guild_id=$1 AND NOT EXISTS (SELECT 1 FROM ranked_awards a WHERE a.kill_id=k.id)),
 (SELECT COUNT(*) FROM player_combat_stats WHERE guild_id=$1),
 (SELECT COALESCE(SUM(current_streak),0) FROM player_combat_stats WHERE guild_id=$1),
 (SELECT COALESCE(SUM(best_streak),0) FROM player_combat_stats WHERE guild_id=$1),
 (SELECT COUNT(*) FROM bounties WHERE guild_id=$1 AND status='ACTIVE'),
 (SELECT COUNT(*) FROM bounties WHERE guild_id=$1 AND status='CLAIMED'),
 (SELECT COUNT(*) FROM point_transactions WHERE guild_id=$1 AND reason_type='BOUNTY_CLAIM'),
 (SELECT COALESCE(SUM(amount),0) FROM point_transactions WHERE guild_id=$1 AND reason_type='BOUNTY_CLAIM'),
 (SELECT COUNT(*) FROM event_kills WHERE event_id=$2),
 (SELECT COALESCE(SUM(score),0) FROM event_scores WHERE event_id=$2),
 (SELECT COALESCE(SUM(kills),0) FROM event_scores WHERE event_id=$2),
 (SELECT COUNT(*) FROM player_lives WHERE guild_id=$1),
 (SELECT COUNT(*) FROM combat_anomaly_flags WHERE guild_id=$1)`, w.guildID, w.eventID).Scan(
		&k.Kills, &k.PvPDeaths, &k.OtherDeaths, &k.KillsWithoutVictimDeath, &k.RankedAwards, &k.RankedRP, &k.KillsWithoutRankedAward,
		&k.StreakRows, &k.StreakSum, &k.BestStreakSum, &k.BountiesActive, &k.BountiesClaimed, &k.BountyPayouts, &k.BountyPoints,
		&k.EventKills, &k.EventScore, &k.EventScoreKills, &k.Lives, &k.AnomalyFlags)
	if err != nil {
		w.t.Fatal(err)
	}
	return k
}

func (w *killWorld) streak(playerID int64) (current, best int) {
	w.t.Helper()
	err := w.pool.QueryRow(w.ctx, `SELECT current_streak,best_streak FROM player_combat_stats WHERE guild_id=$1 AND player_id=$2`, w.guildID, playerID).Scan(&current, &best)
	if err != nil && err != pgx.ErrNoRows {
		w.t.Fatal(err)
	}
	return
}

// p6KillLine is one ADM kill line. Ids are "id-"+name.
func p6KillLine(clock, victim, killer string, meters float64) string {
	return fmt.Sprintf(`%s | Player "%s" (DEAD) (id=id-%s pos=<4500.0, 9800.0, 12.0>) killed by Player "%s" (id=id-%s pos=<4520.0, 9810.0, 12.0>) with M4-A1 from %.4f meters`+"\n",
		clock, victim, victim, killer, killer, meters)
}

func p6DeathLine(clock, player string) string {
	return fmt.Sprintf(`%s | Player "%s" (DEAD) (id=id-%s pos=<7000.0, 1200.0, 8.0>) died. Stats> Water: 0 Energy: 0 Bleed sources: 0`+"\n", clock, player, player)
}

// p6Files is an in-memory Nitrado file server for the production engine: ListLogs, StatFile, ReadLog.
type p6Files struct {
	mu    sync.Mutex
	files map[string]*p6File
}

type p6File struct {
	content  []byte
	modified time.Time
}

func newP6Files() *p6Files { return &p6Files{files: map[string]*p6File{}} }

func (f *p6Files) put(path, content string, modified time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[path] = &p6File{content: []byte(content), modified: modified}
}

func (f *p6Files) entries() []nitrado.LogFile {
	var out []nitrado.LogFile
	for p, file := range f.files {
		name := p[strings.LastIndex(p, "/")+1:]
		out = append(out, nitrado.LogFile{Name: name, Path: p, Directory: strings.TrimSuffix(p, "/"+name), Size: int64(len(file.content)), Modified: file.modified, Type: "ADM", Source: "file_server"})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Modified.After(out[j].Modified) })
	return out
}

func (f *p6Files) ListLogs(context.Context, string) ([]nitrado.LogFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.entries(), nil
}

func (f *p6Files) ListLogsInDir(_ context.Context, _ string, dir string) ([]nitrado.LogFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []nitrado.LogFile
	for _, e := range f.entries() {
		if e.Directory == dir {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *p6Files) StatFile(_ context.Context, _ string, path string) (*nitrado.LogFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.entries() {
		if e.Path == path {
			e := e
			return &e, nil
		}
	}
	return nil, &nitrado.RequestError{Op: "stat", Kind: nitrado.KindNotFound, StatusCode: 404}
}

func (f *p6Files) ReadLog(_ context.Context, _ string, path string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	file, ok := f.files[path]
	if !ok {
		return nil, &nitrado.RequestError{Op: "read", Kind: nitrado.KindNotFound, StatusCode: 404}
	}
	return append([]byte(nil), file.content...), nil
}

// p6Bot is one bot process for one server: the production engine reading files, the production
// queue and adapter behind it, the real adm_checkpoints row.
type p6Bot struct {
	t      *testing.T
	engine *killfeed.Engine
	stop   func()
}

func (w *killWorld) bot(serverIdx int, files *p6Files, cards *cardRecorder) *p6Bot {
	w.t.Helper()
	q, stopQueue := w.queue(serverIdx, cards)
	e := killfeed.NewEngine(files, fmt.Sprintf("p6-svc-%d", w.servers[serverIdx]), killfeed.NewADMParser())
	e.SetDurableCheckpoint(&admCheckpointStoreAdapter{repo: repository.NewCheckpointRepository(w.pool)}, w.guildID, w.servers[serverIdx])
	// The server clock is known (UTC), so lines get a derived event time, as in production once
	// Live Sync has learned the offset. Ranked needs it.
	e.SetServerUTCOffset(func() (int, bool) { return 0, true })
	e.SetPersistence(q) // replaces the queue's hooks with the engine's publishers
	e.SetKillPublisher(cards)
	e.SetDeathPublisher(cards)
	return &p6Bot{t: w.t, engine: e, stop: stopQueue}
}

func (b *p6Bot) poll() {
	b.t.Helper()
	for i := 0; i < 4; i++ {
		if err := b.engine.PollOnce(context.Background()); err != nil {
			b.t.Fatalf("poll: %v", err)
		}
	}
}

// p6Await returns once cond holds. It yields between looks and never sleeps for a guessed time;
// the deadline only turns a hang into a failure.
func p6Await(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		runtime.Gosched()
	}
}
