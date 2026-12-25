//go:build integration

package killfeed

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/database"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// B10 characterization (core optimization, phase 6). These tests change nothing: they pin what
// the stored identity of an event and the replay protection do today, on PostgreSQL, with the
// production engine, parser, persistence queue and repositories. Only the Nitrado file server is
// a fake (bootFake, boot_authority_test.go).
//
// Each case counts, for one fresh guild:
//   - kills rows, PvP victim death rows (deaths.death_type = 'PVP'), other death rows;
//   - kill cards and death cards handed to the publishers (the "public" side);
//   - how often the post-kill reward step ran, per kill id (b10Rewards).
// The real reward writes (ranked, streak, bounty, event points) are proven in
// internal/app/b10_awards_integration_test.go with the production store adapter.

const (
	b10Noftp = "/games/b10/noftp/dayzps/config"
	b10Ftp   = "/games/b10/ftproot/dayzps/config"
	b10Plain = "DayZServer_PS4_x64.ADM" // no boot stamp in the name: boot authority stays out of the way
)

func b10Kill(clock, victim, killer string) string {
	return fmt.Sprintf(`%s | Player "%s" (DEAD) (id=%s pos=<4500.0, 9800.0, 12.0>) killed by Player "%s" (id=%s pos=<4520.0, 9810.0, 12.0>) with M4-A1 from 62.1978 meters`+"\n",
		clock, victim, "id-"+victim, killer, "id-"+killer)
}

func b10Death(clock, player string) string {
	return fmt.Sprintf(`%s | Player "%s" (DEAD) (id=%s pos=<7000.0, 1200.0, 8.0>) died. Stats> Water: 0 Energy: 0 Bleed sources: 0`+"\n",
		clock, player, "id-"+player)
}

// b10Rewards stands where the production post-kill processor stands: it runs once for every kill
// the queue accepted as new, and never for a duplicate.
type b10Rewards struct {
	mu    sync.Mutex
	calls map[int64]int
}

func (r *b10Rewards) ProcessPersistedKill(_ context.Context, killID int64, _ repository.KillRecord, _ *Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.calls == nil {
		r.calls = map[int64]int{}
	}
	r.calls[killID]++
}

func (r *b10Rewards) totals() (kills, calls int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, n := range r.calls {
		calls += n
	}
	return len(r.calls), calls
}

// b10Checkpoints is the real adm_checkpoints row with a switch that makes the read fail.
type b10Checkpoints struct {
	pgCheckpoints
	failLoad *atomic.Bool
	loads    *atomic.Int64
}

var errB10CheckpointRead = errors.New("checkpoint read failed (injected)")

func (c b10Checkpoints) LoadADMCheckpoint(ctx context.Context, guildID, serverID int64) (*DurableCheckpoint, error) {
	c.loads.Add(1)
	if c.failLoad.Load() {
		return nil, errB10CheckpointRead
	}
	return c.pgCheckpoints.LoadADMCheckpoint(ctx, guildID, serverID)
}

type b10World struct {
	t       *testing.T
	ctx     context.Context
	pool    *pgxpool.Pool
	guildID int64
	servers []int64
	rewards *b10Rewards
	// One counter for every process of the scenario, like one Discord channel.
	pub      *fixturePublisher
	failLoad *atomic.Bool
	loads    *atomic.Int64
}

