# Champion Shop - department "Construction & Base Supplies"

A shop department of twelve fixed base-building items. A player fills a cart, the server prices
it, and the whole cart is bought as **one order** with Champion Points: one purchase, one line per
product, one ledger debit. Staff hand the items over in game. Nothing in this feature writes to a
game server.

It is built on the existing shop (`docs/SHOP.md`, `docs/SHOP_DELIVERY.md`,
`docs/SHOP_ORDER_CONFIRMATION.md`): same wallet, same ledger, same purchase, item and delivery
tables, same fulfil/refund/confirmation routes, same auth chain, rate limiters and audit helpers.
There is no second wallet, order table or currency.

## 1. Feature flag

| Key | Default | Owner access |
| --- | --- | --- |
| `construction_shop` | off | does **not** switch it on |

Per installation, set by the platform owner (`internal/featureflags`, the existing override
table and admin routes). There is no environment default.

While it is off for an installation **every route in sections 5 and 6 answers
`404 SHOP_DEPARTMENT_UNAVAILABLE`** and writes nothing. Authentication, tenant scope and (for admin
routes) the role are checked first, so a caller without access gets the usual 401/403/404.

Independently of the flag, department products are never reachable through the ordinary shop:
the ordinary catalog and admin lists, `POST /shop/purchases`, purchase intents, the Discord trader,
deals and sales, and the per-product auto-delivery switch all skip rows that carry a department
(they answer as if the product did not exist).

## 2. Migration `0167_shop_construction_department`

`internal/database/shop_construction.go`. Additive only; runs automatically at startup like every
migration. No existing row is rewritten.

| Table | Added |
| --- | --- |
| `shop_categories` | `department` (NULL or `'construction'`); unique `(installation_id, department, name)` where set |
| `shop_products` | `department`, `sku` (unique per installation where set), `unit_label`, `image_alt`, `max_order_quantity` (1..100 or NULL), `unavailable_reason`; `image_key` (existing column) now names the picture |
| `shop_purchases` | `department`, `cart_sha256` (set together) |
| `shop_purchase_items` | `sku`, `unit_label`, `class_name` (line snapshot) |

Database rules:

- `shop_products_department_sku`: a product has a sku exactly when it has a department.
- `shop_products_department_manual`: a department product is an `ITEM` with a class name,
  `MANUAL` / `MANUAL_PICKUP`, and `auto_delivery = FALSE`.
- `trg_shop_products_department_guard` (before update): `department` and `sku` never change on any
  product (so an ordinary product cannot be moved in, nor a department product out); on a
  department product `class_name`, `product_type`, organization and installation never change.

## 3. The fixed catalog

Defined in code, `internal/shop/construction/catalog.go`. The SKU to class-name pairs are an
allowlist checked by the server at seed, on every edit, on every quote and inside the order
transaction; a row whose class is not the one its SKU stands for cannot be bought.

| SKU | Name | Category | Seed price | DayZ class |
| --- | --- | --- | --- | --- |
| `construction-nails` | Box of Nails | Materials | 750 | `NailBox` |
| `construction-planks` | Wooden Planks | Materials | 400 | `WoodenPlank` |
| `construction-sheet-metal` | Metal Sheets | Materials | 600 | `MetalPlate` |
| `construction-wire` | Metal Wire | Materials | 350 | `MetalWire` |
| `construction-hatchet` | Hatchet | Tools | 450 | `Hatchet` |
| `construction-hammer` | Hammer | Tools | 350 | `Hammer` |
| `construction-pliers` | Pliers | Tools | 400 | `Pliers` |
| `construction-shovel` | Shovel | Tools | 500 | `Shovel` |
| `construction-hand-saw` | Hand Saw | Tools | 450 | `HandSaw` |
| `construction-hacksaw` | Hacksaw | Tools | 450 | `Hacksaw` |
| `construction-sharpening-stone` | Sharpening Stone | Tools | 300 | `Whetstone` |
| `construction-digital-code-lock` | Digital Code Lock | Security | 2500 | `DigitalCodeLock` |

Editable by an organization OWNER/ADMIN: price, stock mode and quantity, per-player purchase
limit, per-order quantity cap, description, image, image alt text, sort order, `isActive`,
`unavailableReason`. Not editable by anyone: name, unit label, category, sku, class name, product
type, delivery, department.

Availability for a player: `isActive` and category active and `unavailableReason` empty and not
out of stock. A product with a non-empty `unavailableReason` stays visible and is not purchasable.

