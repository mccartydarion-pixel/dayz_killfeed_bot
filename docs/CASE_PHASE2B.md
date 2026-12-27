# C.A.S.E. Phase 2B — Evidence Collection Engine

Status: opt-in observation-only. No detectors, scores, cases, or enforcement.

## Collection

The same per-server ADM polling goroutine and durable checkpoint serve killfeed and C.A.S.E. Evidence is captured before legacy semantic dedupe, so two identical-looking hit lines at different byte offsets are separate observations. The source address includes guild, server, canonical ADM path (normalizing ftproot/noftp aliases), and complete-line ending byte offset. A SHA-256 hash of the line is stored, never the raw line.

Exact source replay is idempotent. Changed content at the same source address is a hard integrity error. The killfeed never waits for the evidence database.

## Writing behind the killfeed

Every server that collects evidence writes it off the poll loop (`internal/killfeed/evidence_queue.go`). There is no separate switch: `CASE_EVIDENCE_ASYNC_SERVER_IDS` chose this per server while it was new and is no longer read. The earlier writer, which stored each line before the next was handled and held the killfeed when that failed, is gone.

- The engine collects evidence in memory and hands it over once per download, just before the checkpoint is saved. The hand-off never blocks and never fails, so the killfeed does not depend on the evidence database.
- One writer per server stores each part in one transaction, with a row in `case_evidence_coverage` (migration 0158) naming the bytes it covers. `ingested_at` is when it was stored.
- Players are looked up before that transaction, so no `players` row that a kill needs stays locked while evidence is written.
- A failed write is retried in order, 1 s up to 30 s apart. The queue holds 20,000 lines per server. A stopping worker's queue has 5 s to finish.

**Evidence can be lost:** in a crash, when the queue is full, when the 5 s run out, or when the database refuses a line. The lost part has no coverage. `CaseEvidenceRepository.Coverage` with `CaseEvidenceGaps` returns the parts of a log that are not covered. No coverage at all means "not proven", which is also the state of everything stored by the earlier writer.

One limit: if a log is rewritten in place, the changed lines are refused and logged (`evidence_integrity_conflict`), but bytes that were already covered stay covered, by the evidence stored first.

### What readers do with it

Every reader that draws a conclusion asks `CaseEvidenceRepository.EvidenceCoverage` (rules in `internal/caseintel/evidence_coverage.go`). The answer for a part of the log is one of:

| Status | Meaning | Effect |
| --- | --- | --- |
| `NO_GAP_FOUND` | Every part that is recorded or known to have been read was stored | None |
| `NOT_PROVEN` | Nobody recorded whether it is complete: evidence from the earlier writer, or a failed coverage read | Observations are shown as `PARTIAL` and cannot count towards an alert. Reason `EVIDENCE_COVERAGE_NOT_PROVEN` |
| `GAP` | It was read, but its evidence was not stored | See below. Reason `EVIDENCE_GAP` |

- **Nothing found:** with a gap in the period the result is `INSUFFICIENT_EVIDENCE`, not `NO_OBSERVATION`. The period runs from the player's oldest evidence on the page to now, over all logs, so a gap affects every player whose period contains it.
- **Something found:** a finding is dropped (exclusion `EVIDENCE_GAP`) when a gap lies between its own first and last line. A gap elsewhere does not undo it.
- Applies to Suspicious Logins (Sessions, review list, staff alerts) and the Base Boosting test run. For builds, a log stored while build actions were not collected is `NOT_PROVEN`. Source health reports the last 24 hours in `evidenceCoverage`, and its pipeline state names a gap.
- A part without a record is not called lost when evidence rows lie in it (the earlier writer stored them), when it precedes the server's first record, or when it is the end of the current log and the writer stored something in the last 2 minutes.

**What this cannot see:** only the current log's read position is kept. If the end of a finished log, or a whole log, was never stored and has no evidence rows, nothing records that it existed. `evidence_dropped` in the logs is then the only trace, and a crash leaves none. The Watch digest and the 24-hour counts are plain counts of stored lines and do not mention gaps.

Health component `case_evidence_queue_<server>`: degraded when evidence was dropped, waits longer than a minute, or fills 80% of the queue; never critical. Log events (`component=case`): `evidence_batch_stored` (with `read_to_stored_ms`), `evidence_write_retry`, `evidence_write_recovered`, `evidence_dropped`, `evidence_coverage_hole`, `evidence_lines_rejected`, `evidence_integrity_conflict`.

Captured types: hits, kills, connect, disconnect, death, suicide, respawn, unconscious, conscious. Time-of-day is stored as clock-only; no UTC date or timezone is fabricated. Ingestion timestamp and evidence ID represent ingestion order, not necessarily event-time intervals. Player identities exposed to staff are scoped internal IDs. Positions use corrected MapX/MapZ/Altitude mapping. No raw ADM line, Nitrado token, or private DayZ identity string is returned.

## Lifecycle and exclusions

Explicit CONNECT, DISCONNECT, RESPAWN, DEATH and SUICIDE boundaries are retained. PLAYER_KILL denotes death of the target. UNCONSCIOUS and CONSCIOUS remain state events, not invented session resets. ADM source changes are evidence gaps/boundaries, not proof of a server restart. Missing connect/death evidence, vehicles and delayed transport remain possible. No movement detector is active.

## Persistence and API

Migration 0048 adds the scoped immutable evidence table and indexes without altering existing killfeed tables. No historical hit backfill is claimed and retention is not silently applied.

Both CASE_EVIDENCE_ENABLED=true and CASE_EVIDENCE_SERVER_IDS=<comma-separated internal game_servers IDs> are required to attach collection. An empty or malformed allowlist fails closed. Server IDs are from the scoped game_servers table, not Nitrado's provider service ID. Restart the server worker after changing these environment variables. A disabled collector does not imply zero hits.

GET .../admin/anti-cheat/evidence requires PLAYER_LOCATION_VIEW (Administrator) because detailed coordinates are sensitive. Supports playerId, before, limit 1–100, and returns source pseudonym/offset and SHA-256 line hash, clock, ingestion time, names, internal IDs, nullable combat fields and positions. Every query scopes both guild and server and reads are audited. Overview hit totals use ingestion time.

## QA

Build, vet, unit, race and disposable-Postgres integration tests. Required scenarios: same-text distinct hits; replay idempotence; offset conflict rejection; mount alias equivalence; retry after persistence failure; cross-installation isolation; permission gating; incomplete coverage labelled accurately.

C.A.S.E. does not infer Cronus/XIM, shots missed, or continuous movement from these observations.