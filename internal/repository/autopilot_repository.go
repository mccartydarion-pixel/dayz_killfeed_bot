package repository

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yourname/dayz-killfeed/internal/autopilot"
)

// AutopilotRepository stores CHAMPIONS Autopilot (docs/AUTOPILOT.md): the emergency stop, each
// installation's policy, proposals, effect claims, activity and the control panel. Every method
// takes the installation id; none looks a server up by guild, channel or player.
type AutopilotRepository struct{ pool *pgxpool.Pool }

func NewAutopilotRepository(pool *pgxpool.Pool) *AutopilotRepository {
	return &AutopilotRepository{pool: pool}
}

var (
	// ErrAutopilotConflict: the record changed since the caller read it.
	ErrAutopilotConflict = errors.New("autopilot settings changed since they were loaded")
	// ErrAutopilotNotFound: no such proposal in this installation.
	ErrAutopilotNotFound = errors.New("autopilot record not found")
)

// --- emergency stop -----------------------------------------------------------------------------------------

// AutopilotStop is the platform-wide emergency stop.
type AutopilotStop struct {
	Stopped   bool      `json:"stopped"`
	Reason    string    `json:"reason"`
	UpdatedBy string    `json:"updatedBy"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// GlobalStop reads the emergency stop. An error or a missing row is returned as an error: the
// caller must treat that as unknown, and unknown stops everything.
func (r *AutopilotRepository) GlobalStop(ctx context.Context) (AutopilotStop, error) {
	var s AutopilotStop
	err := r.pool.QueryRow(ctx, `SELECT stopped,reason,updated_by,updated_at FROM autopilot_global WHERE id=1`).
		Scan(&s.Stopped, &s.Reason, &s.UpdatedBy, &s.UpdatedAt)
	return s, err
}

// SetGlobalStop sets or lifts the emergency stop.
func (r *AutopilotRepository) SetGlobalStop(ctx context.Context, stopped bool, reason, by string, now time.Time) (AutopilotStop, error) {
	_, err := r.pool.Exec(ctx, `INSERT INTO autopilot_global (id,stopped,reason,updated_by,updated_at) VALUES (1,$1,$2,$3,$4)
ON CONFLICT (id) DO UPDATE SET stopped=EXCLUDED.stopped,reason=EXCLUDED.reason,updated_by=EXCLUDED.updated_by,updated_at=EXCLUDED.updated_at`,
		stopped, reason, by, now)
	if err != nil {
		return AutopilotStop{}, err
	}
	return r.GlobalStop(ctx)
}

// --- policy ---------------------------------------------------------------------------------------------------

// AutopilotState is one installation's stored Autopilot record.
type AutopilotState struct {
	InstallationID int64
	// Exists is false when the installation never opened Autopilot; everything is then OFF.
	Exists          bool
	Mode            string
	Paused          bool
	PausedBy        string
	PausedAt        *time.Time
	Policy          autopilot.Policy
	Version         int64
	EnabledAt       *time.Time
	LastEvaluatedAt *time.Time
	LastError       string
	UpdatedBy       string
	UpdatedAt       time.Time
}

func scanAutopilotState(row pgx.Row, s *AutopilotState) error {
	var raw []byte
	if err := row.Scan(&s.InstallationID, &s.Mode, &s.Paused, &s.PausedBy, &s.PausedAt, &raw, &s.Version, &s.EnabledAt,
		&s.LastEvaluatedAt, &s.LastError, &s.UpdatedBy, &s.UpdatedAt); err != nil {
		return err
	}
	s.Exists = true
	s.Policy = autopilot.Policy{}
	if err := json.Unmarshal(raw, &s.Policy); err != nil {
		// An unreadable policy is not a policy: schema 0 never validates, so nothing runs on it.
		s.Policy = autopilot.Policy{Schema: -1}
	}
	if s.Policy.Events == nil {
		s.Policy.Events = []autopilot.EventRule{}
	}
	if s.Policy.RaidWindows == nil {
		s.Policy.RaidWindows = []autopilot.RaidWindow{}
	}
	return nil
}

const autopilotStateCols = `installation_id,mode,paused,paused_by,paused_at,policy,version,enabled_at,last_evaluated_at,last_error,updated_by,updated_at`

// State returns one installation's record. With no row it returns the defaults: OFF, version 0.
func (r *AutopilotRepository) State(ctx context.Context, installationID int64) (AutopilotState, error) {
	s := AutopilotState{InstallationID: installationID, Mode: string(autopilot.ModeOff)}
	err := scanAutopilotState(r.pool.QueryRow(ctx, `SELECT `+autopilotStateCols+` FROM autopilot_policies WHERE installation_id=$1`, installationID), &s)
	if errors.Is(err, pgx.ErrNoRows) {
		p, _ := autopilot.Preset(autopilot.PresetCustom)
		return AutopilotState{InstallationID: installationID, Mode: string(autopilot.ModeOff), Policy: p}, nil
	}
	return s, err
}

// SavePolicy stores a validated policy if the caller saw the current version. It never changes
// the mode. Open proposals were made under the old policy, so they are cancelled.
func (r *AutopilotRepository) SavePolicy(ctx context.Context, installationID, expectedVersion int64, p autopilot.Policy, by string, now time.Time) (AutopilotState, error) {
	body, err := json.Marshal(p)
	if err != nil {
		return AutopilotState{}, err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return AutopilotState{}, err
	}
	defer tx.Rollback(ctx)
	var tag interface{ RowsAffected() int64 }
	if expectedVersion == 0 {
		tag, err = tx.Exec(ctx, `INSERT INTO autopilot_policies (installation_id,policy,version,updated_by,updated_at) VALUES ($1,$2,1,$3,$4)
ON CONFLICT (installation_id) DO NOTHING`, installationID, body, by, now)
	} else {
		tag, err = tx.Exec(ctx, `UPDATE autopilot_policies SET policy=$3,version=version+1,updated_by=$4,updated_at=$5
WHERE installation_id=$1 AND version=$2`, installationID, expectedVersion, body, by, now)
	}
	if err != nil {
		return AutopilotState{}, err
	}
	if tag.RowsAffected() != 1 {
		return AutopilotState{}, ErrAutopilotConflict
	}
	if _, err := tx.Exec(ctx, `UPDATE autopilot_proposals SET status='CANCELLED',decided_at=$2,decision_reason='The Autopilot settings changed.'
WHERE installation_id=$1 AND status='PROPOSED'`, installationID, now); err != nil {
		return AutopilotState{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return AutopilotState{}, err
	}
	return r.State(ctx, installationID)
}

// SetMode stores the mode. Starting to act (ASSISTED or AUTOPILOT from OFF or OBSERVE) stamps
// enabled_at, so nothing that was due earlier is run. Leaving the acting modes cancels pending work.
func (r *AutopilotRepository) SetMode(ctx context.Context, installationID int64, mode autopilot.Mode, by string, now time.Time) (AutopilotState, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return AutopilotState{}, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `INSERT INTO autopilot_policies (installation_id,updated_by,updated_at) VALUES ($1,$2,$3)
ON CONFLICT (installation_id) DO NOTHING`, installationID, by, now); err != nil {
		return AutopilotState{}, err
	}
	var prev string
	if err := tx.QueryRow(ctx, `SELECT mode FROM autopilot_policies WHERE installation_id=$1 FOR UPDATE`, installationID).Scan(&prev); err != nil {
		return AutopilotState{}, err
	}
	acts := func(m string) bool {
		return m == string(autopilot.ModeAssisted) || m == string(autopilot.ModeAutopilot)
	}
	if _, err := tx.Exec(ctx, `UPDATE autopilot_policies SET mode=$2,
 paused=CASE WHEN $2='OFF' THEN FALSE ELSE paused END,
 enabled_at=CASE WHEN $3 THEN $5::timestamptz ELSE enabled_at END,
 updated_by=$4,updated_at=$5 WHERE installation_id=$1`,
		installationID, string(mode), acts(string(mode)) && !acts(prev), by, now); err != nil {
		return AutopilotState{}, err
	}
	if !acts(string(mode)) {
		if err := cancelPending(ctx, tx, installationID, "Autopilot was switched to "+string(mode)+".", now); err != nil {
			return AutopilotState{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return AutopilotState{}, err
	}
	return r.State(ctx, installationID)
}

// SetPaused pauses or resumes. Pausing cancels open proposals and queued retries at once; work
// already sent stays for reconciliation. Resuming stamps enabled_at: missed work is not replayed.
func (r *AutopilotRepository) SetPaused(ctx context.Context, installationID int64, paused bool, by string, now time.Time) (AutopilotState, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return AutopilotState{}, err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `UPDATE autopilot_policies SET paused=$2,
 paused_by=CASE WHEN $2 THEN $3 ELSE '' END,
 paused_at=CASE WHEN $2 THEN $4::timestamptz ELSE NULL END,
 enabled_at=CASE WHEN $2 THEN enabled_at ELSE $4::timestamptz END,
 updated_by=$3,updated_at=$4 WHERE installation_id=$1 AND paused<>$2`, installationID, paused, by, now)
	if err != nil {
		return AutopilotState{}, err
	}
	if paused && tag.RowsAffected() == 1 {
		if err := cancelPending(ctx, tx, installationID, "Autopilot was paused.", now); err != nil {
			return AutopilotState{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return AutopilotState{}, err
	}
	return r.State(ctx, installationID)
}

// cancelPending cancels what has not been sent: open proposals, approved-but-unsent proposals
// and queued retries. A CLAIMED or REVIEW effect may already be out, so it is left to reconcile.
func cancelPending(ctx context.Context, tx pgx.Tx, installationID int64, reason string, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE autopilot_proposals SET status='CANCELLED',decided_at=$2,decision_reason=$3
WHERE installation_id=$1 AND status='PROPOSED'`, installationID, now, reason); err != nil {
		return err
	}
	// An approval given before the pause does not outlive it: the approver agreed to the
	// effect under the state that has just ended. One whose effect was already claimed is left
	// to that effect's outcome (a CLAIMED or REVIEW effect may be out; a RETRY is cancelled below
	// together with its proposal).
	if _, err := tx.Exec(ctx, `UPDATE autopilot_proposals p SET status='CANCELLED',decision_reason=$2
WHERE p.installation_id=$1 AND p.status='APPROVED' AND NOT EXISTS (SELECT 1 FROM autopilot_effects e
 WHERE e.installation_id=p.installation_id AND e.action=p.action AND e.business_key=p.business_key AND e.status<>'RETRY')`, installationID, reason); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE autopilot_effects SET status='CANCELLED',detail=$3,next_attempt_at=NULL,updated_at=$2
