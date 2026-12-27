package linking

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// Phase 2.2, section 5: the Verified role of a Discord server. Fakes only.

// p22RoleSync is an in-memory RoleSyncRepository: every link is due until it is ASSIGNED or
// MEMBER_GONE (the per-link backoff is the repository's; these tests are about the per-server
// behaviour above it).
type p22RoleSync struct {
	mu       sync.Mutex
	links    map[int64][]string // guild -> discord users with a verified link
	status   map[string]string  // "guild/user" -> status
	attempts map[string]int     // "guild/user" -> marks that count as an attempt
}

func newP22RoleSync() *p22RoleSync {
	return &p22RoleSync{links: map[int64][]string{}, status: map[string]string{}, attempts: map[string]int{}}
}

func (r *p22RoleSync) add(guild int64, users ...string) {
	r.links[guild] = append(r.links[guild], users...)
}

func (r *p22RoleSync) MarkRoleSynced(_ context.Context, guildID int64, discordUserID, status, _ string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := fmt.Sprintf("%d/%s", guildID, discordUserID)
	r.status[key] = status
	if status == RoleSyncFailed || status == RoleSyncMemberGone {
		r.attempts[key]++
	}
	return nil
}

func (r *p22RoleSync) ListRoleSyncDue(_ context.Context, guildID int64, _ int, _ time.Duration, limit int) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, u := range r.links[guildID] {
		if st := r.status[fmt.Sprintf("%d/%s", guildID, u)]; st == RoleSyncAssigned || st == RoleSyncMemberGone {
			continue
		}
		if len(out) < limit {
			out = append(out, u)
		}
	}
	return out, nil
}

func (r *p22RoleSync) spent(guild int64) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for key, c := range r.attempts {
		if strings.HasPrefix(key, fmt.Sprintf("%d/", guild)) {
			n += c
		}
	}
	return n
}

// p22Roles is the Discord side: per guild, the role that is configured and what Discord
// answers when Champion assigns it. It records every (guild, user, role) it was asked for.
type p22Roles struct {
	mu         sync.Mutex
	configured map[int64]string
	answer     map[string]error // role -> refusal
	assigned   []string         // "guild/user/role"
}

func (p *p22Roles) AssignVerifiedRole(_ context.Context, guildID int64, discordUserID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	role := p.configured[guildID]
	if role == "" {
		return fmt.Errorf("%w; run /setup verified-role", ErrRoleNotConfigured)
	}
	p.assigned = append(p.assigned, fmt.Sprintf("%d/%s/%s", guildID, discordUserID, role))
	return p.answer[role]
}

func (p *p22Roles) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.assigned)
}

func (p *p22Roles) set(guild int64, role string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.configured[guild] = role
}

// p22RolesWithConfig is p22Roles that can also be asked what is configured (the production
// assigner can).
type p22RolesWithConfig struct{ *p22Roles }

func (p p22RolesWithConfig) ConfiguredVerifiedRole(_ context.Context, guildID int64) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.configured[guildID], nil
}

// p22CaptureLogs collects this test's log records.
func p22CaptureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	var mu sync.Mutex
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&p22LockedWriter{buf: &buf, mu: &mu}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

type p22LockedWriter struct {
	buf *bytes.Buffer
	mu  *sync.Mutex
}

