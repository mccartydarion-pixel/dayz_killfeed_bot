package construction

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/yourname/dayz-killfeed/internal/economy"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/shop"
)

// Limits of the department.
const (
	// MaxLines is the most distinct products in one cart order (the department has twelve).
	MaxLines = repository.MaxCartLines
	// MaxLineQuantity is the most units of one product in one order, whatever the product allows.
	MaxLineQuantity = repository.MaxCartLineQuantity

	MaxImageAltLen          = 200
	MaxUnavailableReasonLen = 200
)

// Errors that map to 400.
var (
	// ErrCartEmpty: the cart has no line.
	ErrCartEmpty = errors.New("the cart is empty")
	// ErrCartTooManyLines: more than MaxLines distinct products.
	ErrCartTooManyLines = errors.New("a cart holds at most 12 different products")
	// ErrCartDuplicateLine: one product appears on two lines.
	ErrCartDuplicateLine = errors.New("a product may appear on one cart line only")
	// ErrCartProduct: a line without a positive product id.
	ErrCartProduct = errors.New("every cart line needs a positive productId")
	// ErrCartQuantity: a quantity outside 1..MaxLineQuantity.
	ErrCartQuantity = errors.New("every cart line needs a whole quantity from 1 to 100")
	// ErrExpectedTotal: the order does not say which total the buyer confirmed.
	ErrExpectedTotal = errors.New("expectedTotalPoints must be the positive total the buyer confirmed")
	// ErrDeliveryPreference: the delivery preference is not one of the two.
	ErrDeliveryPreference = errors.New("deliveryPreference must be PURCHASE_POSITION or LOGOUT_POSITION")
)

// Line is one cart line as a request gives it.
type Line struct {
	ProductID int64
	Quantity  int
}

// CanonicalCart validates the shape of a cart and returns its lines in the one canonical order
// (ascending product id). The order lines arrive in never matters: two requests for the same
// products and quantities are the same cart.
func CanonicalCart(lines []Line) ([]repository.CartLine, error) {
	if len(lines) == 0 {
		return nil, ErrCartEmpty
	}
	if len(lines) > MaxLines {
		return nil, ErrCartTooManyLines
	}
	seen := make(map[int64]bool, len(lines))
	out := make([]repository.CartLine, 0, len(lines))
	for _, l := range lines {
		if l.ProductID <= 0 {
			return nil, ErrCartProduct
		}
		if l.Quantity < 1 || l.Quantity > MaxLineQuantity {
			return nil, ErrCartQuantity
		}
		if seen[l.ProductID] {
			return nil, ErrCartDuplicateLine
		}
		seen[l.ProductID] = true
		out = append(out, repository.CartLine{ProductID: l.ProductID, Quantity: l.Quantity})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ProductID < out[j].ProductID })
	return out, nil
}

