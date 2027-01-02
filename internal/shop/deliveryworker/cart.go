package deliveryworker

import (
	"errors"
	"fmt"
	"log/slog"
	"path"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/shop/missionwrite"
	nd "github.com/yourname/dayz-killfeed/internal/shop/nitradodelivery"
	"github.com/yourname/dayz-killfeed/internal/shop/restartwindow"
)

// Restart delivery of cart orders (docs/SHOP_CONSTRUCTION_DELIVERY.md). A department cart order has
// no delivery coordinates: it is placed beside the buyer at the next scheduled restart. This file
// is only the part that differs from an ordinary order - WHEN an order is planned and WHERE:
//
//   - when: an order fixed at checkout, as soon as the file has a slot (any restart then delivers
//     it); every other order only inside the staging window before the expected restart
//     (restartwindow), and only when that restart is known. Nothing here causes a restart.
//   - where: by the buyer's delivery preference (chooseCartPosition) - the position fixed at
//     checkout, or their final verified position in the server's current boot, read right before
//     planning. Without a verified position NO attempt is created: the order stays queued and
//     refundable and is looked at again on the next pass.
//
// Everything after planning is the ordinary attempt: the same file, the same journal, the same
// restart rules, the same review, the same question to the buyer.

// cartQueueLimit is how many queued cart orders one pass looks at.
const cartQueueLimit = 50

func attemptLines(a repository.ShopAttempt) []nd.Line {
	out := make([]nd.Line, 0, len(a.Lines))
	for _, l := range a.Lines {
		out = append(out, nd.Line{ClassName: l.ClassName, Quantity: l.Quantity})
	}
	return out
}

// cartsEnabled: the worker was given a department and the installation's own switch is on.
func (p *pass) cartsEnabled() bool {
	return p.inst.ConstructionRestart && p.w.cfg.CartDepartment != "" && len(p.w.cfg.CartClasses) > 0
}

// note records why a queued cart order was not placed ("" clears it). It writes only on a change and
// never in report-only mode. A failed note is logged, not returned: it is information only.
func (p *pass) note(c repository.ShopCartCandidate, code string) {
	if code != "" {
		if p.rep.CartWaiting == nil {
			p.rep.CartWaiting = map[int64]string{}
		}
		p.rep.CartWaiting[c.DeliveryID] = code
	}
	if p.w.cfg.ReportOnly || c.Note == code {
		return
	}
	if err := p.w.store.NoteCartDelivery(p.ctx, p.inst.OrganizationID, p.inst.InstallationID, c.DeliveryID, code); err != nil {
		slog.Warn("component=shop_delivery_worker", "event", "cart_note_failed", "installation_id", p.inst.InstallationID, "delivery_id", c.DeliveryID, "err", err.Error())
	}
}

// cartQueue returns the cart orders to plan in this pass: all queued ones when the next restart is
// known, its staging window is open and the file has a free slot; none otherwise, with the reason in
// the report. It reads the database only.
func (p *pass) cartQueue(slot bool) ([]repository.ShopCartCandidate, error) {
	w, inst := p.w, p.inst
	if !p.cartsEnabled() {
		return nil, nil
	}
	all, err := w.store.CartCandidates(p.ctx, inst.OrganizationID, inst.InstallationID, inst.GameServerID, w.cfg.CartDepartment, nd.MaxUnitsPerOrder, cartQueueLimit)
	if err != nil {
		return nil, fmt.Errorf("list queued cart orders: %w", err)
	}
	p.rep.CartQueued = len(all)
	if len(all) == 0 {
		return nil, nil
	}
	facts, err := w.store.RestartFacts(p.ctx, inst.InstallationID, inst.GameServerID)
	if err != nil {
		return nil, fmt.Errorf("read the restart schedule: %w", err)
	}
	now := w.now()
	fc := restartwindow.Predict(restartwindow.Input{Now: now, Scheduled: facts.Scheduled, Boots: facts.Boots})
	// Orders fixed at checkout do not wait for the window: see fixedAtCheckout.
	fixed, moving := fixedAtCheckout(all)
	if !fc.Known {
		p.rep.CartSkipped = "the next restart is not known (" + fc.Reason + "): cart orders placed where the buyer is stay queued"
		for _, c := range moving {
			p.note(c, repository.CartNoteRestartUnknown)
		}
		return p.fixedNow(fixed, slot), nil
	}
	next := fc.Next
	p.rep.NextRestart = &next
	win := restartwindow.WindowFor(next)
	switch {
	case !win.Contains(now):
		p.rep.CartSkipped = "outside the staging window before the next restart"
		for _, c := range moving {
			// The restart is known again and a slot is not the question now: such an order is simply queued.
			if c.Note == repository.CartNoteRestartUnknown || c.Note == repository.CartNoteWaitingForSlot {
				p.note(c, "")
			}
		}
		return p.fixedNow(fixed, slot), nil
	case !slot:
		p.rep.CartSkipped = "the Champion file has no free slot for this restart"
		for _, c := range all {
			p.note(c, repository.CartNoteWaitingForSlot)
		}
		return nil, nil
	}
	return all, nil
}