func b10Pool(t *testing.T) *pgxpool.Pool {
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
	db, err := database.Connect(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return db.Pool
}

// newB10Guild adds a fresh guild with n servers to pool and removes it again when the test ends.
func newB10Guild(t *testing.T, pool *pgxpool.Pool, label string, n int) *b10World {
	t.Helper()
	ctx := context.Background()
	suffix := time.Now().UnixNano()
	guildID, err := repository.NewGuildRepository(pool).UpsertGuild(ctx,
		repository.GuildRecord{DiscordGuildID: fmt.Sprintf("b10-%s-%d", label, suffix)})
	if err != nil {
		t.Fatal(err)
	}
	w := &b10World{t: t, ctx: ctx, pool: pool, guildID: guildID, rewards: &b10Rewards{}, pub: &fixturePublisher{},
		failLoad: &atomic.Bool{}, loads: &atomic.Int64{}}
	for i := 0; i < n; i++ {
		server, err := repository.NewServerRepository(pool).UpsertGameServer(ctx,
			repository.GameServer{GuildID: guildID, Provider: "fixture", ProviderServiceID: fmt.Sprintf("b10-%s-%d-%d", label, suffix, i),
				Game: "dayz", Platform: "PLAYSTATION", Status: "CONNECTED", Active: true})
		if err != nil {
			t.Fatal(err)
		}
		w.servers = append(w.servers, server.ID)
	}
	t.Cleanup(func() {
		// Only this test's guild; every table used here hangs off it.
		if _, err := pool.Exec(context.Background(), `DELETE FROM guilds WHERE id=$1`, guildID); err != nil {
			t.Logf("cleanup of guild %d: %v", guildID, err)
		}
	})
	return w
}

func newB10World(t *testing.T, label string, n int) *b10World {
	t.Helper()
	return newB10Guild(t, b10Pool(t), label, n)
}

// b10Proc is one bot process for one server: engine, in-memory dedupe and persistence queue.
type b10Proc struct {
	t      *testing.T
	engine *Engine
	queue  *PersistenceQueue
	stop   func()
}

type b10Opt func(*Engine)

// start boots a process for server idx reading src. A process started with firstConnect behaves
// like the worker started by "connect this server" (Engine.StartAtLogTail).
func (w *b10World) start(src LogSource, idx int, opts ...b10Opt) *b10Proc {
	w.t.Helper()
	store := rankedADMStore{repository.NewPlayerRepository(w.pool), repository.NewKillRepository(w.pool), repository.NewDeathRepository(w.pool)}
	return w.startWith(store, src, idx, opts...)
}

// startWith is start with the persistence store given (F9: the store of the previous binary).
func (w *b10World) startWith(store PersistenceStore, src LogSource, idx int, opts ...b10Opt) *b10Proc {
	w.t.Helper()
	serverID := w.servers[idx]
	service := fmt.Sprintf("b10-svc-%d", serverID)
	e := NewEngine(src, service, NewADMParser())
	e.SetDurableCheckpoint(b10Checkpoints{pgCheckpoints{repository.NewCheckpointRepository(w.pool)}, w.failLoad, w.loads}, w.guildID, serverID)
	e.SetKillPublisher(w.pub)
	e.SetDeathPublisher(w.pub)
	for _, opt := range opts {
		opt(e)
	}
	q := NewPersistenceQueueWithServerID(store, w.guildID, serverID, service)
	q.SetKillPostProcessor(w.rewards)
	ctx, cancel := context.WithCancel(context.Background())
	go q.Run(ctx)
	e.SetPersistence(q)
	p := &b10Proc{t: w.t, engine: e, queue: q}
	var once sync.Once
	p.stop = func() { once.Do(func() { cancel(); q.Close() }) }
	w.t.Cleanup(p.stop)
	return p
}

// poll runs enough cycles for discovery, selection and one read of everything listed. Each cycle
// is synchronous (the engine waits for the persistence queue), so nothing is left in flight.
func (p *b10Proc) poll() {
	p.t.Helper()
	for i := 0; i < 5; i++ {
		p.engine.lastBootScan = time.Time{} // look for a newer boot on every cycle, not every 10 s
		if err := p.engine.PollOnce(context.Background()); err != nil {
			p.t.Fatalf("poll: %v", err)
		}
	}
}

type b10Counts struct {
	Kills, PvPDeaths, OtherDeaths int
	// KillsWithoutVictimDeath counts kills rows with no deaths row "pvp:"+fingerprint for the victim.
	KillsWithoutVictimDeath int
	KillCards, DeathCards   int
	RewardedKills           int
	RewardCalls             int
}

func (w *b10World) counts() b10Counts {
	w.t.Helper()
	var c b10Counts
	err := w.pool.QueryRow(w.ctx, `SELECT
 (SELECT COUNT(*) FROM kills WHERE guild_id=$1),
 (SELECT COUNT(*) FROM deaths WHERE guild_id=$1 AND death_type='PVP'),
 (SELECT COUNT(*) FROM deaths WHERE guild_id=$1 AND death_type<>'PVP'),
 (SELECT COUNT(*) FROM kills k WHERE k.guild_id=$1 AND NOT EXISTS (
    SELECT 1 FROM deaths d WHERE d.guild_id=k.guild_id AND d.player_id=k.victim_player_id
      AND d.event_fingerprint='pvp:'||k.event_fingerprint AND d.death_type='PVP'))`, w.guildID).
		Scan(&c.Kills, &c.PvPDeaths, &c.OtherDeaths, &c.KillsWithoutVictimDeath)
	if err != nil {
		w.t.Fatal(err)
	}
	c.KillCards, c.DeathCards = w.pub.counts()
	c.RewardedKills, c.RewardCalls = w.rewards.totals()
	return c
}

// want checks the whole picture at once: every stored kill has exactly one victim death, one card
// and one reward step, and nothing else was stored or shown.
func (w *b10World) want(what string, kills, otherDeaths int) {
	w.t.Helper()
	got := w.counts()
	wanted := b10Counts{Kills: kills, PvPDeaths: kills, OtherDeaths: otherDeaths, KillCards: kills, DeathCards: otherDeaths,
		RewardedKills: kills, RewardCalls: kills}
	if got != wanted {
		w.t.Fatalf("%s:\n got  %+v\n want %+v", what, got, wanted)
	}
}

func (w *b10World) checkpoint(idx int) *DurableCheckpoint {
	w.t.Helper()
	cp, err := pgCheckpoints{repository.NewCheckpointRepository(w.pool)}.LoadADMCheckpoint(w.ctx, w.guildID, w.servers[idx])
	if err != nil {
		w.t.Fatal(err)
	}
	return cp
}

var b10T0 = time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

// b10WantCheckpointReadFailing checks what an operator sees: how many checkpoint reads in a row
// have failed (0 = the read works).
func b10WantCheckpointReadFailing(t *testing.T, e *Engine, failures int) {
	t.Helper()
	snap := e.diagnostics.Snapshot()
	if snap.CheckpointReadFailures != failures || snap.CheckpointReadFailingSince.IsZero() != (failures == 0) {
		t.Fatalf("checkpoint read failures = %d since %v, want %d", snap.CheckpointReadFailures, snap.CheckpointReadFailingSince, failures)
	}
	if got := snap.Classification() == CheckpointReadFailure; got != (failures > 0) {
		t.Fatalf("classification = %s with %d failed checkpoint reads", snap.Classification(), failures)
	}
}

// A true first install: no checkpoint row, an ADM that already holds history. Today's policy is
// "start at the end": the history is neither stored nor posted nor rewarded, and the first line
// written afterwards is.
func TestB10FirstInstallSkipsHistoryPostgres(t *testing.T) {
	w := newB10World(t, "first", 1)
	f := newBootFake()
	p := b10Noftp + "/" + b10Plain
	history := b10Kill("09:00:01", "OldVictim1", "OldKiller") + b10Kill("09:00:02", "OldVictim2", "OldKiller") + b10Death("09:00:03", "OldStarved")
	f.put(p, history, b10T0)

	for name, opts := range map[string][]b10Opt{
		"no checkpoint row":             nil,
		"connect flow (StartAtLogTail)": {func(e *Engine) { e.StartAtLogTail() }},
	} {
		if cp := w.checkpoint(0); name == "no checkpoint row" && cp != nil {
			t.Fatalf("a fresh server already has a checkpoint: %+v", cp)
		}
		proc := w.start(f, 0, opts...)
		proc.poll()
		w.want(name+": history", 0, 0)
		cp := w.checkpoint(0)
		if cp == nil || cp.Filename != p || cp.ProcessedOffset != int64(len(history)) {
			t.Fatalf("%s: baseline checkpoint = %+v, want %s at %d", name, cp, p, len(history))
		}
		if !proc.engine.diagnostics.Snapshot().ColdStartBaseline {
			t.Fatalf("%s: the cold-start baseline was not reported", name)
		}
		proc.stop()
		if _, err := w.pool.Exec(w.ctx, `DELETE FROM adm_checkpoints WHERE guild_id=$1`, w.guildID); err != nil {
			t.Fatal(err)
		}
	}

	proc := w.start(f, 0)
	proc.poll()
	f.put(p, history+b10Kill("09:05:00", "NewVictim", "OldKiller"), b10T0.Add(5*time.Minute))
	proc.poll()
	w.want("the first kill after the install", 1, 0)
}

// The cold checkpoint lookup recognises the stored checkpoint under either mount of the same
// server root (F3). Restarting onto the same path resumes; restarting onto the other mount's copy
// of the same file resumes from the stored position too, so what was written while the bot was
// down is stored, posted and rewarded once. A file whose sameness cannot be established (another
// name, or the same name under another server root) is still a new file: first-install policy.
func TestB10ColdRestartOnAlternateMountPostgres(t *testing.T) {
	type outcome struct {
		kills           int
		resumed, coldBL bool
	}
	const b10OtherRoot = "/games/b10-other/ftproot/dayzps/config"
	run := func(t *testing.T, listAfterRestart string) outcome {
		w := newB10World(t, "mount", 1)
		f := newBootFake()
		noftp, ftp := b10Noftp+"/"+b10Plain, b10Ftp+"/"+b10Plain
		before := b10Kill("10:00:01", "V1", "K") + b10Kill("10:00:02", "V2", "K")
		f.put(noftp, "", b10T0)
		first := w.start(f, 0)
		first.poll() // first install: baseline on the empty file
		f.put(noftp, before, b10T0.Add(time.Minute))
		first.poll()
		w.want("before the restart", 2, 0)
		if cp := w.checkpoint(0); cp == nil || cp.Filename != noftp || cp.ProcessedOffset != int64(len(before)) {
			t.Fatalf("checkpoint before the restart = %+v", cp)
		}
		first.stop()

		// Two kills are written while no process is running.
		whileDown := before + b10Kill("10:05:01", "V3", "K") + b10Kill("10:05:02", "V4", "K")
		f.mu.Lock()
		delete(f.files, noftp)
		f.mu.Unlock()
		switch listAfterRestart {
		case "same":
			f.put(noftp, whileDown, b10T0.Add(6*time.Minute))
		case "alias":
			f.put(ftp, whileDown, b10T0.Add(6*time.Minute))
		case "other file":
			f.put(b10Ftp+"/DayZServer_PS4_x64_other.ADM", whileDown, b10T0.Add(6*time.Minute))
		case "other root":
			f.put(b10OtherRoot+"/"+b10Plain, whileDown, b10T0.Add(6*time.Minute))
		case "both":
			f.put(noftp, whileDown, b10T0.Add(6*time.Minute))
			f.put(ftp, whileDown, b10T0.Add(6*time.Minute))
		}
		second := w.start(f, 0)
		second.poll()
		snap := second.engine.diagnostics.Snapshot()
		got := w.counts()
		if listAfterRestart == "alias" {
			// The position is now saved under the path that is read, at the end of what was processed.
			if cp := w.checkpoint(0); cp == nil || cp.Filename != ftp || cp.ProcessedOffset != int64(len(whileDown)) {
				t.Fatalf("checkpoint after the restart on the alias = %+v, want %s at %d", cp, ftp, len(whileDown))
			}
			if snap.CheckpointResumedOffset != int64(len(before)) {
				t.Fatalf("resumed at %d, want the stored position %d", snap.CheckpointResumedOffset, len(before))
			}
			if n := second.engine.metrics.ExplicitKillsParsed; n != 2 {
				t.Fatalf("%d kill lines parsed after the restart, want only the 2 written while down", n)
			}
		}
		if got.Kills != got.PvPDeaths || got.Kills != got.KillCards || got.Kills != got.RewardCalls || got.KillsWithoutVictimDeath != 0 {
			t.Fatalf("stored, posted and rewarded disagree: %+v", got)
		}
		// Whatever happened at the restart, the next line is processed normally and once.
		sel := second.engine.selected.Path
		f.put(sel, whileDown+b10Kill("10:10:00", "V5", "K"), b10T0.Add(10*time.Minute))
		if listAfterRestart == "both" {
			f.put(ftp, whileDown+b10Kill("10:10:00", "V5", "K"), b10T0.Add(10*time.Minute))
			f.put(noftp, whileDown+b10Kill("10:10:00", "V5", "K"), b10T0.Add(10*time.Minute))
		}
		second.poll()
		after := w.counts()
		if after.Kills != got.Kills+1 || after.KillCards != got.KillCards+1 || after.RewardCalls != got.RewardCalls+1 {
			t.Fatalf("the kill after the restart: before %+v after %+v", got, after)
		}
		return outcome{kills: got.Kills, resumed: snap.CheckpointResumed, coldBL: snap.ColdStartBaseline}
	}

	t.Run("same path resumes", func(t *testing.T) {
		if got := run(t, "same"); got != (outcome{kills: 4, resumed: true}) {
			t.Fatalf("got %+v, want the 2 kills written while down posted (4 in all) from the stored offset", got)
		}
	})
	t.Run("both mounts listed keeps the stored one", func(t *testing.T) {
		if got := run(t, "both"); got != (outcome{kills: 4, resumed: true}) {
			t.Fatalf("got %+v, want the stored noftp path preferred and resumed", got)
		}
	})
	t.Run("only the other mount listed resumes from the stored position", func(t *testing.T) {
		// F3: was pinned as a cold-start baseline that skipped the 2 kills written while down.
		if got := run(t, "alias"); got != (outcome{kills: 4, resumed: true}) {
			t.Fatalf("got %+v, want the 2 kills written while down posted (4 in all) from the stored offset", got)
		}
	})
	t.Run("a different file on the other mount is a new file", func(t *testing.T) {
		if got := run(t, "other file"); got != (outcome{kills: 2, coldBL: true}) {
			t.Fatalf("got %+v, want the first-install policy: baseline at the end, nothing from the file", got)
		}
	})
	t.Run("the same name under another server root is a new file", func(t *testing.T) {
		if got := run(t, "other root"); got != (outcome{kills: 2, coldBL: true}) {
			t.Fatalf("got %+v, want the first-install policy: baseline at the end, nothing from the file", got)
		}
	})
}

// A failed checkpoint read is neither "no checkpoint" nor "start over" (F4). While the read fails
// the process handles nothing from the log: no selection, no line parsed, no row, card or reward,
// and the stored checkpoint is left as it is. Every cycle tries the read again. Once it succeeds
// the process resumes from the stored position: only what was written since is processed, once.
func TestB10FailedCheckpointReadWaitsThenResumesPostgres(t *testing.T) {
	w := newB10World(t, "cpfail", 1)
	f := newBootFake()
	p := b10Noftp + "/" + b10Plain
	f.put(p, "", b10T0)
	first := w.start(f, 0)
	first.poll()
	stored := b10Kill("10:00:01", "V1", "K") + b10Death("10:00:02", "Starved1") + b10Kill("10:00:03", "V2", "K")
	f.put(p, stored, b10T0.Add(time.Minute))
	first.poll()
	w.want("before the restart", 2, 1)
	first.stop()

	grown := stored + b10Kill("10:05:00", "V3", "K")
	f.put(p, grown, b10T0.Add(5*time.Minute))
	w.failLoad.Store(true)
	loadsBefore := w.loads.Load()
	second := w.start(f, 0)
	second.poll() // 5 cycles
	if got := w.loads.Load() - loadsBefore; got != 5 {
		t.Fatalf("%d checkpoint reads in 5 cycles, want one retry per cycle", got)
	}
	snap := second.engine.diagnostics.Snapshot()
	if snap.CheckpointResumed || snap.ColdStartBaseline {
		t.Fatalf("a failed read is neither a resume nor a baseline: %+v", snap)
	}
	if second.engine.selected != nil || second.engine.metrics.ADMLinesProcessed != 0 ||
		second.engine.metrics.ExplicitKillsParsed != 0 || second.engine.metrics.DeathsParsed != 0 {
		t.Fatalf("the log was handled while the checkpoint read failed: selected %v, lines %d, kills parsed %d, deaths parsed %d",
			second.engine.selected, second.engine.metrics.ADMLinesProcessed, second.engine.metrics.ExplicitKillsParsed, second.engine.metrics.DeathsParsed)
	}
	w.want("while the checkpoint read fails", 2, 1)
	if cp := w.checkpoint(0); cp == nil || cp.Filename != p || cp.ProcessedOffset != int64(len(stored)) {
		t.Fatalf("the stored checkpoint changed while its read failed: %+v, want %s at %d", cp, p, len(stored))
	}
	b10WantCheckpointReadFailing(t, second.engine, 5)

	// The read works again: resume from the stored position, never from the top.
	w.failLoad.Store(false)
	second.poll()
	snap = second.engine.diagnostics.Snapshot()
	if !snap.CheckpointResumed || snap.CheckpointResumedOffset != int64(len(stored)) || snap.ColdStartBaseline {
		t.Fatalf("after the read recovered: resumed %v at %d, baseline %v; want a resume at %d",
			snap.CheckpointResumed, snap.CheckpointResumedOffset, snap.ColdStartBaseline, len(stored))
	}
	if second.engine.metrics.ExplicitKillsParsed != 1 || second.engine.metrics.DeathsParsed != 0 {
		t.Fatalf("only the kill written while down was meant to be read: kills parsed %d, deaths parsed %d",
			second.engine.metrics.ExplicitKillsParsed, second.engine.metrics.DeathsParsed)
	}
	w.want("after the checkpoint read recovered", 3, 1)
	if cp := w.checkpoint(0); cp == nil || cp.ProcessedOffset != int64(len(grown)) {
		t.Fatalf("checkpoint after the resume = %+v, want offset %d", cp, len(grown))
	}
	b10WantCheckpointReadFailing(t, second.engine, 0)
}

// The same failure on a server that has never stored anything (a first install whose checkpoint
// read fails): the history in the file is not stored, posted or rewarded, and no baseline is
// written on a guess. Only a read that succeeds and finds no checkpoint applies the first-install
// policy (F4).
func TestB10FailedCheckpointReadOnFirstInstallWaitsThenBaselinesPostgres(t *testing.T) {
	w := newB10World(t, "cpfail-first", 1)
	f := newBootFake()
	p := b10Noftp + "/" + b10Plain
	history := b10Kill("09:00:01", "OldVictim1", "OldKiller") + b10Kill("09:00:02", "OldVictim2", "OldKiller")
	f.put(p, history, b10T0)
	w.failLoad.Store(true)
	proc := w.start(f, 0)
	proc.poll()
	w.want("first install while the checkpoint read fails", 0, 0)
	if proc.engine.diagnostics.Snapshot().ColdStartBaseline {
		t.Fatal("no baseline may be taken while the read fails")
	}
	if cp := w.checkpoint(0); cp != nil {
		t.Fatalf("a checkpoint was written while the read failed: %+v", cp)
	}
	if proc.engine.selected != nil || proc.engine.metrics.ExplicitKillsParsed != 0 {
		t.Fatalf("the log was handled while the checkpoint read failed: selected %v, kills parsed %d",
			proc.engine.selected, proc.engine.metrics.ExplicitKillsParsed)
	}
	b10WantCheckpointReadFailing(t, proc.engine, 5)

	// The read succeeds and finds nothing: a real first install, history skipped.
	w.failLoad.Store(false)
	proc.poll()
	w.want("first install after the read recovered", 0, 0)
	if !proc.engine.diagnostics.Snapshot().ColdStartBaseline {
		t.Fatal("the cold-start baseline was not reported")
	}
	if cp := w.checkpoint(0); cp == nil || cp.Filename != p || cp.ProcessedOffset != int64(len(history)) {
		t.Fatalf("baseline checkpoint = %+v, want %s at %d", cp, p, len(history))
	}
	b10WantCheckpointReadFailing(t, proc.engine, 0)
	f.put(p, history+b10Kill("09:05:00", "NewVictim", "OldKiller"), b10T0.Add(5*time.Minute))
	proc.poll()
	w.want("the first kill after the install", 1, 0)
}

// A file that becomes shorter than the stored offset is read again from byte zero, in the running
// process and after a restart. Lines already stored are stopped by the durable key.
func TestB10TruncationPostgres(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			w := newB10World(t, "trunc", 1)
			f := newBootFake()
			p := b10Noftp + "/" + b10Plain
			f.put(p, "", b10T0)
			proc := w.start(f, 0)
			proc.poll()
			long := b10Kill("10:00:01", "V1", "K") + b10Kill("10:00:02", "V2", "K") + b10Kill("10:00:03", "V3", "K")
			f.put(p, long, b10T0.Add(time.Minute))
			proc.poll()
			w.want("before the truncation", 3, 0)

			// The provider replaces the file with a shorter one: one line it had before, one new.
			short := b10Kill("10:00:01", "V1", "K") + b10Kill("10:07:00", "V4", "K")
			if len(short) >= len(long) {
				t.Fatal("fixture: the replacement must be shorter")
			}
			if restart {
				proc.stop()
				proc = w.start(f, 0)
			}
			f.put(p, short, b10T0.Add(7*time.Minute))
			proc.poll()
			w.want("after the truncation", 4, 0)
			if cp := w.checkpoint(0); cp == nil || cp.ProcessedOffset != int64(len(short)) {
				t.Fatalf("checkpoint = %+v, want offset %d", cp, len(short))
			}
		})
	}
}

