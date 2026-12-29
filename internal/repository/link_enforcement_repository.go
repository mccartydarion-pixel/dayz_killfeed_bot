package repository

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Account-linking enforcement (docs/LINK_ENFORCEMENT.md). The rules that decide about a player live
// in the SQL here, so they are judged on one consistent state; the calls to Nitrado live in
// internal/app/link_enforcement.go.

const (
	LinkEnforceOff     = "OFF"
	LinkEnforceWatch   = "WATCH"
	LinkEnforceEnforce = "ENFORCE"

	LinkBanWatched   = "WATCHED"   // watch-only: would have been banned
	LinkBanPending   = "PENDING"   // decided; not confirmed on Nitrado's list
	LinkBanActive    = "ACTIVE"    // confirmed on Nitrado's list
	LinkBanEnded     = "ENDED"     // confirmed off the list, or left there for a staff ban
	LinkBanCancelled = "CANCELLED" // called off before it took effect
	LinkBanSkipped   = "SKIPPED"   // not made: see outcome
	LinkBanFailed    = "FAILED"    // given up, confirmed off the list

	// LinkEvidenceGap is the longest stretch between two sightings that still counts as playing.
	// The log lists everyone every 5 minutes; one missing or broken list may be bridged.
	LinkEvidenceGap = 12 * time.Minute
	// LinkEvidenceFresh is how old the last sighting may be for an automatic ban.
	LinkEvidenceFresh = 15 * time.Minute
)

type LinkEnforcementSettings struct {
	ServerID       int64
	InstallationID int64
	Mode           string
	GraceMinutes   int
	BanMinutes     int
	RepeatMinutes  int
	InviteURL      string
	BanReason      string
	NotifyBans     bool
	NotifyLifts    bool
	BanCheckAt     *time.Time
	LastEvidenceAt *time.Time
}

// LinkBan is one row of link_enforcement_bans with what the worker needs around it.
type LinkBan struct {
	ID             int64
	ServerID       int64
	GuildID        int64
	InstallationID int64
	PlayerID       int64
	PlayerName     string
	Status         string
	Manual         bool
	Actor          string
	Reason         string
	CountedSeconds int64
	BanMinutes     int
	CreatedAt      time.Time
	WriteStartedAt *time.Time
	AppliedAt      *time.Time
	ExpiresAt      *time.Time
	SeenPlayingAt  *time.Time
	EndedAt        *time.Time
	Outcome        string
	Attempts       int
}

// LinkPlayer is one player on the dashboard list.
type LinkPlayer struct {
	PlayerID       int64
	Name           string
	Linked         bool
	Exempt         bool
	Online         bool
	Hold           string // "", REVIEW or CHECK
	CountedSeconds int64
	DueSeconds     int64
	FirstSeenAt    *time.Time
	LastEvidenceAt time.Time
	BanStatus      string
	BanExpiresAt   *time.Time
}

type LinkEnforcementRepository struct{ pool *pgxpool.Pool }

func NewLinkEnforcementRepository(pool *pgxpool.Pool) *LinkEnforcementRepository {
	return &LinkEnforcementRepository{pool: pool}
}

// linkedSQL: p.guild_id / p.id is linked now. player_links is the only record of that.
const linkedSQL = `EXISTS(SELECT 1 FROM player_links l WHERE l.guild_id=p.guild_id AND l.player_id=p.id AND l.status='VERIFIED')`

// linkHoldSQL names why a player is not to be banned now: they asked staff to link them, or an
// in-game check is running or may still pass on a late log line. $NOW is the statement's clock.
const linkHoldSQL = `CASE
 WHEN EXISTS(SELECT 1 FROM identity_reviews v WHERE v.guild_id=p.guild_id AND v.player_id=p.id AND v.status='OPEN') THEN 'REVIEW'
 WHEN EXISTS(SELECT 1 FROM identity_challenges c WHERE c.guild_id=p.guild_id AND c.player_id=p.id AND c.status='OPEN' AND c.expires_at + INTERVAL '60 minutes' > $1::timestamptz) THEN 'CHECK'
 WHEN EXISTS(SELECT 1 FROM link_verifications x WHERE x.guild_id=p.guild_id AND x.player_id=p.id AND x.status='PENDING' AND x.expires_at > $1::timestamptz) THEN 'CHECK'
 ELSE '' END`

