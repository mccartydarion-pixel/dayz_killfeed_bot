//go:build integration

package repository

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/caseintel"
)

func (w evidenceBatchWorld) evidenceCoverage(collecting bool, now time.Time, sources ...string) *caseintel.EvidenceCoverage {
	w.Helper()
	out, err := w.repo.EvidenceCoverage(w.ctx, CaseCoverageRequest{GuildID: w.guild, ServerID: w.server, Since: time.Now().Add(-time.Hour), Sources: sources,
		Collecting: collecting, Now: now, SourceID: func(p string) string { return strings.TrimPrefix(p, "/mount/") }})
	if err != nil {
		w.Fatal(err)
	}
	return out
}

func (w evidenceBatchWorld) readTo(source string, offset int64) {
	w.Helper()
	if err := NewCheckpointRepository(w.db.Pool).SaveADMCheckpoint(w.ctx, ADMCheckpoint{ServerID: w.server, SessionID: fmt.Sprintf("svc-%d", w.server),
		Filename: "/mount/" + source, ProcessedOffset: offset}, w.guild); err != nil {
		w.Fatal(err)
	}
}

func (w evidenceBatchWorld) wantLost(c *caseintel.EvidenceCoverage, source string, want ...[2]int64) {
	w.Helper()
	got := c.Sources[source].Lost
	if len(got) != len(want) {
		w.Fatalf("%s lost %v, want %v", source, got, want)
	}
	for i, l := range got {
		if l.From != want[i][0] || l.To != want[i][1] {
			w.Fatalf("%s lost %v, want %v", source, got, want)
		}
	}
}

func TestEvidenceCoverageTellsLostFromNeverRecorded(t *testing.T) {
	w := newEvidenceBatchWorld(t)
	now, later := time.Now(), time.Now().Add(10*time.Minute)

	// Only the older path has written: nothing is recorded, nothing is called lost.
	for _, it := range w.batch(w.server, "old.ADM", 0, 3).Items {
		if err := storeUncoveredEvidence(w.ctx, w.db.Pool, it.Input); err != nil {
			t.Fatal(err)
		}
	}
	w.readTo("old.ADM", 900)
	c := w.evidenceCoverage(true, later, "old.ADM")
	if s := c.Sources["old.ADM"]; len(s.Ranges) != 0 || len(s.Lost) != 0 {
		t.Fatalf("older evidence: %+v", s)
	}

	// The first log recorded was already open: what came before recording is not lost either.
	w.store(w.batch(w.server, "a.ADM", 500, 5))
	w.wantLost(w.evidenceCoverage(true, now, "a.ADM"), "a.ADM")
	// A hole in it is, unless the older path stored that part (switched off and on again).
	w.store(w.batch(w.server, "a.ADM", 1200, 3))
	w.store(w.batch(w.server, "a.ADM", 1800, 2))
	w.wantLost(w.evidenceCoverage(true, now, "a.ADM"), "a.ADM", [2]int64{1000, 1200}, [2]int64{1500, 1800})
	if err := storeUncoveredEvidence(w.ctx, w.db.Pool, w.batch(w.server, "a.ADM", 1600, 1).Items[0].Input); err != nil {
		t.Fatal(err)
	}
	w.wantLost(w.evidenceCoverage(true, now, "a.ADM"), "a.ADM", [2]int64{1000, 1200})

	// The start of a later log: recording was on, so it is lost. Found without being asked for.
	w.store(w.batch(w.server, "b.ADM", 300, 3))
	c = w.evidenceCoverage(true, now)
	w.wantLost(c, "b.ADM", [2]int64{0, 300})

	// The end of the log being read: not stored yet while the writer keeps up, lost after that.
	// With the switch off again it never gets a record, so its absence says nothing.
	w.readTo("b.ADM", 1000)
	w.wantLost(w.evidenceCoverage(true, now), "b.ADM", [2]int64{0, 300})
	w.wantLost(w.evidenceCoverage(true, later), "b.ADM", [2]int64{0, 300}, [2]int64{600, 1000})
	w.wantLost(w.evidenceCoverage(false, later), "b.ADM", [2]int64{0, 300})
	// A whole log read and never stored.
	w.readTo("c.ADM", 700)
	w.wantLost(w.evidenceCoverage(true, later), "c.ADM", [2]int64{0, 700})

	// Another server's records are never used.
	w.store(w.batch(w.two, "d.ADM", 0, 3))
	if _, ok := w.evidenceCoverage(true, now, "d.ADM").Sources["d.ADM"]; ok {
		t.Fatal("coverage of another server")
	}
	if _, err := w.repo.EvidenceCoverage(w.ctx, CaseCoverageRequest{GuildID: w.guild, Now: now, SourceID: strings.TrimSpace}); err == nil {
		t.Fatal("read without a server")
	}
}