// A line that arrives in two reads is one event, also when a restart falls between the halves
// (the unfinished half is not an event; the whole line is read again from the stored offset).
func TestB10PartialLinePostgres(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			w := newB10World(t, "partial", 1)
			f := newBootFake()
			p := b10Noftp + "/" + b10Plain
			f.put(p, "", b10T0)
			proc := w.start(f, 0)
			proc.poll()
			whole := b10Kill("10:00:01", "V1", "K")
			line := b10Kill("10:00:02", "V2", "K")
			half := len(line) / 2
			f.put(p, whole+line[:half], b10T0.Add(time.Minute))
			proc.poll()
			w.want("with half a line", 1, 0)
			cp := w.checkpoint(0)
			if cp == nil || cp.ProcessedOffset != int64(len(whole)) {
				t.Fatalf("the checkpoint must stay before the unfinished line: %+v, want offset %d", cp, len(whole))
			}
			if restart {
				proc.stop()
				proc = w.start(f, 0)
				proc.poll()
				w.want("after the restart, still half a line", 1, 0)
			}
			f.put(p, whole+line, b10T0.Add(2*time.Minute))
			proc.poll()
			w.want("with the whole line", 2, 0)
			proc.poll()
			w.want("nothing twice", 2, 0)
		})
	}
}

