//go:build integration

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
)

// Phase 2.2, section 2, continued: the policy itself (the reproduction and the test world are in
// p22_s2_alerts_privacy_integration_test.go).

// A staff-only channel is accepted, by every definition of staff the product already has, and
// nothing else is.
func TestP22StaffOnlyAlertsChannelIsAcceptedPostgres(t *testing.T) {
	w := newP22World(t)
	a, ctx := w.a, context.Background()
	owner := mustAppUserID(t, a, w.f.OwnerDiscordID)

	// A private channel: token, confirmation, route moved - and Discord was asked each time,
	// never a cache.
	good := w.preview(w.private2)
	if len(good.Blockers) != 0 || len(good.Warnings) != 0 || good.ConfirmToken == "" || good.AlertsAudience == nil || good.AlertsAudience.State != discord.StaffAudienceStaffOnly {
		t.Fatalf("private channel preview = %+v", good)
	}
	if rr := w.repair(w.f.OwnerDiscordID, w.f, "ADMIN_ALERTS", w.private2, good.ConfirmToken); rr.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", rr.Code, rr.Body.String())
	}
	if got := w.routes(w.f)["ADMIN_ALERTS"].ChannelID; got != w.private2 {
		t.Fatalf("a confirmed repair to a staff-only channel moves the route, got %s", got)
	}
	if calls, fresh := p22AudienceCalls(w.v, w.private2); calls != 2 || fresh != 2 {
		t.Fatalf("the preview and the confirmation each ask Discord afresh: calls=%d fresh=%d", calls, fresh)
	}
	// The same through a direct save.
	if rr := saveChannelRoutes(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID, map[string]string{"ADMIN_ALERTS": w.private}); rr.Code != http.StatusOK {
		t.Fatalf("saving a staff-only channel: %d %s", rr.Code, rr.Body.String())
	}
	// A save that leaves the route where it is does not ask again (every send does).
	before, _ := p22AudienceCalls(w.v, w.private)
	if rr := saveChannelRoutes(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID, map[string]string{"ADMIN_ALERTS": w.private, "KILLFEED": w.kill}); rr.Code != http.StatusOK {
		t.Fatalf("saving unchanged routes: %d %s", rr.Code, rr.Body.String())
	}
	if after, _ := p22AudienceCalls(w.v, w.private); after != before {
		t.Fatalf("an unchanged staff alerts route is not re-checked by a save: %d -> %d", before, after)
	}

	// A hidden channel opened to one role. Staff by Discord's own rights: accepted.
	p22AllowRole(w.v, w.hidden, w.roleAdmin)
	if got := w.preview(w.hidden); len(got.Blockers) != 0 || got.ConfirmToken == "" {
		t.Fatalf("a channel open only to an Administrator role is staff-only: %+v", got)
	}
	// A moderator role with no Discord management rights is not staff until the owner maps it.
	p22AllowRole(w.v, w.hidden, w.roleMod)
	got := w.preview(w.hidden)
	if !p22Has(got.Blockers, p22BlockNotStaffOnly) || got.ConfirmToken != "" || got.AlertsAudience == nil ||
		got.AlertsAudience.Reason != discord.AudienceRoleCanView || len(got.AlertsAudience.Roles) != 1 || got.AlertsAudience.Roles[0] != "Moderators" || got.AlertsAudience.Explanation == "" {
		t.Fatalf("an unmapped moderator role: %+v audience=%+v", got, got.AlertsAudience)
	}
	if len(got.Warnings) != 0 {
		t.Fatalf("the 'everyone can read it' warning is only for a channel everyone can read: %v", got.Warnings)
	}
	// Mapped as GATEKEEPER (below the level that reads staff data): still not staff.
	if _, err := a.Permissions.Set(ctx, w.f.InstallationID, w.roleMod, "GATEKEEPER", owner); err != nil {
		t.Fatal(err)
	}
	if got := w.preview(w.hidden); !p22Has(got.Blockers, p22BlockNotStaffOnly) || got.ConfirmToken != "" {
		t.Fatalf("a GATEKEEPER role is not a staff alerts reader: %+v", got)
	}
	// Mapped as MODERATOR on the Staff page: staff.
	if _, err := a.Permissions.Set(ctx, w.f.InstallationID, w.roleMod, "MODERATOR", owner); err != nil {
		t.Fatal(err)
	}
	if got := w.preview(w.hidden); len(got.Blockers) != 0 || got.ConfirmToken == "" {
		t.Fatalf("a role mapped as MODERATOR is staff: %+v", got)
	}
	// The mapping belongs to this installation: another customer's mapping of the same role id
	// would not count, and this one does not make the ordinary player role staff.
	p22AllowRole(w.v, w.hidden, w.rolePlayer)
	if got := w.preview(w.hidden); !p22Has(got.Blockers, p22BlockNotStaffOnly) || got.AlertsAudience.Roles[0] != "Survivor" {
		t.Fatalf("a broad role next to staff roles: %+v", got)
	}
	p22AllowRole(w.v, w.hidden, "")

	// Members added by name.
	if w.v.memberRoles == nil {
		w.v.memberRoles = map[string]map[string][]string{}
	}
	w.v.memberRoles[w.guild] = map[string][]string{"user-admin": {w.roleAdmin}, "user-player": {w.rolePlayer}}
	p22AllowMember(w.v, w.hidden, "user-admin")
	if got := w.preview(w.hidden); len(got.Blockers) != 0 || got.ConfirmToken == "" {
		t.Fatalf("a staff member added by name: %+v", got)
	}
	p22AllowMember(w.v, w.hidden, "user-player")
	if got := w.preview(w.hidden); !p22Has(got.Blockers, p22BlockNotStaffOnly) || got.ConfirmToken != "" || got.AlertsAudience.Reason != discord.AudienceMemberCanView {
		t.Fatalf("an ordinary member added by name: %+v", got)
	}

	// Discord cannot be asked: unverified is refused exactly like public.
	p22AudienceDown(w.v, w.private2, true)
	unchanged := w.pin()
	down := w.preview(w.private2)
	if !p22Has(down.Blockers, p22BlockUnverified) || down.ConfirmToken != "" || down.AlertsAudience == nil || down.AlertsAudience.State != discord.StaffAudienceUnverified {
		t.Fatalf("an unverifiable channel: %+v", down)
	}
	if rr := saveChannelRoutes(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID, map[string]string{"ADMIN_ALERTS": w.private2}); rr.Code != http.StatusBadRequest {
		t.Fatalf("saving an unverifiable channel: %d", rr.Code)
	} else if got := decodeBody[apiErrorEnvelope](t, rr).Error; got.Code != p22BlockUnverified || got.Message == "" {
		t.Fatalf("the refusal names its reason: %+v", got)
	}
	unchanged("an unverifiable channel")
}

