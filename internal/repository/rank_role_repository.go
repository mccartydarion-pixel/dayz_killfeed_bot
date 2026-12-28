package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/ranked"
	"github.com/yourname/dayz-killfeed/internal/rankroles"
)

// RankRoleRepository stores the rank roles of a Discord server and what was last put right for each
// member (docs/RANK_ROLES.md). It reads ranked_awards, ranked_seasons and player_links and never
// writes them.
type RankRoleRepository struct{ pool *pgxpool.Pool }

func NewRankRoleRepository(pool *pgxpool.Pool) *RankRoleRepository {
	return &RankRoleRepository{pool: pool}
}

// Settings of a Discord server; off, without a game server, when nothing was ever saved.
func (r *RankRoleRepository) Settings(ctx context.Context, guildRowID int64) (rankroles.Settings, error) {
	s := rankroles.Settings{GuildRowID: guildRowID, Roles: map[ranked.Tier]rankroles.TierRole{}}
	err := r.pool.QueryRow(ctx, `SELECT g.discord_guild_id,COALESCE(s.server_id,0),COALESCE(s.enabled,FALSE),COALESCE(s.strays,0),s.swept_at
FROM guilds g LEFT JOIN rank_role_settings s ON s.guild_id=g.id WHERE g.id=$1`, guildRowID).Scan(&s.DiscordGuildID, &s.ServerID, &s.Enabled, &s.Strays, &s.SweptAt)
	if err != nil {
		return s, fmt.Errorf("rank role settings: %w", err)
	}
	rows, err := r.pool.Query(ctx, `SELECT tier,role_id,color,icon,icon_png IS NOT NULL FROM rank_role_tiers WHERE guild_id=$1`, guildRowID)
	if err != nil {
		return s, fmt.Errorf("rank role tiers: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var t rankroles.TierRole
		if err := rows.Scan(&t.Tier, &t.RoleID, &t.Color, &t.Icon, &t.HasCustomIcon); err != nil {
			return s, err
		}
		s.Roles[t.Tier] = t
	}
	return s, rows.Err()
}

// Active lists the Discord servers whose rank roles are switched on.
func (r *RankRoleRepository) Active(ctx context.Context) ([]rankroles.Settings, error) {
	rows, err := r.pool.Query(ctx, `SELECT guild_id FROM rank_role_settings WHERE enabled ORDER BY guild_id`)
	if err != nil {
		return nil, fmt.Errorf("list rank roles: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, fmt.Errorf("list rank roles: %w", err)
	}
	out := make([]rankroles.Settings, 0, len(ids))
	for _, id := range ids {
		s, err := r.Settings(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// Save stores the switch, the game server and every tier's role, colour and icon choice, and makes
// everybody due whose last try failed. An uploaded icon is kept.
func (r *RankRoleRepository) Save(ctx context.Context, s rankroles.Settings, actorID string) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO rank_role_settings(guild_id,server_id,enabled,updated_by) VALUES($1,$2,$3,$4)
ON CONFLICT (guild_id) DO UPDATE SET server_id=EXCLUDED.server_id,enabled=EXCLUDED.enabled,updated_by=EXCLUDED.updated_by,updated_at=NOW()`,
			s.GuildRowID, s.ServerID, s.Enabled, actorID); err != nil {
			return fmt.Errorf("save rank role settings: %w", err)
		}
		for _, tier := range rankroles.Tiers {
			t := s.Roles[tier]
			if t.Icon == "" {
				t.Icon = rankroles.IconDefault
			}
			if _, err := tx.Exec(ctx, `INSERT INTO rank_role_tiers(guild_id,tier,role_id,color,icon) VALUES($1,$2,$3,$4,$5)
ON CONFLICT (guild_id,tier) DO UPDATE SET role_id=EXCLUDED.role_id,color=EXCLUDED.color,icon=EXCLUDED.icon`, s.GuildRowID, string(tier), t.RoleID, t.Color, t.Icon); err != nil {
				return fmt.Errorf("save rank role %s: %w", tier, err)
			}
		}
		_, err := tx.Exec(ctx, `UPDATE rank_role_members SET retry_at=NULL,checked_at=NULL,attempts=0 WHERE guild_id=$1 AND retry_at IS NOT NULL`, s.GuildRowID)
		return err
	})
}

// SetRole stores the role Champion just made for a tier.
func (r *RankRoleRepository) SetRole(ctx context.Context, guildRowID int64, tier ranked.Tier, roleID string) error {
	return r.exec(ctx, "store rank role", `INSERT INTO rank_role_tiers(guild_id,tier,role_id) VALUES($1,$2,$3)
ON CONFLICT (guild_id,tier) DO UPDATE SET role_id=EXCLUDED.role_id`, guildRowID, string(tier), roleID)
}

// SaveIcon stores an uploaded icon and puts it in use.
func (r *RankRoleRepository) SaveIcon(ctx context.Context, guildRowID int64, tier ranked.Tier, png []byte) error {
	return r.exec(ctx, "store rank icon", `INSERT INTO rank_role_tiers(guild_id,tier,icon,icon_png) VALUES($1,$2,'CUSTOM',$3)
ON CONFLICT (guild_id,tier) DO UPDATE SET icon='CUSTOM',icon_png=EXCLUDED.icon_png`, guildRowID, string(tier), png)
}

// CustomIcons are the uploaded icons, by tier.
func (r *RankRoleRepository) CustomIcons(ctx context.Context, guildRowID int64) (map[ranked.Tier][]byte, error) {
	rows, err := r.pool.Query(ctx, `SELECT tier,icon_png FROM rank_role_tiers WHERE guild_id=$1 AND icon_png IS NOT NULL`, guildRowID)
	if err != nil {
		return nil, fmt.Errorf("rank icons: %w", err)
	}
	defer rows.Close()
	out := map[ranked.Tier][]byte{}
	for rows.Next() {
		var t ranked.Tier
		var png []byte
		if err := rows.Scan(&t, &png); err != nil {
			return nil, err
		}
		out[t] = png
	}
	return out, rows.Err()
}

// The RP here is the sum the Player Hub and the server ranks panel show, and the tier is the engine's.
const rankRoleMembersSQL = `
WITH season AS (SELECT s.id,s.thresholds FROM ranked_seasons s JOIN game_servers g ON g.id=s.server_id AND g.guild_id=$1
  WHERE s.scope='SERVER' AND s.status='ACTIVE' AND s.server_id=$2),
l AS (SELECT discord_user_id,player_id FROM player_links WHERE guild_id=$1 AND status='VERIFIED' AND ($3='' OR discord_user_id=$3)),
m AS (SELECT * FROM rank_role_members WHERE guild_id=$1 AND ($3='' OR discord_user_id=$3)),
rp AS (SELECT attacker_key,SUM(amount)::bigint AS total FROM ranked_awards WHERE season_id=(SELECT id FROM season) AND outcome='AWARDED'
  AND ($3='' OR attacker_key IN (SELECT player_id::text FROM l)) GROUP BY attacker_key)
SELECT COALESCE(l.discord_user_id,m.discord_user_id),COALESCE(p.display_name,''),l.discord_user_id IS NOT NULL,COALESCE(rp.total,0),
 COALESCE((SELECT thresholds FROM season),'{}'),m.discord_user_id IS NOT NULL,COALESCE(m.tier,'UNRANKED'),COALESCE(m.role_id,''),m.checked_at,m.retry_at,
 COALESCE(m.attempts,0),COALESCE(m.last_error,''),COALESCE(m.waiting,FALSE)
FROM l FULL JOIN m ON m.discord_user_id=l.discord_user_id LEFT JOIN players p ON p.id=l.player_id LEFT JOIN rp ON rp.attacker_key=l.player_id::text
ORDER BY 1`

// Members is everybody who is linked or was given a rank role, each with the tier they hold now.
// discordUserID "" = all.
func (r *RankRoleRepository) Members(ctx context.Context, s rankroles.Settings, discordUserID string) ([]rankroles.Member, error) {
	rows, err := r.pool.Query(ctx, rankRoleMembersSQL, s.GuildRowID, s.ServerID, discordUserID)
	if err != nil {
		return nil, fmt.Errorf("rank role members: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (m rankroles.Member, err error) {
		var values []int64
		if err = row.Scan(&m.DiscordUserID, &m.Name, &m.Linked, &m.RP, &values, &m.Known, &m.GivenTier, &m.GivenRoleID, &m.CheckedAt, &m.RetryAt, &m.Attempts, &m.LastError, &m.Waiting); err != nil {
			return m, err
		}
		m.Tier = ranked.Unranked
		if len(values) == 0 || !m.Linked { // no season: everybody is Unranked, as everywhere else
			return m, nil
		}
		var t ranked.Thresholds
		if len(values) != len(t) {
			return m, fmt.Errorf("invalid stored ranked thresholds")
		}
		copy(t[:], values)
		m.Tier, _, _, err = t.Progress(m.RP)
		return m, err
	})
	if err != nil {
		return nil, fmt.Errorf("rank role members: %w", err)
	}
	return out, nil
}

// Member reads one person; somebody unknown is an empty, unlinked member.
func (r *RankRoleRepository) Member(ctx context.Context, s rankroles.Settings, discordUserID string) (rankroles.Member, error) {
	list, err := r.Members(ctx, s, discordUserID)
	if err != nil || len(list) == 0 {
		return rankroles.Member{DiscordUserID: discordUserID, Tier: ranked.Unranked}, err
	}
	return list[0], nil
}

// Done records that Discord shows m's tier with roleID. Nothing is kept of somebody who is no longer
// linked and holds no rank role.
func (r *RankRoleRepository) Done(ctx context.Context, guildRowID int64, m rankroles.Member, roleID string) error {
	if !m.Linked && roleID == "" {
		return r.exec(ctx, "forget rank role member", `DELETE FROM rank_role_members WHERE guild_id=$1 AND discord_user_id=$2`, guildRowID, m.DiscordUserID)
	}
	return r.exec(ctx, "record rank role", `INSERT INTO rank_role_members(guild_id,discord_user_id,tier,role_id,checked_at) VALUES($1,$2,$3,$4,NOW())
ON CONFLICT (guild_id,discord_user_id) DO UPDATE SET tier=EXCLUDED.tier,role_id=EXCLUDED.role_id,waiting=FALSE,checked_at=NOW(),retry_at=NULL,attempts=0,last_error='',updated_at=NOW()`,
		guildRowID, m.DiscordUserID, string(m.Tier), roleID)
}

// Wait records that the member holds no rank role until the community lets them in.
func (r *RankRoleRepository) Wait(ctx context.Context, guildRowID int64, discordUserID string, look time.Duration) error {
	return r.exec(ctx, "record rank role wait", `INSERT INTO rank_role_members(guild_id,discord_user_id,waiting,checked_at,retry_at) VALUES($1,$2,TRUE,NOW(),NOW()+make_interval(secs => $3))
ON CONFLICT (guild_id,discord_user_id) DO UPDATE SET tier='UNRANKED',role_id='',waiting=TRUE,checked_at=NOW(),retry_at=EXCLUDED.retry_at,attempts=0,last_error='',updated_at=NOW()`,
		guildRowID, discordUserID, look.Seconds())
}

// Later records a try that did not work. The role last given stays on record, so the next try still
// knows what to take away.
func (r *RankRoleRepository) Later(ctx context.Context, guildRowID int64, discordUserID, reason string, after time.Duration) error {
	return r.exec(ctx, "record rank role retry", `INSERT INTO rank_role_members(guild_id,discord_user_id,checked_at,retry_at,attempts,last_error) VALUES($1,$2,NOW(),NOW()+make_interval(secs => $4),1,LEFT($3,300))
ON CONFLICT (guild_id,discord_user_id) DO UPDATE SET waiting=FALSE,checked_at=NOW(),retry_at=EXCLUDED.retry_at,attempts=rank_role_members.attempts+1,last_error=EXCLUDED.last_error,updated_at=NOW()`,
		guildRowID, discordUserID, reason, after.Seconds())
}

// Recheck makes members due now, whatever their last result was: one, or with "" everybody on record.
func (r *RankRoleRepository) Recheck(ctx context.Context, guildRowID int64, discordUserID string) error {
	return r.exec(ctx, "recheck rank role", `UPDATE rank_role_members SET retry_at=NULL,checked_at=NULL,attempts=0,updated_at=NOW() WHERE guild_id=$1 AND ($2='' OR discord_user_id=$2)`, guildRowID, discordUserID)
}

// Mismatch makes a member due whose roles in Discord are not what they should be, also when Champion
// never recorded anything about them. A failed try keeps its own time.
func (r *RankRoleRepository) Mismatch(ctx context.Context, guildRowID int64, discordUserID string) error {
	return r.exec(ctx, "record rank role mismatch", `INSERT INTO rank_role_members(guild_id,discord_user_id) VALUES($1,$2)
ON CONFLICT (guild_id,discord_user_id) DO UPDATE SET checked_at=NULL WHERE rank_role_members.retry_at IS NULL`, guildRowID, discordUserID)
}

// Swept records a full comparison with the Discord member list.
func (r *RankRoleRepository) Swept(ctx context.Context, guildRowID int64, strays int) error {
	return r.exec(ctx, "record rank role sweep", `UPDATE rank_role_settings SET strays=$2,swept_at=NOW() WHERE guild_id=$1`, guildRowID, strays)
}

// FactionRole reports whether a role is a faction's own.
func (r *RankRoleRepository) FactionRole(ctx context.Context, guildRowID int64, roleID string) (bool, error) {
	var yes bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM factions WHERE guild_id=$1 AND active AND discord_role_id=$2)`, guildRowID, roleID).Scan(&yes); err != nil {
		return false, fmt.Errorf("faction role: %w", err)
	}
	return yes, nil
}

func (r *RankRoleRepository) exec(ctx context.Context, what, sql string, args ...any) error {
	if _, err := r.pool.Exec(ctx, sql, args...); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}
