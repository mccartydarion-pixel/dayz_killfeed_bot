//go:build integration

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/bounties"
	"github.com/yourname/dayz-killfeed/internal/discord"
	competitiveevents "github.com/yourname/dayz-killfeed/internal/events"
	"github.com/yourname/dayz-killfeed/internal/factionstats"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/routing"
	"github.com/yourname/dayz-killfeed/internal/server"
	"github.com/yourname/dayz-killfeed/internal/servers"
)

// Phase 2.1, section 5: one synthetic ADM kill followed on PostgreSQL through every hop, each
// joined to the next by the production call:
//
//	ADM bytes (fake file server) -> production engine + parser -> occurrence identity (default
//	mode, observe) -> production persistence queue + store adapter + repositories -> the real
//	rewards (ranked RP, streak, event score) -> production KillfeedPublisher -> production route
//	resolver over installation_channel_routes (the route is saved through PUT .../channel-routes)
//	-> production RotatingFeed with the real feed journal -> fake Discord -> the leaderboard
//	reads -> GET .../admin/server-status and the event-identity block of /api/runtime/status.
//
// Only the provider's file server and Discord are fakes. The fixtures are the existing ones:
// clientAdminWorld (installation, server, status route), killWorld (totals, row digest), p6Files
// and p6Clock (ADM files), p2Discord (Discord). The same file is then read again in every way
// the brief names, and nothing already stored may move: same-second identical lines, a repeated
// download, a replay by a new process, a truncated file, a rotation with an overlap, and a clock
// that goes back (the same details in the boot's next clock epoch).
//
// EVENT_OCCURRENCE_IDENTITY is left at its default. The unit and killfeed-package tests
// (occurrence_test.go, p2_occurrence_test.go, ph06_*_integration_test.go, b10_*) hold the
// identity rules themselves; this test holds the join.

const p21KillChannel = "p21-trace-kills"

// p21Trace is the fixture: one installation's server with its KILLFEED route, the rewards of
// killWorld on it, and the Discord every process of the test posts to.
type p21Trace struct {
	t       *testing.T
	w       *clientAdminWorld
	kw      *killWorld
	api     *p2Discord
	client  *discord.Client
	journal *repository.FeedCardRepository
	feedKey string
	deaths  *cardRecorder
	files   *p6Files
}

// p21Proc is one bot process for the server, wired as runServerWorker and killfeedDelivery wire it.
type p21Proc struct {
	engine *killfeed.Engine
	feed   *discord.RotatingFeed
	stop   func()
}

