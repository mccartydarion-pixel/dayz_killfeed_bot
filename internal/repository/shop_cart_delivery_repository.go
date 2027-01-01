package repository

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// Restart delivery of department cart orders (migrations 0168/0169,
// docs/SHOP_CONSTRUCTION_DELIVERY.md): what the existing delivery worker reads to decide whether a
// cart order can be placed for the next restart, and the owner's department switch. Nothing here
// writes to a game server, and nothing here creates a delivery attempt: attempts stay in
// ShopAttemptRepository.

// Notes the worker leaves on a queued cart order it did not place (shop_deliveries.restart_delivery_note).
// They are information for the buyer and staff; no rule reads them.
const (
	CartNoteRestartUnknown  = "RESTART_UNKNOWN"  // the server's next restart is not known
	CartNoteWaitingForSlot  = "WAITING_FOR_SLOT" // another order is in the file for this restart
	CartNoteNoPosition      = "NO_POSITION"      // the server logged no position for the buyer since it started
	CartNotePositionStale   = "POSITION_STALE"   // the newest logged position is too old
	CartNotePlayerDied      = "PLAYER_DIED"      // the server logged the buyer's death after that position
	CartNotePlayerOffline   = "PLAYER_OFFLINE"   // the server logged the buyer leaving after that position
	CartNotePositionInvalid = "POSITION_INVALID" // the position is off the map or has no usable altitude
	CartNoteNotEligible     = "NOT_ELIGIBLE"     // the order cannot be planned (class or quantity)
)

// CartNoteWaitsForPosition reports whether the note means the order waits for a usable position of
// its buyer.
func CartNoteWaitsForPosition(note string) bool {
	switch note {
	case CartNoteNoPosition, CartNotePositionStale, CartNotePlayerDied, CartNotePlayerOffline, CartNotePositionInvalid:
		return true
	}
	return false
}

// SetConstructionRestart is the owner's switch for restart delivery of construction cart orders. It
// touches nothing else: not the installation switch, not the pause, not the marker.
func (r *ShopAutoDeliveryRepository) SetConstructionRestart(ctx context.Context, org, inst int64, on bool, actorUserID int64) error {
	return execShop(ctx, r.pool, `INSERT INTO shop_auto_delivery_settings(installation_id, organization_id, construction_restart_delivery, updated_by_user_id)
VALUES($2,$1,$3,$4)
ON CONFLICT (installation_id) DO UPDATE SET construction_restart_delivery=EXCLUDED.construction_restart_delivery,
 updated_by_user_id=EXCLUDED.updated_by_user_id, updated_at=NOW()`, org, inst, on, nullID(actorUserID))
}

// ShopCartCandidate is an open department cart order the worker may place at a restart.
type ShopCartCandidate struct {
	DeliveryID, PurchaseID, PlayerID int64
	Units                            int
	// Note is the note the delivery carries now ("" = none).
	Note string
}

