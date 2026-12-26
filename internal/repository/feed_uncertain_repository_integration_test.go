//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Migration 0152 on PostgreSQL: the uncertain mark on waiting cards and the owner-scoped release
// of an attempt Discord refused.
func TestP22FeedUncertainMark(t *testing.T) {
	db := saasIntegrationDB(t)
	ctx := context.Background()
	r := NewFeedCardRepository(db.Pool)
	key := fmt.Sprintf("KILLFEED:p22-%d", time.Now().UnixNano())
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := r.Record(ctx, key, p21Cards(now, "a", "b", "c", "d")); err != nil {
		t.Fatal(err)
	}
	for n, c := range p21Open(t, r, key) {
		if !c.UncertainAt.IsZero() || c.UncertainReason != "" {
			t.Fatalf("card %s after Record carries an uncertain mark: %+v", n, c)
		}
	}
	// Posted, dropped and removed cards are not touched; waiting ones are.
	if err := r.MarkPosted(ctx, key, "c", "ch", "m1", now); err != nil {
		t.Fatal(err)
	}
	if err := r.MarkDropped(ctx, key, []string{"d"}, "REJECTED", now); err != nil {
		t.Fatal(err)
	}
	if err := r.MarkUncertain(ctx, key, []string{"a", "c", "d", "not-there"}, "PRIOR_GROUP_UNPROVEN", now); err != nil {
		t.Fatal(err)
	}
	open := p21Open(t, r, key)
	if a := open["a"]; !a.UncertainAt.Equal(now) || a.UncertainReason != "PRIOR_GROUP_UNPROVEN" {
		t.Fatalf("a: %+v", a)
	}
	if b := open["b"]; !b.UncertainAt.IsZero() || b.UncertainReason != "" {
		t.Fatalf("a card that was not named was marked: %+v", b)
	}
	if c := open["c"]; !c.UncertainAt.IsZero() || c.UncertainReason != "" {
		t.Fatalf("a posted card was marked: %+v", c)
	}
	var dropped int
	if err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM discord_feed_cards WHERE feed_key=$1 AND nonce='d' AND uncertain_at IS NOT NULL`, key).Scan(&dropped); err != nil || dropped != 0 {
		t.Fatalf("a dropped card was marked (%d, err %v)", dropped, err)
	}
	// The first time stands, the reason is the latest; another feed's cards are never touched.
	later := now.Add(time.Minute)
	if err := r.MarkUncertain(ctx, key, []string{"a"}, "LOOK_INCONCLUSIVE", later); err != nil {
		t.Fatal(err)
	}
	if err := r.MarkUncertain(ctx, key+"-other", []string{"b"}, "LOOK_INCONCLUSIVE", later); err != nil {
		t.Fatal(err)
	}
	open = p21Open(t, r, key)
	if a := open["a"]; !a.UncertainAt.Equal(now) || a.UncertainReason != "LOOK_INCONCLUSIVE" {
		t.Fatalf("a after a second mark: %+v", a)
	}
	if b := open["b"]; !b.UncertainAt.IsZero() {
		t.Fatalf("a mark under another feed key reached this feed: %+v", b)
	}
	if err := r.MarkUncertain(ctx, key, nil, "X", now); err != nil {
		t.Fatalf("no cards: %v", err)
	}
	// The mark stays through a confirmation: the row is then posted, and no longer waiting.
	if err := r.MarkPosted(ctx, key, "a", "ch", "m2", later); err != nil {
		t.Fatal(err)
	}
	if a := p21Open(t, r, key)["a"]; a.MessageID != "m2" {
		t.Fatalf("a marked card could not be confirmed: %+v", a)
	}
}

func TestP22ReleaseRefusedAttemptIsOwnerScoped(t *testing.T) {
	db := saasIntegrationDB(t)
	ctx := context.Background()
	r := NewFeedCardRepository(db.Pool)
	key := fmt.Sprintf("KILLFEED:p22r-%d", time.Now().UnixNano())
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := r.Record(ctx, key, p21Cards(now, "a", "b", "c", "d", "e")); err != nil {
		t.Fatal(err)
	}
	mine := FeedAttempt{Nonce: "a", Members: []string{"a", "b"}, ChannelID: "ch", Sender: "bot:1", Owner: "p1", At: now}
	theirs := FeedAttempt{Nonce: "c", Members: []string{"c", "d"}, ChannelID: "ch", Sender: "bot:1", Owner: "p2", At: now}
	for _, a := range []FeedAttempt{mine, theirs} {
		if ok, err := r.RecordAttempt(ctx, key, a, false); err != nil || !ok {
			t.Fatalf("attempt %s: %v %v", a.Nonce, ok, err)
		}
	}
	// Another owner's attempt is left alone, whoever asks.
	if n, err := r.ReleaseRefusedAttempt(ctx, key, "c", "p1"); err != nil || n != 0 {
		t.Fatalf("released %d rows of another owner's attempt (err %v)", n, err)
	}
	if n, err := r.ReleaseRefusedAttempt(ctx, key, "a", ""); err != nil || n != 0 {
		t.Fatalf("released %d rows without an owner (err %v)", n, err)
	}
	if n, err := r.ReleaseRefusedAttempt(ctx, key+"-other", "a", "p1"); err != nil || n != 0 {
		t.Fatalf("released %d rows under another feed key (err %v)", n, err)
	}
	open := p21Open(t, r, key)
	if open["a"].AttemptNonce != "a" || open["c"].AttemptNonce != "c" || open["d"].AttemptNonce != "c" {
		t.Fatalf("an attempt was released that must stand: %+v", open)
	}
	// A card of the attempt that is already posted keeps its record.
	if err := r.MarkPosted(ctx, key, "b", "ch", "m1", now); err != nil {
		t.Fatal(err)
	}
	n, err := r.ReleaseRefusedAttempt(ctx, key, "a", "p1")
	if err != nil || n != 1 {
		t.Fatalf("released %d rows (err %v), want the one waiting card", n, err)
	}
	open = p21Open(t, r, key)
	if a := open["a"]; a.AttemptNonce != "" || a.AttemptSize != 0 || a.AttemptOwner != "" || !a.AttemptAt.IsZero() || !a.AttemptAware {
		t.Fatalf("a after the release: %+v; want a row that says it was never sent", a)
	}
	if b := open["b"]; b.AttemptNonce != "a" || b.MessageID != "m1" {
		t.Fatalf("a posted card lost its record: %+v", b)
	}
	if open["c"].AttemptNonce != "c" || open["e"].AttemptNonce != "" {
		t.Fatalf("other cards changed: %+v", open)
	}
	// The released card can be pinned again, by anyone.
	if ok, err := r.RecordAttempt(ctx, key, FeedAttempt{Nonce: "a", Members: []string{"a"}, ChannelID: "ch", Owner: "p3", At: now}, false); err != nil || !ok {
		t.Fatalf("a released card could not be pinned again: %v %v", ok, err)
	}
}
