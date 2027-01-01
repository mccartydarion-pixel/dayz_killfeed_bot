package app

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/config"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/shop/restartwindow"
)

func TestRestartDeliveryState(t *testing.T) {
	attempt := func(state, resolution string) *repository.ShopRestartAttempt {
		return &repository.ShopRestartAttempt{AttemptID: "champion:d1:a1", State: state, ReviewResolution: resolution}
	}
	open := repository.ShopStatusPendingFulfillment
	cases := []struct {
		name          string
		o             restartOrder
		state, reason string
	}{
		{"switch off", restartOrder{PurchaseStatus: open, Units: 3}, restartStateStaff, ""},
		{"switch off, a stale note is not shown", restartOrder{PurchaseStatus: open, Units: 3, Note: repository.CartNoteNoPosition}, restartStateStaff, ""},
		{"queued", restartOrder{PurchaseStatus: open, Units: 3, On: true}, restartStateQueued, ""},
		{"ten units", restartOrder{PurchaseStatus: open, Units: 10, On: true}, restartStateQueued, ""},
		{"eleven units stay with staff", restartOrder{PurchaseStatus: open, Units: 11, On: true}, restartStateStaff, "OVER_MAX_UNITS"},
		{"restart unknown", restartOrder{PurchaseStatus: open, Units: 1, On: true, Note: repository.CartNoteRestartUnknown}, restartStateQueued, "RESTART_UNKNOWN"},
		{"no free slot", restartOrder{PurchaseStatus: open, Units: 1, On: true, Note: repository.CartNoteWaitingForSlot}, restartStateQueued, "WAITING_FOR_SLOT"},
		{"no position", restartOrder{PurchaseStatus: open, Units: 1, On: true, Note: repository.CartNoteNoPosition}, restartStateWaitingForPosition, "NO_POSITION"},
		{"stale position", restartOrder{PurchaseStatus: open, Units: 1, On: true, Note: repository.CartNotePositionStale}, restartStateWaitingForPosition, "POSITION_STALE"},
		{"died", restartOrder{PurchaseStatus: open, Units: 1, On: true, Note: repository.CartNotePlayerDied}, restartStateWaitingForPosition, "PLAYER_DIED"},
		{"left", restartOrder{PurchaseStatus: open, Units: 1, On: true, Note: repository.CartNotePlayerOffline}, restartStateWaitingForPosition, "PLAYER_OFFLINE"},
		{"bad position", restartOrder{PurchaseStatus: open, Units: 1, On: true, Note: repository.CartNotePositionInvalid}, restartStateWaitingForPosition, "POSITION_INVALID"},
		{"cannot be planned", restartOrder{PurchaseStatus: open, Units: 1, On: true, Note: repository.CartNoteNotEligible}, restartStateStaff, "NOT_ELIGIBLE"},
		{"planned", restartOrder{PurchaseStatus: open, Units: 1, On: true, Attempt: attempt(repository.AttemptPlanCreated, "")}, restartStatePlaced, ""},
		{"prepared", restartOrder{PurchaseStatus: open, Units: 1, On: true, Attempt: attempt(repository.AttemptFilePrepared, "")}, restartStatePlaced, ""},
		{"staged", restartOrder{PurchaseStatus: open, Units: 1, On: true, Attempt: attempt(repository.AttemptFileStaged, "")}, restartStatePlaced, ""},
		{"awaiting restart", restartOrder{PurchaseStatus: open, Units: 1, On: true, Attempt: attempt(repository.AttemptAwaitingRestart, "")}, restartStatePlaced, ""},
		{"restart observed", restartOrder{PurchaseStatus: open, Units: 1, On: true, Attempt: attempt(repository.AttemptRestartObserved, "")}, restartStatePlaced, ""},
		{"unstage required", restartOrder{PurchaseStatus: open, Units: 1, On: true, Attempt: attempt(repository.AttemptUnstageRequired, "")}, restartStatePlaced, ""},
		// An attempt in flight is shown even after the switch went off: its items may be on the server.
		{"awaiting restart, switch off since", restartOrder{PurchaseStatus: open, Units: 1, Attempt: attempt(repository.AttemptAwaitingRestart, "")}, restartStatePlaced, ""},
		{"buyer asked", restartOrder{PurchaseStatus: open, Units: 1, On: true, Attempt: attempt(repository.AttemptVerificationRequired, "")}, restartStateAwaitingConfirmation, ""},
		{"attempt fulfilled, purchase still open", restartOrder{PurchaseStatus: open, Units: 1, On: true, Attempt: attempt(repository.AttemptFulfilled, "")}, restartStateAwaitingConfirmation, ""},
		{"review", restartOrder{PurchaseStatus: open, Units: 1, On: true, Attempt: attempt(repository.AttemptFailedReview, "")}, restartStateReview, ""},
		{"review, switch off since", restartOrder{PurchaseStatus: open, Units: 1, Attempt: attempt(repository.AttemptFailedReview, "")}, restartStateReview, ""},
		{"reviewed: not spawned", restartOrder{PurchaseStatus: open, Units: 1, On: true, Attempt: attempt(repository.AttemptFailedReview, repository.ReviewNotSpawned)}, restartStateStaff, "REVIEWED_NOT_SPAWNED"},
		{"reviewed: spawned", restartOrder{PurchaseStatus: open, Units: 1, On: true, Attempt: attempt(repository.AttemptFailedReview, repository.ReviewSpawned)}, restartStateStaff, "REVIEWED_SPAWNED"},
		{"abandoned: queued again", restartOrder{PurchaseStatus: open, Units: 1, On: true, Attempt: attempt(repository.AttemptAbandoned, "")}, restartStateQueued, ""},
		{"unstaged: waits for a position again", restartOrder{PurchaseStatus: open, Units: 1, On: true, Attempt: attempt(repository.AttemptUnstaged, ""), Note: repository.CartNotePositionStale}, restartStateWaitingForPosition, "POSITION_STALE"},
		{"fulfilled by staff", restartOrder{PurchaseStatus: repository.ShopStatusFulfilled, Units: 1}, restartStateDelivered, ""},
		{"fulfilled on the buyer's answer", restartOrder{PurchaseStatus: repository.ShopStatusFulfilled, Units: 1, On: true, Attempt: attempt(repository.AttemptFulfilled, "")}, restartStateDelivered, ""},
		{"refunded", restartOrder{PurchaseStatus: repository.ShopStatusRefunded, Units: 1, On: true, Note: repository.CartNoteNoPosition}, restartStateCancelled, ""},
		{"refunded after review", restartOrder{PurchaseStatus: repository.ShopStatusRefunded, Units: 1, On: true, Attempt: attempt(repository.AttemptFailedReview, repository.ReviewNotSpawned)}, restartStateCancelled, ""},
		{"cancelled", restartOrder{PurchaseStatus: repository.ShopStatusCancelled, Units: 1, On: true}, restartStateCancelled, ""},
	}
	for _, tc := range cases {
		state, reason := restartDeliveryState(tc.o)
		if state != tc.state || reason != tc.reason {
			t.Errorf("%s: %s %q, want %s %q", tc.name, state, reason, tc.state, tc.reason)
		}
	}
	// DELIVERED is never derived from an attempt: for every attempt state, an open purchase is not delivered.
	for _, st := range []string{repository.AttemptPlanCreated, repository.AttemptFilePrepared, repository.AttemptFileStaged, repository.AttemptAwaitingRestart,
		repository.AttemptRestartObserved, repository.AttemptUnstageRequired, repository.AttemptVerificationRequired, repository.AttemptFulfilled,
		repository.AttemptAbandoned, repository.AttemptUnstaged, repository.AttemptFailedReview} {
		for _, res := range []string{"", repository.ReviewNotSpawned, repository.ReviewSpawned} {
			if state, _ := restartDeliveryState(restartOrder{PurchaseStatus: open, Units: 1, On: true, Attempt: attempt(st, res)}); state == restartStateDelivered {
				t.Errorf("an open purchase with an attempt in %s is shown as delivered", st)
			}
		}
	}
}

