# Construction & Base Supplies - restart delivery of cart orders

Status: **built, switched off everywhere, not verified on a real console server** (see the last
section). Companion to `docs/SHOP_CONSTRUCTION.md` (the department) and
`docs/SHOP_DELIVERY_WORKER_DESIGN.md` (the delivery worker).

## 1. What was built

A department cart order can be placed beside its buyer at the next server restart by the
**existing** automatic delivery worker. There is no second worker, no new file on the game server
and no new write path: the same worker, lease, attempt ledger, write journal, restart rules, staff
review, buyer confirmation, refund blocking and marker are used. An order the worker does not
place stays exactly what it was: a `MANUAL_PICKUP` order in the staff queue.

Checkout debits once, as before. The buyer chooses a **delivery preference** (section 4): with the
default, `LOGOUT_POSITION`, checkout never looks at the buyer's position and never fails because
of it; with `PURCHASE_POSITION` the server fixes the buyer's logged position into the order, and
refuses the order before any charge when there is none.

Code:

| Part | Where |
| --- | --- |
| Attempt lines, widened attempt guard | migration `0168_shop_delivery_attempt_lines` (`internal/database/shop_attempt_lines.go`) |
| Department switch, delivery note | migration `0169_shop_construction_restart_delivery` (same file) |
| Delivery preference, purchase position, position source | migration `0170_shop_delivery_preference` (same file) |
| Cart plan (lines, tags, validation) | `internal/shop/nitradodelivery/cart.go` |
| Restart prediction and window | `internal/shop/restartwindow` (pure) |
| Worker: queue, position, planning | `internal/shop/deliveryworker/cart.go` |
| Stored facts: candidates, position, boots, note | `internal/repository/shop_cart_delivery_repository.go` |
| Routes and states | `internal/app/saas_api_shop_restart_delivery.go` |

Two migrations instead of one because the repository's own rule
(`TestLedgerMigrationObjectsAreDisjoint`) lets only a migration named `..._shop_delivery_attempt...`
touch the attempt ledger, and lets such a migration touch nothing else. Both are idempotent. 0169
only adds columns. 0168 adds a table and two trigger functions and **replaces one function**,
`shop_delivery_attempt_guard`, with its 0054 text changed in one rule: a new attempt is accepted
for a `MANUAL_COORDINATE` delivery (as before) or for the `MANUAL_PICKUP` delivery of a department
order. `TestAttemptGuard0168IsThe0054GuardWithOneRuleWidened` pins that nothing else differs.
0170 adds eight nullable columns to `shop_deliveries` (no default: every existing delivery keeps
NULL, read as `LOGOUT_POSITION`) and one trigger of its own, `shop_delivery_preference_guard`: the
preference and the purchase position are written with the delivery and can never be changed.

## 2. Switches

All of these must be on for one installation. Each is off by default.

| Switch | Set by | Where |
| --- | --- | --- |
| Feature flag `construction_shop` | platform owner | feature flags |
| Worker lock `CHAMPION_SHOP_AUTO_DELIVERY=enabled` listing the installation | server environment | deploy configuration |
| Installation automatic delivery | organization OWNER/ADMIN | `PUT /shop/admin/auto-delivery` |
| Not paused | the worker pauses; a person resumes | `POST /shop/admin/auto-delivery/resume` |
| **Department restart delivery** (new) | organization OWNER/ADMIN | `PUT /shop/admin/departments/construction/delivery` |

`report` mode of the worker lock writes nothing: it logs which cart orders it would stage
(`would_stage_cart`) and why the others wait. The website is told `STAFF` in report mode.

The department switch is the column `shop_auto_delivery_settings.construction_restart_delivery`
(`BOOLEAN NOT NULL DEFAULT FALSE`). Setting it changes nothing else.

## 3. Eligibility

An order is a candidate while all of this holds:

- it is an open (`PENDING_FULFILLMENT`, delivery `MANUAL_READY`) cart order of the department on
  the installation's game server;
- it holds **1 to 10 units in total** (`nitradodelivery.MaxUnitsPerOrder`) and every line has a
  valid class name from the department's fixed list;
- it has no delivery attempt, or only attempts proven to have spawned nothing (`ABANDONED`,
  `UNSTAGED`);
- a `PURCHASE_POSITION` order has its stored position (one placed while staff delivered everything
  has none, is never given one, and stays with staff: reason `PURCHASE_POSITION_NOT_RECORDED`).

Anything else stays with staff: a larger order, an order after a staff review, an order placed
while a switch is off. The Champion file still holds at most `MaxStagedObjects` objects; a cart of
N units takes N + 1 (the marker).

## 4. Position and window

The buyer chooses where the order goes, at checkout. The choice is stored with the delivery and
never changes. There is no location lock, no movement restriction and no required logout with
either choice; both are staged only inside the window before the expected restart (below) and
follow every restart and duplicate rule of section 5.

