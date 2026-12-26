package repository

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// The buyer's open website order (migration 0151, Phase 2.2).
//
// A purchase intent is one confirmed order before, while and after it is sent: who buys, what,
// and the idempotency key every send of it carries. It is created by the bot, in one short
// transaction that holds a lock for the buyer and product, so confirmations that arrive together
// from several tabs or several website workers are answered with the same intent and therefore
// the same key. The purchase itself is unchanged (ShopRepository.Purchase): it keeps one order per
// key, and marks the intent of its key SETTLED in its own transaction.
//
// No transaction here is open across anything but its own statements: no HTTP call, no product
// row lock. The purchase takes the product lock first and the intent row last; nothing here takes
// the product lock, so the two cannot deadlock.

// Intent states (stable strings, also a CHECK constraint).
const (
	ShopIntentOpen       = "OPEN"
	ShopIntentSettled    = "SETTLED"    // its order exists
	ShopIntentRefused    = "REFUSED"    // every send of it was refused: nothing was bought
	ShopIntentCancelled  = "CANCELLED"  // discarded by the buyer before any send
	ShopIntentAbandoned  = "ABANDONED"  // never sent, and expired
	ShopIntentUnresolved = "UNRESOLVED" // expired while a send may have been in flight: not "not bought"
)

// Outcomes of OpenIntent.
const (
	ShopIntentCreated  = "CREATED"
	ShopIntentResumed  = "RESUMED"  // the same order is already open: this is it
	ShopIntentConflict = "CONFLICT" // a different order for the product is open: it is shown, never replaced
	ShopIntentStale    = "STALE"    // an order was placed (or may have been) after the page that confirmed was drawn
)

// ShopIntentTTL is how long an intent stays open. A purchase request lives ten seconds; this only
// bounds how long an order nobody resolves keeps its buyer from ordering the product again.
const ShopIntentTTL = 30 * time.Minute

// ShopIntentRetention is how long a closed intent is kept before the sweep may delete it. The
// newest intent of a buyer and product is never deleted: it carries the generation.
const ShopIntentRetention = 30 * 24 * time.Hour

const shopIntentSweepBatch = 50

// ShopIntent is one row, with State as it stands now: an OPEN row whose order exists reads
// SETTLED, and one past its expiry reads ABANDONED or UNRESOLVED, whether or not the row has been
// rewritten yet.
type ShopIntent struct {
	ID, OrganizationID, InstallationID int64
	GameServerID                       int64 // 0 = none
	UserID, PlayerID, ProductID        int64
	Generation                         int64
	Quantity                           int
	Delivery                           *DeliveryCoordinates
	IdempotencyKey                     string
	State                              string
	SendsStarted, SendsFinished        int
	// PurchaseID is the order placed under the intent's key, 0 while there is none.
	PurchaseID           int64
	CreatedAt, ExpiresAt time.Time
}

// SameDraft reports whether the intent is for exactly this quantity and delivery position.
func (i *ShopIntent) SameDraft(quantity int, delivery *DeliveryCoordinates) bool {
	if i.Quantity != quantity {
		return false
	}
	if delivery == nil || i.Delivery == nil {
		return delivery == nil && i.Delivery == nil
	}
	return i.Delivery.X == delivery.X && i.Delivery.Z == delivery.Z
}

// ShopIntentScope is whose intents: one signed-in user's, for one product of one installation.
type ShopIntentScope struct{ OrganizationID, InstallationID, UserID, ProductID int64 }

// OpenIntentParams is one confirmation. ConfirmedGeneration is the generation the buyer's page
// showed when they confirmed.
type OpenIntentParams struct {
	ShopIntentScope
	ServerID, PlayerID  int64
	Quantity            int
	Delivery            *DeliveryCoordinates
	ConfirmedGeneration int64
}

// OpenIntentResult is the answer to a confirmation. Generation is the scope's newest generation
// after the call. Intent is the created or resumed intent, the open one a different draft ran
// into, or (STALE) the newer intent that made the confirmation stale (nil when there is none to
// show).
type OpenIntentResult struct {
	Outcome    string
	Generation int64
	Intent     *ShopIntent
}

const shopIntentCols = `i.id, i.organization_id, i.installation_id, COALESCE(i.game_server_id,0), i.user_id, i.player_id, i.product_id, i.generation,
i.quantity, i.delivery_x, i.delivery_z, i.idempotency_key,
CASE WHEN i.state IN ('OPEN','UNRESOLVED') AND sp.id IS NOT NULL THEN 'SETTLED'
     WHEN i.state = 'OPEN' AND i.expires_at <= NOW() THEN CASE WHEN i.sends_started = 0 THEN 'ABANDONED' ELSE 'UNRESOLVED' END
     ELSE i.state END,
i.sends_started, i.sends_finished, COALESCE(sp.id, i.purchase_id, 0), i.created_at, i.expires_at`

