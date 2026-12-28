package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/onboarding"
)

// OnboardingRepository stores what new members did (docs/MEMBER_ONBOARDING.md). It reads
// player_links and never writes it.
type OnboardingRepository struct{ pool *pgxpool.Pool }

func NewOnboardingRepository(pool *pgxpool.Pool) *OnboardingRepository {
	return &OnboardingRepository{pool: pool}
}

// Settings of a community; mode OFF when nothing was ever chosen.
func (r *OnboardingRepository) Settings(ctx context.Context, guildRowID int64) (onboarding.Settings, error) {
	s := onboarding.Settings{GuildRowID: guildRowID, Mode: onboarding.ModeOff}
	err := r.pool.QueryRow(ctx, `SELECT g.discord_guild_id, COALESCE(o.mode,'OFF'), COALESCE(o.member_role_id,'')
FROM guilds g LEFT JOIN guild_onboarding o ON o.guild_id=g.id WHERE g.id=$1`, guildRowID).Scan(&s.DiscordGuildID, &s.Mode, &s.MemberRoleID)
	if err != nil {
		return s, fmt.Errorf("onboarding settings: %w", err)
	}
	return s, nil
}

func (r *OnboardingRepository) SaveSettings(ctx context.Context, s onboarding.Settings, actorID string) error {
	_, err := r.pool.Exec(ctx, `INSERT INTO guild_onboarding(guild_id,mode,member_role_id,updated_by) VALUES($1,$2,$3,$4)
ON CONFLICT (guild_id) DO UPDATE SET mode=EXCLUDED.mode, member_role_id=EXCLUDED.member_role_id, updated_by=EXCLUDED.updated_by, updated_at=NOW()`,
		s.GuildRowID, s.Mode, s.MemberRoleID, actorID)
	if err != nil {
		return fmt.Errorf("save onboarding settings: %w", err)
	}
	return nil
}

// Active lists the communities whose member role Champion looks after.
func (r *OnboardingRepository) Active(ctx context.Context) ([]onboarding.Settings, error) {
	rows, err := r.pool.Query(ctx, `SELECT g.id, g.discord_guild_id, o.mode, o.member_role_id FROM guild_onboarding o JOIN guilds g ON g.id=o.guild_id WHERE o.mode='ON' ORDER BY g.id`)
	if err != nil {
		return nil, fmt.Errorf("list onboarding: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (s onboarding.Settings, err error) {
		return s, row.Scan(&s.GuildRowID, &s.DiscordGuildID, &s.Mode, &s.MemberRoleID)
	})
}

const onboardingMembersSQL = `
SELECT COALESCE(m.discord_user_id,l.discord_user_id), m.rules_accepted_at, m.confirmed_at, m.answered_at, COALESCE(m.answers,'{}'::jsonb), COALESCE(m.granted,FALSE), l.discord_user_id IS NOT NULL
FROM (SELECT * FROM onboarding_members WHERE guild_id=$1) m
FULL JOIN (SELECT discord_user_id FROM player_links WHERE guild_id=$1 AND status='VERIFIED') l ON l.discord_user_id=m.discord_user_id`

func scanOnboardingMember(row pgx.CollectableRow) (m onboarding.Member, err error) {
	var answers []byte
	if err = row.Scan(&m.DiscordUserID, &m.RulesAt, &m.ConfirmedAt, &m.AnsweredAt, &answers, &m.Granted, &m.Linked); err == nil {
		err = json.Unmarshal(answers, &m.Answers)
	}
	return m, err
}

// Members is everybody who began onboarding or is linked, by Discord ID.
func (r *OnboardingRepository) Members(ctx context.Context, guildRowID int64) (map[string]onboarding.Member, error) {
	rows, err := r.pool.Query(ctx, onboardingMembersSQL, guildRowID)
	if err != nil {
		return nil, fmt.Errorf("list onboarding members: %w", err)
	}
	list, err := pgx.CollectRows(rows, scanOnboardingMember)
	if err != nil {
		return nil, fmt.Errorf("list onboarding members: %w", err)
	}
	out := make(map[string]onboarding.Member, len(list))
	for _, m := range list {
		out[m.DiscordUserID] = m
	}
	return out, nil
}

// Member reads one person. Somebody who did nothing yet is an empty member, not an error.
func (r *OnboardingRepository) Member(ctx context.Context, guildRowID int64, discordUserID string) (onboarding.Member, error) {
	rows, err := r.pool.Query(ctx, onboardingMembersSQL+` WHERE COALESCE(m.discord_user_id,l.discord_user_id)=$2`, guildRowID, discordUserID)
	if err != nil {
		return onboarding.Member{}, fmt.Errorf("onboarding member: %w", err)
	}
	m, err := pgx.CollectExactlyOneRow(rows, scanOnboardingMember)
	if errors.Is(err, pgx.ErrNoRows) {
		return onboarding.Member{DiscordUserID: discordUserID, Answers: map[string][]string{}}, nil
	}
	if err != nil {
		return m, fmt.Errorf("onboarding member: %w", err)
	}
	return m, nil
}