// --- settings -----------------------------------------------------------------------------------------

const linkSettingsCols = `server_id, installation_id, mode, grace_minutes, ban_minutes, repeat_minutes, invite_url, ban_reason, notify_bans, notify_lifts, ban_check_at, last_evidence_at`

func scanLinkSettings(row pgx.Row) (*LinkEnforcementSettings, error) {
	var s LinkEnforcementSettings
	err := row.Scan(&s.ServerID, &s.InstallationID, &s.Mode, &s.GraceMinutes, &s.BanMinutes, &s.RepeatMinutes, &s.InviteURL, &s.BanReason, &s.NotifyBans, &s.NotifyLifts, &s.BanCheckAt, &s.LastEvidenceAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &s, err
}

// Settings returns the server's settings, or nil when the feature was never set up there.
func (r *LinkEnforcementRepository) Settings(ctx context.Context, serverID int64) (*LinkEnforcementSettings, error) {
	return scanLinkSettings(r.pool.QueryRow(ctx, `SELECT `+linkSettingsCols+` FROM link_enforcement_settings WHERE server_id=$1`, serverID))
}

// SaveSettings stores the settings. checkedBy, when not empty, records that this person confirmed
// the ban check; an earlier confirmation is kept.
func (r *LinkEnforcementRepository) SaveSettings(ctx context.Context, s LinkEnforcementSettings, checkedBy string) error {
	_, err := r.pool.Exec(ctx, `
INSERT INTO link_enforcement_settings(server_id,installation_id,mode,grace_minutes,ban_minutes,repeat_minutes,invite_url,ban_reason,notify_bans,notify_lifts,ban_check_at,ban_check_by)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,CASE WHEN $11<>'' THEN NOW() ELSE (SELECT ban_check_at FROM link_enforcement_settings WHERE server_id=$1) END,$11)
ON CONFLICT(server_id) DO UPDATE SET installation_id=EXCLUDED.installation_id, mode=EXCLUDED.mode, grace_minutes=EXCLUDED.grace_minutes,
 ban_minutes=EXCLUDED.ban_minutes, repeat_minutes=EXCLUDED.repeat_minutes, invite_url=EXCLUDED.invite_url, ban_reason=EXCLUDED.ban_reason,
 notify_bans=EXCLUDED.notify_bans, notify_lifts=EXCLUDED.notify_lifts,
 ban_check_at=COALESCE(link_enforcement_settings.ban_check_at, EXCLUDED.ban_check_at),
 ban_check_by=CASE WHEN link_enforcement_settings.ban_check_at IS NULL THEN EXCLUDED.ban_check_by ELSE link_enforcement_settings.ban_check_by END,
 updated_at=NOW()`, s.ServerID, s.InstallationID, s.Mode, s.GraceMinutes, s.BanMinutes, s.RepeatMinutes, s.InviteURL, s.BanReason, s.NotifyBans, s.NotifyLifts, checkedBy)
	return err
}

// Running lists the settings of every server where the feature is not off.
func (r *LinkEnforcementRepository) Running(ctx context.Context) ([]LinkEnforcementSettings, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+linkSettingsCols+` FROM link_enforcement_settings WHERE mode<>'OFF' ORDER BY server_id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (LinkEnforcementSettings, error) {
		s, err := scanLinkSettings(row)
		if err != nil {
			return LinkEnforcementSettings{}, err
		}
		return *s, nil
	})
}

// --- counting time --------------------------------------------------------------------------------------

// Record adds proven gameplay time. joined starts a session, so it adds nothing itself; a sighting
// adds the time since the one before it, when that is at most LinkEvidenceGap. A sighting that is
// not newer than the last one changes nothing, so a repeated or late line can't count twice. Time
// while the player is linked is not counted.
func (r *LinkEnforcementRepository) Record(ctx context.Context, guildID, serverID int64, dayzIDs []string, at time.Time, joined, left bool) error {
	_, err := r.pool.Exec(ctx, `
INSERT INTO link_enforcement_players AS e (server_id, player_id, session_open, last_evidence_at, linked_seen)
SELECT $2, p.id, NOT $6::bool, $4, `+linkedSQL+` FROM players p WHERE p.guild_id=$1 AND p.dayz_player_id = ANY($3::text[]) ORDER BY p.id
ON CONFLICT (server_id, player_id) DO UPDATE SET
 counted_seconds = e.counted_seconds + CASE WHEN e.session_open AND NOT $5::bool AND NOT EXCLUDED.linked_seen
   AND EXCLUDED.last_evidence_at - e.last_evidence_at <= make_interval(secs => $7) THEN EXTRACT(EPOCH FROM EXCLUDED.last_evidence_at - e.last_evidence_at)::bigint ELSE 0 END,
 session_open = EXCLUDED.session_open, last_evidence_at = EXCLUDED.last_evidence_at, linked_seen = e.linked_seen OR EXCLUDED.linked_seen
WHERE EXCLUDED.last_evidence_at > e.last_evidence_at`, guildID, serverID, dayzIDs, at, joined, left, LinkEvidenceGap.Seconds())
	return err
}

// RecordList takes a complete player list: everyone on it is seen, everyone else has left.
func (r *LinkEnforcementRepository) RecordList(ctx context.Context, guildID, serverID int64, dayzIDs []string, at time.Time) error {
	if err := r.Record(ctx, guildID, serverID, dayzIDs, at, false, false); err != nil {
		return err
	}
	_, err := r.pool.Exec(ctx, `
WITH gone AS (UPDATE link_enforcement_players SET session_open=FALSE WHERE server_id=$1 AND session_open AND last_evidence_at < $2)
UPDATE link_enforcement_settings SET last_evidence_at=GREATEST(COALESCE(last_evidence_at,$2),$2) WHERE server_id=$1`, serverID, at)
	return err
}

// GrantRelinkGrace gives a player whose link ended a new grace period, once. After that the
// repeat time applies, so linking and unlinking is not a way to play on without a link.
func (r *LinkEnforcementRepository) GrantRelinkGrace(ctx context.Context) error {
	_, err := r.pool.Exec(ctx, `
UPDATE link_enforcement_players e SET linked_seen=FALSE, relink_grace_used=TRUE,
 due_seconds = e.counted_seconds + 60 * CASE WHEN e.relink_grace_used THEN s.repeat_minutes ELSE s.grace_minutes END
FROM link_enforcement_settings s, players p WHERE s.server_id=e.server_id AND p.id=e.player_id AND e.linked_seen AND NOT `+linkedSQL)
	return err
}

// --- deciding ------------------------------------------------------------------------------------------

const linkBanSelect = `SELECT b.id, b.server_id, p.guild_id, COALESCE(s.installation_id,0), b.player_id, b.player_name, b.status, b.manual, b.actor, b.reason, b.counted_seconds, b.ban_minutes,
 b.created_at, b.write_started_at, b.applied_at, b.expires_at, b.seen_playing_at, b.ended_at, b.outcome, b.attempts
FROM link_enforcement_bans b JOIN players p ON p.id=b.player_id LEFT JOIN link_enforcement_settings s ON s.server_id=b.server_id `

func scanLinkBan(row pgx.Row) (LinkBan, error) {
	var b LinkBan
	err := row.Scan(&b.ID, &b.ServerID, &b.GuildID, &b.InstallationID, &b.PlayerID, &b.PlayerName, &b.Status, &b.Manual, &b.Actor, &b.Reason, &b.CountedSeconds, &b.BanMinutes,
		&b.CreatedAt, &b.WriteStartedAt, &b.AppliedAt, &b.ExpiresAt, &b.SeenPlayingAt, &b.EndedAt, &b.Outcome, &b.Attempts)
	return b, err
}

func (r *LinkEnforcementRepository) bans(ctx context.Context, where string, args ...any) ([]LinkBan, error) {
	rows, err := r.pool.Query(ctx, linkBanSelect+where, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (LinkBan, error) { return scanLinkBan(row) })
}

// identityLockTx takes the lock every link change of Account Link 2.0 takes, so a player can't
// become linked between the check and the decision.
func identityLockTx(ctx context.Context, tx pgx.Tx, guildID int64) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('champion-identity:' || $1::bigint::text, 0))`, guildID)
	return err
}

