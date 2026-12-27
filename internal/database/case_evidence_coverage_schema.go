package database

// CASEEvidenceCoverageSQL (migration 0158) adds case_evidence_coverage: which bytes of an ADM file
// have had their C.A.S.E. evidence stored. A row is written in the transaction that stores the
// evidence itself (repository.CaseEvidenceRepository.RecordCaseEvidenceBatch), so a part of a log
// without a row is a part whose evidence is not proven complete: lost in a crash, dropped, refused,
// or written before this table existed.
//
// Additive only: a new table, written only for servers in CASE_EVIDENCE_ASYNC_SERVER_IDS. No
// existing table is altered and nothing is backfilled, so older evidence has no row and stays
// "not proven". The foreign keys take a SHARE ROW EXCLUSIVE lock on guilds and game_servers for this
// migration's transaction (milliseconds).
//
// The number skips 0153-0157, which the unmerged branch feature/channel-expansion uses.
const CASEEvidenceCoverageSQL = `
CREATE TABLE IF NOT EXISTS case_evidence_coverage (
    guild_id BIGINT NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    server_id BIGINT NOT NULL REFERENCES game_servers(id) ON DELETE CASCADE,
    source_id TEXT NOT NULL,
    build_lines BOOLEAN NOT NULL,
    parser_version INTEGER NOT NULL CHECK (parser_version > 0),
    from_offset BIGINT NOT NULL CHECK (from_offset >= 0),
    to_offset BIGINT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (to_offset > from_offset),
    PRIMARY KEY (guild_id, server_id, source_id, build_lines, parser_version, from_offset)
);
`
