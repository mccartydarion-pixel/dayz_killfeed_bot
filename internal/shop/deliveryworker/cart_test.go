package deliveryworker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/shop/missionwrite"
	nd "github.com/yourname/dayz-killfeed/internal/shop/nitradodelivery"
)

// Restart delivery of cart orders (cart.go), against the same fakes as the ordinary worker tests.
// The simulated server restarts every four hours: 20:00, 00:00, 04:00, 08:00 (bootA) - so the next
// restart is expected at 12:00 local and its staging window is 11:35 to 11:54.

const bootNoon = "DayZServer_PS4_x64_2026-10-01_12-00-00.ADM"

var cartClasses = []string{"NailBox", "Hammer", "Shovel", "WoodenPlank"}

// fakeCarts is what the store knows about cart orders: the queue, the buyers' logged positions, the
// stored restart facts and the notes the worker left.
type fakeCarts struct {
	queue     []repository.ShopCartCandidate
	positions map[int64]*repository.ShopCartPosition // by player id; absent = the server logged none
	facts     repository.ShopRestartFacts
	notes     map[int64]string
	noteLog   []string
	sources   map[int64]string // by delivery id: the kind of position the newest attempt was planned at
	ledger    *fakeLedger
	orders    *fakeDeliveries
	calls     struct{ candidates, positions, facts int }
	// ignoreRules makes CartCandidates return every queued order, as if the query's own conditions
	// had been bypassed: what the worker does then is the second line of defence.
	ignoreRules bool
}

func (s *fakeStore) CartCandidates(_ context.Context, _, _, _ int64, department string, maxUnits, _ int) ([]repository.ShopCartCandidate, error) {
	c := s.cart
	if c == nil {
		return nil, nil
	}
	c.calls.candidates++
	var out []repository.ShopCartCandidate
	for _, q := range c.queue {
		d := c.orders.byID[q.DeliveryID]
		open := d != nil && d.Status == repository.DeliveryStatusManualReady && d.PurchaseStatus == repository.ShopStatusPendingFulfillment
		taken := false
		for _, a := range c.ledger.attempts {
			if a.DeliveryID == q.DeliveryID && a.State != repository.AttemptAbandoned && a.State != repository.AttemptUnstaged {
				taken = true
			}
		}
		if !c.ignoreRules && (department != "construction" || !open || taken || q.Units > maxUnits) {
			continue
		}
		q.Note = c.notes[q.DeliveryID]
		if q.Preference == "" {
			q.Preference = repository.DeliveryPreferenceLogout
		}
		if !c.ignoreRules && q.Preference == repository.DeliveryPreferencePurchase && q.Purchase == nil {
			continue
		}
		out = append(out, q)
	}
	return out, nil
}

func (s *fakeStore) CartPosition(_ context.Context, _, playerID int64) (repository.ShopCartPosition, bool, error) {
	s.cart.calls.positions++
	if p := s.cart.positions[playerID]; p != nil {
		return *p, true, nil
	}
	return repository.ShopCartPosition{}, false, nil
}

func (s *fakeStore) RestartFacts(context.Context, int64, int64) (repository.ShopRestartFacts, error) {
	s.cart.calls.facts++
	return s.cart.facts, nil
}

func (s *fakeStore) NoteCartDelivery(_ context.Context, _, _, deliveryID int64, note string) error {
	s.cart.noteLog = append(s.cart.noteLog, note)
	if note == "" {
		delete(s.cart.notes, deliveryID)
	} else {
		s.cart.notes[deliveryID] = note
	}
	return nil
}

func (s *fakeStore) MarkCartPlanned(_ context.Context, _, _, deliveryID int64, source string) error {
	delete(s.cart.notes, deliveryID)
	if s.cart.sources == nil {
		s.cart.sources = map[int64]string{}
	}
	s.cart.sources[deliveryID] = source
	return nil
}

type cartLine struct {
	class string
	qty   int
}

// newCartWorld is a world whose installation has the department switch on, at 11:40 local: inside
// the staging window of the restart expected at 12:00.
func newCartWorld(t *testing.T, cfg Config) *world {
	cfg.CartDepartment, cfg.CartClasses = "construction", cartClasses
	wd := newWorld(t, cfg)
	wd.inst.ConstructionRestart = true
	wd.store.cart = &fakeCarts{positions: map[int64]*repository.ShopCartPosition{}, notes: map[int64]string{}, ledger: wd.ledger, orders: wd.orders,
		facts: repository.ShopRestartFacts{Boots: []time.Time{utc("2026-10-01 08:00:00"), utc("2026-10-01 04:00:00"), utc("2026-10-01 00:00:00"), utc("2026-09-30 20:00:00")}}}
	wd.at("2026-10-01 11:40:00")
	return wd
}

// cart adds an open cart order of the given lines for a buyer (player id = 70 + delivery id).
func (wd *world) cart(deliveryID int64, lines ...cartLine) {
	server := int64(1)
	d := &repository.ShopDelivery{ID: deliveryID, PurchaseID: deliveryID + 100, OrganizationID: 1, InstallationID: 11, GameServerID: &server,
		PlayerID: 70 + deliveryID, Policy: repository.DeliveryPolicyManualPickup, Status: repository.DeliveryStatusManualReady,
		PurchaseStatus: repository.ShopStatusPendingFulfillment}
	units := 0
	for _, l := range lines {
		class := l.class
		d.Items = append(d.Items, repository.ShopPurchaseItem{ProductName: l.class, Quantity: l.qty, ClassName: &class})
		units += l.qty
	}
	wd.orders.byID[deliveryID] = d
	wd.store.cart.queue = append(wd.store.cart.queue, repository.ShopCartCandidate{DeliveryID: deliveryID, PurchaseID: deliveryID + 100, PlayerID: 70 + deliveryID, Units: units})
}

// seen records the buyer's position as the server logged it, at the given local time.
func (wd *world) seen(deliveryID int64, x, z, y float64, local string, offset int64) *repository.ShopCartPosition {
	p := &repository.ShopCartPosition{X: x, Z: z, AltitudeY: y, ObservedAt: utc(local), SourceFile: bootA, SourceOffset: offset, EventType: "PLAYER_LIST",
		ActivityKnown: true, Connected: true}
	wd.store.cart.positions[70+deliveryID] = p
	return p
}

func (wd *world) untouched(what string) {
	wd.t.Helper()
	if len(wd.srv.writes)+len(wd.ledger.attempts)+len(wd.store.writes)+len(wd.store.paused)+len(wd.buyers.confirmations)+len(wd.buyers.tickets) != 0 {
		wd.t.Fatalf("%s: something was written: server=%d attempts=%d journal=%d paused=%v", what, len(wd.srv.writes), len(wd.ledger.attempts), len(wd.store.writes), wd.store.paused)
	}
}

// stagedCart runs a cart world up to one two-line order staged for the 12:00 restart.
func stagedCart(t *testing.T) *world {
	wd := newCartWorld(t, Config{Name: "t"})
	wd.cart(1, cartLine{"NailBox", 2}, cartLine{"Hammer", 1})
	wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001)
	if rep := wd.pass(); len(rep.Staged) != 1 || rep.Staged[0] != "champion:d1:a1" {
		t.Fatalf("not staged: %+v", rep)
	}
	return wd
}

