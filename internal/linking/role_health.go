package linking

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Verified-role health of one Discord server (guild row). A link's role can fail for a reason
// that is the member's (they left) or for one that is the whole server's: no role is
// configured, the configured role was deleted, or Champion may not assign it. The server-wide
// reasons are tracked here, once per server, instead of once per link per pass:
//
//   - RoleNotConfigured is a choice, not a fault. Verification works without a role; links wait
//     as PENDING and get the role when one is configured.
//   - RoleMissing and RoleNotAssignable are faults with one owner action each. Links are not
//     marked FAILED for them and none of their bounded attempts is spent, so everything pending
//     is delivered once the owner fixes the configuration.
//
// Champion never substitutes another role: the only role ever assigned is the configured one.
const (
	RoleHealthOK            = "OK"
	RoleHealthNotConfigured = "NOT_CONFIGURED"
	RoleHealthMissing       = "ROLE_MISSING"
	RoleHealthNotAssignable = "ROLE_NOT_ASSIGNABLE"
)

// ErrRoleMissing means the configured Verified role no longer exists in the Discord server.
var ErrRoleMissing = errors.New("configured verified role no longer exists")

// ErrRoleNotAssignable means Discord refuses to let Champion assign the configured role: it
// lacks Manage Roles, or the role is above Champion's own highest role.
var ErrRoleNotAssignable = errors.New("configured verified role cannot be assigned by the bot")

// Why Discord refuses the configured role, when the refusal could be explained (RoleHealth.Reason).
const (
	RoleReasonMissingManageRoles = "MISSING_MANAGE_ROLES" // Champion lacks the Manage Roles permission
	RoleReasonAboveChampion      = "ROLE_ABOVE_CHAMPION"  // the role is not below Champion's highest role
	RoleReasonManaged            = "ROLE_MANAGED"         // Discord or another bot owns the role; nobody can assign it
)

// RoleNotAssignableError is ErrRoleNotAssignable with the reason, when it is known.
type RoleNotAssignableError struct {
	Reason string // RoleReason* ("" = Discord did not say and it could not be worked out)
	Err    error
}

func (e *RoleNotAssignableError) Error() string {
	return ErrRoleNotAssignable.Error() + ": " + e.Err.Error()
}

func (e *RoleNotAssignableError) Unwrap() []error { return []error{ErrRoleNotAssignable, e.Err} }

// roleReasonOf is the reason carried by an assignment result ("" = none).
func roleReasonOf(err error) string {
	var refused *RoleNotAssignableError
	if errors.As(err, &refused) {
		return refused.Reason
	}
	return ""
}

// roleFaultProbeEvery bounds how often a server with a standing role fault is tried again
// without any change of its configuration: one member, once per interval.
const roleFaultProbeEvery = 10 * time.Minute

// RoleHealth is the verified-role status of one Discord server.
type RoleHealth struct {
	Status string    `json:"status"`
	Since  time.Time `json:"since"`
	// Reason refines ROLE_NOT_ASSIGNABLE (RoleReason*); "" when it is not known.
	Reason string `json:"reason,omitempty"`
	// Action is what the server's owner does about it ("" when there is nothing to do).
	Action string `json:"action,omitempty"`
	// NextProbeAt is when Champion tries again on its own (faults only).
	NextProbeAt time.Time `json:"nextProbeAt,omitempty"`
}

// RoleConfigReader is optionally implemented by the RoleAssigner: the role currently configured
// for a guild ("" = none). With it, an unconfigured server is never asked about, and a changed
// configuration is tried at once.
type RoleConfigReader interface {
	ConfiguredVerifiedRole(ctx context.Context, guildID int64) (string, error)
}

type roleGuildState struct {
	status    string
	reason    string
	since     time.Time
	role      string // the configured role the status is about ("" = not known)
	nextProbe time.Time
}

type roleHealthBook struct {
	mu     sync.Mutex
	guilds map[int64]*roleGuildState
	// configured is the role last read from each guild's configuration (RoleConfigReader).
	configured map[int64]string
	now        func() time.Time
}

func (b *roleHealthBook) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

// roleHealthAction is the owner's one action for a status.
func roleHealthAction(status, reason string) string {
	switch reason {
	case RoleReasonMissingManageRoles:
		return "Give Champion the Manage Roles permission in Server Settings > Roles."
	case RoleReasonAboveChampion:
		return "Move Champion's role above the Verified role in Server Settings > Roles."
	case RoleReasonManaged:
		return "The configured Verified role belongs to Discord or another bot, so nobody can assign it. Choose a normal role with /setup verified-role."
	}
	switch status {
	case RoleHealthMissing:
		return "The configured Verified role was deleted. Choose a role again with /setup verified-role."
	case RoleHealthNotAssignable:
		return "Give Champion the Manage Roles permission and move Champion's role above the Verified role in Server Settings > Roles."
	default:
		return ""
	}
}

