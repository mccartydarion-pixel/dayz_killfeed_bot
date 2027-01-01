//go:build integration

package database

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Migration 0167 on a database that already holds a shop: every category, product, purchase and
// purchase item keeps every value, every column, index and constraint that existed is still there
// unchanged, the statements the previous bot runs still work, and the new rules keep a department
// product apart from an ordinary one (docs/SHOP_CONSTRUCTION.md).
func TestShopConstructionMigrationKeepsTheExistingShop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db := isolatedDB(t, ctx, fmt.Sprintf("mig_construction_%d", time.Now().UnixNano()))
	cut := indexOfMigration("0167_shop_construction_department")
	if cut < 0 {
		t.Fatal("0167 is not registered")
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
	user := one(`INSERT INTO app_users(discord_user_id, discord_username) VALUES('900000167','u') RETURNING id`)
	org := one(`INSERT INTO organizations(name, slug, owner_user_id) VALUES('O','o-mig167',$1) RETURNING id`, user)
	guild := one(`INSERT INTO guilds(discord_guild_id) VALUES('g-mig167') RETURNING id`)
	conn := one(`INSERT INTO discord_guild_connections(organization_id, guild_id, guild_name, bot_installed, permissions_verified) VALUES($1,$2,'G',TRUE,TRUE) RETURNING id`, org, guild)
	server := one(`INSERT INTO game_servers(guild_id, provider, provider_service_id, game, platform, display_name, status, organization_id) VALUES($1,'NITRADO','167','DAYZ','PLAYSTATION','S','ACTIVE',$2) RETURNING id`, guild, org)
	inst := one(`INSERT INTO installations(organization_id, discord_guild_connection_id, game_server_id, status) VALUES($1,$2,$3,'READY') RETURNING id`, org, conn, server)
	player := one(`INSERT INTO players(guild_id, dayz_player_id, display_name) VALUES($1,'p','P') RETURNING id`, guild)

	// The shop as the previous bot wrote it: a category, a pickup product, an automatic coordinate
	// product with a picture key, and two purchases with their items.
	const oldProduct = `INSERT INTO shop_products(organization_id, installation_id, category_id, name, slug, price_points, product_type) VALUES($1,$2,$3,$4,$5,100,'ITEM') RETURNING id`
	category := one(`INSERT INTO shop_categories(organization_id, installation_id, name, slug, description) VALUES($1,$2,'Tools','tools','Old tools') RETURNING id`, org, inst)
	pickup := one(oldProduct, org, inst, category, "Old Compass", "old-compass")
	auto := one(`INSERT INTO shop_products(organization_id, installation_id, name, slug, price_points, product_type, delivery_policy, auto_delivery, class_name, image_key, stock_mode, stock_quantity, purchase_limit)
		VALUES($1,$2,'Old Rifle','old-rifle',2500,'ITEM','MANUAL_COORDINATE',TRUE,'M4A1','old/key.png','FINITE',7,3) RETURNING id`, org, inst)
	purchase := func(key, status string) int64 {
		return one(`INSERT INTO shop_purchases(organization_id, installation_id, game_server_id, player_id, status, total_points, delivery_type, idempotency_key, paid_at)
			VALUES($1,$2,$3,$4,$5,200,'MANUAL',$6,NOW()) RETURNING id`, org, inst, server, player, status, key)
	}
	const oldItem = `INSERT INTO shop_purchase_items(purchase_id, product_id, product_name, unit_price_points, quantity, line_total_points) VALUES($1,$2,$3,100,2,200) RETURNING id`
	pending := purchase("purchase-167-a", "PENDING_FULFILLMENT")
	one(oldItem, pending, pickup, "Old Compass")
	one(oldItem, purchase("purchase-167-b", "PAID"), auto, "Old Rifle")

	// What 0167 adds, per table. Everything else must read exactly as before.
	added := map[string][]string{
		"shop_categories":     {"department"},
		"shop_products":       {"department", "sku", "unit_label", "image_alt", "max_order_quantity", "unavailable_reason"},
		"shop_purchases":      {"department", "cart_sha256"},
		"shop_purchase_items": {"sku", "unit_label", "class_name"},
	}
	tables := []string{"shop_categories", "shop_products", "shop_purchases", "shop_purchase_items"}
	rows := func() string {
		t.Helper()
		var all string
		for _, table := range tables {
			var s string
			if err := db.Pool.QueryRow(ctx, fmt.Sprintf(`SELECT COALESCE(jsonb_agg(to_jsonb(t) - $1::text[] ORDER BY t.id), '[]'::jsonb)::text FROM %s t`, table), added[table]).Scan(&s); err != nil {
				t.Fatalf("%s: %v", table, err)
			}
			all += table + "=" + s + "\n"
		}
		return all
	}
	// shape lists every column, index and constraint of the four tables, one line each.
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
   JOIN pg_namespace n ON n.oid=r.relnamespace WHERE n.nspname=current_schema() AND r.relname = ANY($1)) x`, tables).Scan(&lines); err != nil {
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
		t.Fatalf("existing shop rows changed:\n before %s\n after  %s", rowsBefore, after)
	}
	shapeAfter := map[string]bool{}
	for _, line := range shape() {
		shapeAfter[line] = true
	}
	for _, line := range shapeBefore {
		if !shapeAfter[line] {
			t.Errorf("the migration changed or removed: %s", line)
		}
	}
	// Every existing row is an ordinary one: no department, no sku, empty labels.
	if n := one(`SELECT (SELECT COUNT(*) FROM shop_categories WHERE department IS NOT NULL)
 + (SELECT COUNT(*) FROM shop_products WHERE department IS NOT NULL OR sku IS NOT NULL OR unit_label <> '' OR image_alt <> '' OR max_order_quantity IS NOT NULL OR unavailable_reason <> '')
 + (SELECT COUNT(*) FROM shop_purchases WHERE department IS NOT NULL OR cart_sha256 IS NOT NULL)
 + (SELECT COUNT(*) FROM shop_purchase_items WHERE sku IS NOT NULL OR unit_label <> '' OR class_name IS NOT NULL)`); n != 0 {
		t.Fatalf("%d existing rows were given department values", n)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("second start: %v", err)
	}
	if after := rows(); after != rowsBefore {
		t.Fatal("a repeated start changed existing shop rows")
	}

	// The previous bot keeps working on the new schema: the ordinary shop is not restricted.
	one(oldProduct, org, inst, category, "New Ordinary Lamp", "new-ordinary-lamp")
	one(oldItem, purchase("purchase-167-c", "PAID"), pickup, "Old Compass")
	one(`UPDATE shop_products SET price_points=150, class_name='Compass', product_type='CUSTOM', updated_at=NOW() WHERE id=$1 RETURNING id`, pickup)
	one(`UPDATE shop_products SET auto_delivery=FALSE, class_name=NULL, stock_quantity=6 WHERE id=$1 RETURNING id`, auto)
	one(`UPDATE shop_purchases SET status='FULFILLED', fulfilled_at=NOW() WHERE id=$1 RETURNING id`, pending)

	// The new rules.
	const deptProduct = `INSERT INTO shop_products(organization_id, installation_id, name, slug, price_points, product_type, class_name, department, sku, auto_delivery, delivery_policy)
 VALUES($1,$2,$3,$4,750,$5,$6,$7,$8,$9,$10) RETURNING id`
	nails := one(deptProduct, org, inst, "Box of Nails", "construction-nails", "ITEM", "NailBox", "construction", "construction-nails", false, "MANUAL_PICKUP")
	refused := func(what, sql string, args ...any) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, sql, args...); err == nil {
			t.Errorf("%s was accepted", what)
		}
	}
	refused("the same sku twice in one installation", deptProduct, org, inst, "Nails Again", "construction-nails-2", "ITEM", "NailBox", "construction", "construction-nails", false, "MANUAL_PICKUP")
	refused("a department product without a sku", deptProduct, org, inst, "No Sku", "no-sku", "ITEM", "NailBox", "construction", nil, false, "MANUAL_PICKUP")
	refused("a sku without a department", deptProduct, org, inst, "No Department", "no-department", "ITEM", "NailBox", nil, "construction-x", false, "MANUAL_PICKUP")
	refused("an unknown department", deptProduct, org, inst, "Unknown", "unknown-department", "ITEM", "NailBox", "weapons", "weapons-x", false, "MANUAL_PICKUP")
	refused("a department product without a class name", deptProduct, org, inst, "No Class", "no-class", "ITEM", nil, "construction", "construction-a", false, "MANUAL_PICKUP")
	refused("a department product that is not an ITEM", deptProduct, org, inst, "Vehicle", "dept-vehicle", "VEHICLE", "Truck", "construction", "construction-b", false, "MANUAL_PICKUP")
	refused("an automatic department product", deptProduct, org, inst, "Auto", "dept-auto", "ITEM", "NailBox", "construction", "construction-c", true, "MANUAL_PICKUP")
	refused("a coordinate department product", deptProduct, org, inst, "Coordinate", "dept-coordinate", "ITEM", "NailBox", "construction", "construction-d", false, "MANUAL_COORDINATE")
	refused("an ordinary product moved into the department", `UPDATE shop_products SET department='construction', sku='construction-e', class_name='Compass', product_type='ITEM' WHERE id=$1`, pickup)
	refused("a department product moved out of the department", `UPDATE shop_products SET department=NULL, sku=NULL WHERE id=$1`, nails)
	refused("a department product's sku changed", `UPDATE shop_products SET sku='construction-f' WHERE id=$1`, nails)
	refused("a department product's class name changed", `UPDATE shop_products SET class_name='M4A1' WHERE id=$1`, nails)
	refused("a department product switched to automatic delivery", `UPDATE shop_products SET auto_delivery=TRUE WHERE id=$1`, nails)
	refused("a cart order without its cart digest", `UPDATE shop_purchases SET department='construction' WHERE id=$1`, pending)
	refused("a cart digest on an ordinary purchase", `UPDATE shop_purchases SET cart_sha256=repeat('a',64) WHERE id=$1`, pending)
	// What a department product may change: price, stock, labels, availability.
	one(`UPDATE shop_products SET price_points=800, stock_mode='FINITE', stock_quantity=5, unit_label='box', max_order_quantity=10, is_active=FALSE, unavailable_reason='later' WHERE id=$1 RETURNING id`, nails)
	one(`UPDATE shop_purchases SET department='construction', cart_sha256=repeat('a',64) WHERE id=$1 RETURNING id`, pending)
}