func TestCartOrderIsStagedInsideTheWindowBesideTheBuyer(t *testing.T) {
	const marker = "StaticObj_Roadblock_Wood_Small"
	wd := newCartWorld(t, Config{Name: "t"})
	wd.inst.MarkerClass = marker
	wd.cart(1, cartLine{"NailBox", 2}, cartLine{"Hammer", 1})
	wd.store.cart.notes[1] = repository.CartNoteNoPosition // left by an earlier pass
	wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001)

	rep := wd.pass()
	if len(rep.Staged) != 1 || rep.Staged[0] != "champion:d1:a1" || rep.WriteOutcome != missionwrite.StatusWrittenVerified || rep.CartQueued != 1 || rep.CartSkipped != "" {
		t.Fatalf("stage pass: %+v", rep)
	}
	if rep.NextRestart == nil || !rep.NextRestart.Equal(utc("2026-10-01 12:00:00")) {
		t.Fatalf("next restart %v", rep.NextRestart)
	}
	a := wd.ledger.attempts["champion:d1:a1"]
	pos := [3]float64{4621.1, 319.6, 8397.2}
	lines := []nd.Line{{ClassName: "NailBox", Quantity: 2}, {ClassName: "Hammer", Quantity: 1}}
	want := nd.SpawnerFile{Objects: append(nd.LineEntries("champion:d1:a1", lines, pos), nd.MarkerEntry("champion:d1:a1", marker, pos))}.Render()
	if string(wd.srv.content) != string(want) {
		t.Fatalf("file:\n%s\nwant:\n%s", wd.srv.content, want)
	}
	if a.ClassName != "NailBox" || a.Quantity != 3 || len(a.Lines) != 2 || a.Lines[0] != (repository.ShopAttemptLine{ClassName: "NailBox", Quantity: 2}) ||
		a.Lines[1] != (repository.ShopAttemptLine{ClassName: "Hammer", Quantity: 1}) {
		t.Fatalf("attempt lines: %+v", a)
	}
	if a.PosX != 4621.1 || a.PosY != 319.6 || a.PosZ != 8397.2 || a.DropSourceFile != bootA || a.DropSourceOffset != 9001 ||
		a.FulfilmentMode != repository.ShopFulfilmentBuyer || a.ArtifactPath != repository.ShopAttemptCustomArtifactPath ||
		a.MarkerClass == nil || *a.MarkerClass != marker || *a.StagedBootFile != bootA || !a.StagedAt.Equal(wd.now) {
		t.Fatalf("attempt: %+v", a)
	}
	// Every object belongs to the attempt, no tag is used twice, and all of them are at one point.
	file, err := nd.ParseSpawnerFile(wd.srv.content)
	if err != nil || len(file.Objects) != 4 {
		t.Fatalf("file has %d objects (%v)", len(file.Objects), err)
	}
	tags, names := map[string]bool{}, map[string]int{}
	for _, o := range file.Objects {
		if !strings.HasPrefix(o.CustomString, "champion:d1:a1:") || tags[o.CustomString] {
			t.Fatalf("tag %q", o.CustomString)
		}
		tags[o.CustomString] = true
		names[o.Name]++
		if o.Name != marker && o.Pos != pos {
			t.Fatalf("an item is not at the buyer's position: %+v", o)
		}
	}
	if names["NailBox"] != 2 || names["Hammer"] != 1 || names[marker] != 1 {
		t.Fatalf("objects: %v", names)
	}
	if len(nd.Unstage(file, "champion:d1:a1").Objects) != 0 {
		t.Fatal("removing the attempt leaves something in the file")
	}
	// The note from the earlier pass is gone: the order's state is now the attempt's.
	if _, noted := wd.store.cart.notes[1]; noted {
		t.Fatalf("notes: %v", wd.store.cart.notes)
	}
	// The next pass finds the ledger and the file in agreement and waits: nothing is written twice.
	wd.at("2026-10-01 11:45:00")
	if rep := wd.pass(); rep.Paused != "" || rep.WriteOutcome != "" || wd.state("champion:d1:a1") != repository.AttemptAwaitingRestart || len(wd.srv.writes) != 1 {
		t.Fatalf("waiting pass: %+v", rep)
	}
}

func TestCartOrderIsNotStagedOutsideTheWindow(t *testing.T) {
	for _, local := range []string{"2026-10-01 08:30:00", "2026-10-01 11:34:59", "2026-10-01 11:54:00", "2026-10-01 11:59:00"} {
		wd := newCartWorld(t, Config{Name: "t"})
		wd.cart(1, cartLine{"NailBox", 1})
		wd.store.cart.notes[1] = repository.CartNoteRestartUnknown
		wd.seen(1, 4621.1, 8397.2, 319.6, local, 9001)
		wd.at(local)
		rep := wd.pass()
		if !strings.Contains(rep.CartSkipped, "outside the staging window") || rep.CartQueued != 1 || rep.Skipped != "nothing to do" || wd.srv.inspects != 0 {
			t.Fatalf("%s: %+v inspects=%d", local, rep, wd.srv.inspects)
		}
		if rep.NextRestart == nil || !rep.NextRestart.Equal(utc("2026-10-01 12:00:00")) {
			t.Fatalf("%s: next restart %v", local, rep.NextRestart)
		}
		wd.untouched(local)
		// The restart is known again, so the order is simply queued; its position was not even read.
		if len(wd.store.cart.notes) != 0 || wd.store.cart.calls.positions != 0 {
			t.Fatalf("%s: notes=%v position reads=%d", local, wd.store.cart.notes, wd.store.cart.calls.positions)
		}
	}
	// The first and the last second of the window.
	for _, local := range []string{"2026-10-01 11:35:00", "2026-10-01 11:53:59"} {
		wd := newCartWorld(t, Config{Name: "t"})
		wd.cart(1, cartLine{"NailBox", 1})
		wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:34:00", 9001)
		wd.at(local)
		if rep := wd.pass(); len(rep.Staged) != 1 {
			t.Fatalf("%s: %+v", local, rep)
		}
	}
}

func TestCartOrderIsNotStagedWhenTheRestartIsUnknown(t *testing.T) {
	cases := map[string][]time.Time{
		"no boots known":   nil,
		"only three boots": {utc("2026-10-01 08:00:00"), utc("2026-10-01 04:00:00"), utc("2026-10-01 00:00:00")},
		"irregular boots":  {utc("2026-10-01 08:00:00"), utc("2026-10-01 05:10:00"), utc("2026-10-01 00:00:00"), utc("2026-09-30 20:00:00")},
		"overdue":          {utc("2026-10-01 07:00:00"), utc("2026-10-01 03:00:00"), utc("2026-09-30 23:00:00"), utc("2026-09-30 19:00:00")},
	}
	for name, boots := range cases {
		wd := newCartWorld(t, Config{Name: "t"})
		wd.store.cart.facts.Boots = boots
		wd.cart(1, cartLine{"NailBox", 1})
		wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001)
		rep := wd.pass()
		if !strings.Contains(rep.CartSkipped, "the next restart is not known") || rep.NextRestart != nil || rep.CartWaiting[1] != repository.CartNoteRestartUnknown || wd.srv.inspects != 0 {
			t.Fatalf("%s: %+v", name, rep)
		}
		wd.untouched(name)
		if wd.store.cart.notes[1] != repository.CartNoteRestartUnknown {
			t.Fatalf("%s: notes %v", name, wd.store.cart.notes)
		}
		// The same note is not written again on the next pass.
		wd.pass()
		if len(wd.store.cart.noteLog) != 1 {
			t.Fatalf("%s: the note was written %d times", name, len(wd.store.cart.noteLog))
		}
	}
	// A stored schedule is enough without any boot history, and it wins over it.
	wd := newCartWorld(t, Config{Name: "t"})
	scheduled := utc("2026-10-01 12:05:00")
	wd.store.cart.facts = repository.ShopRestartFacts{Scheduled: &scheduled}
	wd.cart(1, cartLine{"NailBox", 1})
	wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001)
	if rep := wd.pass(); len(rep.Staged) != 1 || !rep.NextRestart.Equal(scheduled) {
		t.Fatalf("stored schedule: %+v", rep)
	}
}