// roleHealthOf maps an assignment result to the server-wide status it proves ("" = it says
// nothing about the server: a member-specific or transient failure).
func roleHealthOf(err error) string {
	switch {
	case err == nil:
		return RoleHealthOK
	case errors.Is(err, ErrRoleNotConfigured):
		return RoleHealthNotConfigured
	case errors.Is(err, ErrRoleMissing):
		return RoleHealthMissing
	case errors.Is(err, ErrRoleNotAssignable):
		return RoleHealthNotAssignable
	default:
		return ""
	}
}

// note records what an attempt proved about the guild and logs each change of status once.
func (b *roleHealthBook) note(guildID int64, status, reason string) {
	if status == "" {
		return
	}
	b.mu.Lock()
	if b.guilds == nil {
		b.guilds = make(map[int64]*roleGuildState)
	}
	now := b.clock()
	st := b.guilds[guildID]
	prev, prevReason := "", ""
	if st != nil {
		prev, prevReason = st.status, st.reason
	}
	faulted := status == RoleHealthMissing || status == RoleHealthNotAssignable
	if st == nil || prev != status {
		st = &roleGuildState{status: status, since: now, role: b.configured[guildID]}
		b.guilds[guildID] = st
	}
	st.reason = reason
	if faulted {
		st.nextProbe = now.Add(roleFaultProbeEvery)
	} else {
		st.nextProbe = time.Time{}
	}
	b.mu.Unlock()
	if prev == status && prevReason == reason {
		return // already said
	}
	switch {
	case faulted:
		slog.Warn("component=link", "event", "verified_role_fault", "guild", guildID, "status", status, "reason", reason, "was", prev,
			"action", roleHealthAction(status, reason), "msg", "verified links keep waiting for their role; nothing else is assigned")
	case status == RoleHealthNotConfigured:
		slog.Info("component=link", "event", "verified_role_not_configured", "guild", guildID, "was", prev,
			"msg", "no Verified role is configured for this server; links verify without one")
	case prev == RoleHealthMissing || prev == RoleHealthNotAssignable || prev == RoleHealthNotConfigured:
		slog.Info("component=link", "event", "verified_role_recovered", "guild", guildID, "was", prev)
	}
}

// configChanged forgets a guild's status when its configured role is no longer the one the
// status was about, so the new configuration is tried at once.
func (b *roleHealthBook) configChanged(guildID int64, role string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.configured == nil {
		b.configured = make(map[int64]string)
	}
	b.configured[guildID] = role
	st := b.guilds[guildID]
	if st == nil || st.role == role {
		return
	}
	if st.role == "" || (st.status != RoleHealthMissing && st.status != RoleHealthNotAssignable) {
		st.role = role // first time the role is known, or nothing standing to forget
		return
	}
	// The fault was about another role. It stands until an attempt with the new one says
	// otherwise, but that attempt is due now, and for everything waiting.
	st.role, st.nextProbe = role, time.Time{}
	slog.Info("component=link", "event", "verified_role_configuration_changed", "guild", guildID, "was", st.status)
}

// waiting reports that the guild has a standing fault whose next probe is not due.
func (b *roleHealthBook) waiting(guildID int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.guilds[guildID]
	if st == nil || (st.status != RoleHealthMissing && st.status != RoleHealthNotAssignable) {
		return false
	}
	return b.clock().Before(st.nextProbe)
}

// probing reports that the guild has a standing fault whose scheduled probe is due (as opposed
// to a configuration that just changed, which is tried in full).
func (b *roleHealthBook) probing(guildID int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.guilds[guildID]
	return st != nil && (st.status == RoleHealthMissing || st.status == RoleHealthNotAssignable) && !st.nextProbe.IsZero()
}

// RoleHealth is the verified-role status of guildID as last proven by an attempt (ok=false
// while nothing is known yet).
func (s *LinkVerificationService) RoleHealth(guildID int64) (RoleHealth, bool) {
	if s == nil {
		return RoleHealth{}, false
	}
	s.roleHealth.mu.Lock()
	defer s.roleHealth.mu.Unlock()
	st := s.roleHealth.guilds[guildID]
	if st == nil {
		return RoleHealth{}, false
	}
	return RoleHealth{Status: st.status, Since: st.since, Reason: st.reason, Action: roleHealthAction(st.status, st.reason), NextProbeAt: st.nextProbe}, true
}

// RoleConfigurationChanged tells the service that guildID's Verified role was just configured
// or changed: the next reconcile tries at once, for every waiting link. A standing fault stays
// reported until that attempt succeeds.
func (s *LinkVerificationService) RoleConfigurationChanged(guildID int64) {
	if s == nil {
		return
	}
	s.roleHealth.mu.Lock()
	if st := s.roleHealth.guilds[guildID]; st != nil {
		st.role, st.nextProbe = "", time.Time{}
	}
	delete(s.roleHealth.configured, guildID)
	s.roleHealth.mu.Unlock()
}
