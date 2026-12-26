package database

// ShopPurchaseIntentsSQL (migration 0151, Phase 2.2) adds shop_purchase_intents: the buyer's open
// website order, kept by the bot (repository/shop_intent_repository.go, shop/intent.go).
//
// Before this the website kept an open order in a browser cookie. Two tabs that confirmed the
// same order before either had saved it each made their own idempotency key, and the shop, which
// keeps one order per key, accepted both. One row here is one confirmed order: who (organization,
// installation, signed-in user, verified player, game server), what (product, quantity, delivery
// position), and the idempotency key every send of it uses. At most one row per buyer and product
// is OPEN at a time (uq_shop_purchase_intents_open), so two confirmations that arrive together are
// one order: the second is answered with the first.
//
// generation counts a buyer's intents for one product. A confirmation names the generation its
// page showed; when an order was placed (or may have been) under a newer one, the confirmation is
// stale and is answered with that order instead of buying again by itself.
//
// state: OPEN; SETTLED (its order exists: purchase_id); REFUSED (every send of it was refused, so
// nothing was bought); CANCELLED (discarded by the buyer before any send); ABANDONED (never sent,
// expired); UNRESOLVED (a send may have been in flight when it expired: never treated as "not
// bought"). sends_started / sends_finished tell whether a send may still be in flight.
//
// Additive only: one new table with three indexes. No existing table, row, index or constraint
// changes, and nothing is backfilled: orders placed before this migration have no intent row and
// need none. A binary from before this migration never reads or writes the table.
//
// Lock impact: CREATE TABLE with foreign keys takes a SHARE ROW EXCLUSIVE lock on each referenced
// table (installations, app_users, players) for the length of this migration's transaction
// (milliseconds); it blocks writes to them, not reads, and scans nothing. So that the request for
// those locks cannot queue behind a long transaction, the transaction gives up after lock_timeout
// (1.5 seconds): the migration then fails, nothing is changed, and the next start tries again.
//
// product_id and game_server_id carry no foreign key on purpose: a foreign key to shop_products
// would make every new intent wait for the row lock a purchase of that product holds.
//
// Rollback: none is needed for a binary rollback (see above). To remove it: DROP TABLE
// shop_purchase_intents - only with no build that uses intents running.
const ShopPurchaseIntentsSQL = `
SET LOCAL lock_timeout = '1500ms';
CREATE TABLE IF NOT EXISTS shop_purchase_intents (
    id BIGSERIAL PRIMARY KEY,
    organization_id BIGINT NOT NULL,
    installation_id BIGINT NOT NULL,
    game_server_id BIGINT,
    user_id BIGINT NOT NULL REFERENCES app_users(id) ON DELETE CASCADE,
    player_id BIGINT NOT NULL REFERENCES players(id) ON DELETE CASCADE,
    product_id BIGINT NOT NULL,
    generation BIGINT NOT NULL CHECK (generation > 0),
    quantity INT NOT NULL CHECK (quantity BETWEEN 1 AND 100),
    delivery_x DOUBLE PRECISION,
    delivery_z DOUBLE PRECISION,
    idempotency_key TEXT NOT NULL CHECK (char_length(idempotency_key) BETWEEN 8 AND 64),
    state TEXT NOT NULL DEFAULT 'OPEN' CHECK (state IN ('OPEN','SETTLED','REFUSED','CANCELLED','ABANDONED','UNRESOLVED')),
    sends_started INT NOT NULL DEFAULT 0 CHECK (sends_started >= 0),
    sends_finished INT NOT NULL DEFAULT 0 CHECK (sends_finished >= 0),
    first_send_at TIMESTAMPTZ,
    purchase_id BIGINT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL,
    closed_at TIMESTAMPTZ,
    FOREIGN KEY (installation_id, organization_id) REFERENCES installations(id, organization_id) ON DELETE CASCADE,
    CONSTRAINT ck_shop_purchase_intents_delivery CHECK ((delivery_x IS NULL) = (delivery_z IS NULL)),
    CONSTRAINT uq_shop_purchase_intents_key UNIQUE (installation_id, user_id, idempotency_key),
    CONSTRAINT uq_shop_purchase_intents_generation UNIQUE (installation_id, user_id, product_id, generation)
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_shop_purchase_intents_open ON shop_purchase_intents(installation_id, user_id, product_id) WHERE state = 'OPEN';
CREATE INDEX IF NOT EXISTS idx_shop_purchase_intents_expiry ON shop_purchase_intents(expires_at) WHERE state = 'OPEN';
CREATE INDEX IF NOT EXISTS idx_shop_purchase_intents_closed ON shop_purchase_intents(updated_at) WHERE state <> 'OPEN';
`
