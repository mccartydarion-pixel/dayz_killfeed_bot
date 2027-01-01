package database

// ShopConstructionDepartmentSQL (migration 0167, docs/SHOP_CONSTRUCTION.md) is the storage of the
// shop department "Construction & Base Supplies": a fixed list of products that is bought as one
// cart order and handed over by staff.
//
// Additive only: new nullable or defaulted columns, two partial unique indexes, three checks that
// hold for every existing row (department is NULL everywhere before this migration) and one
// trigger. No existing row is rewritten and no existing object is replaced.
//
//   - shop_categories.department / shop_products.department: NULL for the ordinary shop. A row with
//     a department is left out of the ordinary catalog, purchase, intent and trader paths by the
//     repository and is reached only through the department's own routes.
//   - shop_products.sku: the product's key in the department's fixed definition (code,
//     internal/shop/construction), unique per installation. A product has a sku exactly when it
//     has a department.
//   - shop_products.unit_label, image_alt, max_order_quantity, unavailable_reason: what the
//     department shows and enforces per product. image_key (reserved since 0036) now names the
//     product's picture in the asset store.
//   - A department product is always a staff pickup of one ITEM with a DayZ class name and is never
//     delivered automatically (shop_products_department_manual), and its department, sku, class
//     name, product type and tenant never change (trg_shop_products_department_guard). The same
//     trigger keeps an ordinary product from being moved into a department.
//   - shop_purchases.department / cart_sha256: a cart order carries its department and the digest of
//     its canonical cart, which binds its idempotency key to the exact lines it was placed with.
//   - shop_purchase_items.sku, unit_label, class_name: the snapshot of each cart line.
const ShopConstructionDepartmentSQL = `
ALTER TABLE shop_categories
    ADD COLUMN IF NOT EXISTS department TEXT CHECK (department IS NULL OR department IN ('construction'));
CREATE UNIQUE INDEX IF NOT EXISTS uq_shop_categories_department_name
    ON shop_categories (installation_id, department, name) WHERE department IS NOT NULL;

ALTER TABLE shop_products
    ADD COLUMN IF NOT EXISTS department TEXT CHECK (department IS NULL OR department IN ('construction')),
    ADD COLUMN IF NOT EXISTS sku TEXT CHECK (sku IS NULL OR sku ~ '^[a-z0-9][a-z0-9-]{1,62}$'),
    ADD COLUMN IF NOT EXISTS unit_label TEXT NOT NULL DEFAULT '' CHECK (char_length(unit_label) <= 60),
    ADD COLUMN IF NOT EXISTS image_alt TEXT NOT NULL DEFAULT '' CHECK (char_length(image_alt) <= 200),
    ADD COLUMN IF NOT EXISTS max_order_quantity INTEGER CHECK (max_order_quantity IS NULL OR max_order_quantity BETWEEN 1 AND 100),
    ADD COLUMN IF NOT EXISTS unavailable_reason TEXT NOT NULL DEFAULT '' CHECK (char_length(unavailable_reason) <= 200);
CREATE UNIQUE INDEX IF NOT EXISTS uq_shop_products_installation_sku
    ON shop_products (installation_id, sku) WHERE sku IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_shop_products_department
    ON shop_products (installation_id, department, sort_order, id) WHERE department IS NOT NULL;

ALTER TABLE shop_products DROP CONSTRAINT IF EXISTS shop_products_department_sku;
ALTER TABLE shop_products ADD CONSTRAINT shop_products_department_sku
    CHECK ((department IS NULL) = (sku IS NULL));
ALTER TABLE shop_products DROP CONSTRAINT IF EXISTS shop_products_department_manual;
ALTER TABLE shop_products ADD CONSTRAINT shop_products_department_manual
    CHECK (department IS NULL OR (NOT auto_delivery AND class_name IS NOT NULL AND product_type = 'ITEM'
        AND delivery_type = 'MANUAL' AND delivery_policy = 'MANUAL_PICKUP'));

CREATE OR REPLACE FUNCTION shop_products_department_guard() RETURNS trigger LANGUAGE plpgsql AS $fn$
BEGIN
    IF NEW.department IS DISTINCT FROM OLD.department OR NEW.sku IS DISTINCT FROM OLD.sku THEN
        RAISE EXCEPTION 'the department and sku of a shop product never change'
            USING ERRCODE = '23514', CONSTRAINT = 'shop_products_department_immutable';
    END IF;
    IF OLD.department IS NOT NULL AND (NEW.class_name IS DISTINCT FROM OLD.class_name
        OR NEW.product_type IS DISTINCT FROM OLD.product_type
        OR NEW.installation_id IS DISTINCT FROM OLD.installation_id
        OR NEW.organization_id IS DISTINCT FROM OLD.organization_id) THEN
        RAISE EXCEPTION 'the class name, type and tenant of a department product never change'
            USING ERRCODE = '23514', CONSTRAINT = 'shop_products_department_immutable';
    END IF;
    RETURN NEW;
END
$fn$;
DROP TRIGGER IF EXISTS trg_shop_products_department_guard ON shop_products;
CREATE TRIGGER trg_shop_products_department_guard BEFORE UPDATE ON shop_products
    FOR EACH ROW EXECUTE FUNCTION shop_products_department_guard();

ALTER TABLE shop_purchases
    ADD COLUMN IF NOT EXISTS department TEXT CHECK (department IS NULL OR department IN ('construction')),
    ADD COLUMN IF NOT EXISTS cart_sha256 TEXT CHECK (cart_sha256 IS NULL OR cart_sha256 ~ '^[0-9a-f]{64}$');
ALTER TABLE shop_purchases DROP CONSTRAINT IF EXISTS shop_purchases_department_cart;
ALTER TABLE shop_purchases ADD CONSTRAINT shop_purchases_department_cart
    CHECK ((department IS NULL) = (cart_sha256 IS NULL));

ALTER TABLE shop_purchase_items
    ADD COLUMN IF NOT EXISTS sku TEXT,
    ADD COLUMN IF NOT EXISTS unit_label TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS class_name TEXT;
`