// Decide records a decision for every player of the server whose time is up, and returns the new
// rows: WATCHED in watch mode, PENDING when enforcing, SKIPPED when the player can't be banned
// safely. It asks for all of: not linked, no link request or check open, not exempt, seen playing
// within LinkEvidenceFresh, and no ban open.
func (r *LinkEnforcementRepository) Decide(ctx context.Context, guildID int64, s LinkEnforcementSettings, now time.Time, limit int) ([]LinkBan, error) {
	var out []LinkBan
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := identityLockTx(ctx, tx, guildID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
WITH due AS (
 SELECT e.player_id, p.display_name, e.counted_seconds, s.mode, s.ban_minutes, s.repeat_minutes, s.ban_reason,
  (BTRIM(p.display_name)='' OR EXISTS(SELECT 1 FROM players o JOIN link_enforcement_players oe ON oe.player_id=o.id AND oe.server_id=e.server_id
    WHERE o.guild_id=p.guild_id AND o.id<>p.id AND LOWER(o.display_name)=LOWER(p.display_name))) AS unclear
 FROM link_enforcement_players e JOIN link_enforcement_settings s ON s.server_id=e.server_id JOIN players p ON p.id=e.player_id
 WHERE e.server_id=$2 AND p.guild_id=$3 AND s.mode<>'OFF' AND e.session_open AND NOT e.exempt
  AND e.last_evidence_at >= $1::timestamptz - make_interval(secs => $4) AND (e.hold_until IS NULL OR e.hold_until <= $1)
  AND e.counted_seconds >= COALESCE(e.due_seconds, s.grace_minutes*60)
  AND NOT `+linkedSQL+` AND `+linkHoldSQL+` = ''
  AND NOT EXISTS(SELECT 1 FROM link_enforcement_bans b WHERE b.server_id=e.server_id AND b.player_id=e.player_id AND b.status IN ('PENDING','ACTIVE'))
 ORDER BY e.counted_seconds DESC, e.player_id LIMIT $5
), moved AS (
 UPDATE link_enforcement_players e SET hold_until=CASE WHEN due.unclear THEN $1::timestamptz + INTERVAL '60 minutes' ELSE e.hold_until END,
  due_seconds=CASE WHEN due.mode='WATCH' AND NOT due.unclear THEN e.counted_seconds + due.repeat_minutes*60 ELSE e.due_seconds END
 FROM due WHERE e.server_id=$2 AND e.player_id=due.player_id
)
INSERT INTO link_enforcement_bans(server_id,player_id,player_name,status,reason,counted_seconds,ban_minutes,created_at,outcome,ended_at)
SELECT $2, player_id, display_name, CASE WHEN unclear THEN 'SKIPPED' WHEN mode='WATCH' THEN 'WATCHED' ELSE 'PENDING' END, ban_reason, counted_seconds, ban_minutes, $1,
 CASE WHEN unclear THEN 'NAME_UNCLEAR' ELSE '' END, CASE WHEN unclear OR mode='WATCH' THEN $1::timestamptz END
FROM due ON CONFLICT DO NOTHING RETURNING id`, now, s.ServerID, guildID, LinkEvidenceFresh.Seconds(), limit)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil || len(ids) == 0 {
			return err
		}
		rows, err = tx.Query(ctx, linkBanSelect+`WHERE b.id = ANY($1) ORDER BY b.id`, ids)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (LinkBan, error) { return scanLinkBan(row) })
		return err
	})
	return out, err
}

var (
	ErrLinkPlayerLinked   = errors.New("link enforcement: the player is linked")
	ErrLinkPlayerExempt   = errors.New("link enforcement: the player is exempt")
	ErrLinkPlayerUnknown  = errors.New("link enforcement: unknown player")
	ErrLinkBanOpen        = errors.New("link enforcement: a ban is already open")
	ErrLinkNotEnforcing   = errors.New("link enforcement: the server is not enforcing")
	ErrLinkPlayerOnReview = errors.New("link enforcement: the player's link request is open")
)

// StartManual records a ban staff asked for. It skips the time and the sighting, nothing else.
func (r *LinkEnforcementRepository) StartManual(ctx context.Context, guildID, serverID, playerID int64, actor string, now time.Time) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := identityLockTx(ctx, tx, guildID); err != nil {
			return err
		}
		var linked, exempt, open bool
		var hold, mode string
		err := tx.QueryRow(ctx, `SELECT `+linkedSQL+`, `+linkHoldSQL+`, e.exempt, s.mode, EXISTS(SELECT 1 FROM link_enforcement_bans b WHERE b.server_id=e.server_id AND b.player_id=e.player_id AND b.status IN ('PENDING','ACTIVE'))
FROM link_enforcement_players e JOIN link_enforcement_settings s ON s.server_id=e.server_id JOIN players p ON p.id=e.player_id WHERE e.server_id=$2 AND e.player_id=$3 AND p.guild_id=$4 AND BTRIM(p.display_name)<>''`, now, serverID, playerID, guildID).Scan(&linked, &hold, &exempt, &mode, &open)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return ErrLinkPlayerUnknown
		case err != nil:
			return err
		case mode != LinkEnforceEnforce:
			return ErrLinkNotEnforcing
		case linked:
			return ErrLinkPlayerLinked
		case exempt:
			return ErrLinkPlayerExempt
		case hold != "":
			return ErrLinkPlayerOnReview
		case open:
			return ErrLinkBanOpen
		}
		_, err = tx.Exec(ctx, `INSERT INTO link_enforcement_bans(server_id,player_id,player_name,status,manual,actor,reason,counted_seconds,ban_minutes,created_at)
SELECT e.server_id, e.player_id, p.display_name, 'PENDING', TRUE, $3, s.ban_reason, e.counted_seconds, s.ban_minutes, $4
FROM link_enforcement_players e JOIN link_enforcement_settings s ON s.server_id=e.server_id JOIN players p ON p.id=e.player_id WHERE e.server_id=$1 AND e.player_id=$2`, serverID, playerID, actor, now)
		return err
	})
}

// --- carrying a ban out ----------------------------------------------------------------------------------

// Pending lists bans still to be put on Nitrado's list and due for a try.
func (r *LinkEnforcementRepository) Pending(ctx context.Context, now time.Time) ([]LinkBan, error) {
	return r.bans(ctx, `WHERE b.status='PENDING' AND (b.next_attempt_at IS NULL OR b.next_attempt_at<=$1) ORDER BY b.id LIMIT 100`, now)
}

// MayWrite is the last check before Nitrado is asked to add the name. When the ban still stands it
// records that the write begins and returns "". Otherwise it returns why the ban is called off.
func (r *LinkEnforcementRepository) MayWrite(ctx context.Context, b LinkBan, now time.Time) (string, error) {
	why := ""
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := identityLockTx(ctx, tx, b.GuildID); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `SELECT CASE WHEN `+linkedSQL+` THEN 'LINKED' WHEN e.exempt THEN 'EXEMPT' WHEN s.mode<>'ENFORCE' THEN 'SWITCHED_OFF' WHEN b.lift_requested_at IS NOT NULL THEN 'BY_STAFF'
 WHEN `+linkHoldSQL+` <> '' THEN 'LINK_REQUEST' WHEN NOT b.manual AND b.write_started_at IS NULL AND (NOT e.session_open OR e.last_evidence_at < $1::timestamptz - make_interval(secs => $3)) THEN 'LEFT' ELSE '' END
FROM link_enforcement_bans b JOIN players p ON p.id=b.player_id JOIN link_enforcement_players e ON e.server_id=b.server_id AND e.player_id=b.player_id JOIN link_enforcement_settings s ON s.server_id=b.server_id
WHERE b.id=$2 AND b.status='PENDING' FOR UPDATE OF b`, now, b.ID, LinkEvidenceFresh.Seconds()).Scan(&why)
		if errors.Is(err, pgx.ErrNoRows) {
			why = "GONE"
			return nil
		}
		if err != nil || why != "" {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE link_enforcement_bans SET write_started_at=COALESCE(write_started_at,$2) WHERE id=$1`, b.ID, now)
		return err
	})
	return why, err
}