// Every refusal: who asked, what changed in between, and that nothing was written.
func TestP22AlertsRepairRefusalsWriteNothingPostgres(t *testing.T) {
	w := newP22World(t)
	a, ctx := w.a, context.Background()
	unchanged := w.pin()

	// An unauthorized actor never learns the channel's audience, and cannot confirm.
	member := syncUser(t, a, fmt.Sprintf("p22-member-%d", time.Now().UnixNano()), "Member")
	if _, err := a.DB.Pool.Exec(ctx, `INSERT INTO organization_members(organization_id, user_id, role) VALUES($1,$2,'MEMBER')`, w.f.OrgID, mustAppUserID(t, a, member.DiscordUserID)); err != nil {
		t.Fatal(err)
	}
	tok := w.preview(w.private2).ConfirmToken
	if tok == "" {
		t.Fatal("setup: a staff-only channel previews with a token")
	}
	asked, _ := p22AudienceCalls(w.v, w.private2)
	for name, rr := range map[string]*httptest.ResponseRecorder{
		"member preview":         w.repair(member.DiscordUserID, w.f, "ADMIN_ALERTS", w.private2, ""),
		"member confirm":         w.repair(member.DiscordUserID, w.f, "ADMIN_ALERTS", w.private2, tok),
		"other customer preview": w.repair(w.other.OwnerDiscordID, w.f, "ADMIN_ALERTS", w.private2, ""),
		"other customer confirm": w.repair(w.other.OwnerDiscordID, w.f, "ADMIN_ALERTS", w.private2, tok),
	} {
		if rr.Code != http.StatusForbidden {
			t.Errorf("%s: want 403, got %d %s", name, rr.Code, rr.Body.String())
		}
	}
	if rr := p21RouteRepair(t, a, w.other.OrgID, w.f.InstallationID, w.other.OwnerDiscordID, routeRepairRequest{RouteKey: "ADMIN_ALERTS", ChannelID: w.private2}); rr.Code != http.StatusNotFound {
		t.Errorf("another organization's path: want 404, got %d", rr.Code)
	}
	if now, _ := p22AudienceCalls(w.v, w.private2); now != asked {
		t.Errorf("a refused actor made Champion ask Discord about the channel (%d -> %d)", asked, now)
	}
	if rr := saveChannelRoutes(t, a, w.f.OrgID, w.f.InstallationID, member.DiscordUserID, map[string]string{"ADMIN_ALERTS": w.private2}); rr.Code != http.StatusForbidden {
		t.Errorf("a member cannot save routes: %d", rr.Code)
	}
	unchanged("unauthorized actors")

	// The wrong guild, the wrong type, and a channel the bot cannot post in: each refused for
	// its own reason, before any question of audience, and without a token.
	for _, tc := range []struct{ name, channel, blocker string }{
		{"another server's private channel", w.foreign, RepairBlockChannelNotInGuild},
		{"a private voice channel", w.voice, RepairBlockWrongChannelType},
	} {
		got := w.preview(tc.channel)
		if !p22Has(got.Blockers, tc.blocker) || got.ConfirmToken != "" {
			t.Errorf("%s: want blocker %s and no token, got %+v", tc.name, tc.blocker, got)
		}
	}
	if rr := saveChannelRoutes(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID, map[string]string{"ADMIN_ALERTS": w.foreign}); rr.Code != http.StatusBadRequest {
		t.Errorf("saving another server's channel: %d", rr.Code)
	}
	w.v.missing[w.guild+"|"+w.private2] = []string{"Send Messages"}
	if got := w.preview(w.private2); !p22Has(got.Blockers, RepairBlockMissingPermission) || got.ConfirmToken != "" {
		t.Errorf("missing bot permissions: %+v", got)
	}
	delete(w.v.missing, w.guild+"|"+w.private2)
	unchanged("wrong guild, wrong type, missing permissions")

	// The channel is opened to players between the preview and the confirmation: the
	// confirmation asks again, refuses, writes nothing, and its token is spent.
	tok = w.preview(w.private2).ConfirmToken
	p22AllowRole(w.v, w.private2, w.rolePlayer)
	if rr := w.repair(w.f.OwnerDiscordID, w.f, "ADMIN_ALERTS", w.private2, tok); rr.Code != http.StatusConflict {
		t.Errorf("confirming after the channel was opened: want 409, got %d %s", rr.Code, rr.Body.String())
	}
	p22AllowRole(w.v, w.private2, "")
	if rr := w.repair(w.f.OwnerDiscordID, w.f, "ADMIN_ALERTS", w.private2, tok); rr.Code != http.StatusConflict {
		t.Errorf("a refused confirmation cannot be replayed once the channel is private again: %d", rr.Code)
	}
	unchanged("a confirmation after the channel was opened")

	// Discord stops answering between the preview and the confirmation.
	tok = w.preview(w.private2).ConfirmToken
	p22AudienceDown(w.v, w.private2, true)
	if rr := w.repair(w.f.OwnerDiscordID, w.f, "ADMIN_ALERTS", w.private2, tok); rr.Code != http.StatusConflict {
		t.Errorf("confirming while the audience cannot be verified: want 409, got %d", rr.Code)
	}
	p22AudienceDown(w.v, w.private2, false)
	unchanged("a confirmation while Discord cannot be asked")

	// A token is used once.
	tok = w.preview(w.private2).ConfirmToken
	if rr := w.repair(w.f.OwnerDiscordID, w.f, "ADMIN_ALERTS", w.private2, tok); rr.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", rr.Code, rr.Body.String())
	}
	moved := w.routes(w.f)["ADMIN_ALERTS"]
	if moved.ChannelID != w.private2 {
		t.Fatalf("the confirmed repair moved the route, got %s", moved.ChannelID)
	}
	if rr := w.repair(w.f.OwnerDiscordID, w.f, "ADMIN_ALERTS", w.private2, tok); rr.Code != http.StatusConflict {
		t.Errorf("a reused token: want 409, got %d", rr.Code)
	}
	if rr := w.repair(w.f.OwnerDiscordID, w.f, "ADMIN_ALERTS", w.private, tok); rr.Code != http.StatusConflict {
		t.Errorf("a reused token for another channel: want 409, got %d", rr.Code)
	}
	if now := w.routes(w.f)["ADMIN_ALERTS"]; now.ChannelID != moved.ChannelID || !now.UpdatedAt.Equal(moved.UpdatedAt) {
		t.Errorf("a reused token wrote something: %+v", now)
	}

	// The mapped channel is opened afterwards: retrying it in place is refused too.
	p22AllowRole(w.v, w.private2, w.rolePlayer)
	retry := w.preview(w.private2)
	if retry.Action != routeRepairActionRetry || !p22Has(retry.Blockers, p22BlockNotStaffOnly) || retry.ConfirmToken != "" {
		t.Errorf("retrying a mapped channel that is no longer staff-only: %+v", retry)
	}
}