WHERE installation_id=$1 AND status='RETRY'`, installationID, now, reason)
	return err
}

// CancelRetry cancels one queued retry (its approval no longer covers it).
func (r *AutopilotRepository) CancelRetry(ctx context.Context, installationID int64, action, businessKey, reason string, now time.Time) error {
	_, err := r.pool.Exec(ctx, `UPDATE autopilot_effects SET status='CANCELLED',detail=$4,next_attempt_at=NULL,updated_at=$5
WHERE installation_id=$1 AND action=$2 AND business_key=$3 AND status='RETRY'`, installationID, action, businessKey, reason, now)
	return err
}

// CancelAllPending cancels pending work for one installation (disconnect or loss of access).
func (r *AutopilotRepository) CancelAllPending(ctx context.Context, installationID int64, reason string, now time.Time) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := cancelPending(ctx, tx, installationID, reason, now); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// AutopilotTarget is an installation with Autopilot not OFF, with the ids the worker needs.
// They all come from the installation's own rows.
type AutopilotTarget struct {
	State          AutopilotState
	OrganizationID int64
	GuildID        int64  // guilds.id
	DiscordGuildID string // snowflake
	ServerID       int64  // 0 when no DayZ server is linked
	ServerName     string
	Status         string
	Timezone       string
	// GuildServers counts the installations with a DayZ server in the same Discord server.
	GuildServers int
}

const autopilotTargetSQL = `
SELECT p.installation_id,p.mode,p.paused,p.paused_by,p.paused_at,p.policy,p.version,p.enabled_at,p.last_evaluated_at,p.last_error,p.updated_by,p.updated_at,
 i.organization_id,g.id,g.discord_guild_id,COALESCE(i.game_server_id,0),COALESCE(gs.display_name,''),i.status,COALESCE(s.timezone,'UTC'),
 (SELECT COUNT(*) FROM installations i2 WHERE i2.discord_guild_connection_id=i.discord_guild_connection_id AND i2.game_server_id IS NOT NULL)
