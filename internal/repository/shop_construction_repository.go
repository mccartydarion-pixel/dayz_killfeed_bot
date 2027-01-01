package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Shop departments (docs/SHOP_CONSTRUCTION.md, migration 0167). A department is a fixed list of
// products inside the Champion Shop that is bought as ONE cart order: several products, one
// purchase row, one ledger debit. It adds no wallet and no order table: the cart order is a
// shop_purchases row with several shop_purchase_items rows and the usual delivery record, debited
// through applyLedger like every other purchase, and it is fulfilled, refunded, confirmed and
// reconciled by the existing code paths.
//
// A department's products and categories carry department IS NOT NULL. The ordinary shop reads
// (ListProducts, GetProduct, ListCategories, UpdateProduct, Purchase, the auto-delivery switch and
// candidates, deals) all leave those rows out, so a department product is reachable only through
// the methods in this file.
//
// Lock order of a cart order: every product row of the cart FOR UPDATE in ascending id, then the
// new purchase row, then the balance row. A single-product purchase locks one product row and a
// refund restocks its lines in ascending product id, so no two of these paths can hold product
// locks in opposite order.

// DepartmentConstruction is the "Construction & Base Supplies" department.
const DepartmentConstruction = "construction"

// Cart limits shared by the quote and the order.
const (
	// MaxCartLines is the most distinct products one cart order holds.
	MaxCartLines = 12
	// MaxCartLineQuantity is the most units of one product in one cart order, whatever the
	// product's own max_order_quantity says.
	MaxCartLineQuantity = 100
)

// Why a cart line cannot be bought as asked.
const (
	CartProblemNotFound    = "SHOP_PRODUCT_NOT_FOUND"      // not an active-or-not product of this department here
	CartProblemDisabled    = "SHOP_PRODUCT_DISABLED"       // switched off, its category is off, or marked unavailable
	CartProblemOutOfStock  = "OUT_OF_STOCK"                // fewer units in stock than asked
	CartProblemLimit       = "PURCHASE_LIMIT_REACHED"      // the buyer's per-product purchase limit
	CartProblemMaxQuantity = "MAX_ORDER_QUANTITY_EXCEEDED" // more units than one order may hold
)

var (
	// ErrShopCartQuantity: a line asks for more units than the product allows in one order.
	ErrShopCartQuantity = errors.New("a cart line asks for more units than one order may hold")
	// ErrShopDepartmentNotSeeded: the department has no products on this installation yet.
	ErrShopDepartmentNotSeeded = errors.New("the department has not been set up on this installation")
)

// ShopPriceChangedError: the cart's total is not the total the buyer confirmed. Nothing was
// charged; Quote is the cart as the shop prices it now.
type ShopPriceChangedError struct{ Quote CartQuote }

func (e *ShopPriceChangedError) Error() string {
	return "the cart total changed since it was confirmed"
}

// --- seed -------------------------------------------------------------------------------------------

// DepartmentCategorySeed / DepartmentProductSeed are the department's fixed definition, supplied by
// code (internal/shop/construction), never by a request.
type DepartmentCategorySeed struct {
	Name, Description string
	SortOrder         int
}

type DepartmentProductSeed struct {
	SKU, Name, Category    string
	Description, UnitLabel string
	ClassName              string
	PricePoints            int64
	SortOrder              int
	MaxOrderQuantity       int
}

