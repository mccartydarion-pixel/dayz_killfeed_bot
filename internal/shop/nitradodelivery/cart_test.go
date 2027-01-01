package nitradodelivery

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

func class(s string) *string { return &s }

var cartApproved = []string{"NailBox", "Hammer", "Shovel"}

// cartFixture is a valid, open department pickup order of two lines and the buyer's logged position.
func cartFixture() CartPlanInput {
	return CartPlanInput{
		OrganizationID: 1, InstallationID: 2,
		Binding: Binding{OrganizationID: 1, InstallationID: 2, GameServerID: 7, NitradoServiceID: "1234567", MapKey: "chernarusplus"},
		Delivery: repository.ShopDelivery{ID: 42, PurchaseID: 99, OrganizationID: 1, InstallationID: 2, GameServerID: i64(7), PlayerID: 5,
			DeliveryType: "MANUAL", Policy: repository.DeliveryPolicyManualPickup, Status: repository.DeliveryStatusManualReady,
			PurchaseStatus: repository.ShopStatusPendingFulfillment,
			Items: []repository.ShopPurchaseItem{
				{ProductName: "Box of Nails", UnitPricePoints: 750, Quantity: 2, LineTotalPoints: 1500, ClassName: class("NailBox")},
				{ProductName: "Hammer", UnitPricePoints: 350, Quantity: 1, LineTotalPoints: 350, ClassName: class("Hammer")}}},
		ApprovedClassNames: cartApproved, X: 7500.25, Z: 8300.5, AltitudeY: 214.5, Attempt: 1,
	}
}

// An ordinary plan is exactly what it was before cart plans existed: its fingerprint is the hash of
// the same thirteen facts in the same order, and its entries are one per unit tagged ":u<n>".
func TestOrdinaryPlanIsUnchangedByCartPlans(t *testing.T) {
	p := mustPlan(t, fixture())
	h := sha256.Sum256([]byte("42|99|1|2|7|1234567|chernarusplus|2|7500.25|214.5|8300.5|M4A1|1"))
	if got := p.Fingerprint(); got != hex.EncodeToString(h[:]) {
		t.Fatalf("the fingerprint of an ordinary plan changed: %s", got)
	}
	if len(p.Lines()) != 0 {
		t.Fatalf("an ordinary plan has lines: %v", p.Lines())
	}
	want := `{
  "Objects": [
    {
      "name": "M4A1",
      "pos": [
        7500.25,
        214.5,
        8300.5
      ],
      "ypr": [
        0,
        0,
        0
      ],
      "scale": 1,
      "enableCEPersistency": false,
      "customString": "champion:d42:a1:u1"
    },
    {
      "name": "M4A1",
      "pos": [
        7500.25,
        214.5,
        8300.5
      ],
      "ypr": [
        0,
        0,
        0
      ],
      "scale": 1,
      "enableCEPersistency": false,
      "customString": "champion:d42:a1:u2"
    }
  ]
}
`
	if got := string(SpawnerFile{Objects: p.Entries()}.Render()); got != want {
		t.Fatalf("the rendered file of an ordinary plan changed:\n%s", got)
	}
	if !reflect.DeepEqual(p.Entries(), AttemptEntries("champion:d42:a1", "M4A1", 2, [3]float64{7500.25, 214.5, 8300.5})) {
		t.Fatal("Plan.Entries no longer equals AttemptEntries for an ordinary plan")
	}
}