FROM autopilot_policies p
JOIN installations i ON i.id=p.installation_id
JOIN discord_guild_connections c ON c.id=i.discord_guild_connection_id
JOIN guilds g ON g.id=c.guild_id
LEFT JOIN game_servers gs ON gs.id=i.game_server_id
LEFT JOIN installation_settings s ON s.installation_id=i.id`

func scanAutopilotTarget(row pgx.Row) (AutopilotTarget, error) {
	var t AutopilotTarget
	var raw []byte
	s := &t.State
	if err := row.Scan(&s.InstallationID, &s.Mode, &s.Paused, &s.PausedBy, &s.PausedAt, &raw, &s.Version, &s.EnabledAt, &s.LastEvaluatedAt,
		&s.LastError, &s.UpdatedBy, &s.UpdatedAt, &t.OrganizationID, &t.GuildID, &t.DiscordGuildID, &t.ServerID, &t.ServerName, &t.Status,
		&t.Timezone, &t.GuildServers); err != nil {
		return t, err
	}
	s.Exists = true
	if err := json.Unmarshal(raw, &s.Policy); err != nil {
		s.Policy = autopilot.Policy{Schema: -1}
	}
	return t, nil
}

// ActiveTargets lists the installations whose mode is not OFF. With Autopilot unused this is
// one indexed read that returns nothing.
func (r *AutopilotRepository) ActiveTargets(ctx context.Context) ([]AutopilotTarget, error) {
	rows, err := r.pool.Query(ctx, autopilotTargetSQL+` WHERE p.mode<>'OFF' ORDER BY p.installation_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AutopilotTarget
	for rows.Next() {
		t, err := scanAutopilotTarget(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Target loads one installation's target row inside its organization. A row is created on
// demand so an installation that never opened Autopilot still resolves (as OFF).
func (r *AutopilotRepository) Target(ctx context.Context, organizationID, installationID int64) (AutopilotTarget, error) {
	t, err := scanAutopilotTarget(r.pool.QueryRow(ctx, autopilotTargetSQL+` WHERE p.installation_id=$1 AND i.organization_id=$2`, installationID, organizationID))
	if !errors.Is(err, pgx.ErrNoRows) {
		return t, err
	}
	// No policy row: read the installation itself.
	t = AutopilotTarget{}
	err = r.pool.QueryRow(ctx, `
SELECT i.organization_id,g.id,g.discord_guild_id,COALESCE(i.game_server_id,0),COALESCE(gs.display_name,''),i.status,COALESCE(s.timezone,'UTC'),
 (SELECT COUNT(*) FROM installations i2 WHERE i2.discord_guild_connection_id=i.discord_guild_connection_id AND i2.game_server_id IS NOT NULL)
FROM installations i
JOIN discord_guild_connections c ON c.id=i.discord_guild_connection_id
JOIN guilds g ON g.id=c.guild_id
LEFT JOIN game_servers gs ON gs.id=i.game_server_id
LEFT JOIN installation_settings s ON s.installation_id=i.id
WHERE i.id=$1 AND i.organization_id=$2`, installationID, organizationID).
		Scan(&t.OrganizationID, &t.GuildID, &t.DiscordGuildID, &t.ServerID, &t.ServerName, &t.Status, &t.Timezone, &t.GuildServers)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrAutopilotNotFound
	}
	if err != nil {
		return t, err
	}
	p, _ := autopilot.Preset(autopilot.PresetCustom)
	t.State = AutopilotState{InstallationID: installationID, Mode: string(autopilot.ModeOff), Policy: p}
	return t, nil
}

// TargetByInstallation loads one installation's target row by its id alone, for a caller that
// starts from something the installation made (an event it created) and not from a request.
// An installation with no Autopilot record is ErrAutopilotNotFound.
func (r *AutopilotRepository) TargetByInstallation(ctx context.Context, installationID int64) (AutopilotTarget, error) {
	t, err := scanAutopilotTarget(r.pool.QueryRow(ctx, autopilotTargetSQL+` WHERE p.installation_id=$1`, installationID))
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrAutopilotNotFound
	}
	return t, err
}