// SeedDepartment creates the department's categories and products on the installation when they
// are missing: every product switched off with FINITE stock 0, so nothing can be bought until an
// administrator sets stock and enables it. It is idempotent - a category is found by its name and
// a product by its sku - and it never updates an existing row, so running it again creates nothing
// and overwrites no edit. Concurrent calls for one installation run one after the other.
func (r *ShopRepository) SeedDepartment(ctx context.Context, org, inst int64, department string, cats []DepartmentCategorySeed, products []DepartmentProductSeed) (createdCategories, createdProducts int, err error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback(ctx)
	var found bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM installations WHERE id=$2 AND organization_id=$1)`, org, inst).Scan(&found); err != nil {
		return 0, 0, err
	}
	if !found {
		return 0, 0, ErrShopProductNotFound
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('shop-department-seed:' || $1::BIGINT::TEXT, 0))`, inst); err != nil {
		return 0, 0, err
	}
	categoryIDs := map[string]int64{}
	for _, c := range cats {
		var id int64
		err := tx.QueryRow(ctx, `SELECT id FROM shop_categories WHERE installation_id=$1 AND department=$2 AND name=$3`, inst, department, c.Name).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			slug, serr := freeShopSlug(ctx, tx, "shop_categories", inst, shopSlugify(department+"-"+c.Name, department+"-category"))
			if serr != nil {
				return 0, 0, serr
			}
			err = tx.QueryRow(ctx, `INSERT INTO shop_categories(organization_id, installation_id, name, slug, description, sort_order, department)
VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING id`, org, inst, c.Name, slug, c.Description, c.SortOrder, department).Scan(&id)
			if err == nil {
				createdCategories++
			}
		}
		if err != nil {
			return 0, 0, err
		}
		categoryIDs[c.Name] = id
	}
	for _, p := range products {
		categoryID, ok := categoryIDs[p.Category]
		if !ok {
			return 0, 0, fmt.Errorf("department product %s names an unknown category %q", p.SKU, p.Category)
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM shop_products WHERE installation_id=$1 AND sku=$2)`, inst, p.SKU).Scan(&exists); err != nil {
			return 0, 0, err
		}
		if exists {
			continue
		}
		slug, err := freeShopSlug(ctx, tx, "shop_products", inst, shopSlugify(p.SKU, department+"-product"))
		if err != nil {
			return 0, 0, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO shop_products(organization_id, installation_id, category_id, name, slug, description, price_points, product_type, delivery_type,
  delivery_policy, sort_order, is_active, is_featured, stock_mode, stock_quantity, purchase_limit, auto_delivery, class_name,
  department, sku, unit_label, max_order_quantity)
VALUES($1,$2,$3,$4,$5,$6,$7,'ITEM','MANUAL','MANUAL_PICKUP',$8,FALSE,FALSE,'FINITE',0,NULL,FALSE,$9,$10,$11,$12,$13)`,
			org, inst, categoryID, p.Name, slug, p.Description, p.PricePoints, p.SortOrder, p.ClassName, department, p.SKU, p.UnitLabel, p.MaxOrderQuantity); err != nil {
			return 0, 0, err
		}
		createdProducts++
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, err
	}
	return createdCategories, createdProducts, nil
}