func TestCartOrderWaitsForAUsablePosition(t *testing.T) {
	cases := map[string]struct {
		see  func(wd *world)
		want string
	}{
		"no position": {func(*world) {}, repository.CartNoteNoPosition},
		"stale position": {func(wd *world) {
			wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:19:59", 9001) // 20 minutes and one second old
		}, repository.CartNotePositionStale},
		"a position from an earlier boot": {func(wd *world) {
			wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001).SourceFile = "DayZServer_PS4_x64_2026-10-01_04-00-00.ADM"
		}, repository.CartNotePositionStale},
		"a position from the future": {func(wd *world) {
			wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:45:00", 9001)
		}, repository.CartNotePositionStale},
		"death after the position": {func(wd *world) {
			wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001).DiedAfter = true
		}, repository.CartNotePlayerDied},
		"disconnect after the position": {func(wd *world) {
			wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001).LeftAfter = true
		}, repository.CartNotePlayerOffline},
		"off the map": {func(wd *world) {
			wd.seen(1, 99999, 8397.2, 319.6, "2026-10-01 11:38:00", 9001)
		}, repository.CartNotePositionInvalid},
		"an impossible altitude": {func(wd *world) {
			wd.seen(1, 4621.1, 8397.2, 5000, "2026-10-01 11:38:00", 9001)
		}, repository.CartNotePositionInvalid},
	}
	for name, tc := range cases {
		wd := newCartWorld(t, Config{Name: "t"})
		wd.cart(1, cartLine{"NailBox", 2}, cartLine{"Hammer", 1})
		tc.see(wd)
		rep := wd.pass()
		if rep.CartWaiting[1] != tc.want || len(rep.Staged) != 0 || rep.Paused != "" {
			t.Fatalf("%s: %+v", name, rep)
		}
		wd.untouched(name)
		if wd.store.cart.notes[1] != tc.want {
			t.Fatalf("%s: note %q, want %q", name, wd.store.cart.notes[1], tc.want)
		}
		// The order is still open, has no attempt and is looked at again: once the server logs a
		// usable position inside the window, it is placed there.
		wd.at("2026-10-01 11:50:00")
		wd.seen(1, 5000.5, 9000.5, 210.2, "2026-10-01 11:49:00", 9900)
		rep = wd.pass()
		a := wd.ledger.attempts["champion:d1:a1"]
		if len(rep.Staged) != 1 || a == nil || a.PosX != 5000.5 || a.PosZ != 9000.5 || a.PosY != 210.2 || a.DropSourceOffset != 9900 {
			t.Fatalf("%s: second look: %+v attempt=%+v", name, rep, a)
		}
		if len(wd.store.cart.notes) != 0 {
			t.Fatalf("%s: the note stayed after staging: %v", name, wd.store.cart.notes)
		}
	}
}

func TestCartOrderOverTenUnitsStaysManual(t *testing.T) {
	wd := newCartWorld(t, Config{Name: "t"})
	wd.cart(1, cartLine{"NailBox", 6}, cartLine{"Hammer", 5})
	wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001)
	rep := wd.pass()
	if rep.CartQueued != 0 || len(rep.Staged) != 0 || wd.srv.inspects != 0 {
		t.Fatalf("an order of eleven units was queued: %+v", rep)
	}
	wd.untouched("eleven units")
	// Even if the queue handed it over, the plan validator refuses it: no attempt, nothing written.
	wd.store.cart.ignoreRules = true
	rep = wd.pass()
	if rep.CartWaiting[1] != repository.CartNoteNotEligible || len(rep.Staged) != 0 {
		t.Fatalf("validator: %+v", rep)
	}
	wd.untouched("eleven units, past the queue")

	// Exactly ten units in one order are placed, in one attempt.
	wd = newCartWorld(t, Config{Name: "t"})
	wd.inst.MarkerClass = "StaticObj_Roadblock_Wood_Small"
	wd.cart(1, cartLine{"NailBox", 4}, cartLine{"Hammer", 3}, cartLine{"Shovel", 3})
	wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001)
	if rep := wd.pass(); len(rep.Staged) != 1 {
		t.Fatalf("ten units: %+v", rep)
	}
	if file, _ := nd.ParseSpawnerFile(wd.srv.content); len(file.Objects) != 11 || len(file.Objects) > nd.MaxStagedObjects {
		t.Fatalf("ten units and a marker are %d objects", len(file.Objects))
	}

	// A class outside the department's allowlist is never planned.
	wd = newCartWorld(t, Config{Name: "t"})
	wd.cart(1, cartLine{"NailBox", 1}, cartLine{"M4A1", 1})
	wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001)
	if rep := wd.pass(); rep.CartWaiting[1] != repository.CartNoteNotEligible {
		t.Fatalf("a weapon in a cart: %+v", rep)
	}
	wd.untouched("a class outside the allowlist")
}

func TestCartOrdersAreIgnoredWhileTheSwitchIsOff(t *testing.T) {
	for name, off := range map[string]func(wd *world){
		"the installation's department switch is off": func(wd *world) { wd.inst.ConstructionRestart = false },
		"the worker was given no department":          func(wd *world) { wd.w.cfg.CartDepartment = "" },
		"the worker was given no classes":             func(wd *world) { wd.w.cfg.CartClasses = nil },
	} {
		wd := newCartWorld(t, Config{Name: "t"})
		off(wd)
		wd.cart(1, cartLine{"NailBox", 1})
		wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001)
		rep := wd.pass()
		if rep.Skipped != "nothing to do" || rep.CartQueued != 0 || rep.CartSkipped != "" || rep.NextRestart != nil || wd.srv.inspects != 0 {
			t.Fatalf("%s: %+v", name, rep)
		}
		c := wd.store.cart
		if c.calls.candidates+c.calls.positions+c.calls.facts != 0 || len(c.noteLog) != 0 {
			t.Fatalf("%s: the worker looked at cart orders: %+v", name, c.calls)
		}
		wd.untouched(name)
	}
	// With the switch off an ordinary order is delivered exactly as before.
	wd := newCartWorld(t, Config{Name: "t"})
	wd.inst.ConstructionRestart = false
	wd.at("2026-10-01 08:30:00")
	wd.cart(2, cartLine{"NailBox", 1})
	wd.order(1, "BandageDressing", 2)
	if rep := wd.pass(); len(rep.Staged) != 1 {
		t.Fatalf("ordinary order: %+v", rep)
	}
	want := nd.SpawnerFile{Objects: nd.AttemptEntries("champion:d1:a1", "BandageDressing", 2, [3]float64{4621.1, 319.6, 8397.2})}.Render()
	if string(wd.srv.content) != string(want) || len(wd.ledger.attempts["champion:d1:a1"].Lines) != 0 {
		t.Fatalf("ordinary file changed:\n%s", wd.srv.content)
	}
}