### `PURCHASE_POSITION` - "last recorded location"

The buyer's newest logged position **at the moment of purchase**: in the server's current boot,
with an altitude and its ADM source line, at most **20 minutes** old
(`restartwindow.PositionMaxAge`). The server reads it inside checkout; no position is accepted
from the client (an unknown key in the order body is a 400). Without such a position the order is
refused with **409 `DELIVERY_POSITION_REQUIRED` before anything is charged or written**; the
idempotency key is not used up and the buyer may order with `LOGOUT_POSITION` instead.

The worker stages the order at exactly that position. What the buyer does afterwards - moving,
dying, logging out, a later boot - changes nothing: they chose the spot. The position is still
validated against the map and the altitude range; an invalid one holds the order
(`POSITION_INVALID`), it is never replaced by another position.

### `LOGOUT_POSITION` - "logout location" (the default)

The position is decided **when the order is staged**: the buyer's final verified position in the
server's current boot (`chooseCartPosition` in `internal/shop/deliveryworker/cart.go`, a pure
function).

1. **Logged out, with a position.** The buyer's newest positioned line is a disconnect line that
   carries a position with an altitude, and nothing is recorded for them after it: the order goes
   exactly there, **however old the line is** (the character is parked there). Source `LOGOUT`.
2. **Still online.** Their newest logged position, at most 20 minutes old (the server logs every
   online player every five minutes). Source `LAST_SEEN`. This is the behaviour from before
   preferences existed.
3. **Left, and the log does not say where: the order is held.** No attempt is created, the order
   stays queued and refundable with reason `LOGOUT_POSITION_UNVERIFIED`, and it is looked at again
   at every later pass. An earlier position is never used in its place. This covers a disconnect
   line without a position, and a reconnect after a logout with nothing logged since.

In every case the position is refused if the same ADM file records the buyer's **death** at or
after that line (`PLAYER_DIED`: a row in `deaths`, a `kills` row with the buyer as victim, or a
`DEATH` location event), if it is from an earlier boot (`POSITION_STALE`), or if it is off the map
(`POSITION_INVALID`). A later disconnect line that has coordinates but no altitude is
`PLAYER_OFFLINE`, as before. No usable position means **no attempt**.

How a logout is known (verified in the code, not on a console):

- A disconnect line **with** `pos=<x, z, alt>` becomes a `player_location_events` row
  (`event_type='DISCONNECT'`, `x`, `z`, `y`, `observed_at`, `source_file`, `source_offset`). That
  row is the logout position.
- A disconnect line **without** a position writes **no** `player_location_events` row at all
  (`killfeed.LocationQueue` stores only lines that carry one). Its only durable trace is the
  activity store: `player_server_activity.currently_connected` becomes false and `last_seen_at`
  the line's time. The chooser reads that row: "not connected, last seen after the newest
  position" is the held case 3.
- Connect lines carry no position either; a reconnect shows as `currently_connected = true`.

Limits of that evidence, all of which **hold** the order or fall under the 20-minute rule, never
widen it:

- Champion's own restart (and every new server boot) marks everyone "not connected" without a log
  line. Until the buyer's next logged line, an online buyer can look like one who left: the order
  is held for those few minutes. Conversely, a buyer who leaves **without a position on the line**
  after such a reset, before reconnecting, leaves no trace at all: they are treated as still
  online, so their last position may be used for up to 20 minutes after it was logged.
- A **server restart kicks players without any disconnect line**. Inside one boot that does not
  matter (staging happens before the restart); after it, positions of the earlier boot are not
  used, so a `LOGOUT_POSITION` order not staged before the restart waits for the buyer to be
  logged again.
- Location rows are written best-effort; a dropped row means a missing position, which holds.
- A death the log does not record is not detected.

The next restart is predicted by a pure function (`restartwindow.Predict`):

1. the stored schedule (`map_rotation_settings.next_restart_at`) when it is in the future;
2. otherwise the last boots Champion recorded (RPT files Live Sync watched, plus the current ADM
   session, converted with the learned server clock): known only when there are at least four
   boots whose last three intervals agree within ten minutes and are at least 45 minutes long;
   next = newest boot + the median interval. One extra restart (made by hand, or a crash) between
   those boots is left out, so a server that keeps its clock times is known again as soon as its
   next boot is back on time: the newest boot and three earlier ones must be evenly spaced by
   the same rule, with at most one boot between them unused. The newest boot is never left out,
   so right after an extra restart the forecast is unknown until the next boot;
3. otherwise **unknown**. An expected time that has passed without a new boot is also unknown.

