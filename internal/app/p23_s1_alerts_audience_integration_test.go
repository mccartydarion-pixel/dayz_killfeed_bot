//go:build integration

package app

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/tournament"
)

// Phase 2.3, section 1, through the real endpoints, the real routes and the real Staff-page
// mapping (the test world and the fake Discord are those of the p22_s2 files). A role Champion
// holds approves nobody; only the role Discord's tags attribute to this bot is Champion's own.

type p23World struct {
	*p22World
	shared, own, otherBot string
}

// newP23World adds, to the p22 world, an ordinary role Champion shares with the players, its own
// integration role and another bot's.
func newP23World(t *testing.T) *p23World {
	t.Helper()
	w := &p23World{p22World: newP22World(t)}
	w.shared, w.own, w.otherBot = w.kill+"-members", w.kill+"-champion", w.kill+"-musicbot"
	view := int64(discordgo.PermissionViewChannel)
	w.v.guildRoles[w.guild] = append(w.v.guildRoles[w.guild],
		discordRoleFixture{ID: w.shared, Name: "Members", Permissions: view},
		discordRoleFixture{ID: w.own, Name: "Champion", Permissions: view, Managed: true},
		discordRoleFixture{ID: w.otherBot, Name: "MusicBot", Permissions: view, Managed: true})
	p23BotHolds(w.v, w.own, w.shared)
	p23RoleTag(w.v, w.own, w.v.BotID())
	p23RoleTag(w.v, w.otherBot, "another-bot")
	w.v.memberRoles = map[string]map[string][]string{w.guild: {"u-player": {w.shared}, "u-mod": {w.roleMod}}}
	return w
}

// refused checks that channel is refused by the preview, by a replayed confirmation and by a
// direct save, that nothing was written, and returns the preview.
func (w *p23World) refused(why, channel, blocker, reason string) p22Repair {
	w.t.Helper()
	unchanged := w.pin()
	got := w.preview(channel)
	if !p22Has(got.Blockers, blocker) || got.ConfirmToken != "" || got.AlertsAudience == nil || got.AlertsAudience.Reason != reason || got.AlertsAudience.Explanation == "" {
		w.t.Errorf("%s: want %s (%s) and no token, got %+v audience=%+v", why, blocker, reason, got, got.AlertsAudience)
	}
	rr := saveChannelRoutes(w.t, w.a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID, map[string]string{"ADMIN_ALERTS": channel, "BOUNTY": w.kill})
	if rr.Code != http.StatusBadRequest || decodeBody[apiErrorEnvelope](w.t, rr).Error.Code != blocker {
		w.t.Errorf("%s: a direct save: want 400 %s, got %d %s", why, blocker, rr.Code, rr.Body.String())
	}
	unchanged(why)
	return got
}

func (w *p23World) accepted(why, channel string) string {
	w.t.Helper()
	got := w.preview(channel)
	if len(got.Blockers) != 0 || got.ConfirmToken == "" || got.AlertsAudience == nil || got.AlertsAudience.State != discord.StaffAudienceStaffOnly {
		w.t.Fatalf("%s: want a token, got %+v audience=%+v", why, got, got.AlertsAudience)
	}
	return got.ConfirmToken
}

