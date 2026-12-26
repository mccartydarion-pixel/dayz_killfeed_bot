//go:build integration

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/routing"
)

// Phase 2.2, section 2: ADMIN_ALERTS is staff-only. Every path that can make a channel the
// staff alerts destination, and every send to it, is driven here against a real database with
// the fake Discord of p22_s2_fake_audience_integration_test.go (which answers through the
// production evaluator). The first test is the baseline reproduction: it uses nothing Phase 2.2
// added, so it compiles and fails on the code before the fix.

// p22Repair is the route-repair response as a website would read it, new fields included.
type p22Repair struct {
	Action         string   `json:"action"`
	Applied        bool     `json:"applied"`
	Blockers       []string `json:"blockers"`
	Warnings       []string `json:"warnings"`
	ConfirmToken   string   `json:"confirmToken"`
	AlertsAudience *struct {
		State       string   `json:"state"`
		Reason      string   `json:"reason"`
		Roles       []string `json:"roles"`
		Explanation string   `json:"explanation"`
	} `json:"alertsAudience"`
}

const (
	p22BlockNotStaffOnly = "ADMIN_ALERTS_CHANNEL_NOT_STAFF_ONLY"
	p22BlockUnverified   = "ADMIN_ALERTS_VISIBILITY_UNVERIFIED"
)

func p22Has(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

type p22World struct {
	t        *testing.T
	a        *App
	v        *fakeDiscordVerifier
	f, other installationFixture
	guild    string
	// channels of the fixture's Discord server
	kill, staffCat, private, private2, publicChild, public, hidden, voice, foreign string
	// roles of the fixture's Discord server
	rolePlayer, roleMod, roleAdmin string
}

func newP22World(t *testing.T) *p22World {
	t.Helper()
	a, verifier := saasIntegrationApp(t)
	a.ChannelRoutes = routing.NewResolver(a.SaaSChannelRoutes, time.Hour)
	a.Permissions = repository.NewPermissionsRepository(a.DB.Pool)
	a.Servers = repository.NewServerRepository(a.DB.Pool)
	w := &p22World{t: t, a: a, v: verifier}
	w.f = buildInstallationFixture(t, a, verifier)
	advanceFixtureToServerSelected(t, a, w.f)
	w.other = buildInstallationFixture(t, a, verifier)
	w.guild = w.f.DiscordGuildID

	run := fmt.Sprintf("p22-%d-", time.Now().UnixNano())
	w.kill, w.staffCat, w.private, w.private2 = run+"kill", run+"staff", run+"alerts", run+"alerts-2"
	w.publicChild, w.public, w.hidden, w.voice, w.foreign = run+"open-child", run+"general", run+"hidden", run+"voice", run+"foreign"
	w.rolePlayer, w.roleMod, w.roleAdmin = run+"role-player", run+"role-mod", run+"role-admin"
	text := discordgo.ChannelTypeGuildText
	seedGuildChannels(verifier, w.guild,
		fakeGuildChannel{ID: w.kill, Name: "killfeed", Type: text},
		fakeGuildChannel{ID: w.staffCat, Name: "STAFF", Type: discordgo.ChannelTypeGuildCategory, Private: true},
		fakeGuildChannel{ID: w.private, Name: "alerts", Type: text, ParentID: w.staffCat},
		fakeGuildChannel{ID: w.private2, Name: "alerts-2", Type: text, ParentID: w.staffCat},
		// Inside the private category, but not synced with it: everyone can open it.
		fakeGuildChannel{ID: w.publicChild, Name: "staff-lounge", Type: text, ParentID: w.staffCat, PublicViewOverride: true},
		fakeGuildChannel{ID: w.public, Name: "general", Type: text},
		// Hidden from @everyone; the tests open it to a role or a member.
		fakeGuildChannel{ID: w.hidden, Name: "members-only", Type: text, Private: true},
		fakeGuildChannel{ID: w.voice, Name: "Voice", Type: discordgo.ChannelTypeGuildVoice, Private: true},
	)
	seedGuildChannels(verifier, w.other.DiscordGuildID, fakeGuildChannel{ID: w.foreign, Name: "theirs", Type: text, Private: true})
	for _, ch := range verifier.channels[w.guild] {
		verifier.channelFound[w.guild+"|"+ch.ID] = true
	}
	verifier.channelFound[w.guild+"|"+w.foreign] = true
	if verifier.guildRoles == nil {
		verifier.guildRoles = map[string][]discordRoleFixture{}
	}
	view := int64(discordgo.PermissionViewChannel)
	verifier.guildRoles[w.guild] = []discordRoleFixture{
		{ID: w.rolePlayer, Name: "Survivor", Permissions: view},
		{ID: w.roleMod, Name: "Moderators", Permissions: view | discordgo.PermissionKickMembers},
		{ID: w.roleAdmin, Name: "Admins", Permissions: discordgo.PermissionAdministrator},
	}
	if rr := saveChannelRoutes(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID, map[string]string{"KILLFEED": w.kill, "ADMIN_ALERTS": w.private}); rr.Code != http.StatusOK {
		t.Fatalf("seed routes: %d %s", rr.Code, rr.Body.String())
	}
	return w
}

func (w *p22World) repair(actor string, f installationFixture, route, channel, token string) *httptest.ResponseRecorder {
	w.t.Helper()
	return p21RouteRepair(w.t, w.a, f.OrgID, f.InstallationID, actor, routeRepairRequest{RouteKey: route, ChannelID: channel, ConfirmToken: token})
}

func (w *p22World) preview(channel string) p22Repair {
	w.t.Helper()
	rr := w.repair(w.f.OwnerDiscordID, w.f, "ADMIN_ALERTS", channel, "")
	if rr.Code != http.StatusOK {
		w.t.Fatalf("preview ADMIN_ALERTS -> %s: %d %s", channel, rr.Code, rr.Body.String())
	}
	var out p22Repair
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		w.t.Fatal(err)
	}
	if out.Applied {
		w.t.Fatal("a preview applies nothing")
	}
	return out
}