const shopIntentFrom = ` FROM shop_purchase_intents i
LEFT JOIN shop_purchases sp ON sp.installation_id = i.installation_id AND sp.user_id = i.user_id AND sp.idempotency_key = i.idempotency_key`

func scanShopIntent(row pgx.Row) (*ShopIntent, error) {
	var i ShopIntent
	var x, z *float64
	err := row.Scan(&i.ID, &i.OrganizationID, &i.InstallationID, &i.GameServerID, &i.UserID, &i.PlayerID, &i.ProductID, &i.Generation,
		&i.Quantity, &x, &z, &i.IdempotencyKey, &i.State, &i.SendsStarted, &i.SendsFinished, &i.PurchaseID, &i.CreatedAt, &i.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if x != nil && z != nil {
		i.Delivery = &DeliveryCoordinates{X: *x, Z: *z}
	}
	return &i, nil
}

func newShopIntentKey(productID int64) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("shop-%d-%s", productID, hex.EncodeToString(b[:])), nil
}

// settleShopIntents writes down what the rows of one scope already are: SETTLED when their order
// exists, and ABANDONED or UNRESOLVED when they have expired.
func settleShopIntents(ctx context.Context, tx pgx.Tx, s ShopIntentScope) error {
	if _, err := tx.Exec(ctx, `UPDATE shop_purchase_intents i SET state = 'SETTLED', purchase_id = sp.id, closed_at = COALESCE(i.closed_at, NOW()), updated_at = NOW()
FROM shop_purchases sp
WHERE i.installation_id = $1 AND i.user_id = $2 AND i.product_id = $3 AND i.state IN ('OPEN','UNRESOLVED')
  AND sp.installation_id = i.installation_id AND sp.user_id = i.user_id AND sp.idempotency_key = i.idempotency_key`, s.InstallationID, s.UserID, s.ProductID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE shop_purchase_intents SET state = CASE WHEN sends_started = 0 THEN 'ABANDONED' ELSE 'UNRESOLVED' END, closed_at = NOW(), updated_at = NOW()
WHERE installation_id = $1 AND user_id = $2 AND product_id = $3 AND state = 'OPEN' AND expires_at <= NOW()`, s.InstallationID, s.UserID, s.ProductID)
	return err
}

// OpenIntent creates the buyer's intent for a confirmed order, or answers with the one that
// already stands. It is atomic across processes: every confirmation of one buyer and product
// waits on the same transaction-scoped advisory lock, and the partial unique index allows one
// OPEN row.
//
//   - the same order is already open: RESUMED, that intent (its key is the order's key);
//   - a different order is open: CONFLICT, that intent, unchanged;
//   - an order was placed or may have been placed under a generation newer than the one the
//     page confirmed: STALE, nothing created;
//   - otherwise: CREATED, with a new key and the next generation.
//
// A refused, cancelled or abandoned intent bought nothing and makes no confirmation stale.
func (r *ShopRepository) OpenIntent(ctx context.Context, p OpenIntentParams) (*OpenIntentResult, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	// Bounded: a confirmation never queues for long behind another transaction.
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '3s'`); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		fmt.Sprintf("shop_purchase_intent:%d:%d:%d", p.InstallationID, p.UserID, p.ProductID)); err != nil {
		return nil, err
	}
	if err := settleShopIntents(ctx, tx, p.ShopIntentScope); err != nil {
		return nil, err
	}
	newest, err := scanShopIntent(tx.QueryRow(ctx, `SELECT `+shopIntentCols+shopIntentFrom+`
WHERE i.installation_id = $1 AND i.user_id = $2 AND i.product_id = $3 ORDER BY i.generation DESC LIMIT 1`, p.InstallationID, p.UserID, p.ProductID))
	if err != nil {
		return nil, err
	}
	var generation int64
	if newest != nil {
		generation = newest.Generation
	}
	if newest != nil && newest.State == ShopIntentOpen {
		outcome := ShopIntentConflict
		if newest.SameDraft(p.Quantity, p.Delivery) && newest.PlayerID == p.PlayerID && newest.GameServerID == p.ServerID {
			outcome = ShopIntentResumed
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return &OpenIntentResult{Outcome: outcome, Generation: generation, Intent: newest}, nil
	}
	newer, err := scanShopIntent(tx.QueryRow(ctx, `SELECT `+shopIntentCols+shopIntentFrom+`
WHERE i.installation_id = $1 AND i.user_id = $2 AND i.product_id = $3 AND i.generation > $4 AND i.state IN ('SETTLED','UNRESOLVED')
ORDER BY i.generation DESC LIMIT 1`, p.InstallationID, p.UserID, p.ProductID, p.ConfirmedGeneration))
	if err != nil {
		return nil, err
	}
	if newer != nil || p.ConfirmedGeneration > generation {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return &OpenIntentResult{Outcome: ShopIntentStale, Generation: generation, Intent: newer}, nil
	}
	key, err := newShopIntentKey(p.ProductID)
	if err != nil {
		return nil, err
	}
	var server, x, z any
	if p.ServerID != 0 {
		server = p.ServerID
	}
	if p.Delivery != nil {
		x, z = p.Delivery.X, p.Delivery.Z
	}
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO shop_purchase_intents(organization_id, installation_id, game_server_id, user_id, player_id, product_id, generation, quantity, delivery_x, delivery_z, idempotency_key, expires_at)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11, NOW() + make_interval(secs => $12)) RETURNING id`,
		p.OrganizationID, p.InstallationID, server, p.UserID, p.PlayerID, p.ProductID, generation+1, p.Quantity, x, z, key, ShopIntentTTL.Seconds()).Scan(&id); err != nil {
		return nil, err
	}
	created, err := scanShopIntent(tx.QueryRow(ctx, `SELECT `+shopIntentCols+shopIntentFrom+` WHERE i.id = $1`, id))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &OpenIntentResult{Outcome: ShopIntentCreated, Generation: generation + 1, Intent: created}, nil
}

// IntentView is what a buyer's product page needs: the newest generation of their intents for the
// product (0: none) and the open one, if any. It only reads.
func (r *ShopRepository) IntentView(ctx context.Context, s ShopIntentScope) (generation int64, open *ShopIntent, err error) {
	newest, err := scanShopIntent(r.pool.QueryRow(ctx, `SELECT `+shopIntentCols+shopIntentFrom+`
