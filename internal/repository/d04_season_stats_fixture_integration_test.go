//go:build integration

package repository

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yourname/dayz-killfeed/internal/analytics"
	"github.com/yourname/dayz-killfeed/internal/database"
)

// d04World is one fresh guild whose kills and deaths are spread over two stats seasons and two
// servers, with two players sharing a display name. It is the fixture on which joining a player's
// kills to the same player's deaths multiplies both counts (2 kills and 3 deaths read as 6 and 6),
// so it shows that the readers in use count each table on its own.
//
//	player   season A (kills/deaths)   season B   server of the kills
//	Zero     0 / 0                     -          -
//	One      1 / 1                     -          first
//	Many     2 / 3                     -          first
//	Clean    2 / 0                     -          first
//	Twin #1  3 / 1                     -          first
//	Twin #2  1 / 2                     -          first
//	Split    2 / 2                     4 / 1      A: one on each server; B: second
//	Target   the victim of every kill; it has no deaths row of its own
type d04World struct {
	pool             *pgxpool.Pool
	guildID          int64
	serverA, serverB int64
	seasonA, seasonB int64
	rankedSeason     int64
	player           map[string]int64
	// killsOnA are the kill ids on the first server, oldest first.
	killsOnA []int64
}

func newD04World(t *testing.T) *d04World {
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
	w := &d04World{pool: db.Pool, player: map[string]int64{}}
	suffix := time.Now().UnixNano()
	if w.guildID, err = NewGuildRepository(db.Pool).UpsertGuild(ctx, GuildRecord{DiscordGuildID: fmt.Sprintf("d04-%d", suffix)}); err != nil {
		t.Fatal(err)
	}
	// Only this test's rows are removed, newest dependants first.
	t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM ranked_awards WHERE season_id IN (SELECT id FROM ranked_seasons WHERE server_id IN (SELECT id FROM game_servers WHERE guild_id=$1))`,
			`DELETE FROM ranked_seasons WHERE server_id IN (SELECT id FROM game_servers WHERE guild_id=$1)`,
			`DELETE FROM guilds WHERE id=$1`,
		} {
			if _, err := db.Pool.Exec(context.Background(), q, w.guildID); err != nil {
				t.Logf("cleanup: %v", err)
			}
		}
	})
	servers := NewServerRepository(db.Pool)
	newServer := func(n string) int64 {
		s, err := servers.UpsertGameServer(ctx, GameServer{GuildID: w.guildID, Provider: "fixture", ProviderServiceID: fmt.Sprintf("d04-%s-%d", n, suffix), Game: "dayz", Platform: "PLAYSTATION", Status: "CONNECTED", Active: true})
		if err != nil {
			t.Fatal(err)
		}
		return s.ID
	}
	w.serverA, w.serverB = newServer("a"), newServer("b")
	start := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	newSeason := func(name, status string) int64 {
		var id int64
		if err := db.Pool.QueryRow(ctx, `INSERT INTO seasons(guild_id,name,starts_at,status) VALUES($1,$2,$3,$4) RETURNING id`, w.guildID, name, start, status).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	w.seasonA, w.seasonB = newSeason("A", "ACTIVE"), newSeason("B", "ENDED")
	if err := db.Pool.QueryRow(ctx, `INSERT INTO ranked_seasons(scope,platform,server_id,status,rp_per_kill,thresholds,starts_at)
VALUES('SERVER','PLAYSTATION',$1,'ACTIVE',100,ARRAY[100,300,600,1000,1500,2100,2800]::bigint[],$2) RETURNING id`, w.serverA, start).Scan(&w.rankedSeason); err != nil {
		t.Fatal(err)
	}
	players := NewPlayerRepository(db.Pool)
	// Created in this order, so a lower id is an earlier line here.
	for _, p := range [][2]string{{"Zero", "Zero"}, {"One", "One"}, {"Many", "Many"}, {"Clean", "Clean"}, {"Twin1", "Twin"}, {"Twin2", "Twin"}, {"Split", "Split"}, {"Target", "Target"}} {
		id, err := players.UpsertPlayer(ctx, w.guildID, fmt.Sprintf("d04-%s-%d", p[0], suffix), p[1], time.Now())
		if err != nil {
			t.Fatal(err)
		}
		w.player[p[0]] = id
	}
	// Rows are written directly so that a kill adds no deaths row: every count below is exact.
	n := 0
	kill := func(who string, season, server int64, distance float64) {
		n++
		// Ten minutes apart, so the same-victim wait of the ranked season never applies.
		at := start.Add(time.Duration(n) * 10 * time.Minute)
		var id int64
		if err := db.Pool.QueryRow(ctx, `INSERT INTO kills(guild_id,server_id,session_id,event_fingerprint,killer_player_id,victim_player_id,season_id,weapon_display,distance,event_time)
VALUES($1,$2,'d04',$3,$4,$5,$6,'Test Weapon',$7,$8) RETURNING id`, w.guildID, server, fmt.Sprintf("d04-kill-%d-%d", suffix, n), w.player[who], w.player["Target"], season, distance, at).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if server == w.serverA {
			w.killsOnA = append(w.killsOnA, id)
		}
	}
	death := func(who string, season, server int64, count int) {
		for i := 0; i < count; i++ {
			n++
			if _, err := db.Pool.Exec(ctx, `INSERT INTO deaths(guild_id,server_id,session_id,event_fingerprint,player_id,season_id,death_type) VALUES($1,$2,'d04',$3,$4,$5,$6)`,
				w.guildID, server, fmt.Sprintf("d04-death-%d-%d", suffix, n), w.player[who], season, DeathTypeUnknown); err != nil {
				t.Fatal(err)
			}
		}
	}
	kill("One", w.seasonA, w.serverA, 10)
	death("One", w.seasonA, w.serverA, 1)
	kill("Many", w.seasonA, w.serverA, 20)
	kill("Many", w.seasonA, w.serverA, 250)
	death("Many", w.seasonA, w.serverA, 3)
	kill("Clean", w.seasonA, w.serverA, 30)
	kill("Clean", w.seasonA, w.serverA, 31)
	kill("Twin1", w.seasonA, w.serverA, 40)
	kill("Twin1", w.seasonA, w.serverA, 41)
	kill("Twin1", w.seasonA, w.serverA, 42)
	death("Twin1", w.seasonA, w.serverA, 1)
	kill("Twin2", w.seasonA, w.serverA, 50)
	death("Twin2", w.seasonA, w.serverA, 2)
	kill("Split", w.seasonA, w.serverA, 60)
	kill("Split", w.seasonA, w.serverB, 61)
	death("Split", w.seasonA, w.serverA, 1)
	death("Split", w.seasonA, w.serverB, 1)
	for i := 0; i < 4; i++ {
		kill("Split", w.seasonB, w.serverB, 70+float64(i))
	}
	death("Split", w.seasonB, w.serverB, 1)
	return w
}

// TestD04ActiveReadersCountKillsAndDeathsIndependently pins the readers Champion serves today on
// the d04World fixture: the all-time boards, the player profile, the season-scoped player
// analytics and the Ranked standings. None of them joins a player's kills to that player's
// deaths, so none multiplies the counts.
func TestD04ActiveReadersCountKillsAndDeathsIndependently(t *testing.T) {
	w := newD04World(t)
	ctx := context.Background()
	stats := NewStatsRepository(w.pool)

	board := func(name string, got []LeaderboardEntry, err error, want ...string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var flat []string
		for _, e := range got {
			flat = append(flat, e.DisplayName+"="+e.Value)
		}
		if fmt.Sprint(flat) != fmt.Sprint(want) {
			t.Fatalf("%s\n got  %v\n want %v", name, flat, want)
		}
	}
	// All-time kills: both seasons and both servers count; ties by name, then the older player.
	top, err := stats.TopByKills(ctx, w.guildID, 10)
	board("TopByKills", top, err, "Split=6", "Twin=3", "Clean=2", "Many=2", "One=1", "Twin=1")
	top, err = stats.TopByDeaths(ctx, w.guildID, 10)
	board("TopByDeaths", top, err, "Many=3", "Split=3", "Twin=2", "One=1", "Twin=1")
	// K/D: no deaths counts as one; ties by more kills.
	top, err = stats.TopByKD(ctx, w.guildID, 10, 1)
	board("TopByKD", top, err, "Twin=3.00", "Split=2.00", "Clean=2.00", "One=1.00", "Many=0.67", "Twin=0.50")
	top, err = stats.TopLongestKill(ctx, w.guildID, 3)
	board("TopLongestKill", top, err, "Many=250.0m", "Split=73.0m", "Twin=50.0m")

	for _, c := range []struct {
		who           string
		kills, deaths int64
		longest       float64
	}{{"Zero", 0, 0, 0}, {"One", 1, 1, 10}, {"Many", 2, 3, 250}, {"Clean", 2, 0, 31}, {"Twin1", 3, 1, 42}, {"Twin2", 1, 2, 50}, {"Split", 6, 3, 73}} {
		p, err := stats.GetPlayerProfileByPlayerID(ctx, w.guildID, w.player[c.who])
		if err != nil || p == nil {
			t.Fatalf("profile %s: %+v %v", c.who, p, err)
		}
		longest := 0.0
		if p.LongestKill != nil {
			longest = *p.LongestKill
		}
		if p.Kills != c.kills || p.Deaths != c.deaths || longest != c.longest {
			t.Fatalf("profile %s: kills=%d deaths=%d longest=%v, want %d %d %v", c.who, p.Kills, p.Deaths, longest, c.kills, c.deaths, c.longest)
		}
	}

	// The season-scoped reader in use (the analytics commands) counts each table on its own.
	an := NewAnalyticsRepository(w.pool)
	for _, c := range []struct {
		who           string
		season        int64
		kills, deaths int64
	}{{"Zero", w.seasonA, 0, 0}, {"One", w.seasonA, 1, 1}, {"Many", w.seasonA, 2, 3}, {"Clean", w.seasonA, 2, 0}, {"Split", w.seasonA, 2, 2}, {"Split", w.seasonB, 4, 1}, {"Many", w.seasonB, 0, 0}} {
		p, err := an.GetPlayer(ctx, w.guildID, c.who, analytics.ScopeSeason, c.season)
		if err != nil {
			t.Fatalf("season analytics %s: %v", c.who, err)
		}
		if int64(p.Kills) != c.kills || int64(p.Deaths) != c.deaths {
			t.Fatalf("season analytics %s season %d: kills=%d deaths=%d, want %d %d", c.who, c.season, p.Kills, p.Deaths, c.kills, c.deaths)
		}
	}

	// Ranked: the first server's season awards its own kills only, 100 RP each, once.
	ranked := NewRankedRepository(w.pool)
	for round := 0; round < 2; round++ { // the second round is a replay and must add nothing
		for _, id := range w.killsOnA {
			got, err := ranked.RecordServerKill(ctx, w.rankedSeason, id)
			if err != nil || got.Outcome != "AWARDED" || got.Amount != 100 {
				t.Fatalf("award kill %d: %+v %v", id, got, err)
			}
		}
	}
	standings, err := ranked.ServerStandings(ctx, w.serverA, 15)
	if err != nil {
		t.Fatal(err)
	}
	var flat []string
	for _, s := range standings {
		flat = append(flat, fmt.Sprintf("%s#%d=%d", s.Name, s.PlayerID, s.RP))
	}
	// Ties by the older player; the two Twins stay two rows; Split's second-server kills earn nothing here.
	want := []string{
		fmt.Sprintf("Twin#%d=300", w.player["Twin1"]),
		fmt.Sprintf("Many#%d=200", w.player["Many"]),
		fmt.Sprintf("Clean#%d=200", w.player["Clean"]),
		fmt.Sprintf("One#%d=100", w.player["One"]),
		fmt.Sprintf("Twin#%d=100", w.player["Twin2"]),
		fmt.Sprintf("Split#%d=100", w.player["Split"]),
	}
	if fmt.Sprint(flat) != fmt.Sprint(want) {
		t.Fatalf("server standings\n got  %v\n want %v", flat, want)
	}
	if _, err := ranked.ServerStandings(ctx, w.serverB, 15); err == nil {
		t.Fatal("the second server has no ranked season and must have no standings")
	}
}