// Applied records that Nitrado's list was read back with the name on it. The ban runs from now.
// Nil when another process recorded it first.
func (r *LinkEnforcementRepository) Applied(ctx context.Context, id int64, now time.Time) (*LinkBan, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE link_enforcement_bans SET status='ACTIVE', applied_at=$2, expires_at=$2::timestamptz + make_interval(mins => ban_minutes), attempts=0, next_attempt_at=NULL WHERE id=$1 AND status='PENDING'`, id, now)
	if err != nil || tag.RowsAffected() == 0 {
		return nil, err
	}
	b, err := scanLinkBan(r.pool.QueryRow(ctx, linkBanSelect+`WHERE b.id=$1`, id))
	return &b, err
}

// Retry schedules the next try of an open ban and returns how many tries have failed.
func (r *LinkEnforcementRepository) Retry(ctx context.Context, id int64, at time.Time) (int, error) {
	var n int
	err := r.pool.QueryRow(ctx, `UPDATE link_enforcement_bans SET attempts=attempts+1, next_attempt_at=$2 WHERE id=$1 RETURNING attempts`, id, at).Scan(&n)
	return n, err
}

// Finish closes an open ban and reports whether this call closed it. The player's next ban is due
// after the repeat time; their total is never reset. After a skipped or failed ban the player is
// not looked at again for an hour. unwritten closes the ban only while nobody has begun to write the
// name to the list: a ban whose write began must be confirmed off the list first.
func (r *LinkEnforcementRepository) Finish(ctx context.Context, id int64, status, outcome string, unwritten bool, now time.Time) (bool, error) {
	tag, err := r.pool.Exec(ctx, `
WITH done AS (UPDATE link_enforcement_bans SET status=$2, outcome=$3, ended_at=$4, next_attempt_at=NULL WHERE id=$1 AND status IN ('PENDING','ACTIVE') AND (NOT $5::bool OR write_started_at IS NULL) RETURNING server_id, player_id),
moved AS (UPDATE link_enforcement_players e SET due_seconds=CASE WHEN $2='ENDED' THEN e.counted_seconds + s.repeat_minutes*60 ELSE e.due_seconds END,
  hold_until=CASE WHEN $2 IN ('SKIPPED','FAILED') THEN $4::timestamptz + INTERVAL '60 minutes' ELSE e.hold_until END
 FROM done, link_enforcement_settings s WHERE e.server_id=done.server_id AND e.player_id=done.player_id AND s.server_id=done.server_id)
SELECT 1 FROM done`, id, status, outcome, now, unwritten)
	return err == nil && tag.RowsAffected() > 0, err
}

// ToLift lists bans to take off Nitrado's list now, each with the reason in Outcome. A ban whose
// feature was switched off is lifted too: nothing stays banned by a feature that no longer runs.
func (r *LinkEnforcementRepository) ToLift(ctx context.Context, now time.Time) ([]LinkBan, error) {
	bans, err := r.bans(ctx, `LEFT JOIN link_enforcement_players e ON e.server_id=b.server_id AND e.player_id=b.player_id
WHERE b.status='ACTIVE' AND (b.next_attempt_at IS NULL OR b.next_attempt_at<=$1)
 AND (b.expires_at<=$1 OR b.lift_requested_at IS NOT NULL OR COALESCE(s.mode,'OFF')<>'ENFORCE' OR COALESCE(e.exempt,FALSE) OR `+linkedSQL+`) ORDER BY b.expires_at LIMIT 200`, now)
	return bans, err
}

// ActiveBans lists every ban on the list, for the switch that is not in the database.
func (r *LinkEnforcementRepository) ActiveBans(ctx context.Context, now time.Time) ([]LinkBan, error) {
	return r.bans(ctx, `WHERE b.status='ACTIVE' AND (b.next_attempt_at IS NULL OR b.next_attempt_at<=$1) ORDER BY b.expires_at LIMIT 500`, now)
}

// OnList returns the temporary bans that are on the server's ban list now, or being written to it.
func (r *LinkEnforcementRepository) OnList(ctx context.Context, serverID int64) ([]LinkBan, error) {
	return r.bans(ctx, `WHERE b.server_id=$1 AND (b.status='ACTIVE' OR (b.status='PENDING' AND b.write_started_at IS NOT NULL)) ORDER BY b.id`, serverID)
}

// LiftReason says why an active ban ends now.
func (r *LinkEnforcementRepository) LiftReason(ctx context.Context, id int64, now time.Time) (string, error) {
	why := ""
	err := r.pool.QueryRow(ctx, `SELECT CASE WHEN `+linkedSQL+` THEN 'LINKED' WHEN b.lift_requested_at IS NOT NULL THEN 'BY_STAFF' WHEN COALESCE(e.exempt,FALSE) THEN 'EXEMPT' WHEN b.expires_at<=$2 THEN 'EXPIRED' ELSE 'SWITCHED_OFF' END
FROM link_enforcement_bans b JOIN players p ON p.id=b.player_id LEFT JOIN link_enforcement_players e ON e.server_id=b.server_id AND e.player_id=b.player_id WHERE b.id=$1`, id, now).Scan(&why)
	return why, err
}

// StaffBanned reports whether staff banned this name through Champion: then the name must stay on
// the list when our ban ends.
func (r *LinkEnforcementRepository) StaffBanned(ctx context.Context, installationID int64, name string) (bool, error) {
	var yes bool
	err := r.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM installation_access_entries WHERE installation_id=$1 AND list_type='BANLIST' AND removed_at IS NULL AND LOWER(identifier)=LOWER($2))`, installationID, name).Scan(&yes)
	return yes, err
}