func TestCartPlanStagesEveryLineAtOnePosition(t *testing.T) {
	p, err := NewCartPlan(cartFixture())
	if err != nil {
		t.Fatal(err)
	}
	if p.AttemptID() != "champion:d42:a1" || p.Quantity() != 3 || p.ClassName() != "NailBox" || p.MapKey() != "chernarusplus" ||
		p.Position() != [3]float64{7500.25, 214.5, 8300.5} || p.ArtifactPath() != ArtifactRelPath {
		t.Fatalf("plan: %+v", p)
	}
	if !reflect.DeepEqual(p.Lines(), []Line{{"NailBox", 2}, {"Hammer", 1}}) {
		t.Fatalf("lines: %v", p.Lines())
	}
	entries := p.Entries()
	if len(entries) != 3 {
		t.Fatalf("%d entries", len(entries))
	}
	wantTags := []string{"champion:d42:a1:l1:u1", "champion:d42:a1:l1:u2", "champion:d42:a1:l2:u1"}
	wantNames := []string{"NailBox", "NailBox", "Hammer"}
	seen := map[string]bool{}
	for i, o := range entries {
		if o.CustomString != wantTags[i] || o.Name != wantNames[i] || o.Pos != p.Position() || o.Scale != 1 || o.EnableCEPersistency || o.Ypr != [3]float64{} {
			t.Fatalf("entry %d: %+v", i, o)
		}
		if seen[o.CustomString] || !belongsTo(o, p.AttemptID()) || belongsTo(o, "champion:d42:a11") || belongsTo(o, "champion:d4:a1") {
			t.Fatalf("entry %d has a tag that is repeated or does not belong to exactly this attempt: %q", i, o.CustomString)
		}
		seen[o.CustomString] = true
	}
	if !reflect.DeepEqual(entries, LineEntries(p.AttemptID(), p.Lines(), p.Position())) {
		t.Fatal("Plan.Entries does not equal LineEntries")
	}
	// Staging and unstaging work on the whole attempt, marker included, and leave other attempts alone.
	other := AttemptEntries("champion:d7:a1", "BandageDressing", 1, [3]float64{1, 2, 3})
	staged, err := Stage(SpawnerFile{Objects: other}, p)
	if err != nil || len(staged.Objects) != 4 {
		t.Fatalf("stage: %v %d", err, len(staged.Objects))
	}
	staged.Objects = append(staged.Objects, MarkerEntry(p.AttemptID(), "StaticObj_Roadblock_Wood_Small", p.Position()))
	if again, _ := Stage(staged, p); len(again.Objects) != 4 {
		t.Fatalf("staging again is not idempotent: %d objects", len(again.Objects))
	}
	if left := Unstage(staged, p.AttemptID()); !reflect.DeepEqual(left.Objects, other) {
		t.Fatalf("unstage left %+v", left.Objects)
	}
	if _, err := ParseSpawnerFile(SpawnerFile{Objects: entries}.Render()); err != nil {
		t.Fatalf("the rendered cart file does not parse as a Champion file: %v", err)
	}
}

// The file and the fingerprint of a cart attempt are a function of its facts only: the same order at
// the same position always gives the same bytes, whatever order the entries were appended in, and
// any change to a line, a quantity, the line order or the position changes the fingerprint.
func TestCartRenderAndFingerprintAreDeterministic(t *testing.T) {
	base, err := NewCartPlan(cartFixture())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		p, err := NewCartPlan(cartFixture())
		if err != nil {
			t.Fatal(err)
		}
		if p.Fingerprint() != base.Fingerprint() || string(SpawnerFile{Objects: p.Entries()}.Render()) != string(SpawnerFile{Objects: base.Entries()}.Render()) {
			t.Fatal("the same cart gave a different fingerprint or file")
		}
	}
	entries := base.Entries()
	reversed := make([]SpawnerObject, 0, len(entries))
	for i := len(entries) - 1; i >= 0; i-- {
		reversed = append(reversed, entries[i])
	}
	if string(SpawnerFile{Objects: reversed}.Render()) != string(SpawnerFile{Objects: entries}.Render()) {
		t.Fatal("the rendered file depends on the order entries were appended in")
	}
	if len(base.Fingerprint()) != 64 || strings.Trim(base.Fingerprint(), "0123456789abcdef") != "" {
		t.Fatalf("fingerprint %q", base.Fingerprint())
	}
	changes := map[string]func(in *CartPlanInput){
		"a quantity": func(in *CartPlanInput) { in.Delivery.Items[0].Quantity = 3 },
		"a class":    func(in *CartPlanInput) { in.Delivery.Items[1].ClassName = class("Shovel") },
		"the line order": func(in *CartPlanInput) {
			in.Delivery.Items[0], in.Delivery.Items[1] = in.Delivery.Items[1], in.Delivery.Items[0]
		},
		"a third line": func(in *CartPlanInput) {
			in.Delivery.Items = append(in.Delivery.Items, repository.ShopPurchaseItem{Quantity: 1, ClassName: class("Shovel")})
		},
		"x":                 func(in *CartPlanInput) { in.X += 0.1 },
		"z":                 func(in *CartPlanInput) { in.Z += 0.1 },
		"the altitude":      func(in *CartPlanInput) { in.AltitudeY += 0.1 },
		"the attempt":       func(in *CartPlanInput) { in.Attempt = 2 },
		"the delivery":      func(in *CartPlanInput) { in.Delivery.ID = 43 },
		"units moved along": func(in *CartPlanInput) { in.Delivery.Items[0].Quantity, in.Delivery.Items[1].Quantity = 1, 2 },
	}
	seen := map[string]string{base.Fingerprint(): "the original"}
	for name, change := range changes {
		in := cartFixture()
		change(&in)
		p, err := NewCartPlan(in)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if other, dup := seen[p.Fingerprint()]; dup {
			t.Errorf("changing %s gives the fingerprint of %s", name, other)
		}
		seen[p.Fingerprint()] = name
	}
	// A cart of one line is still a cart: its fingerprint is not the ordinary plan's of the same facts.
	single := cartFixture()
	single.Delivery.Items = single.Delivery.Items[:1]
	p, err := NewCartPlan(single)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256([]byte("42|99|1|2|7|1234567|chernarusplus|2|7500.25|214.5|8300.5|NailBox|1"))
	if p.Fingerprint() == hex.EncodeToString(h[:]) || p.Entries()[0].CustomString != "champion:d42:a1:l1:u1" {
		t.Fatal("a one-line cart is indistinguishable from an ordinary plan")
	}
}

