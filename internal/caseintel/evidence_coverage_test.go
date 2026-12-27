package caseintel

import (
	"testing"
	"time"
)

// loginBurst is one player's 4 rapid reconnects in bootA, evidence rows 1-9 at offsets 100-900,
// repeated `bursts` times half an hour apart.
func loginBurst(player int64, bursts int) []Event {
	var events []Event
	id := int64(1)
	add := func(min int, typ string) {
		local := time.Date(2026, 9, 30, 22, 0, 0, 0, time.UTC).Add(time.Duration(min) * time.Minute)
		events = append(events, Event{ID: id, SourceID: bootA, SourceEndOffset: id * 100, Type: typ, ADMClock: local.Format("15:04:05"),
			IngestedAt: local.Add(4*time.Hour + 30*time.Second), SubjectID: &player})
		id++
	}
	for b := 0; b < bursts; b++ {
		add(b*30+1, "PLAYER_CONNECT")
		for i := 0; i < 4; i++ {
			add(b*30+10+i*2, "PLAYER_DISCONNECT")
			add(b*30+11+i*2, "PLAYER_CONNECT")
		}
	}
	return events
}

func loginInput(events []Event, c *EvidenceCoverage) ShadowLoginInput {
	now := time.Date(2026, 10, 1, 7, 0, 0, 0, time.UTC)
	snap := shadowTelemetry(now)
	snap.LastSuccessfulEvaluationAt = now.Add(-time.Minute) // an alert also needs this
	return ShadowLoginInput{Scope: Core8Scope{1, 2, 3}, PlayerID: 42, Events: events, UTCOffsetMinutes: &minus4,
		Telemetry: snap, SessionsRetained: true, Coverage: c}
}

func coverageOf(source string, s SourceCoverage) *EvidenceCoverage {
	s.FirstStoredAt, s.LastStoredAt = time.Date(2026, 10, 1, 2, 0, 0, 0, time.UTC), time.Date(2026, 10, 1, 6, 0, 0, 0, time.UTC)
	return &EvidenceCoverage{Sources: map[string]SourceCoverage{source: s}}
}

func TestLoginAlertNeedsProvenEvidence(t *testing.T) {
	events := loginBurst(42, 3) // rows 1-27, offsets 100-2700; Balanced needs 3 bursts
	full := []CoveredRange{{From: 0, To: 5000}}
	approved := &ValidatedThresholds{Approved: true, MinimumEvidence: 2, Strict: 2, Balanced: 3, Relaxed: 4}
	for name, tc := range map[string]struct {
		coverage           *EvidenceCoverage
		status             string
		findings, excluded int
		notify             bool
		reason             string
	}{
		"complete":           {coverageOf(bootA, SourceCoverage{Ranges: full}), "REVIEW_CANDIDATE", 3, 0, true, ""},
		"never recorded":     {nil, "OBSERVATION_ONLY", 3, 0, false, reasonCoverageNotProven},
		"gap in one burst":   {coverageOf(bootA, SourceCoverage{Ranges: []CoveredRange{{From: 0, To: 1200}, {From: 1300, To: 5000}}, Lost: []CoveredRange{{From: 1200, To: 1300}}}), "OBSERVATION_ONLY", 2, 1, false, reasonEvidenceGap},
		"one burst unproven": {coverageOf(bootA, SourceCoverage{Ranges: []CoveredRange{{From: 0, To: 1200}, {From: 1300, To: 5000}}}), "OBSERVATION_ONLY", 3, 0, false, reasonCoverageNotProven},
		"all lost":           {coverageOf(bootA, SourceCoverage{Lost: []CoveredRange{{From: 0, To: 5000}}}), "INSUFFICIENT_EVIDENCE", 0, 3, false, reasonEvidenceGap},
	} {
		t.Run(name, func(t *testing.T) {
			r := evaluateLoginWindow(loginInput(events, tc.coverage), SensitivityBalanced, approved).Result
			if clientModuleMode("CASE-LOGIN-001") != "VALIDATED_SHADOW" { // the release is decided elsewhere
				tc.notify = false
			}
			if r.Status != tc.status || len(r.Findings) != tc.findings || r.Exclusions[reasonEvidenceGap] != tc.excluded || r.CanNotify != tc.notify {
				t.Fatalf("got %+v", r)
			}
			if tc.reason != "" && !hasString(r.Reasons, tc.reason) {
				t.Fatalf("reason %s missing: %v", tc.reason, r.Reasons)
			}
		})
	}
	// Strict needs 2: the two proven bursts may alert, the unproven one stays an observation.
	r := evaluateLoginWindow(loginInput(events, coverageOf(bootA, SourceCoverage{Ranges: []CoveredRange{{From: 0, To: 1200}, {From: 1300, To: 5000}}})), SensitivityStrict, approved).Result
	suspicious := 0
	for _, f := range r.Findings {
		if f.Tier == TierSuspicious {
			suspicious++
			if f.EvidenceCompleteness != "COMPLETE" {
				t.Fatalf("alertable finding is not complete: %+v", f)
			}
		} else if f.EvidenceCompleteness != "PARTIAL" || !hasString(f.MissingEvidence, "LOG_COVERAGE") {
			t.Fatalf("unproven finding does not say so: %+v", f)
		}
	}
	if len(r.Findings) != 3 || suspicious != 2 {
		t.Fatalf("suspicious %d of %d", suspicious, len(r.Findings))
	}
}