// Two processes of one deploy read the same file. Whoever stores a kill first posts and rewards
// it; the other gets a duplicate and does nothing.
func TestB10OverlapPostgres(t *testing.T) {
	w := newB10World(t, "overlap", 1)
	f := newBootFake()
	p := b10Noftp + "/" + b10Plain
	f.put(p, "", b10T0)
	old := w.start(f, 0)
	old.poll()
	content := b10Kill("10:00:01", "V01", "K")
	f.put(p, content, b10T0.Add(time.Minute))
	old.poll()
	fresh := w.start(f, 0) // the new process finds the old one's checkpoint and resumes there
	fresh.poll()
	w.want("after the new process joined", 1, 0)

	for i := 2; i <= 9; i++ {
		content += b10Kill(fmt.Sprintf("10:01:%02d", i), fmt.Sprintf("V%02d", i), "K") + b10Death(fmt.Sprintf("10:01:%02d", i), fmt.Sprintf("S%02d", i))
		f.put(p, content, b10T0.Add(time.Duration(i)*time.Minute))
		var wg sync.WaitGroup
		for _, proc := range []*b10Proc{old, fresh} {
			wg.Add(1)
			go func(proc *b10Proc) {
				defer wg.Done()
				for j := 0; j < 3; j++ {
					if err := proc.engine.PollOnce(context.Background()); err != nil {
						t.Error(err)
					}
				}
			}(proc)
		}
		wg.Wait()
	}
	w.want("after 8 rounds read by both processes at once", 9, 8)
	old.stop()
	content += b10Kill("10:20:00", "V10", "K")
	f.put(p, content, b10T0.Add(20*time.Minute))
	fresh.poll()
	w.want("the new process alone", 10, 8)
}

