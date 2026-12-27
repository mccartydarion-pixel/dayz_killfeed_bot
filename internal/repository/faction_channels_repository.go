package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yourname/dayz-killfeed/internal/factionhub"
)

// What the official faction and recruitment channels store beyond the Faction Hub itself
// (docs/CHANNEL_MODULES.md). It is part of FactionHubRepository, so a registration approved here
// or an invitation accepted here goes through the same creation and membership code as the
// website, with the same locks and rules.

var (
	ErrRequestOpen   = errors.New("you already have a request waiting")
	ErrRequestClosed = errors.New("this request was already handled")
	ErrTooManyOpen   = errors.New("too many requests waiting")
)

// FactionChannelSettings are an installation's choices for the faction channels.
type FactionChannelSettings struct {
	RegistrationApproval bool   `json:"registrationApproval"`
	RankingMetric        string `json:"rankingMetric"`
}

func (r *FactionHubRepository) ChannelSettings(ctx context.Context, installationID int64) (FactionChannelSettings, error) {
	s := FactionChannelSettings{RankingMetric: "KILLS"}
	err := r.pool.QueryRow(ctx, `SELECT registration_approval,ranking_metric FROM installation_faction_settings WHERE installation_id=$1`, installationID).Scan(&s.RegistrationApproval, &s.RankingMetric)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, nil
	}
	return s, err
}

func (r *FactionHubRepository) SaveChannelSettings(ctx context.Context, organizationID, installationID int64, s FactionChannelSettings) error {
	tag, err := r.pool.Exec(ctx, `INSERT INTO installation_faction_settings(installation_id,registration_approval,ranking_metric) SELECT id,$3,$4 FROM installations WHERE organization_id=$1 AND id=$2
ON CONFLICT (installation_id) DO UPDATE SET registration_approval=EXCLUDED.registration_approval,ranking_metric=EXCLUDED.ranking_metric,updated_at=NOW()`, organizationID, installationID, s.RegistrationApproval, s.RankingMetric)
	if err == nil && tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return err
}

// --- registration requests ------------------------------------------------------------------

type RegistrationRequest struct {
	ID             int64
	OrganizationID int64
	InstallationID int64
	User           HubUser
	Input          HubFactionInput
	Status         string
	CreatedAt      time.Time
}

const registrationCols = `r.id,r.organization_id,r.installation_id,u.id,u.discord_user_id,u.discord_username,COALESCE(u.discord_global_name,''),r.name,r.tag,r.description,r.recruitment_status,r.status,r.created_at`

func scanRegistration(row pgx.Row) (RegistrationRequest, error) {
	var q RegistrationRequest
	err := row.Scan(&q.ID, &q.OrganizationID, &q.InstallationID, &q.User.ID, &q.User.DiscordUserID, &q.User.Username, &q.User.GlobalName, &q.Input.Name, &q.Input.Tag, &q.Input.Description, &q.Input.RecruitmentStatus, &q.Status, &q.CreatedAt)
	return q, err
}

// RequestRegistration stores a registration for staff to review. The name and tag must be free
// among factions and among other waiting requests.
func (r *FactionHubRepository) RequestRegistration(ctx context.Context, organizationID, installationID, userID int64, in HubFactionInput) (int64, error) {
	var id int64
	err := r.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := hubWritableInstallation(ctx, tx, organizationID, installationID); err != nil {
			return err
		}
		if err := lockHubUser(ctx, tx, installationID, userID); err != nil {
			return err
		}
		if already, err := hubInstallationMembership(ctx, tx, installationID, userID); err != nil {
			return err
		} else if already {
			return factionhub.ErrAlreadyInFaction
		}
		var nameTaken, tagTaken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM hub_factions WHERE installation_id=$1 AND LOWER(name)=LOWER($2)),EXISTS(SELECT 1 FROM hub_factions WHERE installation_id=$1 AND LOWER(tag)=LOWER($3))`, installationID, in.Name, in.Tag).Scan(&nameTaken, &tagTaken); err != nil {
			return err
		}
		if nameTaken {
			return factionhub.ErrNameTaken
		}
		if tagTaken {
			return factionhub.ErrTagTaken
		}
		err := tx.QueryRow(ctx, `INSERT INTO faction_registration_requests(organization_id,installation_id,user_id,name,tag,description,recruitment_status) VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING id`,
			organizationID, installationID, userID, in.Name, in.Tag, in.Description, in.RecruitmentStatus).Scan(&id)
		switch c, _ := hubConstraint(err); c {
		case "uq_faction_registration_user":
			return ErrRequestOpen
		case "uq_faction_registration_name":
			return factionhub.ErrNameTaken
		case "uq_faction_registration_tag":
			return factionhub.ErrTagTaken
		}
		return err
	})
	return id, err
}

// PendingRegistrations lists the waiting registrations, oldest first, with their number.
func (r *FactionHubRepository) PendingRegistrations(ctx context.Context, installationID int64, limit int) ([]RegistrationRequest, int, error) {
	var total int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM faction_registration_requests WHERE installation_id=$1 AND status='PENDING'`, installationID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := r.pool.Query(ctx, `SELECT `+registrationCols+` FROM faction_registration_requests r JOIN app_users u ON u.id=r.user_id WHERE r.installation_id=$1 AND r.status='PENDING' ORDER BY r.id LIMIT $2`, installationID, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []RegistrationRequest
	for rows.Next() {
		q, err := scanRegistration(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, q)
	}
	return out, total, rows.Err()
}