Department products are sold at their price: deals and sales do not apply.

## 4. The order transaction

`repository.ShopRepository.CartPurchase`, one database transaction:

1. Look the idempotency key up (`uq_shop_purchases_idempotency`, per installation and user).
   Same buyer, same department and same cart digest: the original order is returned
   (`duplicate: true`, 200). Anything else under that key: `409 DUPLICATE_PURCHASE`.
2. Lock the cart's products **in ascending product id** and price every line from the rows.
3. First line problem fails the order (not found / disabled / over the order cap / out of stock /
   purchase limit). Nothing is partially bought.
4. Total differs from `expectedTotalPoints`: `409 PRICE_CHANGED` with a fresh quote. Nothing is
   charged and the key is not consumed.
5. Insert the purchase (`department`, `cart_sha256`), debit the total **once** through the economy
   ledger (`SHOP_PURCHASE`, source `purchase:<id>`; insufficient balance rolls everything back),
   decrement stock and snapshot each line, insert one `MANUAL_PICKUP` delivery record, commit.

The cart digest is `sha256("cart.v1|construction|<productId>:<quantity>|...")` over the lines in
ascending product id, so line order in the request does not matter.

Limits: 1..12 distinct products, quantity 1..100 per line and at most the product's
`maxOrderQuantity`, no product on two lines. Purchase limits count units per product across the
buyer's non-refunded orders.

After the commit the order is an ordinary shop purchase. These existing routes work unchanged:
history and detail (`/shop/me/purchases...`, `/shop/admin/purchases...`), the buyer confirmation
and issue report, `POST /shop/purchases/{id}/fulfill`, `POST /shop/purchases/{id}/refund`
(credits the total once and restocks **every** line when the order was not delivered), the
delivery queue, reconciliation.

By default staff hand a cart order over: department products cannot have `auto_delivery`, the
delivery is `MANUAL_PICKUP`, and the ordinary auto-delivery candidate query excludes any purchase
or product with a department. Nothing in the order transaction depends on where the buyer is.

Restart delivery (`docs/SHOP_CONSTRUCTION_DELIVERY.md`, migrations 0168 and 0169) is a separate,
per-installation switch that is **off by default**. While it and every other automatic-delivery
switch is on, the existing delivery worker places an eligible open cart order (at most 10 units)
beside the buyer's logged position at the next server restart. The order, its debit, its refund
and the `MANUAL_PICKUP` delivery record are the same; an order the worker does not place stays in
the staff queue.

## 5. Player routes

Base: `/api/saas/organizations/{organizationID}/installations/{installationID}/shop`.
Same authentication and acting-user header as the rest of the shop.

```ts
type Currency = { /* the shop's existing currency object (Champion Points) */ };
type CategoryRef = { id: number; name: string; slug: string };

type ConstructionProduct = {
  id: number;
  sku: string;
  name: string;
  description: string;
  unitLabel: string;
  category: CategoryRef | null;
  pricePoints: number;
  stockState: string;              // the shop's existing stock state, e.g. "OUT_OF_STOCK"; never the exact stock
  maxOrderQuantity: number;        // most units THIS buyer may put in one order; 0 when not purchasable
  purchaseLimit: number | null;
  hasImage: boolean;
  imageVersion: string | null;     // changes with every upload
  imageAlt: string;
  available: boolean;
  unavailableReason: string | null;
};

type QuoteLine = { productId: number; sku: string; name: string; unitLabel: string;
                   unitPricePoints: number; quantity: number; lineTotalPoints: number };
type QuoteProblem = { productId: number; code: "SHOP_PRODUCT_NOT_FOUND" | "SHOP_PRODUCT_DISABLED"
                    | "OUT_OF_STOCK" | "PURCHASE_LIMIT_REACHED" | "MAX_ORDER_QUANTITY_EXCEEDED"; message: string };
type Quote = { currency: Currency; lines: QuoteLine[]; totalPoints: number; balance: number;
               balanceAfter: number; affordable: boolean; problems: QuoteProblem[]; ok: boolean };

type CartLine = { productId: number; quantity: number };
```

### `GET /shop/departments/construction`

```ts
type Response = {
  currency: Currency;
  department: "construction";
  categories: { id: number; name: string; slug: string; description: string; sortOrder: number; productCount: number }[];
  products: ConstructionProduct[];   // switched-on products only
  delivery: {                        // docs/SHOP_CONSTRUCTION_DELIVERY.md
    mode: "STAFF" | "RESTART";
    maxUnits: 10;
    nextRestartAt: string | null;    // RFC 3339; null in STAFF mode or while unknown
    orderBy: string | null;
    positionFreshMinutes: 20;
  };
};
```