func TestCartPlanRejections(t *testing.T) {
	cases := map[string]struct {
		change func(in *CartPlanInput)
		want   error
	}{
		"another organization":      {func(in *CartPlanInput) { in.Delivery.OrganizationID = 9 }, ErrWrongTenant},
		"another installation":      {func(in *CartPlanInput) { in.Binding.InstallationID = 9 }, ErrWrongTenant},
		"a service id with a path":  {func(in *CartPlanInput) { in.Binding.NitradoServiceID = "12/34" }, ErrInvalidServiceID},
		"another game server":       {func(in *CartPlanInput) { in.Delivery.GameServerID = i64(8) }, ErrServiceMismatch},
		"no game server":            {func(in *CartPlanInput) { in.Delivery.GameServerID = nil }, ErrServiceMismatch},
		"a coordinate delivery":     {func(in *CartPlanInput) { in.Delivery.Policy = repository.DeliveryPolicyManualCoordinate }, ErrNotCartOrder},
		"a refunded order":          {func(in *CartPlanInput) { in.Delivery.PurchaseStatus = repository.ShopStatusRefunded }, ErrNotDeliverable},
		"a cancelled delivery":      {func(in *CartPlanInput) { in.Delivery.Status = repository.DeliveryStatusCancelled }, ErrNotDeliverable},
		"a fulfilled delivery":      {func(in *CartPlanInput) { in.Delivery.Status = repository.DeliveryStatusFulfilled }, ErrNotDeliverable},
		"an unknown map":            {func(in *CartPlanInput) { in.Binding.MapKey = "atlantis" }, ErrUnsupportedMap},
		"no map":                    {func(in *CartPlanInput) { in.Binding.MapKey = "" }, ErrUnsupportedMap},
		"x off the map":             {func(in *CartPlanInput) { in.X = 99999 }, ErrInvalidCoordinates},
		"z below the map":           {func(in *CartPlanInput) { in.Z = -1 }, ErrInvalidCoordinates},
		"x not a number":            {func(in *CartPlanInput) { in.X = math.NaN() }, ErrInvalidCoordinates},
		"altitude not a number":     {func(in *CartPlanInput) { in.AltitudeY = math.NaN() }, ErrAltitudeRequired},
		"altitude infinite":         {func(in *CartPlanInput) { in.AltitudeY = math.Inf(1) }, ErrAltitudeRequired},
		"altitude too high":         {func(in *CartPlanInput) { in.AltitudeY = MaxAltitude + 1 }, ErrAltitudeRequired},
		"altitude too low":          {func(in *CartPlanInput) { in.AltitudeY = MinAltitude - 1 }, ErrAltitudeRequired},
		"no items":                  {func(in *CartPlanInput) { in.Delivery.Items = nil }, ErrInvalidClassName},
		"a line without a class":    {func(in *CartPlanInput) { in.Delivery.Items[1].ClassName = nil }, ErrInvalidClassName},
		"a model path as the class": {func(in *CartPlanInput) { in.Delivery.Items[1].ClassName = class("dz/structures/x.p3d") }, ErrInvalidClassName},
		"a class not in the list":   {func(in *CartPlanInput) { in.Delivery.Items[1].ClassName = class("M4A1") }, ErrClassNameNotApproved},
		"no approved classes":       {func(in *CartPlanInput) { in.ApprovedClassNames = nil }, ErrClassNameNotApproved},
		"eleven units":              {func(in *CartPlanInput) { in.Delivery.Items[0].Quantity = 10 }, ErrInvalidQuantity},
		"eleven units in one line":  {func(in *CartPlanInput) { in.Delivery.Items = in.Delivery.Items[:1]; in.Delivery.Items[0].Quantity = 11 }, ErrInvalidQuantity},
		"a line of zero units":      {func(in *CartPlanInput) { in.Delivery.Items[0].Quantity = 0 }, ErrInvalidClassName},
		"attempt zero":              {func(in *CartPlanInput) { in.Attempt = 0 }, ErrInvalidAttempt},
	}
	for name, tc := range cases {
		in := cartFixture()
		tc.change(&in)
		if _, err := NewCartPlan(in); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	// Ten units over three lines is the most one order holds.
	in := cartFixture()
	in.Delivery.Items = []repository.ShopPurchaseItem{{Quantity: 4, ClassName: class("NailBox")}, {Quantity: 3, ClassName: class("Hammer")}, {Quantity: 3, ClassName: class("Shovel")}}
	p, err := NewCartPlan(in)
	if err != nil || p.Quantity() != MaxUnitsPerOrder || len(p.Entries()) != MaxUnitsPerOrder {
		t.Fatalf("ten units: %v %+v", err, p)
	}
	// An ordinary coordinate delivery still cannot be planned with several lines.
	ordinary := fixture()
	ordinary.Delivery.Items = append(ordinary.Delivery.Items, ordinary.Delivery.Items[0])
	if _, err := NewPlan(ordinary); !errors.Is(err, ErrInvalidQuantity) {
		t.Fatalf("an ordinary delivery of two lines: %v", err)
	}
	// And a pickup delivery cannot be planned as an ordinary one.
	pickup := fixture()
	pickup.Delivery.Policy = repository.DeliveryPolicyManualPickup
	if _, err := NewPlan(pickup); !errors.Is(err, ErrNotCoordinate) {
		t.Fatalf("a pickup delivery through NewPlan: %v", err)
	}
}

func TestCartLines(t *testing.T) {
	// Two rows of the same class are one line; the order of first appearance is kept.
	lines, ok := CartLines([]repository.ShopPurchaseItem{{Quantity: 1, ClassName: class("Hammer")}, {Quantity: 2, ClassName: class("NailBox")}, {Quantity: 3, ClassName: class("Hammer")}})
	if !ok || !reflect.DeepEqual(lines, []Line{{"Hammer", 4}, {"NailBox", 2}}) || TotalUnits(lines) != 6 {
		t.Fatalf("%v %v", lines, ok)
	}
	if _, ok := CartLines(nil); ok {
		t.Fatal("no items are lines")
	}
	for name, ls := range map[string][]Line{
		"none": nil, "a repeated class": {{"NailBox", 1}, {"NailBox", 1}}, "zero units": {{"NailBox", 0}}, "eleven lines": {
			{"A1", 1}, {"A2", 1}, {"A3", 1}, {"A4", 1}, {"A5", 1}, {"A6", 1}, {"A7", 1}, {"A8", 1}, {"A9", 1}, {"B1", 1}, {"B2", 1}},
		"eleven units": {{"NailBox", 6}, {"Hammer", 5}}, "a bad class": {{"Nail Box", 1}},
	} {
		if err := ValidateLines(ls); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if err := ValidateLines([]Line{{"NailBox", 9}, {"Hammer", 1}}); err != nil {
		t.Fatal(err)
	}
	// The largest order plus its marker fits the file many times over.
	if MaxUnitsPerOrder+1 > MaxStagedObjects {
		t.Fatal("one order does not fit the file")
	}
}