// Two game-server boots: the newer ADM is followed, its lines are processed once, and a bot
// restart with both files listed resumes on the newer one. What the old boot wrote after the
// bot's last read of it is read before the switch.
func TestB10TwoBootsPostgres(t *testing.T) {
	w := newB10World(t, "boots", 1)
	f := newBootFake()
	bootA := b10Noftp + "/DayZServer_PS4_x64_2026-12-20_10-00-00.ADM"
	bootB := b10Noftp + "/DayZServer_PS4_x64_2026-12-20_14-00-00.ADM"
	headA, headB := quietADM("2026-12-20", "10:00:00"), quietADM("2026-12-20", "14:00:00")
	f.put(bootA, headA, b10T0)
	proc := w.start(f, 0)
	proc.poll()
	a := headA + b10Kill("10:30:00", "V1", "K") + b10Kill("10:30:01", "V2", "K")
	f.put(bootA, a, b10T0.Add(30*time.Minute))
	proc.poll()
	w.want("boot A", 2, 0)

	// The game server restarts. Its last line in boot A was written after the bot's last read.
	f.put(bootA, a+b10Kill("13:59:58", "VLast", "K"), b10T0.Add(239*time.Minute))
	f.put(bootB, headB+b10Kill("14:01:00", "V3", "K"), b10T0.Add(241*time.Minute))
	proc.poll()
	if got := proc.engine.selected.Path; got != bootB {
		t.Fatalf("selected %s, want the newer boot", got)
	}
	// The old boot's unread tail is drained before the switch (drainRotationTail), so its last
	// kill is not skipped: 2 + 1 from boot A, 1 from boot B.
	w.want("boot B followed, boot A's tail drained first", 4, 0)

	// A bot restart with both files still listed resumes boot B from its checkpoint.
	proc.stop()
	b := headB + b10Kill("14:01:00", "V3", "K") + b10Kill("14:05:00", "V4", "K")
	f.put(bootB, b, b10T0.Add(245*time.Minute))
	second := w.start(f, 0)
	second.poll()
	if got := second.engine.selected.Path; got != bootB {
		t.Fatalf("after the bot restart selected %s, want the newer boot", got)
	}
	if !second.engine.diagnostics.Snapshot().CheckpointResumed {
		t.Fatal("the restart on boot B was meant to resume from the checkpoint")
	}
	w.want("after the bot restart", 5, 0)
}