No DayZ link needed to browse. With a verified link, `maxOrderQuantity` reflects what the buyer's
purchase limit still allows.

### `GET /shop/departments/construction/products/{productID}/image`

The image bytes (`image/png`, `image/jpeg` or `image/webp`), `X-Content-Type-Options: nosniff`,
a sandboxing CSP, `ETag: "<imageVersion>"`. With `?v=<imageVersion>` naming the current image the
response is `Cache-Control: private, max-age=31536000, immutable`; otherwise `private, no-cache`.
`404` when the product has no image, is switched off, or is not in this installation.

### `POST /shop/departments/construction/quote`

Body `{ lines: CartLine[] }`. Response `200 Quote`. Read only; needs a verified DayZ link.
Line problems are reported in `problems`, not as an error. Lines for unknown products are left out
of `lines` and `totalPoints`. The quote also carries `deliveryMode: "STAFF" | "RESTART"`: how this
cart would be delivered if ordered now (`docs/SHOP_CONSTRUCTION_DELIVERY.md`).

### `POST /shop/departments/construction/orders`

```ts
type Body = { lines: CartLine[]; idempotencyKey: string; expectedTotalPoints: number };
type Response = { currency: Currency; purchase: ShopPurchase; remainingBalance: number; duplicate: boolean };
```

`ShopPurchase` is the existing purchase DTO of `docs/SHOP.md`; each item additionally carries
`sku: string | null` and `unitLabel: string` (null / `""` on ordinary purchases).

- `201` new order; `200` replay of the same key and cart (`duplicate: true`).
- `409 PRICE_CHANGED`: `{ error: { code, message }, quote: Quote }`. Show the new total, ask the
  buyer again, and resend with the new `expectedTotalPoints` (the same key may be reused).
- Unknown JSON keys anywhere in the body are `400 INVALID_REQUEST`.
- Same gates and order as `POST /shop/purchases`: plan gate, purchase rate limit, replay of an
  accepted order, billing pause (`402 BILLING_REQUIRED`), then validation and the order.

### Error codes (player routes)

| Status | Code | When |
| --- | --- | --- |
| 404 | `SHOP_DEPARTMENT_UNAVAILABLE` | flag off for this installation |
| 400 | `INVALID_REQUEST` | malformed body, unknown key, empty cart, more than 12 lines, duplicate product, bad `productId`, bad key, missing or non-positive `expectedTotalPoints` |
| 400 | `INVALID_QUANTITY` | quantity not a whole number 1..100, or above the product's order cap |
| 404 | `SHOP_PRODUCT_NOT_FOUND` | unknown product, another installation's product, or an ordinary product |
| 409 | `SHOP_PRODUCT_DISABLED` | switched off, category off, or marked unavailable |
| 409 | `OUT_OF_STOCK` | a line asks for more than is in stock |
| 409 | `PURCHASE_LIMIT_REACHED` | a line would exceed the per-player limit |
| 409 | `INSUFFICIENT_FUNDS` | balance below the cart total |
| 409 | `PRICE_CHANGED` | server total differs from `expectedTotalPoints` (body carries `quote`) |
| 409 | `DUPLICATE_PURCHASE` | idempotency key already used for a different cart or purchase |
| 402 | `BILLING_REQUIRED` | the organization's service is paused |
| 413 | `PAYLOAD_TOO_LARGE` | body too large |
| 429 | (rate limit) | purchase rate limit |

Plus the shop's existing identity, suspended-installation and no-server errors.

## 6. Admin routes (organization OWNER or ADMIN)

Base as above, under `/shop/admin/departments/construction`. Others get `403 SHOP_FORBIDDEN`.
Mutations use the shop admin rate limiter, write one `admin_audit_log` row and one shop audit log
line.

```ts
type AdminConstructionProduct = {
  id: number; sku: string; name: string; description: string; unitLabel: string; className: string;
  category: CategoryRef | null; pricePoints: number; isActive: boolean;
  stockMode: "FINITE" | "UNLIMITED"; stockQuantity: number | null; stockState: string;
  purchaseLimit: number | null; maxOrderQuantity: number | null; sortOrder: number;
  hasImage: boolean; imageVersion: string | null; imageAlt: string;
  unavailableReason: string; available: boolean; createdAt: string; updatedAt: string;
};
type AdminList = { currency: Currency; department: "construction"; products: AdminConstructionProduct[] };
```

