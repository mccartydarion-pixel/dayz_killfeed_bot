//go:build integration

package repository

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// TestInstallationActivityPlanAtScale loads a synthetic installation (factions, public hub events,
// membership periods, kills on its own server, kills on a second server of the same guild, claimed
// bounties, records, unlocks) inside ONE transaction that is rolled back, and reads the
// installation-wide activity feed from it: the result is checked against the per-faction feed read
// for every faction, and the plan and timings are logged.
//
// Default scale is small. PERF_FACTION_ACTIVITY=1 runs the scale of docs/FACTION_STATS.md (500
// factions, 100,000 hub events, 240,000 kills) and then also requires that the read of kills
// stays near the kill window.
// PERF_FACTION_ACTIVITY_PLAN=<file> also writes the plans there.
func TestInstallationActivityPlanAtScale(t *testing.T) {
	ctx, db := openHygieneDB(t)
	factions, perFaction, kills := 40, 50, 8000
	full := os.Getenv("PERF_FACTION_ACTIVITY") == "1"
	if full {
		factions, perFaction, kills = 500, 200, 200000
	}
	const membersPerFaction = 4
	users := factions * membersPerFaction

	tx, err := db.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%.80q: %v", sql, err)
		}
	}
	one := func(sql string, args ...any) (id int64) {
		t.Helper()
		if err := tx.QueryRow(ctx, sql, args...).Scan(&id); err != nil {
			t.Fatalf("%.80q: %v", sql, err)
		}
		return
	}
	tag := fmt.Sprintf("iaperf-%d", time.Now().UnixNano())
	now := time.Now().UTC().Truncate(time.Second)
	start := time.Now()

	exec(`INSERT INTO app_users(discord_user_id, discord_username) SELECT $1 || '-u' || g, 'user' || g FROM generate_series(0, $2::int) g`, tag, users)
	owner := one(`SELECT id FROM app_users WHERE discord_user_id = $1 || '-u0'`, tag)
	org := one(`INSERT INTO organizations(name, slug, owner_user_id) VALUES('Perf Org', $1, $2) RETURNING id`, tag, owner)
	guild := one(`INSERT INTO guilds(discord_guild_id) VALUES($1) RETURNING id`, tag+"-g")
	conn := one(`INSERT INTO discord_guild_connections(organization_id, guild_id) VALUES($1,$2) RETURNING id`, org, guild)
	server := one(`INSERT INTO game_servers(guild_id, provider, provider_service_id, game, platform, status) VALUES($1,'nitrado',$2,'dayz','PLAYSTATION','ACTIVE') RETURNING id`, guild, tag+"-a")
	otherServer := one(`INSERT INTO game_servers(guild_id, provider, provider_service_id, game, platform, status) VALUES($1,'nitrado',$2,'dayz','PLAYSTATION','ACTIVE') RETURNING id`, guild, tag+"-b")
	inst := one(`INSERT INTO installations(organization_id, discord_guild_connection_id, game_server_id, status) VALUES($1,$2,$3,'READY') RETURNING id`, org, conn, server)

	// Every user 1..users is a verified player; 3,000 more players are nobody's.
	exec(`INSERT INTO players(guild_id, dayz_player_id, display_name) SELECT $1::bigint, $2 || '-p' || g, 'Player ' || g FROM generate_series(1, $3::int + 3000) g`, guild, tag, users)
	exec(`INSERT INTO player_links(guild_id, player_id, discord_user_id, status)
SELECT $1::bigint, p.id, $2 || '-u' || g, 'VERIFIED' FROM generate_series(1, $3::int) g JOIN players p ON p.guild_id=$1 AND p.dayz_player_id = $2 || '-p' || g`, guild, tag, users)
	exec(`INSERT INTO hub_factions(organization_id, installation_id, game_server_id, name, tag, slug, created_by_user_id)
SELECT $1::bigint, $2::bigint, $3::bigint, 'Perf Faction ' || g, 'P' || g, $4 || '-f' || g, u.id
FROM generate_series(1, $5::int) g JOIN app_users u ON u.discord_user_id = $4 || '-u' || ((g - 1) * $6::int + 1)`, org, inst, server, tag, factions, membersPerFaction)
	// User g belongs to faction ceil(g / membersPerFaction), a member for the last 120 days; one in
	// eight left 10 days ago (their later kills are nobody's).
	exec(`INSERT INTO hub_faction_membership_history(organization_id, installation_id, faction_id, user_id, joined_at, left_at)
SELECT $1::bigint, $2::bigint, f.id, u.id, $3::timestamptz - interval '120 days', CASE WHEN g % 8 = 0 THEN $3::timestamptz - interval '10 days' END
FROM generate_series(1, $4::int) g
JOIN app_users u ON u.discord_user_id = $5 || '-u' || g
JOIN hub_factions f ON f.installation_id = $2 AND f.slug = $5 || '-f' || ((g - 1) / $6::int + 1)`, org, inst, now, users, tag, membersPerFaction)
	exec(`INSERT INTO hub_faction_activity(organization_id, installation_id, faction_id, event_type, subject_user_id, occurred_at)
SELECT $1::bigint, $2::bigint, f.id, CASE WHEN e % 3 = 0 THEN 'MEMBER_JOINED' WHEN e % 3 = 1 THEN 'MEMBER_LEFT' ELSE 'FACTION_UPDATED' END, f.created_by_user_id,
       $3::timestamptz - (e * interval '11 minutes') - (g * interval '1 second')
FROM generate_series(1, $4::int) g JOIN hub_factions f ON f.installation_id = $2 AND f.slug = $5 || '-f' || g, generate_series(1, $6::int) e`, org, inst, now, factions, tag, perFaction)
	exec(`INSERT INTO hub_faction_achievement_unlocks(organization_id, installation_id, faction_id, achievement_key, unlocked_at)
SELECT $1::bigint, $2::bigint, f.id, k, $3::timestamptz - (f.id % 500) * interval '1 hour' FROM hub_factions f, unnest(ARRAY['FIRST_BLOOD','KILLS_100']) k WHERE f.installation_id = $2`, org, inst, now)
	// Kills on the installation's server, one every 38.88 s back from now (90 days at full scale):
	// half by faction members, half by the others.
	exec(`
WITH pl AS (SELECT array_agg(id ORDER BY id) AS ids FROM players WHERE guild_id=$1 AND dayz_player_id LIKE $2 || '-p%')
INSERT INTO kills(guild_id, server_id, session_id, event_fingerprint, killer_player_id, victim_player_id, headshot, longshot, distance, weapon_display, created_at)
SELECT $1::bigint, $3::bigint, 'perf', $2 || '-k' || g,
       (SELECT ids[(CASE WHEN g % 2 = 0 THEN 1 + (g::bigint * 7919) % $4::int ELSE $4::int + 1 + (g::bigint * 7919) % 3000 END)::int] FROM pl),
       (SELECT ids[($4::int + 1 + (g::bigint * 104729) % 3000)::int] FROM pl),
       (g % 5 = 0), (g % 11 = 0), 40, 'M4-A1', $5::timestamptz - (g * interval '38.88 seconds')
FROM generate_series(1, $6::int) g`, guild, tag, server, users, now, kills)
	// The same players on the guild's OTHER server (never this installation's activity).
	exec(`
WITH pl AS (SELECT array_agg(id ORDER BY id) AS ids FROM players WHERE guild_id=$1 AND dayz_player_id LIKE $2 || '-p%')
INSERT INTO kills(guild_id, server_id, session_id, event_fingerprint, killer_player_id, victim_player_id, distance, created_at)
SELECT $1::bigint, $3::bigint, 'perf', $2 || '-o' || g, (SELECT ids[(1 + (g::bigint * 7919) % $4::int)::int] FROM pl), (SELECT ids[($4::int + 1 + (g::bigint * 104729) % 3000)::int] FROM pl), 40,
       $5::timestamptz - (g * interval '38.88 seconds')
FROM generate_series(1, $6::int) g`, guild, tag, otherServer, users, now, kills/5)
	exec(`INSERT INTO bounties(guild_id, server_id, target_player_id, created_by_type, status, reward_points, starts_at, claimed_by_player_id, claimed_kill_id, claimed_at)
SELECT k.guild_id, k.server_id, k.victim_player_id, 'MANUAL', 'CLAIMED', 10, k.created_at - interval '1 hour', k.killer_player_id, k.id, k.created_at
FROM kills k WHERE k.guild_id=$1 AND k.server_id=$2 AND k.id % 100 = 0`, guild, server)
	exec(`INSERT INTO record_events(guild_id, record_type, player_id, kill_id, new_value, created_at)
SELECT k.guild_id, 'LONGEST_KILL', k.killer_player_id, k.id, 300, k.created_at FROM kills k WHERE k.guild_id=$1 AND k.server_id=$2 AND k.id % 400 = 0`, guild, server)
	exec(`ANALYZE kills; ANALYZE hub_faction_activity; ANALYZE hub_factions; ANALYZE hub_faction_membership_history; ANALYZE player_links; ANALYZE players; ANALYZE bounties; ANALYZE record_events; ANALYZE hub_faction_achievement_unlocks; ANALYZE app_users`)
	t.Logf("loaded in %v: %d factions, %d hub events, %d kills on the server (+%d on the guild's other server), %d membership periods, %d claimed bounties, %d records; kills table holds %d rows, hub_faction_activity %d",
		time.Since(start).Round(time.Millisecond), factions, factions*perFaction, kills, kills/5, users,
		one(`SELECT COUNT(*) FROM bounties WHERE guild_id=$1`, guild), one(`SELECT COUNT(*) FROM record_events WHERE guild_id=$1`, guild),
		one(`SELECT COUNT(*) FROM kills`), one(`SELECT COUNT(*) FROM hub_faction_activity`))

	key := func(rows pgx.Rows, withFaction bool) (keys []string, at []time.Time) {
		t.Helper()
		defer rows.Close()
		for rows.Next() {
			vals, err := rows.Values()
			if err != nil {
				t.Fatal(err)
			}
			fid := int64(0)
			if withFaction {
				fid = vals[21].(int64)
			}
			keys = append(keys, fmt.Sprintf("%d:%d:%d", fid, vals[1], vals[2]))
			at = append(at, vals[0].(time.Time))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return
	}
	// The statement exactly as InstallationActivity sends it, with the kill window given.
	run := func(limit, recent int, age time.Duration) ([]string, time.Duration) {
		t.Helper()
		s := time.Now()
		rows, err := tx.Query(ctx, installationActivitySQL, pgx.QueryExecModeExec, inst, guild, int64(0), int64(limit), org, int64(recent), now.Add(-age))
		if err != nil {
			t.Fatal(err)
		}
		keys, _ := key(rows, true)
		return keys, time.Since(s)
	}

	// The old way inside the same transaction: every faction's own page of 20, merged in directory
	// order (faction id descending) and sorted newest first on the published second.
	type ev struct {
		key string
		sec int64
	}
	var merged []ev
	oldStart := time.Now()
	frows, err := tx.Query(ctx, `SELECT id FROM hub_factions WHERE organization_id=$1 AND installation_id=$2 ORDER BY id DESC`, org, inst)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(frows, pgx.RowTo[int64])
	if err != nil {
		t.Fatal(err)
	}
	for _, fid := range ids {
		rows, err := tx.Query(ctx, hubActivitySQL, pgx.QueryExecModeExec, inst, guild, fid, nil, int64(0), int64(0), int64(21), int64(21))
		if err != nil {
			t.Fatal(err)
		}
		keys, at := key(rows, false)
		for i := range keys {
			if i == 20 {
				break
			}
			merged = append(merged, ev{fmt.Sprintf("%d%s", fid, keys[i][1:]), at[i].Unix()})
		}
	}
	oldTook := time.Since(oldStart)
	sort.SliceStable(merged, func(i, j int) bool { return merged[i].sec > merged[j].sec })

	// Every kill window gives the per-faction merge, whichever way the statement goes: the shipped
	// window answers from the newest kills; a window of one kill, of one second, or of no time at
	// all cannot, and reads the whole history.
	shipped := [2]any{installationActivityRecentKills, installationActivityRecentAge}
	kinds := map[string]int{}
	for _, win := range [][2]any{shipped, {100, installationActivityRecentAge}, {1, installationActivityRecentAge}, {7, time.Hour}, {installationActivityRecentKills, time.Second}, {installationActivityRecentKills, -24 * time.Hour}} {
		for _, limit := range []int{1, 12, MaxInstallationActivityLimit} {
			var want []string
			for i := 0; i < limit && i < len(merged); i++ {
				want = append(want, merged[i].key)
			}
			got, _ := run(limit, win[0].(int), win[1].(time.Duration))
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("kill window %v, limit %d: the one read differs from the per-faction merge\n one read: %v\n old way:  %v", win, limit, got, want)
			}
			for _, k := range got {
				kinds[strings.Split(k, ":")[1]]++
			}
		}
	}
	if kinds["1"] == 0 || kinds["2"] == 0 {
		t.Fatalf("the compared feeds hold no hub event or no kill (by source: %v)", kinds)
	}

	_, cold := run(12, installationActivityRecentKills, installationActivityRecentAge)
	var warm []time.Duration
	for i := 0; i < 8; i++ {
		_, d := run(12, installationActivityRecentKills, installationActivityRecentAge)
		warm = append(warm, d.Round(100*time.Microsecond))
	}
	t.Logf("one read (limit 12): first %v, then %v; old way (%d per-faction statements + 1): %v", cold.Round(100*time.Microsecond), warm, len(ids), oldTook.Round(time.Millisecond))

	explain := func(recent int, age time.Duration) string {
		t.Helper()
		rows, err := tx.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+installationActivitySQL, pgx.QueryExecModeExec, inst, guild, int64(0), int64(12), org, int64(recent), now.Add(-age))
		if err != nil {
			t.Fatal(err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(lines, "\n")
	}
	plan, fallback := explain(installationActivityRecentKills, installationActivityRecentAge), explain(installationActivityRecentKills, -24*time.Hour)
	t.Logf("plan (limit 12, kill window %d kills / %v):\n%s", installationActivityRecentKills, installationActivityRecentAge, plan)
	if out := os.Getenv("PERF_FACTION_ACTIVITY_PLAN"); out != "" {
		text := plan + "\n\n==== the same statement when the kill window cannot give the answer (an empty window: whole-history fallback) ====\n\n" + fallback + "\n"
		if err := os.WriteFile(out, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ranFK := regexp.MustCompile(`CTE Scan on fk[^\n]*actual time`)
	if ranFK.MatchString(plan) || !strings.Contains(plan, "CTE Scan on fk") {
		t.Errorf("the whole-history read of kills (fk) ran although the kill window held the answer")
	}
	if !ranFK.MatchString(fallback) {
		t.Errorf("with an empty kill window the whole history (fk) was not read")
	}
	if strings.Contains(plan, "Seq Scan on hub_faction_activity") {
		t.Errorf("the plan reads hub_faction_activity by a sequential scan")
	}
	if full {
		if !strings.Contains(plan, "idx_kills_server_event_window") {
			t.Errorf("the plan does not read the kill window through idx_kills_server_event_window")
		}
		// The window is 5,000 kills of the 200,000: the read of kills must stay near it.
		m := regexp.MustCompile(`on kills k[_0-9]*  \([^)]*\) \(actual time=[^ ]+ rows=([0-9.]+) loops=1\)`).FindAllStringSubmatch(plan, -1)
		if len(m) == 0 {
			t.Fatalf("no executed read of kills found in the plan")
		}
		for _, x := range m {
			if n, _ := strconv.ParseFloat(x[1], 64); n > 2*installationActivityRecentKills {
				t.Errorf("a read of kills returned %v rows; the window is %d", n, installationActivityRecentKills)
			}
		}
	}
}
