package discord

import (
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/linking"
)

// Phase 2.3, section 2: what the counter may call verified. A rename that worked on the channel
// the counter showed before is not evidence for the one it shows now.
func TestP23CounterVerificationBelongsToTheBoundChannel(t *testing.T) {
	f := newP22Voice()
	c := p22Counter(f, "vc-1")
	reading := CounterReading{Count: 3, Slots: 10, Known: true}
	if err := c.Reconcile(reading); err != nil {
		t.Fatal(err)
	}
	first := c.Health()
	if first.VerifiedAt == nil {
		t.Fatalf("an accepted rename verifies the bound channel: %+v", first)
	}

	// Bound to a channel that was deleted: faulted, and never verified.
	f.setFail("vc-2", restErr(404, 10003, ""))
	c.SetChannelID("vc-2")
	if h := c.Health(); h.VerifiedAt != nil {
		t.Fatalf("a rebind carries no verification over: %+v", h)
	}
	_ = c.Reconcile(reading)
	h := c.Health()
	if h.State != "CONFIG_FAULT" || h.FaultClass != CounterFaultUnknownChannel || h.VerifiedAt != nil {
		t.Fatalf("a deleted channel is faulted and was never verified: %+v", h)
	}
	if h.LastSuccessAt.IsZero() {
		t.Fatal("setup: the counter's own last success is the old channel's, which is why VerifiedAt exists")
	}

	// Bound to a channel that already shows the wanted name: reading it is the proof, no rename.
	f.names["vc-3"] = reading.Name()
	c.SetChannelID("vc-3")
	if err := c.Reconcile(reading); err != nil {
		t.Fatal(err)
	}
	if h := c.Health(); h.VerifiedAt == nil || h.State != "OK" || f.editCount("vc-3") != 0 {
		t.Fatalf("a channel that shows the wanted name is verified by the read: %+v edits=%d", h, f.editCount("vc-3"))
	}
	c.Stop()
	if h := c.Health(); h.State != "UNBOUND" {
		t.Fatalf("a stopped counter claims nothing: %+v", h)
	}
}

// Two servers' counters share nothing: one on a deleted channel does not delay, rename or fault
// the other, and is itself called at most once per probe interval.
func TestP23OneFailingCounterLeavesTheOtherCurrent(t *testing.T) {
	f := newP22Voice()
	bad, good := p22Counter(f, "vc-bad"), p22Counter(f, "vc-good")
	f.setFail("vc-bad", restErr(404, 10003, ""))
	for n := 1; n <= 5; n++ {
		r := CounterReading{Count: n, Slots: 10, Known: true}
		_ = bad.Reconcile(r)
		bad.Publish(r)
		if err := good.Reconcile(r); err != nil {
			t.Fatal(err)
		}
		if got := f.name("vc-good"); got != r.Name() {
			t.Fatalf("the healthy counter shows %q, want %q", got, r.Name())
		}
	}
	if !bad.Faulted() || good.Faulted() {
		t.Fatalf("faulted: bad=%v good=%v", bad.Faulted(), good.Faulted())
	}
	if calls := f.calls("vc-bad"); calls != 1 {
		t.Fatalf("a faulted counter waits for its probe, got %d calls for five readings", calls)
	}
	if h := good.Health(); h.VerifiedAt == nil || time.Since(*h.VerifiedAt) > time.Minute {
		t.Fatalf("the healthy counter stays verified: %+v", h)
	}
}

// Discord answers "missing permissions" for two different owner tasks; the server's roles tell
// them apart. What they do not explain is not guessed.
func TestP23VerifiedRoleRefusalSaysWhy(t *testing.T) {
	const guild = "g1"
	manage, admin := int64(discordgo.PermissionManageRoles), int64(discordgo.PermissionAdministrator)
	roles := func(botPerms int64, botPos, targetPos int, managed bool) []*discordgo.Role {
		return []*discordgo.Role{{ID: guild, Position: 0}, {ID: "bot", Position: botPos, Permissions: botPerms}, {ID: "verified", Position: targetPos, Managed: managed}}
	}
	for _, tc := range []struct {
		name  string
		roles []*discordgo.Role
		want  string
	}{
		{"no Manage Roles", roles(0, 5, 2, false), linking.RoleReasonMissingManageRoles},
		{"role above Champion", roles(manage, 2, 5, false), linking.RoleReasonAboveChampion},
		{"administrator, role above Champion", roles(admin, 2, 5, false), linking.RoleReasonAboveChampion},
		{"role of another bot", roles(manage, 5, 2, true), linking.RoleReasonManaged},
		{"everything looks right", roles(manage, 5, 2, false), ""},
		{"role not listed", roles(manage, 5, 2, false)[:2], ""},
	} {
		if got := roleRefusalReason(tc.roles, []string{"bot"}, guild, "verified"); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
