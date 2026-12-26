package database

// FeedAttemptSQL (migration 0150, Phase 2.1) lets a card's journal row say which send attempt the
// card is pinned to: the message the feed was about to create when it last sent the card - the
// nonce Discord knows that message by, the card's place in it, how many cards it holds, the
// channel and sender it went to, the process that recorded it and when
// (repository.FeedCardRepository.RecordAttempt, discord/feed_attempt.go).
//
// The feed writes it before the request is made. A process that takes the card over - after a
// crash, a restart or a deploy - then knows that the card may be in the channel and as exactly
// which message, and sends it only as that same message (whose nonce returns the message if it
// exists) or settles it with the message's other cards. Before this, that knowledge lived in the
// sending process only, and a card could be credited to, or sent again beside, a message whose
// cards nobody could name.
//
// attempt_aware is true on rows written by a build that records attempts: such a row without an
// attempt was never sent. NULL (every existing row, and every row a build before this one
// writes) says nothing either way, and such a card is sent alone under its own nonce.
//
// Additive only: eight nullable columns without a default on one table. No row is rewritten or
// backfilled, no index or constraint is added or changed. A binary from before this migration
// names the columns it reads and writes and never sees these; rows it writes carry NULL in all
// of them.
//
// Lock impact: ALTER TABLE ... ADD COLUMN of nullable columns without a default changes the
// catalog only; it takes an ACCESS EXCLUSIVE lock on discord_feed_cards for the length of this
// migration's transaction (milliseconds) and does not scan or rewrite the table. So that the
// request for that lock cannot queue behind a long transaction and hold back every reader and
// writer of the table meanwhile, the transaction gives up after lock_timeout (1.5 seconds, under
// the 2 seconds a card's producer waits for its journal write): the migration then fails,
// nothing is changed, and the next start tries again.
//
// Rollback: none is needed for a binary rollback (see above). To remove the columns:
// ALTER TABLE discord_feed_cards DROP COLUMN attempt_nonce, DROP COLUMN attempt_pos, ... - only
// with no build that records attempts running.
const FeedAttemptSQL = `
SET LOCAL lock_timeout = '1500ms';
ALTER TABLE discord_feed_cards
    ADD COLUMN IF NOT EXISTS attempt_nonce      TEXT,
    ADD COLUMN IF NOT EXISTS attempt_pos        SMALLINT,
    ADD COLUMN IF NOT EXISTS attempt_size       SMALLINT,
    ADD COLUMN IF NOT EXISTS attempt_channel_id TEXT,
    ADD COLUMN IF NOT EXISTS attempt_sender     TEXT,
    ADD COLUMN IF NOT EXISTS attempt_owner      TEXT,
    ADD COLUMN IF NOT EXISTS attempt_at         TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS attempt_aware      BOOLEAN;
`