// routes returns the installation's routes by key.
func (w *p22World) routes(f installationFixture) map[string]repository.ChannelRoute {
	w.t.Helper()
	rows, err := w.a.SaaSChannelRoutes.ListForInstallation(context.Background(), f.OrgID, f.InstallationID)
	if err != nil {
		w.t.Fatal(err)
	}
	out := map[string]repository.ChannelRoute{}
	for _, rt := range rows {
		out[rt.RouteKey] = rt
	}
	return out
}

// pin records the staff alerts route and returns a check that it is exactly as recorded.
func (w *p22World) pin() func(why string) {
	w.t.Helper()
	before := w.routes(w.f)["ADMIN_ALERTS"]
	count := len(w.routes(w.f))
	return func(why string) {
		w.t.Helper()
		now := w.routes(w.f)
		if got := now["ADMIN_ALERTS"]; got.ChannelID != before.ChannelID || !got.UpdatedAt.Equal(before.UpdatedAt) {
			w.t.Errorf("%s: the staff alerts route must be untouched, was %s, now %s", why, before.ChannelID, got.ChannelID)
		}
		if len(now) != count {
			w.t.Errorf("%s: the installation had %d routes, now %d", why, count, len(now))
		}
	}
}

// restore puts the staff alerts route back on the private channel after a baseline failure, so
// the following checks start from the same state.
func (w *p22World) restore() {
	w.t.Helper()
	if err := w.a.SaaSChannelRoutes.UpsertRoute(context.Background(), w.f.OrgID, w.f.InstallationID, "ADMIN_ALERTS", w.private, false); err != nil {
		w.t.Fatal(err)
	}
	w.a.ChannelRoutes.InvalidateAll()
}