// freeShopSlug returns the first of base, base-2, base-3 ... that no row of table uses on the
// installation. table is one of two literals, never request data.
func freeShopSlug(ctx context.Context, q shopQuerier, table string, inst int64, base string) (string, error) {
	if table != "shop_categories" && table != "shop_products" {
		return "", fmt.Errorf("freeShopSlug: unknown table")
	}
	for n := 1; n <= 60; n++ {
		slug := slugCandidate(base, n)
		var taken bool
		if err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM `+table+` WHERE installation_id=$1 AND slug=$2)`, inst, slug).Scan(&taken); err != nil {
			return "", err
		}
		if !taken {
			return slug, nil
		}
	}
	return "", fmt.Errorf("could not allocate a slug")
}

// --- catalog ----------------------------------------------------------------------------------------

const departmentProductOrder = ` ORDER BY COALESCE(c.sort_order, 0), p.sort_order, LOWER(p.name), p.id`

// ListDepartmentProducts returns the department's products on the installation, in display order
// (category, sort order, name). A player read (includeInactive=false) shows only products that are
// switched on and whose category is.
func (r *ShopRepository) ListDepartmentProducts(ctx context.Context, org, inst int64, department string, includeInactive bool) ([]ShopProduct, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+productCols+productFrom+`
WHERE p.organization_id = $1 AND p.installation_id = $2 AND p.department = $3
  AND ($4 OR (p.is_active AND COALESCE(c.is_active, TRUE)))`+departmentProductOrder, org, inst, department, includeInactive)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ShopProduct{}
	for rows.Next() {
		p, err := scanProduct(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetDepartmentProduct loads one product of the department on the installation. Another tenant's
// product, an ordinary product and (for a player read) a switched-off one are all "not found".
func (r *ShopRepository) GetDepartmentProduct(ctx context.Context, org, inst int64, department string, id int64, includeInactive bool) (*ShopProduct, error) {
	p, err := scanProduct(r.pool.QueryRow(ctx, `SELECT `+productCols+productFrom+`
WHERE p.id = $4 AND p.organization_id = $1 AND p.installation_id = $2 AND p.department = $3
  AND ($5 OR (p.is_active AND COALESCE(c.is_active, TRUE)))`, org, inst, department, id, includeInactive))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrShopProductNotFound
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// DepartmentBought is how many units of each department product the player holds in purchases that
// count against a purchase limit (paid, waiting or delivered - not refunded).
func (r *ShopRepository) DepartmentBought(ctx context.Context, inst, playerID int64, department string) (map[int64]int64, error) {
	rows, err := r.pool.Query(ctx, `SELECT pi.product_id, COALESCE(SUM(pi.quantity),0)::bigint
FROM shop_purchase_items pi
JOIN shop_purchases sp ON sp.id = pi.purchase_id
JOIN shop_products p ON p.id = pi.product_id AND p.installation_id = sp.installation_id
WHERE sp.installation_id = $1 AND sp.player_id = $2 AND p.department = $3 AND sp.status IN `+shopCountedStatuses+`
GROUP BY pi.product_id`, inst, playerID, department)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var id, n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// --- admin edits ------------------------------------------------------------------------------------

// DepartmentProductPatch is a partial update of the fields an administrator may change on a
// department product. There is no field for the name, unit label, category, sku, class name,
// product type, delivery or department: those come from the fixed definition and never change.
type DepartmentProductPatch struct {
	Description, ImageAlt *string
	UnavailableReason     *string
	PricePoints           *int64
	SortOrder             *int
	IsActive              *bool
	StockMode             *string
	StockQuantity         *int64
	PurchaseLimit         *int
	ClearPurchaseLimit    bool
	MaxOrderQuantity      *int
	ClearMaxOrderQuantity bool
}

// UpdateDepartmentProduct applies the patch under the product's row lock (a concurrent cart order
// sees the old or the new product, never a mix) and returns the product before and after. The
// merged state is checked by validate before anything is written.
func (r *ShopRepository) UpdateDepartmentProduct(ctx context.Context, org, inst int64, department string, id int64, p DepartmentProductPatch, validate func(merged ShopProduct) error) (updated, before *ShopProduct, err error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback(ctx)
	cur, err := scanProduct(tx.QueryRow(ctx, `SELECT `+productCols+productFrom+`
WHERE p.id = $4 AND p.organization_id = $1 AND p.installation_id = $2 AND p.department = $3 FOR UPDATE OF p`, org, inst, department, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, ErrShopProductNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	m := cur
	if p.Description != nil {
		m.Description = *p.Description
	}
	if p.ImageAlt != nil {
		m.ImageAlt = *p.ImageAlt
	}
	if p.UnavailableReason != nil {
		m.UnavailableReason = *p.UnavailableReason
	}
	if p.PricePoints != nil {
		m.PricePoints = *p.PricePoints
	}
	if p.SortOrder != nil {
		m.SortOrder = *p.SortOrder
	}
	if p.IsActive != nil {
		m.IsActive = *p.IsActive
	}
	if p.StockMode != nil {
		m.StockMode = *p.StockMode
		if m.StockMode == "UNLIMITED" {
			m.StockQuantity = nil
		}
	}
	if p.StockQuantity != nil {
		q := *p.StockQuantity
		m.StockQuantity = &q
	}
	if p.PurchaseLimit != nil {
		l := *p.PurchaseLimit
		m.PurchaseLimit = &l
	}
	if p.ClearPurchaseLimit {
		m.PurchaseLimit = nil
	}
	if p.MaxOrderQuantity != nil {
		l := *p.MaxOrderQuantity
		m.MaxOrderQuantity = &l
	}
	if p.ClearMaxOrderQuantity {
		m.MaxOrderQuantity = nil
	}
	if validate != nil {
		if err := validate(m); err != nil {
			return nil, nil, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE shop_products SET description=$5, image_alt=$6, unavailable_reason=$7, price_points=$8, sort_order=$9, is_active=$10,
  stock_mode=$11, stock_quantity=$12, purchase_limit=$13, max_order_quantity=$14, updated_at=NOW()
WHERE id=$4 AND organization_id=$1 AND installation_id=$2 AND department=$3`, org, inst, department, id,
		m.Description, m.ImageAlt, m.UnavailableReason, m.PricePoints, m.SortOrder, m.IsActive, m.StockMode, m.StockQuantity, m.PurchaseLimit, m.MaxOrderQuantity); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, err
	}
	out, err := r.GetDepartmentProduct(ctx, org, inst, department, id, true)
	return out, &cur, err
}