// CartCandidates lists up to limit open cart orders of the department the worker may plan, oldest
// first. An order qualifies when all of this holds:
//   - the delivery and its purchase are open, it is the pickup delivery of an order of that
//     department, and it is bound to this game server;
//   - it holds 1..maxUnits units in total and every line has a valid class name;
//   - it has no attempt, or only attempts proven to have spawned nothing (ABANDONED, UNSTAGED).
//
// Anything else - a larger order, an order already under review - is not listed and stays with staff.
// Where the buyer is does not matter here: the position is read when the order is planned.
func (r *ShopAutoDeliveryRepository) CartCandidates(ctx context.Context, org, inst, serverID int64, department string, maxUnits, limit int) ([]ShopCartCandidate, error) {
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	rows, err := r.pool.Query(ctx, `
SELECT d.id, d.purchase_id, d.player_id, it.units, COALESCE(d.restart_delivery_note,'')
  FROM shop_deliveries d
  JOIN shop_purchases sp ON sp.id = d.purchase_id AND sp.installation_id = d.installation_id
  JOIN LATERAL (SELECT COUNT(*) AS lines, COALESCE(SUM(quantity),0) AS units,
                       COALESCE(bool_and(class_name IS NOT NULL AND class_name ~ '^[A-Za-z][A-Za-z0-9_]{1,63}$'), FALSE) AS classes
                  FROM shop_purchase_items WHERE purchase_id = d.purchase_id) it ON TRUE
 WHERE d.organization_id = $1 AND d.installation_id = $2 AND d.game_server_id = $3
   AND d.status = 'MANUAL_READY' AND d.delivery_policy = 'MANUAL_PICKUP' AND sp.status = 'PENDING_FULFILLMENT'
   AND sp.department = $4
   AND it.lines >= 1 AND it.units BETWEEN 1 AND $5 AND it.classes
   AND NOT EXISTS (SELECT 1 FROM shop_delivery_attempts a WHERE a.delivery_id = d.id AND a.state NOT IN ('ABANDONED','UNSTAGED'))
 ORDER BY d.id LIMIT $6`, org, inst, serverID, department, maxUnits, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopCartCandidate
	for rows.Next() {
		var c ShopCartCandidate
		if err := rows.Scan(&c.DeliveryID, &c.PurchaseID, &c.PlayerID, &c.Units, &c.Note); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ShopCartPosition is a buyer's newest logged position in the server's current boot, and what the
// server logged about that player after it.
type ShopCartPosition struct {
	X, Z, AltitudeY float64
	ObservedAt      time.Time
	SourceFile      string
	SourceOffset    int64
	// DiedAfter: the same ADM file records the player's death (as a death, or as the victim of a
	// kill) at or after the position's line. The position is then where a body lies, not where the
	// buyer is.
	DiedAfter bool
	// LeftAfter: the same ADM file records the player disconnecting at or after the position's line.
	LeftAfter bool
}

// CartPosition is the player's newest logged position with an altitude in the server's CURRENT boot
// (ok=false when there is none, or the boot's session has ended). "Newest" is by the line's place
// in the boot's ADM file, which is the server's own order of events. Death and disconnect are
// looked up by place in the same file: kills and deaths carry no event time of their own.
func (r *ShopAutoDeliveryRepository) CartPosition(ctx context.Context, serverID, playerID int64) (ShopCartPosition, bool, error) {
	var p ShopCartPosition
	err := r.pool.QueryRow(ctx, `
WITH pos AS (
    SELECT e.x, e.z, e.y, e.observed_at, e.source_file, e.source_offset
      FROM player_location_events e JOIN server_adm_sessions s ON s.server_id = e.server_id AND s.adm_file = e.source_file
     WHERE e.server_id = $1 AND e.player_id = $2 AND e.y IS NOT NULL AND e.source_offset > 0 AND e.source_file LIKE '%.ADM'
       AND s.ended_at IS NULL
     ORDER BY e.source_offset DESC, e.id DESC LIMIT 1)
SELECT pos.x, pos.z, pos.y, pos.observed_at, pos.source_file, pos.source_offset,
       EXISTS (SELECT 1 FROM deaths dd WHERE dd.server_id = $1 AND dd.player_id = $2 AND dd.source_file = pos.source_file AND dd.source_offset >= pos.source_offset)
    OR EXISTS (SELECT 1 FROM kills k WHERE k.server_id = $1 AND k.victim_player_id = $2 AND k.source_file = pos.source_file AND k.source_offset >= pos.source_offset)
    OR EXISTS (SELECT 1 FROM player_location_events l WHERE l.server_id = $1 AND l.player_id = $2 AND l.source_file = pos.source_file
                  AND l.source_offset >= pos.source_offset AND l.event_type = 'DEATH'),
       EXISTS (SELECT 1 FROM player_location_events l WHERE l.server_id = $1 AND l.player_id = $2 AND l.source_file = pos.source_file
                  AND l.source_offset >= pos.source_offset AND l.event_type = 'DISCONNECT')
  FROM pos`, serverID, playerID).Scan(&p.X, &p.Z, &p.AltitudeY, &p.ObservedAt, &p.SourceFile, &p.SourceOffset, &p.DiedAfter, &p.LeftAfter)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, false, nil
	}
	return p, err == nil, err
}

// ShopRestartFacts is what is stored about a server's restarts.
type ShopRestartFacts struct {
	// Scheduled is the next scheduled restart Champion learned from the server's own schedule
	// (stored only for installations with map rotation; nil otherwise).
	Scheduled *time.Time
	// Boots are the start times (UTC) of the newest known boots, newest first: one per RPT file Live
	// Sync watches plus the current ADM session. Empty while the server clock's offset is unknown.
	Boots []time.Time
}

// RestartFacts reads the stored restart schedule and the newest boots of the installation's server.
// It contacts nothing: both come from what Champion already recorded.
func (r *ShopAutoDeliveryRepository) RestartFacts(ctx context.Context, inst, serverID int64) (ShopRestartFacts, error) {
	var f ShopRestartFacts
	err := r.pool.QueryRow(ctx, `
SELECT (SELECT m.next_restart_at FROM map_rotation_settings m WHERE m.installation_id = $1),
       ARRAY(SELECT b.started FROM (
                SELECT (s.file_local_start - make_interval(mins => ck.utc_offset_minutes)) AT TIME ZONE 'UTC' AS started
                  FROM live_sync_sources s JOIN live_sync_server_clock ck ON ck.server_id = s.server_id
                 WHERE s.server_id = $2 AND s.family = 'RPT' AND s.file_local_start IS NOT NULL
                UNION
                SELECT (a.session_local_start - make_interval(mins => ck.utc_offset_minutes)) AT TIME ZONE 'UTC'
                  FROM server_adm_sessions a JOIN live_sync_server_clock ck ON ck.server_id = a.server_id
                 WHERE a.server_id = $2 AND a.session_local_start IS NOT NULL) b
              ORDER BY b.started DESC LIMIT 12)`, inst, serverID).Scan(&f.Scheduled, &f.Boots)
	return f, err
}

// NoteCartDelivery records why the worker did not place an open cart order ("" clears the note). It
// writes only when the note changes and never to a closed delivery.
func (r *ShopAutoDeliveryRepository) NoteCartDelivery(ctx context.Context, org, inst, deliveryID int64, note string) error {
	return execShop(ctx, r.pool, `UPDATE shop_deliveries
   SET restart_delivery_note = NULLIF($4,''), restart_delivery_noted_at = CASE WHEN $4 = '' THEN NULL ELSE NOW() END
 WHERE id = $3 AND organization_id = $1 AND installation_id = $2 AND status = 'MANUAL_READY'
   AND restart_delivery_note IS DISTINCT FROM NULLIF($4,'')`, org, inst, deliveryID, note)
}

// ShopRestartAttempt is the newest delivery attempt of a purchase, as far as an order view needs it.
type ShopRestartAttempt struct {
	AttemptID        string
	State            string
	ReviewResolution string // "" while unresolved
}

// NewestAttempts returns the newest delivery attempt of each of the given purchases that has one.
func (r *ShopAttemptRepository) NewestAttempts(ctx context.Context, org, inst int64, purchaseIDs []int64) (map[int64]ShopRestartAttempt, error) {
	out := map[int64]ShopRestartAttempt{}
	if len(purchaseIDs) == 0 {
		return out, nil
	}
	rows, err := r.pool.Query(ctx, `
SELECT DISTINCT ON (sd.purchase_id) sd.purchase_id, a.attempt_id, a.state, COALESCE(a.review_resolution,'')
  FROM shop_delivery_attempts a JOIN shop_deliveries sd ON sd.id = a.delivery_id
 WHERE a.organization_id = $1 AND a.installation_id = $2 AND sd.purchase_id = ANY($3)
 ORDER BY sd.purchase_id, a.id DESC`, org, inst, purchaseIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var a ShopRestartAttempt
		if err := rows.Scan(&id, &a.AttemptID, &a.State, &a.ReviewResolution); err != nil {
			return nil, err
		}
		out[id] = a
	}
	return out, rows.Err()
}
