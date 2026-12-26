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

	// The send attempt the card is pinned to (migration 0150), read by Open; empty when the card
	// was never sent by a build that records attempts. AttemptNonce is the nonce Discord knows
	// the attempt's message by (its first card's), AttemptPos the card's place in it (from 0),
	// AttemptSize how many cards it holds, AttemptChannelID where it was first sent,
	// AttemptSender who was to send it ("bot:<id>", "hook:<id>"), AttemptOwner the process that
	// recorded it and AttemptAt when.
	AttemptNonce     string
	AttemptPos       int
	AttemptSize      int
	AttemptChannelID string
	AttemptSender    string
	AttemptOwner     string
	AttemptAt        time.Time
	// AttemptAware is true for a row written by a build that records attempts: such a row
	// without an attempt was never sent. A row of an older build says nothing either way.
	AttemptAware bool
	// UncertainAt and UncertainReason (migration 0152): set on a waiting card that may already be
	// in the channel in a way nothing recorded can prove or rule out (MarkUncertain). Such a card
	// is never sent again on a guess, whichever process holds it. Zero and "" on every other row.
	UncertainAt     time.Time
	UncertainReason string
}

// FeedAttempt is one message a feed is about to try to create: the cards it holds, in order.
type FeedAttempt struct {
	Nonce     string
	Members   []string
	ChannelID string
	Sender    string
	Owner     string
	At        time.Time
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
INSERT INTO discord_feed_cards(feed_key, nonce, embed, detected_at, enqueued_at, attempt_aware)
VALUES ($1, $2, $3, $4, $5, TRUE)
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
INSERT INTO discord_feed_cards(feed_key, nonce, embed, detected_at, enqueued_at, attempt_aware)
SELECT $1, $2, $3::jsonb, $4::timestamptz, $5::timestamptz, TRUE FROM owed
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

// RecordAttempt pins the waiting cards a.Members, in that order, to the send attempt a - all of
// them or none, in one transaction. recorded is false, and nothing is written, when one of them
// is not waiting any more (posted, removed, dropped or unknown to this feed) or is pinned to
// another process's attempt, or when only some of them are pinned by another process; with
// takeover an attempt another process recorded is replaced, and a process may always replace an
// attempt of its own (a.Owner). Recording the
// same attempt again changes nothing but its channel, sender, owner and time.
func (r *FeedCardRepository) RecordAttempt(ctx context.Context, feedKey string, a FeedAttempt, takeover bool) (recorded bool, err error) {
	if len(a.Members) == 0 || len(a.Members) > 32000 {
		return false, nil
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The rows are locked in id order, so two feeds pinning overlapping cards wait for each
	// other instead of deadlocking, and the second sees what the first wrote.
	rows, err := tx.Query(ctx, `
SELECT nonce, COALESCE(attempt_nonce, ''), COALESCE(attempt_pos, 0), COALESCE(attempt_size, 0), COALESCE(attempt_owner, '')
FROM discord_feed_cards
WHERE feed_key=$1 AND nonce = ANY($2) AND message_id IS NULL AND removed_at IS NULL AND dropped_at IS NULL
ORDER BY id FOR UPDATE`, feedKey, a.Members)
	if err != nil {
		return false, err
	}
	type pin struct {
		nonce, owner string
		pos, size    int
	}
	waiting := map[string]pin{}
	for rows.Next() {
		var nonce string
		var p pin
		if err := rows.Scan(&nonce, &p.nonce, &p.pos, &p.size, &p.owner); err != nil {
			rows.Close()
			return false, err
		}
		waiting[nonce] = p
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	// Either no card of the group is pinned yet, or every one is pinned to this very attempt. A
	// group that mixes pinned and free cards is a second group under a nonce Discord may already
	// know ([A B] recorded, [A C] asked for): refused - unless every pin in the way is this
	// process's own (it gave that attempt up: a group Discord refused goes out card by card).
	pinned, same, foreign := 0, 0, 0
	var replaced []string
	for pos, nonce := range a.Members {
		p, ok := waiting[nonce]
		if !ok {
			return false, nil
		}
		if p.nonce != "" {
			pinned++
			if p.nonce == a.Nonce && p.pos == pos && p.size == len(a.Members) {
				same++
			} else if p.owner == a.Owner && a.Owner != "" {
				replaced = append(replaced, p.nonce) // an attempt of the caller's own that it gives up
			}
			if p.owner != a.Owner || a.Owner == "" {
				foreign++
			}
		}
	}
	if !takeover && pinned > 0 && same != len(a.Members) && foreign > 0 {
		return false, nil
	}
	if len(replaced) > 0 {
		// The other waiting cards of an attempt the caller gives up are no longer part of
		// anything. (An attempt of another process that is taken over card by card keeps its
		// record on its other cards: that message may still exist.)
		if _, err := tx.Exec(ctx, `
UPDATE discord_feed_cards
SET attempt_nonce=NULL, attempt_pos=NULL, attempt_size=NULL, attempt_channel_id=NULL, attempt_sender=NULL, attempt_owner=NULL, attempt_at=NULL
WHERE feed_key=$1 AND attempt_nonce = ANY($2) AND attempt_owner=$4 AND message_id IS NULL AND NOT (nonce = ANY($3))`, feedKey, replaced, a.Members, a.Owner); err != nil {
			return false, err
		}
	}
	if _, err := tx.Exec(ctx, `
UPDATE discord_feed_cards c
SET attempt_nonce=$2, attempt_pos=(m.ord-1)::smallint, attempt_size=$4, attempt_channel_id=$5, attempt_sender=$6, attempt_owner=$7, attempt_at=$8
FROM unnest($3::text[]) WITH ORDINALITY AS m(nonce, ord)
WHERE c.feed_key=$1 AND c.nonce=m.nonce`, feedKey, a.Nonce, a.Members, len(a.Members), a.ChannelID, a.Sender, a.Owner, a.At); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// ReleaseAttempt takes the attempt attemptNonce off every still waiting card of it except the
// cards except.
func (r *FeedCardRepository) ReleaseAttempt(ctx context.Context, feedKey, attemptNonce string, except []string) error {
	if except == nil {
		except = []string{}
	}
	_, err := r.pool.Exec(ctx, `
UPDATE discord_feed_cards
SET attempt_nonce=NULL, attempt_pos=NULL, attempt_size=NULL, attempt_channel_id=NULL, attempt_sender=NULL, attempt_owner=NULL, attempt_at=NULL
WHERE feed_key=$1 AND attempt_nonce=$2 AND message_id IS NULL AND NOT (nonce = ANY($3))`, feedKey, attemptNonce, except)
	return err
}

// ReleaseRefusedAttempt takes the attempt attemptNonce off its still waiting cards when owner
// recorded it: every request the owner made for it was refused by Discord with an answer, so
// nothing exists under that nonce and the cards are, again, cards that were never sent. An
// attempt another process recorded (or took over) is left alone - that process may have sent it.
// released is the rows changed.
func (r *FeedCardRepository) ReleaseRefusedAttempt(ctx context.Context, feedKey, attemptNonce, owner string) (released int64, err error) {
	if attemptNonce == "" || owner == "" {
		return 0, nil
	}
	tag, err := r.pool.Exec(ctx, `
UPDATE discord_feed_cards
SET attempt_nonce=NULL, attempt_pos=NULL, attempt_size=NULL, attempt_channel_id=NULL, attempt_sender=NULL, attempt_owner=NULL, attempt_at=NULL
WHERE feed_key=$1 AND attempt_nonce=$2 AND attempt_owner=$3 AND message_id IS NULL AND removed_at IS NULL AND dropped_at IS NULL`, feedKey, attemptNonce, owner)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// MarkUncertain records on the still waiting cards nonces that they may already be in the
// channel, unprovably, and why (a short fixed reason code). The first time stands; the reason is
// the latest. A card that is posted, removed or dropped is not touched.
func (r *FeedCardRepository) MarkUncertain(ctx context.Context, feedKey string, nonces []string, reason string, at time.Time) error {
	if len(nonces) == 0 {
		return nil
	}
	_, err := r.pool.Exec(ctx, `
UPDATE discord_feed_cards SET uncertain_at=COALESCE(uncertain_at, $3), uncertain_reason=$4
WHERE feed_key=$1 AND nonce = ANY($2) AND message_id IS NULL AND removed_at IS NULL AND dropped_at IS NULL`, feedKey, nonces, at, reason)
	return err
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
SELECT nonce, embed, detected_at, enqueued_at, COALESCE(channel_id, ''), COALESCE(message_id, ''), posted_at,
       COALESCE(attempt_nonce, ''), COALESCE(attempt_pos, 0), COALESCE(attempt_size, 0), COALESCE(attempt_channel_id, ''),
       COALESCE(attempt_sender, ''), COALESCE(attempt_owner, ''), attempt_at, COALESCE(attempt_aware, FALSE),
       uncertain_at, COALESCE(uncertain_reason, '')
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
		var detected, posted, attempted, uncertain *time.Time
		if err := rows.Scan(&c.Nonce, &c.Embed, &detected, &c.EnqueuedAt, &c.ChannelID, &c.MessageID, &posted,
			&c.AttemptNonce, &c.AttemptPos, &c.AttemptSize, &c.AttemptChannelID, &c.AttemptSender, &c.AttemptOwner, &attempted, &c.AttemptAware,
			&uncertain, &c.UncertainReason); err != nil {
			return nil, err
		}
		if uncertain != nil {
			c.UncertainAt = *uncertain
		}
		if attempted != nil {
			c.AttemptAt = *attempted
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