// SetDepartmentProductImage points the product at a stored image ("" = no image) and returns the
// key it had before. The key is made by the server; nothing in it comes from a request.
func (r *ShopRepository) SetDepartmentProductImage(ctx context.Context, org, inst int64, department string, id int64, key string) (oldKey string, err error) {
	err = r.pool.QueryRow(ctx, `WITH cur AS (
    SELECT id, COALESCE(image_key,'') AS old_key FROM shop_products
     WHERE id=$4 AND organization_id=$1 AND installation_id=$2 AND department=$3 FOR UPDATE)
UPDATE shop_products p SET image_key=NULLIF($5,''), updated_at=NOW() FROM cur WHERE p.id = cur.id RETURNING cur.old_key`,
		org, inst, department, id, key).Scan(&oldKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrShopProductNotFound
	}
	return oldKey, err
}

// ProductImageReferenced reports whether any product still points at the stored image, so an
// image that is still in use is never deleted from the asset store.
func (r *ShopRepository) ProductImageReferenced(ctx context.Context, key string) (bool, error) {
	var used bool
	err := r.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM shop_products WHERE image_key=$1)`, key).Scan(&used)
	return used, err
}

// --- cart -------------------------------------------------------------------------------------------

// CartLine is one product of a cart and how many units of it.
type CartLine struct {
	ProductID int64
	Quantity  int
}

// CartParams is one cart of one buyer. The caller (internal/shop/construction) has validated its
// shape - 1..MaxCartLines lines in ascending product id, no product twice, every quantity
// 1..MaxCartLineQuantity - and computed CartSHA256 over exactly those lines.
type CartParams struct {
	OrganizationID, InstallationID int64
	GuildID, ServerID              int64
	UserID, PlayerID               int64
	ActorDiscordID                 string
	Department                     string
	Lines                          []CartLine
	CartSHA256                     string
	IdempotencyKey                 string
	ExpectedTotalPoints            int64
	// DefaultMaxOrderQuantity applies to a product that has no max_order_quantity of its own.
	DefaultMaxOrderQuantity int
	// AllowClass is the department's SKU -> DayZ class allowlist. A product whose stored class is
	// not the one its sku stands for is not sold (nil = no allowlist).
	AllowClass func(sku, className string) bool
	// DeliveryPreference is where the buyer asked for the order to be placed (DeliveryPreference*;
	// "" is LOGOUT_POSITION). It is stored with the delivery and never changes. PurchasePosition is
	// the buyer's logged position the caller read for a PURCHASE_POSITION order (nil: none is
	// stored, and the order is not placed automatically).
	DeliveryPreference string
	PurchasePosition   *ShopPurchasePosition
}

// CartQuoteLine is one priced line.
type CartQuoteLine struct {
	ProductID       int64
	SKU, Name       string
	UnitLabel       string
	ClassName       string
	UnitPricePoints int64
	Quantity        int
	LineTotalPoints int64
}

// CartProblem says why one line cannot be bought as asked.
type CartProblem struct {
	ProductID int64
	Code      string
}

// CartQuote is the cart as the shop prices it now. Lines holds every line whose product exists,
// also one with a problem; TotalPoints is their sum. Balance is the buyer's balance now.
type CartQuote struct {
	Lines       []CartQuoteLine
	Problems    []CartProblem
	TotalPoints int64
	Balance     int64
}

// priceCart reads the cart's products (FOR UPDATE in ascending id when lock) and prices and checks
// every line against them. It writes nothing. Department products are charged their list price:
// deals and sales (docs/TRADER.md) do not apply to a department.
func priceCart(ctx context.Context, q shopQuerier, p CartParams, lock bool) (CartQuote, map[int64]ShopProduct, error) {
	ids := make([]int64, len(p.Lines))
	for i, l := range p.Lines {
		ids[i] = l.ProductID
	}
	sql := `SELECT ` + productCols + productFrom + `
WHERE p.id = ANY($4) AND p.organization_id = $1 AND p.installation_id = $2 AND p.department = $3 ORDER BY p.id`
	if lock {
		sql += ` FOR UPDATE OF p`
	}
	rows, err := q.Query(ctx, sql, p.OrganizationID, p.InstallationID, p.Department, ids)
	if err != nil {
		return CartQuote{}, nil, err
	}
	products := map[int64]ShopProduct{}
	for rows.Next() {
		prod, err := scanProduct(rows)
		if err != nil {
			rows.Close()
			return CartQuote{}, nil, err
		}
		products[prod.ID] = prod
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return CartQuote{}, nil, err
	}
	// Units the buyer already holds of each product, for the per-product purchase limits.
	bought := map[int64]int64{}
	rows, err = q.Query(ctx, `SELECT pi.product_id, COALESCE(SUM(pi.quantity),0)::bigint FROM shop_purchase_items pi JOIN shop_purchases sp ON sp.id = pi.purchase_id
