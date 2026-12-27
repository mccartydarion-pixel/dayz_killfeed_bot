//go:build integration

package database

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Migration 0159 on a database that already holds order tickets: every one keeps every value, the
// statements the previous bot runs still work, and the new constraints keep the two kinds apart.
func TestSupportTicketsMigrationKeepsOrderTickets(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := isolatedDB(t, ctx, fmt.Sprintf("mig_support_%d", time.Now().UnixNano()))
	cut := indexOfMigration("0159_support_tickets")
	if cut < 0 {
		t.Fatal("0159 is not registered")
	}
	if _, err := db.Pool.Exec(ctx, `CREATE TABLE schema_migrations (name TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW())`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:cut] {
		if _, err := db.Pool.Exec(ctx, m.SQL); err != nil {
			t.Fatalf("%s: %v", m.Name, err)
		}
		if _, err := db.Pool.Exec(ctx, `INSERT INTO schema_migrations(name) VALUES($1)`, m.Name); err != nil {
			t.Fatal(err)
		}
	}
	one := func(sql string, args ...any) int64 {
		t.Helper()
		var id int64
		if err := db.Pool.QueryRow(ctx, sql, args...).Scan(&id); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return id
	}
	user := one(`INSERT INTO app_users(discord_user_id, discord_username) VALUES('900000159','u') RETURNING id`)
	org := one(`INSERT INTO organizations(name, slug, owner_user_id) VALUES('O','o-mig159',$1) RETURNING id`, user)
	guild := one(`INSERT INTO guilds(discord_guild_id) VALUES('g-mig159') RETURNING id`)
	conn := one(`INSERT INTO discord_guild_connections(organization_id, guild_id, guild_name, bot_installed, permissions_verified) VALUES($1,$2,'G',TRUE,TRUE) RETURNING id`, org, guild)
	server := one(`INSERT INTO game_servers(guild_id, provider, provider_service_id, game, platform, display_name, status, organization_id) VALUES($1,'NITRADO','159','DAYZ','PLAYSTATION','S','ACTIVE',$2) RETURNING id`, guild, org)
	inst := one(`INSERT INTO installations(organization_id, discord_guild_connection_id, game_server_id, status) VALUES($1,$2,$3,'READY') RETURNING id`, org, conn, server)
	player := one(`INSERT INTO players(guild_id, dayz_player_id, display_name) VALUES($1,'p','P') RETURNING id`, guild)
	purchase := func(key string) int64 {
		return one(`INSERT INTO shop_purchases(organization_id, installation_id, game_server_id, player_id, status, total_points, delivery_type, idempotency_key, paid_at)
			VALUES($1,$2,$3,$4,'PENDING_FULFILLMENT',1,'MANUAL',$5,NOW()) RETURNING id`, org, inst, server, player, key)
	}
	const oldInsert = `INSERT INTO shop_order_tickets(organization_id, installation_id, purchase_id, player_id, opened_by_discord_id, opened_via, reason) VALUES($1,$2,$3,$4,'12345',$5,'missing') RETURNING id`
	open := one(oldInsert, org, inst, purchase("purchase-k1"), player, "SITE")
	one(oldInsert, org, inst, purchase("purchase-k2"), player, "SYSTEM")
	resolved := one(oldInsert, org, inst, purchase("purchase-k3"), player, "DISCORD")
	one(`UPDATE shop_order_tickets SET status='RESOLVED', resolution='OTHER', resolution_note='n', resolved_at=NOW(), discord_channel_id='777' WHERE id=$1 RETURNING id`, resolved)
	if _, err := db.Pool.Exec(ctx, `INSERT INTO shop_ticket_discord_setup(guild_id, staff_role_id, category_id) VALUES($1,'11','22')`, guild); err != nil {
		t.Fatal(err)
	}
	const oldColumns = `SELECT string_agg(ROW(id, organization_id, installation_id, purchase_id, player_id, opened_by_discord_id, opened_via, reason, status, resolution, resolution_note,
 discord_channel_id, opened_at, resolved_at, resolved_by_user_id, updated_at, channel_attempts, channel_claimed_at)::text, '|' ORDER BY id) FROM shop_order_tickets`
	snapshot := func() (s string) {
		if err := db.Pool.QueryRow(ctx, oldColumns).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return
	}
	before := snapshot()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if after := snapshot(); after != before {
		t.Fatalf("order tickets changed:\n before %s\n after  %s", before, after)
	}
	if n := one(`SELECT COUNT(*) FROM shop_order_tickets WHERE kind='ORDER'`); n != 3 {
		t.Fatalf("%d of 3 tickets are ORDER", n)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("second start: %v", err)
	}

	// The previous bot keeps working on the new schema.
	p4 := purchase("purchase-k4")
	one(oldInsert, org, inst, p4, player, "SITE")
	one(`UPDATE shop_order_tickets SET status='RESOLVED', resolution='COMPLETED', resolved_at=NOW() WHERE id=$1 AND status='OPEN' RETURNING id`, open)

	refused := func(what, sql string, args ...any) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, sql, args...); err == nil {
			t.Errorf("%s was accepted", what)
		}
	}
	refused("a second open ticket for one order", oldInsert, org, inst, p4, player, "SITE")
	refused("an order ticket without a purchase", oldInsert, org, inst, nil, player, "SITE")
	refused("an order ticket resolved without a resolution", `UPDATE shop_order_tickets SET status='RESOLVED', resolved_at=NOW() WHERE purchase_id=$1`, p4)
	refused("an order ticket with a support status", `UPDATE shop_order_tickets SET status='WAITING_STAFF' WHERE purchase_id=$1`, p4)
	const general = `INSERT INTO shop_order_tickets(organization_id, installation_id, purchase_id, player_id, opened_by_discord_id, opened_via, reason, kind, status, category, subject, client_key, last_message_at)
 VALUES($1,$2,$3,$4,'12345','SITE','help','GENERAL',$5,'BUG','Subject',$6,NOW()) RETURNING id`
	one(general, org, inst, nil, player, "WAITING_STAFF", "key-000001")
	refused("a general ticket with a purchase", general, org, inst, p4, player, "WAITING_STAFF", "key-000002")
	refused("a general ticket with an order status", general, org, inst, nil, player, "OPEN", "key-000003")
	refused("a closed general ticket without a time", general, org, inst, nil, player, "CLOSED", "key-000004")
	refused("a repeated client key", general, org, inst, nil, player, "WAITING_STAFF", "key-000001")
}