// CartHash is the digest of a canonical cart: the department and every line as
// "<productId>:<quantity>", in ascending product id. It is stored with the order and binds the
// order's idempotency key to exactly these lines - the same key with any other cart is refused.
func CartHash(department string, canonical []repository.CartLine) string {
	var b strings.Builder
	b.WriteString("cart.v1|")
	b.WriteString(department)
	for _, l := range canonical {
		fmt.Fprintf(&b, "|%d:%d", l.ProductID, l.Quantity)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// OrderHash is the digest an order is stored and replayed under: the cart and the buyer's delivery
// preference. For LOGOUT_POSITION (the default, and every order placed before preferences existed)
// it is CartHash unchanged; any other preference is bound into the digest, so the same idempotency
// key with another preference is refused like another cart.
func OrderHash(department string, canonical []repository.CartLine, preference string) string {
	if preference == "" || preference == repository.DeliveryPreferenceLogout {
		return CartHash(department, canonical)
	}
	var b strings.Builder
	b.WriteString("cart.v1|")
	b.WriteString(department)
	for _, l := range canonical {
		fmt.Fprintf(&b, "|%d:%d", l.ProductID, l.Quantity)
	}
	b.WriteString("|delivery:")
	b.WriteString(preference)
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

var idemKey = regexp.MustCompile(`^[A-Za-z0-9._:-]{8,64}$`)

// Store is the persistence the department needs; *repository.ShopRepository implements it.
type Store interface {
	SeedDepartment(ctx context.Context, org, inst int64, department string, cats []repository.DepartmentCategorySeed, products []repository.DepartmentProductSeed) (int, int, error)
	ListDepartmentProducts(ctx context.Context, org, inst int64, department string, includeInactive bool) ([]repository.ShopProduct, error)
	GetDepartmentProduct(ctx context.Context, org, inst int64, department string, id int64, includeInactive bool) (*repository.ShopProduct, error)
	DepartmentBought(ctx context.Context, inst, playerID int64, department string) (map[int64]int64, error)
	UpdateDepartmentProduct(ctx context.Context, org, inst int64, department string, id int64, p repository.DepartmentProductPatch, validate func(repository.ShopProduct) error) (*repository.ShopProduct, *repository.ShopProduct, error)
	SetDepartmentProductImage(ctx context.Context, org, inst int64, department string, id int64, key string) (string, error)
	ProductImageReferenced(ctx context.Context, key string) (bool, error)
	CartQuote(ctx context.Context, p repository.CartParams) (*repository.CartQuote, error)
	CartPurchase(ctx context.Context, p repository.CartParams) (*repository.PurchaseResult, error)
	AcceptedCartOrder(ctx context.Context, p repository.CartParams) (*repository.PurchaseResult, error)
}

// Service is the department. identity and announce are the shop's own (economy.Accounts and
// economy.Service); announce may be nil.
type Service struct {
	store    Store
	identity shop.Identity
	announce shop.Announcer
}

func NewService(store Store, identity shop.Identity, announce shop.Announcer) *Service {
	return &Service{store: store, identity: identity, announce: announce}
}

// SeedResult says what a seed created (zero on every run after the first).
type SeedResult struct {
	CategoriesCreated, ProductsCreated int
}

// Seed creates the department's three categories and twelve products on the installation when
// they are missing: all switched off, stock FINITE 0. It never changes an existing row.
func (s *Service) Seed(ctx context.Context, scope repository.EconomyScope) (SeedResult, error) {
	cats, products := seeds()
	for _, p := range products {
		if !Allowed(p.SKU, p.ClassName) {
			return SeedResult{}, fmt.Errorf("construction: %s is not on the allowlist", p.SKU)
		}
	}
	c, p, err := s.store.SeedDepartment(ctx, scope.OrganizationID, scope.InstallationID, Department, cats, products)
	return SeedResult{CategoriesCreated: c, ProductsCreated: p}, err
}

// Products lists the department's products: all of them for an administrator, the switched-on
// ones for a player.
func (s *Service) Products(ctx context.Context, scope repository.EconomyScope, admin bool) ([]repository.ShopProduct, error) {
	return s.store.ListDepartmentProducts(ctx, scope.OrganizationID, scope.InstallationID, Department, admin)
}

// Product loads one product of the department (a player cannot see a switched-off one).
func (s *Service) Product(ctx context.Context, scope repository.EconomyScope, id int64, admin bool) (*repository.ShopProduct, error) {
	return s.store.GetDepartmentProduct(ctx, scope.OrganizationID, scope.InstallationID, Department, id, admin)
}

// Catalog is the player's view: the switched-on products and, when the player has a verified DayZ
// link, how many units of each they already hold against a purchase limit (nil without a link -
// browsing needs none).
func (s *Service) Catalog(ctx context.Context, scope repository.EconomyScope, discordUserID string) ([]repository.ShopProduct, map[int64]int64, error) {
	products, err := s.Products(ctx, scope, false)
	if err != nil {
		return nil, nil, err
	}
	limited := false
	for _, p := range products {
		limited = limited || p.PurchaseLimit != nil
	}
	if !limited {
		return products, nil, nil
	}
	acct, err := s.identity.Me(ctx, scope, discordUserID)
	if errors.Is(err, economy.ErrIdentityRequired) || errors.Is(err, economy.ErrAccountNotFound) {
		return products, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	bought, err := s.store.DepartmentBought(ctx, scope.InstallationID, acct.AccountID, Department)
	if err != nil {
		return nil, nil, err
	}
	return products, bought, nil
}

// Available reports whether a player can put the product in a cart now: switched on, in an active
// category, not marked unavailable by staff, in stock, and still the item its SKU stands for.
func Available(p repository.ShopProduct) bool {
	return p.IsActive && p.CategoryActive && p.UnavailableReason == "" && Allowed(p.SKU, p.ClassName) && shop.StockState(p) != "OUT_OF_STOCK"
}

// EffectiveMaxOrderQuantity is the most units of p one order of this buyer may hold: the
// product's own cap (MaxLineQuantity when it has none), lowered to what the buyer's purchase limit
// still allows. bought is how many units the buyer already holds (0 when unknown). It never
// reflects the stock level, which players do not see.
func EffectiveMaxOrderQuantity(p repository.ShopProduct, bought int64) int {
	limit := MaxLineQuantity
	if p.MaxOrderQuantity != nil && *p.MaxOrderQuantity < limit {
		limit = *p.MaxOrderQuantity
	}
	if p.PurchaseLimit != nil {
		left := int64(*p.PurchaseLimit) - bought
		if left < 0 {
			left = 0
		}
		if left < int64(limit) {
			limit = int(left)
		}
	}
	if limit < 0 {
		limit = 0
	}
	return limit
}

// --- admin edits ------------------------------------------------------------------------------------

// Update is a partial update of a department product: an absent field is unchanged. Only these
// fields exist. The name, unit label, category, sku, class name, product type, delivery and
// department are not editable, and a request naming one of them is refused as an unknown key
// before it gets here.
type Update struct {
	Description       *string
	ImageAlt          *string
	UnavailableReason *string
	PricePoints       *int64
	SortOrder         *int
	IsActive          *bool
	StockMode         *string
	StockQuantity     *int64
	PurchaseLimit     shop.Optional[int]
	MaxOrderQuantity  shop.Optional[int]
}

func cleanLine(s string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)), " ")
}

func cleanText(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f {
			return -1
		}
		return r
	}, s))
}