// LostStaffBans lists bans we took off the list a moment ago whose player staff banned at the same
// time: staff's own request found the name still there, so ours must put it back.
func (r *LinkEnforcementRepository) LostStaffBans(ctx context.Context, now time.Time) ([]LinkBan, error) {
	return r.bans(ctx, `WHERE b.status='ENDED' AND b.outcome<>'KEPT_FOR_STAFF' AND b.ended_at > $1::timestamptz - INTERVAL '10 minutes'
 AND EXISTS(SELECT 1 FROM installation_access_entries a WHERE a.installation_id=s.installation_id AND a.list_type='BANLIST' AND a.removed_at IS NULL AND LOWER(a.identifier)=LOWER(b.player_name))`, now)
}

func (r *LinkEnforcementRepository) MarkKept(ctx context.Context, id int64) error {
	_, err := r.pool.Exec(ctx, `UPDATE link_enforcement_bans SET outcome='KEPT_FOR_STAFF' WHERE id=$1`, id)
	return err
}

// NewlyStillPlaying marks and returns active bans whose player was listed on the server more than
// six minutes after the ban was confirmed: the game server did not act on it.
func (r *LinkEnforcementRepository) NewlyStillPlaying(ctx context.Context) ([]LinkBan, error) {
	rows, err := r.pool.Query(ctx, `UPDATE link_enforcement_bans b SET seen_playing_at=e.last_evidence_at FROM link_enforcement_players e
WHERE e.server_id=b.server_id AND e.player_id=b.player_id AND b.status='ACTIVE' AND b.seen_playing_at IS NULL AND e.session_open AND e.last_evidence_at > b.applied_at + INTERVAL '6 minutes' RETURNING b.id`)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	return r.bans(ctx, `WHERE b.id = ANY($1) ORDER BY b.id`, ids)
}