func TestCartOrderOneRestartThenTheBuyerAnswers(t *testing.T) {
	wd := stagedCart(t)
	a := wd.ledger.attempts["champion:d1:a1"]

	// The restart at 12:00; its ADM file is listed a few minutes later.
	wd.srv.boots = append(wd.srv.boots, bootNoon)
	wd.at("2026-10-01 12:09:00")
	rep := wd.pass()
	if len(rep.Unstaged) != 1 || !wd.fileIsEmpty() || wd.state("champion:d1:a1") != repository.AttemptVerificationRequired || len(wd.srv.writes) != 2 {
		t.Fatalf("unstage pass: %+v file=%s", rep, wd.srv.content)
	}
	if *a.RestartBootFile != bootNoon || !a.RestartObservedAt.Equal(utc("2026-10-01 12:00:00")) || *a.UnstagedSHA256 != missionwrite.SHA256(emptyFile) {
		t.Fatalf("restart evidence: %+v", a)
	}
	// The boot finished: the buyer is asked. Nothing is fulfilled without their answer.
	rep = wd.pass()
	if len(rep.Delivered) != 1 || wd.buyers.confirmations[101].State != repository.ConfirmationAwaitingBuyer || wd.state("champion:d1:a1") != repository.AttemptVerificationRequired {
		t.Fatalf("deliver pass: %+v", rep)
	}
	if rep := wd.pass(); len(rep.Fulfilled) != 0 || wd.state("champion:d1:a1") != repository.AttemptVerificationRequired {
		t.Fatalf("fulfilled without the buyer's answer: %+v", rep)
	}
	answered := utc("2026-10-01 12:30:00")
	wd.buyers.confirmations[101].State, wd.buyers.confirmations[101].RespondedAt = repository.ConfirmationReceived, &answered
	wd.at("2026-10-01 12:31:00")
	rep = wd.pass()
	if len(rep.Fulfilled) != 1 || wd.state("champion:d1:a1") != repository.AttemptFulfilled || *a.BuyerAnswer != repository.BuyerAnswerReceived {
		t.Fatalf("fulfil pass: %+v", rep)
	}
	if len(wd.srv.writes) != 2 || len(wd.store.paused) != 0 || len(wd.buyers.tickets) != 0 {
		t.Fatalf("writes=%d paused=%v tickets=%v", len(wd.srv.writes), wd.store.paused, wd.buyers.tickets)
	}
	// The order is never placed again: at the next window, at the buyer's new position, nothing happens.
	wd.store.cart.facts.Boots = append([]time.Time{utc("2026-10-01 12:00:00")}, wd.store.cart.facts.Boots...)
	wd.at("2026-10-01 15:40:00")
	wd.seen(1, 5000.5, 9000.5, 210.2, "2026-10-01 15:39:00", 500).SourceFile = bootNoon
	if rep := wd.pass(); len(rep.Staged) != 0 || rep.CartQueued != 0 || len(wd.srv.writes) != 2 || len(wd.ledger.attempts) != 1 {
		t.Fatalf("a delivered cart order was placed again: %+v", rep)
	}
}

func TestCartOrderUnclearRestartsGoToReview(t *testing.T) {
	cases := map[string]struct {
		boots  []string
		reason string
	}{
		// Staged at 11:40 local.
		"two boots before the removal":      {[]string{bootNoon, "DayZServer_PS4_x64_2026-10-01_12-20-00.ADM"}, "spawned twice"},
		"the boot came too soon":            {[]string{"DayZServer_PS4_x64_2026-10-01_11-42-00.ADM"}, "less than three minutes"},
		"the boot began before the staging": {[]string{"DayZServer_PS4_x64_2026-10-01_11-39-00.ADM"}, "already begun"},
	}
	for name, tc := range cases {
		wd := stagedCart(t)
		wd.srv.boots = append(wd.srv.boots, tc.boots...)
		wd.at("2026-10-01 12:40:00")
		rep := wd.pass()
		a := wd.ledger.attempts["champion:d1:a1"]
		if len(rep.Failed) != 1 || a.State != repository.AttemptFailedReview || !strings.Contains(*a.FailureReason, tc.reason) || !wd.fileIsEmpty() {
			t.Fatalf("%s: %+v state=%s reason=%v", name, rep, a.State, a.FailureReason)
		}
		if len(wd.buyers.tickets) != 1 || !strings.Contains(wd.buyers.tickets[0], "101: Automatic delivery stopped") || len(wd.buyers.confirmations) != 0 {
			t.Fatalf("%s: tickets=%v confirmations=%d", name, wd.buyers.tickets, len(wd.buyers.confirmations))
		}
		// Never staged again after a possible spawn - not at the next window, and not even if the
		// queue handed the order over again: the ledger refuses a second attempt.
		wd.store.cart.facts.Boots = append([]time.Time{utc("2026-10-01 12:00:00")}, wd.store.cart.facts.Boots...)
		wd.at("2026-10-01 15:40:00")
		wd.srv.boots = []string{bootA, bootNoon}
		wd.seen(1, 5000.5, 9000.5, 210.2, "2026-10-01 15:39:00", 500).SourceFile = bootNoon
		for _, ignore := range []bool{false, true} {
			wd.store.cart.ignoreRules = ignore
			rep = wd.pass()
			if len(rep.Staged) != 0 || len(wd.srv.writes) != 2 || len(wd.ledger.attempts) != 1 {
				t.Fatalf("%s (queue bypassed=%v): staged again: %+v writes=%d attempts=%d", name, ignore, rep, len(wd.srv.writes), len(wd.ledger.attempts))
			}
		}
	}
}

func TestCartOrderSpawnerErrorGoesToReview(t *testing.T) {
	wd := stagedCart(t)
	wd.srv.boots = append(wd.srv.boots, bootNoon)
	wd.at("2026-10-01 12:09:00")
	if rep := wd.pass(); len(rep.Unstaged) != 1 {
		t.Fatalf("unstage pass: %+v", rep)
	}
	wd.store.bootLog = repository.ShopBootLog{CentralEconomySeen: true, SpawnerError: true}
	rep := wd.pass()
	a := wd.ledger.attempts["champion:d1:a1"]
	if len(rep.Failed) != 1 || a.State != repository.AttemptFailedReview || !strings.Contains(*a.FailureReason, "nothing spawned") {
		t.Fatalf("%+v attempt=%+v", rep, a)
	}
	if len(wd.buyers.confirmations) != 0 || len(wd.buyers.tickets) != 1 {
		t.Fatalf("the buyer was asked after a spawner error: confirmations=%d tickets=%v", len(wd.buyers.confirmations), wd.buyers.tickets)
	}
}