WHERE i.organization_id = $1 AND i.installation_id = $2 AND i.user_id = $3 AND i.product_id = $4 ORDER BY i.generation DESC LIMIT 1`, s.OrganizationID, s.InstallationID, s.UserID, s.ProductID))
	if err != nil || newest == nil {
		return 0, nil, err
	}
	if newest.State == ShopIntentOpen {
		open = newest
	}
	return newest.Generation, open, nil
}

// GetIntent reads one intent of this user in this installation (nil: none such, whoever else may
// own that id) and the newest generation of its buyer and product.
func (r *ShopRepository) GetIntent(ctx context.Context, org, inst, userID, id int64) (*ShopIntent, int64, error) {
	i, err := scanShopIntent(r.pool.QueryRow(ctx, `SELECT `+shopIntentCols+shopIntentFrom+`
WHERE i.id = $4 AND i.organization_id = $1 AND i.installation_id = $2 AND i.user_id = $3`, org, inst, userID, id))
	if err != nil || i == nil {
		return nil, 0, err
	}
	var generation int64
	if err := r.pool.QueryRow(ctx, `SELECT COALESCE(MAX(generation),0) FROM shop_purchase_intents WHERE installation_id = $1 AND user_id = $2 AND product_id = $3`, inst, userID, i.ProductID).Scan(&generation); err != nil {
		return nil, 0, err
	}
	return i, generation, nil
}

// IntentByKey is the intent of this user whose order carries key, or nil.
func (r *ShopRepository) IntentByKey(ctx context.Context, org, inst, userID int64, key string) (*ShopIntent, error) {
	return scanShopIntent(r.pool.QueryRow(ctx, `SELECT `+shopIntentCols+shopIntentFrom+`
WHERE i.organization_id = $1 AND i.installation_id = $2 AND i.user_id = $3 AND i.idempotency_key = $4`, org, inst, userID, key))
}

// BeginIntentSend records that a send of the intent is about to start, if the intent is still
// open for this buyer as this player on this game server. false: it is not (closed, expired, or
// the buyer's link or the server changed) and nothing may be sent for it.
func (r *ShopRepository) BeginIntentSend(ctx context.Context, id, inst, userID, playerID, serverID int64) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE shop_purchase_intents SET sends_started = sends_started + 1, first_send_at = COALESCE(first_send_at, NOW()), updated_at = NOW()
WHERE id = $1 AND installation_id = $2 AND user_id = $3 AND player_id = $4 AND COALESCE(game_server_id,0) = $5 AND state = 'OPEN' AND expires_at > NOW()`, id, inst, userID, playerID, serverID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// FinishIntentSend records that one send of the intent ended in a refusal that wrote nothing.
// When that was the last send that could still be in flight and no order exists under the key,
// the intent is REFUSED: nothing was bought. A send that ended without an answer is never
// finished here, so an intent with one stays open.
func (r *ShopRepository) FinishIntentSend(ctx context.Context, id int64) error {
	_, err := r.pool.Exec(ctx, `UPDATE shop_purchase_intents i SET sends_finished = sends_finished + 1, updated_at = NOW(),
 state = CASE WHEN i.state = 'OPEN' AND i.sends_started = i.sends_finished + 1 AND NOT EXISTS (
   SELECT 1 FROM shop_purchases sp WHERE sp.installation_id = i.installation_id AND sp.user_id = i.user_id AND sp.idempotency_key = i.idempotency_key) THEN 'REFUSED' ELSE i.state END,
 closed_at = CASE WHEN i.state = 'OPEN' AND i.sends_started = i.sends_finished + 1 THEN NOW() ELSE i.closed_at END
WHERE i.id = $1 AND i.sends_finished < i.sends_started`, id)
	return err
}

