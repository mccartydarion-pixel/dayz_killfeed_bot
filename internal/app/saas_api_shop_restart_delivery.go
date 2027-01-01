package app

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/yourname/dayz-killfeed/internal/config"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/shop/construction"
	"github.com/yourname/dayz-killfeed/internal/shop/nitradodelivery"
	"github.com/yourname/dayz-killfeed/internal/shop/restartwindow"
)

// Restart delivery of department cart orders, as the website sees it
// (docs/SHOP_CONSTRUCTION_DELIVERY.md). Nothing here writes to a game server or decides a
// delivery: the delivery worker does that. These are the owner's department switch and the
// read-only description of where an order stands.
//
//	Staff (organization OWNER/ADMIN):
//	  GET .../shop/admin/departments/construction/delivery
//	  PUT .../shop/admin/departments/construction/delivery     {"restartDelivery": true|false}

const (
	restartModeStaff   = "STAFF"
	restartModeRestart = "RESTART"

	restartStateStaff                = "STAFF"
	restartStateQueued               = "QUEUED"
	restartStateWaitingForPosition   = "WAITING_FOR_POSITION"
	restartStatePlaced               = "PLACED"
	restartStateAwaitingConfirmation = "AWAITING_CONFIRMATION"
	restartStateReview               = "REVIEW"
	restartStateDelivered            = "DELIVERED"
	restartStateCancelled            = "CANCELLED"
)

// cartRestart is what one installation's restart delivery looks like right now.
type cartRestart struct {
	// On: every switch is on, so the worker places eligible cart orders at restarts.
	On bool
	// Settings and WorkerMode are the parts On is made of (for the admin view).
	Settings   repository.ShopAutoDeliverySettings
	WorkerMode string
	// Forecast is the predicted next restart (unknown when it cannot be told).
	Forecast restartwindow.Forecast
}

func (c cartRestart) nextRestartAt() *string {
	if !c.Forecast.Known {
		return nil
	}
	return optStr(c.Forecast.Next.UTC().Format(time.RFC3339))
}

// cartRestartOn is the whole condition for restart delivery of cart orders: the department's
// feature flag, the owner's department switch, the owner's installation switch, no pause, and a
// worker that is enabled for the installation on the server.
func cartRestartOn(flag bool, s repository.ShopAutoDeliverySettings, workerMode string) bool {
	return flag && s.ConstructionRestart && s.Enabled && s.PausedAt == nil && workerMode == config.ShopAutoDeliveryEnabled
}

// cartRestartFor reads the installation's restart delivery. It never fails a request: when the
// settings or the restart facts cannot be read it answers "staff" and an unknown restart.
func (a *App) cartRestartFor(ctx context.Context, scope repository.EconomyScope) cartRestart {
	out := cartRestart{WorkerMode: a.shopWorkerMode(scope.InstallationID)}
	if a.ShopAuto == nil {
		return out
	}
	s, err := a.ShopAuto.Settings(ctx, scope.OrganizationID, scope.InstallationID)
	if err != nil {
		slog.Warn("component=saas_api", "msg", "restart delivery settings unavailable", "installation_id", scope.InstallationID, "err", err.Error())
		return out
	}
	out.Settings = s
	out.On = cartRestartOn(a.constructionShopEnabled(scope.InstallationID), s, out.WorkerMode)
	if scope.ServerID == 0 {
		return out
	}
	facts, err := a.ShopAuto.RestartFacts(ctx, scope.InstallationID, scope.ServerID)
	if err != nil {
		slog.Warn("component=saas_api", "msg", "restart facts unavailable", "installation_id", scope.InstallationID, "err", err.Error())
		return out
	}
	out.Forecast = restartwindow.Predict(restartwindow.Input{Now: time.Now(), Scheduled: facts.Scheduled, Boots: facts.Boots})
	return out
}

// constructionDeliveryDTO is the "delivery" block of the department catalog.
type constructionDeliveryDTO struct {
	// Mode is "RESTART" while eligible orders are placed beside the buyer at a server restart,
	// "STAFF" while staff hand every order over.
	Mode     string `json:"mode"`
	MaxUnits int    `json:"maxUnits"`
	// NextRestartAt and OrderBy are null in STAFF mode and while the next restart is not known.
	NextRestartAt        *string `json:"nextRestartAt"`
	OrderBy              *string `json:"orderBy"`
	PositionFreshMinutes int     `json:"positionFreshMinutes"`
}

func constructionDelivery(c cartRestart, now time.Time) constructionDeliveryDTO {
	d := constructionDeliveryDTO{Mode: restartModeStaff, MaxUnits: nitradodelivery.MaxUnitsPerOrder, PositionFreshMinutes: int(restartwindow.PositionMaxAge / time.Minute)}
	if !c.On {
		return d
	}
	d.Mode = restartModeRestart
	d.NextRestartAt = c.nextRestartAt()
	if by := restartwindow.OrderBy(c.Forecast, now); by != nil {
		d.OrderBy = optStr(by.UTC().Format(time.RFC3339))
	}
	return d
}

