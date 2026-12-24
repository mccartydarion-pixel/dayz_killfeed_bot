package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// HubInstallationActivityRow is one activity event of one faction, with the faction it belongs to.
type HubInstallationActivityRow struct {
	HubActivityRow
	FactionID   int64
	FactionName string
}

// installationActivityOrder is the order of the installation-wide feed. It is the order a reader
// gets by asking every faction for its own newest events (Activity), listing the factions newest
// first (Directory: id DESC) and sorting the lot newest first by the one-second timestamp the API
// publishes, keeping that listing order inside a second:
//
//	the published second, newest first; then the faction, highest id first; then the faction's own
//	feed order (exact time, source, id - all descending).
const installationActivityOrder = `date_trunc('second', x.at) DESC, x.fid DESC, x.at DESC, x.src DESC, x.id DESC`

// installationActivitySQL: $1 installation id, $2 guild id, $3 always 0 (hubStatsCTE: every
// faction of the installation), $4 limit, $5 organization id, $6 and $7 the kill window: at most
// $6 of each faction server's newest kills, none at or before the instant $7.
//
// An event is in this feed exactly when it is in its faction's own feed (hubActivitySQL):
// membership periods, the verified link, the faction's server and the team-kill rule are applied
// BEFORE any limit. Each source keeps at most $4 events per faction (an event behind $4 newer ones
// of its own faction cannot be among the $4 newest overall), the merge keeps the $4 newest, and
// user and faction names are joined after that.
//
// Hub events, achievement unlocks and server records are read whole (two index probes per faction
// and one small table). Kills are the one source whose history grows without end, so they are read
// newest first, and the whole history only when that cannot give the answer:
//
//	recent  the kill window (idx_kills_server_event_window)
//	rk      the COUNTED kills in it: the rule of hubStatsCTE's fk, restated for the window (the
//	        team-kill test is a hashed lookup first, so its cost never depends on the plan)
//	rb      the guild's claimed bounties on the kills of rk
//	cand    every event of the feed that needs no kill older than the window
//	gate    TRUE when cand provably holds the answer: its $4-th newest event is, by the published
//	        second, newer than $7 and than the oldest kill of every server whose window was cut
//	        at $6. Every kill outside the window is then behind $4 events.
//
// When the gate is FALSE (fewer than $4 events of any kind since the window began), kills and
// bounty claims come from fk and bc themselves, the whole history exactly as the faction's own feed
// reads it. Otherwise fk is never computed.
const installationActivitySQL = `WITH ` + hubStatsCTE + `,
fac AS (SELECT f.id, f.name FROM hub_factions f WHERE f.installation_id = $1 AND f.organization_id = $5),
recent AS (
  SELECT s.server_id, k.id, k.killer_player_id, k.victim_player_id, k.at, k.headshot, k.longshot, k.distance, k.weapon_display
  FROM (SELECT DISTINCT server_id FROM wp) s
  CROSS JOIN LATERAL (
    SELECT k.id, k.killer_player_id, k.victim_player_id, COALESCE(k.event_time, k.created_at) AS at, k.headshot, k.longshot, k.distance, k.weapon_display
    FROM kills k
    WHERE k.guild_id = $2 AND k.server_id = s.server_id AND COALESCE(k.event_time, k.created_at) > $7::timestamptz
    ORDER BY COALESCE(k.event_time, k.created_at) DESC LIMIT $6) k
),
rs AS (SELECT server_id, COUNT(*) AS n, MIN(at) AS oldest FROM recent GROUP BY server_id),
rk AS (
  SELECT r.id AS kill_id, w.faction_id, w.user_id, w.player_id, r.at, r.headshot, r.longshot, r.distance, r.weapon_display, r.victim_player_id
  FROM recent r
  JOIN windows w ON w.player_id = r.killer_player_id AND w.server_id = r.server_id AND r.at >= w.joined_at AND (w.left_at IS NULL OR r.at < w.left_at)
  WHERE NOT (
    (w.faction_id, r.victim_player_id) IN (SELECT v.faction_id, v.player_id FROM windows v WHERE v.player_id IS NOT NULL)
    AND EXISTS (
      SELECT 1 FROM windows v
      WHERE v.faction_id = w.faction_id AND v.player_id = r.victim_player_id AND r.at >= v.joined_at AND (v.left_at IS NULL OR r.at < v.left_at)))
),
rb AS MATERIALIZED (
  SELECT b.claimed_kill_id, b.claimed_by_player_id, b.reward_points
  FROM bounties b
  WHERE b.guild_id = $2 AND b.status = 'CLAIMED' AND (b.claimed_kill_id IN (SELECT rk.kill_id FROM rk)) IS TRUE
),
hub AS (
  SELECT l.* FROM fac CROSS JOIN LATERAL (
    SELECT a.occurred_at AS at, 1 AS src, a.id AS id, a.faction_id AS fid, a.event_type AS type, a.subject_user_id AS subj, a.actor_user_id AS actor, a.detail AS detail,
           NULL::text AS victim, NULL::text AS weapon, NULL::double precision AS distance, FALSE AS headshot, FALSE AS longshot,
           0::bigint AS reward, 0::bigint AS n, NULL::text AS rtype, NULL::text AS akey
    FROM hub_faction_activity a
    WHERE a.faction_id = fac.id
    ORDER BY a.occurred_at DESC, a.id DESC LIMIT $4) l
),
rev AS (
  SELECT r.at, 4 AS src, r.id, r.fid, 'SERVER_RECORD' AS type, r.subj, NULL::bigint AS actor, NULL::text AS detail,
         NULL::text AS victim, NULL::text AS weapon, NULL::double precision AS distance, FALSE AS headshot, FALSE AS longshot,
         0::bigint AS reward, 0::bigint AS n, r.rtype, NULL::text AS akey
  FROM (
    SELECT re.created_at AS at, re.id AS id, w.faction_id AS fid, w.user_id AS subj, re.record_type AS rtype,
           ROW_NUMBER() OVER (PARTITION BY w.faction_id ORDER BY re.created_at DESC, re.id DESC) AS rn
    FROM record_events re
    JOIN windows w ON w.player_id = re.player_id AND re.created_at >= w.joined_at AND (w.left_at IS NULL OR re.created_at < w.left_at)
    JOIN kills ck ON ck.id = re.kill_id AND ck.guild_id = $2 AND ck.server_id = w.server_id
    WHERE re.guild_id = $2 AND re.player_id IN (SELECT player_id FROM wp)) r
  WHERE r.rn <= $4
),
uev AS (
  SELECT l.* FROM fac CROSS JOIN LATERAL (
    SELECT u.unlocked_at AS at, 5 AS src, u.id AS id, u.faction_id AS fid, 'ACHIEVEMENT_UNLOCKED' AS type, NULL::bigint AS subj, NULL::bigint AS actor, NULL::text AS detail,
           NULL::text AS victim, NULL::text AS weapon, NULL::double precision AS distance, FALSE AS headshot, FALSE AS longshot,
           0::bigint AS reward, 0::bigint AS n, NULL::text AS rtype, u.achievement_key AS akey
    FROM hub_faction_achievement_unlocks u
    WHERE u.faction_id = fac.id
    ORDER BY u.unlocked_at DESC, u.id DESC LIMIT $4) l
),
base AS (SELECT * FROM hub UNION ALL SELECT * FROM rev UNION ALL SELECT * FROM uev),
kev_r AS (
  SELECT r.at AS at, 2 AS src, r.kill_id AS id, r.faction_id AS fid,
         CASE WHEN r.headshot THEN 'HEADSHOT' WHEN r.longshot THEN 'LONGSHOT' ELSE 'KILL' END AS type,
         r.user_id AS subj, NULL::bigint AS actor, NULL::text AS detail,
         vp.display_name AS victim, r.weapon_display AS weapon, r.distance AS distance, r.headshot AS headshot, r.longshot AS longshot,
         0::bigint AS reward, 0::bigint AS n, NULL::text AS rtype, NULL::text AS akey
  FROM (SELECT rk.*, ROW_NUMBER() OVER (PARTITION BY rk.faction_id ORDER BY rk.at DESC, rk.kill_id DESC) AS rn FROM rk) r
  LEFT JOIN players vp ON vp.id = r.victim_player_id
  WHERE r.rn <= $4
),
bev_r AS (
  SELECT r.at, 3 AS src, r.id, r.fid, 'BOUNTY_CLAIMED' AS type, r.subj, NULL::bigint AS actor, NULL::text AS detail,
         r.victim, NULL::text AS weapon, NULL::double precision AS distance, FALSE AS headshot, FALSE AS longshot,
         r.reward, r.n, NULL::text AS rtype, NULL::text AS akey
  FROM (
    SELECT k.at AS at, k.kill_id AS id, k.faction_id AS fid, k.user_id AS subj, MAX(vp.display_name) AS victim,
           SUM(b.reward_points)::bigint AS reward, COUNT(*)::bigint AS n,
           ROW_NUMBER() OVER (PARTITION BY k.faction_id ORDER BY k.at DESC, k.kill_id DESC) AS rn
    FROM rb b
    JOIN rk k ON k.kill_id = b.claimed_kill_id AND k.player_id = b.claimed_by_player_id
    JOIN rk k2 ON k2.kill_id = k.kill_id AND k2.faction_id = k.faction_id
    LEFT JOIN players vp ON vp.id = k2.victim_player_id
    GROUP BY k.faction_id, k.at, k.kill_id, k.user_id) r
  WHERE r.rn <= $4
),
cand AS (SELECT * FROM base UNION ALL SELECT * FROM kev_r UNION ALL SELECT * FROM bev_r),
gate AS (
  SELECT COALESCE(n.s > $7::timestamptz AND NOT EXISTS (SELECT 1 FROM rs WHERE rs.n >= $6 AND rs.oldest >= n.s), FALSE) AS ok
  FROM (SELECT (SELECT date_trunc('second', c.at) FROM cand c JOIN fac ON fac.id = c.fid ORDER BY c.at DESC OFFSET $4 - 1 LIMIT 1) AS s) n
),
kev_f AS (
  SELECT r.at AS at, 2 AS src, r.kill_id AS id, r.faction_id AS fid,
         CASE WHEN r.headshot THEN 'HEADSHOT' WHEN r.longshot THEN 'LONGSHOT' ELSE 'KILL' END AS type,
         r.user_id AS subj, NULL::bigint AS actor, NULL::text AS detail,
         vp.display_name AS victim, r.weapon_display AS weapon, r.distance AS distance, r.headshot AS headshot, r.longshot AS longshot,
         0::bigint AS reward, 0::bigint AS n, NULL::text AS rtype, NULL::text AS akey
  FROM (SELECT fk.*, ROW_NUMBER() OVER (PARTITION BY fk.faction_id ORDER BY fk.at DESC, fk.kill_id DESC) AS rn FROM fk) r
  LEFT JOIN players vp ON vp.id = r.victim_player_id
  WHERE r.rn <= $4
),
bev_f AS (
  SELECT r.at, 3 AS src, r.id, r.fid, 'BOUNTY_CLAIMED' AS type, r.subj, NULL::bigint AS actor, NULL::text AS detail,
         r.victim, NULL::text AS weapon, NULL::double precision AS distance, FALSE AS headshot, FALSE AS longshot,
         r.reward, r.n, NULL::text AS rtype, NULL::text AS akey
  FROM (
    SELECT bc.at AS at, bc.kill_id AS id, bc.faction_id AS fid, bc.user_id AS subj, MAX(vp.display_name) AS victim,
           SUM(bc.reward_points)::bigint AS reward, COUNT(*)::bigint AS n,
           ROW_NUMBER() OVER (PARTITION BY bc.faction_id ORDER BY bc.at DESC, bc.kill_id DESC) AS rn
    FROM bc
    JOIN fk ON fk.kill_id = bc.kill_id AND fk.faction_id = bc.faction_id
    LEFT JOIN players vp ON vp.id = fk.victim_player_id
    GROUP BY bc.faction_id, bc.at, bc.kill_id, bc.user_id) r
  WHERE r.rn <= $4
),
allev AS (
  SELECT * FROM cand WHERE (SELECT ok FROM gate)
  UNION ALL
  SELECT f.* FROM (SELECT * FROM base UNION ALL SELECT * FROM kev_f UNION ALL SELECT * FROM bev_f) f WHERE NOT (SELECT ok FROM gate)
),
top AS (
  SELECT x.* FROM allev x JOIN fac ON fac.id = x.fid
  ORDER BY ` + installationActivityOrder + `
  LIMIT $4
)
SELECT x.at, x.src, x.id, x.type,
       COALESCE(su.discord_user_id,''), COALESCE(su.discord_username,''), COALESCE(su.discord_global_name,''), COALESCE(su.avatar,''), sp.display_name,
       au.discord_username, au.discord_global_name,
       x.detail, x.victim, x.weapon, x.distance, x.headshot, x.longshot, x.reward, x.n, x.rtype, x.akey,
       x.fid, fac.name
FROM top x
JOIN fac ON fac.id = x.fid
LEFT JOIN app_users su ON su.id = x.subj
LEFT JOIN player_links spl ON spl.guild_id = $2 AND spl.discord_user_id = su.discord_user_id AND spl.status = 'VERIFIED'
LEFT JOIN players sp ON sp.id = spl.player_id
LEFT JOIN app_users au ON au.id = x.actor
ORDER BY ` + installationActivityOrder