// The same line twice in a row is one event: inside one read (in-memory key), and again after a
// restart that re-reads both (durable key).
func TestB10ConsecutiveIdenticalLinesPostgres(t *testing.T) {
	w := newB10World(t, "twice", 1)
	f := newBootFake()
	p := b10Noftp + "/" + b10Plain
	f.put(p, "", b10T0)
	proc := w.start(f, 0)
	proc.poll()
	kill, death := b10Kill("10:00:01", "V1", "K"), b10Death("10:00:05", "Starved1")
	content := kill + kill + death + death
	f.put(p, content, b10T0.Add(time.Minute))
	proc.poll()
	w.want("two identical kill lines and two identical death lines", 1, 1)
	if got := proc.engine.metrics.DuplicateEventsDropped; got != 2 {
		t.Fatalf("duplicates dropped in memory = %d, want 2", got)
	}
	// A real replay of the same bytes by a new process (its checkpoint rewound to the start).
	proc.stop()
	if _, err := w.pool.Exec(w.ctx, `UPDATE adm_checkpoints SET byte_offset=0, pending_partial_line='' WHERE guild_id=$1`, w.guildID); err != nil {
		t.Fatal(err)
	}
	second := w.start(f, 0)
	f.put(p, content, b10T0.Add(2*time.Minute)) // same bytes, newer mtime: read again
	second.poll()
	if got := second.engine.metrics.ExplicitKillsParsed; got != 2 {
		t.Fatalf("the replay parsed %d kill lines, want 2 (the bytes really were read again)", got)
	}
	w.want("after the replay", 1, 1)
}

