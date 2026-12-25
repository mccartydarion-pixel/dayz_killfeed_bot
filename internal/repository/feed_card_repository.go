package repository

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// FeedCard is one row of the immediate-mode feed journal (migration 0057,
// discord_feed_cards). Embed is the card's JSON exactly as it is sent to
// Discord. MessageID is empty until Discord confirms the post.
type FeedCard struct {
	Nonce      string
	Embed      []byte
	DetectedAt time.Time
	EnqueuedAt time.Time
	ChannelID  string
	MessageID  string
	PostedAt   time.Time
	// Owed, when set, names the stored event this card is owed to (discord_feed_owed_cards):
	// RecordClaim records the card only by removing that row. Never stored on the card's row.
	Owed *OwedCardKey
}

// Kinds of event a card can be owed to (discord_feed_owed_cards.event_kind).
const (
	OwedCardKill  = "KILL"
	OwedCardDeath = "DEATH"
)

// OwedCardKey names one row of discord_feed_owed_cards (migration 0149): the stored kill or
// death, by the fingerprint its row carries, whose card has no delivery record yet.
type OwedCardKey struct {
	GuildID int64
	Kind    string
	Ref     string
}

// OwedCard is one card still owed: a stored event whose card was never recorded. Card is the
// snapshot the event's writer stored with it (killfeed.CardSnapshot). Age is measured by the
// database's clock, the one that stamped CreatedAt.
type OwedCard struct {
	Key       OwedCardKey
	ServerID  int64
	Card      []byte
	CreatedAt time.Time
	Age       time.Duration
}

// FeedCardRepository persists the feed journal. Every write is keyed by
// (feed_key, nonce) or (feed_key, message_id), so it only ever touches the
// calling feed's own cards.
type FeedCardRepository struct{ pool *pgxpool.Pool }

func NewFeedCardRepository(pool *pgxpool.Pool) *FeedCardRepository {
	return &FeedCardRepository{pool: pool}
}

// Record journals queued cards. Re-recording a nonce is a no-op.
func (r *FeedCardRepository) Record(ctx context.Context, feedKey string, cards []FeedCard) error {
	for _, c := range cards {
		if _, err := r.pool.Exec(ctx, `
INSERT INTO discord_feed_cards(feed_key, nonce, embed, detected_at, enqueued_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (feed_key, nonce) DO NOTHING`,
			feedKey, c.Nonce, c.Embed, nullTime(c.DetectedAt), c.EnqueuedAt); err != nil {
			return err
		}
	}
	return nil
}

// RecordClaim journals one card that is owed to a stored event (c.Owed), and removes the owed
// row, in one statement: the card is recorded if and only if this statement removed the row.
// claimed is false when the row was not there - another process recorded the event's card, or
// the event's card was given up on purpose - and then nothing was written and the caller must
// not post the card. Recording the same nonce again (a first attempt whose answer was lost)
// reports claimed: the card is this caller's.
func (r *FeedCardRepository) RecordClaim(ctx context.Context, feedKey string, c FeedCard) (claimed bool, err error) {
	if c.Owed == nil {
		return true, r.Record(ctx, feedKey, []FeedCard{c})
	}
	tag, err := r.pool.Exec(ctx, `
WITH owed AS (
    DELETE FROM discord_feed_owed_cards WHERE guild_id=$6 AND event_kind=$7 AND event_ref=$8 RETURNING 1
)
INSERT INTO discord_feed_cards(feed_key, nonce, embed, detected_at, enqueued_at)
SELECT $1, $2, $3::jsonb, $4::timestamptz, $5::timestamptz FROM owed
ON CONFLICT (feed_key, nonce) DO NOTHING`,
		feedKey, c.Nonce, c.Embed, nullTime(c.DetectedAt), c.EnqueuedAt, c.Owed.GuildID, c.Owed.Kind, c.Owed.Ref)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 1 {
		return true, nil
	}
	// Nothing written: the owed row was gone. It is this caller's card all the same when an
	// earlier attempt of this very card (same nonce) did the claim and only its answer was lost.
	err = r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM discord_feed_cards WHERE feed_key=$1 AND nonce=$2)`, feedKey, c.Nonce).Scan(&claimed)
	return claimed, err
}

// OwedCards returns up to limit cards still owed for one server, oldest first, that have been
// owed for at least minAge (an event being stored right now by a live process is left to it).
func (r *FeedCardRepository) OwedCards(ctx context.Context, guildID, serverID int64, minAge time.Duration, limit int) ([]OwedCard, error) {
	rows, err := r.pool.Query(ctx, `