// MaxInstallationActivityLimit bounds the installation-wide feed. It is the per-faction page the
// website asked for when it merged the factions itself, which is what makes the two equal.
const MaxInstallationActivityLimit = 20

// The kill window of installationActivitySQL ($6, $7): the newest kills of a faction server that
// are searched for counted kills before the whole history is read instead.
const (
	installationActivityRecentKills = 5000
	installationActivityRecentAge   = 30 * 24 * time.Hour
)

// InstallationActivity returns the newest `limit` activity events across every faction of one
// installation, in ONE statement (no per-faction queries), each with its faction's id and name.
// guildID is the installation's guild (LeaderboardScope, which is also the tenant check).
func (r *HubStatsRepository) InstallationActivity(ctx context.Context, organizationID, installationID, guildID int64, limit int) ([]HubInstallationActivityRow, error) {
	if limit < 1 || limit > MaxInstallationActivityLimit {
		return nil, fmt.Errorf("hub installation activity: limit %d out of range", limit)
	}
	// QueryExecModeExec: planned with the actual values on every call. A cached generic plan
	// cannot know that $3 is 0 or how small $4 and $6 are.
	res, err := r.pool.Query(ctx, installationActivitySQL, pgx.QueryExecModeExec,
		installationID, guildID, int64(0), int64(limit), organizationID,
		int64(installationActivityRecentKills), time.Now().Add(-installationActivityRecentAge))
	if err != nil {
		return nil, fmt.Errorf("hub installation activity: %w", err)
	}
	defer res.Close()
	rows := []HubInstallationActivityRow{}
	for res.Next() {
		var a HubInstallationActivityRow
		if err := res.Scan(&a.At, &a.Src, &a.ID, &a.Type, &a.SubjectDiscordID, &a.SubjectUsername, &a.SubjectGlobalName, &a.SubjectAvatar, &a.SubjectGamertag,
			&a.ActorUsername, &a.ActorGlobalName, &a.Detail, &a.VictimName, &a.Weapon, &a.Distance, &a.Headshot, &a.Longshot, &a.RewardPoints, &a.BountyCount,
			&a.RecordType, &a.AchievementID, &a.FactionID, &a.FactionName); err != nil {
			return nil, fmt.Errorf("hub installation activity scan: %w", err)
		}
		rows = append(rows, a)
	}
	if err := res.Err(); err != nil {
		return nil, err
	}
	return rows, nil
}