// b10HistoricalKillKey is the durable key of
//
//	16:40:12 | Player "HistVictim" ... killed by Player "HistKiller" ... with M4-A1 from 62.1978 meters
//
// written out by hand: SHA-1 of the "|"-joined parts PLAYER_KILL, clock, zero date, victim id,
// killer id, no attacker, weapon, distance to four places. Rows stored before the engine derived
// event times carry exactly this key; so must the same line read today, with a derived time.
func sha1Hex(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

const b10HistoricalKillParts = "PLAYER_KILL|16:40:12|0001-01-01|id-HistVictim|id-HistKiller||M4-A1|62.1978"

// A kill stored by an older version (zero date in the key, no source position, no event time) is
// recognised when today's engine reads the same line, with or without a derived event time.
func TestB10HistoricalRowIsNotPostedAgainPostgres(t *testing.T) {
	for _, offsetKnown := range []bool{false, true} {
		t.Run(fmt.Sprintf("serverClockKnown=%v", offsetKnown), func(t *testing.T) {
			w := newB10World(t, "hist", 1)
			key := sha1Hex(b10HistoricalKillParts)
			players := repository.NewPlayerRepository(w.pool)
			killer, err := players.UpsertPlayer(w.ctx, w.guildID, "id-HistKiller", "HistKiller", time.Now())
			if err != nil {
				t.Fatal(err)
			}
			victim, err := players.UpsertPlayer(w.ctx, w.guildID, "id-HistVictim", "HistVictim", time.Now())
			if err != nil {
				t.Fatal(err)
			}
			// The row as the older version wrote it: no victim death row, no source, no event time.
			if _, err := w.pool.Exec(w.ctx, `INSERT INTO kills (guild_id, server_id, session_id, event_fingerprint, killer_player_id, victim_player_id, weapon_raw, weapon_display, distance)
VALUES ($1,$2,'historical',$3,$4,$5,'M4-A1','M4-A1',62.1978)`, w.guildID, w.servers[0], key, killer, victim); err != nil {
				t.Fatal(err)
			}

			f := newBootFake()
			// A stamped file of today, so that a known server clock gives the line a derived time.
			now := time.Now().UTC()
			name := b10Noftp + "/DayZServer_PS4_x64_" + now.Format("2006-01-02") + "_00-00-00.ADM"
			f.put(name, quietADM(now.Format("2006-01-02"), "00:00:00"), now)
			var derived []bool
			proc := w.start(f, 0, func(e *Engine) {
				e.SetServerUTCOffset(func() (int, bool) { return 0, offsetKnown })
			})
			proc.poll()
			clock := "16:40:12"
			line := fmt.Sprintf(`%s | Player "HistVictim" (DEAD) (id=id-HistVictim pos=<1.0, 2.0, 3.0>) killed by Player "HistKiller" (id=id-HistKiller pos=<4.0, 5.0, 6.0>) with M4-A1 from 62.1978 meters`+"\n", clock)
			other := b10Kill(clock, "FreshVictim", "HistKiller")
			f.put(name, quietADM(now.Format("2006-01-02"), "00:00:00")+line+other, now.Add(time.Second))
			proc.poll()
			for _, ev := range w.pub.kills {
				derived = append(derived, ev.TimestampDerived)
			}
			got := w.counts()
			// 2 rows: the historical one and the fresh one. Only the fresh one was posted,
			// rewarded and given a victim death; the historical row is left exactly as it was.
			want := b10Counts{Kills: 2, PvPDeaths: 1, KillsWithoutVictimDeath: 1, KillCards: 1, RewardedKills: 1, RewardCalls: 1}
			if got != want {
				t.Fatalf("got %+v\nwant %+v", got, want)
			}
			var session string
			var source *string
			if err := w.pool.QueryRow(w.ctx, `SELECT session_id, source_file FROM kills WHERE guild_id=$1 AND event_fingerprint=$2`, w.guildID, key).Scan(&session, &source); err != nil {
				t.Fatal(err)
			}
			if session != "historical" || source != nil {
				t.Fatalf("the historical row was rewritten: session=%q source=%v", session, source)
			}
			t.Logf("serverClockKnown=%v: fresh kill carried a derived event time: %v", offsetKnown, derived)
		})
	}
}

// F9: the event key tells servers and ADM boots apart (it was a pinned known limit until then: one
// (guild, fingerprint) key with no server, file or day in it, so the second event was lost).
//
// The same players at the same clock second with the same weapon and distance are one event per
// server and per ADM boot file. A second server of the guild, or another boot of the same server,
// is another event: stored, given its victim death, posted and rewarded once - and still only
// once when the same bytes are read again. Another guild is independent, as before.
func TestB10SameDetailsOnAnotherServerOrBootPostgres(t *testing.T) {
	// replay makes a new process for server idx read its whole file again from byte zero.
	replay := func(t *testing.T, w *b10World, f *bootFake, idx int, path, content string, modified time.Time, wantKillLines int64, opts ...b10Opt) {
		t.Helper()
		if _, err := w.pool.Exec(w.ctx, `UPDATE adm_checkpoints SET byte_offset=0, pending_partial_line='' WHERE guild_id=$1 AND server_id=$2`,
			w.guildID, w.servers[idx]); err != nil {
			t.Fatal(err)
		}
		f.put(path, content, modified) // same bytes, newer mtime: read again
		proc := w.start(f, idx, opts...)
		proc.poll()
		if got := proc.engine.metrics.ExplicitKillsParsed; got != wantKillLines {
			t.Fatalf("the replay on server %d parsed %d kill lines, want %d (the bytes really were read again)", idx, got, wantKillLines)
		}
		proc.stop()
	}

	t.Run("two servers in one guild", func(t *testing.T) {
		w := newB10World(t, "two-servers", 2)
		line := b10Kill("16:40:12", "V", "K")
		died := b10Death("16:41:00", "Starved")
		var procs []*b10Proc
		var files []*bootFake
		for i := range w.servers {
			f := newBootFake()
			f.put(b10Noftp+"/"+b10Plain, "", b10T0)
			proc := w.start(f, i)
			proc.poll()
			procs, files = append(procs, proc), append(files, f)
		}
		contentA := line + died
		files[0].put(b10Noftp+"/"+b10Plain, contentA, b10T0.Add(time.Minute))
		procs[0].poll()
		w.want("server A", 1, 1)
		contentB := line + died + b10Kill("16:40:13", "V", "K")
		files[1].put(b10Noftp+"/"+b10Plain, contentB, b10T0.Add(time.Minute))
		procs[1].poll()
		// Server B: the same kill line and the same death line are server B's own events, and
		// its second kill (one second later) is a third.
		w.want("server B after the same two lines and one new one", 3, 2)
		perServer := func(what string) {
			t.Helper()
			var killsA, killsB, deathsA, deathsB int
			if err := w.pool.QueryRow(w.ctx, `SELECT
 (SELECT COUNT(*) FROM kills WHERE guild_id=$1 AND server_id=$2), (SELECT COUNT(*) FROM kills WHERE guild_id=$1 AND server_id=$3),
 (SELECT COUNT(*) FROM deaths WHERE guild_id=$1 AND server_id=$2), (SELECT COUNT(*) FROM deaths WHERE guild_id=$1 AND server_id=$3)`,
				w.guildID, w.servers[0], w.servers[1]).Scan(&killsA, &killsB, &deathsA, &deathsB); err != nil {
				t.Fatal(err)
			}
			if killsA != 1 || killsB != 2 || deathsA != 2 || deathsB != 3 {
				t.Fatalf("%s: kills per server = %d / %d, deaths (PvP and other) per server = %d / %d, want 1 / 2 and 2 / 3", what, killsA, killsB, deathsA, deathsB)
			}
		}
		perServer("first read")

		// The same bytes again, on each server, by a new process: nothing is added.
		procs[0].stop()
		procs[1].stop()
		replay(t, w, files[0], 0, b10Noftp+"/"+b10Plain, contentA, b10T0.Add(2*time.Minute), 1)
		w.want("after server A's file was read again", 3, 2)
		replay(t, w, files[1], 1, b10Noftp+"/"+b10Plain, contentB, b10T0.Add(2*time.Minute), 2)
		w.want("after server B's file was read again", 3, 2)
		perServer("after both replays")
	})

	t.Run("two guilds are independent", func(t *testing.T) {
		pool := b10Pool(t)
		line := b10Kill("16:40:12", "V", "K")
		for _, label := range []string{"guild-1", "guild-2"} {
			w := newB10Guild(t, pool, label, 1)
			f := newBootFake()
			f.put(b10Noftp+"/"+b10Plain, "", b10T0)
			proc := w.start(f, 0)
			proc.poll()
			f.put(b10Noftp+"/"+b10Plain, line, b10T0.Add(time.Minute))
			proc.poll()
			w.want(label, 1, 0)
		}
	})

	t.Run("two days at the same second", func(t *testing.T) {
		w := newB10World(t, "two-days", 1)
		f := newBootFake()
		// Yesterday's and today's boot, each an ADM file of its own.
		now := time.Now().UTC()
		yesterday := now.AddDate(0, 0, -1)
		day1 := b10Noftp + "/DayZServer_PS4_x64_" + yesterday.Format("2006-01-02") + "_00-00-00.ADM"
		day2 := b10Noftp + "/DayZServer_PS4_x64_" + now.Format("2006-01-02") + "_00-00-00.ADM"
		head1, head2 := quietADM(yesterday.Format("2006-01-02"), "00:00:00"), quietADM(now.Format("2006-01-02"), "00:00:00")
		kill, died := b10Kill("00:00:30", "V", "K"), b10Death("00:00:40", "Starved")
		clock := func(e *Engine) { e.SetServerUTCOffset(func() (int, bool) { return 0, true }) }
		f.put(day1, head1, yesterday)
		proc := w.start(f, 0, clock)
		proc.poll()
		f.put(day1, head1+kill+died, yesterday.Add(time.Minute))
		proc.poll()
		w.want("day one", 1, 1)

		contentDay2 := head2 + kill + died + b10Kill("00:00:31", "V", "K")
		f.put(day2, contentDay2, now)
		proc.poll()
		if got := proc.engine.selected.Path; got != day2 {
			t.Fatalf("selected %s, want day two's boot", got)
		}
		// Day two's kill and death at the same second are day two's own events (the same process
		// read both days: the in-memory key tells the boots apart too). One second later is a
		// third kill.
		w.want("day two", 3, 2)

		// Day two read again from byte zero by a new process (durable key only, nothing in memory).
		proc.stop()
		replay(t, w, f, 0, day2, contentDay2, now.Add(time.Second), 2, clock)
		w.want("day two read again by a new process", 3, 2)
	})
}
