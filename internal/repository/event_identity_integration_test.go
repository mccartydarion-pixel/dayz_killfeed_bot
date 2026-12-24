//go:build integration

package repository_test

import (
	"context"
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
	"github.com/yourname/dayz-killfeed/internal/repository/prev0147"
)

// F9: the event identity rule of InsertKillIdentified / InsertDeathIdentified (event_identity.go)
// on PostgreSQL, against rows in the format of the binary before migration 0147 (written here by
// that binary's own frozen statements, package prev0147) and against rows of this binary.

type identityWorld struct {
	t        *testing.T
	ctx      context.Context
	pool     *pgxpool.Pool
	guildID  int64
	servers  []int64
	killer   int64
	victim   int64
	kills    *repository.KillRepository
	deaths   *repository.DeathRepository
	previous prev0147.Store
}

func newIdentityWorld(t *testing.T, label string) *identityWorld {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		if os.Getenv("REQUIRE_INTEGRATION_DB") == "1" {
			t.Fatal("TEST_DATABASE_URL is required for integration suite")
		}
		t.Skip("TEST_DATABASE_URL is not set")
	}
	if os.Getenv("ALLOW_INTEGRATION_DB_TESTS") != "true" {
		t.Fatal("set ALLOW_INTEGRATION_DB_TESTS=true for an explicit non-production integration database")
	}
	ctx := context.Background()
	db, err := database.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	suffix := time.Now().UnixNano()
	guildID, err := repository.NewGuildRepository(db.Pool).UpsertGuild(ctx, repository.GuildRecord{DiscordGuildID: fmt.Sprintf("f9-%s-%d", label, suffix)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Only this test's guild; everything used here hangs off it.
		if _, err := db.Pool.Exec(context.Background(), `DELETE FROM guilds WHERE id=$1`, guildID); err != nil {
			t.Logf("cleanup of guild %d: %v", guildID, err)
		}
	})
	w := &identityWorld{t: t, ctx: ctx, pool: db.Pool, guildID: guildID, kills: repository.NewKillRepository(db.Pool),
		deaths: repository.NewDeathRepository(db.Pool), previous: prev0147.NewStore(db.Pool)}
	for i := 0; i < 2; i++ {
		server, err := repository.NewServerRepository(db.Pool).UpsertGameServer(ctx, repository.GameServer{GuildID: guildID, Provider: "fixture",
			ProviderServiceID: fmt.Sprintf("f9-%s-%d-%d", label, suffix, i), Game: "dayz", Platform: "PLAYSTATION", Status: "CONNECTED", Active: true})
		if err != nil {
			t.Fatal(err)
		}
		w.servers = append(w.servers, server.ID)
	}
	players := repository.NewPlayerRepository(db.Pool)
	if w.killer, err = players.UpsertPlayer(ctx, guildID, "f9-killer", "Killer", time.Now()); err != nil {
		t.Fatal(err)
	}
	if w.victim, err = players.UpsertPlayer(ctx, guildID, "f9-victim", "Victim", time.Now()); err != nil {
		t.Fatal(err)
	}
	return w
}

const (
	f9BootA = "dayzps/config/DayZServer_PS4_x64_2026-12-20_06-00-00.ADM"
	f9BootB = "dayzps/config/DayZServer_PS4_x64_2026-12-21_06-00-00.ADM"
)

// kill is the record the persistence queue builds for one line: the fingerprint is what the line
// says (the same for every server and boot), the identity key adds where it was read.
func (w *identityWorld) kill(fingerprint string, serverIdx int, file string) repository.KillRecord {
	serverID := w.servers[serverIdx]
	return repository.KillRecord{GuildID: w.guildID, ServerID: serverID, SessionID: "f9", Fingerprint: fingerprint,
		IdentityKey:    repository.EventIdentityKey(serverID, file, fingerprint),
		KillerPlayerID: w.killer, VictimPlayerID: w.victim, WeaponRaw: "M4-A1", WeaponDisplay: "M4-A1", SourceFile: file, SourceOffset: 4096}
}

func (w *identityWorld) death(fingerprint string, serverIdx int, file string) repository.DeathRecord {
	serverID := w.servers[serverIdx]
	return repository.DeathRecord{GuildID: w.guildID, ServerID: serverID, SessionID: "f9", Fingerprint: fingerprint,
		IdentityKey: repository.EventIdentityKey(serverID, file, fingerprint),
		PlayerID:    w.victim, DeathType: repository.DeathTypeUnknown, SourceFile: file, SourceOffset: 8192}
}

type identityCounts struct{ Kills, PvPDeaths, OtherDeaths, KillsWithoutVictimDeath int }

