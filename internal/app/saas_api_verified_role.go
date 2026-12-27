package app

import (
	"context"
	"time"

	"github.com/yourname/dayz-killfeed/internal/linking"
)

// VerifiedRoleFault is the verifiedRole block of GET .../channels/layout: present only for a
// manager, and only while the Discord server's configured Verified role cannot be assigned
// (ROLE_MISSING or ROLE_NOT_ASSIGNABLE). A server that chose not to configure a role, a healthy
// one and one nothing is known about yet all leave it out: absence is not a claim of health.
type VerifiedRoleFault struct {
	Status string `json:"status"`
	// Reason refines ROLE_NOT_ASSIGNABLE (linking.RoleReason*); left out when it is not known.
	Reason      string `json:"reason,omitempty"`
	Since       string `json:"since"`
	Action      string `json:"action"`
	NextRetryAt string `json:"nextRetryAt,omitempty"`
}

// layoutVerifiedRoleStatus is the last proven Verified-role status of the installation's Discord
// server, for a manager ("" = not a manager, or nothing proven since the process started). Unlike
// the fault block it also says OK and NOT_CONFIGURED: links verify without a role, which is a
// choice and not a problem, and the page says so instead of staying silent.
func (a *App) layoutVerifiedRoleStatus(guildRowID int64) string {
	if a.LinkService == nil {
		return ""
	}
	health, known := a.LinkService.RoleHealth(guildRowID)
	if !known {
		return ""
	}
	return health.Status
}

// layoutVerifiedRole reports the standing Verified-role fault of the installation's own Discord
// server to a manager. It reads in-memory state only; it asks Discord nothing.
func (a *App) layoutVerifiedRole(ctx context.Context, organizationID, installationID int64, manager bool) *VerifiedRoleFault {
	if !manager || a.LinkService == nil {
		return nil
	}
	loaded, _, errCode, _ := a.loadInstallationGuildSnowflake(ctx, organizationID, installationID)
	if errCode != "" || loaded == nil {
		return nil
	}
	health, known := a.LinkService.RoleHealth(loaded.guildRowID)
	if !known || (health.Status != linking.RoleHealthMissing && health.Status != linking.RoleHealthNotAssignable) {
		return nil
	}
	out := &VerifiedRoleFault{Status: health.Status, Reason: health.Reason, Since: health.Since.UTC().Format(time.RFC3339), Action: health.Action}
	if !health.NextProbeAt.IsZero() {
		out.NextRetryAt = health.NextProbeAt.UTC().Format(time.RFC3339)
	}
	return out
}