// ReviewsWaiting claims players whose ban waits for staff to answer their link request for over a
// day, at most once a day each.
func (r *LinkEnforcementRepository) ReviewsWaiting(ctx context.Context, serverID int64, now time.Time) ([]string, error) {
	rows, err := r.pool.Query(ctx, `UPDATE link_enforcement_players e SET review_reminded_at=$2 FROM players p, link_enforcement_settings s
WHERE e.server_id=$1 AND p.id=e.player_id AND s.server_id=e.server_id AND NOT e.exempt AND e.counted_seconds >= COALESCE(e.due_seconds, s.grace_minutes*60)
 AND (e.review_reminded_at IS NULL OR e.review_reminded_at < $2::timestamptz - INTERVAL '24 hours') AND NOT `+linkedSQL+`
 AND EXISTS(SELECT 1 FROM identity_reviews v WHERE v.guild_id=p.guild_id AND v.player_id=p.id AND v.status='OPEN' AND v.created_at < $2::timestamptz - INTERVAL '24 hours')
RETURNING p.display_name`, serverID, now)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// --- staff ----------------------------------------------------------------------------------------------

// RequestLift asks the worker to end the player's open ban; false when there is none.
func (r *LinkEnforcementRepository) RequestLift(ctx context.Context, serverID, playerID int64, now time.Time) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE link_enforcement_bans SET lift_requested_at=COALESCE(lift_requested_at,$3), next_attempt_at=NULL WHERE server_id=$1 AND player_id=$2 AND status IN ('PENDING','ACTIVE')`, serverID, playerID, now)
	return err == nil && tag.RowsAffected() > 0, err
}

// SetExempt marks a player; the worker lifts an open ban of an exempt player.
func (r *LinkEnforcementRepository) SetExempt(ctx context.Context, serverID, playerID int64, exempt bool) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE link_enforcement_players SET exempt=$3 WHERE server_id=$1 AND player_id=$2`, serverID, playerID, exempt)
	return err == nil && tag.RowsAffected() > 0, err
}

