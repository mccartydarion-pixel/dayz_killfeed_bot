//go:build integration

package repository

import (
	"context"
	"testing"
	"time"
)

// Phase 2.2 section 6 regression: the network and fleet figures count a server's activity only
// under the server's own guild.

// The public network figures and the admin fleet figures count a server's activity rows only
// under the server's own guild. The subqueries used to match on the server id alone.
func TestNetworkAndFleetActivityFiguresAreScopedToTheServersGuild(t *testing.T) {
	db := saasIntegrationDB(t)
	ctx := context.Background()
	fx, other := newSaaSFixture(t, db), newSaaSFixture(t, db)
	if _, err := db.Pool.Exec(ctx, `INSERT INTO installation_feature_settings(installation_id, network_listed) VALUES($1, TRUE)
ON CONFLICT (installation_id) DO UPDATE SET network_listed=TRUE`, fx.InstallationID); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	own := seedPlayerIn(t, db.Pool, fx.GuildRowID, "Own Player")
	foreign := seedPlayerIn(t, db.Pool, other.GuildRowID, "Foreign Player")
	insert := func(guildID, playerID int64, lastSeen time.Time) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, `INSERT INTO player_server_activity(guild_id, server_id, player_id, first_seen_at, last_seen_at, last_observed_at, current_session_started_at, currently_connected)
VALUES($1, $2, $3, $4, $4, $5, $5, TRUE)`, guildID, fx.ServerRowID, playerID, lastSeen, now.Add(-30*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	insert(fx.GuildRowID, own, now.Add(-time.Hour))
	// A row that names this server under another guild's id. Nothing in the schema forbids it
	// (the two foreign keys are independent), so a read must not count it for this server.
	insert(other.GuildRowID, foreign, now.Add(-time.Minute))

	server, err := NewNetworkRepository(db.Pool).Server(ctx, now, fx.InstallationID)
	if err != nil || server == nil {
		t.Fatalf("listed server: %v %v", server, err)
	}
	if server.TrackedPlayers != 1 || server.PlayersOnline != 1 {
		t.Fatalf("expected only the server's own guild's player counted, got tracked=%d online=%d", server.TrackedPlayers, server.PlayersOnline)
	}
	if server.LastActivityAt == nil || server.LastActivityAt.After(now.Add(-30*time.Minute)) {
		t.Fatalf("last activity must come from the server's own guild's row, got %v", server.LastActivityAt)
	}

	facts, err := NewPlatformOpsRepository(db.Pool).FleetFacts(ctx, now, true)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range facts {
		if f.InstallationID == fx.InstallationID {
			found = true
			if f.PlayersOnline != 1 {
				t.Fatalf("fleet: expected 1 player online under the server's own guild, got %d", f.PlayersOnline)
			}
		}
	}
	if !found {
		t.Fatal("fleet facts did not include the fixture installation")
	}
}