An order whose drop point was fixed at checkout (`PURCHASE_POSITION`) does not wait for that
window: it is staged as soon as the file has a slot, so any restart delivers it, also one made by
hand or one that was not predicted. All other cart orders are staged only inside the window from **25 to 6 minutes before** the expected
restart. Outside it, or while the restart is unknown, nothing is staged and the worker's report
says why. The worker never restarts a server.

All units of one order are staged at the attempt's single position, each with its own tag
`champion:d<delivery>:a<attempt>:l<line>:u<unit>`, plus the marker.

## 5. After the restart

The existing rules, unchanged:

- exactly one restart at least three minutes after staging: the entries are removed, and once the
  server's log shows the boot finishing the buyer is asked to confirm. The order is fulfilled by
  the buyer's answer (or by staff), never by the restart itself;
- two restarts before the removal, a restart too soon, or a spawner error in the log: staff review
  and a system ticket. The order is never staged again;
- a write that was not written: the attempt is abandoned and the order is a candidate again at the
  next pass inside a window, with a **new** position;
- an uncertain write or an unexpected file: the installation pauses until a person resumes.

A refund restocks every line once and credits once. It is refused (409) exactly while an attempt
may have put items on the server, and allowed again after staff record `NOT_SPAWNED`.

## 6. JSON contract (additions; every existing field is kept)

`GET /shop/departments/construction` gains:

```json
"delivery": {"mode": "STAFF", "maxUnits": 10, "nextRestartAt": null, "orderBy": null, "positionFreshMinutes": 20,
             "preferences": [], "purchasePosition": null}
"delivery": {"mode": "RESTART", "maxUnits": 10, "nextRestartAt": "2026-10-01T16:00:00Z", "orderBy": "2026-10-01T15:54:00Z",
             "positionFreshMinutes": 20, "preferences": ["PURCHASE_POSITION", "LOGOUT_POSITION"],
             "purchasePosition": {"available": true, "x": 7000.5, "z": 9000.5, "observedAt": "2026-10-01T15:38:00Z", "ageSeconds": 120}}
```

`preferences` is empty in `STAFF` mode. `purchasePosition` is the calling player's own newest
logged position (never the altitude): null in `STAFF` mode, without a linked character and when
nothing is logged in the current boot; `available` is false when it is too old to order with.

`mode` is `RESTART` only while every switch of section 2 is on. `nextRestartAt` and `orderBy`
(RFC 3339) are null in `STAFF` mode and while the restart is unknown; `orderBy` is the end of the
staging window and is null once it has passed.

`POST .../quote` gains `"deliveryMode": "STAFF" | "RESTART"` (`RESTART`: the switches are on, the
cart has no problems and holds at most 10 units). Checkout does not depend on it.

The quote and order request bodies accept `"deliveryPreference": "PURCHASE_POSITION" |
"LOGOUT_POSITION"` (absent or null: `LOGOUT_POSITION`; anything else: 400 `INVALID_REQUEST`). The
quote response echoes `"deliveryPreference"` and carries the same `"purchasePosition"` as the
catalog. The order's idempotency key is bound to the preference like it is to the cart: a replay
with the same preference (or, for `LOGOUT_POSITION`, with none) is the original order, a replay
with the other preference is 409 `DUPLICATE_PURCHASE`. A `PURCHASE_POSITION` order that would be
placed at a restart (mode `RESTART`, at most 10 units) is 409 `DELIVERY_POSITION_REQUIRED` without
a usable position. An order that staff deliver (mode `STAFF`, or over 10 units) stores the
preference and does nothing with it.

A department purchase, in the buyer's and in staff's views (detail, lists, order, fulfil and refund
responses), gains:

```json
"restartDelivery": {"state": "QUEUED", "nextRestartAt": "2026-10-01T16:00:00Z", "reason": null,
                    "preference": "LOGOUT_POSITION", "positionSource": null}
"restartDelivery": {"state": "PLACED", "nextRestartAt": "2026-10-01T16:00:00Z", "reason": null,
                    "preference": "PURCHASE_POSITION", "positionSource": "PURCHASE",
                    "position": {"x": 7000.5, "z": 9000.5, "observedAt": "2026-10-01T15:38:00Z"}}
```

The key is absent for an ordinary purchase. `positionSource` is `PURCHASE`, `LOGOUT` or
`LAST_SEEN` once the order is planned and null before (and again after an attempt proven to have
spawned nothing). `position` is present only on a `PURCHASE_POSITION` order that has its fixed
position; the key is absent otherwise. The altitude is never shown.

