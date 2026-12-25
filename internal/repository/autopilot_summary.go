package repository

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yourname/dayz-killfeed/internal/autopilot"
)

// Read-only facts for the Autopilot overview, briefing, simulation and suggestions. Every query
// is bounded, scoped to one server (and its guild, for tables keyed that way) and aggregates in
// SQL: there is no per-player loop. Each metric reports whether it was measured.

// AutopilotIncident is an open platform incident of one installation.
type AutopilotIncident struct {
	Kind       string
	DetectedAt time.Time
}

// OpenIncidents lists the open incidents of one installation only.
func (r *AutopilotRepository) OpenIncidents(ctx context.Context, installationID int64) ([]AutopilotIncident, error) {
	rows, err := r.pool.Query(ctx, `SELECT kind,detected_at FROM platform_incidents WHERE installation_id=$1 AND status='OPEN' ORDER BY id LIMIT 20`, installationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AutopilotIncident
	for rows.Next() {
		var i AutopilotIncident
		if err := rows.Scan(&i.Kind, &i.DetectedAt); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// AutopilotDay is what stored rows say about one server between two instants.
type AutopilotDay struct {
	Kills        autopilot.Metric
	LongestKillM autopilot.Metric
	TopKiller    string
	TopKillerN   int64
	Peak         autopilot.Metric
	// HoursMeasured is how many hours of the period have an activity row.
	HoursMeasured int
	Active        autopilot.Metric
	New           autopilot.Metric
	Factions      []autopilot.Standing
	Events        []string
	RewardsKnown  bool
	RewardCredits int64
	RewardCount   int64
}

// DaySummary reads one server's period [from, to). A failed part leaves its metric unmeasured
// and the rest intact; the error returned is the first one met, for logging.
func (r *AutopilotRepository) DaySummary(ctx context.Context, guildID, serverID int64, from, to time.Time) (AutopilotDay, error) {
	var d AutopilotDay
	var first error
	note := func(err error) bool {
		if err != nil && first == nil {
			first = err
		}
		return err == nil
	}
	const pvp = `guild_id=$1 AND server_id=$2 AND killer_player_id IS NOT NULL AND victim_player_id IS NOT NULL AND killer_player_id<>victim_player_id
 AND COALESCE(event_time,created_at)>=$3 AND COALESCE(event_time,created_at)<$4`

	var kills int64
	var longest float64
	if note(r.pool.QueryRow(ctx, `SELECT COUNT(*),COALESCE(MAX(distance),0) FROM kills WHERE `+pvp, guildID, serverID, from, to).Scan(&kills, &longest)) {
		d.Kills, d.LongestKillM = autopilot.Measured(kills), autopilot.Measured(int64(longest))
	}
	if kills > 0 {
		note(ignoreNoRows(r.pool.QueryRow(ctx, `SELECT p.display_name,COUNT(*) FROM kills k JOIN players p ON p.id=k.killer_player_id
WHERE k.guild_id=$1 AND k.server_id=$2 AND k.killer_player_id IS NOT NULL AND k.victim_player_id IS NOT NULL AND k.killer_player_id<>k.victim_player_id
 AND COALESCE(k.event_time,k.created_at)>=$3 AND COALESCE(k.event_time,k.created_at)<$4
GROUP BY p.id,p.display_name ORDER BY COUNT(*) DESC,p.id LIMIT 1`, guildID, serverID, from, to).Scan(&d.TopKiller, &d.TopKillerN)))
	}

	var peak *int64
	if note(r.pool.QueryRow(ctx, `SELECT MAX(peak_players),COUNT(*) FROM server_hourly_activity WHERE server_id=$1 AND hour>=$2 AND hour<$3 AND samples>0`,
		serverID, from, to).Scan(&peak, &d.HoursMeasured)) && peak != nil {
		d.Peak = autopilot.Measured(*peak) // no row for an hour means not observed, so no row at all means not measured
	}

	// player_daily_activity is kept by UTC day; the days the period touches are reported.
	var active, fresh int64
	var rowsSeen int64
	if note(r.pool.QueryRow(ctx, `
WITH firsts AS (SELECT player_id,MIN(day) AS first_day FROM player_daily_activity WHERE server_id=$1 GROUP BY player_id)
SELECT COUNT(DISTINCT a.player_id),COUNT(DISTINCT a.player_id) FILTER (WHERE f.first_day=a.day),COUNT(*)
FROM player_daily_activity a JOIN firsts f ON f.player_id=a.player_id
WHERE a.server_id=$1 AND a.day>=($2::timestamptz AT TIME ZONE 'UTC')::date AND a.day<=(($3::timestamptz - interval '1 second') AT TIME ZONE 'UTC')::date`,
		serverID, from, to).Scan(&active, &fresh, &rowsSeen)) && (rowsSeen > 0 || d.HoursMeasured > 0) {
		d.Active, d.New = autopilot.Measured(active), autopilot.Measured(fresh)
	}

	rows, err := r.pool.Query(ctx, `SELECT f.name,COUNT(*) FROM kills k JOIN hub_factions f ON f.id=k.killer_hub_faction_id AND f.game_server_id=$2
WHERE k.guild_id=$1 AND k.server_id=$2 AND k.killer_player_id IS NOT NULL AND k.victim_player_id IS NOT NULL AND k.killer_player_id<>k.victim_player_id
 AND COALESCE(k.event_time,k.created_at)>=$3 AND COALESCE(k.event_time,k.created_at)<$4
GROUP BY f.id,f.name ORDER BY COUNT(*) DESC,f.id LIMIT 5`, guildID, serverID, from, to)
	if note(err) {
		for rows.Next() {
			var s autopilot.Standing
			if note(rows.Scan(&s.Name, &s.Value)) {
				d.Factions = append(d.Factions, s)
			}
		}
		rows.Close()
	}

	// Events are guild-wide; the ones that ended in the period are listed by name.
	rows, err = r.pool.Query(ctx, `SELECT name FROM competitive_events WHERE guild_id=$1 AND status='ENDED'
 AND ends_at>=$2 AND ends_at<$3 ORDER BY ends_at LIMIT 10`, guildID, from, to)
	if note(err) {
		for rows.Next() {
			var name string
			if note(rows.Scan(&name)) {
				d.Events = append(d.Events, name)
			}
		}
		rows.Close()
	}

	// Credits the existing reward rules already wrote to the ledger. Read only.
	if note(r.pool.QueryRow(ctx, `SELECT COALESCE(SUM(amount),0),COUNT(*) FROM point_transactions
WHERE guild_id=$1 AND server_id=$2 AND amount>0 AND created_at>=$3 AND created_at<$4
 AND (reason_type='SYSTEM_REWARD' OR reason_type LIKE 'EVENT\_%\_PLACE')`, guildID, serverID, from, to).Scan(&d.RewardCredits, &d.RewardCount)) {
		d.RewardsKnown = true
	}
	return d, first
}

// AutopilotHour is one recorded hour of one server.
type AutopilotHour struct {
	Hour time.Time
	Peak int
}

// HourlyPeaks returns the recorded hours of one server in [from, to), oldest first. Hours with
// no recording are absent, not zero.
func (r *AutopilotRepository) HourlyPeaks(ctx context.Context, serverID int64, from, to time.Time) ([]AutopilotHour, error) {
	rows, err := r.pool.Query(ctx, `SELECT hour,peak_players FROM server_hourly_activity WHERE server_id=$1 AND hour>=$2 AND hour<$3 AND samples>0 ORDER BY hour LIMIT 1000`, serverID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AutopilotHour
	for rows.Next() {
		var h AutopilotHour
		if err := rows.Scan(&h.Hour, &h.Peak); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// FactionKillsSince counts kills per faction on one server since an instant.
func (r *AutopilotRepository) FactionKillsSince(ctx context.Context, guildID, serverID int64, since time.Time) ([]autopilot.Standing, error) {
	rows, err := r.pool.Query(ctx, `SELECT f.name,COUNT(*) FROM kills k JOIN hub_factions f ON f.id=k.killer_hub_faction_id AND f.game_server_id=$2
WHERE k.guild_id=$1 AND k.server_id=$2 AND k.killer_player_id IS NOT NULL AND k.victim_player_id IS NOT NULL AND k.killer_player_id<>k.victim_player_id
 AND COALESCE(k.event_time,k.created_at)>=$3 GROUP BY f.id,f.name ORDER BY COUNT(*) DESC,f.id LIMIT 20`, guildID, serverID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []autopilot.Standing
	for rows.Next() {
		var s autopilot.Standing
		if err := rows.Scan(&s.Name, &s.Value); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// AutopilotEventRef is an event created for an Autopilot business key, found by its creator mark.
type AutopilotEventRef struct {
	ID          int64
	TemplateKey string
	Prizes      [3]int
	StartsAt    *time.Time
	EndsAt      *time.Time
	Status      string
}

// EventByCreator finds the event a creator mark made in one guild; nil when there is none.
// Autopilot marks the events it creates with its business key, so an uncertain creation can be
// reconciled against what the event service actually holds.
func (r *AutopilotRepository) EventByCreator(ctx context.Context, guildID int64, createdBy string) (*AutopilotEventRef, error) {
	var e AutopilotEventRef
	err := r.pool.QueryRow(ctx, `SELECT id,COALESCE(template_key,''),winner_points,second_place_points,third_place_points,starts_at,ends_at,status
FROM competitive_events WHERE guild_id=$1 AND created_by_discord_user_id=$2 ORDER BY id LIMIT 1`, guildID, createdBy).
		Scan(&e.ID, &e.TemplateKey, &e.Prizes[0], &e.Prizes[1], &e.Prizes[2], &e.StartsAt, &e.EndsAt, &e.Status)
	if err != nil {
		if ignoreNoRows(err) == nil {
			return nil, nil
		}
		return nil, err
	}
	return &e, nil
}

// EventCreator returns the creator mark of one event of one guild; "" when there is no such event.
func (r *AutopilotRepository) EventCreator(ctx context.Context, guildID, eventID int64) (string, error) {
	var by string
	err := r.pool.QueryRow(ctx, `SELECT COALESCE(created_by_discord_user_id,'') FROM competitive_events WHERE guild_id=$1 AND id=$2`, guildID, eventID).Scan(&by)
	return by, ignoreNoRows(err)
}

func ignoreNoRows(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

// ProposalByKey returns the proposal for one logical effect; nil when it was never proposed.
func (r *AutopilotRepository) ProposalByKey(ctx context.Context, installationID int64, action, businessKey string) (*AutopilotProposal, error) {
	p, err := scanProposal(r.pool.QueryRow(ctx, `SELECT `+autopilotProposalCols+` FROM autopilot_proposals WHERE installation_id=$1 AND action=$2 AND business_key=$3`,
		installationID, action, businessKey))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// CloseProposal ends a proposal that can no longer run (approved but its time passed, or its
// settings changed). It only moves a row that is still open or approved.
func (r *AutopilotRepository) CloseProposal(ctx context.Context, installationID, proposalID int64, status, reason string, now time.Time) error {
	_, err := r.pool.Exec(ctx, `UPDATE autopilot_proposals SET status=$3,decision_reason=$4,decided_at=COALESCE(decided_at,$5)
WHERE id=$1 AND installation_id=$2 AND status IN ('PROPOSED','APPROVED')`, proposalID, installationID, status, reason, now)
	return err
}

// EndRetry gives up on a queued retry whose time has passed.
func (r *AutopilotRepository) EndRetry(ctx context.Context, installationID int64, action, businessKey, detail string, now time.Time) error {
	_, err := r.pool.Exec(ctx, `UPDATE autopilot_effects SET status='FAILED',detail=$4,next_attempt_at=NULL,updated_at=$5
WHERE installation_id=$1 AND action=$2 AND business_key=$3 AND status='RETRY'`, installationID, action, businessKey, detail, now)
	return err
}

// Counts are the totals the overview reports for one installation.
type AutopilotCounts struct {
	OpenProposals int `json:"openProposals"`
	Review        int `json:"review"`
	Failed24h     int `json:"failed24h"`
	Done24h       int `json:"done24h"`
}

// Counts reads the totals in one query.
func (r *AutopilotRepository) Counts(ctx context.Context, installationID int64, now time.Time) (AutopilotCounts, error) {
	var c AutopilotCounts
	err := r.pool.QueryRow(ctx, `SELECT
 (SELECT COUNT(*) FROM autopilot_proposals WHERE installation_id=$1 AND status='PROPOSED' AND expires_at>$2),
 (SELECT COUNT(*) FROM autopilot_effects WHERE installation_id=$1 AND status='REVIEW'),
 (SELECT COUNT(*) FROM autopilot_effects WHERE installation_id=$1 AND status='FAILED' AND updated_at>$2::timestamptz - interval '24 hours'),
 (SELECT COUNT(*) FROM autopilot_effects WHERE installation_id=$1 AND status='DONE' AND updated_at>$2::timestamptz - interval '24 hours')`,
		installationID, now).Scan(&c.OpenProposals, &c.Review, &c.Failed24h, &c.Done24h)
	return c, err
}
