//go:build integration

package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The cleanup through its two HTTP endpoints, on the real retirement records.
func TestP23CleanupEndpointsKeepProtectedChannels(t *testing.T) {
	a, verifier := saasIntegrationApp(t)
	f := buildInstallationFixture(t, a, verifier)
	ctx := context.Background()
	n := time.Now().UnixNano()
	rules, test := fmt.Sprintf("p23-rules-%d", n), fmt.Sprintf("p23-test-%d", n)
	seedGuildChannels(verifier, f.DiscordGuildID,
		fakeGuildChannel{ID: rules, Name: "old-status", Type: discordgo.ChannelTypeGuildText},
		fakeGuildChannel{ID: test, Name: "retired-test", Type: discordgo.ChannelTypeGuildText})
	if err := a.SaaSRetiredChannels.Record(ctx, f.OrgID, f.InstallationID, []repository.RetiredChannel{
		{ChannelID: rules, Kind: "CHANNEL", Source: "ROUTE"}, {ChannelID: test, Kind: "CHANNEL", Source: "ROUTE"}}); err != nil {
		t.Fatal(err)
	}
	verifier.guildProtected = map[string]map[string][]string{f.DiscordGuildID: {rules: {discord.ProtectedRulesChannel}}}
	member := syncUser(t, a, fmt.Sprintf("p23-member-%d", n), "Member")
	if _, err := a.DB.Pool.Exec(ctx, `INSERT INTO organization_members(organization_id, user_id, role) VALUES($1,$2,'MEMBER')`, f.OrgID, mustAppUserID(t, a, member.DiscordUserID)); err != nil {
		t.Fatal(err)
	}

	call := func(h http.HandlerFunc, method, actor string, body any) *httptest.ResponseRecorder {
		t.Helper()
		rr := httptest.NewRecorder()
		h(rr, withPathValues(withActingUser(saasRequest(method, "/x", body), actor),
			map[string]string{"organizationID": strconv.FormatInt(f.OrgID, 10), "installationID": strconv.FormatInt(f.InstallationID, 10)}))
		return rr
	}
	listed := func(actor string) map[string]RetirableChannel {
		t.Helper()
		rr := call(a.handleChannelLayoutStatus, http.MethodGet, actor, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("layout as %s: %d %s", actor, rr.Code, rr.Body.String())
		}
		out := map[string]RetirableChannel{}
		for _, r := range decodeBody[ChannelLayoutStatusResponse](t, rr).Retirable {
			out[r.ChannelID] = r
		}
		return out
	}
	clean := func(ids ...string) CleanupRetiredChannelsResponse {
		t.Helper()
		rr := call(a.handleCleanupRetiredChannels, http.MethodPost, f.OwnerDiscordID, cleanupRetiredChannelsRequest{ChannelIDs: ids})
		if rr.Code != http.StatusOK {
			t.Fatalf("cleanup: %d %s", rr.Code, rr.Body.String())
		}
		return decodeBody[CleanupRetiredChannelsResponse](t, rr)
	}

	owner := listed(f.OwnerDiscordID)
	if r := owner[rules]; r.Blocked != "PROTECTED" || !reflect.DeepEqual(r.Protection, []string{"RULES"}) {
		t.Fatalf("the owner is told why the rules channel stays: %+v", r)
	}
	if r, ok := owner[test]; !ok || r.Blocked != "" {
		t.Fatalf("the test channel is selectable: %+v", owner)
	}
	viewer := listed(member.DiscordUserID)
	if _, shown := viewer[rules]; shown || len(viewer) != 1 {
		t.Fatalf("a plain member is not shown which channel the server protects: %+v", viewer)
	}
	if rr := call(a.handleCleanupRetiredChannels, http.MethodPost, member.DiscordUserID, cleanupRetiredChannelsRequest{ChannelIDs: []string{test}}); rr.Code != http.StatusForbidden {
		t.Fatalf("a plain member may not clean up: %d", rr.Code)
	}

	// The server cannot be read: nothing goes.
	verifier.guildProtectedErr = errors.New("HTTP 503")
	if resp := clean(rules, test); len(resp.Deleted) != 0 || len(resp.Skipped) != 2 || resp.Skipped[0].Reason != "UNVERIFIED" {
		t.Fatalf("unverifiable: %+v", resp)
	}
	if len(verifier.deletedChannels) != 0 {
		t.Fatalf("delete calls: %v", verifier.deletedChannels)
	}
	verifier.guildProtectedErr = nil

	resp := clean(rules, test)
	if len(resp.Deleted) != 1 || resp.Deleted[0].ChannelID != test || len(resp.Skipped) != 1 || resp.Skipped[0].Reason != "PROTECTED" {
		t.Fatalf("cleanup: %+v", resp)
	}
	if !reflect.DeepEqual(verifier.deletedChannels, []string{test}) {
		t.Fatalf("delete calls: %v", verifier.deletedChannels)
	}
	// The same request again deletes nothing, and the kept channel is still on record.
	if again := clean(rules, test); len(again.Deleted) != 0 || len(verifier.deletedChannels) != 1 {
		t.Fatalf("repeat: %+v, calls %v", again, verifier.deletedChannels)
	}
	if left := listed(f.OwnerDiscordID); len(left) != 1 || left[rules].Blocked != "PROTECTED" {
		t.Fatalf("left on record: %+v", left)
	}
}