// fixedAtCheckout splits the queued cart orders into those whose drop point was fixed at checkout
// (PURCHASE_POSITION) and those placed where the buyer is or logged out (moving).
//
// A fixed order does not depend on when the restart comes: its position will not change, so it is
// written into the file as soon as the file has a slot, and ANY restart delivers it - the scheduled
// one, one made by hand, or a crash - whether or not that restart was predicted. The rules after
// staging are the ordinary ones (one restart per staged attempt, removal before the next).
//
// A moving order still waits for the staging window before a known restart: staged hours early it
// would be placed where the buyer no longer is.
func fixedAtCheckout(all []repository.ShopCartCandidate) (fixed, moving []repository.ShopCartCandidate) {
	for _, c := range all {
		if c.Preference == repository.DeliveryPreferencePurchase {
			fixed = append(fixed, c)
		} else {
			moving = append(moving, c)
		}
	}
	return fixed, moving
}

// fixedNow returns the fixed orders to plan in a pass outside the staging window, or notes that
// they wait for a slot.
func (p *pass) fixedNow(fixed []repository.ShopCartCandidate, slot bool) []repository.ShopCartCandidate {
	if slot {
		return fixed
	}
	for _, c := range fixed {
		p.note(c, repository.CartNoteWaitingForSlot)
	}
	return nil
}

// activitySlack is how far apart two records of the same log line may be in time.
const activitySlack = 5 * time.Second

// dropPoint is where an order is placed: the coordinates with the altitude, and the ADM line they
// came from.
type dropPoint struct {
	X, Z, AltitudeY float64
	SourceFile      string
	SourceOffset    int64
}