// ValidateProduct checks a complete department product state (the merged result of an update).
// The shop's own product rules apply first - price a whole number 1..1,000,000,000, stock, the
// purchase limit, the sort order - then the department's.
func ValidateProduct(p repository.ShopProduct) error {
	issues := map[string]string{}
	var ve *shop.ValidationError
	if err := shop.ValidateProduct(p.Name, p.Description, p.PricePoints, p.ProductType, p.DeliveryType, p.DeliveryPolicy, p.StockMode, p.StockQuantity, p.PurchaseLimit, p.SortOrder); errors.As(err, &ve) {
		for k, v := range ve.Issues {
			issues[k] = v
		}
	} else if err != nil {
		return err
	}
	if p.MaxOrderQuantity != nil && (*p.MaxOrderQuantity < 1 || *p.MaxOrderQuantity > MaxLineQuantity) {
		issues["maxOrderQuantity"] = "maxOrderQuantity must be 1-100 or null"
	}
	if utf8.RuneCountInString(p.ImageAlt) > MaxImageAltLen {
		issues["imageAlt"] = "imageAlt must be at most 200 characters"
	}
	if utf8.RuneCountInString(p.UnavailableReason) > MaxUnavailableReasonLen {
		issues["unavailableReason"] = "unavailableReason must be at most 200 characters"
	}
	if p.Department != Department || !Allowed(p.SKU, p.ClassName) || p.ProductType != shop.TypeItem || p.DeliveryPolicy != shop.PolicyManualPickup {
		issues["product"] = "this product is not a valid Construction & Base Supplies item"
	}
	if len(issues) > 0 {
		return &shop.ValidationError{Issues: issues}
	}
	return nil
}