WHERE sp.installation_id = $1 AND sp.player_id = $2 AND pi.product_id = ANY($3) AND sp.status IN `+shopCountedStatuses+` GROUP BY pi.product_id`, p.InstallationID, p.PlayerID, ids)
	if err != nil {
		return CartQuote{}, nil, err
	}
	for rows.Next() {
		var id, n int64
		if err := rows.Scan(&id, &n); err != nil {
			rows.Close()
			return CartQuote{}, nil, err
		}
		bought[id] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return CartQuote{}, nil, err
	}

	quote := CartQuote{Lines: []CartQuoteLine{}, Problems: []CartProblem{}}
	for _, l := range p.Lines {
		prod, ok := products[l.ProductID]
		if !ok {
			quote.Problems = append(quote.Problems, CartProblem{ProductID: l.ProductID, Code: CartProblemNotFound})
			continue
		}
		lineTotal, ok := mulSafe(prod.PricePoints, int64(l.Quantity))
		if !ok || lineTotal > MaxLedgerAmount || quote.TotalPoints+lineTotal > MaxLedgerAmount {
			return CartQuote{}, nil, ErrInvalidLedgerAmount
		}
		quote.TotalPoints += lineTotal
		quote.Lines = append(quote.Lines, CartQuoteLine{ProductID: prod.ID, SKU: prod.SKU, Name: prod.Name, UnitLabel: prod.UnitLabel, ClassName: prod.ClassName,
			UnitPricePoints: prod.PricePoints, Quantity: l.Quantity, LineTotalPoints: lineTotal})
		maxQty := p.DefaultMaxOrderQuantity
		if prod.MaxOrderQuantity != nil {
			maxQty = *prod.MaxOrderQuantity
		}
		switch {
		case !prod.IsActive || !prod.CategoryActive || prod.UnavailableReason != "" || (p.AllowClass != nil && !p.AllowClass(prod.SKU, prod.ClassName)):
			quote.Problems = append(quote.Problems, CartProblem{ProductID: prod.ID, Code: CartProblemDisabled})
		case maxQty > 0 && l.Quantity > maxQty:
			quote.Problems = append(quote.Problems, CartProblem{ProductID: prod.ID, Code: CartProblemMaxQuantity})
		case prod.StockMode == "FINITE" && (prod.StockQuantity == nil || *prod.StockQuantity < int64(l.Quantity)):
			quote.Problems = append(quote.Problems, CartProblem{ProductID: prod.ID, Code: CartProblemOutOfStock})
		case prod.PurchaseLimit != nil && bought[prod.ID]+int64(l.Quantity) > int64(*prod.PurchaseLimit):
			quote.Problems = append(quote.Problems, CartProblem{ProductID: prod.ID, Code: CartProblemLimit})
		}
	}
	if err := q.QueryRow(ctx, `SELECT COALESCE((SELECT balance FROM player_points WHERE guild_id=$1 AND player_id=$2),0)`, p.GuildID, p.PlayerID).Scan(&quote.Balance); err != nil {
		return CartQuote{}, nil, err
	}
	return quote, products, nil
}

// cartProblemError is the error a cart order fails with for a line problem.
func cartProblemError(code string) error {
	switch code {
	case CartProblemNotFound:
		return ErrShopProductNotFound
	case CartProblemDisabled:
		return ErrShopProductDisabled
	case CartProblemOutOfStock:
		return ErrShopOutOfStock
	case CartProblemLimit:
		return ErrShopLimitReached
	case CartProblemMaxQuantity:
		return ErrShopCartQuantity
	}
	return fmt.Errorf("cart problem %s", code)
}

// CartQuote prices the cart without locking or writing anything.
func (r *ShopRepository) CartQuote(ctx context.Context, p CartParams) (*CartQuote, error) {
	quote, _, err := priceCart(ctx, r.pool, p, false)
	if err != nil {
		return nil, err
	}
	return &quote, nil
}

func findCartByKey(ctx context.Context, q shopQuerier, p CartParams) (*ShopPurchase, error) {
	return findByKey(ctx, q, PurchaseParams{OrganizationID: p.OrganizationID, InstallationID: p.InstallationID, UserID: p.UserID, IdempotencyKey: p.IdempotencyKey})
}

// sameCart reports whether a stored purchase is the cart order the request describes: the same
// buyer, department and canonical cart.
func sameCart(sp *ShopPurchase, p CartParams) bool {
	return sp.PlayerID == p.PlayerID && sp.Department != "" && sp.Department == p.Department && sp.CartSHA256 != "" && sp.CartSHA256 == p.CartSHA256
}

func (r *ShopRepository) replayCart(ctx context.Context, q shopQuerier, existing *ShopPurchase, p CartParams) (*PurchaseResult, error) {
	if !sameCart(existing, p) {
		return nil, ErrShopIdempotencyConflict
	}
	var balance int64
	if err := q.QueryRow(ctx, `SELECT COALESCE((SELECT balance FROM player_points WHERE guild_id=$1 AND player_id=$2),0)`, p.GuildID, p.PlayerID).Scan(&balance); err != nil {
		return nil, err
	}
	return &PurchaseResult{Purchase: *existing, BalanceAfter: balance, Duplicate: true, PlayerName: existing.PlayerName, ItemName: purchaseItemLabel(existing.Items)}, nil
}

// AcceptedCartOrder returns the cart order this buyer already placed under p's idempotency key
// when p describes that same cart, as CartPurchase would replay it (Duplicate=true, the present
// balance), or nil when there is none. It only reads.
func (r *ShopRepository) AcceptedCartOrder(ctx context.Context, p CartParams) (*PurchaseResult, error) {
	existing, err := findCartByKey(ctx, r.pool, p)
	if err != nil || existing == nil || !sameCart(existing, p) {
		return nil, err
	}
	return r.replayCart(ctx, r.pool, existing, p)
}

// CartPurchase buys every line of the cart for the player in ONE transaction: one purchase row,
// one item snapshot per line, the delivery record, one SHOP_PURCHASE ledger debit of the total
// (applyLedger, reference purchase:<id>) and the stock decrements commit or roll back together.
//
// Errors: ErrShopProductNotFound, ErrShopProductDisabled, ErrShopOutOfStock, ErrShopLimitReached,
// ErrShopCartQuantity, ErrInvalidLedgerAmount, *ShopPriceChangedError (the total is not
// ExpectedTotalPoints), ErrInsufficientFunds and ErrShopIdempotencyConflict - nothing is written
// for any of them. A repeated idempotency key with the same cart returns the original order with
// Duplicate=true and charges nothing; with a different cart (or for a single-product purchase) it
// is ErrShopIdempotencyConflict.
func (r *ShopRepository) CartPurchase(ctx context.Context, p CartParams) (*PurchaseResult, error) {
	for attempt := 0; attempt < 3; attempt++ {
		res, err := r.cartPurchaseOnce(ctx, p)
		if errors.Is(err, errShopKeyRaced) {
			continue // the other insert has committed by now: the pre-check finds it
		}
		return res, err
	}
	return nil, fmt.Errorf("cart order kept racing on its idempotency key")
}

func (r *ShopRepository) cartPurchaseOnce(ctx context.Context, p CartParams) (*PurchaseResult, error) {
	// Fast path: a retry of a committed order returns it even if a product has since sold out,
	// been switched off or changed its price.
	if existing, err := findCartByKey(ctx, r.pool, p); err != nil {
		return nil, err
	} else if existing != nil {
		return r.replayCart(ctx, r.pool, existing, p)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	// 1. Lock every product of the cart in ascending id and price the cart against the locked rows.
	quote, products, err := priceCart(ctx, tx, p, true)
	if err != nil {
		return nil, err
	}
	// 2. Re-check the key under the locks: a request that waited finds the winner's order.
	if existing, err := findCartByKey(ctx, tx, p); err != nil {
		return nil, err
	} else if existing != nil {
		return r.replayCart(ctx, tx, existing, p)
	}
	// 3. Every line must be buyable as asked, and the total must be the one the buyer confirmed.
	if len(quote.Problems) > 0 {
		return nil, cartProblemError(quote.Problems[0].Code)
	}
	if len(quote.Lines) != len(p.Lines) || quote.TotalPoints <= 0 {
		return nil, ErrShopProductNotFound
	}
	if quote.TotalPoints != p.ExpectedTotalPoints {
		return nil, &ShopPriceChangedError{Quote: quote}
	}

	// 4. The purchase row (paid in this transaction, waiting for staff to hand it over).
	var server any
	if p.ServerID != 0 {
		server = p.ServerID
	}
	var purchaseID int64
	err = tx.QueryRow(ctx, `INSERT INTO shop_purchases(organization_id, installation_id, game_server_id, user_id, player_id, status, total_points, delivery_type, idempotency_key, paid_at, department, cart_sha256)