// MarkEvaluated records that an evaluation finished.
func (r *AutopilotRepository) MarkEvaluated(ctx context.Context, installationID int64, lastError string, now time.Time) error {
	_, err := r.pool.Exec(ctx, `UPDATE autopilot_policies SET last_evaluated_at=$2,last_error=$3 WHERE installation_id=$1`, installationID, now, lastError)
	return err
}

// --- proposals ------------------------------------------------------------------------------------------------

// AutopilotProposal is one action offered for approval.
type AutopilotProposal struct {
	ID             int64           `json:"id"`
	InstallationID int64           `json:"-"`
	Action         string          `json:"action"`
	BusinessKey    string          `json:"businessKey"`
	Title          string          `json:"title"`
	Summary        string          `json:"summary"`
	Payload        json.RawMessage `json:"payload"`
	Fingerprint    string          `json:"fingerprint"`
	PolicyVersion  int64           `json:"policyVersion"`
	Status         string          `json:"status"`
	ExpiresAt      time.Time       `json:"expiresAt"`
	CreatedAt      time.Time       `json:"createdAt"`
	DecidedBy      string          `json:"decidedBy,omitempty"`
	DecidedAt      *time.Time      `json:"decidedAt,omitempty"`
	DecisionReason string          `json:"decisionReason,omitempty"`
}

const autopilotProposalCols = `id,installation_id,action,business_key,title,summary,payload,fingerprint,policy_version,status,expires_at,created_at,decided_by,decided_at,decision_reason`

func scanProposal(row pgx.Row) (AutopilotProposal, error) {
	var p AutopilotProposal
	var raw []byte
	err := row.Scan(&p.ID, &p.InstallationID, &p.Action, &p.BusinessKey, &p.Title, &p.Summary, &raw, &p.Fingerprint, &p.PolicyVersion,
		&p.Status, &p.ExpiresAt, &p.CreatedAt, &p.DecidedBy, &p.DecidedAt, &p.DecisionReason)
	p.Payload = raw
	return p, err
}

