package caseintel

import (
	"slices"
	"time"
)

// Which parts of the log a conclusion rests on. Evidence written behind the killfeed can be lost
// (docs/CASE_PHASE2B.md); the bytes that were stored are recorded, so a loss is a hole in that
// record. Two states are kept apart:
//
//   - GAP: evidence of this part was lost. Nothing may be concluded from what is absent there.
//   - NOT_PROVEN: nobody recorded whether this part is complete, which is the state of everything
//     the older write path stored. What was observed stands, but it can never alert.
//
// CoverageNoGap is deliberately not called complete: the end of a log that was already replaced by
// the next one is not recorded anywhere, so a loss there, or of a whole log, cannot be seen.
type CoverageStatus string

const (
	CoverageNoGap     CoverageStatus = "NO_GAP_FOUND"
	CoverageNotProven CoverageStatus = "NOT_PROVEN"
	CoverageGap       CoverageStatus = "GAP"
)

const (
	reasonEvidenceGap       = "EVIDENCE_GAP"
	reasonCoverageNotProven = "EVIDENCE_COVERAGE_NOT_PROVEN"
)

func worseCoverage(a, b CoverageStatus) CoverageStatus {
	rank := map[CoverageStatus]int{CoverageNoGap: 0, CoverageNotProven: 1, CoverageGap: 2}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// CoveredRange is a part of a log, bytes From (inclusive) to To (exclusive), whose evidence is
// stored. BuildLines: build actions were being collected there.
type CoveredRange struct {
	From, To   int64
	BuildLines bool
}

// SourceCoverage is what is recorded about one log.
type SourceCoverage struct {
	Ranges []CoveredRange // ordered by From
	Lost   []CoveredRange // parts that were read, but whose evidence was not stored
	// ReadTo is the position the killfeed has read to, when this is the log it is reading and
	// what it read should have been stored by now. 0 when unknown.
	ReadTo int64
	// FirstStoredAt and LastStoredAt bound when its evidence was stored; zero without ranges.
	FirstStoredAt, LastStoredAt time.Time
}

// EvidenceCoverage is a read of the coverage records of one server. The nil value knows nothing,
// so everything asked of it is NOT_PROVEN.
type EvidenceCoverage struct {
	Sources map[string]SourceCoverage
}

// EvidenceCoverageReport is the coverage of the period a page or a detector looked at.
type EvidenceCoverageReport struct {
	Status CoverageStatus `json:"status"`
	// Gaps is how many separate parts of the log were lost in the period.
	Gaps int `json:"gaps"`
	// SourcesChecked is how many logs the period touches.
	SourcesChecked int `json:"sourcesChecked"`
}

// span returns the coverage of bytes from..to of one log and the number of lost parts in it.
func (c *EvidenceCoverage) span(source string, from, to int64, buildLines bool) (CoverageStatus, int) {
	if c == nil {
		return CoverageNotProven, 0
	}
	s := c.Sources[source]
	gaps := 0
	for _, l := range s.Lost {
		if l.From < to && l.To > from {
			gaps++
		}
	}
	if gaps > 0 {
		return CoverageGap, gaps
	}
	at := from
	for _, r := range s.Ranges {
		if buildLines && !r.BuildLines || r.To <= at {
			continue
		}
		if r.From > at {
			break
		}
		at = r.To
	}
	if at < to {
		return CoverageNotProven, 0
	}
	return CoverageNoGap, 0
}

// ForEvents returns the coverage of the log between the first and the last of the given evidence
// rows. Rows in different logs leave the end of the earlier log unknown, so that is at best
// NOT_PROVEN.
func (c *EvidenceCoverage) ForEvents(events []Event, buildLines bool) CoverageStatus {
	type bounds struct{ from, to int64 }
	bySource := map[string]bounds{}
	for _, e := range events {
		b, ok := bySource[e.SourceID]
		if !ok {
			b = bounds{e.SourceEndOffset - 1, e.SourceEndOffset}
		}
		// Only the end of a line is stored with it: its last byte stands for the line.
		bySource[e.SourceID] = bounds{min(b.from, e.SourceEndOffset-1), max(b.to, e.SourceEndOffset)}
	}
	out := CoverageNoGap
	if len(bySource) != 1 {
		out = CoverageNotProven
	}
	for source, b := range bySource {
		status, _ := c.span(source, b.from, b.to, buildLines)
		out = worseCoverage(out, status)
	}
	return out
}

// CoverageWindow is the period a conclusion is about: from the oldest of Events on, to the newest
// one when Bounded (an older page of a list), else to the present.
type CoverageWindow struct {
	Events     []Event
	Bounded    bool
	BuildLines bool
}

// ForWindow returns the coverage of every log the period touches: a player who was on the server
// and is absent from the evidence looks the same whether nothing happened or the evidence was lost.
func (c *EvidenceCoverage) ForWindow(w CoverageWindow) EvidenceCoverageReport {
	out := EvidenceCoverageReport{Status: CoverageNotProven}
	var oldest, newest Event
	last := map[string]int64{}
	for i, e := range w.Events {
		if i == 0 || e.ID < oldest.ID {
			oldest = e
		}
		if i == 0 || e.ID > newest.ID {
			newest = e
		}
		last[e.SourceID] = max(last[e.SourceID], e.SourceEndOffset)
	}
	if c == nil {
		out.SourcesChecked = len(last)
		return out
	}
	sources := map[string]bool{}
	for source := range last {
		sources[source] = true
	}
	for source, s := range c.Sources {
		if len(w.Events) > 0 && s.ReadTo == 0 && s.LastStoredAt.Before(oldest.IngestedAt) {
			continue
		}
		if w.Bounded && len(w.Events) > 0 && (s.FirstStoredAt.IsZero() || s.FirstStoredAt.After(newest.IngestedAt)) {
			continue
		}
		sources[source] = true
	}
	if len(sources) == 0 {
		return out
	}
	out.Status, out.SourcesChecked = CoverageNoGap, len(sources)
	for source := range sources {
		s := c.Sources[source]
		from, to := int64(0), max(last[source], s.ReadTo)
		for _, r := range s.Ranges {
			to = max(to, r.To)
		}
		if len(w.Events) > 0 && source == oldest.SourceID {
			from = oldest.SourceEndOffset - 1
		}
		if w.Bounded && len(w.Events) > 0 && source == newest.SourceID {
			to = last[source]
		}
		if to <= from {
			continue
		}
		status, gaps := c.span(source, from, to, w.BuildLines)
		out.Status = worseCoverage(out.Status, status)
		out.Gaps += gaps
	}
	return out
}

// findingCoverage answers for the evidence ids of one finding.
func (c *EvidenceCoverage) findingCoverage(events []Event, buildLines bool) func([]int64) CoverageStatus {
	byID := make(map[int64]Event, len(events))
	for _, e := range events {
		byID[e.ID] = e
	}
	return func(ids []int64) CoverageStatus {
		rows := make([]Event, 0, len(ids))
		for _, id := range ids {
			e, ok := byID[id]
			if !ok {
				return CoverageNotProven
			}
			rows = append(rows, e)
		}
		return c.ForEvents(rows, buildLines)
	}
}

// applyWindowCoverage lets the coverage of the whole period speak for what was NOT found. With a
// gap, "nothing found" is not a result. Findings are judged one by one in finalize.
func applyWindowCoverage(res *Core8Result, report EvidenceCoverageReport) {
	switch res.Status {
	case "NO_OBSERVATION", "OBSERVATION_ONLY", "REVIEW_CANDIDATE":
	default:
		return // suspended, unsupported...: already no conclusion, for a reason of its own
	}
	switch report.Status {
	case CoverageNoGap:
		return
	case CoverageGap:
		res.Reasons = append(res.Reasons, reasonEvidenceGap)
		if len(res.Findings) == 0 {
			res.Status = "INSUFFICIENT_EVIDENCE"
		}
	default:
		res.Reasons = append(res.Reasons, reasonCoverageNotProven)
	}
	slices.Sort(res.Reasons)
	res.Reasons = slices.Compact(res.Reasons)
}