// UserRegistration is the user's waiting request, nil when none.
func (r *FactionHubRepository) UserRegistration(ctx context.Context, installationID, userID int64) (*RegistrationRequest, error) {
	q, err := scanRegistration(r.pool.QueryRow(ctx, `SELECT `+registrationCols+` FROM faction_registration_requests r JOIN app_users u ON u.id=r.user_id WHERE r.installation_id=$1 AND r.user_id=$2 AND r.status='PENDING'`, installationID, userID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &q, err
}

// ReviewRegistration approves (creating the faction with the requester as leader) or rejects a
// waiting request. Two staff members cannot both decide it, and the decision and the faction are one
// transaction: when the faction cannot be created, whatever the reason, the request is still waiting.
func (r *FactionHubRepository) ReviewRegistration(ctx context.Context, organizationID, installationID, requestID int64, approve bool, staffDiscordID string, maxFactions int) (RegistrationRequest, *HubFaction, error) {
	status := "REJECTED"
	if approve {
		status = "APPROVED"
	}
	var q RegistrationRequest
	var f *HubFaction
	err := r.inTx(ctx, func(tx pgx.Tx) error {
		var gameServerID int64
		if approve {
			var userID int64
			err := tx.QueryRow(ctx, `SELECT user_id FROM faction_registration_requests WHERE organization_id=$1 AND installation_id=$2 AND id=$3 AND status='PENDING'`, organizationID, installationID, requestID).Scan(&userID)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrRequestClosed
			}
			if err != nil {
				return err
			}
			// Before the request's own row, which a creation by the same person also ends up locking.
			if gameServerID, err = lockFactionCreate(ctx, tx, organizationID, installationID, userID, maxFactions); err != nil {
				return err
			}
		}
		var err error
		q, err = scanRegistration(tx.QueryRow(ctx, `UPDATE faction_registration_requests r SET status=$4,reviewed_by_discord_user_id=$5,reviewed_at=NOW() FROM app_users u
WHERE u.id=r.user_id AND r.organization_id=$1 AND r.installation_id=$2 AND r.id=$3 AND r.status='PENDING' RETURNING `+registrationCols, organizationID, installationID, requestID, status, staffDiscordID))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrRequestClosed
		}
		if err != nil || !approve {
			return err
		}
		made, err := createFactionLocked(ctx, tx, organizationID, installationID, gameServerID, q.User.ID, q.Input, maxFactions)
		if err != nil {
			return err
		}
		f = &made
		_, err = tx.Exec(ctx, `UPDATE faction_registration_requests SET faction_id=$2 WHERE id=$1`, requestID, made.ID)
		return err
	})
	if err != nil {
		return q, nil, err
	}
	return q, f, nil
}

// WithdrawRegistration takes back the user's own waiting request.
func (r *FactionHubRepository) WithdrawRegistration(ctx context.Context, installationID, userID int64) error {
	tag, err := r.pool.Exec(ctx, `UPDATE faction_registration_requests SET status='WITHDRAWN',reviewed_at=NOW() WHERE installation_id=$1 AND user_id=$2 AND status='PENDING'`, installationID, userID)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrRequestClosed
	}
	return err
}

// --- rosters --------------------------------------------------------------------------------

