package app

import (
	"context"
	"log/slog"
	"time"

	"github.com/yourname/dayz-killfeed/internal/caseintel"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// caseCoverageNoEvidencePeriod is the period judged when there is no evidence row to start from.
const caseCoverageNoEvidencePeriod = 7 * 24 * time.Hour

// caseEvidenceCoverage reads which parts of the log the given evidence rests on. nil (a failed
// read) means nothing is proven, so the pages still load and no alert can be sent.
func (a *App) caseEvidenceCoverage(ctx context.Context, guildID, serverID int64, events []caseintel.Event) *caseintel.EvidenceCoverage {
	since := time.Now().UTC().Add(-caseCoverageNoEvidencePeriod)
	seen := map[string]bool{}
	var sources []string
	for i, e := range events {
		if i == 0 || e.IngestedAt.Before(since) {
			since = e.IngestedAt
		}
		if !seen[e.SourceID] {
			seen[e.SourceID] = true
			sources = append(sources, e.SourceID)
		}
	}
	return a.readCaseEvidenceCoverage(ctx, guildID, serverID, since, sources)
}

// caseEvidenceCoverageSince is the coverage of every log evidence was stored for since then.
func (a *App) caseEvidenceCoverageSince(ctx context.Context, guildID, serverID int64, since time.Time) caseintel.EvidenceCoverageReport {
	return a.readCaseEvidenceCoverage(ctx, guildID, serverID, since, nil).ForWindow(caseintel.CoverageWindow{})
}

func (a *App) readCaseEvidenceCoverage(ctx context.Context, guildID, serverID int64, since time.Time, sources []string) *caseintel.EvidenceCoverage {
	out, err := repository.NewCaseEvidenceRepository(a.DB.Pool).EvidenceCoverage(ctx, repository.CaseCoverageRequest{
		GuildID: guildID, ServerID: serverID, Since: since, Sources: sources,
		Collecting: caseEvidenceEnabledForServer(serverID), SourceID: killfeed.CanonicalADMSource, Now: time.Now().UTC()})
	if err != nil {
		slog.Warn("component=case", "event", "evidence_coverage_read_failed", "server_id", serverID, "err", err.Error())
		return nil
	}
	return out
}