func TestCartOrderWriteNotWrittenIsRetriedWithANewPosition(t *testing.T) {
	wd := newCartWorld(t, Config{Name: "t"})
	wd.cart(1, cartLine{"NailBox", 2}, cartLine{"Hammer", 1})
	wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001)
	wd.srv.writeStatus = missionwrite.StatusNotWritten
	rep := wd.pass()
	if len(rep.Abandoned) != 1 || wd.state("champion:d1:a1") != repository.AttemptAbandoned || wd.store.writes[0].Outcome != repository.ShopWriteNotWritten ||
		len(wd.store.paused) != 0 || !wd.fileIsEmpty() {
		t.Fatalf("not written: %+v", rep)
	}
	// The buyer moved. The next pass in the window plans a NEW attempt at the NEW position.
	wd.srv.writeStatus = ""
	wd.at("2026-10-01 11:46:00")
	wd.seen(1, 5000.5, 9000.5, 210.2, "2026-10-01 11:45:00", 9700)
	rep = wd.pass()
	a := wd.ledger.attempts["champion:d1:a2"]
	if len(rep.Staged) != 1 || rep.Staged[0] != "champion:d1:a2" || a.PosX != 5000.5 || a.PosY != 210.2 || a.PosZ != 9000.5 || a.DropSourceOffset != 9700 {
		t.Fatalf("second attempt: %+v %+v", rep, a)
	}
	file, _ := nd.ParseSpawnerFile(wd.srv.content)
	for _, o := range file.Objects {
		if !strings.HasPrefix(o.CustomString, "champion:d1:a2:") || o.Pos != [3]float64{5000.5, 210.2, 9000.5} {
			t.Fatalf("the file holds something of the abandoned attempt or the old position: %+v", o)
		}
	}
	if len(file.Objects) != 3 {
		t.Fatalf("%d objects", len(file.Objects))
	}
	// A retry after the window closed waits for the next restart instead.
	wd = newCartWorld(t, Config{Name: "t"})
	wd.cart(1, cartLine{"NailBox", 1})
	wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001)
	wd.srv.writeStatus = missionwrite.StatusNotWritten
	wd.pass()
	wd.srv.writeStatus = ""
	wd.at("2026-10-01 11:55:00")
	if rep := wd.pass(); len(rep.Staged) != 0 || len(wd.ledger.attempts) != 1 {
		t.Fatalf("retried outside the window: %+v", rep)
	}
}

func TestCartOrderUncertainWritePauses(t *testing.T) {
	wd := newCartWorld(t, Config{Name: "t"})
	wd.cart(1, cartLine{"NailBox", 1})
	wd.cart(2, cartLine{"Hammer", 1})
	wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001)
	wd.seen(2, 4700.1, 8300.2, 300.0, "2026-10-01 11:38:00", 9002)
	wd.srv.writeStatus, wd.srv.storeAnyway = missionwrite.StatusUncertain, true
	rep := wd.pass()
	if rep.Paused == "" || len(wd.store.paused) != 1 || wd.store.writes[0].Outcome != repository.ShopWriteUncertain || wd.state("champion:d1:a1") != repository.AttemptFilePrepared {
		t.Fatalf("uncertain: %+v", rep)
	}
	// Nothing more is written or planned until a person resumes: not this order, not the next one.
	wd.srv.writeStatus = ""
	inspects := wd.srv.inspects
	rep = wd.pass()
	if rep.Paused == "" || len(wd.srv.writes) != 1 || wd.srv.inspects != inspects || len(wd.ledger.attempts) != 1 {
		t.Fatalf("after an uncertain write the worker acted again: %+v", rep)
	}
}

func TestCartRefundBeforeStagingRemovesTheOrder(t *testing.T) {
	wd := newCartWorld(t, Config{Name: "t"})
	wd.cart(1, cartLine{"NailBox", 1})
	wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001)
	// Refunded while it waited: the delivery is cancelled, the purchase refunded.
	wd.orders.byID[1].Status, wd.orders.byID[1].PurchaseStatus = repository.DeliveryStatusCancelled, repository.ShopStatusRefunded
	rep := wd.pass()
	if rep.CartQueued != 0 || len(rep.Staged) != 0 || wd.srv.inspects != 0 {
		t.Fatalf("a refunded order was queued: %+v", rep)
	}
	wd.untouched("refunded")
	// Refunded between the queue read and the planning: the validator sees the closed delivery.
	wd.store.cart.ignoreRules = true
	rep = wd.pass()
	if len(rep.Staged) != 0 || rep.CartWaiting[1] != repository.CartNoteNotEligible {
		t.Fatalf("a refunded order was planned: %+v", rep)
	}
	wd.untouched("refunded, past the queue")
}

func TestCartOrdersShareTheFileWithOrdinaryOrders(t *testing.T) {
	// One slot (the default): the ordinary order takes it, the cart order waits and says so.
	wd := newCartWorld(t, Config{Name: "t"})
	wd.order(1, "BandageDressing", 1)
	wd.cart(2, cartLine{"NailBox", 1})
	wd.seen(2, 4700.1, 8300.2, 300.0, "2026-10-01 11:38:00", 9002)
	rep := wd.pass()
	if len(rep.Staged) != 1 || rep.Staged[0] != "champion:d1:a1" || !strings.Contains(rep.CartSkipped, "no free slot") || wd.store.cart.notes[2] != repository.CartNoteWaitingForSlot {
		t.Fatalf("one slot: %+v notes=%v", rep, wd.store.cart.notes)
	}
	// Two slots: two cart orders are written in ONE write, and a third waits.
	wd = newCartWorld(t, Config{Name: "t", MaxStaged: 2})
	wd.cart(1, cartLine{"NailBox", 2})
	wd.cart(2, cartLine{"Hammer", 1})
	wd.cart(3, cartLine{"Shovel", 1})
	wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001)
	wd.seen(2, 4700.1, 8300.2, 300.0, "2026-10-01 11:38:00", 9002)
	wd.seen(3, 4800.1, 8200.2, 280.0, "2026-10-01 11:38:00", 9003)
	rep = wd.pass()
	if len(rep.Staged) != 2 || len(wd.srv.writes) != 1 || wd.store.cart.notes[3] != repository.CartNoteWaitingForSlot {
		t.Fatalf("two slots: %+v writes=%d notes=%v", rep, len(wd.srv.writes), wd.store.cart.notes)
	}
	// The file is exactly the two attempts as the ledger holds them.
	var staged []repository.ShopAttempt
	for _, id := range wd.ledger.order {
		staged = append(staged, *wd.ledger.attempts[id])
	}
	if string(render(staged)) != string(wd.srv.content) {
		t.Fatalf("the file is not what the ledger renders:\n%s", wd.srv.content)
	}
	// A buyer without a position does not block the one behind them.
	wd = newCartWorld(t, Config{Name: "t"})
	wd.cart(1, cartLine{"NailBox", 1})
	wd.cart(2, cartLine{"Hammer", 1})
	wd.seen(2, 4700.1, 8300.2, 300.0, "2026-10-01 11:38:00", 9002)
	rep = wd.pass()
	if len(rep.Staged) != 1 || rep.Staged[0] != "champion:d2:a1" || wd.store.cart.notes[1] != repository.CartNoteNoPosition {
		t.Fatalf("queue order: %+v notes=%v", rep, wd.store.cart.notes)
	}
}

func TestCartStagingKeepsTheOrdinaryPreconditions(t *testing.T) {
	// The server is not running, or the current boot is younger than the quiet period.
	wd := newCartWorld(t, Config{Name: "t"})
	wd.cart(1, cartLine{"NailBox", 1})
	wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001)
	wd.srv.status = "stopped"
	if rep := wd.pass(); len(rep.Staged) != 0 || !strings.Contains(rep.Skipped, "not running") {
		t.Fatalf("stopped server: %+v", rep)
	}
	wd.untouched("stopped server")

	wd = newCartWorld(t, Config{Name: "t"})
	wd.cart(1, cartLine{"NailBox", 1})
	recent := "DayZServer_PS4_x64_2026-10-01_11-35-00.ADM"
	wd.srv.boots = append(wd.srv.boots, recent)
	wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001).SourceFile = recent
	if rep := wd.pass(); len(rep.Staged) != 0 || !strings.Contains(rep.Skipped, "too recent") {
		t.Fatalf("recent boot: %+v", rep)
	}
	wd.untouched("recent boot")
}