// RosterMember is one member as the roster shows them.
type RosterMember struct {
	HubMember
	// Online is true only while the game server's own log has confirmed it in the last minutes.
	Online bool
}

// rosterOnlineFresh is how recent the confirmation must be for a member to count as online.
const rosterOnlineFresh = 15 * time.Minute

// Rosters lists the members of the installation's factions, leaders first, by faction id.
func (r *FactionHubRepository) Rosters(ctx context.Context, installationID int64, factionIDs []int64) (map[int64][]RosterMember, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+hubMemberCols+`,
 COALESCE(a.currently_connected AND COALESCE(a.last_observed_at,a.last_seen_at) > NOW()-make_interval(secs => $3),false)
`+hubMemberFrom+`
JOIN hub_factions f ON f.id=m.faction_id
LEFT JOIN player_server_activity a ON a.server_id=f.game_server_id AND a.player_id=m.player_id AND a.guild_id=p.guild_id
WHERE m.installation_id=$1 AND m.faction_id=ANY($2)
ORDER BY m.faction_id, CASE m.role_key WHEN 'LEADER' THEN 0 WHEN 'OFFICER' THEN 1 ELSE 2 END, m.joined_at, m.id`, installationID, factionIDs, rosterOnlineFresh.Seconds())
	if err != nil {
		return nil, fmt.Errorf("rosters: %w", err)
	}
	defer rows.Close()
	out := map[int64][]RosterMember{}
	for rows.Next() {
		var m RosterMember
		if err := rows.Scan(&m.ID, &m.FactionID, &m.User.ID, &m.User.DiscordUserID, &m.User.Username, &m.User.GlobalName, &m.User.Avatar, &m.PlayerID, &m.Gamertag, &m.RoleKey, &m.JoinedAt, &m.Online); err != nil {
			return nil, err
		}
		out[m.FactionID] = append(out[m.FactionID], m)
	}
	return out, rows.Err()
}

// --- rankings ------------------------------------------------------------------------------

// RankChanges stores today's ranking and returns each faction's position on the latest earlier
// day kept (up to a week back), so the panel can show who moved.
func (r *FactionHubRepository) RankChanges(ctx context.Context, installationID int64, metric string, ranks map[int64]int) (map[int64]int, error) {
	raw, err := json.Marshal(ranks)
	if err != nil {
		return nil, err
	}
	// The first ranking of a day is the one later days are compared with.
	if _, err := r.pool.Exec(ctx, `INSERT INTO faction_rank_days(installation_id,metric,day,ranks) VALUES($1,$2,(NOW() AT TIME ZONE 'UTC')::date,$3) ON CONFLICT DO NOTHING`, installationID, metric, raw); err != nil {
		return nil, err
	}
	if _, err := r.pool.Exec(ctx, `DELETE FROM faction_rank_days WHERE installation_id=$1 AND day<(NOW() AT TIME ZONE 'UTC')::date-8`, installationID); err != nil {
		return nil, err
	}
	out := map[int64]int{}
	err = r.pool.QueryRow(ctx, `SELECT ranks FROM faction_rank_days WHERE installation_id=$1 AND metric=$2 AND day<(NOW() AT TIME ZONE 'UTC')::date ORDER BY day DESC LIMIT 1`, installationID, metric).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	return out, json.Unmarshal(raw, &out)
}

// NoteReigning records a new number one. It is a no-op while the same faction stays on top.
func (r *FactionHubRepository) NoteReigning(ctx context.Context, installationID, factionID int64, label string) error {
	_, err := r.pool.Exec(ctx, `INSERT INTO faction_milestones(installation_id,faction_id,faction_label,kind)
SELECT $1,$2,$3,'REACHED_FIRST' WHERE NOT EXISTS (SELECT 1 FROM (SELECT faction_id FROM faction_milestones WHERE installation_id=$1 AND kind='REACHED_FIRST' ORDER BY id DESC LIMIT 1) l WHERE l.faction_id=$2)`, installationID, factionID, label)
	return err
}

// ReigningSince is when the faction reached the top (zero when not recorded).
func (r *FactionHubRepository) ReigningSince(ctx context.Context, installationID, factionID int64) (time.Time, error) {
	var at time.Time
	var id *int64
	err := r.pool.QueryRow(ctx, `SELECT occurred_at,faction_id FROM faction_milestones WHERE installation_id=$1 AND kind='REACHED_FIRST' ORDER BY id DESC LIMIT 1`, installationID).Scan(&at, &id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (id == nil || *id != factionID)) {
		return time.Time{}, nil
	}
	return at, err
}