func TestP23ARoleChampionHoldsApprovesNobodyPostgres(t *testing.T) {
	w := newP23World(t)
	a, ctx := w.a, context.Background()

	p22AllowRole(w.v, w.hidden, w.shared)
	if got := w.refused("a role Champion shares with players", w.hidden, p22BlockNotStaffOnly, discord.AudienceRoleCanView); len(got.AlertsAudience.Roles) != 1 || got.AlertsAudience.Roles[0] != "Members" {
		t.Errorf("roles named = %v", got.AlertsAudience.Roles)
	}
	p22AllowRole(w.v, w.hidden, "")
	p22AllowMember(w.v, w.hidden, "u-player")
	w.refused("a player added by name who shares a role with Champion", w.hidden, p22BlockNotStaffOnly, discord.AudienceMemberCanView)
	p22AllowMember(w.v, w.hidden, "")
	p22AllowRole(w.v, w.hidden, w.otherBot)
	w.refused("another bot's managed role", w.hidden, p22BlockNotStaffOnly, discord.AudienceRoleCanView)
	p22AllowRole(w.v, w.hidden, "")

	// Champion's own integration role, proven by Discord. Tags unreadable: held with its own
	// reason and a recovery the owner can follow; the recovery works while they stay unreadable.
	p22AllowRole(w.v, w.hidden, w.own)
	w.accepted("Champion's own role", w.hidden)
	p23TagsDown(w.v, true)
	got := w.refused("Champion's own role, tags unreadable", w.hidden, p22BlockUnverified, discord.AudienceBotRoleUnverified)
	if !strings.Contains(got.AlertsAudience.Explanation, "add Champion to the channel by name") {
		t.Errorf("the refusal does not say how to recover: %q", got.AlertsAudience.Explanation)
	}
	p22AllowRole(w.v, w.hidden, "")
	p22AllowMember(w.v, w.hidden, w.v.BotID())
	w.accepted("Champion added by name, tags unreadable", w.hidden)

	// Champion's own layout still maps staff alerts to the channel it creates, with the tags
	// unreadable and a shared role on the bot. Opened to that role it is not mapped again.
	if rr := autoSetupChannels(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID, true); rr.Code != http.StatusOK {
		t.Fatalf("auto setup: %d %s", rr.Code, rr.Body.String())
	}
	staff := w.routes(w.f)["ADMIN_ALERTS"].ChannelID
	if staff == "" || staff == w.private || staff != w.routes(w.f)["ADMIN_LOGS"].ChannelID {
		t.Fatalf("setup maps staff alerts to Champion's own private channel, got %q", staff)
	}
	p23TagsDown(w.v, false)
	p22AllowRole(w.v, staff, w.shared)
	if err := a.SaaSChannelRoutes.DeleteRoute(ctx, w.f.OrgID, w.f.InstallationID, "ADMIN_ALERTS"); err != nil {
		t.Fatal(err)
	}
	if rr := repairChannelLayout(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID); rr.Code != http.StatusOK {
		t.Fatalf("repair layout: %d %s", rr.Code, rr.Body.String())
	}
	if _, err := a.DiscordSetupLayout(ctx, w.guild); err != nil {
		t.Fatalf("/setup: %v", err)
	}
	if got := w.routes(w.f)["ADMIN_ALERTS"].ChannelID; got != "" {
		t.Errorf("the layout mapped staff alerts to a channel open to a role Champion shares with players: %q", got)
	}
}

func TestP23WhatChangesBetweenPreviewAndConfirmationIsRefusedPostgres(t *testing.T) {
	w := newP23World(t)
	a, ctx := w.a, context.Background()
	owner := mustAppUserID(t, a, w.f.OwnerDiscordID)
	for _, tc := range []struct {
		name           string
		before, change func()
	}{
		{"the shared role is allowed", func() {}, func() { p22AllowRole(w.v, w.hidden, w.shared) }},
		{"the moderator mapping is removed", func() {
			p22AllowRole(w.v, w.hidden, w.roleMod)
			if _, err := a.Permissions.Set(ctx, w.f.InstallationID, w.roleMod, "MODERATOR", owner); err != nil {
				t.Fatal(err)
			}
		}, func() { w.unmap(w.roleMod) }},
		{"the role tags become unreadable", func() { p22AllowRole(w.v, w.hidden, w.own) }, func() { p23TagsDown(w.v, true) }},
		{"a named member loses the staff role", func() {
			p22AllowMember(w.v, w.hidden, "u-staff")
			w.v.memberRoles[w.guild]["u-staff"] = []string{w.roleAdmin}
		}, func() { w.v.memberRoles[w.guild]["u-staff"] = []string{w.shared} }},
	} {
		p22AllowRole(w.v, w.hidden, "")
		p22AllowMember(w.v, w.hidden, "")
		p23TagsDown(w.v, false)
		tc.before()
		token := w.accepted(tc.name+": before", w.hidden)
		unchanged := w.pin()
		tc.change()
		for i := 0; i < 2; i++ { // the second time the token is spent
			if rr := w.repair(w.f.OwnerDiscordID, w.f, "ADMIN_ALERTS", w.hidden, token); rr.Code != http.StatusConflict {
				t.Errorf("%s: confirmation %d: want 409, got %d %s", tc.name, i+1, rr.Code, rr.Body.String())
			}
		}
		unchanged(tc.name)
	}
}

func (w *p23World) unmap(roleID string) {
	w.t.Helper()
	if _, err := w.a.DB.Pool.Exec(context.Background(), `DELETE FROM installation_role_permissions WHERE installation_id=$1 AND discord_role_id=$2`, w.f.InstallationID, roleID); err != nil {
		w.t.Fatal(err)
	}
}