// ResetTime gives a player the full grace period again.
func (r *LinkEnforcementRepository) ResetTime(ctx context.Context, serverID, playerID int64) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE link_enforcement_players SET counted_seconds=0, due_seconds=NULL, hold_until=NULL WHERE server_id=$1 AND player_id=$2`, serverID, playerID)
	return err == nil && tag.RowsAffected() > 0, err
}

// Players lists tracked players, those closest to a ban first; linked players come last.
func (r *LinkEnforcementRepository) Players(ctx context.Context, serverID int64, search string, now time.Time, limit int) ([]LinkPlayer, error) {
	rows, err := r.pool.Query(ctx, `
SELECT e.player_id, p.display_name, `+linkedSQL+` AS linked, e.exempt, e.session_open AND e.last_evidence_at >= $1::timestamptz - make_interval(secs => $5), `+linkHoldSQL+`,
 e.counted_seconds, COALESCE(e.due_seconds, s.grace_minutes*60), a.first_seen_at, e.last_evidence_at, COALESCE(b.status,''), b.expires_at
FROM link_enforcement_players e JOIN link_enforcement_settings s ON s.server_id=e.server_id JOIN players p ON p.id=e.player_id
LEFT JOIN player_server_activity a ON a.guild_id=p.guild_id AND a.server_id=e.server_id AND a.player_id=e.player_id
LEFT JOIN link_enforcement_bans b ON b.server_id=e.server_id AND b.player_id=e.player_id AND b.status IN ('PENDING','ACTIVE')
WHERE e.server_id=$2 AND ($3='' OR STRPOS(LOWER(p.display_name), LOWER($3))>0)
ORDER BY (b.status IS NULL), linked, e.exempt, COALESCE(e.due_seconds, s.grace_minutes*60)-e.counted_seconds, e.last_evidence_at DESC LIMIT $4`, now, serverID, search, limit, LinkEvidenceFresh.Seconds())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (LinkPlayer, error) {
		var p LinkPlayer
		err := row.Scan(&p.PlayerID, &p.Name, &p.Linked, &p.Exempt, &p.Online, &p.Hold, &p.CountedSeconds, &p.DueSeconds, &p.FirstSeenAt, &p.LastEvidenceAt, &p.BanStatus, &p.BanExpiresAt)
		return p, err
	})
}

// History lists the server's decisions, newest first.
func (r *LinkEnforcementRepository) History(ctx context.Context, serverID int64, limit int) ([]LinkBan, error) {
	return r.bans(ctx, `WHERE b.server_id=$1 ORDER BY b.created_at DESC, b.id DESC LIMIT $2`, serverID, limit)
}