// chooseCartPosition decides where a cart order is placed, or why it cannot be placed now. It is a
// pure function of what is stored; it never guesses.
//
// PURCHASE_POSITION: the position fixed at checkout, whatever the buyer did afterwards - they chose
// the spot. Without one (the order was placed while restart delivery was off) the order is not
// plannable.
//
// LOGOUT_POSITION: the buyer's FINAL verified position in the server's current boot.
//   - Their newest logged line is a disconnect that carries a position with an altitude, and the
//     activity store agrees that nothing was recorded for them after it: exactly that position,
//     however old (the character is parked there). Source LOGOUT.
//   - They are still online: their newest logged position, at most PositionMaxAge old. Source
//     LAST_SEEN.
//   - Anything else that says they left - a disconnect line without a position (a session that
//     ended after the newest position with no positioned line), a reconnect with no position logged
//     since - is LOGOUT_POSITION_UNVERIFIED: no earlier position is used in its place. A later
//     disconnect line that has coordinates but no altitude is PLAYER_OFFLINE, as before.
//
// A death logged at or after the position refuses it in every LOGOUT_POSITION case.
func chooseCartPosition(preference string, purchase *repository.ShopPurchasePosition, pos repository.ShopCartPosition, found bool, currentBoot string, now time.Time) (at dropPoint, source, reason string) {
	if preference == repository.DeliveryPreferencePurchase {
		if purchase == nil || purchase.SourceOffset <= 0 || purchase.SourceFile == "" {
			return at, "", repository.CartNoteNotEligible
		}
		return dropPoint{X: purchase.X, Z: purchase.Z, AltitudeY: purchase.AltitudeY, SourceFile: purchase.SourceFile, SourceOffset: purchase.SourceOffset},
			repository.PositionSourcePurchase, ""
	}
	at = dropPoint{X: pos.X, Z: pos.Z, AltitudeY: pos.AltitudeY, SourceFile: pos.SourceFile, SourceOffset: pos.SourceOffset}
	switch {
	case !found:
		return at, "", repository.CartNoteNoPosition
	case path.Base(pos.SourceFile) != path.Base(currentBoot) || currentBoot == "":
		// Logged in a boot that is no longer the server's current one.
		return at, "", repository.CartNotePositionStale
	case pos.DiedAfter:
		return at, "", repository.CartNotePlayerDied
	case pos.SourceOffset <= 0:
		return at, "", repository.CartNotePositionInvalid
	}
	// endedAfter: the activity store says the buyer is not connected and was last seen after the
	// position - a disconnect line that carried no position (or, for a few minutes after this
	// service itself restarted, merely its last checkpoint: the order then waits for the next line).
	endedAfter := pos.ActivityKnown && !pos.Connected && pos.ActivityLastSeen != nil && pos.ActivityLastSeen.Sub(pos.ObservedAt) > activitySlack
	if pos.LeftAfter {
		// A later disconnect line with coordinates but no altitude: they left, and that line cannot
		// be used. (The rule from before preferences existed, with its code.)
		return at, "", repository.CartNotePlayerOffline
	}
	if pos.EventType == "DISCONNECT" {
		// Where they logged out - if that line is really the last thing known about them.
		// (Without an activity record there was no connect since: a connect always writes one.)
		if pos.ConnectedAfter || pos.Connected || endedAfter {
			return at, "", repository.CartNoteLogoutUnverified
		}
		return at, repository.PositionSourceLogout, ""
	}
	switch {
	case endedAfter:
		// They left after this position and the log does not say where.
		return at, "", repository.CartNoteLogoutUnverified
	case now.Sub(pos.ObservedAt) > restartwindow.PositionMaxAge || pos.ObservedAt.Sub(now) > time.Minute:
		return at, "", repository.CartNotePositionStale
	}
	return at, repository.PositionSourceLastSeen, ""
}

// cartPlan chooses the order's position and validates the whole order with the production
// validator. It writes nothing. reason is the code for "not now" (no usable position, not plannable).
func (p *pass) cartPlan(c repository.ShopCartCandidate, st missionwrite.ArtifactState) (plan nd.Plan, at dropPoint, source, reason string, err error) {
	w, inst := p.w, p.inst
	var pos repository.ShopCartPosition
	found := false
	if c.Preference != repository.DeliveryPreferencePurchase {
		if pos, found, err = w.store.CartPosition(p.ctx, inst.GameServerID, c.PlayerID); err != nil {
			return plan, at, "", "", err
		}
	}
	if at, source, reason = chooseCartPosition(c.Preference, c.Purchase, pos, found, st.CurrentBoot(), w.now()); reason != "" {
		return plan, at, "", reason, nil
	}
	d, err := w.deliveries.GetDelivery(p.ctx, inst.OrganizationID, inst.InstallationID, c.DeliveryID, 0)
	if err != nil {
		return plan, at, "", "", err
	}
	n, err := w.ledger.NextAttemptNumber(p.ctx, inst.OrganizationID, inst.InstallationID, c.DeliveryID)
	if err != nil {
		return plan, at, "", "", err
	}
	plan, err = nd.NewCartPlan(nd.CartPlanInput{OrganizationID: inst.OrganizationID, InstallationID: inst.InstallationID,
		Binding:  nd.Binding{OrganizationID: inst.OrganizationID, InstallationID: inst.InstallationID, GameServerID: inst.GameServerID, NitradoServiceID: inst.NitradoServiceID, MapKey: inst.MapKey},
		Delivery: *d, ApprovedClassNames: w.cfg.CartClasses, X: at.X, Z: at.Z, AltitudeY: at.AltitudeY, Attempt: n})
	switch {
	case errors.Is(err, nd.ErrInvalidCoordinates), errors.Is(err, nd.ErrAltitudeRequired), errors.Is(err, nd.ErrUnsupportedMap):
		return plan, at, "", repository.CartNotePositionInvalid, nil
	case err != nil:
		slog.Warn("component=shop_delivery_worker", "event", "cart_plan_refused", "installation_id", inst.InstallationID, "delivery_id", c.DeliveryID, "err", err.Error())
		return plan, at, "", repository.CartNoteNotEligible, nil
	}
	return plan, at, source, "", nil
}