SELECT event_kind, event_ref, card, created_at, EXTRACT(EPOCH FROM (NOW() - created_at))::float8
FROM discord_feed_owed_cards
WHERE guild_id=$1 AND server_id=$2 AND created_at <= NOW() - make_interval(secs => $3)
ORDER BY id LIMIT $4`, guildID, serverID, minAge.Seconds(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OwedCard
	for rows.Next() {
		c := OwedCard{Key: OwedCardKey{GuildID: guildID}, ServerID: serverID}
		var age float64
		if err := rows.Scan(&c.Key.Kind, &c.Key.Ref, &c.Card, &c.CreatedAt, &age); err != nil {
			return nil, err
		}
		c.Age = time.Duration(age * float64(time.Second))
		out = append(out, c)
	}
	return out, rows.Err()
}

// SettleOwed removes an owed row without a card: the event's card was not made on purpose, was
// posted without a record, or is too old to post. settled is false when the row was not there.
func (r *FeedCardRepository) SettleOwed(ctx context.Context, key OwedCardKey) (settled bool, err error) {
	tag, err := r.pool.Exec(ctx, `DELETE FROM discord_feed_owed_cards WHERE guild_id=$1 AND event_kind=$2 AND event_ref=$3`, key.GuildID, key.Kind, key.Ref)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// MarkPosted records Discord's confirmation of a card.
func (r *FeedCardRepository) MarkPosted(ctx context.Context, feedKey, nonce, channelID, messageID string, at time.Time) error {
	_, err := r.pool.Exec(ctx, `
UPDATE discord_feed_cards SET channel_id=$3, message_id=$4, posted_at=$5
WHERE feed_key=$1 AND nonce=$2`, feedKey, nonce, channelID, messageID, at)
	return err
}

// MarkRemoved records that cards left the channel (deleted, already gone, or
// cleanup abandoned after bounded retries).
func (r *FeedCardRepository) MarkRemoved(ctx context.Context, feedKey string, messageIDs []string, at time.Time) error {
	if len(messageIDs) == 0 {
		return nil
	}
	_, err := r.pool.Exec(ctx, `
UPDATE discord_feed_cards SET removed_at=$3
WHERE feed_key=$1 AND message_id = ANY($2) AND removed_at IS NULL`, feedKey, messageIDs, at)
	return err
}

// MarkDropped records cards that will never be posted, with the reason.
func (r *FeedCardRepository) MarkDropped(ctx context.Context, feedKey string, nonces []string, reason string, at time.Time) error {
	if len(nonces) == 0 {
		return nil
	}
	_, err := r.pool.Exec(ctx, `
UPDATE discord_feed_cards SET dropped_at=$3, drop_reason=$4
WHERE feed_key=$1 AND nonce = ANY($2) AND dropped_at IS NULL AND removed_at IS NULL`, feedKey, nonces, at, reason)
	return err
}

// Open returns the feed's cards that are still queued or still shown, in
// queue order.
func (r *FeedCardRepository) Open(ctx context.Context, feedKey string) ([]FeedCard, error) {
	rows, err := r.pool.Query(ctx, `
SELECT nonce, embed, detected_at, enqueued_at, COALESCE(channel_id, ''), COALESCE(message_id, ''), posted_at
FROM discord_feed_cards
WHERE feed_key=$1 AND removed_at IS NULL AND dropped_at IS NULL
ORDER BY id`, feedKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FeedCard
	for rows.Next() {
		var c FeedCard
		var detected, posted *time.Time
		if err := rows.Scan(&c.Nonce, &c.Embed, &detected, &c.EnqueuedAt, &c.ChannelID, &c.MessageID, &posted); err != nil {
			return nil, err
		}
		if detected != nil {
			c.DetectedAt = *detected
		}
		if posted != nil {
			c.PostedAt = *posted
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Purge deletes closed cards (removed or dropped) enqueued before cutoff, and owed rows written
// before it: an owed row that old is far past the replay window and belongs to a server no
// worker looks after any more (a worker expires its own server's rows itself).
func (r *FeedCardRepository) Purge(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := r.pool.Exec(ctx, `
DELETE FROM discord_feed_cards
WHERE enqueued_at < $1 AND (removed_at IS NOT NULL OR dropped_at IS NOT NULL)`, cutoff)
	if err != nil {
		return 0, err
	}
	owed, err := r.pool.Exec(ctx, `DELETE FROM discord_feed_owed_cards WHERE created_at < $1`, cutoff)
	if err != nil {
		return tag.RowsAffected(), err
	}
	return tag.RowsAffected() + owed.RowsAffected(), nil
}

func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