VALUES($1,$2,$3,$4,$5,'PENDING_FULFILLMENT',$6,'MANUAL',$7,NOW(),$8,$9)
ON CONFLICT ON CONSTRAINT uq_shop_purchases_idempotency DO NOTHING RETURNING id`,
		p.OrganizationID, p.InstallationID, server, p.UserID, p.PlayerID, quote.TotalPoints, p.IdempotencyKey, p.Department, p.CartSHA256).Scan(&purchaseID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errShopKeyRaced
	}
	if err != nil {
		return nil, err
	}
	// 5. ONE debit of the total through the one economy write path. Insufficient funds aborts everything.
	units := 0
	for _, l := range quote.Lines {
		units += l.Quantity
	}
	desc := clipText(fmt.Sprintf("Shop: %s order, %d item(s), %d unit(s)", p.Department, len(quote.Lines), units), 200)
	entry, err := applyLedger(ctx, tx, LedgerParams{GuildID: p.GuildID, PlayerID: p.PlayerID, ServerID: p.ServerID, Type: TxShopPurchase, Amount: quote.TotalPoints,
		ReferenceID: ShopPurchaseRef(purchaseID), SourceID: purchaseID, Description: desc, CreatedBy: p.ActorDiscordID}, true)
	if err != nil {
		return nil, err
	}
	// 6. Stock and the immutable snapshot of every line, in ascending product id.
	for _, l := range quote.Lines {
		if products[l.ProductID].StockMode == "FINITE" {
			if _, err := tx.Exec(ctx, `UPDATE shop_products SET stock_quantity = stock_quantity - $3, updated_at = NOW() WHERE id = $1 AND installation_id = $2`, l.ProductID, p.InstallationID, l.Quantity); err != nil {
				return nil, err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO shop_purchase_items(purchase_id, product_id, product_name, unit_price_points, quantity, line_total_points, sku, unit_label, class_name)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, purchaseID, l.ProductID, l.Name, l.UnitPricePoints, l.Quantity, l.LineTotalPoints, l.SKU, l.UnitLabel, l.ClassName); err != nil {
			return nil, err
		}
	}
	// 7. The delivery record: a staff pickup, like every department product, with the buyer's
	// delivery preference (and, for PURCHASE_POSITION, the position fixed now).
	preference := p.DeliveryPreference
	if preference == "" {
		preference = DeliveryPreferenceLogout
	}
	var px, pz, py, pat, pfile, poffset any
	if pos := p.PurchasePosition; pos != nil && preference == DeliveryPreferencePurchase {
		px, pz, py, pat, pfile, poffset = pos.X, pos.Z, pos.AltitudeY, pos.ObservedAt, pos.SourceFile, pos.SourceOffset
	}
	if _, err := tx.Exec(ctx, `INSERT INTO shop_deliveries(purchase_id, organization_id, installation_id, game_server_id, player_id, delivery_policy, status,
 delivery_preference, purchase_pos_x, purchase_pos_z, purchase_pos_y, purchase_pos_observed_at, purchase_pos_source_file, purchase_pos_source_offset)
VALUES($1,$2,$3,$4,$5,'MANUAL_PICKUP','MANUAL_READY',$6,$7,$8,$9,$10,$11,$12)`, purchaseID, p.OrganizationID, p.InstallationID, server, p.PlayerID,
		preference, px, pz, py, pat, pfile, poffset); err != nil {
		return nil, err
	}
	purchase, err := getPurchase(ctx, tx, p.OrganizationID, p.InstallationID, purchaseID, 0, false)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &PurchaseResult{Purchase: *purchase, BalanceAfter: entry.BalanceAfter, PlayerName: purchase.PlayerName, ItemName: purchaseItemLabel(purchase.Items)}, nil
}