| Route | Body | Response |
| --- | --- | --- |
| `POST .../seed` | none | `200 AdminList & { categoriesCreated: number; productsCreated: number }` |
| `GET .../products` | | `200 AdminList` (switched-off products included) |
| `PUT .../products/{productID}` | `ProductUpdate` | `200 { product }` |
| `GET .../products/{productID}/image` | | image bytes (also for switched-off products) |
| `POST .../products/{productID}/image` | `multipart/form-data`, one part `file` | `201` (first) or `200` (replaced) `{ product, replaced: boolean }` |
| `DELETE .../products/{productID}/image` | | `200 { product, deleted: boolean }` |

```ts
type ProductUpdate = Partial<{
  description: string;           // <= 1000
  imageAlt: string;              // <= 200
  unavailableReason: string;     // <= 200; "" = available again
  pricePoints: number;           // 1..1,000,000,000
  sortOrder: number;
  isActive: boolean;
  stockMode: "FINITE" | "UNLIMITED";
  stockQuantity: number;         // >= 0, required for FINITE
  purchaseLimit: number | null;  // 1..1000, null clears
  maxOrderQuantity: number | null; // 1..100, null clears (then 100)
}>;
```

Absent key = unchanged. Any other key (`className`, `sku`, `department`, `name`, `productType`,
`categoryId`, ...) is `400 INVALID_REQUEST`.

**Seed**: creates the three categories and twelve products if missing, each `isActive: false`,
stock `FINITE` 0, `maxOrderQuantity` 20. Idempotent and safe to run concurrently; it never changes
an existing row, so staff edits survive.

**Image upload**: validated from the bytes with `internal/logoimage` (PNG, JPEG or WebP only, at
most 5 MiB, 128..2048 px per side). SVG, GIF, HTML, truncated or mislabelled files are refused
(`415 UNSUPPORTED_MEDIA_TYPE`, `413 PAYLOAD_TOO_LARGE`, `400 INVALID_REQUEST`). Stored through
`internal/assetstore` under a server-generated key
`shop/products/<org>/<installation>/<product>/<random>.<ext>`; the uploaded file name is never
used. A replaced or removed image is deleted from storage unless another product still
references it.

Audit actions: `shop_department_seeded`, `shop_department_product_updated`,
`shop_department_product_image_set`, `shop_department_product_image_removed`. Snapshots hold ids,
numbers and switches; free text is recorded only as "changed".

## 7. Reused, not rebuilt

Economy ledger and wallet; `shop_purchases`, `shop_purchase_items`, `shop_deliveries`; purchase
idempotency index; fulfil, refund, confirmation, ticket and delivery-queue routes; reconciliation;
shop auth/tenant/plan chain; purchase and admin rate limiters; billing pause; `admin_audit_log`;
feature-flag resolver; `logoimage` validation and the multipart reader of faction logos;
`assetstore` (PostgreSQL blob store in production).

## 8. Not built

- A new write path to a game server, a second delivery worker, or delivery coordinates chosen by
  the buyer. Restart delivery of cart orders reuses the existing worker and is documented in
  `docs/SHOP_CONSTRUCTION_DELIVERY.md`; it is off by default and **not verified on a real console
  server**.
- Deals, sales or discount codes on department products.
- Creating, deleting, renaming or re-classing department products; other departments.
- Partial fulfilment or partial refund of a cart order.
- A new currency or a renamed currency. The wallet is Champion Points; a different display name
  is a website concern.
- Website pages.

## 9. Deployment and rollback

1. Deploy. Migration 0167 runs at startup. With the flag off nothing changes for any installation.
2. Platform owner switches `construction_shop` on for an installation.
3. An organization admin calls `POST .../seed`, then sets stock, prices and images and switches
   products on.

Rollback is **flag off**: every department route answers 404 and no new order can be placed.
Orders already placed stay ordinary purchases and can still be fulfilled or refunded through the
existing routes. Do not drop the columns and never delete purchase, item, delivery or ledger rows.

## 10. Tests

- Unit: `internal/shop/construction/construction_test.go` (fixed definition, allowlist, cart
  validation, canonical cart digest, product validation, availability and order cap, service
  order/quote/replay behaviour).
- Integration (build tag `integration`, needs `TEST_DATABASE_URL`):
  `internal/app/saas_api_shop_construction_integration_test.go`.