// --- wars ----------------------------------------------------------------------------------

// InstallationWars lists one server's wars, newest first.
func (r *PostgresWarRepository) InstallationWars(ctx context.Context, installationID int64, statuses []string, limit int) ([]War, error) {
	return r.listWars(ctx, `SELECT `+warColumns+` FROM faction_wars w WHERE w.installation_id=$1 AND w.status=ANY($2) ORDER BY COALESCE(w.ended_at,w.started_at,w.created_at) DESC,w.id DESC LIMIT $3`, installationID, statuses, limit)
}

// --- history -------------------------------------------------------------------------------

// FactionEvent is one line of the history.
type FactionEvent struct {
	Kind    string
	Faction string // "[TAG] Name"
	Other   string // the other faction, a member's name or a zone key, by kind
	Detail  string // a role key, a score or an outcome, by kind
	At      time.Time
}

// History event kinds beyond the Activity* ones.
const (
	HistoryDisbanded    = "DISBANDED"
	HistoryReachedFirst = "REACHED_FIRST"
	HistoryWarStarted   = "WAR_STARTED"
	HistoryWarEnded     = "WAR_ENDED"
	HistoryCaptured     = "TERRITORY_TAKEN"
	HistoryRaid         = "RAID_VERIFIED"
)

const factionHistorySQL = `
SELECT kind,faction,other,detail,at FROM (
 SELECT a.event_type AS kind,'['||f.tag||'] '||f.name AS faction,COALESCE(NULLIF(u.discord_global_name,''),u.discord_username,'') AS other,COALESCE(a.detail,'') AS detail,a.occurred_at AS at,f.id AS fid,0::bigint AS fid2
 FROM hub_faction_activity a JOIN hub_factions f ON f.id=a.faction_id LEFT JOIN app_users u ON u.id=a.subject_user_id
 WHERE a.installation_id=$1 AND a.event_type IN ('FACTION_CREATED','MEMBER_JOINED','MEMBER_LEFT','MEMBER_PROMOTED','MEMBER_DEMOTED','LEADERSHIP_TRANSFERRED')
 UNION ALL SELECT m.kind,m.faction_label,'','',m.occurred_at,COALESCE(m.faction_id,0),0 FROM faction_milestones m WHERE m.installation_id=$1
 UNION ALL SELECT 'WAR_STARTED',w.faction_a_label,w.faction_b_label,'',w.started_at,COALESCE(w.hub_faction_a_id,0),COALESCE(w.hub_faction_b_id,0) FROM faction_wars w WHERE w.installation_id=$1 AND w.started_at IS NOT NULL
 UNION ALL SELECT 'WAR_ENDED',CASE WHEN w.winner_side='B' THEN w.faction_b_label ELSE w.faction_a_label END,CASE WHEN w.winner_side='B' THEN w.faction_a_label ELSE w.faction_b_label END,
   CASE WHEN w.winner_side='B' THEN w.faction_b_score||'-'||w.faction_a_score ELSE w.faction_a_score||'-'||w.faction_b_score END,w.ended_at,COALESCE(w.hub_faction_a_id,0),COALESCE(w.hub_faction_b_id,0)
   FROM faction_wars w WHERE w.installation_id=$1 AND w.status='ENDED' AND w.ended_at IS NOT NULL
 UNION ALL SELECT 'TERRITORY_TAKEN','['||f.tag||'] '||f.name,h.zone_key,COALESCE('['||pf.tag||'] '||pf.name,''),h.since,f.id,COALESCE(pf.id,0)
   FROM territory_holds h JOIN hub_factions f ON f.id=h.faction_id LEFT JOIN hub_factions pf ON pf.id=h.previous_faction_id WHERE f.installation_id=$1
 UNION ALL SELECT 'RAID_VERIFIED',x.attacker_label,x.defender_label,x.outcome,x.raided_on::timestamp AT TIME ZONE 'UTC',COALESCE(x.attacker_faction_id,0),COALESCE(x.defender_faction_id,0) FROM raid_reports x WHERE x.installation_id=$1 AND x.status='VERIFIED'
) e WHERE $2::bigint=0 OR fid=$2 OR fid2=$2
ORDER BY at DESC, kind, faction LIMIT $3 OFFSET $4`