func TestCartReportOnlyWritesNothingAnywhere(t *testing.T) {
	wd := newCartWorld(t, Config{Name: "t", ReportOnly: true})
	wd.cart(1, cartLine{"NailBox", 2}, cartLine{"Hammer", 1})
	wd.cart(2, cartLine{"Shovel", 1})
	wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001)
	rep := wd.pass()
	if len(rep.WouldStageCart) != 1 || rep.WouldStageCart[0] != 1 || rep.CartWaiting[2] != repository.CartNoteNoPosition || rep.CartQueued != 2 || rep.NextRestart == nil {
		t.Fatalf("%+v", rep)
	}
	wd.untouched("report only")
	if len(wd.store.cart.noteLog) != 0 || len(wd.store.accepted) != 0 {
		t.Fatalf("report-only wrote a note or accepted a configuration: %v %v", wd.store.cart.noteLog, wd.store.accepted)
	}
	// Outside the window and with an unknown restart it says why, and still writes nothing.
	wd.at("2026-10-01 09:00:00")
	if rep := wd.pass(); !strings.Contains(rep.CartSkipped, "outside the staging window") || len(rep.WouldStageCart) != 0 {
		t.Fatalf("%+v", rep)
	}
	wd.store.cart.facts.Boots = nil
	if rep := wd.pass(); !strings.Contains(rep.CartSkipped, "not known") || len(wd.store.cart.noteLog) != 0 {
		t.Fatalf("%+v", rep)
	}
	wd.untouched("report only, later")
}

func TestChooseCartPosition(t *testing.T) {
	now := utc("2026-10-01 11:40:00")
	at := func(local string) *time.Time { v := utc(local); return &v }
	// online is a buyer still on the server, last logged two minutes ago.
	online := func(change func(*repository.ShopCartPosition)) repository.ShopCartPosition {
		p := repository.ShopCartPosition{X: 4621.1, Z: 8397.2, AltitudeY: 319.6, ObservedAt: utc("2026-10-01 11:38:00"), SourceFile: bootA, SourceOffset: 9001,
			EventType: "PLAYER_LIST", ActivityKnown: true, Connected: true, ActivityLastSeen: at("2026-10-01 11:39:30"), SessionStartedAt: at("2026-10-01 09:00:00")}
		if change != nil {
			change(&p)
		}
		return p
	}
	// loggedOut is a buyer whose newest line is their disconnect, with a position, three hours ago.
	loggedOut := func(change func(*repository.ShopCartPosition)) repository.ShopCartPosition {
		p := repository.ShopCartPosition{X: 7000.5, Z: 2500.25, AltitudeY: 120.4, ObservedAt: utc("2026-10-01 08:40:00"), SourceFile: bootA, SourceOffset: 4400,
			EventType: "DISCONNECT", ActivityKnown: true, Connected: false, ActivityLastSeen: at("2026-10-01 08:40:00")}
		if change != nil {
			change(&p)
		}
		return p
	}
	logout := repository.DeliveryPreferenceLogout
	for name, c := range map[string]struct {
		pos            repository.ShopCartPosition
		found          bool
		boot           string
		source, reason string
	}{
		"still online, fresh":                {online(nil), true, bootA, repository.PositionSourceLastSeen, ""},
		"still online, exactly at the limit": {online(func(p *repository.ShopCartPosition) { p.ObservedAt = utc("2026-10-01 11:20:00") }), true, bootA, repository.PositionSourceLastSeen, ""},
		"still online, stale":                {online(func(p *repository.ShopCartPosition) { p.ObservedAt = utc("2026-10-01 11:19:59") }), true, bootA, "", repository.CartNotePositionStale},
		"online, position from the future":   {online(func(p *repository.ShopCartPosition) { p.ObservedAt = utc("2026-10-01 11:42:00") }), true, bootA, "", repository.CartNotePositionStale},
		"online, no activity record at all": {online(func(p *repository.ShopCartPosition) {
			p.ActivityKnown, p.Connected, p.ActivityLastSeen = false, false, nil
		}), true, bootA, repository.PositionSourceLastSeen, ""},
		"online, activity reset by a bot restart": {online(func(p *repository.ShopCartPosition) {
			p.Connected, p.ActivityLastSeen = false, at("2026-10-01 11:38:02")
		}), true, bootA, repository.PositionSourceLastSeen, ""},
		"online, activity reset after a checkpoint": {online(func(p *repository.ShopCartPosition) { p.Connected = false }), true, bootA, "", repository.CartNoteLogoutUnverified},
		"no position":                 {repository.ShopCartPosition{}, false, bootA, "", repository.CartNoteNoPosition},
		"position of an earlier boot": {online(nil), true, bootB, "", repository.CartNotePositionStale},
		"current boot unknown":        {online(nil), true, "", "", repository.CartNotePositionStale},
		"died after the position":     {online(func(p *repository.ShopCartPosition) { p.DiedAfter = true }), true, bootA, "", repository.CartNotePlayerDied},
		"no source line":              {online(func(p *repository.ShopCartPosition) { p.SourceOffset = 0 }), true, bootA, "", repository.CartNotePositionInvalid},

		"disconnect with a position": {loggedOut(nil), true, bootA, repository.PositionSourceLogout, ""},
		"disconnect with a position, days old": {loggedOut(func(p *repository.ShopCartPosition) {
			p.ObservedAt, p.ActivityLastSeen = utc("2026-09-28 08:40:00"), at("2026-09-28 08:40:01")
		}), true, bootA, repository.PositionSourceLogout, ""},
		"death after the disconnect":          {loggedOut(func(p *repository.ShopCartPosition) { p.DiedAfter = true }), true, bootA, "", repository.CartNotePlayerDied},
		"disconnect, then reconnect (logged)": {loggedOut(func(p *repository.ShopCartPosition) { p.ConnectedAfter = true }), true, bootA, "", repository.CartNoteLogoutUnverified},
		"disconnect, then reconnect (activity)": {loggedOut(func(p *repository.ShopCartPosition) {
			p.Connected, p.ActivityLastSeen = true, at("2026-10-01 11:30:00")
		}), true, bootA, "", repository.CartNoteLogoutUnverified},
		"disconnect, reconnect, disconnect w/o pos":          {loggedOut(func(p *repository.ShopCartPosition) { p.ActivityLastSeen = at("2026-10-01 11:30:00") }), true, bootA, "", repository.CartNoteLogoutUnverified},
		"disconnect with a position, later one w/o altitude": {loggedOut(func(p *repository.ShopCartPosition) { p.LeftAfter = true }), true, bootA, "", repository.CartNotePlayerOffline},
		"disconnect with a position, no activity record":     {loggedOut(func(p *repository.ShopCartPosition) { p.ActivityKnown, p.ActivityLastSeen = false, nil }), true, bootA, repository.PositionSourceLogout, ""},
		"disconnect of an earlier boot":                      {loggedOut(nil), true, bootB, "", repository.CartNotePositionStale},

		// The disconnect line carried no position: no location row, only the activity store knows.
		"disconnect without a position": {online(func(p *repository.ShopCartPosition) {
			p.Connected, p.ActivityLastSeen = false, at("2026-10-01 11:39:00")
		}), true, bootA, "", repository.CartNoteLogoutUnverified},
		"disconnect without a position, long ago": {online(func(p *repository.ShopCartPosition) {
			p.ObservedAt, p.Connected, p.ActivityLastSeen = utc("2026-10-01 09:00:00"), false, at("2026-10-01 09:10:00")
		}), true, bootA, "", repository.CartNoteLogoutUnverified},
		"disconnect logged with a position but no altitude": {online(func(p *repository.ShopCartPosition) { p.LeftAfter = true }), true, bootA, "", repository.CartNotePlayerOffline},
	} {
		got, source, reason := chooseCartPosition(logout, nil, c.pos, c.found, c.boot, now)
		if source != c.source || reason != c.reason {
			t.Errorf("%s: source %q reason %q, want %q %q", name, source, reason, c.source, c.reason)
		}
		if reason == "" && (got != dropPoint{X: c.pos.X, Z: c.pos.Z, AltitudeY: c.pos.AltitudeY, SourceFile: c.pos.SourceFile, SourceOffset: c.pos.SourceOffset}) {
			t.Errorf("%s: placed at %+v, not at the position", name, got)
		}
	}

	// PURCHASE_POSITION: the position fixed at checkout, whatever the log says now - the buyer moved,
	// died, left, the position is hours old, the server has booted again, or nothing is logged at all.
	fixed := &repository.ShopPurchasePosition{X: 1200.5, Z: 3400.25, AltitudeY: 88.1, ObservedAt: utc("2026-10-01 07:00:00"), SourceFile: bootB, SourceOffset: 777}
	want := dropPoint{X: 1200.5, Z: 3400.25, AltitudeY: 88.1, SourceFile: bootB, SourceOffset: 777}
	for name, c := range map[string]struct {
		pos   repository.ShopCartPosition
		found bool
	}{
		"moved":        {online(nil), true},
		"died":         {online(func(p *repository.ShopCartPosition) { p.DiedAfter = true }), true},
		"disconnected": {loggedOut(nil), true},
		"left, no pos": {online(func(p *repository.ShopCartPosition) {
			p.Connected, p.ActivityLastSeen = false, at("2026-10-01 11:39:00")
		}), true},
		"nothing": {repository.ShopCartPosition{}, false},
	} {
		if got, source, reason := chooseCartPosition(repository.DeliveryPreferencePurchase, fixed, c.pos, c.found, bootA, now); got != want || source != repository.PositionSourcePurchase || reason != "" {
			t.Errorf("purchase position, buyer %s: %+v %q %q", name, got, source, reason)
		}
	}
	// A PURCHASE_POSITION order without its position is never given another one.
	if _, source, reason := chooseCartPosition(repository.DeliveryPreferencePurchase, nil, online(nil), true, bootA, now); source != "" || reason != repository.CartNoteNotEligible {
		t.Errorf("purchase order without a position: %q %q", source, reason)
	}
}

