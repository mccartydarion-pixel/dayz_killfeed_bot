package health

import (
	"testing"
	"time"
)

// A component that lowers the overall state leaves a record an operator can read afterwards:
// which component, why, when it was first seen and when it was seen healthy again.
func TestP21RegistryRecordsWhatDegradedWhyAndForHowLong(t *testing.T) {
	r := NewRegistry()
	at := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return at }

	r.Set(Component{Name: "database", State: Healthy})
	r.Set(Component{Name: "adm_stall", State: Healthy, Message: "ADM polling healthy"})
	if len(r.Episodes()) != 0 || len(r.Causes()) != 0 {
		t.Fatalf("healthy components leave no episode: %+v %v", r.Episodes(), r.Causes())
	}
	// UNKNOWN does not lower the overall state, so it is not an episode.
	r.Set(Component{Name: "adm_stall", State: Unknown, Message: "ADM file not selected"})
	if len(r.Episodes()) != 0 {
		t.Fatalf("UNKNOWN is not an episode: %+v", r.Episodes())
	}

	at = at.Add(15 * time.Second)
	r.Set(Component{Name: "adm_stall", State: Degraded, Message: "ADM updates delayed while players are online"})
	if got := r.Causes(); len(got) != 1 || got[0] != "adm_stall=DEGRADED: ADM updates delayed while players are online" {
		t.Fatalf("causes = %v", got)
	}
	observed := at
	// The same state reported again on later ticks is the same episode.
	for i := 0; i < 3; i++ {
		at = at.Add(15 * time.Second)
		r.Set(Component{Name: "adm_stall", State: Degraded, Message: "ADM updates delayed while players are online"})
	}
	eps := r.Episodes()
	if len(eps) != 1 || eps[0].Component != "adm_stall" || !eps[0].ObservedAt.Equal(observed) || !eps[0].RecoveredAt.IsZero() ||
		eps[0].State != Degraded || eps[0].Reason != "ADM updates delayed while players are online" {
		t.Fatalf("open episode = %+v", eps)
	}

	at = at.Add(15 * time.Second)
	r.Set(Component{Name: "adm_stall", State: Healthy, Message: "ADM polling healthy"})
	eps = r.Episodes()
	if len(eps) != 1 || !eps[0].RecoveredAt.Equal(at) || eps[0].RecoveredAt.Sub(eps[0].ObservedAt) != time.Minute ||
		eps[0].Reason != "ADM updates delayed while players are online" {
		t.Fatalf("a finished episode keeps its reason and both times: %+v", eps)
	}
	if len(r.Causes()) != 0 || r.Snapshot().Overall != Healthy {
		t.Fatal("recovered")
	}

	// A second fault is a second episode, newest first; a worse state inside one is kept.
	at = at.Add(time.Hour)
	r.Set(Component{Name: "database", State: Degraded, Message: "slow"})
	at = at.Add(time.Second)
	r.Set(Component{Name: "database", State: Unhealthy, Message: "down", Critical: true})
	at = at.Add(time.Second)
	r.Set(Component{Name: "database", State: Degraded, Message: "slow"})
	eps = r.Episodes()
	if len(eps) != 2 || eps[0].Component != "database" || eps[0].Worst != Unhealthy || eps[0].State != Degraded || eps[1].Component != "adm_stall" {
		t.Fatalf("episodes = %+v", eps)
	}
	// A removed component (a stopped server's queue) ends its episode.
	at = at.Add(time.Second)
	r.Remove("database")
	if eps = r.Episodes(); eps[0].RecoveredAt.IsZero() {
		t.Fatalf("removing a component ends its episode: %+v", eps[0])
	}
}

// The record is bounded, and what is dropped first is finished history, never a fault that
// still lasts.
func TestP21RegistryEpisodesAreBoundedAndKeepOpenFaults(t *testing.T) {
	r := NewRegistry()
	at := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return at }
	r.Set(Component{Name: "standing", State: Degraded, Message: "still broken"})
	for i := 0; i < maxEpisodes*2; i++ {
		at = at.Add(time.Minute)
		r.Set(Component{Name: "flapping", State: Degraded, Message: "blip"})
		at = at.Add(time.Minute)
		r.Set(Component{Name: "flapping", State: Healthy})
	}
	eps := r.Episodes()
	if len(eps) != maxEpisodes {
		t.Fatalf("at most %d episodes, got %d", maxEpisodes, len(eps))
	}
	oldest := eps[len(eps)-1]
	if oldest.Component != "standing" || !oldest.RecoveredAt.IsZero() {
		t.Fatalf("the fault that still lasts is kept: %+v", oldest)
	}
}