// Propose records a proposal for one logical effect. It reports created=false when that effect
// was already proposed (by another replica, an earlier tick, or before a restart). A proposal
// that was cancelled or lapsed undecided may be offered again while its effect is still due; a
// rejected one only after the settings changed; an approved or finished one never.
func (r *AutopilotRepository) Propose(ctx context.Context, p AutopilotProposal, now time.Time) (bool, error) {
	tag, err := r.pool.Exec(ctx, `INSERT INTO autopilot_proposals (installation_id,action,business_key,title,summary,payload,fingerprint,policy_version,status,expires_at,created_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'PROPOSED',$9,$10) ON CONFLICT (installation_id,action,business_key) DO UPDATE SET
 title=EXCLUDED.title,summary=EXCLUDED.summary,payload=EXCLUDED.payload,fingerprint=EXCLUDED.fingerprint,policy_version=EXCLUDED.policy_version,
 status='PROPOSED',expires_at=EXCLUDED.expires_at,created_at=EXCLUDED.created_at,decided_by='',decided_at=NULL,decision_reason=''
WHERE autopilot_proposals.status IN ('CANCELLED','EXPIRED')
   OR (autopilot_proposals.status='REJECTED' AND autopilot_proposals.policy_version<>EXCLUDED.policy_version)`,
		p.InstallationID, p.Action, p.BusinessKey, p.Title, p.Summary, []byte(p.Payload), p.Fingerprint, p.PolicyVersion, p.ExpiresAt, now)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// Proposals lists an installation's proposals, newest first. openOnly keeps those awaiting a decision.
func (r *AutopilotRepository) Proposals(ctx context.Context, installationID int64, openOnly bool, limit int) ([]AutopilotProposal, error) {
	q := `SELECT ` + autopilotProposalCols + ` FROM autopilot_proposals WHERE installation_id=$1`
	if openOnly {
		q += ` AND status='PROPOSED'`
	}
	rows, err := r.pool.Query(ctx, q+` ORDER BY created_at DESC, id DESC LIMIT $2`, installationID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AutopilotProposal{}
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Proposal returns one proposal of one installation.
func (r *AutopilotRepository) Proposal(ctx context.Context, installationID, proposalID int64) (AutopilotProposal, error) {
	p, err := scanProposal(r.pool.QueryRow(ctx, `SELECT `+autopilotProposalCols+` FROM autopilot_proposals WHERE id=$1 AND installation_id=$2`, proposalID, installationID))
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrAutopilotNotFound
	}
	return p, err
}

// Decide approves or rejects a proposal exactly once. The proposal and the policy row are
// locked together, so two approvals, or an approval racing a policy save, cannot both win.
// The returned decision says why an attempt was refused; err is for storage failures only.
func (r *AutopilotRepository) Decide(ctx context.Context, installationID, proposalID int64, approve bool, fingerprint, by, reason string, now time.Time) (AutopilotProposal, autopilot.Decision, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return AutopilotProposal{}, autopilot.Decision{}, err
	}
	defer tx.Rollback(ctx)
	var version int64
	if err := tx.QueryRow(ctx, `SELECT version FROM autopilot_policies WHERE installation_id=$1 FOR UPDATE`, installationID).Scan(&version); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return AutopilotProposal{}, autopilot.Decision{}, ErrAutopilotNotFound
		}
		return AutopilotProposal{}, autopilot.Decision{}, err
	}
	p, err := scanProposal(tx.QueryRow(ctx, `SELECT `+autopilotProposalCols+` FROM autopilot_proposals WHERE id=$1 AND installation_id=$2 FOR UPDATE`, proposalID, installationID))
	if errors.Is(err, pgx.ErrNoRows) {
		return p, autopilot.Decision{}, ErrAutopilotNotFound
	}
	if err != nil {
		return p, autopilot.Decision{}, err
	}
	check := autopilot.ApprovalInput{Now: now, Status: p.Status, Fingerprint: p.Fingerprint, ExpiresAt: p.ExpiresAt, PolicyVersion: p.PolicyVersion,
		GivenFingerprint: fingerprint, CurrentPolicyVersion: version}
	if !approve {
		// A rejection only needs the proposal to still be open.
		check.GivenFingerprint, check.CurrentPolicyVersion, check.ExpiresAt = p.Fingerprint, p.PolicyVersion, now.Add(time.Second)
	}
	d := autopilot.CheckApproval(check)
	if !d.Allow {
		if d.Code == autopilot.ApproveExpired {
			if _, err := tx.Exec(ctx, `UPDATE autopilot_proposals SET status='EXPIRED',decided_at=$2 WHERE id=$1 AND status='PROPOSED'`, proposalID, now); err == nil {
				_ = tx.Commit(ctx)
			}
		}
		return p, d, nil
	}
	status := autopilot.ProposalApproved
	if !approve {
		status = autopilot.ProposalRejected
	}
	p, err = scanProposal(tx.QueryRow(ctx, `UPDATE autopilot_proposals SET status=$3,decided_by=$4,decided_at=$5,decision_reason=$6
WHERE id=$1 AND installation_id=$2 AND status='PROPOSED' RETURNING `+autopilotProposalCols, proposalID, installationID, status, by, now, reason))
	if err != nil {
		return p, autopilot.Decision{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return p, autopilot.Decision{}, err
	}
	return p, d, nil
}

// FinishProposal records how an approved proposal ended.
func (r *AutopilotRepository) FinishProposal(ctx context.Context, installationID, proposalID int64, status, reason string, now time.Time) error {
	_, err := r.pool.Exec(ctx, `UPDATE autopilot_proposals SET status=$3,decision_reason=CASE WHEN $4='' THEN decision_reason ELSE $4 END
WHERE id=$1 AND installation_id=$2 AND status='APPROVED'`, proposalID, installationID, status, reason)
	_ = now
	return err
}