// p22Sender records what the alert publisher posts.
type p22Sender struct {
	mu   sync.Mutex
	sent map[string]int
}

func (s *p22Sender) ChannelMessageSendComplex(channelID string, _ *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent[channelID]++
	return &discordgo.Message{ID: "m"}, nil
}

func (s *p22Sender) count(channelID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent[channelID]
}

func (s *p22Sender) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.sent {
		n += c
	}
	return n
}

func p22Wait(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// An existing mapping is judged at every send: with the production gate, the real routes and
// the real Staff-page mapping, an alert reaches the channel only while it is staff-only, the
// hold is diagnosed to managers without any alert text, and no other channel is used.
func TestP22AlertsAreHeldAtSendTimePostgres(t *testing.T) {
	w := newP22World(t)
	a := w.a
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	guildRowID := mustGuildRowID(t, a, w.guild)
	var serverID int64
	if err := a.DB.Pool.QueryRow(ctx, `SELECT game_server_id FROM installations WHERE id=$1`, w.f.InstallationID).Scan(&serverID); err != nil || serverID == 0 {
		t.Fatalf("the fixture installation has a server: %d %v", serverID, err)
	}
	sender := &p22Sender{sent: map[string]int{}}
	a.AdminAlerts = discord.NewAdminAlertPublisher(sender, a.ChannelRoutes)
	a.AdminAlerts.SetDestinationGate(a.adminAlertsSendGate)
	go a.AdminAlerts.Run(ctx)
	const secret = "p22-private-alert-body"
	alert := func() {
		a.AdminAlerts.Publish(discord.AdminAlert{GuildRowID: guildRowID, ServerID: serverID, Kind: discord.AlertKindChannelAccess, Severity: discord.AlertCritical, Headline: "Channel missing", Detail: secret})
	}
	skipped := func(channel string) int {
		hold, _ := a.AdminAlerts.ChannelHold(channel)
		return hold.Skipped
	}

	// Staff-only: delivered, from the gateway state (no fresh request per alert).
	callsBefore, freshBefore := p22AudienceCalls(w.v, w.private) // the route save asked once, afresh
	alert()
	p22Wait(t, "the alert to the staff-only channel", func() bool { return sender.count(w.private) == 1 })
	if calls, fresh := p22AudienceCalls(w.v, w.private); calls != callsBefore+1 || fresh != freshBefore {
		t.Fatalf("a send asks once, without a fresh request: calls %d -> %d, fresh %d -> %d", callsBefore, calls, freshBefore, fresh)
	}
	if faults := p21Layout(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID).RouteFaults; faults == nil || len(*faults) != 0 {
		t.Fatalf("nothing is wrong yet: %+v", faults)
	}

	// The owner opens the channel to the player role after the mapping was made.
	p22AllowRole(w.v, w.private, w.rolePlayer)
	alert()
	alert()
	alert()
	p22Wait(t, "three held alerts", func() bool { return skipped(w.private) == 3 })
	if sender.total() != 1 {
		t.Fatalf("an alert was posted after the channel was opened: %v", sender.sent)
	}
	layout := p21Layout(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID)
	if layout.RouteFaults == nil || len(*layout.RouteFaults) != 1 {
		t.Fatalf("the hold is diagnosed: %+v", layout.RouteFaults)
	}
	fault := (*layout.RouteFaults)[0]
	if fault.RouteKey != "ADMIN_ALERTS" || fault.ChannelID != w.private || fault.Class != discord.AlertHoldClass || fault.Reason != discord.AudienceRoleCanView ||
		fault.PermittedAction != RepairRestrictThenRetry || fault.AlertsNotSent != 3 {
		t.Fatalf("diagnosis = %+v", fault)
	}
	raw, _ := json.Marshal(layout)
	if strings.Contains(string(raw), secret) {
		t.Fatal("the diagnosis carries alert text")
	}
	// Not shown to a member who is not a manager.
	member := syncUser(t, a, fmt.Sprintf("p22-hold-member-%d", time.Now().UnixNano()), "Member")
	if _, err := a.DB.Pool.Exec(ctx, `INSERT INTO organization_members(organization_id, user_id, role) VALUES($1,$2,'MEMBER')`, w.f.OrgID, mustAppUserID(t, a, member.DiscordUserID)); err != nil {
		t.Fatal(err)
	}
	if got := p21Layout(t, a, w.f.OrgID, w.f.InstallationID, member.DiscordUserID); got.RouteFaults != nil {
		t.Fatalf("a member is not shown the hold: %+v", got.RouteFaults)
	}

	// The other senders of the same route are held by the same answer.
	if a.adminAlertsChannelAllowed(ctx, "test", guildRowID, serverID, w.private) {
		t.Fatal("the shared send check let a non-staff-only channel through")
	}

	// A stale route cache does not get around the check: the route is rewritten behind the
	// resolver's back to a public channel. Whatever channel the publisher resolves, that channel
	// is the one that is judged.
	if err := a.SaaSChannelRoutes.UpsertRoute(ctx, w.f.OrgID, w.f.InstallationID, "ADMIN_ALERTS", w.public, false); err != nil {
		t.Fatal(err)
	}
	alert() // the resolver still says the old channel: held there
	p22Wait(t, "the alert through the stale cache", func() bool { return skipped(w.private) == 4 })
	a.ChannelRoutes.InvalidateAll()
	alert() // now the public channel: held there
	p22Wait(t, "the alert to the public channel", func() bool { return skipped(w.public) == 1 })
	if sender.total() != 1 {
		t.Fatalf("an alert reached a channel players can read: %v", sender.sent)
	}
	// An existing invalid mapping, never held yet in this process, is diagnosed as well.
	a.AdminAlerts = discord.NewAdminAlertPublisher(sender, a.ChannelRoutes)
	a.AdminAlerts.SetDestinationGate(a.adminAlertsSendGate)
	if faults := p21Layout(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID).RouteFaults; faults == nil || len(*faults) != 1 ||
		(*faults)[0].Class != discord.AlertHoldClass || (*faults)[0].ChannelID != w.public || (*faults)[0].Reason != discord.AudienceEveryoneCanView {
		t.Fatalf("an existing public mapping is diagnosed before any alert: %+v", faults)
	}
	go a.AdminAlerts.Run(ctx)

	// Repair: back to a staff-only channel through the confirmed repair; alerts flow again and
	// nothing held in between is replayed.
	tok := w.preview(w.private2).ConfirmToken
	if rr := w.repair(w.f.OwnerDiscordID, w.f, "ADMIN_ALERTS", w.private2, tok); rr.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", rr.Code, rr.Body.String())
	}
	alert()
	p22Wait(t, "the alert after the repair", func() bool { return sender.count(w.private2) == 1 })
	if sender.total() != 2 || sender.count(w.public) != 0 {
		t.Fatalf("exactly the two authorized alerts were posted, got %v", sender.sent)
	}
	if faults := p21Layout(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID).RouteFaults; faults == nil || len(*faults) != 0 {
		t.Fatalf("the diagnosis is clear after the repair: %+v", faults)
	}
}