// planCarts plans the queued cart orders into the free slots left after the ordinary orders and
// returns fresh with them appended. An order without a usable position gets a note and no attempt.
func (p *pass) planCarts(st missionwrite.ArtifactState, staged, fresh []repository.ShopAttempt, carts []repository.ShopCartCandidate, free int) []repository.ShopAttempt {
	w, inst := p.w, p.inst
	objects := len(entriesOf(staged)) + len(entriesOf(fresh))
	for _, c := range carts {
		// One marker at most per order; the file never holds more than MaxStagedObjects.
		if len(fresh) >= free || objects+c.Units+1 > nd.MaxStagedObjects {
			p.note(c, repository.CartNoteWaitingForSlot)
			continue
		}
		plan, drop, source, reason, err := p.cartPlan(c, st)
		if err != nil {
			slog.Warn("component=shop_delivery_worker", "event", "cart_plan_failed", "installation_id", inst.InstallationID, "delivery_id", c.DeliveryID, "err", err.Error())
			continue
		}
		if reason != "" {
			p.note(c, reason)
			continue
		}
		at := plan.Position()
		marker := inst.MarkerClass
		if marker != "" && nd.ValidateClassName(marker) != nil {
			marker = ""
		}
		lines := make([]repository.ShopAttemptLine, 0, len(plan.Lines()))
		for _, l := range plan.Lines() {
			lines = append(lines, repository.ShopAttemptLine{ClassName: l.ClassName, Quantity: l.Quantity})
		}
		a, err := w.ledger.Create(p.ctx, repository.ShopAttemptCreate{OrganizationID: inst.OrganizationID, InstallationID: inst.InstallationID, DeliveryID: c.DeliveryID,
			Attempt: plan.Attempt(), AttemptID: plan.AttemptID(), Fingerprint: plan.Fingerprint(), ClassName: plan.ClassName(), Quantity: plan.Quantity(),
			PosX: at[0], PosY: at[1], PosZ: at[2], DropSourceFile: drop.SourceFile, DropSourceOffset: drop.SourceOffset,
			ArtifactPath: repository.ShopAttemptCustomArtifactPath, FulfilmentMode: repository.ShopFulfilmentBuyer, MarkerClass: marker, Lines: lines}, w.actor())
		if err == nil {
			a, err = w.ledger.Transition(p.ctx, inst.OrganizationID, inst.InstallationID, a.AttemptID, a.State, repository.AttemptFilePrepared, w.actor(),
				repository.ShopAttemptEvidence{Note: "cart order planned by the delivery worker for the next restart"})
		}
		if err != nil {
			// A plan that stopped at PLAN_CREATED never reached the journal: the next pass abandons it.
			slog.Warn("component=shop_delivery_worker", "event", "cart_plan_refused", "installation_id", inst.InstallationID, "delivery_id", c.DeliveryID, "err", err.Error())
			continue
		}
		// The order's state is the attempt's from here on: no note, and the kind of position used.
		if err := w.store.MarkCartPlanned(p.ctx, inst.OrganizationID, inst.InstallationID, c.DeliveryID, source); err != nil {
			slog.Warn("component=shop_delivery_worker", "event", "cart_mark_failed", "installation_id", inst.InstallationID, "delivery_id", c.DeliveryID, "err", err.Error())
		}
		fresh = append(fresh, a)
		objects += len(entriesOf([]repository.ShopAttempt{a}))
	}
	return fresh
}

// reportCarts is the report-only reading of the queued cart orders: which would be placed now and
// why the others would not. It writes nothing.
func (p *pass) reportCarts(carts []repository.ShopCartCandidate, st missionwrite.ArtifactState) {
	for _, c := range carts {
		_, _, _, reason, err := p.cartPlan(c, st)
		switch {
		case err != nil:
			slog.Warn("component=shop_delivery_worker", "event", "cart_plan_failed", "installation_id", p.inst.InstallationID, "delivery_id", c.DeliveryID, "err", err.Error())
		case reason != "":
			p.note(c, reason)
		default:
			p.rep.WouldStageCart = append(p.rep.WouldStageCart, c.DeliveryID)
		}
	}
}