// ExpireProposals closes open proposals past their expiry and returns how many.
func (r *AutopilotRepository) ExpireProposals(ctx context.Context, installationID int64, now time.Time) (int64, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE autopilot_proposals SET status='EXPIRED',decided_at=$2 WHERE installation_id=$1 AND status='PROPOSED' AND expires_at<=$2`, installationID, now)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ApprovedUnsent lists approved proposals whose effect has not been claimed yet (the approver's
// request died between the approval and the dispatch).
func (r *AutopilotRepository) ApprovedUnsent(ctx context.Context, installationID int64) ([]AutopilotProposal, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+autopilotProposalCols+` FROM autopilot_proposals p WHERE installation_id=$1 AND status='APPROVED'
AND NOT EXISTS (SELECT 1 FROM autopilot_effects e WHERE e.installation_id=p.installation_id AND e.action=p.action AND e.business_key=p.business_key)
ORDER BY id LIMIT 20`, installationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AutopilotProposal
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// --- effects ---------------------------------------------------------------------------------------------------

// Effect statuses.
const (
	EffectClaimed   = "CLAIMED"
	EffectDone      = "DONE"
	EffectRetry     = "RETRY"
	EffectFailed    = "FAILED"
	EffectReview    = "REVIEW"
	EffectCancelled = "CANCELLED"
	EffectSkipped   = "SKIPPED"
)

// AutopilotMaxAttempts bounds retries of a proven-unsent effect.
const AutopilotMaxAttempts = 3

// AutopilotEffect is the claim and outcome of one effect.
type AutopilotEffect struct {
	InstallationID int64      `json:"-"`
	Action         string     `json:"action"`
	BusinessKey    string     `json:"businessKey"`
	Status         string     `json:"status"`
	Origin         string     `json:"origin"`
	ProposalID     *int64     `json:"proposalId,omitempty"`
	Attempts       int        `json:"attempts"`
	NextAttemptAt  *time.Time `json:"nextAttemptAt,omitempty"`
	ExternalRef    string     `json:"externalRef,omitempty"`
	Detail         string     `json:"detail,omitempty"`
	// Destination is the Discord channel the effect was sent to, recorded before the send, so
	// an unanswered send is looked for where it went and not where the settings point now.
	Destination string    `json:"-"`
	ClaimedAt   time.Time `json:"claimedAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

const autopilotEffectCols = `installation_id,action,business_key,status,origin,proposal_id,attempts,next_attempt_at,external_ref,detail,destination,claimed_at,updated_at`

func scanEffect(row pgx.Row) (AutopilotEffect, error) {
	var e AutopilotEffect
	err := row.Scan(&e.InstallationID, &e.Action, &e.BusinessKey, &e.Status, &e.Origin, &e.ProposalID, &e.Attempts, &e.NextAttemptAt,
		&e.ExternalRef, &e.Detail, &e.Destination, &e.ClaimedAt, &e.UpdatedAt)
	return e, err
}

// SetEffectDestination records, on a CLAIMED effect, the channel it is about to be sent to.
func (r *AutopilotRepository) SetEffectDestination(ctx context.Context, installationID int64, action, businessKey, channelID string) error {
	tag, err := r.pool.Exec(ctx, `UPDATE autopilot_effects SET destination=$4
WHERE installation_id=$1 AND action=$2 AND business_key=$3 AND status='CLAIMED'`, installationID, action, businessKey, channelID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrAutopilotNotFound
	}
	return nil
}

// SetClaimDestination is SetEffectDestination for the holder of one particular claim: it only
// writes while the effect is still CLAIMED on the attempt the caller claimed it with. A worker
// that stalled and was replaced gets ErrAutopilotNotFound, and must not send.
func (r *AutopilotRepository) SetClaimDestination(ctx context.Context, installationID int64, action, businessKey string, attempts int, channelID string) error {
	tag, err := r.pool.Exec(ctx, `UPDATE autopilot_effects SET destination=$5
WHERE installation_id=$1 AND action=$2 AND business_key=$3 AND status='CLAIMED' AND attempts=$4`, installationID, action, businessKey, attempts, channelID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrAutopilotNotFound
	}
	return nil
}

// HoldsClaim reports whether the effect is still CLAIMED on the attempt the caller claimed it with.
func (r *AutopilotRepository) HoldsClaim(ctx context.Context, installationID int64, action, businessKey string, attempts int) (bool, error) {
	var held bool
	err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM autopilot_effects
WHERE installation_id=$1 AND action=$2 AND business_key=$3 AND status='CLAIMED' AND attempts=$4)`, installationID, action, businessKey, attempts).Scan(&held)
	return held, err
}

// FinishClaim is FinishEffect for the holder of one particular claim. It reports false, and
// writes nothing, when the effect is no longer CLAIMED on that attempt: another worker took it
// over, and the outcome is that worker's to record.
func (r *AutopilotRepository) FinishClaim(ctx context.Context, installationID int64, action, businessKey string, attempts int, status, externalRef, detail string, nextAttempt *time.Time, now time.Time) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE autopilot_effects SET
 status=CASE WHEN $4='RETRY' AND attempts>=$9 THEN 'FAILED' ELSE $4 END,
 external_ref=CASE WHEN $5='' THEN external_ref ELSE $5 END,detail=$6,
 next_attempt_at=CASE WHEN $4='RETRY' AND attempts<$9 THEN $7::timestamptz ELSE NULL END,updated_at=$8
WHERE installation_id=$1 AND action=$2 AND business_key=$3 AND status='CLAIMED' AND attempts=$10`,
		installationID, action, businessKey, status, externalRef, detail, nextAttempt, now, AutopilotMaxAttempts, attempts)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ReleaseClaim gives a first claim back when its holder found, before anything left, that the