func (w *identityWorld) counts() identityCounts {
	w.t.Helper()
	var c identityCounts
	if err := w.pool.QueryRow(w.ctx, `SELECT
 (SELECT COUNT(*) FROM kills WHERE guild_id=$1),
 (SELECT COUNT(*) FROM deaths WHERE guild_id=$1 AND death_type='PVP'),
 (SELECT COUNT(*) FROM deaths WHERE guild_id=$1 AND death_type<>'PVP'),
 (SELECT COUNT(*) FROM kills k WHERE k.guild_id=$1 AND NOT EXISTS (SELECT 1 FROM deaths d WHERE d.guild_id=k.guild_id
     AND d.player_id=k.victim_player_id AND d.death_type='PVP' AND d.event_fingerprint='pvp:'||k.event_fingerprint))`, w.guildID).
		Scan(&c.Kills, &c.PvPDeaths, &c.OtherDeaths, &c.KillsWithoutVictimDeath); err != nil {
		w.t.Fatal(err)
	}
	return c
}

func (w *identityWorld) wantCounts(what string, kills, otherDeaths int) {
	w.t.Helper()
	if got, want := w.counts(), (identityCounts{Kills: kills, PvPDeaths: kills, OtherDeaths: otherDeaths}); got != want {
		w.t.Fatalf("%s: %+v, want %+v", what, got, want)
	}
}

// stored inserts with this binary and returns whether the event was new and under which fingerprint.
func (w *identityWorld) stored(k repository.KillRecord) (bool, string) {
	w.t.Helper()
	id, fp, err := w.kills.InsertKillIdentified(w.ctx, k)
	if errors.Is(err, repository.ErrDuplicate) {
		return false, ""
	}
	if err != nil {
		w.t.Fatal(err)
	}
	if id <= 0 {
		w.t.Fatalf("stored kill has id %d", id)
	}
	return true, fp
}

func (w *identityWorld) storedDeath(d repository.DeathRecord) (bool, string) {
	w.t.Helper()
	fp, err := w.deaths.InsertDeathIdentified(w.ctx, d)
	if errors.Is(err, repository.ErrDuplicate) {
		return false, ""
	}
	if err != nil {
		w.t.Fatal(err)
	}
	return true, fp
}

// storedByPrevious inserts with the binary before migration 0147.
func (w *identityWorld) storedByPrevious(k repository.KillRecord) bool {
	w.t.Helper()
	_, err := w.previous.InsertKillReturning(w.ctx, k)
	if errors.Is(err, repository.ErrDuplicate) {
		return false
	}
	if err != nil {
		w.t.Fatal(err)
	}
	return true
}

func (w *identityWorld) deathStoredByPrevious(d repository.DeathRecord) bool {
	w.t.Helper()
	err := w.previous.InsertDeath(w.ctx, d)
	if errors.Is(err, repository.ErrDuplicate) {
		return false
	}
	if err != nil {
		w.t.Fatal(err)
	}
	return true
}