func TestCartRestartOnNeedsEverySwitch(t *testing.T) {
	paused := time.Now()
	all := repository.ShopAutoDeliverySettings{Enabled: true, ConstructionRestart: true}
	if !cartRestartOn(true, all, config.ShopAutoDeliveryEnabled) {
		t.Fatal("every switch on is not on")
	}
	noSwitch, noInstallation, isPaused := all, all, all
	noSwitch.ConstructionRestart = false
	noInstallation.Enabled = false
	isPaused.PausedAt = &paused
	for name, on := range map[string]bool{
		"the feature flag is off":       cartRestartOn(false, all, config.ShopAutoDeliveryEnabled),
		"the department switch is off":  cartRestartOn(true, noSwitch, config.ShopAutoDeliveryEnabled),
		"the installation is off":       cartRestartOn(true, noInstallation, config.ShopAutoDeliveryEnabled),
		"the installation is paused":    cartRestartOn(true, isPaused, config.ShopAutoDeliveryEnabled),
		"the worker only reports":       cartRestartOn(true, all, config.ShopAutoDeliveryReport),
		"the worker is off":             cartRestartOn(true, all, "off"),
		"nothing was ever switched on":  cartRestartOn(true, repository.ShopAutoDeliverySettings{}, "off"),
		"the worker mode is not a mode": cartRestartOn(true, all, ""),
	} {
		if on {
			t.Errorf("restart delivery is on although %s", name)
		}
	}
}

