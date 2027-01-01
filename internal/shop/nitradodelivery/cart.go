package nitradodelivery

import (
	"errors"
	"fmt"
	"math"

	"github.com/yourname/dayz-killfeed/internal/dayzmap"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// A cart order (a shop department's order of several products, docs/SHOP_CONSTRUCTION_DELIVERY.md)
// is staged as ONE attempt with one line per class. Everything else about the attempt is the
// ordinary attempt: one position, one attempt id, one marker, the same file.

// Line is one class of a cart attempt and how many units of it are staged.
type Line struct {
	ClassName string
	Quantity  int
}

// MaxCartLines is the most lines one cart attempt can have: every line holds at least one unit.
const MaxCartLines = MaxUnitsPerOrder

var (
	ErrNotCartOrder = errors.New("only a department pickup order can be planned as a cart")
	ErrInvalidLines = errors.New("the cart lines are missing, repeated or do not match the order")
)

// CartLines turns an order's item snapshot into attempt lines, in the order's own line order (the
// item rows are loaded by id). Two rows of the same class are one line. It reports ok=false when a
// row carries no valid class, so such an order is never planned.
func CartLines(items []repository.ShopPurchaseItem) (lines []Line, ok bool) {
	at := map[string]int{}
	for _, it := range items {
		if it.ClassName == nil || ValidateClassName(*it.ClassName) != nil || it.Quantity < 1 {
			return nil, false
		}
		if i, seen := at[*it.ClassName]; seen {
			lines[i].Quantity += it.Quantity
			continue
		}
		at[*it.ClassName] = len(lines)
		lines = append(lines, Line{ClassName: *it.ClassName, Quantity: it.Quantity})
	}
	return lines, len(lines) > 0
}

// TotalUnits is the number of objects the lines stage (without a marker).
func TotalUnits(lines []Line) int {
	n := 0
	for _, l := range lines {
		n += l.Quantity
	}
	return n
}

// ValidateLines checks what a ledger row may hold: 1..MaxCartLines lines, each a valid class that is
// not repeated, each 1..MaxUnitsPerOrder units, at most MaxUnitsPerOrder units together.
func ValidateLines(lines []Line) error {
	if len(lines) < 1 || len(lines) > MaxCartLines {
		return ErrInvalidLines
	}
	seen := map[string]bool{}
	for _, l := range lines {
		if err := ValidateClassName(l.ClassName); err != nil {
			return err
		}
		if seen[l.ClassName] {
			return ErrInvalidLines
		}
		seen[l.ClassName] = true
		if l.Quantity < 1 || l.Quantity > MaxUnitsPerOrder {
			return ErrInvalidQuantity
		}
	}
	if TotalUnits(lines) > MaxUnitsPerOrder {
		return ErrInvalidQuantity
	}
	return nil
}

// LineEntries are the spawner objects a cart attempt stages: one per unit of every line, all at the
// attempt's single position, each tagged "<attempt id>:l<line>:u<unit>". Every tag starts with the
// attempt id and a colon, so the entries are staged, found and removed together like an ordinary
// attempt's, and no two units share a tag.
func LineEntries(attemptID string, lines []Line, pos [3]float64) []SpawnerObject {
	out := make([]SpawnerObject, 0, TotalUnits(lines))
	for i, l := range lines {
		for u := 0; u < l.Quantity; u++ {
			out = append(out, SpawnerObject{Name: l.ClassName, Pos: pos, Scale: 1, CustomString: fmt.Sprintf("%s:l%d:u%d", attemptID, i+1, u+1)})
		}
	}
	return out
}

// CartPlanInput is everything needed to plan a cart order. The position is not the order's: a cart
// order has none. It is the buyer's position the worker read from the server's own log right before
// planning (X, Z and the altitude Y).
type CartPlanInput struct {
	OrganizationID, InstallationID int64
	Binding                        Binding
	Delivery                       repository.ShopDelivery
	// ApprovedClassNames is the department's fixed allowlist: a class outside it is never planned.
	ApprovedClassNames []string
	X, Z, AltitudeY    float64
	Attempt            int
}

// NewCartPlan validates every input and returns the immutable plan of a cart order. The checks are
// NewPlan's - tenant, Nitrado service identity, open delivery, supported map, a position on that
// map, a real altitude, approved classes, at most MaxUnitsPerOrder units - with two differences:
// the delivery is a pickup order (it has no coordinates of its own) and it may have several lines.
func NewCartPlan(in CartPlanInput) (Plan, error) {
	d, b := in.Delivery, in.Binding
	if d.OrganizationID != in.OrganizationID || d.InstallationID != in.InstallationID ||
		b.OrganizationID != in.OrganizationID || b.InstallationID != in.InstallationID {
		return Plan{}, ErrWrongTenant
	}
	if !serviceIDRe.MatchString(b.NitradoServiceID) {
		return Plan{}, ErrInvalidServiceID
	}
	if d.GameServerID == nil || *d.GameServerID != b.GameServerID || b.GameServerID <= 0 {
		return Plan{}, ErrServiceMismatch
	}
	if d.Policy != repository.DeliveryPolicyManualPickup {
		return Plan{}, ErrNotCartOrder
	}
	if d.Status != repository.DeliveryStatusManualReady || d.PurchaseStatus != repository.ShopStatusPendingFulfillment {
		return Plan{}, ErrNotDeliverable
	}
	m, ok := dayzmap.Lookup(b.MapKey)
	if !ok {
		return Plan{}, ErrUnsupportedMap
	}
	for _, f := range []float64{in.X, in.Z} {
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return Plan{}, ErrInvalidCoordinates
		}
	}
	if !m.Contains(in.X, in.Z) {
		return Plan{}, ErrInvalidCoordinates
	}
	if math.IsNaN(in.AltitudeY) || math.IsInf(in.AltitudeY, 0) || in.AltitudeY < MinAltitude || in.AltitudeY > MaxAltitude {
		return Plan{}, ErrAltitudeRequired
	}
	lines, ok := CartLines(d.Items)
	if !ok {
		return Plan{}, ErrInvalidClassName
	}
	if err := ValidateLines(lines); err != nil {
		return Plan{}, err
	}
	approved := map[string]bool{}
	for _, c := range in.ApprovedClassNames {
		approved[c] = true
	}
	for _, l := range lines {
		if !approved[l.ClassName] {
			return Plan{}, ErrClassNameNotApproved
		}
	}
	if in.Attempt < 1 {
		return Plan{}, ErrInvalidAttempt
	}
	return Plan{deliveryID: d.ID, purchaseID: d.PurchaseID, organizationID: d.OrganizationID, installationID: d.InstallationID,
		gameServerID: b.GameServerID, serviceID: b.NitradoServiceID, mapKey: m.Key, items: append([]repository.ShopPurchaseItem(nil), d.Items...),
		quantity: TotalUnits(lines), x: in.X, y: in.AltitudeY, z: in.Z, className: lines[0].ClassName, attempt: in.Attempt, lines: lines}, nil
}

// Lines returns a copy of a cart plan's lines (nil for an ordinary plan).
func (p Plan) Lines() []Line { return append([]Line(nil), p.lines...) }