// AcceptRules records the first acceptance, with a fingerprint of the rules panel as it was then.
func (r *OnboardingRepository) AcceptRules(ctx context.Context, guildRowID int64, discordUserID string) error {
	return r.exec(ctx, "accept rules", `INSERT INTO onboarding_members(guild_id,discord_user_id,rules_accepted_at,rules_version)
VALUES($1,$2,NOW(),COALESCE((SELECT md5(p.content::text) FROM installation_info_panels p JOIN installations i ON i.id=p.installation_id
 JOIN discord_guild_connections c ON c.id=i.discord_guild_connection_id WHERE c.guild_id=$1 AND p.panel_key='server_rules' AND p.enabled ORDER BY i.id LIMIT 1),''))
ON CONFLICT (guild_id,discord_user_id) DO UPDATE SET rules_accepted_at=NOW(), rules_version=EXCLUDED.rules_version, retry_at=NULL, updated_at=NOW()
WHERE onboarding_members.rules_accepted_at IS NULL`, guildRowID, discordUserID)
}

// Confirm records the Discord check. It does nothing before the rules were accepted.
func (r *OnboardingRepository) Confirm(ctx context.Context, guildRowID int64, discordUserID string) error {
	return r.exec(ctx, "confirm member", `UPDATE onboarding_members SET confirmed_at=NOW(), retry_at=NULL, updated_at=NOW()
WHERE guild_id=$1 AND discord_user_id=$2 AND rules_accepted_at IS NOT NULL AND confirmed_at IS NULL`, guildRowID, discordUserID)
}

// Answer stores one checked answer (onboarding.Accept). It does nothing before the Discord check.
func (r *OnboardingRepository) Answer(ctx context.Context, guildRowID int64, discordUserID, key string, values []string) error {
	raw, err := json.Marshal(map[string][]string{key: values})
	if err != nil {
		return err
	}
	return r.exec(ctx, "store answer", `UPDATE onboarding_members SET answers=answers||$3::jsonb,
 answered_at=CASE WHEN (answers||$3::jsonb) ?& $4::text[] THEN COALESCE(answered_at,NOW()) ELSE answered_at END, retry_at=NULL, updated_at=NOW()
WHERE guild_id=$1 AND discord_user_id=$2 AND confirmed_at IS NOT NULL`, guildRowID, discordUserID, string(raw), onboarding.Keys())
}

// Due are the members to look at now: first those whose role should change, then those not checked
// for recheck. A link that just completed or ended makes its member due at once.
func (r *OnboardingRepository) Due(ctx context.Context, guildRowID int64, recheck time.Duration, limit int) ([]string, error) {
	rows, err := r.pool.Query(ctx, `SELECT discord_user_id FROM (
 SELECT m.discord_user_id, m.checked_at, m.granted AND l.discord_user_id IS NULL AS take,
  m.rules_accepted_at IS NOT NULL AND m.confirmed_at IS NOT NULL AND m.answered_at IS NOT NULL AND l.discord_user_id IS NOT NULL AS finished, m.granted
 FROM onboarding_members m LEFT JOIN player_links l ON l.guild_id=m.guild_id AND l.discord_user_id=m.discord_user_id AND l.status='VERIFIED'
 WHERE m.guild_id=$1 AND (m.retry_at IS NULL OR m.retry_at<=NOW())) x
WHERE take OR (finished AND (NOT granted OR checked_at IS NULL OR checked_at < NOW()-make_interval(secs => $2)))
ORDER BY (take OR NOT granted) DESC, checked_at NULLS FIRST, discord_user_id LIMIT $3`, guildRowID, recheck.Seconds(), limit)
	if err != nil {
		return nil, fmt.Errorf("onboarding due: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Checked records that Discord and the member's state agree.
func (r *OnboardingRepository) Checked(ctx context.Context, guildRowID int64, discordUserID string, granted bool) error {
	return r.exec(ctx, "record check", `UPDATE onboarding_members SET granted=$3, checked_at=NOW(), retry_at=NULL, last_error='', updated_at=NOW() WHERE guild_id=$1 AND discord_user_id=$2`, guildRowID, discordUserID, granted)
}

// Later records a try that did not work. What the member has stays as it is.
func (r *OnboardingRepository) Later(ctx context.Context, guildRowID int64, discordUserID, reason string, after time.Duration) error {
	return r.exec(ctx, "record retry", `UPDATE onboarding_members SET checked_at=NOW(), retry_at=NOW()+make_interval(secs => $4), last_error=LEFT($3,300), updated_at=NOW() WHERE guild_id=$1 AND discord_user_id=$2`, guildRowID, discordUserID, reason, after.Seconds())
}

// ForgetAnswers removes a person's answers everywhere. The rest of the row stays: without it
// Champion would no longer know to take back a role it gave.
func (r *OnboardingRepository) ForgetAnswers(ctx context.Context, discordUserID string) error {
	return r.exec(ctx, "forget answers", `UPDATE onboarding_members SET answers='{}'::jsonb, answered_at=NULL, updated_at=NOW() WHERE discord_user_id=$1`, discordUserID)
}

// PanelChannels are the channels of the community's posted information panels, by panel.
func (r *OnboardingRepository) PanelChannels(ctx context.Context, guildRowID int64) (map[string]string, error) {
	rows, err := r.pool.Query(ctx, `SELECT p.panel_key, p.channel_id FROM installation_info_panels p JOIN installations i ON i.id=p.installation_id
JOIN discord_guild_connections c ON c.id=i.discord_guild_connection_id WHERE c.guild_id=$1 AND p.enabled ORDER BY i.id DESC`, guildRowID)
	if err != nil {
		return nil, fmt.Errorf("onboarding panels: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var key, channel string
		if err := rows.Scan(&key, &channel); err != nil {
			return nil, err
		}
		out[key] = channel
	}
	return out, rows.Err()
}

func (r *OnboardingRepository) exec(ctx context.Context, what, sql string, args ...any) error {
	if _, err := r.pool.Exec(ctx, sql, args...); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}
