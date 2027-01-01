//go:build integration

package database

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Migrations 0168, 0169 and 0170 on a database that already holds a shop with deliveries, an automatic
// delivery switch and an open delivery attempt (docs/SHOP_CONSTRUCTION_DELIVERY.md): every existing
// row keeps every value, every column, index and constraint that existed is still there unchanged,
// the department switch is off, an attempt without lines behaves as before, and the new rules hold.
func TestShopRestartDeliveryMigrationsKeepTheExistingShop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := isolatedDB(t, ctx, fmt.Sprintf("mig_restart_%d", time.Now().UnixNano()))
	cut := indexOfMigration("0168_shop_delivery_attempt_lines")
	if cut < 0 || indexOfMigration("0169_shop_construction_restart_delivery") != cut+1 {
		t.Fatal("0168 and 0169 are not registered one after the other")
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
	// ledger runs statements the way the repository does: with an actor bound to the transaction.
	ledger := func(sql string, args ...any) error {
		tx, err := db.Pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `SELECT set_config('champion.actor', 'migration-test', true), set_config('champion.evidence', 'test', true)`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	user := one(`INSERT INTO app_users(discord_user_id, discord_username) VALUES('900000168','u') RETURNING id`)
	org := one(`INSERT INTO organizations(name, slug, owner_user_id) VALUES('O','o-mig168',$1) RETURNING id`, user)
	guild := one(`INSERT INTO guilds(discord_guild_id) VALUES('g-mig168') RETURNING id`)
	conn := one(`INSERT INTO discord_guild_connections(organization_id, guild_id, guild_name, bot_installed, permissions_verified) VALUES($1,$2,'G',TRUE,TRUE) RETURNING id`, org, guild)
	server := one(`INSERT INTO game_servers(guild_id, provider, provider_service_id, game, platform, display_name, status, organization_id) VALUES($1,'NITRADO','168','DAYZ','PLAYSTATION','S','ACTIVE',$2) RETURNING id`, guild, org)
	inst := one(`INSERT INTO installations(organization_id, discord_guild_connection_id, game_server_id, status) VALUES($1,$2,$3,'READY') RETURNING id`, org, conn, server)
	player := one(`INSERT INTO players(guild_id, dayz_player_id, display_name) VALUES($1,'p','P') RETURNING id`, guild)

	purchase := func(key string, department bool) int64 {
		if department {
			return one(`INSERT INTO shop_purchases(organization_id, installation_id, game_server_id, player_id, status, total_points, delivery_type, idempotency_key, paid_at, department, cart_sha256)
				VALUES($1,$2,$3,$4,'PENDING_FULFILLMENT',10,'MANUAL',$5,NOW(),'construction',repeat('a',64)) RETURNING id`, org, inst, server, player, key)
		}
		return one(`INSERT INTO shop_purchases(organization_id, installation_id, game_server_id, player_id, status, total_points, delivery_type, idempotency_key, paid_at)
			VALUES($1,$2,$3,$4,'PENDING_FULFILLMENT',10,'MANUAL',$5,NOW()) RETURNING id`, org, inst, server, player, key)
	}
	item := func(p int64, name, class string, qty int) {
		one(`INSERT INTO shop_purchase_items(purchase_id, product_name, unit_price_points, quantity, line_total_points, class_name) VALUES($1,$2,1,$3::int,$3::bigint,$4) RETURNING id`, p, name, qty, class)
	}
	coordinate := func(p int64) int64 {
		return one(`INSERT INTO shop_deliveries(purchase_id, organization_id, installation_id, game_server_id, player_id, delivery_policy, map_key, coord_x, coord_z, status)
			VALUES($1,$2,$3,$4,$5,'MANUAL_COORDINATE','chernarusplus',4621.1,8397.2,'MANUAL_READY') RETURNING id`, p, org, inst, server, player)
	}
	pickup := func(p int64) int64 {
		return one(`INSERT INTO shop_deliveries(purchase_id, organization_id, installation_id, game_server_id, player_id, delivery_policy, status)
			VALUES($1,$2,$3,$4,$5,'MANUAL_PICKUP','MANUAL_READY') RETURNING id`, p, org, inst, server, player)
	}
	const newAttempt = `INSERT INTO shop_delivery_attempts(organization_id, installation_id, delivery_id, attempt, attempt_id, fingerprint, artifact_path,
 class_name, quantity, pos_x, pos_y, pos_z, drop_source_file, drop_source_offset)
VALUES($1,$2,$3,1,$4,$5,'custom/champion_shop_delivery.json',$6,$7,4621.1,319.6,8397.2,'DayZServer_PS4_x64_2026-10-01_08-00-00.ADM',853)`
	attempt := func(d int64, class string, qty int) error {
		return ledger(newAttempt, org, inst, d, fmt.Sprintf("champion:d%d:a1", d), strings.Repeat("ab", 32), class, qty)
	}
	attemptRow := func(d int64) int64 {
		return one(`SELECT id FROM shop_delivery_attempts WHERE delivery_id=$1`, d)
	}

	// The shop as the previous bot wrote it.
	oldPurchase := purchase("mig168-ordinary-1", false)
	item(oldPurchase, "Bandage", "BandageDressing", 2)
	oldDelivery := coordinate(oldPurchase)
	if err := attempt(oldDelivery, "BandageDressing", 2); err != nil {
		t.Fatal(err)
	}
	cartBefore := purchase("mig168-cart-before", true)
	item(cartBefore, "Box of Nails", "NailBox", 1)
	cartBeforeDelivery := pickup(cartBefore)
	// Before 0168 the ledger refuses an attempt for a pickup order, department or not.
	if err := attempt(cartBeforeDelivery, "NailBox", 1); err == nil {
		t.Fatal("before 0168 a pickup order must not get an attempt")
	}
	one(`INSERT INTO shop_auto_delivery_settings(installation_id, organization_id, enabled) VALUES($1,$2,TRUE) RETURNING installation_id`, inst, org)

	added := map[string][]string{
		"shop_deliveries": {"restart_delivery_note", "restart_delivery_noted_at", "delivery_preference", "purchase_pos_x", "purchase_pos_z", "purchase_pos_y",
			"purchase_pos_observed_at", "purchase_pos_source_file", "purchase_pos_source_offset", "restart_position_source"},
		"shop_auto_delivery_settings": {"construction_restart_delivery"},
		"shop_delivery_attempts":      {},
		"shop_purchases":              {},
		"shop_purchase_items":         {},
	}
	key := map[string]string{"shop_auto_delivery_settings": "installation_id"}
	tables := []string{"shop_deliveries", "shop_auto_delivery_settings", "shop_delivery_attempts", "shop_purchases", "shop_purchase_items"}
	rows := func() string {
		t.Helper()
		var all string
		for _, table := range tables {
			k := key[table]
			if k == "" {
				k = "id"
			}
			var s string
			if err := db.Pool.QueryRow(ctx, fmt.Sprintf(`SELECT COALESCE(jsonb_agg(to_jsonb(t) - $1::text[] ORDER BY t.%s), '[]'::jsonb)::text FROM %s t`, k, table), added[table]).Scan(&s); err != nil {
				t.Fatalf("%s: %v", table, err)
			}
			all += table + "=" + s + "\n"
		}
		var events string
		if err := db.Pool.QueryRow(ctx, `SELECT COALESCE(string_agg(row_to_json(x)::text, '|' ORDER BY x.id), '') FROM shop_delivery_attempt_events x`).Scan(&events); err != nil {
			t.Fatal(err)
		}
		return all + "events=" + events
	}
	shape := func() []string {
		t.Helper()
		var lines []string
		if err := db.Pool.QueryRow(ctx, `SELECT array_agg(line ORDER BY line) FROM (
 SELECT 'column '||table_name||'.'||column_name||' '||data_type||' '||is_nullable||' '||COALESCE(column_default,'') AS line
   FROM information_schema.columns WHERE table_schema=current_schema() AND table_name = ANY($1)
 UNION ALL
 SELECT 'index '||indexdef FROM pg_indexes WHERE schemaname=current_schema() AND tablename = ANY($1)
 UNION ALL
 SELECT 'constraint '||r.relname||' '||c.conname||' '||pg_get_constraintdef(c.oid) FROM pg_constraint c JOIN pg_class r ON r.oid=c.conrelid
   JOIN pg_namespace n ON n.oid=r.relnamespace WHERE n.nspname=current_schema() AND r.relname = ANY($1)
 UNION ALL
 SELECT 'storage '||r.relname||' '||r.relfilenode::text FROM pg_class r JOIN pg_namespace n ON n.oid=r.relnamespace
  WHERE n.nspname=current_schema() AND r.relkind='r' AND r.relname = ANY($1)) x`, tables).Scan(&lines); err != nil {
			t.Fatal(err)
		}
		return lines
	}
	rowsBefore, shapeBefore := rows(), shape()
	if len(shapeBefore) < 60 {
		t.Fatalf("only %d columns, indexes and constraints before the upgrade; the comparison would prove little", len(shapeBefore))
	}

	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if after := rows(); after != rowsBefore {
		t.Fatalf("existing rows changed:\n before %s\n after  %s", rowsBefore, after)
	}
	shapeAfter := map[string]bool{}
	for _, line := range shape() {
		shapeAfter[line] = true
	}
	for _, line := range shapeBefore {
		if !shapeAfter[line] {
			t.Errorf("the migrations changed, removed or rewrote: %s", line)
		}
	}
	// Everything new is off or empty for what existed.
	if n := one(`SELECT (SELECT COUNT(*) FROM shop_auto_delivery_settings WHERE construction_restart_delivery)
 + (SELECT COUNT(*) FROM shop_deliveries WHERE restart_delivery_note IS NOT NULL OR restart_delivery_noted_at IS NOT NULL)
 + (SELECT COUNT(*) FROM shop_deliveries WHERE delivery_preference IS NOT NULL OR purchase_pos_x IS NOT NULL OR purchase_pos_z IS NOT NULL OR purchase_pos_y IS NOT NULL
      OR purchase_pos_observed_at IS NOT NULL OR purchase_pos_source_file IS NOT NULL OR purchase_pos_source_offset IS NOT NULL OR restart_position_source IS NOT NULL)
 + (SELECT COUNT(*) FROM shop_delivery_attempt_lines)`); n != 0 {
		t.Fatalf("%d existing rows were given restart-delivery values", n)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("second start: %v", err)
	}
	if after := rows(); after != rowsBefore {
		t.Fatal("a repeated start changed existing rows")
	}
	for _, name := range []string{"0168_shop_delivery_attempt_lines", "0169_shop_construction_restart_delivery", "0170_shop_delivery_preference"} {
		if n := one(`SELECT COUNT(*) FROM schema_migrations WHERE name=$1`, name); n != 1 {
			t.Fatalf("%s recorded %d times", name, n)
		}
	}

	// An attempt without lines behaves as before: the ordinary attempt is prepared, and the delivery
	// it may have put on the server still cannot be cancelled.
	if err := ledger(`UPDATE shop_delivery_attempts SET state='FILE_PREPARED' WHERE delivery_id=$1 AND state='PLAN_CREATED'`, oldDelivery); err != nil {
		t.Fatalf("an ordinary attempt without lines: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, `UPDATE shop_deliveries SET status='CANCELLED', cancelled_at=NOW(), cancel_reason='REFUNDED' WHERE id=$1`, oldDelivery); err == nil {
		t.Fatal("the exposure guard no longer protects a prepared attempt")
	}
	// The ledger still refuses what it refused: a second attempt, an ordinary pickup order, a change without an actor.
	if err := attempt(oldDelivery, "BandageDressing", 2); err == nil {
		t.Fatal("a second attempt for the same delivery was accepted")
	}
	ordinaryPickup := purchase("mig168-ordinary-pickup", false)
	item(ordinaryPickup, "Compass", "Compass", 1)
	if err := attempt(pickup(ordinaryPickup), "Compass", 1); err == nil {
		t.Fatal("an ordinary pickup order got an attempt")
	}
	if _, err := db.Pool.Exec(ctx, newAttempt, org, inst, cartBeforeDelivery, fmt.Sprintf("champion:d%d:a1", cartBeforeDelivery), strings.Repeat("ab", 32), "NailBox", 1); err == nil {
		t.Fatal("an attempt without champion.actor was accepted")
	}

	// The new rules: a department pickup order takes one attempt with lines.
	cart := purchase("mig168-cart", true)
	item(cart, "Box of Nails", "NailBox", 2)
	item(cart, "Hammer", "Hammer", 1)
	cartDelivery := pickup(cart)
	if err := attempt(cartDelivery, "NailBox", 3); err != nil {
		t.Fatalf("an attempt for a department order: %v", err)
	}
	row := attemptRow(cartDelivery)
	const line = `INSERT INTO shop_delivery_attempt_lines(attempt_row_id, line_no, class_name, quantity) VALUES($1,$2,$3,$4)`
	prepare := func(d int64) error {
		return ledger(`UPDATE shop_delivery_attempts SET state='FILE_PREPARED' WHERE delivery_id=$1 AND state='PLAN_CREATED'`, d)
	}
	if err := prepare(cartDelivery); err == nil {
		t.Fatal("a cart attempt was prepared without lines")
	}
	refused := func(what, sql string, args ...any) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, sql, args...); err == nil {
			t.Errorf("%s was accepted", what)
		}
	}
	refused("a line numbered 2 before line 1", line, row, 2, "NailBox", 2)
	refused("a line with a path as its class", line, row, 1, "dz/structures/x.p3d", 1)
	refused("a line of 11 units", line, row, 1, "NailBox", 11)
	if _, err := db.Pool.Exec(ctx, line, row, 1, "NailBox", 2); err != nil {
		t.Fatalf("line 1: %v", err)
	}
	refused("the same class twice", line, row, 2, "NailBox", 1)
	if err := prepare(cartDelivery); err == nil {
		t.Fatal("a cart attempt was prepared with a line missing")
	}
	if _, err := db.Pool.Exec(ctx, line, row, 2, "Hammer", 1); err != nil {
		t.Fatalf("line 2: %v", err)
	}
	refused("a changed line", `UPDATE shop_delivery_attempt_lines SET quantity=1 WHERE attempt_row_id=$1 AND line_no=1`, row)
	refused("a removed line", `DELETE FROM shop_delivery_attempt_lines WHERE attempt_row_id=$1 AND line_no=2`, row)
	if err := prepare(cartDelivery); err != nil {
		t.Fatalf("a cart attempt with exactly the order's lines: %v", err)
	}
	refused("a line added after the attempt was prepared", line, row, 3, "Shovel", 1)
	refused("a line changed after the attempt was prepared", `UPDATE shop_delivery_attempt_lines SET class_name='M4A1' WHERE attempt_row_id=$1 AND line_no=1`, row)
	if n := one(`SELECT COUNT(*) FROM shop_delivery_attempt_lines WHERE attempt_row_id=$1`, row); n != 2 {
		t.Fatalf("%d lines, want 2", n)
	}
	// While the cart attempt may have put items on the server the order cannot be cancelled or fulfilled by hand.
	refused("cancelling a delivery with a prepared cart attempt", `UPDATE shop_deliveries SET status='CANCELLED', cancelled_at=NOW(), cancel_reason='REFUNDED' WHERE id=$1`, cartDelivery)
	refused("fulfilling a delivery with a prepared cart attempt", `UPDATE shop_deliveries SET status='FULFILLED', fulfilled_at=NOW() WHERE id=$1`, cartDelivery)

	// Lines that are not the order: another class, another quantity, a total that differs.
	for name, ls := range map[string][][2]any{
		"another class":     {{"NailBox", 2}, {"Shovel", 1}},
		"another quantity":  {{"NailBox", 1}, {"Hammer", 2}},
		"a missing line":    {{"NailBox", 3}},
		"an unordered item": {{"NailBox", 2}, {"Hammer", 1}, {"Shovel", 1}},
	} {
		p := purchase("mig168-bad-"+strings.ReplaceAll(name, " ", "-"), true)
		item(p, "Box of Nails", "NailBox", 2)
		item(p, "Hammer", "Hammer", 1)
		d := pickup(p)
		if err := attempt(d, "NailBox", 3); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for i, l := range ls {
			if _, err := db.Pool.Exec(ctx, line, attemptRow(d), i+1, l[0], l[1]); err != nil {
				t.Fatalf("%s line %d: %v", name, i+1, err)
			}
		}
		if err := prepare(d); err == nil {
			t.Errorf("an attempt with %s was prepared", name)
		}
		// Never written to the server: it is abandoned, and the order can be refunded.
		if err := ledger(`UPDATE shop_delivery_attempts SET state='ABANDONED' WHERE delivery_id=$1 AND state='PLAN_CREATED'`, d); err != nil {
			t.Fatalf("%s: abandon: %v", name, err)
		}
		if _, err := db.Pool.Exec(ctx, `UPDATE shop_deliveries SET status='CANCELLED', cancelled_at=NOW(), cancel_reason='REFUNDED' WHERE id=$1`, d); err != nil {
			t.Fatalf("%s: cancel after abandon: %v", name, err)
		}
	}

	// The note takes a short code only, and the switch is a plain boolean.
	one(`UPDATE shop_deliveries SET restart_delivery_note='NO_POSITION', restart_delivery_noted_at=NOW() WHERE id=$1 RETURNING id`, cartBeforeDelivery)
	refused("a free-text note", `UPDATE shop_deliveries SET restart_delivery_note='the player is not online' WHERE id=$1`, cartBeforeDelivery)
	one(`UPDATE shop_auto_delivery_settings SET construction_restart_delivery=TRUE WHERE installation_id=$1 RETURNING installation_id`, inst)

	// 0170, the delivery preference. A delivery written before it has none and may still be changed
	// in every other way; the preference and the purchase position are written once, whole, and
	// only together with PURCHASE_POSITION.
	refused("an unknown preference", `UPDATE shop_deliveries SET delivery_preference='ANYWHERE' WHERE id=$1`, cartBeforeDelivery)
	refused("a preference given to an existing delivery", `UPDATE shop_deliveries SET delivery_preference='LOGOUT_POSITION' WHERE id=$1`, cartBeforeDelivery)
	const preferred = `INSERT INTO shop_deliveries(purchase_id, organization_id, installation_id, game_server_id, player_id, delivery_policy, status,
 delivery_preference, purchase_pos_x, purchase_pos_z, purchase_pos_y, purchase_pos_observed_at, purchase_pos_source_file, purchase_pos_source_offset)
VALUES($1,$2,$3,$4,$5,'MANUAL_PICKUP','MANUAL_READY',$6,$7,$8,$9,$10,$11,$12)`
	observed := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	const boot = "DayZServer_PS4_x64_2026-10-01_08-00-00.ADM"
	fresh := func(key string) int64 {
		p := purchase(key, true)
		item(p, "Box of Nails", "NailBox", 1)
		return p
	}
	refused("a purchase position on a LOGOUT_POSITION order", preferred, fresh("mig170-a"), org, inst, server, player, "LOGOUT_POSITION", 4621.1, 8397.2, 319.6, observed, boot, 853)
	refused("a purchase position without a preference", preferred, fresh("mig170-b"), org, inst, server, player, nil, 4621.1, 8397.2, 319.6, observed, boot, 853)
	refused("a purchase position without its altitude", preferred, fresh("mig170-c"), org, inst, server, player, "PURCHASE_POSITION", 4621.1, 8397.2, nil, observed, boot, 853)
	refused("a purchase position without its source line", preferred, fresh("mig170-d"), org, inst, server, player, "PURCHASE_POSITION", 4621.1, 8397.2, 319.6, observed, nil, nil)
	refused("a purchase position at offset 0", preferred, fresh("mig170-e"), org, inst, server, player, "PURCHASE_POSITION", 4621.1, 8397.2, 319.6, observed, boot, 0)
	fixedPurchase := fresh("mig170-fixed")
	if _, err := db.Pool.Exec(ctx, preferred, fixedPurchase, org, inst, server, player, "PURCHASE_POSITION", 4621.1, 8397.2, 319.6, observed, boot, 853); err != nil {
		t.Fatalf("a PURCHASE_POSITION delivery: %v", err)
	}
	fixed := one(`SELECT id FROM shop_deliveries WHERE purchase_id=$1`, fixedPurchase)
	refused("a changed preference", `UPDATE shop_deliveries SET delivery_preference='LOGOUT_POSITION', purchase_pos_x=NULL, purchase_pos_z=NULL, purchase_pos_y=NULL,
 purchase_pos_observed_at=NULL, purchase_pos_source_file=NULL, purchase_pos_source_offset=NULL WHERE id=$1`, fixed)
	refused("a moved purchase position", `UPDATE shop_deliveries SET purchase_pos_x=1 WHERE id=$1`, fixed)
	refused("a re-dated purchase position", `UPDATE shop_deliveries SET purchase_pos_observed_at=NOW() WHERE id=$1`, fixed)
	refused("a removed purchase position", `UPDATE shop_deliveries SET purchase_pos_y=NULL WHERE id=$1`, fixed)
	refused("an unknown position source", `UPDATE shop_deliveries SET restart_position_source='GUESS' WHERE id=$1`, fixed)
	// Everything else about the delivery still changes as before.
	one(`UPDATE shop_deliveries SET restart_position_source='PURCHASE', restart_delivery_note=NULL WHERE id=$1 RETURNING id`, fixed)
	one(`UPDATE shop_deliveries SET status='CANCELLED', cancelled_at=NOW(), cancel_reason='REFUNDED' WHERE id=$1 RETURNING id`, fixed)
	logoutPurchase := fresh("mig170-logout")
	if _, err := db.Pool.Exec(ctx, preferred, logoutPurchase, org, inst, server, player, "LOGOUT_POSITION", nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("a LOGOUT_POSITION delivery: %v", err)
	}
	// A PURCHASE_POSITION order placed while staff deliver everything has no position.
	if _, err := db.Pool.Exec(ctx, preferred, fresh("mig170-staff"), org, inst, server, player, "PURCHASE_POSITION", nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("a PURCHASE_POSITION delivery without a position: %v", err)
	}

	// Deleting an order still cascades through its attempt and the attempt's lines.
	if _, err := db.Pool.Exec(ctx, `DELETE FROM shop_purchases WHERE id=$1`, cart); err != nil {
		t.Fatalf("cascade delete: %v", err)
	}
	if n := one(`SELECT COUNT(*) FROM shop_delivery_attempt_lines WHERE attempt_row_id=$1`, row); n != 0 {
		t.Fatalf("%d lines survived their attempt", n)
	}
}
