//go:build integration

package app

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/autopilot"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The approver check itself, with nothing faked but Discord's answer about the member's roles:
// it agrees with the approval endpoint about who may approve, it follows the member's roles as
// they are now, and it answers "unknown" - never "yes" - when a source cannot be read.
func TestAP2RealApproverCheckAgreesWithTheApprovalEndpoint(t *testing.T) {
	ctx := context.Background()
	w := newPH16World(t)
	w.a.autopilotHooks.approver = nil
	w.a.ServerPanels = repository.NewServerPanelRepository(w.a.DB.Pool)
	forget := func() {
		w.a.discordRoleCacheMu.Lock()
		w.a.discordRoleCache = nil
		w.a.discordRoleCacheMu.Unlock()
	}
	admin := syncUser(t, w.a, fmt.Sprintf("ap2-admin-%d", time.Now().UnixNano()), "Admin").DiscordUserID
	w.mapRole(admin, "role-ap2-admin", "ADMINISTRATOR")
	mod := syncUser(t, w.a, fmt.Sprintf("ap2-mod-%d", time.Now().UnixNano()), "Mod").DiscordUserID
	w.mapRole(mod, "role-ap2-mod", "MODERATOR")
	stranger := syncUser(t, w.a, fmt.Sprintf("ap2-none-%d", time.Now().UnixNano()), "Nobody").DiscordUserID
	w.savePolicy(raidPolicy(false))
	w.mode("ASSISTED")
	w.evalAt("2026-03-13 14:00")
	p := w.proposalFor(ap2Reminder60)
	if p == nil {
		t.Fatal("fixture: the reminder must be proposed")
	}
	// Whoever the endpoint refuses, the check refuses; whoever it accepts, the check accepts.
	for _, actor := range []struct {
		name, id string
	}{{"a member with no role", stranger}, {"moderator", mod}, {"administrator", admin}} {
		forget()
		state, _ := w.a.autopilotApprover(ctx, w.target(), autopilot.ActionRaidReminder, actor.id)
		code := w.decide(actor.id, p.ID, true, p.Fingerprint)
		if (code == http.StatusOK) != (state == autopilot.Yes) {
			t.Fatalf("%s: the endpoint answered %d and the check %v; they must agree", actor.name, code, state)
		}
		t.Logf("%s: endpoint %d, check %v", actor.name, code, state)
	}
	if st := w.proposal(ap2Reminder60); st != autopilot.ProposalApproved {
		t.Fatalf("the administrator's approval stands, proposal is %s", st)
	}
	if state, _ := w.a.autopilotApprover(ctx, w.target(), autopilot.ActionRaidReminder, w.f.OwnerDiscordID); state != autopilot.Yes {
		t.Fatalf("the organization's owner may approve, got %v", state)
	}
	// The administrator's role is taken away before the reminder is due.
	c := ap2Begin(t, w, "real approver check: reminder approved ahead by an administrator")
	held := w.verifier.memberRoles[w.f.DiscordGuildID][admin]
	w.verifier.memberRoles[w.f.DiscordGuildID][admin] = nil
	forget()
	w.evalAt("2026-03-13 17:00")
	w.evalAt("2026-03-13 17:02")
	c.row(ap2Reminder60, "approver's role removed before the due time", "NO_CLAIM", "none")
	if c.outside() != 0 || w.proposal(ap2Reminder60) != autopilot.ProposalApproved {
		t.Fatalf("nothing is sent and the approval is not consumed: %d sent, proposal %s", c.outside(), w.proposal(ap2Reminder60))
	}
	// Discord cannot be asked: unknown, and unknown does not send.
	verifier := w.a.saasDiscordVerifier
	w.a.saasDiscordVerifier = nil
	forget()
	if state, _ := w.a.autopilotApprover(ctx, w.target(), autopilot.ActionRaidReminder, admin); state != autopilot.Unknown {
		t.Fatalf("with Discord unavailable the answer is unknown, got %v", state)
	}
	w.evalAt("2026-03-13 17:04")
	c.row(ap2Reminder60, "Discord cannot be asked about the approver", "NO_CLAIM", "authorization unknown: fails closed")
	w.a.saasDiscordVerifier = verifier
	panels := w.a.ServerPanels
	w.a.ServerPanels = nil
	if state, _ := w.a.autopilotApprover(ctx, w.target(), autopilot.ActionRaidReminder, w.f.OwnerDiscordID); state != autopilot.Unknown {
		t.Fatalf("with staff permissions unavailable the answer is unknown even for the owner, got %v", state)
	}
	w.a.ServerPanels = panels
	if c.outside() != 0 {
		t.Fatalf("nothing is sent while the approver cannot be verified: %d", c.outside())
	}
	// The role is back inside the reminder's ten minutes: it is sent, once, on the same approval.
	w.verifier.memberRoles[w.f.DiscordGuildID][admin] = held
	forget()
	w.evalAt("2026-03-13 17:06")
	w.evalAt("2026-03-13 17:08")
	c.row(ap2Reminder60, "approver holds the role again, inside the reminder's time", repository.EffectDone, "none")
	if c.outside() != 1 {
		t.Fatalf("the reminder is sent once, got %d", c.outside())
	}
}