// LOGOUT_POSITION: the buyer logged out hours ago where the disconnect line says; the order is
// staged exactly there although the position is far older than the freshness limit.
func TestCartLogoutPreferenceStagesAtTheLogoutPosition(t *testing.T) {
	wd := newCartWorld(t, Config{Name: "t"})
	wd.cart(1, cartLine{"NailBox", 2})
	p := wd.seen(1, 7000.5, 2500.25, 120.4, "2026-10-01 08:40:00", 4400)
	left := utc("2026-10-01 08:40:00")
	p.EventType, p.Connected, p.ActivityLastSeen = "DISCONNECT", false, &left

	if rep := wd.pass(); len(rep.Staged) != 1 {
		t.Fatalf("not staged: %+v", rep)
	}
	a := wd.ledger.attempts["champion:d1:a1"]
	if a.PosX != 7000.5 || a.PosZ != 2500.25 || a.PosY != 120.4 || a.DropSourceFile != bootA || a.DropSourceOffset != 4400 {
		t.Fatalf("attempt: %+v", a)
	}
	if wd.store.cart.sources[1] != repository.PositionSourceLogout || len(wd.store.cart.notes) != 0 {
		t.Fatalf("source %q notes %v", wd.store.cart.sources[1], wd.store.cart.notes)
	}
}

// LOGOUT_POSITION, still online: today's behaviour, recorded as LAST_SEEN.
func TestCartLogoutPreferenceOnlineUsesTheLastSeenPosition(t *testing.T) {
	wd := stagedCart(t)
	if wd.store.cart.sources[1] != repository.PositionSourceLastSeen {
		t.Fatalf("source %q", wd.store.cart.sources[1])
	}
}

// LOGOUT_POSITION, the buyer left and the log does not say where: nothing is guessed from the
// earlier position. No attempt, the order stays queued, and it is staged at a later pass once the
// log holds a verified position again.
func TestCartLogoutPreferenceHoldsWhenTheLogoutIsUnverified(t *testing.T) {
	wd := newCartWorld(t, Config{Name: "t"})
	wd.cart(1, cartLine{"NailBox", 2})
	p := wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001) // fresh, on the map
	left := utc("2026-10-01 11:39:00")
	p.Connected, p.ActivityLastSeen = false, &left // a disconnect line without a position

	rep := wd.pass()
	if len(rep.Staged) != 0 || rep.CartWaiting[1] != repository.CartNoteLogoutUnverified || wd.store.cart.notes[1] != repository.CartNoteLogoutUnverified {
		t.Fatalf("pass: %+v notes %v", rep, wd.store.cart.notes)
	}
	wd.untouched("unverified logout")
	if !repository.CartNoteWaitsForPosition(repository.CartNoteLogoutUnverified) {
		t.Fatal("an unverified logout must count as waiting for a position")
	}
	// They come back and are logged again: the next pass stages at the NEW position.
	wd.at("2026-10-01 11:45:00")
	wd.seen(1, 4700.5, 8400.5, 321.5, "2026-10-01 11:44:00", 9900)
	if rep := wd.pass(); len(rep.Staged) != 1 {
		t.Fatalf("second pass: %+v", rep)
	}
	a := wd.ledger.attempts["champion:d1:a1"]
	if a.PosX != 4700.5 || a.DropSourceOffset != 9900 || wd.store.cart.sources[1] != repository.PositionSourceLastSeen || len(wd.store.cart.notes) != 0 {
		t.Fatalf("attempt %+v source %q notes %v", a, wd.store.cart.sources[1], wd.store.cart.notes)
	}
}

// PURCHASE_POSITION: staged at the position fixed at checkout, inside the same window, without
// reading the buyer's present position - they have since moved, died and left.
func TestCartPurchasePreferenceStagesAtTheFixedPosition(t *testing.T) {
	wd := newCartWorld(t, Config{Name: "t"})
	wd.cart(1, cartLine{"NailBox", 2}, cartLine{"Hammer", 1})
	q := &wd.store.cart.queue[0]
	q.Preference = repository.DeliveryPreferencePurchase
	q.Purchase = &repository.ShopPurchasePosition{X: 1200.5, Z: 3400.25, AltitudeY: 88.1, ObservedAt: utc("2026-10-01 09:05:00"), SourceFile: bootA, SourceOffset: 777}
	p := wd.seen(1, 9000.5, 9000.5, 10.5, "2026-10-01 11:39:00", 9500)
	p.DiedAfter, p.LeftAfter = true, true

	// Its position is fixed, so it does not wait for the window before the restart.
	wd.at("2026-10-01 11:00:00")
	if rep := wd.pass(); len(rep.Staged) != 1 || rep.Staged[0] != "champion:d1:a1" {
		t.Fatalf("not staged: %+v", rep)
	}
	a := wd.ledger.attempts["champion:d1:a1"]
	if a.PosX != 1200.5 || a.PosZ != 3400.25 || a.PosY != 88.1 || a.DropSourceFile != bootA || a.DropSourceOffset != 777 || len(a.Lines) != 2 {
		t.Fatalf("attempt: %+v", a)
	}
	if wd.store.cart.calls.positions != 0 {
		t.Fatalf("the buyer's present position was read %d times", wd.store.cart.calls.positions)
	}
	if wd.store.cart.sources[1] != repository.PositionSourcePurchase {
		t.Fatalf("source %q", wd.store.cart.sources[1])
	}
	// One order, one attempt: the following passes stage nothing more.
	if rep := wd.pass(); len(rep.Staged) != 0 || len(wd.ledger.attempts) != 1 {
		t.Fatalf("staged again: %+v", rep)
	}
}