// A kill and a death stored by the binary before the migration (no identity key in the row).
func TestF9RowsOfThePreviousBinaryPostgres(t *testing.T) {
	w := newIdentityWorld(t, "previous")
	const killFP, deathFP = "f9-previous-kill-fingerprint", "f9-previous-death-fingerprint"
	if !w.storedByPrevious(w.kill(killFP, 0, f9BootA)) || !w.deathStoredByPrevious(w.death(deathFP, 0, f9BootA)) {
		t.Fatal("setup: the previous binary's first insert must succeed on the migrated schema")
	}
	w.wantCounts("stored by the previous binary", 1, 1)
	var keys int
	if err := w.pool.QueryRow(w.ctx, `SELECT (SELECT COUNT(*) FROM kills WHERE guild_id=$1 AND event_key_v2 IS NOT NULL) +
 (SELECT COUNT(*) FROM deaths WHERE guild_id=$1 AND event_key_v2 IS NOT NULL)`, w.guildID).Scan(&keys); err != nil || keys != 0 {
		t.Fatalf("rows of the previous binary carry %d identity keys (err %v), want none", keys, err)
	}

	// The same line again, read by this binary: the same server and the same boot file, whatever
	// the mount it was listed under and whatever byte offset or time was derived for it.
	again := w.kill(killFP, 0, "/games/ni1_1/ftproot/"+f9BootA)
	again.SourceOffset = 1
	if ok, _ := w.stored(again); ok {
		t.Fatal("the previous binary's kill was stored again by this binary")
	}
	if ok, _ := w.storedDeath(w.death(deathFP, 0, "/games/ni1_1/noftp/"+f9BootA)); ok {
		t.Fatal("the previous binary's death was stored again by this binary")
	}
	// ... and again by the previous binary itself.
	if w.storedByPrevious(w.kill(killFP, 0, f9BootA)) || w.deathStoredByPrevious(w.death(deathFP, 0, f9BootA)) {
		t.Fatal("the previous binary stored its own event twice")
	}
	w.wantCounts("after the same lines again", 1, 1)

	// The same details on another server of the guild, and in another boot of the same server,
	// are other events - each stored once, also when read again by either binary.
	for _, other := range []struct {
		what      string
		serverIdx int
		file      string
	}{{"another server", 1, f9BootA}, {"another boot of the same server", 0, f9BootB}} {
		ok, fp := w.stored(w.kill(killFP, other.serverIdx, other.file))
		if !ok || fp != repository.IdentityFingerprint(w.kill(killFP, other.serverIdx, other.file).IdentityKey) {
			t.Fatalf("%s: stored=%v under %q, want stored under its version-2 key", other.what, ok, fp)
		}
		if ok, fp := w.storedDeath(w.death(deathFP, other.serverIdx, other.file)); !ok || fp != repository.IdentityFingerprint(w.death(deathFP, other.serverIdx, other.file).IdentityKey) {
			t.Fatalf("%s: death stored=%v under %q, want stored under its version-2 key", other.what, ok, fp)
		}
		if ok, _ := w.stored(w.kill(killFP, other.serverIdx, other.file)); ok {
			t.Fatalf("%s: stored twice by this binary", other.what)
		}
		if ok, _ := w.storedDeath(w.death(deathFP, other.serverIdx, other.file)); ok {
			t.Fatalf("%s: death stored twice by this binary", other.what)
		}
		// A rollback of the code: the previous binary reads that line again. It knows only the
		// fingerprint, finds it taken and stores nothing.
		if w.storedByPrevious(w.kill(killFP, other.serverIdx, other.file)) || w.deathStoredByPrevious(w.death(deathFP, other.serverIdx, other.file)) {
			t.Fatalf("%s: the previous binary stored the event a second time", other.what)
		}
	}
	w.wantCounts("after another server and another boot", 3, 3)

	// What the three rows look like: one keeps the fingerprint (the previous binary's, untouched,
	// without a key), two carry "v2:"+key with the key beside it.
	var bare, bareWithoutKey, v2 int
	if err := w.pool.QueryRow(w.ctx, `SELECT COUNT(*) FILTER (WHERE event_fingerprint=$2), COUNT(*) FILTER (WHERE event_fingerprint=$2 AND event_key_v2 IS NULL AND session_id='f9'),
 COUNT(*) FILTER (WHERE event_fingerprint='v2:'||event_key_v2) FROM kills WHERE guild_id=$1`, w.guildID, killFP).Scan(&bare, &bareWithoutKey, &v2); err != nil {
		t.Fatal(err)
	}
	if bare != 1 || bareWithoutKey != 1 || v2 != 2 {
		t.Fatalf("kills rows: %d under the fingerprint (%d without a key), %d under a version-2 key; want 1 (1) and 2", bare, bareWithoutKey, v2)
	}
}

// A row that cannot be shown to be another event is the same event: the answer every binary gave
// before, and the one that can never reward twice.
func TestF9RowWithoutSourceIsNeverDoubledPostgres(t *testing.T) {
	w := newIdentityWorld(t, "nosource")
	insert := func(fp string, serverID any, file any) {
		t.Helper()
		if _, err := w.pool.Exec(w.ctx, `INSERT INTO kills (guild_id, server_id, session_id, event_fingerprint, killer_player_id, victim_player_id, weapon_raw, weapon_display, source_file, source_offset)
VALUES ($1,$2,'historical',$3,$4,$5,'M4-A1','M4-A1',$6::text, CASE WHEN $6::text IS NULL THEN NULL ELSE 10 END)`, w.guildID, serverID, fp, w.killer, w.victim, file); err != nil {
			t.Fatal(err)
		}
	}
	// Stored before sources were recorded: a server, no file.
	insert("f9-no-file", w.servers[0], nil)
	if ok, _ := w.stored(w.kill("f9-no-file", 0, f9BootA)); ok {
		t.Fatal("a row without a source file on the same server must answer duplicate (nothing shows another boot)")
	}
	if ok, _ := w.stored(w.kill("f9-no-file", 1, f9BootA)); !ok {
		t.Fatal("a row of another server is another event even without a source file")
	}
	// Stored before servers were recorded: neither server nor file.
	insert("f9-nothing", nil, nil)
	for i := range w.servers {
		if ok, _ := w.stored(w.kill("f9-nothing", i, f9BootA)); ok {
			t.Fatalf("server %d: a row with neither server nor file must answer duplicate", i)
		}
	}
	// A file but no server (the server row was deleted: ON DELETE SET NULL).
	insert("f9-no-server", nil, f9BootA)
	if ok, _ := w.stored(w.kill("f9-no-server", 0, f9BootA)); ok {
		t.Fatal("the same boot file with an unknown server must answer duplicate")
	}
	if ok, _ := w.stored(w.kill("f9-no-server", 0, f9BootB)); !ok {
		t.Fatal("another boot file is another event")
	}
	// A caller without a physical source has no identity: the fingerprint alone decides, as before.
	noIdentity := w.kill("f9-no-file", 1, "")
	if noIdentity.IdentityKey != "" {
		t.Fatalf("identity key %q for an event without a source file, want none", noIdentity.IdentityKey)
	}
	if ok, _ := w.stored(noIdentity); ok {
		t.Fatal("an event without an identity must answer duplicate when its fingerprint is taken")
	}
	if got := w.counts().Kills; got != 5 {
		t.Fatalf("kills = %d, want 5 (3 historical rows, 1 on another server, 1 in another boot)", got)
	}
}