// CancelIntent discards the intent with this id and key if it is open and no send of it was ever
// started. Anything else is left exactly as it is: a send that may be in flight is not abandoned
// by a click, and a key that names another intent cancels nothing. It returns the intent as it
// now stands (nil: no such intent of this user with this key).
func (r *ShopRepository) CancelIntent(ctx context.Context, org, inst, userID, id int64, key string) (intent *ShopIntent, cancelled bool, generation int64, err error) {
	tag, err := r.pool.Exec(ctx, `UPDATE shop_purchase_intents SET state = 'CANCELLED', closed_at = NOW(), updated_at = NOW()
WHERE id = $1 AND organization_id = $2 AND installation_id = $3 AND user_id = $4 AND idempotency_key = $5 AND state = 'OPEN' AND sends_started = 0`, id, org, inst, userID, key)
	if err != nil {
		return nil, false, 0, err
	}
	intent, generation, err = r.GetIntent(ctx, org, inst, userID, id)
	if err != nil || intent == nil || intent.IdempotencyKey != key {
		return nil, false, 0, err
	}
	return intent, tag.RowsAffected() == 1, generation, nil
}

// SweepIntents is the bounded cleanup: it writes down up to a batch of expired rows (SETTLED when
// their order exists, else ABANDONED when never sent, else UNRESOLVED) and deletes up to a batch
// of closed rows older than the retention, never an open one and never the newest of its buyer
// and product. Rows another transaction holds are skipped. It returns how many rows it deleted.
func (r *ShopRepository) SweepIntents(ctx context.Context) (int64, error) {
	if _, err := r.pool.Exec(ctx, `UPDATE shop_purchase_intents i SET
  state = CASE WHEN EXISTS (SELECT 1 FROM shop_purchases sp WHERE sp.installation_id = i.installation_id AND sp.user_id = i.user_id AND sp.idempotency_key = i.idempotency_key) THEN 'SETTLED'
               WHEN i.sends_started = 0 THEN 'ABANDONED' ELSE 'UNRESOLVED' END,
  closed_at = NOW(), updated_at = NOW()
WHERE i.id IN (SELECT id FROM shop_purchase_intents WHERE state = 'OPEN' AND expires_at <= NOW() ORDER BY expires_at LIMIT $1 FOR UPDATE SKIP LOCKED)`, shopIntentSweepBatch); err != nil {
		return 0, err
	}
	tag, err := r.pool.Exec(ctx, `DELETE FROM shop_purchase_intents WHERE id IN (
  SELECT i.id FROM shop_purchase_intents i
  WHERE i.state <> 'OPEN' AND i.updated_at < NOW() - make_interval(secs => $2)
    AND EXISTS (SELECT 1 FROM shop_purchase_intents n WHERE n.installation_id = i.installation_id AND n.user_id = i.user_id AND n.product_id = i.product_id AND n.generation > i.generation)
  ORDER BY i.updated_at LIMIT $1 FOR UPDATE OF i SKIP LOCKED)`, shopIntentSweepBatch, ShopIntentRetention.Seconds())
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// settleIntentOfPurchase marks the intent whose key this purchase was placed under SETTLED, inside
// the purchase's own transaction: the order and the end of its intent commit together. A purchase
// whose key no intent carries (the Discord trader, a direct API client, a website from before
// intents) touches nothing.
func settleIntentOfPurchase(ctx context.Context, tx pgx.Tx, p PurchaseParams, purchaseID int64) error {
	_, err := tx.Exec(ctx, `UPDATE shop_purchase_intents SET state = 'SETTLED', purchase_id = $4, closed_at = NOW(), updated_at = NOW()
WHERE installation_id = $1 AND user_id = $2 AND idempotency_key = $3 AND state IN ('OPEN','UNRESOLVED')`, p.InstallationID, p.UserID, p.IdempotencyKey, purchaseID)
	return err
}