// TestP22PublicAlertsChannelIsRefusedByEveryPathPostgres is the reproduction of section 2. On
// the baseline each of these paths accepted a channel players can read as the staff alerts
// destination: the repair preview issued a confirmation token (with only a warning) and the
// confirmation moved the route; a direct route save wrote it; and the layout (repair, /setup)
// mapped the route to a channel inside the private category that had been opened to everyone.
func TestP22PublicAlertsChannelIsRefusedByEveryPathPostgres(t *testing.T) {
	w := newP22World(t)
	a, ctx := w.a, context.Background()
	p22AllowRole(w.v, w.hidden, w.rolePlayer) // hidden from @everyone, open to the ordinary player role

	// 1. Preview and confirmation.
	for _, tc := range []struct{ name, channel string }{
		{"a public channel", w.public},
		{"a public channel inside the private category", w.publicChild},
		{"a hidden channel open to an ordinary player role", w.hidden},
	} {
		unchanged := w.pin()
		got := w.preview(tc.channel)
		if !p22Has(got.Blockers, p22BlockNotStaffOnly) {
			t.Errorf("preview of %s: want blocker %s, got blockers=%v warnings=%v", tc.name, p22BlockNotStaffOnly, got.Blockers, got.Warnings)
		}
		if got.ConfirmToken != "" {
			t.Errorf("preview of %s issued a confirmation token", tc.name)
			if rr := w.repair(w.f.OwnerDiscordID, w.f, "ADMIN_ALERTS", tc.channel, got.ConfirmToken); rr.Code == http.StatusOK {
				t.Errorf("the confirmation was accepted: staff alerts now go to %s", tc.name)
			}
		}
		unchanged("preview/confirm of " + tc.name)
		w.restore()
	}

	// 2. A direct route save.
	for _, tc := range []struct{ name, channel string }{
		{"a public channel", w.public},
		{"a public channel inside the private category", w.publicChild},
		{"a hidden channel open to an ordinary player role", w.hidden},
	} {
		unchanged := w.pin()
		rr := saveChannelRoutes(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID, map[string]string{"ADMIN_ALERTS": tc.channel, "BOUNTY": w.kill})
		if rr.Code != http.StatusBadRequest {
			t.Errorf("saving %s as the staff alerts channel: want 400, got %d", tc.name, rr.Code)
		}
		unchanged("a refused save of " + tc.name) // also: the BOUNTY route of the same request was not written
		_ = a.SaaSChannelRoutes.DeleteRoute(ctx, w.f.OrgID, w.f.InstallationID, "BOUNTY")
		w.restore()
	}

	// 3. The layout. Build Champion's layout, then open its staff channel to everyone (the owner
	// un-synced it from the private category) and drop the staff alerts route: neither Repair
	// Champion Discord Layout nor /setup may map the route back to that channel.
	if rr := autoSetupChannels(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID, true); rr.Code != http.StatusOK {
		t.Fatalf("auto setup: %d %s", rr.Code, rr.Body.String())
	}
	staffChannel := w.routes(w.f)["ADMIN_ALERTS"].ChannelID
	if staffChannel == "" || staffChannel != w.routes(w.f)["ADMIN_LOGS"].ChannelID {
		t.Fatalf("setup maps staff alerts to Champion's private staff channel, got %q", staffChannel)
	}
	for i, ch := range w.v.channels[w.guild] {
		if ch.ID == staffChannel {
			w.v.channels[w.guild][i].PublicViewOverride = true
		}
	}
	drop := func() {
		t.Helper()
		if err := a.SaaSChannelRoutes.DeleteRoute(ctx, w.f.OrgID, w.f.InstallationID, "ADMIN_ALERTS"); err != nil {
			t.Fatal(err)
		}
	}
	drop()
	if rr := repairChannelLayout(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID); rr.Code != http.StatusOK {
		t.Fatalf("repair layout: %d %s", rr.Code, rr.Body.String())
	}
	if got := w.routes(w.f); got["ADMIN_ALERTS"].ChannelID != "" {
		t.Errorf("Repair Champion Discord Layout mapped staff alerts to a channel everyone can read")
		drop()
	} else if got["ADMIN_LOGS"].ChannelID != staffChannel || got["KILLFEED"].ChannelID == "" {
		t.Errorf("the other routes of the layout must be unaffected, got ADMIN_LOGS=%q KILLFEED=%q", got["ADMIN_LOGS"].ChannelID, got["KILLFEED"].ChannelID)
	}
	if _, err := a.DiscordSetupLayout(ctx, w.guild); err != nil {
		t.Fatalf("/setup: %v", err)
	}
	if got := w.routes(w.f)["ADMIN_ALERTS"].ChannelID; got != "" {
		t.Errorf("/setup mapped staff alerts to a channel everyone can read")
		drop()
	}
	if rr := autoSetupChannels(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID, true); rr.Code != http.StatusOK {
		t.Fatalf("auto setup again: %d %s", rr.Code, rr.Body.String())
	}
	if got := w.routes(w.f)["ADMIN_ALERTS"].ChannelID; got != "" {
		t.Errorf("one-click setup mapped staff alerts to a channel everyone can read")
		drop()
	}

	// Private again: the next repair maps it, so the refusal above is not a dead end.
	for i, ch := range w.v.channels[w.guild] {
		if ch.ID == staffChannel {
			w.v.channels[w.guild][i].PublicViewOverride = false
		}
	}
	if rr := repairChannelLayout(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID); rr.Code != http.StatusOK {
		t.Fatalf("repair layout: %d %s", rr.Code, rr.Body.String())
	}
	if got := w.routes(w.f)["ADMIN_ALERTS"].ChannelID; got != staffChannel {
		t.Errorf("once the channel is staff-only again the layout maps staff alerts to it, got %q", got)
	}
}
