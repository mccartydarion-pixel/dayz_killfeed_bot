package killfeed

import (
	"testing"

	"github.com/yourname/dayz-killfeed/internal/caseintel"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// collectEvidence reads line at each of ends as one part of path and returns the evidence of it.
func collectEvidence(t *testing.T, e *Engine, line, path string, ends ...int64) []repository.CaseEvidenceInput {
	t.Helper()
	sink := &sinkRecorder{}
	e.SetEvidenceSink(sink)
	e.beginEvidencePart(path, 0)
	for _, end := range ends {
		if _, err := e.processLineAt(line, path, end); err != nil {
			t.Fatal(err)
		}
	}
	e.handOffEvidence(path, ends[len(ends)-1])
	if len(sink.parts) != 1 {
		t.Fatalf("one read part must be handed over once, got %d", len(sink.parts))
	}
	var out []repository.CaseEvidenceInput
	for _, it := range sink.parts[0].Items {
		out = append(out, it.Input)
	}
	return out
}

const caseTestHit = `16:30:00 | Player "Victim" (id=v001 pos=<7504.7, 1334.4, 0.9>) [HP: 42.5] hit by Player "Shooter" (id=s002 pos=<7490.2, 1528.2, 43.0>) into Torso(3) for 28.8605 damage (Bullet_762x39Tracer) with AKM from 115.058 meters`

func TestCaseEvidenceIdenticalHitLinesRetainSeparateSourceOffsets(t *testing.T) {
	e := NewEngine(nil, "svc", NewADMParser())
	e.SetDurableCheckpoint(nil, 11, 22)
	items := collectEvidence(t, e, caseTestHit, "/games/123/noftp/dayzps/config/DayZServer_PS4_x64_2026-09-23.ADM", 100)
	items = append(items, collectEvidence(t, e, caseTestHit, "/games/123/ftproot/dayzps/config/DayZServer_PS4_x64_2026-09-23.ADM", 300)...)
	if len(items) != 2 {
		t.Fatalf("both source lines must be observed despite legacy fingerprint dedupe, got %d", len(items))
	}
	a, b := items[0], items[1]
	if a.SourceID != b.SourceID || a.SourceEndOffset != 100 || b.SourceEndOffset != 300 || a.LineSHA256 != b.LineSHA256 {
		t.Fatalf("source provenance invalid: a=%+v b=%+v", a, b)
	}
	if a.Actor.DayZID != "s002" || a.Target.DayZID != "v001" || a.Actor.X == nil || *a.Actor.X != 7490.2 || a.Actor.Z == nil || *a.Actor.Z != 1528.2 || a.Actor.Altitude == nil || *a.Actor.Altitude != 43.0 {
		t.Fatalf("hit identity/ADM coordinate order wrong: %+v", a)
	}
	if a.ADMClock != "16:30:00" || a.BoundaryKind != "" || a.Damage == nil || *a.Damage != 28.8605 {
		t.Fatalf("invented timing or missing hit metadata: %+v", a)
	}
}

func TestCaseBoundaryOnlyForProvenLifecycle(t *testing.T) {
	for _, tt := range []struct {
		kind     EventType
		expected string
	}{
		{EventPlayerConnect, "CONNECT"}, {EventPlayerDisconnect, "DISCONNECT"},
		{EventPlayerRespawn, "RESPAWN"}, {EventPlayerKill, "DEATH"},
		{EventPlayerDeath, "DEATH"}, {EventSuicideAction, "SUICIDE"},
		{EventPlayerHit, ""}, {EventPlayerUnconscious, ""}, {EventPlayerConscious, ""},
	} {
		got := caseBoundary(&Event{Type: tt.kind})
		if got != tt.expected {
			t.Fatalf("%s -> %q, expected %q", tt.kind, got, tt.expected)
		}
	}
}

func TestCasePersistedSuicideEventUsesBoundaryAuditVocabulary(t *testing.T) {
	in := caseEvidenceInput(&Event{Type: EventSuicideAction, Raw: "synthetic suicide", TimeOfDay: "10:00:00"},
		1, 2, "/ftproot/dayzps/config/synthetic.ADM", 100)
	if in.EventType != "SUICIDE_ACTION" || in.BoundaryKind != "SUICIDE" {
		t.Fatalf("collector event vocabulary changed: %q %q", in.EventType, in.BoundaryKind)
	}
	report, err := caseintel.AuditAdmissibility([]caseintel.AdmissibilitySample{{
		EvidenceID: 1, SourceID: in.SourceID, SourceEndOffset: in.SourceEndOffset,
		LineSHA256: in.LineSHA256, EventType: in.EventType, ADMClock: in.ADMClock,
	}}, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if report.BoundaryObservations != 1 || report.OtherObservations != 0 ||
		report.MovementDetectorStatus != "BLOCKED" || report.SafeSpeedPairs != 0 || report.Enforcement != "DISABLED" {
		t.Fatalf("collector/audit suicide boundary contract broken: %+v", report)
	}
}

const caseTestBuild = `16:31:00 | Player "Builder" (id=b001 pos=<100.5, 200.5, 5.5>) built Fence Wall on Fence with Hatchet`

func TestCaseBuildEvidenceKeepsSourceAndTupleBeforeFeedDedupe(t *testing.T) {
	e := NewEngine(nil, "svc", NewADMParser())
	e.SetDurableCheckpoint(nil, 11, 22)
	e.SetBuildEvidenceEnabled(true)
	items := collectEvidence(t, e, caseTestBuild, "/ftproot/dayzps/config/build.ADM", 100, 200)
	if len(items) != 2 {
		t.Fatalf("expected two independent build observations, got %d", len(items))
	}
	a, b := items[0], items[1]
	if a.EventType != "BUILD_ACTION" || a.Build == nil || a.Build.Action != "Built" ||
		a.Build.Object != "Fence Wall" || a.Build.Target != "Fence" || a.Build.Tool != "Hatchet" ||
		a.Subject.DayZID != "b001" || a.Subject.X == nil || *a.Subject.X != 100.5 ||
		a.Subject.Z == nil || *a.Subject.Z != 200.5 || a.Subject.Altitude == nil || *a.Subject.Altitude != 5.5 ||
		a.ADMClock != "16:31:00" || a.SourceID != b.SourceID || a.SourceEndOffset != 100 || b.SourceEndOffset != 200 {
		t.Fatalf("build tuple or provenance lost: %+v %+v", a, b)
	}
}