// UpdateProduct applies a partial update under the product's row lock and returns the product
// after and before it (for the audit record).
func (s *Service) UpdateProduct(ctx context.Context, scope repository.EconomyScope, id int64, in Update) (updated, before *repository.ShopProduct, err error) {
	p := repository.DepartmentProductPatch{PricePoints: in.PricePoints, SortOrder: in.SortOrder, IsActive: in.IsActive, StockQuantity: in.StockQuantity}
	if in.Description != nil {
		d := cleanText(*in.Description)
		p.Description = &d
	}
	if in.ImageAlt != nil {
		d := cleanLine(*in.ImageAlt)
		p.ImageAlt = &d
	}
	if in.UnavailableReason != nil {
		d := cleanLine(*in.UnavailableReason)
		p.UnavailableReason = &d
	}
	if in.StockMode != nil {
		m := strings.ToUpper(strings.TrimSpace(*in.StockMode))
		p.StockMode = &m
	}
	switch {
	case in.PurchaseLimit.Set && in.PurchaseLimit.Null:
		p.ClearPurchaseLimit = true
	case in.PurchaseLimit.Set:
		v := in.PurchaseLimit.Value
		p.PurchaseLimit = &v
	}
	switch {
	case in.MaxOrderQuantity.Set && in.MaxOrderQuantity.Null:
		p.ClearMaxOrderQuantity = true
	case in.MaxOrderQuantity.Set:
		v := in.MaxOrderQuantity.Value
		p.MaxOrderQuantity = &v
	}
	return s.store.UpdateDepartmentProduct(ctx, scope.OrganizationID, scope.InstallationID, Department, id, p, ValidateProduct)
}

// SetImage points a department product at a stored image ("" = none) and returns the key it had.
func (s *Service) SetImage(ctx context.Context, scope repository.EconomyScope, id int64, key string) (oldKey string, err error) {
	return s.store.SetDepartmentProductImage(ctx, scope.OrganizationID, scope.InstallationID, Department, id, key)
}

// ImageReferenced reports whether any product still uses the stored image.
func (s *Service) ImageReferenced(ctx context.Context, key string) (bool, error) {
	return s.store.ProductImageReferenced(ctx, key)
}

// --- quote and order --------------------------------------------------------------------------------

func (s *Service) cartParams(ctx context.Context, scope repository.EconomyScope, userID int64, discordUserID string, lines []Line, preference string) (repository.CartParams, error) {
	canonical, err := CanonicalCart(lines)
	if err != nil {
		return repository.CartParams{}, err
	}
	acct, err := s.identity.Me(ctx, scope, discordUserID)
	if err != nil {
		return repository.CartParams{}, err
	}
	return repository.CartParams{OrganizationID: scope.OrganizationID, InstallationID: scope.InstallationID, GuildID: scope.GuildID, ServerID: scope.ServerID,
		UserID: userID, PlayerID: acct.AccountID, ActorDiscordID: discordUserID, Department: Department, Lines: canonical, CartSHA256: OrderHash(Department, canonical, preference),
		DefaultMaxOrderQuantity: MaxLineQuantity, AllowClass: Allowed, DeliveryPreference: NormalPreference(preference)}, nil
}

// Quote prices a cart for the acting user (their VERIFIED DayZ link is required, as for an
// order). It reads only: nothing is reserved, locked or charged, and the order checks everything
// again.
func (s *Service) Quote(ctx context.Context, scope repository.EconomyScope, userID int64, discordUserID string, lines []Line) (*repository.CartQuote, error) {
	p, err := s.cartParams(ctx, scope, userID, discordUserID, lines, "")
	if err != nil {
		return nil, err
	}
	return s.store.CartQuote(ctx, p)
}