// FactionTimeline lists what happened to the installation's factions (or to one of them), newest
// first, from the records each feature already keeps.
func (r *FactionHubRepository) FactionTimeline(ctx context.Context, installationID, factionID int64, limit, offset int) ([]FactionEvent, error) {
	rows, err := r.pool.Query(ctx, factionHistorySQL, installationID, factionID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("faction timeline: %w", err)
	}
	defer rows.Close()
	var out []FactionEvent
	for rows.Next() {
		var e FactionEvent
		if err := rows.Scan(&e.Kind, &e.Faction, &e.Other, &e.Detail, &e.At); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// --- territory claims ----------------------------------------------------------------------

type TerritoryClaim struct {
	ID, ServerID, FactionID int64
	ZoneKey, Faction        string
	CreatedAt               time.Time
}

// ClaimTerritory asks staff to give a zone to the faction.
func (r *FactionHubRepository) ClaimTerritory(ctx context.Context, installationID, serverID int64, zone string, factionID, userID int64) error {
	tag, err := r.pool.Exec(ctx, `INSERT INTO territory_claims(installation_id,server_id,zone_key,faction_id,requested_by_user_id) SELECT f.installation_id,f.game_server_id,$3,f.id,$5 FROM hub_factions f WHERE f.id=$4 AND f.installation_id=$1 AND f.game_server_id=$2 ON CONFLICT DO NOTHING`, installationID, serverID, zone, factionID, userID)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrRequestOpen
	}
	return err
}

func (r *FactionHubRepository) PendingTerritoryClaims(ctx context.Context, installationID int64, limit int) ([]TerritoryClaim, int, error) {
	rows, err := r.pool.Query(ctx, `SELECT c.id,c.server_id,c.faction_id,c.zone_key,'['||f.tag||'] '||f.name,c.created_at,COUNT(*) OVER() FROM territory_claims c JOIN hub_factions f ON f.id=c.faction_id WHERE c.installation_id=$1 AND c.status='PENDING' ORDER BY c.id LIMIT $2`, installationID, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []TerritoryClaim
	total := 0
	for rows.Next() {
		var c TerritoryClaim
		if err := rows.Scan(&c.ID, &c.ServerID, &c.FactionID, &c.ZoneKey, &c.Faction, &c.CreatedAt, &total); err != nil {
			return nil, 0, err
		}
		out = append(out, c)
	}
	return out, total, rows.Err()
}

// ReviewTerritoryClaim decides a waiting claim once and returns it. The caller hands the zone over
// (TerritoryRepository.ChangeHolder) and calls ReopenTerritoryClaim when that did not happen.
func (r *FactionHubRepository) ReviewTerritoryClaim(ctx context.Context, installationID, claimID int64, approve bool, staffDiscordID string) (TerritoryClaim, error) {
	status := "REJECTED"
	if approve {
		status = "APPROVED"
	}
	var c TerritoryClaim
	err := r.pool.QueryRow(ctx, `UPDATE territory_claims c SET status=$3,reviewed_by_discord_user_id=$4,reviewed_at=NOW() FROM hub_factions f WHERE f.id=c.faction_id AND c.installation_id=$1 AND c.id=$2 AND c.status='PENDING'
RETURNING c.id,c.server_id,c.faction_id,c.zone_key,'['||f.tag||'] '||f.name,c.created_at`, installationID, claimID, status, staffDiscordID).Scan(&c.ID, &c.ServerID, &c.FactionID, &c.ZoneKey, &c.Faction, &c.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErrRequestClosed
	}
	return c, err
}

// ReopenTerritoryClaim puts an approved claim back to waiting. It has its own time limit: what
// stopped the zone from being handed over is often that the caller's had run out.
func (r *FactionHubRepository) ReopenTerritoryClaim(ctx context.Context, claimID int64) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, err := r.pool.Exec(ctx, `UPDATE territory_claims SET status='PENDING',reviewed_by_discord_user_id='',reviewed_at=NULL WHERE id=$1`, claimID)
	return err
}

// --- raid reports -------------------------------------------------------------------------

type RaidReport struct {
	ID                           int64
	ReporterUserID               int64
	AttackerFactionID            int64
	DefenderFactionID            int64
	Attacker, Defender, Location string
	RaidedOn                     time.Time
	Evidence, Outcome, Status    string
	CreatedAt                    time.Time
}

const raidCols = `x.id,COALESCE(x.reporter_user_id,0),COALESCE(x.attacker_faction_id,0),COALESCE(x.defender_faction_id,0),x.attacker_label,x.defender_label,x.location,x.raided_on,x.evidence,x.outcome,x.status,x.created_at`

func scanRaid(row pgx.Row) (RaidReport, error) {
	var x RaidReport
	err := row.Scan(&x.ID, &x.ReporterUserID, &x.AttackerFactionID, &x.DefenderFactionID, &x.Attacker, &x.Defender, &x.Location, &x.RaidedOn, &x.Evidence, &x.Outcome, &x.Status, &x.CreatedAt)
	return x, err
}

// maxOpenRaidReports is how many of one person's reports may wait for staff at once.
const maxOpenRaidReports = 3

func (r *FactionHubRepository) ReportRaid(ctx context.Context, installationID int64, x RaidReport) (int64, error) {
	var id int64
	err := r.inTx(ctx, func(tx pgx.Tx) error {
		if err := lockHubUser(ctx, tx, installationID, x.ReporterUserID); err != nil {
			return err
		}
		var open int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM raid_reports WHERE installation_id=$1 AND reporter_user_id=$2 AND status='PENDING'`, installationID, x.ReporterUserID).Scan(&open); err != nil {
			return err
		}
		if open >= maxOpenRaidReports {
			return ErrTooManyOpen
		}
		return tx.QueryRow(ctx, `INSERT INTO raid_reports(installation_id,reporter_user_id,attacker_faction_id,attacker_label,defender_faction_id,defender_label,location,raided_on,evidence)
VALUES($1,$2,NULLIF($3::bigint,0),$4,NULLIF($5::bigint,0),$6,$7,$8,$9) RETURNING id`, installationID, x.ReporterUserID, x.AttackerFactionID, x.Attacker, x.DefenderFactionID, x.Defender, x.Location, x.RaidedOn, x.Evidence).Scan(&id)
	})
	return id, err
}

// SetRaidOutcome lets the reporter say how their own waiting report ended.
func (r *FactionHubRepository) SetRaidOutcome(ctx context.Context, installationID, reportID, userID int64, outcome string) error {
	tag, err := r.pool.Exec(ctx, `UPDATE raid_reports SET outcome=$4 WHERE installation_id=$1 AND id=$2 AND reporter_user_id=$3 AND status='PENDING'`, installationID, reportID, userID, outcome)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrRequestClosed
	}
	return err
}

// RaidReports lists reports with the status, and how many there are.
func (r *FactionHubRepository) RaidReports(ctx context.Context, installationID int64, status string, limit int) ([]RaidReport, int, error) {
	var total int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM raid_reports WHERE installation_id=$1 AND status=$2`, installationID, status).Scan(&total); err != nil {
		return nil, 0, err
	}
	order := `x.raided_on DESC,x.id DESC`
	if status == "PENDING" {
		order = `x.id`
	}
	rows, err := r.pool.Query(ctx, `SELECT `+raidCols+` FROM raid_reports x WHERE x.installation_id=$1 AND x.status=$2 ORDER BY `+order+` LIMIT $3`, installationID, status, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []RaidReport
	for rows.Next() {
		x, err := scanRaid(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, x)
	}
	return out, total, rows.Err()
}

func (r *FactionHubRepository) ReviewRaid(ctx context.Context, installationID, reportID int64, verify bool, staffDiscordID string) (RaidReport, error) {
	status := "REJECTED"
	if verify {
		status = "VERIFIED"
	}
	x, err := scanRaid(r.pool.QueryRow(ctx, `UPDATE raid_reports x SET status=$3,reviewed_by_discord_user_id=$4,reviewed_at=NOW() WHERE x.installation_id=$1 AND x.id=$2 AND x.status='PENDING' RETURNING `+raidCols, installationID, reportID, status, staffDiscordID))
	if errors.Is(err, pgx.ErrNoRows) {
		return x, ErrRequestClosed
	}
	return x, err
}

// --- players looking for a faction, and free agents ----------------------------------------

const (
	SeekerLFF       = "LFF"
	SeekerFreeAgent = "FREE_AGENT"
	// seekerDays is how long a post stays up without being updated.
	seekerDays = 30
)

// Seeker is a player's own post: looking for a faction, or open to invitations.
type Seeker struct {
	User                                                      HubUser
	PlayerID                                                  int64
	Gamertag, Platform                                        string
	Experience, Playstyle, Availability, FactionType, Contact string
	UpdatedAt                                                 time.Time
}

const seekerSQL = `SELECT u.id,u.discord_user_id,u.discord_username,COALESCE(u.discord_global_name,''),COALESCE(p.id,0),COALESCE(p.display_name,''),COALESCE(gs.platform,''),
s.experience,s.playstyle,s.availability,s.faction_type,s.contact,s.updated_at
FROM faction_seekers s JOIN app_users u ON u.id=s.user_id AND u.banned_at IS NULL
JOIN installations i ON i.id=s.installation_id JOIN discord_guild_connections c ON c.id=i.discord_guild_connection_id
LEFT JOIN game_servers gs ON gs.id=i.game_server_id
LEFT JOIN player_links pl ON pl.guild_id=c.guild_id AND pl.discord_user_id=u.discord_user_id AND pl.status='VERIFIED'
LEFT JOIN players p ON p.id=pl.player_id
WHERE s.installation_id=$1 AND s.kind=$2 AND s.updated_at>NOW()-make_interval(days => $3)
AND NOT EXISTS (SELECT 1 FROM hub_faction_members m WHERE m.installation_id=s.installation_id AND m.user_id=s.user_id)`

func scanSeeker(row pgx.Row) (Seeker, error) {
	var s Seeker
	err := row.Scan(&s.User.ID, &s.User.DiscordUserID, &s.User.Username, &s.User.GlobalName, &s.PlayerID, &s.Gamertag, &s.Platform, &s.Experience, &s.Playstyle, &s.Availability, &s.FactionType, &s.Contact, &s.UpdatedAt)
	return s, err
}

// Seekers lists the current posts, newest first. Someone who has joined a faction since is left out.
func (r *FactionHubRepository) Seekers(ctx context.Context, installationID int64, kind string, limit int) ([]Seeker, error) {
	rows, err := r.pool.Query(ctx, seekerSQL+` ORDER BY s.updated_at DESC,u.id LIMIT $4`, installationID, kind, seekerDays, limit)
	if err != nil {
		return nil, fmt.Errorf("seekers: %w", err)
	}
	defer rows.Close()
	var out []Seeker
	for rows.Next() {
		s, err := scanSeeker(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// SeekerOf is one user's current post, nil when none.
func (r *FactionHubRepository) SeekerOf(ctx context.Context, installationID int64, kind string, userID int64) (*Seeker, error) {
	s, err := scanSeeker(r.pool.QueryRow(ctx, seekerSQL+` AND s.user_id=$4`, installationID, kind, seekerDays, userID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &s, err
}

// SaveSeeker puts up or updates the user's own post. A faction member has nothing to look for.
func (r *FactionHubRepository) SaveSeeker(ctx context.Context, installationID int64, kind string, s Seeker) error {
	if in, err := hubInstallationMembership(ctx, r.pool, installationID, s.User.ID); err != nil {
		return err
	} else if in {
		return factionhub.ErrAlreadyInFaction
	}
	_, err := r.pool.Exec(ctx, `INSERT INTO faction_seekers(installation_id,kind,user_id,experience,playstyle,availability,faction_type,contact) VALUES($1,$2,$3,$4,$5,$6,$7,$8)
ON CONFLICT (installation_id,kind,user_id) DO UPDATE SET experience=EXCLUDED.experience,playstyle=EXCLUDED.playstyle,availability=EXCLUDED.availability,faction_type=EXCLUDED.faction_type,contact=EXCLUDED.contact,updated_at=NOW()`,
		installationID, kind, s.User.ID, s.Experience, s.Playstyle, s.Availability, s.FactionType, s.Contact)
	return err
}

// RemoveSeeker takes down the user's own post.
func (r *FactionHubRepository) RemoveSeeker(ctx context.Context, installationID int64, kind string, userID int64) (bool, error) {
	tag, err := r.pool.Exec(ctx, `DELETE FROM faction_seekers WHERE installation_id=$1 AND kind=$2 AND user_id=$3`, installationID, kind, userID)
	return tag.RowsAffected() > 0, err
}

// --- invitations --------------------------------------------------------------------------

type HubInvite struct {
	ID, FactionID int64
	Faction       string
	InvitedBy     string
	CreatedAt     time.Time
}

// maxOpenInvites is how many of a faction's invitations may wait for an answer at once.
const maxOpenInvites = 25

// InviteDays is how long an invitation can be answered. After that it no longer counts, so people
// who never answer don't use up the faction's invitations.
const InviteDays = 14

// inviteOpen picks the invitations (v) that still wait for an answer.
var inviteOpen = fmt.Sprintf(`v.status='PENDING' AND v.created_at > NOW()-interval '%d days'`, InviteDays)

// InvitePlayer invites a user to the faction. The inviter must be its leader or an officer.
func (r *FactionHubRepository) InvitePlayer(ctx context.Context, organizationID, installationID, factionID, actorUserID, userID int64) error {
	return r.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := hubFactionScoped(ctx, tx, organizationID, installationID, factionID, "FOR UPDATE OF f"); err != nil {
			return err
		}
		if err := requireManager(ctx, tx, factionID, actorUserID); err != nil {
			return err
		}
		if in, err := hubInstallationMembership(ctx, tx, installationID, userID); err != nil {
			return err
		} else if in {
			return factionhub.ErrAlreadyInFaction
		}
		// Those that ran out are closed here, which also lets the same person be invited again.
		if _, err := tx.Exec(ctx, `UPDATE hub_faction_invites v SET status='CANCELLED',responded_at=NOW() WHERE v.faction_id=$1 AND v.status='PENDING' AND NOT (`+inviteOpen+`)`, factionID); err != nil {
			return err
		}
		var open int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM hub_faction_invites WHERE faction_id=$1 AND status='PENDING'`, factionID).Scan(&open); err != nil {
			return err
		}
		if open >= maxOpenInvites {
			return ErrTooManyOpen
		}
		tag, err := tx.Exec(ctx, `INSERT INTO hub_faction_invites(installation_id,faction_id,user_id,invited_by_user_id) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, installationID, factionID, userID, actorUserID)
		if err == nil && tag.RowsAffected() == 0 {
			return ErrRequestOpen
		}
		return err
	})
}

// Invites lists the user's waiting invitations on the installation.
func (r *FactionHubRepository) Invites(ctx context.Context, installationID, userID int64, limit int) ([]HubInvite, error) {
	rows, err := r.pool.Query(ctx, `SELECT v.id,v.faction_id,'['||f.tag||'] '||f.name,COALESCE(NULLIF(u.discord_global_name,''),u.discord_username,''),v.created_at FROM hub_faction_invites v JOIN hub_factions f ON f.id=v.faction_id LEFT JOIN app_users u ON u.id=v.invited_by_user_id
WHERE v.installation_id=$1 AND v.user_id=$2 AND `+inviteOpen+` ORDER BY v.id DESC LIMIT $3`, installationID, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HubInvite
	for rows.Next() {
		var v HubInvite
		if err := rows.Scan(&v.ID, &v.FactionID, &v.Faction, &v.InvitedBy, &v.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// AnswerInvite accepts (the user becomes a MEMBER) or declines the user's own invitation.
func (r *FactionHubRepository) AnswerInvite(ctx context.Context, organizationID, installationID, inviteID, userID int64, accept bool) (*HubFaction, error) {
	var out HubFaction
	err := r.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := hubWritableInstallation(ctx, tx, organizationID, installationID); err != nil {
			return err
		}
		if err := lockHubUser(ctx, tx, installationID, userID); err != nil {
			return err
		}
		status := "DECLINED"
		if accept {
			status = "ACCEPTED"
		}
		var factionID int64
		err := tx.QueryRow(ctx, `UPDATE hub_faction_invites v SET status=$4,responded_at=NOW() WHERE v.installation_id=$1 AND v.id=$2 AND v.user_id=$3 AND `+inviteOpen+` RETURNING v.faction_id`, installationID, inviteID, userID, status).Scan(&factionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrRequestClosed
		}
		if err != nil {
			return err
		}
		if out, err = hubFactionScoped(ctx, tx, organizationID, installationID, factionID, "FOR SHARE OF f"); err != nil || !accept {
			return err
		}
		if in, err := hubInstallationMembership(ctx, tx, installationID, userID); err != nil {
			return err
		} else if in {
			return factionhub.ErrAlreadyInFaction
		}
		if _, err := hubAddMember(ctx, tx, factionID, installationID, userID, factionhub.RoleMember); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE hub_faction_invites SET status='CANCELLED',responded_at=NOW() WHERE installation_id=$1 AND user_id=$2 AND status='PENDING'`, installationID, userID); err != nil {
			return err
		}
		return hubCancelPending(ctx, tx, installationID, userID, 0)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}