// quoteDeliveryMode is how a cart of that many units would be delivered if it were ordered now.
func quoteDeliveryMode(c cartRestart, units int) string {
	if c.On && units >= 1 && units <= nitradodelivery.MaxUnitsPerOrder {
		return restartModeRestart
	}
	return restartModeStaff
}

// restartDeliveryDTO is where a department order stands with restart delivery.
type restartDeliveryDTO struct {
	State string `json:"state"`
	// NextRestartAt is set only while the order waits for a restart and that restart is known.
	NextRestartAt *string `json:"nextRestartAt"`
	// Reason is a stable code for why the order is not placed yet (or why staff handle it), or null.
	Reason *string `json:"reason"`
}

// restartOrder is what decides an order's restart delivery state.
type restartOrder struct {
	PurchaseStatus string
	Units          int
	Note           string
	// Attempt is the order's newest delivery attempt (nil: none).
	Attempt *repository.ShopRestartAttempt
	// On: restart delivery is on for the installation.
	On bool
}

// restartDeliveryState derives the state shown to the buyer and to staff. It is a pure function of
// what is stored; in particular it says DELIVERED only for a fulfilled purchase - which happens
// only on the buyer's answer or when staff fulfil the order - never because a restart went by.
func restartDeliveryState(o restartOrder) (state, reason string) {
	switch o.PurchaseStatus {
	case repository.ShopStatusRefunded, repository.ShopStatusCancelled:
		return restartStateCancelled, ""
	case repository.ShopStatusFulfilled:
		return restartStateDelivered, ""
	}
	if a := o.Attempt; a != nil {
		switch a.State {
		case repository.AttemptAbandoned, repository.AttemptUnstaged:
			// Proven to have spawned nothing: the order is back where it was before the attempt.
		case repository.AttemptFailedReview:
			if a.ReviewResolution == "" {
				return restartStateReview, ""
			}
			// Staff looked at the server. The order is theirs now: fulfil it or refund it.
			return restartStateStaff, "REVIEWED_" + a.ReviewResolution
		case repository.AttemptVerificationRequired, repository.AttemptFulfilled:
			// FULFILLED with an open purchase is the instant between the two writes of the buyer's
			// answer; it is not shown as delivered before the purchase says so.
			return restartStateAwaitingConfirmation, ""
		default:
			return restartStatePlaced, ""
		}
	}
	switch {
	case !o.On:
		return restartStateStaff, ""
	case o.Units < 1 || o.Units > nitradodelivery.MaxUnitsPerOrder:
		return restartStateStaff, "OVER_MAX_UNITS"
	case o.Note == repository.CartNoteNotEligible:
		return restartStateStaff, o.Note
	case repository.CartNoteWaitsForPosition(o.Note):
		return restartStateWaitingForPosition, o.Note
	}
	return restartStateQueued, o.Note
}

func restartDelivery(o restartOrder, c cartRestart) *restartDeliveryDTO {
	state, reason := restartDeliveryState(o)
	d := &restartDeliveryDTO{State: state, Reason: optStr(reason)}
	switch state {
	case restartStateQueued, restartStateWaitingForPosition, restartStatePlaced:
		d.NextRestartAt = c.nextRestartAt()
	}
	return d
}

