// Package construction is the Champion Shop department "Construction & Base Supplies"
// (docs/SHOP_CONSTRUCTION.md): twelve fixed base-building items that a player buys as ONE cart
// order with Champion Points and that staff hand over in game.
//
// It is a department of the existing shop, not a second shop: products are shop_products rows, a
// cart order is one shop_purchases row with one shop_purchase_items row per line, the points are
// debited by the economy's single ledger path, and the order is fulfilled, refunded, confirmed and
// reconciled by the existing shop code. Nothing here writes to a game server.
//
// The list of products is fixed in this file. A request can change a product's price, stock,
// limits, texts, picture, order and availability - never which item it is: the SKU -> DayZ class
// mapping below is an allowlist that is checked when the department is seeded and again on every
// quote and order.
package construction

import "github.com/yourname/dayz-killfeed/internal/repository"

// Department is the department's key in the database and in route paths.
const Department = repository.DepartmentConstruction

// Categories of the department.
const (
	CategoryMaterials = "Materials"
	CategoryTools     = "Tools"
	CategorySecurity  = "Security"
)

// DefaultMaxOrderQuantity is the most units of one product in one order that a freshly seeded
// product allows. An administrator can change it per product (1..MaxLineQuantity).
const DefaultMaxOrderQuantity = 20

// Item is one product of the fixed definition.
type Item struct {
	SKU         string
	Name        string
	Category    string
	PricePoints int64 // default price; an administrator can change it
	UnitLabel   string
	ClassName   string // the DayZ class staff hand over; never editable
	Description string
}

// Category is one category of the fixed definition.
type Category struct {
	Name        string
	Description string
	SortOrder   int
}

var categories = []Category{
	{Name: CategoryMaterials, Description: "Building materials", SortOrder: 1},
	{Name: CategoryTools, Description: "Tools for building and repair", SortOrder: 2},
	{Name: CategorySecurity, Description: "Locks for your base", SortOrder: 3},
}

// items is the department, in display order. Exactly these twelve SKUs exist.
var items = []Item{
	{SKU: "construction-nails", Name: "Box of Nails", Category: CategoryMaterials, PricePoints: 750, UnitLabel: "1 box", ClassName: "NailBox", Description: "One box of nails"},
	{SKU: "construction-planks", Name: "Wooden Planks", Category: CategoryMaterials, PricePoints: 400, UnitLabel: "1 plank item", ClassName: "WoodenPlank", Description: "One plank item as delivered (stack size not guaranteed)"},
	{SKU: "construction-sheet-metal", Name: "Metal Sheets", Category: CategoryMaterials, PricePoints: 600, UnitLabel: "1 sheet-metal item", ClassName: "MetalPlate", Description: "One sheet-metal item as delivered (stack size not guaranteed)"},
	{SKU: "construction-wire", Name: "Metal Wire", Category: CategoryMaterials, PricePoints: 350, UnitLabel: "1 item", ClassName: "MetalWire", Description: "One item"},
	{SKU: "construction-hatchet", Name: "Hatchet", Category: CategoryTools, PricePoints: 450, UnitLabel: "1 item", ClassName: "Hatchet", Description: "One item"},
	{SKU: "construction-hammer", Name: "Hammer", Category: CategoryTools, PricePoints: 350, UnitLabel: "1 item", ClassName: "Hammer", Description: "One item"},
	{SKU: "construction-pliers", Name: "Pliers", Category: CategoryTools, PricePoints: 400, UnitLabel: "1 item", ClassName: "Pliers", Description: "One item"},
	{SKU: "construction-shovel", Name: "Shovel", Category: CategoryTools, PricePoints: 500, UnitLabel: "1 item", ClassName: "Shovel", Description: "One item"},
	{SKU: "construction-hand-saw", Name: "Hand Saw", Category: CategoryTools, PricePoints: 450, UnitLabel: "1 item", ClassName: "HandSaw", Description: "One item"},
	{SKU: "construction-hacksaw", Name: "Hacksaw", Category: CategoryTools, PricePoints: 450, UnitLabel: "1 item", ClassName: "Hacksaw", Description: "One item"},
	{SKU: "construction-sharpening-stone", Name: "Sharpening Stone", Category: CategoryTools, PricePoints: 300, UnitLabel: "1 item", ClassName: "Whetstone", Description: "One item"},
	{SKU: "construction-digital-code-lock", Name: "Digital Code Lock", Category: CategorySecurity, PricePoints: 2500, UnitLabel: "1 item", ClassName: "DigitalCodeLock", Description: "One item"},
}

// Items returns a copy of the fixed definition, in display order.
func Items() []Item { return append([]Item(nil), items...) }

// Categories returns a copy of the department's categories, in display order.
func Categories() []Category { return append([]Category(nil), categories...) }

// ClassNames returns the DayZ class of every product of the department: the allowlist of what a
// cart order can ever hold.
func ClassNames() []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.ClassName)
	}
	return out
}

// ClassFor returns the DayZ class a SKU stands for (ok=false for a SKU outside the department).
func ClassFor(sku string) (string, bool) {
	for _, it := range items {
		if it.SKU == sku {
			return it.ClassName, true
		}
	}
	return "", false
}

// Allowed reports whether className is exactly the class the department sells under sku. It is the
// server-side allowlist: anything else - another SKU, a weapon class, a different spelling or case -
// is refused.
func Allowed(sku, className string) bool {
	want, ok := ClassFor(sku)
	return ok && className != "" && want == className
}

// seeds converts the definition into what the repository writes.
func seeds() ([]repository.DepartmentCategorySeed, []repository.DepartmentProductSeed) {
	cats := make([]repository.DepartmentCategorySeed, 0, len(categories))
	for _, c := range categories {
		cats = append(cats, repository.DepartmentCategorySeed{Name: c.Name, Description: c.Description, SortOrder: c.SortOrder})
	}
	products := make([]repository.DepartmentProductSeed, 0, len(items))
	for i, it := range items {
		products = append(products, repository.DepartmentProductSeed{SKU: it.SKU, Name: it.Name, Category: it.Category, Description: it.Description, UnitLabel: it.UnitLabel,
			ClassName: it.ClassName, PricePoints: it.PricePoints, SortOrder: (i + 1) * 10, MaxOrderQuantity: DefaultMaxOrderQuantity})
	}
	return cats, products
}