| `state` | Meaning |
| --- | --- |
| `STAFF` | staff hand it over (switch off, over 10 units, or after a staff review) |
| `QUEUED` | waits for the next staging window |
| `WAITING_FOR_POSITION` | no usable position of the buyer yet |
| `PLACED` | planned or staged; the items may be on the server |
| `AWAITING_CONFIRMATION` | the restart happened; the buyer is asked |
| `REVIEW` | stopped for staff review |
| `DELIVERED` | the purchase is fulfilled (buyer's answer or staff) |
| `CANCELLED` | refunded or cancelled |

`reason` codes: `RESTART_UNKNOWN`, `WAITING_FOR_SLOT` (with `QUEUED`); `NO_POSITION`,
`POSITION_STALE`, `PLAYER_DIED`, `PLAYER_OFFLINE`, `POSITION_INVALID`,
`LOGOUT_POSITION_UNVERIFIED` (with `WAITING_FOR_POSITION`); `OVER_MAX_UNITS`, `NOT_ELIGIBLE`,
`PURCHASE_POSITION_NOT_RECORDED`, `REVIEWED_NOT_SPAWNED`, `REVIEWED_SPAWNED` (with `STAFF`). `nextRestartAt` is set only for `QUEUED`,
`WAITING_FOR_POSITION` and `PLACED`, and only while the restart is known.

Admin (organization OWNER/ADMIN; 404 `SHOP_DEPARTMENT_UNAVAILABLE` without the feature flag):

```
GET .../shop/admin/departments/construction/delivery
PUT .../shop/admin/departments/construction/delivery   {"restartDelivery": true|false}
```

```json
{"restartDelivery": false, "workerMode": "off", "installationEnabled": false, "paused": false,
 "pauseReason": null, "nextRestartAt": null, "maxUnits": 10}
```

`workerMode` is `off`, `report` or `enabled`. The PUT is rate limited like other shop admin
writes and recorded in `admin_audit_log` (`shop_department_restart_delivery_switched`).

## 7. Operator actions

- **Turn on**: only after the supervised tests of section 8. Order: feature flag, worker lock in
  `report` (read the log for a few restarts: `cart_queued`, `cart_skipped`, `would_stage_cart`),
  then `enabled`, installation switch, department switch.
- **Held orders** (`WAITING_FOR_POSITION`, reason `LOGOUT_POSITION_UNVERIFIED`): the buyer left
  and the log does not say where. The order is placed once they are logged again in a staging
  window; until then staff can fulfil or refund it as usual.
- **Turn off**: `PUT .../delivery {"restartDelivery": false}`. Open orders go back to staff. An
  attempt already staged is still followed to its end by the worker.
- **Paused**: read `pauseReason`, check the server, then `POST /shop/admin/auto-delivery/resume`.
- **Review**: `POST /shop/admin/delivery-attempts/{attemptID}/review` with what was seen in game.
  `NOT_SPAWNED` makes a refund possible; `SPAWNED` leaves fulfilment to staff.
- **Restart unknown**: the server has no stored schedule and its boots are irregular or too few.
  After one restart by hand the forecast returns at the next on-time boot; after two or more in
  a row it takes up to four on-time boots.
  Orders wait; staff can always fulfil or refund a waiting order.
- **Rollback**: switch off. The migrations stay; with the switch off nothing writes the lines
  table or the note, and an attempt without lines behaves as it did before 0168.

## 8. Not verified on a real console server

Everything above is tested against fakes, a real PostgreSQL in CI and a simulated game server.
None of the following has been observed on a real PlayStation server:

- **The worker itself has never run against a real server** (stage 0 of the worker's rollout).
- The only item ever delivered through the object spawner on PlayStation was **one bandage**.
- **None of the 12 construction classes** (`NailBox`, `WoodenPlank`, `MetalPlate`, `MetalWire`,
  `Hatchet`, `Hammer`, `Pliers`, `Shovel`, `HandSaw`, `Hacksaw`, `Whetstone`, `DigitalCodeLock`)
  has been spawned this way. Whether each class name is right for the console build, whether a
  stackable item arrives as one item or a stack, and whether it survives the restart are unknown.
- **Quantities above one** and **several classes at one point** have not been tried: items may
  stack, overlap, fall through terrain or despawn.
- The **marker class** beside a cart order has not been seen in game.
- **Restart prediction** has not been compared with a real server's schedule, including a manual
  restart, a crash, or a schedule change inside the staging window.
- The death and disconnect checks rely on what the ADM log records; a death the log does not
  record is not seen.
- **Logout positions.** That the console server writes a position on its disconnect lines, how
  often it omits one, and whether a character really stays where that line says until the next
  login have not been checked against a real server. A disconnect line without a position holds
  the order (section 4); the cases in which a logout leaves no trace at all are listed there.
- **A `PURCHASE_POSITION` order is placed where the buyer stood, not where they are**: nothing
  checks that they can still reach the spot, and items placed there are as exposed as any others.

The department switch must stay **off** until a supervised test for each kind of item passes on
the real server: one order per class, then one order with a quantity above one, then one order
with several classes, each watched in game through a restart by a person who records what
appeared, and each followed by a check of the server's storage-load lines after the restart.