// restartDeliveries describes the department orders among purchases, by purchase id. An ordinary
// purchase has no entry (and so no "restartDelivery" key in its JSON). It never fails the request.
func (a *App) restartDeliveries(ctx context.Context, scope repository.EconomyScope, purchases ...repository.ShopPurchase) map[int64]*restartDeliveryDTO {
	var ids []int64
	for _, p := range purchases {
		if p.Department == construction.Department {
			ids = append(ids, p.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	c := a.cartRestartFor(ctx, scope)
	attempts := map[int64]repository.ShopRestartAttempt{}
	if a.shopAttempts != nil {
		found, err := a.shopAttempts.NewestAttempts(ctx, scope.OrganizationID, scope.InstallationID, ids)
		if err != nil {
			// Without the attempts an order could be shown as waiting while its items are on the
			// server: say nothing rather than something wrong.
			slog.Warn("component=saas_api", "msg", "delivery attempts unavailable", "installation_id", scope.InstallationID, "err", err.Error())
			return nil
		}
		attempts = found
	}
	out := make(map[int64]*restartDeliveryDTO, len(ids))
	for _, p := range purchases {
		if p.Department != construction.Department {
			continue
		}
		o := restartOrder{PurchaseStatus: p.Status, On: c.On}
		for _, it := range p.Items {
			o.Units += it.Quantity
		}
		if p.Delivery != nil {
			o.Note = p.Delivery.RestartNote
		}
		if at, ok := attempts[p.ID]; ok {
			o.Attempt = &at
		}
		out[p.ID] = restartDelivery(o, c)
	}
	return out
}

// --- admin: the department switch -------------------------------------------------------------------

type constructionDeliveryAdminDTO struct {
	// RestartDelivery is the owner's department switch (off unless a person switched it on).
	RestartDelivery bool `json:"restartDelivery"`
	// WorkerMode is "off", "report" or "enabled": set on the server, never from the website.
	WorkerMode string `json:"workerMode"`
	// InstallationEnabled and Paused are the installation's automatic delivery switch and pause.
	InstallationEnabled bool    `json:"installationEnabled"`
	Paused              bool    `json:"paused"`
	PauseReason         *string `json:"pauseReason"`
	NextRestartAt       *string `json:"nextRestartAt"`
	MaxUnits            int     `json:"maxUnits"`
}

func constructionDeliveryAdmin(c cartRestart) constructionDeliveryAdminDTO {
	d := constructionDeliveryAdminDTO{RestartDelivery: c.Settings.ConstructionRestart, WorkerMode: c.WorkerMode, InstallationEnabled: c.Settings.Enabled,
		Paused: c.Settings.PausedAt != nil, NextRestartAt: c.nextRestartAt(), MaxUnits: nitradodelivery.MaxUnitsPerOrder}
	if d.Paused {
		d.PauseReason = optStr(c.Settings.PausedReason)
	}
	return d
}

// constructionDeliveryContext is the department's admin context plus the worker's store.
func (a *App) constructionDeliveryContext(w http.ResponseWriter, r *http.Request) (economyRequest, bool) {
	er, ok := a.constructionContext(w, r, true)
	if !ok {
		return er, false
	}
	if a.ShopAuto == nil {
		writeSaaSError(w, codeInternalError, "shop automatic delivery unavailable")
		return economyRequest{}, false
	}
	return er, true
}

func (a *App) writeConstructionDelivery(w http.ResponseWriter, ctx context.Context, er economyRequest) {
	// The settings are read on their own first so a failure is an error here, not a silent "off".
	if _, err := a.ShopAuto.Settings(ctx, er.scope.OrganizationID, er.scope.InstallationID); err != nil {
		shopFailed(w, "load restart delivery settings", err)
		return
	}
	writeSaaSJSON(w, http.StatusOK, constructionDeliveryAdmin(a.cartRestartFor(ctx, er.scope)))
}

// handleConstructionDeliveryGet is GET .../shop/admin/departments/construction/delivery.
func (a *App) handleConstructionDeliveryGet(w http.ResponseWriter, r *http.Request) {
	er, ok := a.constructionDeliveryContext(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), economyTimeout)
	defer cancel()
	a.writeConstructionDelivery(w, ctx, er)
}

// handleConstructionDeliverySet is PUT .../shop/admin/departments/construction/delivery: the
// owner's department switch and nothing else. It does not start a worker, switch the installation's
// automatic delivery on, or clear a pause.
func (a *App) handleConstructionDeliverySet(w http.ResponseWriter, r *http.Request) {
	er, ok := a.constructionDeliveryContext(w, r)
	if !ok || !enforceRateLimit(w, a.saasShopAdminLimiter, rateLimitKey(r)) {
		return
	}
	var body struct {
		RestartDelivery *bool `json:"restartDelivery"`
	}
	if !decodeFactionBody(w, r, &body) {
		return
	}
	if body.RestartDelivery == nil {
		writeSaaSError(w, codeInvalidRequest, "send restartDelivery (true or false)")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), economyTimeout)
	defer cancel()
	before, err := a.ShopAuto.Settings(ctx, er.scope.OrganizationID, er.scope.InstallationID)
	if err != nil {
		shopFailed(w, "load restart delivery settings", err)
		return
	}
	if err := a.ShopAuto.SetConstructionRestart(ctx, er.scope.OrganizationID, er.scope.InstallationID, *body.RestartDelivery, er.user.ID); err != nil {
		shopFailed(w, "set restart delivery", err)
		return
	}
	shopAudit("shop_construction_restart_delivery_switched", er, "restart_delivery", *body.RestartDelivery)
	type snapshot struct {
		RestartDelivery bool `json:"restartDelivery"`
	}
	a.shopAdminAudit(ctx, er, "shop_department_restart_delivery_switched", "department:"+construction.Department, snapshot{before.ConstructionRestart}, snapshot{*body.RestartDelivery})
	a.writeConstructionDelivery(w, ctx, er)
}
