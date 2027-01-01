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
//   - when: only inside the staging window before the expected restart (restartwindow), and only
//     when that restart is known. Nothing here causes a restart.
//   - where: the buyer's newest position in the server's current boot, read right before planning,
//     fresh, on the map, with an altitude, and not followed by the buyer's death or disconnect.
//     Without such a position NO attempt is created: the order stays queued and refundable and is
//     looked at again on the next pass.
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
	if !fc.Known {
		p.rep.CartSkipped = "the next restart is not known (" + fc.Reason + "): cart orders stay queued"
		for _, c := range all {
			p.note(c, repository.CartNoteRestartUnknown)
		}
		return nil, nil
	}
	next := fc.Next
	p.rep.NextRestart = &next
	win := restartwindow.WindowFor(next)
	switch {
	case !win.Contains(now):
		p.rep.CartSkipped = "outside the staging window before the next restart"
		for _, c := range all {
			// The restart is known again and a slot is not the question now: such an order is simply queued.
			if c.Note == repository.CartNoteRestartUnknown || c.Note == repository.CartNoteWaitingForSlot {
				p.note(c, "")
			}
		}
		return nil, nil
	case !slot:
		p.rep.CartSkipped = "the Champion file has no free slot for this restart"
		for _, c := range all {
			p.note(c, repository.CartNoteWaitingForSlot)
		}
		return nil, nil
	}
	return all, nil
}

// cartPositionReason is why a logged position cannot be used as a drop point ("" = it can).
func cartPositionReason(pos repository.ShopCartPosition, found bool, currentBoot string, now time.Time) string {
	switch {
	case !found:
		return repository.CartNoteNoPosition
	case path.Base(pos.SourceFile) != path.Base(currentBoot) || currentBoot == "":
		// Logged in a boot that is no longer the server's current one.
		return repository.CartNotePositionStale
	case pos.DiedAfter:
		return repository.CartNotePlayerDied
	case pos.LeftAfter:
		return repository.CartNotePlayerOffline
	case now.Sub(pos.ObservedAt) > restartwindow.PositionMaxAge || pos.ObservedAt.Sub(now) > time.Minute:
		return repository.CartNotePositionStale
	case pos.SourceOffset <= 0:
		return repository.CartNotePositionInvalid
	}
	return ""
}

// cartPlan reads the buyer's position and validates the whole order with the production validator.
// It writes nothing. reason is the code for "not now" (no usable position, not plannable).
func (p *pass) cartPlan(c repository.ShopCartCandidate, st missionwrite.ArtifactState) (plan nd.Plan, pos repository.ShopCartPosition, reason string, err error) {
	w, inst := p.w, p.inst
	pos, found, err := w.store.CartPosition(p.ctx, inst.GameServerID, c.PlayerID)
	if err != nil {
		return plan, pos, "", err
	}
	if reason = cartPositionReason(pos, found, st.CurrentBoot(), w.now()); reason != "" {
		return plan, pos, reason, nil
	}
	d, err := w.deliveries.GetDelivery(p.ctx, inst.OrganizationID, inst.InstallationID, c.DeliveryID, 0)
	if err != nil {
		return plan, pos, "", err
	}
	n, err := w.ledger.NextAttemptNumber(p.ctx, inst.OrganizationID, inst.InstallationID, c.DeliveryID)
	if err != nil {
		return plan, pos, "", err
	}
	plan, err = nd.NewCartPlan(nd.CartPlanInput{OrganizationID: inst.OrganizationID, InstallationID: inst.InstallationID,
		Binding:  nd.Binding{OrganizationID: inst.OrganizationID, InstallationID: inst.InstallationID, GameServerID: inst.GameServerID, NitradoServiceID: inst.NitradoServiceID, MapKey: inst.MapKey},
		Delivery: *d, ApprovedClassNames: w.cfg.CartClasses, X: pos.X, Z: pos.Z, AltitudeY: pos.AltitudeY, Attempt: n})
	switch {
	case errors.Is(err, nd.ErrInvalidCoordinates), errors.Is(err, nd.ErrAltitudeRequired), errors.Is(err, nd.ErrUnsupportedMap):
		return plan, pos, repository.CartNotePositionInvalid, nil
	case err != nil:
		slog.Warn("component=shop_delivery_worker", "event", "cart_plan_refused", "installation_id", inst.InstallationID, "delivery_id", c.DeliveryID, "err", err.Error())
		return plan, pos, repository.CartNoteNotEligible, nil
	}
	return plan, pos, "", nil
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
		plan, pos, reason, err := p.cartPlan(c, st)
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
			PosX: at[0], PosY: at[1], PosZ: at[2], DropSourceFile: pos.SourceFile, DropSourceOffset: pos.SourceOffset,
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
		p.note(c, "")
		fresh = append(fresh, a)
		objects += len(entriesOf([]repository.ShopAttempt{a}))
	}
	return fresh
}

// reportCarts is the report-only reading of the queued cart orders: which would be placed now and
// why the others would not. It writes nothing.
func (p *pass) reportCarts(carts []repository.ShopCartCandidate, st missionwrite.ArtifactState) {
	for _, c := range carts {
		_, _, reason, err := p.cartPlan(c, st)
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