func purchaseCart(t *testing.T) *world {
	t.Helper()
	wd := newCartWorld(t, Config{Name: "t"})
	wd.cart(1, cartLine{"WoodenPlank", 1})
	q := &wd.store.cart.queue[0]
	q.Preference = repository.DeliveryPreferencePurchase
	q.Purchase = &repository.ShopPurchasePosition{X: 1200.5, Z: 3400.25, AltitudeY: 88.1, ObservedAt: utc("2026-10-01 08:20:00"), SourceFile: bootA, SourceOffset: 777}
	return wd
}

// An order fixed at checkout is in the file long before the restart, so a restart nobody predicted -
// one made by hand, or a crash - delivers it like the scheduled one: once, then it is removed.
func TestCartPurchasePreferenceIsDeliveredByAnUnpredictedRestart(t *testing.T) {
	for name, boots := range map[string][]time.Time{
		"the restart is not known": {utc("2026-10-01 08:00:00"), utc("2026-10-01 05:10:00"), utc("2026-10-01 00:00:00"), utc("2026-09-30 20:00:00")},
		"no boot history at all":   nil,
		"hours before the window":  {utc("2026-10-01 08:00:00"), utc("2026-10-01 04:00:00"), utc("2026-10-01 00:00:00"), utc("2026-09-30 20:00:00")},
	} {
		wd := purchaseCart(t)
		wd.store.cart.facts.Boots = boots
		wd.at("2026-10-01 08:30:00")
		if rep := wd.pass(); len(rep.Staged) != 1 || rep.Paused != "" || len(wd.store.cart.notes) != 0 {
			t.Fatalf("%s: not staged: %+v notes=%v", name, rep, wd.store.cart.notes)
		}
		a := wd.ledger.attempts["champion:d1:a1"]
		if a.PosX != 1200.5 || a.PosZ != 3400.25 || a.PosY != 88.1 {
			t.Fatalf("%s: attempt %+v", name, a)
		}
		// Somebody restarts the server at 09:08. Its ADM file is listed a few minutes later.
		wd.srv.boots = append(wd.srv.boots, bootB)
		wd.at("2026-10-01 09:17:00")
		rep := wd.pass()
		if len(rep.Unstaged) != 1 || len(rep.Failed) != 0 || !wd.fileIsEmpty() || wd.state("champion:d1:a1") != repository.AttemptVerificationRequired {
			t.Fatalf("%s: after the restart: %+v file=%s", name, rep, wd.srv.content)
		}
		// The next restart finds an empty file: nothing is staged or delivered a second time.
		wd.srv.boots = append(wd.srv.boots, bootC)
		wd.at("2026-10-01 10:30:00")
		if rep := wd.pass(); len(rep.Staged) != 0 || len(wd.ledger.attempts) != 1 || !wd.fileIsEmpty() || len(wd.srv.writes) != 2 {
			t.Fatalf("%s: placed again: %+v writes=%d", name, rep, len(wd.srv.writes))
		}
	}
}

// Only orders fixed at checkout are staged early. One placed where the buyer is still waits for
// the window, and for a known restart.
func TestOnlyFixedCartOrdersAreStagedEarly(t *testing.T) {
	wd := purchaseCart(t)
	wd.cart(2, cartLine{"NailBox", 1}) // LOGOUT_POSITION
	wd.seen(2, 4621.1, 8397.2, 319.6, "2026-10-01 08:29:00", 9001)
	wd.at("2026-10-01 08:30:00")
	rep := wd.pass()
	if len(rep.Staged) != 1 || rep.Staged[0] != "champion:d1:a1" || len(wd.ledger.attempts) != 1 {
		t.Fatalf("early pass: %+v", rep)
	}
	wd = purchaseCart(t)
	wd.cart(2, cartLine{"NailBox", 1})
	wd.seen(2, 4621.1, 8397.2, 319.6, "2026-10-01 08:29:00", 9001)
	wd.store.cart.facts.Boots = nil
	wd.at("2026-10-01 08:30:00")
	rep = wd.pass()
	if len(rep.Staged) != 1 || rep.CartWaiting[2] != repository.CartNoteRestartUnknown || rep.CartWaiting[1] != "" {
		t.Fatalf("restart unknown: %+v", rep)
	}
}

// The safeguards of staging apply to an early order too.
func TestEarlyCartStagingKeepsThePreconditions(t *testing.T) {
	// The current boot is younger than the quiet period: a newer boot could be running unseen.
	wd := purchaseCart(t)
	wd.at("2026-10-01 08:05:00")
	if rep := wd.pass(); len(rep.Staged) != 0 || len(wd.srv.writes) != 0 || len(wd.ledger.attempts) != 0 {
		t.Fatalf("too soon after the boot: %+v", rep)
	}
	// The server is not running.
	wd = purchaseCart(t)
	wd.srv.status = "stopped"
	wd.at("2026-10-01 08:30:00")
	if rep := wd.pass(); len(rep.Staged) != 0 || len(wd.srv.writes) != 0 {
		t.Fatalf("server stopped: %+v", rep)
	}
	// Report-only: it says what it would place and writes nothing.
	wd = newCartWorld(t, Config{Name: "t", ReportOnly: true})
	wd.cart(1, cartLine{"WoodenPlank", 1})
	q := &wd.store.cart.queue[0]
	q.Preference = repository.DeliveryPreferencePurchase
	q.Purchase = &repository.ShopPurchasePosition{X: 1200.5, Z: 3400.25, AltitudeY: 88.1, ObservedAt: utc("2026-10-01 08:20:00"), SourceFile: bootA, SourceOffset: 777}
	wd.at("2026-10-01 08:30:00")
	if rep := wd.pass(); len(rep.WouldStageCart) != 1 || len(wd.srv.writes)+len(wd.ledger.attempts) != 0 {
		t.Fatalf("report only: %+v", rep)
	}
}

// A PURCHASE_POSITION order whose fixed position is off the map is not moved elsewhere.
func TestCartPurchasePreferenceNeverFallsBackToAnotherPosition(t *testing.T) {
	wd := newCartWorld(t, Config{Name: "t"})
	wd.cart(1, cartLine{"NailBox", 1})
	q := &wd.store.cart.queue[0]
	q.Preference = repository.DeliveryPreferencePurchase
	q.Purchase = &repository.ShopPurchasePosition{X: -5, Z: 3400.25, AltitudeY: 88.1, ObservedAt: utc("2026-10-01 09:05:00"), SourceFile: bootA, SourceOffset: 777}
	wd.seen(1, 4621.1, 8397.2, 319.6, "2026-10-01 11:38:00", 9001) // a perfectly good present position

	if rep := wd.pass(); len(rep.Staged) != 0 || rep.CartWaiting[1] != repository.CartNotePositionInvalid {
		t.Fatalf("pass: %+v", rep)
	}
	wd.untouched("invalid purchase position")
}
