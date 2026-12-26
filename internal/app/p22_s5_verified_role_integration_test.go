//go:build integration

package app

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/linking"
)

// Phase 2.2, section 5: a Verified role that cannot be assigned is shown to the managers of the
// Discord server it belongs to, with its one action - and to nobody else.

type p22RoleAnswer struct{ err error }

func (p *p22RoleAnswer) AssignVerifiedRole(context.Context, int64, string) error { return p.err }

type p22DueLinks struct{ users []string }

func (p22DueLinks) MarkRoleSynced(context.Context, int64, string, string, string) error { return nil }
func (p p22DueLinks) ListRoleSyncDue(context.Context, int64, int, time.Duration, int) ([]string, error) {
	return p.users, nil
}

func TestP22VerifiedRoleFaultIsShownToItsManagersOnlyPostgres(t *testing.T) {
	w := newP22World(t)
	a, ctx := w.a, context.Background()
	a.AdminAlerts = discord.NewAdminAlertPublisher(&p22Sender{sent: map[string]int{}}, a.ChannelRoutes) // fault tracking runs, as in production
	guildRowID := mustGuildRowID(t, a, w.guild)
	answer := &p22RoleAnswer{}
	a.LinkService = linking.NewService(nil, linking.RoleAssigner(answer), linking.RoleSyncRepository(p22DueLinks{users: []string{"member-1"}}))

	layout := func(f installationFixture) *VerifiedRoleFault {
		return p21Layout(t, a, f.OrgID, f.InstallationID, f.OwnerDiscordID).VerifiedRole
	}
	// Nothing known yet: nothing is claimed.
	if got := layout(w.f); got != nil {
		t.Fatalf("before any attempt: %+v", got)
	}
	// No role configured is a choice, not a fault.
	answer.err = fmt.Errorf("%w; run /setup verified-role", linking.ErrRoleNotConfigured)
	_, _ = a.LinkService.ReconcileRoles(ctx, guildRowID, 10)
	if got := layout(w.f); got != nil {
		t.Fatalf("an unconfigured role is not a fault: %+v", got)
	}
	// The configured role is above Champion's.
	answer.err = fmt.Errorf("assign: %w", linking.ErrRoleNotAssignable)
	_, _ = a.LinkService.ReconcileRoles(ctx, guildRowID, 10)
	got := layout(w.f)
	if got == nil || got.Status != linking.RoleHealthNotAssignable || got.Action == "" || got.Since == "" || got.NextRetryAt == "" {
		t.Fatalf("the manager sees the fault and its action: %+v", got)
	}
	// Another customer's manager sees nothing of it.
	if other := layout(w.other); other != nil {
		t.Fatalf("another customer is shown this server's role fault: %+v", other)
	}
	// Fixed in Discord: the next probe succeeds and the block is gone.
	answer.err = nil
	a.LinkService.RoleConfigurationChanged(guildRowID)
	if n, _ := a.LinkService.ReconcileRoles(ctx, guildRowID, 10); n != 1 {
		t.Fatalf("the waiting link gets its role, got %d", n)
	}
	if got := layout(w.f); got != nil {
		t.Fatalf("after the repair: %+v", got)
	}
}