func TestConstructionDeliveryJSON(t *testing.T) {
	now := time.Date(2026, 10, 1, 15, 40, 0, 0, time.UTC)
	next := time.Date(2026, 10, 1, 16, 0, 0, 0, time.UTC)
	js := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	off := cartRestart{WorkerMode: "off", Forecast: restartwindow.Forecast{Known: true, Next: next}}
	if got, want := js(constructionDelivery(off, now, nil)), `{"mode":"STAFF","maxUnits":10,"nextRestartAt":null,"orderBy":null,"positionFreshMinutes":20,"preferences":[],"purchasePosition":null}`; got != want {
		t.Errorf("staff mode: %s", got)
	}
	on := cartRestart{On: true, WorkerMode: "enabled", Settings: repository.ShopAutoDeliverySettings{Enabled: true, ConstructionRestart: true}, Forecast: restartwindow.Forecast{Known: true, Next: next}}
	if got, want := js(constructionDelivery(on, now, nil)), `{"mode":"RESTART","maxUnits":10,"nextRestartAt":"2026-10-01T16:00:00Z","orderBy":"2026-10-01T15:54:00Z","positionFreshMinutes":20,"preferences":["PURCHASE_POSITION","LOGOUT_POSITION"],"purchasePosition":null}`; got != want {
		t.Errorf("restart mode: %s", got)
	}
	// Past the end of the window there is no "order by" for this restart any more.
	if got, want := js(constructionDelivery(on, now.Add(15*time.Minute), nil)), `{"mode":"RESTART","maxUnits":10,"nextRestartAt":"2026-10-01T16:00:00Z","orderBy":null,"positionFreshMinutes":20,"preferences":["PURCHASE_POSITION","LOGOUT_POSITION"],"purchasePosition":null}`; got != want {
		t.Errorf("window closed: %s", got)
	}
	unknown := on
	unknown.Forecast = restartwindow.Forecast{}
	if got, want := js(constructionDelivery(unknown, now, nil)), `{"mode":"RESTART","maxUnits":10,"nextRestartAt":null,"orderBy":null,"positionFreshMinutes":20,"preferences":["PURCHASE_POSITION","LOGOUT_POSITION"],"purchasePosition":null}`; got != want {
		t.Errorf("restart unknown: %s", got)
	}
	if got, want := js(constructionDeliveryAdmin(on)), `{"restartDelivery":true,"workerMode":"enabled","installationEnabled":true,"paused":false,"pauseReason":null,"nextRestartAt":"2026-10-01T16:00:00Z","maxUnits":10}`; got != want {
		t.Errorf("admin: %s", got)
	}
	paused := cartRestart{WorkerMode: "report", Settings: repository.ShopAutoDeliverySettings{PausedAt: &now, PausedReason: "the file on the server is not the one the ledger expects"}}
	if got, want := js(constructionDeliveryAdmin(paused)), `{"restartDelivery":false,"workerMode":"report","installationEnabled":false,"paused":true,"pauseReason":"the file on the server is not the one the ledger expects","nextRestartAt":null,"maxUnits":10}`; got != want {
		t.Errorf("admin paused: %s", got)
	}
	// The order's block: the restart time is given only while the order waits for a restart.
	for state, o := range map[string]restartOrder{
		`{"state":"QUEUED","nextRestartAt":"2026-10-01T16:00:00Z","reason":null,"preference":"LOGOUT_POSITION","positionSource":null}`:                                       {PurchaseStatus: repository.ShopStatusPendingFulfillment, Units: 2, On: true},
		`{"state":"WAITING_FOR_POSITION","nextRestartAt":"2026-10-01T16:00:00Z","reason":"NO_POSITION","preference":"LOGOUT_POSITION","positionSource":null}`:                {PurchaseStatus: repository.ShopStatusPendingFulfillment, Units: 2, On: true, Note: repository.CartNoteNoPosition, Preference: repository.DeliveryPreferenceLogout},
		`{"state":"WAITING_FOR_POSITION","nextRestartAt":"2026-10-01T16:00:00Z","reason":"LOGOUT_POSITION_UNVERIFIED","preference":"LOGOUT_POSITION","positionSource":null}`: {PurchaseStatus: repository.ShopStatusPendingFulfillment, Units: 2, On: true, Note: repository.CartNoteLogoutUnverified, Preference: repository.DeliveryPreferenceLogout},
		`{"state":"DELIVERED","nextRestartAt":null,"reason":null,"preference":"LOGOUT_POSITION","positionSource":null}`:                                                      {PurchaseStatus: repository.ShopStatusFulfilled, Units: 2, On: true},
		`{"state":"STAFF","nextRestartAt":null,"reason":"OVER_MAX_UNITS","preference":"LOGOUT_POSITION","positionSource":null}`:                                              {PurchaseStatus: repository.ShopStatusPendingFulfillment, Units: 12, On: true},
		`{"state":"PLACED","nextRestartAt":"2026-10-01T16:00:00Z","reason":null,"preference":"LOGOUT_POSITION","positionSource":"LOGOUT"}`: {PurchaseStatus: repository.ShopStatusPendingFulfillment, Units: 2, On: true,
			Preference: repository.DeliveryPreferenceLogout, PositionSource: repository.PositionSourceLogout, Attempt: &repository.ShopRestartAttempt{State: repository.AttemptFileStaged}},
		// An attempt proven to have spawned nothing leaves the order unplanned: no source.
		`{"state":"QUEUED","nextRestartAt":"2026-10-01T16:00:00Z","reason":null,"preference":"LOGOUT_POSITION","positionSource":null}` + " ": {PurchaseStatus: repository.ShopStatusPendingFulfillment, Units: 2, On: true,
			Preference: repository.DeliveryPreferenceLogout, PositionSource: repository.PositionSourceLastSeen, Attempt: &repository.ShopRestartAttempt{State: repository.AttemptUnstaged}},
		`{"state":"QUEUED","nextRestartAt":"2026-10-01T16:00:00Z","reason":null,"preference":"PURCHASE_POSITION","positionSource":null,"position":{"x":1200.5,"z":3400.25,"observedAt":"2026-10-01T15:30:00Z"}}`: {PurchaseStatus: repository.ShopStatusPendingFulfillment, Units: 2, On: true,
			Preference: repository.DeliveryPreferencePurchase, Purchase: &repository.ShopPurchasePosition{X: 1200.5, Z: 3400.25, AltitudeY: 88.1, ObservedAt: now.Add(-10 * time.Minute), SourceFile: "a.ADM", SourceOffset: 7}},
		`{"state":"AWAITING_CONFIRMATION","nextRestartAt":null,"reason":null,"preference":"PURCHASE_POSITION","positionSource":"PURCHASE","position":{"x":1200.5,"z":3400.25,"observedAt":"2026-10-01T15:30:00Z"}}`: {PurchaseStatus: repository.ShopStatusPendingFulfillment, Units: 2, On: true,
			Preference: repository.DeliveryPreferencePurchase, PositionSource: repository.PositionSourcePurchase, Attempt: &repository.ShopRestartAttempt{State: repository.AttemptVerificationRequired},
			Purchase: &repository.ShopPurchasePosition{X: 1200.5, Z: 3400.25, AltitudeY: 88.1, ObservedAt: now.Add(-10 * time.Minute), SourceFile: "a.ADM", SourceOffset: 7}},
		// Ordered with PURCHASE_POSITION while staff delivered everything: it stays with staff.
		`{"state":"STAFF","nextRestartAt":null,"reason":"PURCHASE_POSITION_NOT_RECORDED","preference":"PURCHASE_POSITION","positionSource":null}`: {PurchaseStatus: repository.ShopStatusPendingFulfillment, Units: 2, On: true, Preference: repository.DeliveryPreferencePurchase},
		`{"state":"STAFF","nextRestartAt":null,"reason":null,"preference":"PURCHASE_POSITION","positionSource":null}`:                             {PurchaseStatus: repository.ShopStatusPendingFulfillment, Units: 2, Preference: repository.DeliveryPreferencePurchase},
	} {
		state = strings.TrimSpace(state)
		if got := js(restartDelivery(o, on)); got != state {
			t.Errorf("order: %s, want %s", got, state)
		}
	}
	// An ordinary purchase has no restartDelivery key at all.
	if got := js(purchaseDTO(repository.ShopPurchase{ID: 1})); len(got) == 0 || containsKey(got, "restartDelivery") {
		t.Errorf("an ordinary purchase carries restartDelivery: %s", got)
	}
	if quoteDeliveryMode(on, 10) != restartModeRestart || quoteDeliveryMode(on, 11) != restartModeStaff || quoteDeliveryMode(on, 0) != restartModeStaff || quoteDeliveryMode(off, 1) != restartModeStaff {
		t.Error("quote delivery mode")
	}
}

func containsKey(js, key string) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(js), &m) != nil {
		return true
	}
	_, ok := m[key]
	return ok
}