func (w *p22LockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func p22Lines(buf *bytes.Buffer, contains ...string) int {
	n := 0
	for _, line := range strings.Split(buf.String(), "\n") {
		ok := line != ""
		for _, c := range contains {
			ok = ok && strings.Contains(line, c)
		}
		if ok {
			n++
		}
	}
	return n
}

// Reproduction (it uses nothing Phase 2.2 added). A server that chose not to configure a
// Verified role has verified links waiting. On the baseline every reconcile pass (one per two
// minutes, per server, for good) wrote the same warning, and the warning did not say which
// server it was about.
func TestP22UnconfiguredVerifiedRoleIsSaidOncePerServerNotPerPass(t *testing.T) {
	logs := p22CaptureLogs(t)
	sync := newP22RoleSync()
	sync.add(7, "u1", "u2", "u3")
	sync.add(8, "u9")
	roles := &p22Roles{configured: map[int64]string{}, answer: map[string]error{}}
	svc := NewService(&linkTestRepository{}, RoleSyncRepository(sync))
	svc.SetRoleAssigner(roles)

	for pass := 0; pass < 30; pass++ { // an hour of passes
		for _, guild := range []int64{7, 8} {
			if n, err := svc.ReconcileRoles(context.Background(), guild, 10); err != nil || n != 0 {
				t.Fatalf("pass %d guild %d: %d %v", pass, guild, n, err)
			}
		}
	}
	if got := p22Lines(logs, "level=WARN"); got != 0 {
		t.Errorf("not configuring a Verified role is a choice, not a warning; %d warnings in 30 passes", got)
	}
	if got := p22Lines(logs, "role"); got > 2 {
		t.Errorf("an unconfigured role is said once per server, got %d lines for 2 servers", got)
	}
	if p22Lines(logs, "guild=7") == 0 || p22Lines(logs, "guild=8") == 0 {
		t.Errorf("the line must say which server it is about:\n%s", logs.String())
	}
	if sync.spent(7)+sync.spent(8) != 0 || roles.calls() != 0 {
		t.Errorf("nothing is assigned and no link attempt is spent: spent=%d calls=%d", sync.spent(7)+sync.spent(8), roles.calls())
	}
}

// --- end of the baseline reproduction ----------------------------------------------------------

func p22RoleService(t *testing.T, withConfig bool) (*LinkVerificationService, *p22Roles, *p22RoleSync, *time.Time) {
	t.Helper()
	sync := newP22RoleSync()
	roles := &p22Roles{configured: map[int64]string{}, answer: map[string]error{}}
	svc := NewService(&linkTestRepository{}, RoleSyncRepository(sync))
	if withConfig {
		svc.SetRoleAssigner(p22RolesWithConfig{roles})
	} else {
		svc.SetRoleAssigner(roles)
	}
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	svc.roleHealth.now = func() time.Time { return now }
	return svc, roles, sync, &now
}

// The three situations are three statuses with different meanings, and only two are faults.
func TestP22VerifiedRoleStatusDistinguishesUnconfiguredFromBroken(t *testing.T) {
	logs := p22CaptureLogs(t)
	svc, roles, sync, _ := p22RoleService(t, true)
	ctx := context.Background()
	sync.add(1, "a")
	sync.add(2, "b")
	sync.add(3, "c")
	sync.add(4, "d")
	roles.set(2, "role-deleted")
	roles.answer["role-deleted"] = fmt.Errorf("assign: %w", ErrRoleMissing)
	roles.set(3, "role-above-bot")
	roles.answer["role-above-bot"] = fmt.Errorf("assign: %w", ErrRoleNotAssignable)
	roles.set(4, "role-good")
	for g := int64(1); g <= 4; g++ {
		_, _ = svc.ReconcileRoles(ctx, g, 10)
	}
	want := map[int64]string{1: RoleHealthNotConfigured, 2: RoleHealthMissing, 3: RoleHealthNotAssignable, 4: RoleHealthOK}
	for g, status := range want {
		h, ok := svc.RoleHealth(g)
		if !ok || h.Status != status {
			t.Errorf("guild %d: status %q (known=%v), want %q", g, h.Status, ok, status)
		}
		faulted := status == RoleHealthMissing || status == RoleHealthNotAssignable
		if faulted != (h.Action != "") || faulted != !h.NextProbeAt.IsZero() {
			t.Errorf("guild %d (%s): an action and a next probe exactly for a fault: %+v", g, status, h)
		}
	}
	if _, ok := svc.RoleHealth(99); ok {
		t.Error("a server nothing is known about has no status (unknown is not healthy)")
	}
	if p22Lines(logs, "level=WARN", "verified_role_fault") != 2 || p22Lines(logs, "level=WARN", "guild=1") != 0 || p22Lines(logs, "level=WARN", "guild=4") != 0 {
		t.Errorf("exactly the two broken servers are warned about:\n%s", logs.String())
	}
	// The only role ever assigned is the configured one, in its own server.
	for _, call := range roles.assigned {
		parts := strings.Split(call, "/")
		var guild int64
		fmt.Sscan(parts[0], &guild)
		if parts[2] != roles.configured[guild] {
			t.Errorf("a role other than the configured one was assigned: %s", call)
		}
	}
}

// A broken role is a server-wide fault: no link's bounded attempts are spent on it, Discord is
// asked for one member per probe interval, and the log says it once.
func TestP22BrokenVerifiedRoleIsProbedAtABoundedRateAndSpendsNoLinkAttempts(t *testing.T) {
	for _, withConfig := range []bool{true, false} {
		t.Run(fmt.Sprintf("config_reader=%v", withConfig), func(t *testing.T) {
			logs := p22CaptureLogs(t)
			svc, roles, sync, now := p22RoleService(t, withConfig)
			ctx := context.Background()
			sync.add(7, "u1", "u2", "u3", "u4", "u5")
			roles.set(7, "role-deleted")
			roles.answer["role-deleted"] = fmt.Errorf("assign: %w", ErrRoleMissing)

			for pass := 0; pass < 30; pass++ { // one hour, a pass every two minutes
				if n, err := svc.ReconcileRoles(ctx, 7, 10); n != 0 || err != nil {
					t.Fatalf("pass %d: %d %v", pass, n, err)
				}
				*now = now.Add(2 * time.Minute)
			}
			if calls := roles.calls(); calls < 2 || calls > 7 {
				t.Errorf("an hour of a standing fault asked Discord %d times, want one probe per %s", calls, roleFaultProbeEvery)
			}
			if sync.spent(7) != 0 {
				t.Errorf("%d link attempts were spent on a server-wide fault", sync.spent(7))
			}
			if got := p22Lines(logs, "verified_role_fault"); got != 1 {
				t.Errorf("the fault is logged once, got %d lines", got)
			}

			// The owner chooses an existing role. With the configuration readable the very
			// next pass delivers everything; without it, the next probe does.
			roles.set(7, "role-new")
			if !withConfig {
				*now = now.Add(roleFaultProbeEvery)
				_, _ = svc.ReconcileRoles(ctx, 7, 10) // the one-member probe
			}
			n, err := svc.ReconcileRoles(ctx, 7, 10)
			if err != nil {
				t.Fatal(err)
			}
			if h, _ := svc.RoleHealth(7); h.Status != RoleHealthOK {
				t.Fatalf("after the repair: %+v (assigned %d)", h, n)
			}
			left, _ := sync.ListRoleSyncDue(ctx, 7, 0, 0, 10)
			if len(left) != 0 {
				t.Errorf("every waiting link gets the role after the repair, %d left", len(left))
			}
			if p22Lines(logs, "verified_role_recovered") != 1 {
				t.Errorf("the recovery is logged once:\n%s", logs.String())
			}
		})
	}
}

// One server's fault is that server's: another server is delivered as usual, and a member who
// left is still that member's own result.
func TestP22VerifiedRoleFaultIsScopedToItsServer(t *testing.T) {
	svc, roles, sync, _ := p22RoleService(t, true)
	ctx := context.Background()
	sync.add(7, "u1")
	sync.add(8, "v1", "v2")
	roles.set(7, "role-above-bot")
	roles.answer["role-above-bot"] = fmt.Errorf("assign: %w", ErrRoleNotAssignable)
	roles.set(8, "role-good")
	_, _ = svc.ReconcileRoles(ctx, 7, 10)
	if n, _ := svc.ReconcileRoles(ctx, 8, 10); n != 2 {
		t.Fatalf("the healthy server delivered %d of 2 roles", n)
	}
	if h, _ := svc.RoleHealth(8); h.Status != RoleHealthOK {
		t.Fatalf("server 8: %+v", h)
	}
	if h, _ := svc.RoleHealth(7); h.Status != RoleHealthNotAssignable {
		t.Fatalf("server 7: %+v", h)
	}
	// Unconfiguring the role ends the fault: it becomes the owner's choice.
	roles.set(7, "")
	_, _ = svc.ReconcileRoles(ctx, 7, 10)
	if h, _ := svc.RoleHealth(7); h.Status != RoleHealthNotConfigured || h.Action != "" {
		t.Fatalf("server 7 after the role was unconfigured: %+v", h)
	}
	// A member who left is a per-link result and proves nothing about the server.
	sync.add(8, "gone")
	roles.answer["role-good"] = fmt.Errorf("assign: %w", ErrMemberNotInGuild)
	_, _ = svc.ReconcileRoles(ctx, 8, 10)
	if h, _ := svc.RoleHealth(8); h.Status != RoleHealthOK {
		t.Fatalf("a member who left changed the server's status: %+v", h)
	}
	if sync.status["8/gone"] != RoleSyncMemberGone {
		t.Fatalf("the member who left is recorded as such, got %q", sync.status["8/gone"])
	}
}

// RoleConfigurationChanged (called when /setup changes the role) makes the next pass try at once.
func TestP22ChangedConfigurationIsTriedAtOnce(t *testing.T) {
	svc, roles, sync, _ := p22RoleService(t, false)
	ctx := context.Background()
	sync.add(7, "u1", "u2")
	roles.set(7, "role-deleted")
	roles.answer["role-deleted"] = fmt.Errorf("assign: %w", ErrRoleMissing)
	_, _ = svc.ReconcileRoles(ctx, 7, 10)
	_, _ = svc.ReconcileRoles(ctx, 7, 10)
	if roles.calls() != 1 {
		t.Fatalf("a standing fault is not asked again inside its interval: %d calls", roles.calls())
	}
	roles.set(7, "role-new")
	svc.RoleConfigurationChanged(7)
	if n, _ := svc.ReconcileRoles(ctx, 7, 10); n != 2 {
		t.Fatalf("after the configuration changed, both links get the role at once; got %d", n)
	}
}

// Phase 2.3: the reason of a refusal reaches the owner's action, a changed reason is said once,
// and the status, its start and the bounded probing are those of the same standing fault.
func TestP23RoleRefusalReasonNamesTheOneAction(t *testing.T) {
	logs := p22CaptureLogs(t)
	at := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	b := &roleHealthBook{now: func() time.Time { return at }}
	s := &LinkVerificationService{}
	refused := func(reason string) error {
		return fmt.Errorf("assign: %w", &RoleNotAssignableError{Reason: reason, Err: errors.New("HTTP 403")})
	}
	if err := refused(RoleReasonAboveChampion); !errors.Is(err, ErrRoleNotAssignable) {
		t.Fatal("a refusal with a reason is still ErrRoleNotAssignable")
	}
	s.roleHealth.now = b.now
	seen := map[string]bool{}
	for _, reason := range []string{RoleReasonMissingManageRoles, RoleReasonAboveChampion, RoleReasonManaged} {
		for i := 0; i < 3; i++ {
			s.roleHealth.note(7, roleHealthOf(refused(reason)), roleReasonOf(refused(reason)))
		}
		h, ok := s.RoleHealth(7)
		if !ok || h.Status != RoleHealthNotAssignable || h.Reason != reason || h.Action == "" || seen[h.Action] || !h.Since.Equal(at) {
			t.Fatalf("%s: %+v", reason, h)
		}
		seen[h.Action] = true
	}
	if n := p22Lines(logs, "verified_role_fault"); n != 3 {
		t.Fatalf("each reason is said once, got %d lines", n)
	}
	s.roleHealth.note(7, RoleHealthOK, "")
	if h, _ := s.RoleHealth(7); h.Reason != "" || h.Action != "" {
		t.Fatalf("a recovered role keeps no reason: %+v", h)
	}
}
