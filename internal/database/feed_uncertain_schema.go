package database

// FeedUncertainSQL (migration 0152, Phase 2.2) lets a waiting card's journal row say that the card
// may already be in the channel in a way nothing recorded can prove or rule out: it is not to be
// sent again on a guess (repository.FeedCardRepository.MarkUncertain, discord/feed_journal.go).
//
// Before this, that knowledge lived only in the memory of the process that had it. Such a card -
// one that may be inside a message another attempt made, or whose sends were answered again and
// again with nothing that proves them - had its attempt taken off its row, and after a restart
// the row read "written by a build that records attempts, never attempted": provably never sent.
// The next process could then send it a second time.
//
//	uncertain_at      when the card became uncertain
//	uncertain_reason  a short fixed reason code (discord/feed_attempt.go), never any text of a card
//
// NULL in both (every existing row, and every row a build before this one writes) says nothing:
// the row is read exactly as before.
//
// Additive only: two nullable columns without a default on one table. No row is rewritten or
// backfilled, no index or constraint is added or changed. A binary from before this migration
// names the columns it reads and writes and never sees these two; it treats a row that carries
// them as it treats every row today.
//
// Lock impact: as migration 0150 - ALTER TABLE ... ADD COLUMN of nullable columns without a
// default changes the catalog only, under an ACCESS EXCLUSIVE lock on discord_feed_cards held for
// milliseconds, without a scan or a rewrite. The transaction gives up after lock_timeout (1.5
// seconds, under the 2 seconds a card's producer waits for its journal write) instead of queueing
// behind a long transaction: the migration then fails, nothing is changed, and the next start
// tries again.
//
// Removing the columns (only with no build that writes them running):
// ALTER TABLE discord_feed_cards DROP COLUMN uncertain_at, DROP COLUMN uncertain_reason.
const FeedUncertainSQL = `
SET LOCAL lock_timeout = '1500ms';
ALTER TABLE discord_feed_cards
    ADD COLUMN IF NOT EXISTS uncertain_at     TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS uncertain_reason TEXT;
`