func newP21Trace(t *testing.T) *p21Trace {
	t.Helper()
	// The default: whatever the shell holds, the engine reads an empty switch.
	t.Setenv("EVENT_OCCURRENCE_IDENTITY", "")
	t.Setenv("EVENT_OCCURRENCE_IDENTITY_SERVER_IDS", "")

	w := newClientAdminWorld(t)
	a := w.a
	pool := a.DB.Pool
	ctx := context.Background()
	if a.State == nil {
		a.State = server.NewState()
	}
	a.PlatformOps = repository.NewPlatformOpsRepository(pool)
	a.Kills = repository.NewKillRepository(pool)
	a.saasAdminReadLimiter = nil
	a.Config.DiscordGuildID = w.f.DiscordGuildID
	a.discordReady = func() bool { return true }
	a.ChannelRoutes = routing.NewResolver(a.SaaSChannelRoutes, time.Hour)

	// The route, through the API an owner uses.
	seedGuildChannels(w.verifier, w.f.DiscordGuildID, fakeGuildChannel{ID: p21KillChannel, Name: "killfeed", Type: discordgo.ChannelTypeGuildText})
	if rr := saveChannelRoutes(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID, map[string]string{"KILLFEED": p21KillChannel}); rr.Code != http.StatusOK {
		t.Fatalf("save the KILLFEED route: %d %s", rr.Code, rr.Body.String())
	}
	if _, err := pool.Exec(ctx, `UPDATE installations SET status='READY', setup_completed_at=NOW() WHERE id=$1`, w.f.InstallationID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE discord_guild_connections SET bot_installed=TRUE WHERE id=$1`, w.f.ConnectionID); err != nil {
		t.Fatal(err)
	}
	a.WorkerManager = servers.NewWorkerManager(func(ctx context.Context, _ int64) error { <-ctx.Done(); return nil })
	t.Cleanup(a.WorkerManager.StopAll)
	a.ownerOpsReady = func() bool { return true }
	if err := a.WorkerManager.Start(ctx, w.serverID); err != nil {
		t.Fatal(err)
	}

	// The rewards of killWorld, on this installation's guild and server.
	kw := &killWorld{t: t, ctx: ctx, pool: pool, guildID: w.guildID, servers: []int64{w.serverID}, label: "p21-trace"}
	seasonStart := time.Now().UTC().Add(-48 * time.Hour)
	var seasonID int64
	if err := pool.QueryRow(ctx, `INSERT INTO ranked_seasons(scope,platform,server_id,status,rp_per_kill,thresholds,starts_at)
VALUES('SERVER','PLAYSTATION',$1,'ACTIVE',100,ARRAY[100,300,600,1000,1500,2100,2800]::bigint[],$2) RETURNING id`, w.serverID, seasonStart).Scan(&seasonID); err != nil {
		t.Fatal(err)
	}
	kw.seasons = []int64{seasonID}
	feedKey := fmt.Sprintf("KILLFEED:%d", w.serverID)
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, q := range []string{`DELETE FROM ranked_awards WHERE season_id=$1`, `DELETE FROM ranked_seasons WHERE id=$1`} {
			if _, err := pool.Exec(c, q, seasonID); err != nil {
				t.Logf("cleanup of ranked season %d: %v", seasonID, err)
			}
		}
		if _, err := pool.Exec(c, `DELETE FROM discord_feed_cards WHERE feed_key=$1`, feedKey); err != nil {
			t.Logf("cleanup of the feed journal: %v", err)
		}
	})
	events := repository.NewEventRepository(pool)
	event, err := events.CreateEvent(ctx, repository.CompetitiveEvent{GuildID: w.guildID, Type: competitiveevents.TypeMostKills, Name: "P21 trace most kills",
		Status: competitiveevents.StatusActive, StartsAt: &seasonStart, Config: []byte(`{}`)}, "p21-trace")
	if err != nil {
		t.Fatal(err)
	}
	kw.eventID = event.ID
	bountyRepo := repository.NewBountyRepository(pool)
	kw.bounty = bounties.NewService(bountyRepo, nil)
	kw.adapter = &persistenceStoreAdapter{
		players: repository.NewPlayerRepository(pool), kills: repository.NewKillRepository(pool), deaths: repository.NewDeathRepository(pool),
		seasons: repository.NewSeasonRepository(pool), ranked: repository.NewRankedRepository(pool), factions: repository.NewFactionRepository(pool),
		hubFactions: repository.NewFactionHubMembershipRepository(pool), wars: repository.NewPostgresWarRepository(pool), events: events,
		vip: repository.NewVIPRepository(pool), bounties: bountyRepo, bountySvc: kw.bounty, streaks: repository.NewStreakRepository(pool),
		anomalies: repository.NewAnomalyRepository(pool), activity: repository.NewActivityRepository(pool), servers: repository.NewServerRepository(pool),
		stats: repository.NewStatsRepository(pool), analytics: repository.NewAnalyticsRepository(pool),
		factionStats: factionstats.NewService(repository.NewHubStatsRepository(pool), factionstats.Options{}),
		lives:        repository.NewLifeRepository(pool), tournaments: (&App{Tournaments: repository.NewTournamentRepository(pool)}).newTournamentService(),
	}

	client, err := discord.New("p21-trace-token") // never connected: the feed posts through p2Discord
	if err != nil {
		t.Fatal(err)
	}
	return &p21Trace{t: t, w: w, kw: kw, api: &p2Discord{}, client: client, journal: repository.NewFeedCardRepository(pool), feedKey: feedKey,
		deaths: &cardRecorder{}, files: newP6Files()}
}

// start boots one process. The kill side is the production publisher, resolver, feed and
// journal; deaths go to a recorder (the death feed is not this trace's subject).
func (tr *p21Trace) start() *p21Proc {
	tr.t.Helper()
	a, id := tr.w.a, tr.w.serverID
	ctx, cancel := context.WithCancel(context.Background())
	scope := discord.Deliveries.Activate(id)

	e := killfeed.NewEngine(tr.files, fmt.Sprintf("p21-svc-%d", id), killfeed.NewADMParser())
	e.SetDiagnostics(killfeed.NewRuntimeDiagnostics(id))
	e.SetDurableCheckpoint(&admCheckpointStoreAdapter{repo: repository.NewCheckpointRepository(tr.kw.pool)}, tr.w.guildID, id)
	e.SetServerUTCOffset(func() (int, bool) { return 0, true })
	a.registerPresenceEngine(id, e)

	publisher := discord.NewKillfeedPublisher(tr.client, "")
	publisher.SetRouting(a.ChannelRoutes, tr.w.guildID, id)
	feed := discord.NewRotatingFeed(tr.api, nil, "", func(*discord.GuildSetup) string { return "" }, time.Hour, 50)
	feed.SetRouteChannelResolver(publisher.RouteChannelID)
	feed.SetRouteLookup(publisher.RouteLookup)
	feed.SetMode(discord.FeedModeImmediate)
	feed.SetLatencyServerID(id)
	feed.SetDeliveryScope(scope)
	feed.SetJournal(tr.journal, tr.feedKey)
	publisher.SetFeed(feed)

	q := killfeed.NewPersistenceQueueWithServerID(tr.kw.adapter, tr.w.guildID, id, fmt.Sprintf("p21-%d", id))
	q.SetKillPostProcessor(tr.kw.adapter)
	q.SetDeathPostProcessor(tr.kw.adapter)
	e.SetPersistence(q)
	e.SetKillPublisher(publisher)
	e.SetDeathPublisher(tr.deaths)
	queueDone := make(chan struct{})
	go func() { defer close(queueDone); q.Run(ctx) }()
	go feed.Run(ctx)
	a.addRotatingFeed(feed)

	p := &p21Proc{engine: e, feed: feed}
	var once sync.Once
	p.stop = func() {
		once.Do(func() {
			q.Close()
			cancel()
			<-queueDone
			feed.WaitDone()
			a.removeRotatingFeeds(feed)
			discord.Deliveries.Retire(scope)
		})
	}
	tr.t.Cleanup(p.stop)
	return p
}

func (p *p21Proc) poll(t *testing.T) {
	t.Helper()
	for i := 0; i < 4; i++ {
		if err := p.engine.PollOnce(context.Background()); err != nil {
			t.Fatalf("poll: %v", err)
		}
	}
}

// follow polls until the process reads the boot named name. The engine looks for a newer boot
// every killfeed.ADMRemoteMetadataPollInterval, so this waits for that scan and for nothing else.
func (p *p21Proc) follow(t *testing.T, name string) {
	t.Helper()
	deadline := time.Now().Add(2*killfeed.ADMRemoteMetadataPollInterval + 20*time.Second)
	for {
		p.poll(t)
		if p.engine.SelectedName() == name {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the engine still reads %q, want the boot %q", p.engine.SelectedName(), name)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func p21Name(path string) string { return path[strings.LastIndex(path, "/")+1:] }

// p21Line is the clock of a line written n seconds from now.
func p21Line(n int) string {
	return time.Now().UTC().Add(time.Duration(n) * time.Second).Format("15:04:05")
}

// p21Filler is a line that is not stored (a connect): it carries only a clock.
func p21Filler(clock, player string) string {
	return fmt.Sprintf(`%s | Player "%s" (id=id-%s) is connected`+"\n", clock, player, player)
}

// keys lists the guild's stored identities: table, row id, event_fingerprint and clock epoch, in
// id order. A key that changed, or a row stored again, shows here.
func (tr *p21Trace) keys() []string {
	tr.t.Helper()
	rows, err := tr.kw.pool.Query(tr.kw.ctx, `
SELECT 'kills', id, event_fingerprint, COALESCE(occurrence_epoch::text,'null') FROM kills WHERE guild_id=$1
UNION ALL SELECT 'deaths', id, event_fingerprint, COALESCE(occurrence_epoch::text,'null') FROM deaths WHERE guild_id=$1
ORDER BY 1, 2`, tr.w.guildID)
	if err != nil {
		tr.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var table, fp, epoch string
		var id int64
		if err := rows.Scan(&table, &id, &fp, &epoch); err != nil {
			tr.t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s#%d %s epoch=%s", table, id, fp, epoch))
	}
	return out
}

// rowVersions is the physical version of every kill, death and ranked award row of the guild,
// by table and id: an UPDATE of an old row (a rescore, a rewritten key) changes its entry.
func (tr *p21Trace) rowVersions() map[string]string {
	tr.t.Helper()
	rows, err := tr.kw.pool.Query(tr.kw.ctx, `
SELECT 'kills#'||k.id, k.xmin::text||to_jsonb(k)::text FROM kills k WHERE k.guild_id=$1
UNION ALL SELECT 'deaths#'||d.id, d.xmin::text||to_jsonb(d)::text FROM deaths d WHERE d.guild_id=$1
UNION ALL SELECT 'ranked_awards#'||a.id, a.xmin::text||to_jsonb(a)::text FROM ranked_awards a JOIN kills k ON k.id=a.kill_id WHERE k.guild_id=$1
UNION ALL SELECT 'event_kills#'||e.kill_id, e.xmin::text||to_jsonb(e)::text FROM event_kills e WHERE e.event_id=$2`, tr.w.guildID, tr.kw.eventID)
	if err != nil {
		tr.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			tr.t.Fatal(err)
		}
		out[k] = v
	}
	return out
}

// oldRowsUntouched fails when a row of before is missing from or different in the table now.
func (tr *p21Trace) oldRowsUntouched(what string, before map[string]string) {
	tr.t.Helper()
	now := tr.rowVersions()
	for k, v := range before {
		if now[k] != v {
			tr.t.Fatalf("%s: the stored row %s was rewritten or removed", what, k)
		}
	}
}

// awardsPerKill fails unless every stored kill has exactly one ranked award and one event point.
func (tr *p21Trace) awardsPerKill(what string) {
	tr.t.Helper()
	var bad int
	if err := tr.kw.pool.QueryRow(tr.kw.ctx, `SELECT COUNT(*) FROM kills k WHERE k.guild_id=$1 AND (
 (SELECT COUNT(*) FROM ranked_awards a WHERE a.kill_id=k.id) <> 1 OR (SELECT COUNT(*) FROM event_kills e WHERE e.kill_id=k.id AND e.event_id=$2) <> 1)`,
		tr.w.guildID, tr.kw.eventID).Scan(&bad); err != nil {
		tr.t.Fatal(err)
	}
	if bad != 0 {
		tr.t.Fatalf("%s: %d kill(s) without exactly one ranked award and one event point", what, bad)
	}
}

// status is GET .../admin/server-status as the installation's owner.
func (tr *p21Trace) status() (serverStatusResponse, string) {
	tr.t.Helper()
	tr.w.a.serverStatusFacts = nil // skip the 20 second cache between steps
	rr := tr.w.call(tr.w.a.handleServerStatus, http.MethodGet, tr.w.path("/server-status"), tr.w.f.OwnerDiscordID, nil, nil)
	if rr.Code != http.StatusOK {
		tr.t.Fatalf("server status: %d %s", rr.Code, rr.Body.String())
	}
	var out serverStatusResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		tr.t.Fatal(err)
	}
	return out, rr.Body.String()
}

func (tr *p21Trace) cards() int { return len(tr.api.in(p21KillChannel)) }

func (tr *p21Trace) top(read func(context.Context, int64, int) ([]repository.LeaderboardEntry, error)) map[string]string {
	tr.t.Helper()
	entries, err := read(tr.kw.ctx, tr.w.guildID, 10)
	if err != nil {
		tr.t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		out[e.DisplayName] = e.Value
	}
	return out
}

func TestP21S5TraceOneADMKillThroughEveryHopPostgres(t *testing.T) {
	tr := newP21Trace(t)
	w, kw := tr.w, tr.kw
	stats := repository.NewStatsRepository(kw.pool)

	// The switch as the engine reads it for this server: observe.
	if mode := killfeed.ParseOccurrenceMode("", "", w.serverID); mode != killfeed.OccurrenceObserve {
		t.Fatalf("the default occurrence mode is %v, want observe", mode)
	}

	// A running bot follows an earlier boot; the game server boots again and the bot reads the
	// new boot's file from its first byte (so the clock epoch of its lines is known).
	boot := newP6Clock()
	earlier := p6Clock{start: boot.start.Add(-3 * time.Hour)}
	tr.files.put(earlier.file(p6Dir), earlier.head(), earlier.start)
	proc := tr.start()
	proc.poll(t)
	path := boot.file(p6Dir)
	tr.files.put(path, boot.head(), boot.start)
	proc.follow(t, p21Name(path))

	before, _ := tr.status()
	if before.LastKillAt != nil || before.LastKillPostedAt != nil || before.Discord.Killfeed.Accepted != 0 {
		t.Fatalf("before the kill the status already shows one: lastKillAt=%v posted=%v accepted=%d", before.LastKillAt, before.LastKillPostedAt, before.Discord.Killfeed.Accepted)
	}

	// --- 1. One kill line and one death line: parse, identity, store, score, route, post. ---
	kill := p6KillLine(boot.at(60), "Target", "Hunter", 86.4)
	died := p6DeathLine(boot.at(90), "Starved")
	content := boot.head() + kill + died
	tr.files.put(path, content, boot.start.Add(31*time.Minute))
	proc.poll(t)
	if m := proc.engine.Metrics(); m.ExplicitKillsParsed != 1 || m.DeathsParsed != 1 {
		t.Fatalf("parsed %d kill line(s) and %d death line(s), want 1 and 1", m.ExplicitKillsParsed, m.DeathsParsed)
	}
	one := killTotals{Kills: 1, PvPDeaths: 1, OtherDeaths: 1, RankedAwards: 1, RankedRP: 100, StreakRows: 2, StreakSum: 1, BestStreakSum: 1,
		EventKills: 1, EventScore: 1, EventScoreKills: 1, Lives: 2}
	totals := func(what string, want killTotals) {
		t.Helper()
		got := kw.totals()
		want.AnomalyFlags, want.Lives = got.AnomalyFlags, got.Lives // the pair check and the life tracker have rules of their own
		if got != want {
			t.Fatalf("%s:\n got  %+v\n want %+v", what, got, want)
		}
		tr.awardsPerKill(what)
	}
	totals("the first processing", one)
	p2Wait(t, "the kill card in the routed channel", func() bool { return tr.cards() == 1 })
	p2Wait(t, "the journal to mark the card posted", func() bool {
		var posted int
		if err := kw.pool.QueryRow(kw.ctx, `SELECT COUNT(*) FROM discord_feed_cards WHERE feed_key=$1 AND message_id IS NOT NULL`, tr.feedKey).Scan(&posted); err != nil {
			t.Fatal(err)
		}
		return posted == 1
	})
	if post := tr.api.in(p21KillChannel)[0]; post.title == "" {
		t.Fatal("the posted card has no title")
	}
	if k, d := tr.deaths.counts(); k != 0 || d != 1 {
		t.Fatalf("the death publisher got %d kill(s) and %d death(s), want 0 and 1", k, d)
	}

	// The stored identity: the key as it has always been built, the boot's first clock epoch
	// beside it, and the reader's epoch state with the checkpoint.
	firstKeys := tr.keys()
	if len(firstKeys) != 3 {
		t.Fatalf("stored identities = %v, want one kill, its victim death and one other death", firstKeys)
	}
	for _, k := range firstKeys {
		if !strings.HasSuffix(k, "epoch=0") {
			t.Fatalf("stored identity %q: the line was followed from the boot's first byte, so its clock epoch is 0", k)
		}
		if strings.Contains(k, " "+repository.IdentityFingerprintPrefix) {
			t.Fatalf("stored identity %q carries the version-2 key; nothing collided", k)
		}
	}
	var occurrenceState *string
	if err := kw.pool.QueryRow(kw.ctx, `SELECT occurrence_state FROM adm_checkpoints WHERE guild_id=$1 AND server_id=$2`, w.guildID, w.serverID).Scan(&occurrenceState); err != nil {
		t.Fatal(err)
	}
	if occurrenceState == nil || *occurrenceState == "" {
		t.Fatal("no clock epoch state was stored with the checkpoint (observe mode stores it)")
	}
	firstRows := tr.rowVersions()
	digest, _ := kw.owedDigest(false)

	// Rankings, by the leaderboard reads.
	if got := tr.top(stats.TopByKills); got["Hunter"] != "1" || len(got) != 1 {
		t.Fatalf("top kills = %v, want Hunter with 1", got)
	}
	if got := tr.top(stats.TopByDeaths); got["Target"] != "1" || got["Starved"] != "1" {
		t.Fatalf("top deaths = %v, want Target and Starved with 1 each", got)
	}
	if cur, best := kw.streak(kw.player("id-Hunter", "Hunter")); cur != 1 || best != 1 {
		t.Fatalf("hunter streak %d (best %d), want 1 (1)", cur, best)
	}

	// The owner's server status.
	st, raw := tr.status()
	if st.ServerID == nil || *st.ServerID != w.serverID || st.LastKillAt == nil || st.LastKillPostedAt == nil {
		t.Fatalf("status after the kill: %s", raw)
	}
	if k := st.Discord.Killfeed; k.Queued != 1 || k.Journaled != 1 || k.Sent != 1 || k.Accepted != 1 || k.Failed != 0 || k.Dropped != 0 || k.Unrouted != 0 {
		t.Fatalf("status delivery block after the kill: %+v", k)
	}
	for _, private := range []string{"Hunter", "Target", "Starved"} {
		if strings.Contains(raw, private) {
			t.Fatalf("the server status names a player (%q): %s", private, raw)
		}
	}
	lastKillAt := *st.LastKillAt

	// unchanged is "nothing moved": totals, keys, every row version, cards, rankings, status.
	unchanged := func(what string) {
		t.Helper()
		totals(what, one)
		if got := tr.keys(); fmt.Sprint(got) != fmt.Sprint(firstKeys) {
			t.Fatalf("%s: stored identities changed:\n got  %v\n want %v", what, got, firstKeys)
		}
		if got, _ := kw.owedDigest(false); got != digest {
			t.Fatalf("%s: a row of the kill, its rewards or its scores was written again", what)
		}
		time.Sleep(4 * p2DiscordTime) // an unwanted card would be on its way now
		if n := tr.cards(); n != 1 {
			t.Fatalf("%s: %d kill card(s) in the channel, want 1", what, n)
		}
		if k, d := tr.deaths.counts(); k != 0 || d != 1 {
			t.Fatalf("%s: %d death card(s), want 1", what, d)
		}
		if got := tr.top(stats.TopByKills); got["Hunter"] != "1" || len(got) != 1 {
			t.Fatalf("%s: top kills = %v", what, got)
		}
		if st, raw := tr.status(); st.LastKillAt == nil || *st.LastKillAt != lastKillAt {
			t.Fatalf("%s: lastKillAt moved: %s", what, raw)
		}
	}

	// --- 2. Same-second identical events: the same two lines again at other byte offsets. ---
	content += p21Filler(boot.at(60), "Bystander") + kill + p21Filler(boot.at(90), "Bystander2") + died
	tr.files.put(path, content, boot.start.Add(32*time.Minute))
	proc.poll(t)
	if m := proc.engine.Metrics(); m.ExplicitKillsParsed != 2 {
		t.Fatalf("parsed %d kill lines, want 2 (the second record was read)", m.ExplicitKillsParsed)
	}
	unchanged("the same lines again in the same second")

	// --- 3. Repeated download: the provider serves the same bytes again, newer on the listing. ---
	tr.files.put(path, content, boot.start.Add(33*time.Minute))
	proc.poll(t)
	unchanged("the same file served again")
	if st, _ := tr.status(); st.Discord.Killfeed.Accepted != 1 || st.Discord.Killfeed.Queued != 1 {
		t.Fatalf("after the repeats the status counts %d queued and %d accepted, want 1 and 1", st.Discord.Killfeed.Queued, st.Discord.Killfeed.Accepted)
	}

	// --- 4. Replay: a new process reads the whole file again from byte zero. ---
	proc.stop()
	replays := repository.EventIdentityOutcomes()[repository.OutcomeReplay]
	if _, err := kw.pool.Exec(kw.ctx, `UPDATE adm_checkpoints SET byte_offset=0, pending_partial_line='' WHERE guild_id=$1 AND server_id=$2`, w.guildID, w.serverID); err != nil {
		t.Fatal(err)
	}
	tr.files.put(path, content, boot.start.Add(34*time.Minute))
	proc = tr.start()
	proc.poll(t)
	if m := proc.engine.Metrics(); m.ExplicitKillsParsed != 2 || m.DeathsParsed != 2 {
		t.Fatalf("the replay parsed %d kill and %d death lines, want 2 and 2", m.ExplicitKillsParsed, m.DeathsParsed)
	}
	unchanged("the file replayed by a new process")
	if got := runtimeEventIdentity().Outcomes[repository.OutcomeReplay] - replays; got < 1 {
		t.Fatalf("the runtime status counted %d replayed record(s), want at least 1", got)
	}
	if _, err := kw.adapter.ranked.ReconcileServerAwards(kw.ctx, w.serverID); err != nil {
		t.Fatal(err)
	}
	unchanged("the ranked award reconcile")

	// --- 5. Truncation: the provider replaces the file with a shorter one that holds the old
	// kill line and one new kill. The old line is the old event; the new one is stored once. ---
	short := boot.head() + kill + p6KillLine(boot.at(120), "Second", "Hunter", 40.0)
	if len(short) >= len(content) {
		t.Fatal("fixture: the replacement must be shorter")
	}
	tr.files.put(path, short, boot.start.Add(35*time.Minute))
	proc.poll(t)
	two := one
	two.Kills, two.PvPDeaths, two.RankedAwards, two.RankedRP = 2, 2, 2, 200
	two.StreakRows, two.StreakSum, two.BestStreakSum = 3, 2, 2
	two.EventKills, two.EventScore, two.EventScoreKills = 2, 2, 2
	totals("after the truncated file", two)
	tr.oldRowsUntouched("after the truncated file", firstRows)
	if got := tr.keys(); len(got) != 5 || fmt.Sprint(got[:1]) != fmt.Sprint(firstKeys[:1]) {
		t.Fatalf("after the truncated file the stored identities are %v", got)
	}
	p2Wait(t, "the second kill's card", func() bool { return tr.cards() == 2 })

	// --- 6. Rotation with an overlap: the game server restarts. Its last kill in the old boot
	// was written after the bot's last read, and the new boot already holds a kill. ---
	next := p6Clock{start: time.Now().UTC().Truncate(time.Second)}
	if !next.start.After(boot.start) {
		t.Fatal("fixture: the next boot must be newer")
	}
	nextPath := next.file(p6Dir)
	tr.files.put(path, short+p6KillLine(p21Line(-2), "Tail", "Hunter", 12.5), next.start.Add(-time.Second))
	nextKill := p6KillLine(p21Line(5), "Third", "Hunter", 55.5)
	nextContent := next.head() + nextKill
	tr.files.put(nextPath, nextContent, next.start.Add(10*time.Second))
	proc.follow(t, p21Name(nextPath))
	four := two
	four.Kills, four.PvPDeaths, four.RankedAwards, four.RankedRP = 4, 4, 4, 400
	four.StreakRows, four.StreakSum, four.BestStreakSum = 5, 4, 4
	four.EventKills, four.EventScore, four.EventScoreKills = 4, 4, 4
	totals("after the rotation: the old boot's tail and the new boot's first kill", four)
	tr.oldRowsUntouched("after the rotation", firstRows)
	p2Wait(t, "the two cards of the rotation", func() bool { return tr.cards() == 4 })

	// Both files are still listed and served again: nothing is added.
	tr.files.put(path, short+p6KillLine(p21Line(-2), "Tail", "Hunter", 12.5), next.start.Add(-time.Second))
	tr.files.put(nextPath, nextContent, next.start.Add(20*time.Second))
	proc.poll(t)
	totals("both boots served again", four)

	// --- 7. Clock change: the new boot's clock goes back past midnight and the same details come
	// round at the same clock second. In the default mode that is counted and not stored. ---
	keysBeforeClock, rowsBeforeClock := tr.keys(), tr.rowVersions()
	observed := repository.EventIdentityOutcomes()[repository.OutcomeOccurrenceObserved]
	nextContent += p21Filler("23:59:58", "Late") + p21Filler("00:00:02", "Early") + nextKill
	tr.files.put(nextPath, nextContent, next.start.Add(30*time.Second))
	proc.poll(t)
	if m := proc.engine.Metrics(); m.ExplicitKillsParsed < 5 {
		t.Fatalf("parsed %d kill lines in this process, want the line after the clock change read too", m.ExplicitKillsParsed)
	}
	totals("after the clock went back (default mode: observed, not stored)", four)
	if got := tr.keys(); fmt.Sprint(got) != fmt.Sprint(keysBeforeClock) {
		t.Fatalf("after the clock change the stored identities changed:\n got  %v\n want %v", got, keysBeforeClock)
	}
	tr.oldRowsUntouched("after the clock change", rowsBeforeClock)
	delta := runtimeEventIdentity().Outcomes[repository.OutcomeOccurrenceObserved] - observed
	t.Logf("P21|S5 trace: occurrences observed and not enforced after the clock change = %d", delta)
	if delta < 1 {
		t.Fatalf("the runtime status counted %d observed occurrence(s) after the clock change, want at least 1", delta)
	}
	time.Sleep(4 * p2DiscordTime)
	if n := tr.cards(); n != 4 {
		t.Fatalf("%d kill cards after the clock change, want 4", n)
	}

	// --- The end state, hop by hop. ---
	if got := tr.top(stats.TopByKills); got["Hunter"] != "4" || len(got) != 1 {
		t.Fatalf("top kills at the end = %v, want Hunter with 4", got)
	}
	tr.api.mu.Lock()
	sends, elsewhere := tr.api.sends, 0
	for _, p := range tr.api.posts {
		if p.channel != p21KillChannel {
			elsewhere++
		}
	}
	tr.api.mu.Unlock()
	if sends != 4 || elsewhere != 0 {
		t.Fatalf("%d Discord request(s), %d outside the routed channel; want 4 and 0", sends, elsewhere)
	}
	var journaled, posted int
	if err := kw.pool.QueryRow(kw.ctx, `SELECT COUNT(*), COUNT(message_id) FROM discord_feed_cards WHERE feed_key=$1`, tr.feedKey).Scan(&journaled, &posted); err != nil {
		t.Fatal(err)
	}
	if journaled != 4 || posted != 4 {
		t.Fatalf("the feed journal holds %d card(s), %d posted; want 4 and 4", journaled, posted)
	}
	final, raw := tr.status()
	if final.LastKillAt == nil || final.LastKillPostedAt == nil || *final.LastKillAt == lastKillAt {
		t.Fatalf("status at the end: %s", raw)
	}
	t.Logf("P21|S5 trace: 4 kills stored, 4 cards in the routed channel, 4 ranked awards (400 RP); feed state %s (%s), killfeed accepted (this process) %d",
		final.Feed.State, final.Feed.Reason, final.Discord.Killfeed.Accepted)
}