// effect has to wait. The row is removed, so the effect is again one that was never claimed.
// Only the holder's own first attempt can be released: a later attempt keeps its history.
func (r *AutopilotRepository) ReleaseClaim(ctx context.Context, installationID int64, action, businessKey string, attempts int) (bool, error) {
	tag, err := r.pool.Exec(ctx, `DELETE FROM autopilot_effects
WHERE installation_id=$1 AND action=$2 AND business_key=$3 AND status='CLAIMED' AND attempts=$4 AND attempts=1 AND destination=''`, installationID, action, businessKey, attempts)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// WithEventLock runs fn while holding this Discord server's event-start lock, so that two
// workers deciding about two different rules cannot both read "no event in the way" and both
// start one. The lock is a transaction-scoped advisory lock on a connection of its own; fn does
// its reads and its one write on other connections and must not wait on anything outside the
// database. started is false when the lock was not obtained and fn never ran.
func (r *AutopilotRepository) WithEventLock(ctx context.Context, guildID int64, wait time.Duration, fn func(ctx context.Context)) (started bool, err error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if _, err := tx.Exec(ctx, `SELECT set_config('lock_timeout',$1,true)`, strconv.FormatInt(wait.Milliseconds(), 10)+"ms"); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('autopilot_event:'||$1::BIGINT::TEXT,0))`, guildID); err != nil {
		return false, err
	}
	fn(ctx)
	return true, tx.Commit(ctx)
}

// ClaimEffect claims one effect by its business key. Exactly one caller gets true, across
// replicas, retries, restarts and a manual trigger racing the automatic one.
func (r *AutopilotRepository) ClaimEffect(ctx context.Context, installationID int64, action, businessKey, origin string, proposalID *int64, now time.Time) (bool, error) {
	tag, err := r.pool.Exec(ctx, `INSERT INTO autopilot_effects (installation_id,action,business_key,status,origin,proposal_id,claimed_at,updated_at)
VALUES ($1,$2,$3,'CLAIMED',$4,$5,$6,$6) ON CONFLICT (installation_id,action,business_key) DO NOTHING`,
		installationID, action, businessKey, origin, proposalID, now)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ReclaimRetry takes a RETRY effect whose backoff has passed back to CLAIMED, atomically.
func (r *AutopilotRepository) ReclaimRetry(ctx context.Context, installationID int64, action, businessKey string, now time.Time) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE autopilot_effects SET status='CLAIMED',attempts=attempts+1,next_attempt_at=NULL,claimed_at=$4,updated_at=$4
WHERE installation_id=$1 AND action=$2 AND business_key=$3 AND status='RETRY' AND next_attempt_at<=$4 AND attempts<$5`,
		installationID, action, businessKey, now, AutopilotMaxAttempts)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// FinishEffect moves a CLAIMED effect to its outcome. It only moves a row that is still
// CLAIMED, so a late writer cannot overwrite a reconciled result.
func (r *AutopilotRepository) FinishEffect(ctx context.Context, installationID int64, action, businessKey, status, externalRef, detail string, nextAttempt *time.Time, now time.Time) error {
	_, err := r.pool.Exec(ctx, `UPDATE autopilot_effects SET
 status=CASE WHEN $4='RETRY' AND attempts>=$9 THEN 'FAILED' ELSE $4 END,
 external_ref=CASE WHEN $5='' THEN external_ref ELSE $5 END,detail=$6,
 next_attempt_at=CASE WHEN $4='RETRY' AND attempts<$9 THEN $7::timestamptz ELSE NULL END,updated_at=$8
WHERE installation_id=$1 AND action=$2 AND business_key=$3 AND status='CLAIMED'`,
		installationID, action, businessKey, status, externalRef, detail, nextAttempt, now, AutopilotMaxAttempts)
	return err
}

// ResolveReview settles an effect that was under review, after reconciliation.
func (r *AutopilotRepository) ResolveReview(ctx context.Context, installationID int64, action, businessKey, status, externalRef, detail string, nextAttempt *time.Time, now time.Time) error {
	_, err := r.pool.Exec(ctx, `UPDATE autopilot_effects SET status=$4,external_ref=CASE WHEN $5='' THEN external_ref ELSE $5 END,detail=$6,
 next_attempt_at=$7,updated_at=$8 WHERE installation_id=$1 AND action=$2 AND business_key=$3 AND status='REVIEW'`,
		installationID, action, businessKey, status, externalRef, detail, nextAttempt, now)
	return err
}