func TestNothingFoundNeedsTheWholePeriod(t *testing.T) {
	quiet := loginBurst(42, 1)[:3]
	whole := []CoveredRange{{From: 0, To: 9000}}
	day := func(h int) time.Time { return time.Date(2026, 10, 1, h, 0, 0, 0, time.UTC) }
	with := func(more map[string]SourceCoverage) *EvidenceCoverage {
		c := coverageOf(bootA, SourceCoverage{Ranges: whole})
		for k, v := range more {
			c.Sources[k] = v
		}
		return c
	}
	for name, tc := range map[string]struct {
		coverage *EvidenceCoverage
		status   string
		window   CoverageStatus
		gaps     int
	}{
		"complete":     {with(nil), "NO_OBSERVATION", CoverageNoGap, 0},
		"not recorded": {nil, "NO_OBSERVATION", CoverageNotProven, 0},
		// The player has no row in bootB: that alone cannot mean they did nothing there.
		"gap in a later log": {with(map[string]SourceCoverage{bootB: {Ranges: []CoveredRange{{From: 50, To: 90}}, Lost: []CoveredRange{{From: 0, To: 50}}, FirstStoredAt: day(6), LastStoredAt: day(7)}}), "INSUFFICIENT_EVIDENCE", CoverageGap, 1},
		"gap at the end":     {with(map[string]SourceCoverage{bootB: {Lost: []CoveredRange{{From: 0, To: 50}}, ReadTo: 50}}), "INSUFFICIENT_EVIDENCE", CoverageGap, 1},
		"gap before the period": {with(map[string]SourceCoverage{"older.ADM": {Ranges: []CoveredRange{{From: 50, To: 90}}, Lost: []CoveredRange{{From: 0, To: 50}},
			FirstStoredAt: day(0), LastStoredAt: day(1)}}), "NO_OBSERVATION", CoverageNoGap, 0},
	} {
		t.Run(name, func(t *testing.T) {
			r := ShadowSuspiciousLogins(loginInput(quiet, tc.coverage))
			if r.Result.Status != tc.status || r.EvidenceCoverage.Status != tc.window || r.EvidenceCoverage.Gaps != tc.gaps {
				t.Fatalf("got %+v", r)
			}
		})
	}
	// A gap before the player's first row in the same log is before the period too.
	early := coverageOf(bootA, SourceCoverage{Ranges: []CoveredRange{{From: 50, To: 9000}}, Lost: []CoveredRange{{From: 0, To: 50}}})
	if r := ShadowSuspiciousLogins(loginInput(quiet, early)); r.EvidenceCoverage.Status != CoverageNoGap {
		t.Fatalf("gap before the first row counted: %+v", r.EvidenceCoverage)
	}
	// An older page of the list ends with its newest row; a later loss is not part of it.
	later := coverageOf(bootA, SourceCoverage{Ranges: []CoveredRange{{From: 0, To: 400}, {From: 500, To: 900}}, Lost: []CoveredRange{{From: 400, To: 500}}})
	in := loginInput(quiet, later)
	if r := ShadowSuspiciousLogins(in); r.EvidenceCoverage.Status != CoverageGap {
		t.Fatalf("gap up to now missed: %+v", r.EvidenceCoverage)
	}
	in.OlderPage = true
	if r := ShadowSuspiciousLogins(in); r.EvidenceCoverage.Status != CoverageNoGap {
		t.Fatalf("older page judged on a later gap: %+v", r.EvidenceCoverage)
	}
	// Suspended stays suspended: the gap must not replace the real reason.
	in.Telemetry.Feeds = nil
	if r := ShadowSuspiciousLogins(in); r.Result.Status != "INSUFFICIENT_EVIDENCE" || hasString(r.Result.Reasons, reasonEvidenceGap) {
		t.Fatalf("missing telemetry: %+v", r.Result)
	}
}