// OrderRequest is one cart checkout.
type OrderRequest struct {
	Lines               []Line
	IdempotencyKey      string
	ExpectedTotalPoints int64
	// DeliveryPreference is PURCHASE_POSITION or LOGOUT_POSITION ("" = LOGOUT_POSITION). It is part
	// of what the idempotency key is bound to.
	DeliveryPreference string
	// PurchasePosition is the buyer's logged position the caller read on the server for a
	// PURCHASE_POSITION order that will be placed automatically (never taken from the client). It
	// is stored with a NEW order only; a replay keeps the original's.
	PurchasePosition *repository.ShopPurchasePosition
}

// NormalPreference is the preference as stored: "" is LOGOUT_POSITION.
func NormalPreference(p string) string {
	if p == "" {
		return repository.DeliveryPreferenceLogout
	}
	return p
}

func (r OrderRequest) valid() error {
	if !idemKey.MatchString(strings.TrimSpace(r.IdempotencyKey)) {
		return shop.ErrInvalidKey
	}
	if r.ExpectedTotalPoints <= 0 || r.ExpectedTotalPoints > repository.MaxLedgerAmount {
		return ErrExpectedTotal
	}
	if !repository.ValidDeliveryPreference(NormalPreference(r.DeliveryPreference)) {
		return ErrDeliveryPreference
	}
	return nil
}

// Order buys the whole cart with Champion Points for the acting user, through their VERIFIED DayZ
// link, in one database transaction (repository.ShopRepository.CartPurchase). A committed order is
// announced to the ECONOMY notifier after the commit; a replay is not.
func (s *Service) Order(ctx context.Context, scope repository.EconomyScope, userID int64, discordUserID string, req OrderRequest) (*repository.PurchaseResult, error) {
	if _, err := CanonicalCart(req.Lines); err != nil {
		return nil, err
	}
	if err := req.valid(); err != nil {
		return nil, err
	}
	if scope.Status == "SUSPENDED" {
		return nil, economy.ErrSuspended
	}
	if scope.ServerID == 0 {
		return nil, economy.ErrNoServer
	}
	p, err := s.cartParams(ctx, scope, userID, discordUserID, req.Lines, req.DeliveryPreference)
	if err != nil {
		return nil, err
	}
	p.IdempotencyKey, p.ExpectedTotalPoints = strings.TrimSpace(req.IdempotencyKey), req.ExpectedTotalPoints
	if p.DeliveryPreference == repository.DeliveryPreferencePurchase {
		p.PurchasePosition = req.PurchasePosition
	}
	res, err := s.store.CartPurchase(ctx, p)
	if err != nil {
		return nil, err
	}
	if !res.Duplicate && s.announce != nil {
		s.announce.Announce(economy.Event{Type: economy.TypeShopPurchase, GuildID: scope.GuildID, ServerID: scope.ServerID, PlayerName: res.PlayerName,
			Amount: res.Purchase.TotalPoints, Credit: false, BalanceAfter: res.BalanceAfter, Item: res.ItemName})
	}
	return res, nil
}

// AcceptedOrder answers a repeat of a checkout that was already accepted: the order this buyer
// placed with the request's idempotency key for this same cart (Duplicate=true, nothing charged,
// nothing announced). nil when there is none, when the request is not one Order would accept the
// shape of, or when the buyer has no verified link. It only reads, and it is asked before the
// checks that refuse a NEW order for the seller's side (billing, a suspended installation).
func (s *Service) AcceptedOrder(ctx context.Context, scope repository.EconomyScope, userID int64, discordUserID string, req OrderRequest) (*repository.PurchaseResult, error) {
	if _, err := CanonicalCart(req.Lines); err != nil || req.valid() != nil {
		return nil, nil
	}
	p, err := s.cartParams(ctx, scope, userID, discordUserID, req.Lines, req.DeliveryPreference)
	if errors.Is(err, economy.ErrIdentityRequired) || errors.Is(err, economy.ErrAccountNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p.IdempotencyKey, p.ExpectedTotalPoints = strings.TrimSpace(req.IdempotencyKey), req.ExpectedTotalPoints
	return s.store.AcceptedCartOrder(ctx, p)
}
