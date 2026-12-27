//go:build integration

package app

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// storeUncoveredEvidence stores one line without a coverage record: evidence as the writer removed
// with the per-line path left it, which readers must keep treating as not proven.
func storeUncoveredEvidence(ctx context.Context, pool *pgxpool.Pool, in repository.CaseEvidenceInput) error {
	const version = 1 << 30 // never joined with a real record
	res, err := repository.NewCaseEvidenceRepository(pool).RecordCaseEvidenceBatch(ctx, repository.CaseEvidenceBatch{GuildID: in.GuildID, ServerID: in.ServerID,
		SourceID: in.SourceID, FromOffset: in.SourceEndOffset - 1, ToOffset: in.SourceEndOffset, ParserVersion: version, ReadAt: time.Now(),
		Items: []repository.CaseEvidenceBatchItem{{Input: in, LineStart: in.SourceEndOffset - 1}}})
	if err != nil {
		return err
	}
	if len(res.Rejected) != 0 {
		return res.Rejected[0].Err
	}
	_, err = pool.Exec(ctx, `DELETE FROM case_evidence_coverage WHERE guild_id=$1 AND server_id=$2 AND source_id=$3 AND parser_version=$4`,
		in.GuildID, in.ServerID, in.SourceID, version)
	return err
}