func TestBaseShadowCoverage(t *testing.T) {
	now := time.Date(2026, 10, 1, 6, 31, 0, 0, time.UTC)
	f := func(v float64) *float64 { return &v }
	builder := int64(20)
	build := func(id int64, x float64) ShadowBuildEvent {
		return ShadowBuildEvent{Action: "Built", Object: "Wall", Event: Event{ID: id, SourceID: bootB, SourceEndOffset: id * 100, Type: "BUILD_ACTION",
			ADMClock: "02:30:00", IngestedAt: time.Date(2026, 10, 1, 6, 30, 20, 0, time.UTC), SubjectID: &builder, SubjectX: f(x), SubjectZ: f(2000)}}
	}
	in := ShadowBaseInput{Scope: Core8Scope{1, 2, 3}, UTCOffsetMinutes: &minus4, Telemetry: shadowTelemetry(now), BuildActionsLogged: true,
		Bases: []RegisteredBase{{BaseID: "#7", Verified: true, OwnerPlayerID: 10, X: 1000, Z: 2000, Radius: 50, RegisteredAt: now.AddDate(0, 0, -1)}}}
	gap := SourceCoverage{Ranges: []CoveredRange{{From: 0, To: 250, BuildLines: true}, {From: 300, To: 900, BuildLines: true}}, Lost: []CoveredRange{{From: 250, To: 300}}}

	in.Builds, in.Coverage = []ShadowBuildEvent{build(1, 5000), build(2, 6000)}, coverageOf(bootB, gap)
	if r := ShadowBaseBoost(in); r.Result.Status != "INSUFFICIENT_EVIDENCE" || r.EvidenceCoverage.Gaps != 1 || r.PlayersChecked != 1 {
		t.Fatalf("nothing found despite a gap: %+v", r)
	}
	// One build inside the base stands on its own line: a loss elsewhere does not undo it.
	in.Builds = []ShadowBuildEvent{build(1, 5000), build(2, 1000)}
	if r := ShadowBaseBoost(in); r.Result.Status != "OBSERVATION_ONLY" || len(r.Result.Findings) != 1 || !hasString(r.Result.Reasons, reasonEvidenceGap) {
		t.Fatalf("finding next to a gap: %+v", r.Result)
	}
	// Stored while build actions were not collected: their absence means nothing.
	in.Builds, in.Coverage = []ShadowBuildEvent{build(1, 5000)}, coverageOf(bootB, SourceCoverage{Ranges: []CoveredRange{{From: 0, To: 100, BuildLines: true}, {From: 100, To: 900}}})
	if r := ShadowBaseBoost(in); r.EvidenceCoverage.Status != CoverageNotProven || r.Result.Status != "NO_OBSERVATION" {
		t.Fatalf("log without build collection: %+v", r)
	}
}