// Every Champion feature that keeps its own channel setting counts as a use of that channel.
func TestP23ChannelUsedByFeatureReadsEverySetting(t *testing.T) {
	a, verifier := saasIntegrationApp(t)
	f := buildInstallationFixture(t, a, verifier)
	ctx := context.Background()
	var guildID, serverID int64
	scan := func(dst *int64, q string, args ...any) {
		t.Helper()
		if err := a.DB.Pool.QueryRow(ctx, q, args...).Scan(dst); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	scan(&guildID, `SELECT id FROM guilds WHERE discord_guild_id=$1`, f.DiscordGuildID)
	scan(&serverID, `INSERT INTO game_servers(guild_id, provider, provider_service_id, game, platform, status, organization_id, display_name)
VALUES($1,'NITRADO',$2,'DAYZ','PS4','ACTIVE',$3,'p23') RETURNING id`, guildID, fmt.Sprintf("p23-%d", time.Now().UnixNano()), f.OrgID)
	if _, err := a.DB.Pool.Exec(ctx, `UPDATE installations SET game_server_id=$1 WHERE id=$2`, serverID, f.InstallationID); err != nil {
		t.Fatal(err)
	}
	inst := f.InstallationID
	// Other tests list these tables without a scope: leave nothing behind.
	t.Cleanup(func() {
		for _, table := range []string{"installation_zones", "map_rotation_settings", "security_store_panels", "server_panel_posts", "trader_hubs", "tournaments"} {
			if _, err := a.DB.Pool.Exec(ctx, `DELETE FROM `+table+` WHERE installation_id=$1`, inst); err != nil {
				t.Errorf("clean up %s: %v", table, err)
			}
		}
		for _, table := range []string{"guild_welcome_configs", "shop_ticket_discord_setup"} {
			if _, err := a.DB.Pool.Exec(ctx, `DELETE FROM `+table+` WHERE guild_id=$1`, guildID); err != nil {
				t.Errorf("clean up %s: %v", table, err)
			}
		}
	})
	trader := func(col string) string {
		return `INSERT INTO trader_hubs(installation_id, organization_id, discord_guild_id, ` + col + `) SELECT id, organization_id, 'g', $2 FROM installations WHERE id=$1
ON CONFLICT (installation_id) DO UPDATE SET ` + col + `=EXCLUDED.` + col
	}
	cases := []struct {
		name, q string
		id      int64
	}{
		{"zone alerts", `INSERT INTO installation_zones(installation_id, guild_id, server_id, name, zone_type, center_x, center_z, radius, alert_channel_id)
SELECT id, (SELECT guild_id FROM game_servers s WHERE s.id=game_server_id), game_server_id, 'z', 'CUSTOM', 1, 1, 5, $2 FROM installations WHERE id=$1`, inst},
		{"map rotation", `INSERT INTO map_rotation_settings(installation_id, announce_channel_id) VALUES($1,$2)`, inst},
		{"security store", `INSERT INTO security_store_panels(installation_id, guild_id, server_id, channel_id)
SELECT id, (SELECT guild_id FROM game_servers s WHERE s.id=game_server_id), game_server_id, $2 FROM installations WHERE id=$1`, inst},
		{"server panel", `INSERT INTO server_panel_posts(message_id, installation_id, channel_id, posted_by_discord_id) VALUES('m'||$2,$1,$2,'x')`, inst},
		{"trader category", trader("category_id"), inst},
		{"trader voice", trader("voice_channel_id"), inst},
		{"trader", trader("trader_channel_id"), inst},
		{"trader deals", trader("deals_channel_id"), inst},
		{"trader panel", trader("panel_channel_id"), inst},
		{"trader orders", trader("orders_channel_id"), inst},
		{"features channel", `UPDATE guilds SET features_channel_id=$2 WHERE id=$1`, guildID},
		{"welcome channel", `UPDATE guilds SET welcome_channel_id=$2 WHERE id=$1`, guildID},
		{"welcome config", `INSERT INTO guild_welcome_configs(guild_id, channel_id) VALUES($1,$2) ON CONFLICT (guild_id) DO UPDATE SET channel_id=EXCLUDED.channel_id`, guildID},
		{"shop tickets", `INSERT INTO shop_ticket_discord_setup(guild_id, category_id) VALUES($1,$2)`, guildID},
		{"support tickets", `UPDATE shop_ticket_discord_setup SET support_category_id=$2 WHERE guild_id=$1`, guildID},
		{"support channel", `INSERT INTO support_panels(guild_id, channel_id) VALUES($1,$2)`, guildID},
		{"tournament", `INSERT INTO tournaments(installation_id, guild_id, server_id, name, starts_at, status, discord_channel_id)
SELECT id, (SELECT guild_id FROM game_servers s WHERE s.id=game_server_id), game_server_id, 't', NOW(), 'LIVE', $2 FROM installations WHERE id=$1`, inst},
	}
	base := time.Now().UnixNano() / 1000
	for i, c := range cases {
		channel := strconv.FormatInt(base+int64(i), 10)
		if used, err := a.SaaSRetiredChannels.ChannelUsedByFeature(ctx, channel); err != nil || used {
			t.Fatalf("%s: unused channel reads %v, %v", c.name, used, err)
		}
		if _, err := a.DB.Pool.Exec(ctx, c.q, c.id, channel); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if used, err := a.SaaSRetiredChannels.ChannelUsedByFeature(ctx, channel); err != nil || !used {
			t.Fatalf("%s: used channel reads %v, %v", c.name, used, err)
		}
	}
	// A finished tournament no longer holds its channel.
	last := strconv.FormatInt(base+int64(len(cases)-1), 10)
	if _, err := a.DB.Pool.Exec(ctx, `UPDATE tournaments SET status='FINISHED' WHERE discord_channel_id=$1`, last); err != nil {
		t.Fatal(err)
	}
	if used, err := a.SaaSRetiredChannels.ChannelUsedByFeature(ctx, last); err != nil || used {
		t.Fatalf("finished tournament: %v, %v", used, err)
	}
	// An empty setting is not a match for anything.
	if used, err := a.SaaSRetiredChannels.ChannelUsedByFeature(ctx, "p23-nothing"); err != nil || used {
		t.Fatalf("unrelated: %v, %v", used, err)
	}
}