// Every sender asks the same question right before it posts.
func TestP23EverySenderHoldsStaffAlertsPostgres(t *testing.T) {
	w := newP23World(t)
	a := w.a
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	guildRowID := mustGuildRowID(t, a, w.guild)
	var serverID int64
	if err := a.DB.Pool.QueryRow(ctx, `SELECT game_server_id FROM installations WHERE id=$1`, w.f.InstallationID).Scan(&serverID); err != nil || serverID == 0 {
		t.Fatalf("server: %d %v", serverID, err)
	}
	owner := mustAppUserID(t, a, w.f.OwnerDiscordID)
	sender := &p22Sender{sent: map[string]int{}}
	a.AdminAlerts = discord.NewAdminAlertPublisher(sender, a.ChannelRoutes)
	a.AdminAlerts.SetDestinationGate(a.adminAlertsSendGate)
	go a.AdminAlerts.Run(ctx)
	const secret = "p23-private-alert-body"
	alert := func() {
		a.AdminAlerts.Publish(discord.AdminAlert{GuildRowID: guildRowID, ServerID: serverID, Kind: discord.AlertKindChannelAccess, Severity: discord.AlertCritical, Headline: "Channel missing", Detail: secret})
	}
	skipped := func() int { hold, _ := a.AdminAlerts.ChannelHold(w.private); return hold.Skipped }
	row := repository.GameServer{ID: serverID, GuildID: guildRowID}
	tour := &tournament.Tournament{GuildID: guildRowID, ServerID: serverID}
	others := func(why string, open bool) {
		t.Helper()
		ch, held := a.tournamentAdminChannel(ctx, tour)
		if held == open || (ch == w.private) != open {
			t.Errorf("%s: tournament staff ping: channel=%q held=%v", why, ch, held)
		}
		if got := a.serverDownTargets(ctx, row); (len(got) == 1 && got[0].channelID == w.private && got[0].staff) != open || (!open && len(got) != 0) {
			t.Errorf("%s: server-down targets = %+v", why, got)
		}
		if got := a.adminAlertsChannelAllowed(ctx, "owner_ops", guildRowID, serverID, w.private); got != open {
			t.Errorf("%s: platform broadcast allowed = %v", why, got)
		}
	}

	// The moderator role is mapped: one alert, delivered once.
	p22AllowRole(w.v, w.private, w.roleMod)
	if _, err := a.Permissions.Set(ctx, w.f.InstallationID, w.roleMod, "MODERATOR", owner); err != nil {
		t.Fatal(err)
	}
	alert()
	p22Wait(t, "the alert to the private channel", func() bool { return sender.count(w.private) == 1 })
	others("mapped", true)

	// The mapping is removed: the next send of every sender is held. A retry that is still
	// refused posts nothing.
	w.unmap(w.roleMod)
	alert()
	p22Wait(t, "the held alert", func() bool { return skipped() == 1 })
	others("mapping removed", false)
	a.AdminAlerts.RetryNow(w.private)
	alert()
	p22Wait(t, "the held retry", func() bool { return skipped() == 2 })

	// A role shared with Champion, then Champion's own role with unreadable tags.
	p22AllowRole(w.v, w.private, "")
	p22AllowRole(w.v, w.private, w.shared)
	others("shared role", false)
	a.AdminAlerts.RetryNow(w.private)
	alert()
	p22Wait(t, "the alert held for the shared role", func() bool { return skipped() == 3 })
	p22AllowRole(w.v, w.private, "")
	p22AllowRole(w.v, w.private, w.own)
	p23TagsDown(w.v, true)
	others("tags unreadable", false)
	a.AdminAlerts.RetryNow(w.private)
	alert()
	p22Wait(t, "the alert held for the unproven role", func() bool { return skipped() == 4 })
	layout := p21Layout(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID)
	if layout.RouteFaults == nil || len(*layout.RouteFaults) != 1 || (*layout.RouteFaults)[0].Reason != discord.AudienceBotRoleUnverified || (*layout.RouteFaults)[0].AlertsNotSent != 4 {
		t.Errorf("diagnosis = %+v", layout.RouteFaults)
	}
	if raw, _ := json.Marshal(layout); strings.Contains(string(raw), secret) {
		t.Error("the diagnosis carries alert text")
	}
	if sender.total() != 1 {
		t.Fatalf("a held alert was posted: %v", sender.sent)
	}

	// A server with no staff alerts route at all: nothing is held, there is nowhere to send.
	if ch, held := a.tournamentAdminChannel(ctx, &tournament.Tournament{GuildID: guildRowID, ServerID: serverID + 1_000_000}); ch != "" || held {
		t.Errorf("no route: channel=%q held=%v", ch, held)
	}

	// The tags are readable again: the next alert is posted once; the four held are not replayed.
	p23TagsDown(w.v, false)
	others("own role proven", true)
	a.AdminAlerts.RetryNow(w.private)
	alert()
	p22Wait(t, "the alert after recovery", func() bool { return skipped() == 0 && sender.count(w.private) == 2 })
	if sender.total() != 2 {
		t.Fatalf("exactly two alerts were allowed, posted %v", sender.sent)
	}
}