// Rows of this binary: the first event keeps the fingerprint, the others are stored under their
// key; each exactly once, in any order of reading again, by this binary and by the previous one.
func TestF9RowsOfThisBinaryPostgres(t *testing.T) {
	w := newIdentityWorld(t, "current")
	const fp = "f9-current-fingerprint"
	events := []repository.KillRecord{w.kill(fp, 0, f9BootA), w.kill(fp, 1, f9BootA), w.kill(fp, 0, f9BootB), w.kill(fp, 1, f9BootB)}
	for i, ev := range events {
		ok, stored := w.stored(ev)
		want := repository.IdentityFingerprint(ev.IdentityKey)
		if i == 0 {
			want = fp
		}
		if !ok || stored != want {
			t.Fatalf("event %d: stored=%v under %q, want %q", i, ok, stored, want)
		}
	}
	w.wantCounts("four events with one fingerprint", 4, 0)
	for round := 0; round < 2; round++ {
		for i := len(events) - 1; i >= 0; i-- {
			if ok, _ := w.stored(events[i]); ok {
				t.Fatalf("event %d stored again by this binary", i)
			}
			if w.storedByPrevious(events[i]) {
				t.Fatalf("event %d stored again by the previous binary (code rollback)", i)
			}
		}
	}
	w.wantCounts("after reading all four again, twice, with both binaries", 4, 0)
	// The victim's death of an event stored under its key is "pvp:" + that fingerprint, with the key.
	var n int
	if err := w.pool.QueryRow(w.ctx, `SELECT COUNT(*) FROM deaths WHERE guild_id=$1 AND death_type='PVP' AND event_fingerprint='pvp:v2:'||event_key_v2`, w.guildID).Scan(&n); err != nil || n != 3 {
		t.Fatalf("%d victim deaths under a version-2 key (err %v), want 3", n, err)
	}
}

// Many inserts of the same event at once - by this binary and by the previous one, as two
// overlapping processes of a deploy do - store it once. The same for a second event with the same
// fingerprint.
func TestF9ConcurrentInsertsStoreEachEventOncePostgres(t *testing.T) {
	w := newIdentityWorld(t, "race")
	race := func(what string, ev repository.KillRecord, withPrevious bool, wantNew int64) {
		t.Helper()
		var won atomic.Int64
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 24; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				var err error
				if withPrevious && i%2 == 1 {
					_, err = w.previous.InsertKillReturning(w.ctx, ev)
				} else {
					_, _, err = w.kills.InsertKillIdentified(w.ctx, ev)
				}
				switch {
				case err == nil:
					won.Add(1)
				case !errors.Is(err, repository.ErrDuplicate):
					t.Errorf("%s: %v", what, err)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		if got := won.Load(); got != wantNew {
			t.Fatalf("%s: %d inserts succeeded, want %d", what, got, wantNew)
		}
	}
	const fp = "f9-race-fingerprint"
	race("a new event, both binaries at once", w.kill(fp, 0, f9BootA), true, 1)
	w.wantCounts("after the first race", 1, 0)
	race("the same event again, both binaries at once", w.kill(fp, 0, f9BootA), true, 0)
	race("the same details on another server, this binary at once", w.kill(fp, 1, f9BootA), false, 1)
	w.wantCounts("after the second event", 2, 0)
	// The previous binary can lose a second event (it always did) but never stores one twice.
	race("both events again, both binaries at once", w.kill(fp, 1, f9BootA), true, 0)
	race("a third event while the previous binary reads the same line", w.kill(fp, 0, f9BootB), true, 1)
	w.wantCounts("after everything", 3, 0)
}