// RecordSkipped stores a final skip for a business key, so that occurrence is not evaluated again.
func (r *AutopilotRepository) RecordSkipped(ctx context.Context, installationID int64, action, businessKey, detail string, now time.Time) (bool, error) {
	tag, err := r.pool.Exec(ctx, `INSERT INTO autopilot_effects (installation_id,action,business_key,status,origin,detail,attempts,claimed_at,updated_at)
VALUES ($1,$2,$3,'SKIPPED','AUTOPILOT',$4,0,$5,$5) ON CONFLICT (installation_id,action,business_key) DO NOTHING`, installationID, action, businessKey, detail, now)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// Effect returns one effect, or nil when the key was never claimed.
func (r *AutopilotRepository) Effect(ctx context.Context, installationID int64, action, businessKey string) (*AutopilotEffect, error) {
	e, err := scanEffect(r.pool.QueryRow(ctx, `SELECT `+autopilotEffectCols+` FROM autopilot_effects WHERE installation_id=$1 AND action=$2 AND business_key=$3`,
		installationID, action, businessKey))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// OpenEffects lists effects that still need work: in flight, waiting to retry, or under review.
func (r *AutopilotRepository) OpenEffects(ctx context.Context, installationID int64) ([]AutopilotEffect, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+autopilotEffectCols+` FROM autopilot_effects WHERE installation_id=$1 AND status IN ('CLAIMED','RETRY','REVIEW')
ORDER BY updated_at LIMIT 50`, installationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AutopilotEffect
	for rows.Next() {
		e, err := scanEffect(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// StaleClaimsToReview moves effects that have sat CLAIMED past the lease to REVIEW: the process
// that claimed them died or lost its answer, so whether they were sent is unknown.
func (r *AutopilotRepository) StaleClaimsToReview(ctx context.Context, installationID int64, lease time.Duration, now time.Time) (int64, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE autopilot_effects SET status='REVIEW',detail='The outcome is unknown: the bot stopped or lost the answer while sending.',updated_at=$2
WHERE installation_id=$1 AND status='CLAIMED' AND claimed_at<$3`, installationID, now, now.Add(-lease))
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// EventRuleRuns reports when a recurring event rule last created an event and how many it created.
func (r *AutopilotRepository) EventRuleRuns(ctx context.Context, installationID int64, ruleID string) (time.Time, int, error) {
	var last *time.Time
	var n int
	err := r.pool.QueryRow(ctx, `SELECT MAX(updated_at),COUNT(*) FROM autopilot_effects
WHERE installation_id=$1 AND action=$2 AND status='DONE' AND business_key LIKE $3`,
		installationID, string(autopilot.ActionRecurringEvent), "event:"+likeEscape(ruleID)+":%").Scan(&last, &n)
	if err != nil || last == nil {
		return time.Time{}, n, err
	}
	return *last, n, nil
}

func likeEscape(s string) string {
	out := make([]rune, 0, len(s))
	for _, c := range s {
		if c == '%' || c == '_' || c == '\\' {
			out = append(out, '\\')
		}
		out = append(out, c)
	}
	return string(out)
}

// --- activity ---------------------------------------------------------------------------------------------------

// Activity kinds.
const (
	ActivityDecision = "DECISION"
	ActivityOutcome  = "OUTCOME"
	ActivityControl  = "CONTROL"
)

// AutopilotActivity is one line of the timeline.
type AutopilotActivity struct {
	ID          int64     `json:"id"`
	At          time.Time `json:"at"`
	Kind        string    `json:"kind"`
	Action      string    `json:"action"`
	BusinessKey string    `json:"businessKey"`
	Outcome     string    `json:"outcome"`
	Detail      string    `json:"detail"`
	Actor       string    `json:"actor"`
}

// Record writes one activity row. A non-empty dedupe keeps a repeated line to one row and
// reports false for the repeat.
func (r *AutopilotRepository) Record(ctx context.Context, installationID int64, a AutopilotActivity, dedupe string) (bool, error) {
	var d *string
	if dedupe != "" {
		d = &dedupe
	}
	if a.Actor == "" {
		a.Actor = "system"
	}
	tag, err := r.pool.Exec(ctx, `INSERT INTO autopilot_activity (installation_id,at,kind,action,business_key,outcome,detail,actor,dedupe)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT (installation_id,dedupe) WHERE dedupe IS NOT NULL DO NOTHING`,
		installationID, a.At, a.Kind, a.Action, a.BusinessKey, a.Outcome, a.Detail, a.Actor, d)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// Activity lists an installation's timeline, newest first.
func (r *AutopilotRepository) Activity(ctx context.Context, installationID int64, limit int) ([]AutopilotActivity, error) {
	rows, err := r.pool.Query(ctx, `SELECT id,at,kind,action,business_key,outcome,detail,actor FROM autopilot_activity
WHERE installation_id=$1 ORDER BY at DESC, id DESC LIMIT $2`, installationID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AutopilotActivity{}
	for rows.Next() {
		var a AutopilotActivity
		if err := rows.Scan(&a.ID, &a.At, &a.Kind, &a.Action, &a.BusinessKey, &a.Outcome, &a.Detail, &a.Actor); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// --- control panel ------------------------------------------------------------------------------------------------

// Panel statuses.
const (
	PanelNone    = "NONE"
	PanelPosted  = "POSTED"
	PanelMissing = "MISSING"
	PanelBlocked = "BLOCKED"
	PanelUnknown = "UNKNOWN"
)

// AutopilotPanel is the installation's one private control panel.
type AutopilotPanel struct {
	InstallationID int64      `json:"-"`
	ChannelID      string     `json:"channelId"`
	MessageID      string     `json:"messageId"`
	Generation     int        `json:"generation"`
	ContentHash    string     `json:"-"`
	Status         string     `json:"status"`
	LastError      string     `json:"lastError"`
	LastEditedAt   *time.Time `json:"lastEditedAt"`
}

// Panel returns the stored panel; a zero panel with status NONE when there is none.
func (r *AutopilotRepository) Panel(ctx context.Context, installationID int64) (AutopilotPanel, error) {
	p := AutopilotPanel{InstallationID: installationID, Status: PanelNone}
	err := r.pool.QueryRow(ctx, `SELECT channel_id,message_id,generation,content_hash,status,last_error,last_edited_at FROM autopilot_panels WHERE installation_id=$1`, installationID).
		Scan(&p.ChannelID, &p.MessageID, &p.Generation, &p.ContentHash, &p.Status, &p.LastError, &p.LastEditedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, nil
	}
	return p, err
}

// SavePanel stores the panel's state.
func (r *AutopilotRepository) SavePanel(ctx context.Context, p AutopilotPanel, now time.Time) error {
	_, err := r.pool.Exec(ctx, `INSERT INTO autopilot_panels (installation_id,channel_id,message_id,generation,content_hash,status,last_error,last_edited_at,updated_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT (installation_id) DO UPDATE SET channel_id=EXCLUDED.channel_id,message_id=EXCLUDED.message_id,
 generation=EXCLUDED.generation,content_hash=EXCLUDED.content_hash,status=EXCLUDED.status,last_error=EXCLUDED.last_error,
 last_edited_at=EXCLUDED.last_edited_at,updated_at=EXCLUDED.updated_at`,
		p.InstallationID, p.ChannelID, p.MessageID, p.Generation, p.ContentHash, p.Status, p.LastError, p.LastEditedAt, now)
	return err
}
