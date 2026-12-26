//go:build integration

package repository

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

func p21Cards(now time.Time, nonces ...string) []FeedCard {
	out := make([]FeedCard, len(nonces))
	for i, n := range nonces {
		out[i] = FeedCard{Nonce: n, Embed: []byte(`{"title":"synthetic"}`), EnqueuedAt: now}
	}
	return out
}

func p21Open(t *testing.T, r *FeedCardRepository, key string) map[string]FeedCard {
	t.Helper()
	open, err := r.Open(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]FeedCard{}
	for _, c := range open {
		out[c.Nonce] = c
	}
	return out
}

// The attempt record of migration 0150, on PostgreSQL: all-or-none pinning, the order kept,
// re-recording, refusal of a second group under the same or another nonce, takeover, release,
// and what Open tells the next process.
func TestP21FeedAttemptRecord(t *testing.T) {
	db := saasIntegrationDB(t)
	ctx := context.Background()
	r := NewFeedCardRepository(db.Pool)
	key := fmt.Sprintf("KILLFEED:p21-%d", time.Now().UnixNano())
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := r.Record(ctx, key, p21Cards(now, "a", "b", "c", "d")); err != nil {
		t.Fatal(err)
	}
	for n, c := range p21Open(t, r, key) {
		if !c.AttemptAware || c.AttemptNonce != "" {
			t.Fatalf("card %s after Record: aware %v attempt %q; want a row that says it was never sent", n, c.AttemptAware, c.AttemptNonce)
		}
	}
	first := FeedAttempt{Nonce: "a", Members: []string{"a", "b"}, ChannelID: "ch", Sender: "bot:1", Owner: "p1", At: now}
	if ok, err := r.RecordAttempt(ctx, key, first, false); err != nil || !ok {
		t.Fatalf("first attempt: %v %v", ok, err)
	}
	open := p21Open(t, r, key)
	if a, b := open["a"], open["b"]; a.AttemptNonce != "a" || a.AttemptPos != 0 || a.AttemptSize != 2 || b.AttemptNonce != "a" || b.AttemptPos != 1 ||
		b.AttemptSize != 2 || a.AttemptChannelID != "ch" || a.AttemptSender != "bot:1" || a.AttemptOwner != "p1" || !a.AttemptAt.Equal(now) {
		t.Fatalf("after the first attempt: a %+v b %+v", a, b)
	}
	if open["c"].AttemptNonce != "" {
		t.Fatal("a card outside the attempt was pinned")
	}
	// The same attempt again (a retry by the same or another process): accepted, nothing moves.
	if ok, err := r.RecordAttempt(ctx, key, first, false); err != nil || !ok {
		t.Fatalf("the same attempt again: %v %v", ok, err)
	}
	// The production overlap: [a c] under a's nonce while [a b] is recorded. Refused, and c is
	// not pinned (all or none).
	if ok, err := r.RecordAttempt(ctx, key, FeedAttempt{Nonce: "a", Members: []string{"a", "c"}, ChannelID: "ch", Owner: "p2", At: now}, false); err != nil || ok {
		t.Fatalf("a second group under the nonce was recorded: %v %v", ok, err)
	}
	// A reordered, a shorter and a longer group under the nonce: refused.
	for _, members := range [][]string{{"b", "a"}, {"a"}, {"a", "b", "c"}} {
		if ok, err := r.RecordAttempt(ctx, key, FeedAttempt{Nonce: members[0], Members: members, ChannelID: "ch", Owner: "p2", At: now}, false); err != nil || ok {
			t.Fatalf("group %v was recorded over [a b]: %v %v", members, ok, err)
		}
	}
	// A pinned card at the head of another group under its own nonce: refused.
	if ok, err := r.RecordAttempt(ctx, key, FeedAttempt{Nonce: "b", Members: []string{"b", "c"}, ChannelID: "ch", Owner: "p2", At: now}, false); err != nil || ok {
		t.Fatalf("[b c] was recorded while b belongs to [a b]: %v %v", ok, err)
	}
	if got := p21Open(t, r, key); got["c"].AttemptNonce != "" || got["a"].AttemptSize != 2 || got["a"].AttemptOwner != "p1" {
		t.Fatalf("a refused attempt wrote something: %+v", got)
	}
	// A card this feed does not hold, or one already posted: refused.
	if ok, err := r.RecordAttempt(ctx, key, FeedAttempt{Nonce: "c", Members: []string{"c", "zz"}, Owner: "p1", At: now}, false); err != nil || ok {
		t.Fatalf("an attempt with an unknown card: %v %v", ok, err)
	}
	// Free cards: recorded.
	if ok, err := r.RecordAttempt(ctx, key, FeedAttempt{Nonce: "c", Members: []string{"c", "d"}, ChannelID: "ch", Owner: "p2", At: now}, false); err != nil || !ok {
		t.Fatalf("[c d]: %v %v", ok, err)
	}
	// A process may give up its own attempt (a group Discord refused goes out card by card):
	// p2 pins c alone, and d - the rest of what it replaced - is free again. p1 may not.
	if ok, err := r.RecordAttempt(ctx, key, FeedAttempt{Nonce: "d", Members: []string{"d"}, ChannelID: "ch", Owner: "p1", At: now}, false); err != nil || ok {
		t.Fatalf("another process replaced [c d]: %v %v", ok, err)
	}
	if ok, err := r.RecordAttempt(ctx, key, FeedAttempt{Nonce: "c", Members: []string{"c"}, ChannelID: "ch", Owner: "p2", At: now}, false); err != nil || !ok {
		t.Fatalf("the owner could not replace its own attempt: %v %v", ok, err)
	}
	if got := p21Open(t, r, key); got["c"].AttemptSize != 1 || got["d"].AttemptNonce != "" {
		t.Fatalf("after the owner replaced [c d] by [c]: c %+v d %+v", got["c"], got["d"])
	}
	if ok, err := r.RecordAttempt(ctx, key, FeedAttempt{Nonce: "c", Members: []string{"c", "d"}, ChannelID: "ch", Owner: "p2", At: now}, false); err != nil || !ok {
		t.Fatalf("[c d] again by its owner: %v %v", ok, err)
	}
	// Takeover: a process that inherited broken pins may replace them.
	if ok, err := r.RecordAttempt(ctx, key, FeedAttempt{Nonce: "d", Members: []string{"d"}, ChannelID: "ch", Owner: "p3", At: now}, true); err != nil || !ok {
		t.Fatalf("takeover of d: %v %v", ok, err)
	}
	if d := p21Open(t, r, key)["d"]; d.AttemptNonce != "d" || d.AttemptSize != 1 || d.AttemptOwner != "p3" {
		t.Fatalf("d after the takeover: %+v", d)
	}
	// Release everything of [a b] except a: b is free again, a keeps its pin.
	if err := r.ReleaseAttempt(ctx, key, "a", []string{"a"}); err != nil {
		t.Fatal(err)
	}
	open = p21Open(t, r, key)
	if open["a"].AttemptNonce != "a" || open["b"].AttemptNonce != "" || !open["b"].AttemptAt.IsZero() || open["c"].AttemptNonce != "c" {
		t.Fatalf("after the release: %+v", open)
	}
	// A posted card keeps its pin through a release (the record of what was sent), and cannot
	// be pinned again.
	if err := r.MarkPosted(ctx, key, "a", "ch", "m1", now); err != nil {
		t.Fatal(err)
	}
	if err := r.ReleaseAttempt(ctx, key, "a", nil); err != nil {
		t.Fatal(err)
	}
	if a := p21Open(t, r, key)["a"]; a.AttemptNonce != "a" || a.MessageID != "m1" {
		t.Fatalf("a posted card lost its attempt: %+v", a)
	}
	if ok, err := r.RecordAttempt(ctx, key, FeedAttempt{Nonce: "a", Members: []string{"a", "b"}, Owner: "p1", At: now}, true); err != nil || ok {
		t.Fatalf("a posted card was pinned again: %v %v", ok, err)
	}
	// Another feed's rows with the same nonces are untouched by all of the above.
	other := key + "-other"
	if err := r.Record(ctx, other, p21Cards(now, "a", "b")); err != nil {
		t.Fatal(err)
	}
	if err := r.ReleaseAttempt(ctx, other, "a", nil); err != nil {
		t.Fatal(err)
	}
	if a := p21Open(t, r, key)["a"]; a.AttemptNonce != "a" {
		t.Fatal("a release on another feed reached this one")
	}
	_, _ = db.Pool.Exec(ctx, `DELETE FROM discord_feed_cards WHERE feed_key = ANY($1)`, []string{key, other})
}

// Two processes pin overlapping groups at the same moment, many times: exactly one of [h x] and
// [h y] is recorded, never both and never a mixture, and neither call deadlocks.
func TestP21FeedAttemptRecordRace(t *testing.T) {
	db := saasIntegrationDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	r := NewFeedCardRepository(db.Pool)
	now := time.Now().UTC().Truncate(time.Microsecond)
	base := fmt.Sprintf("KILLFEED:p21race-%d", time.Now().UnixNano())
	const rounds = 60
	for i := 0; i < rounds; i++ {
		key := fmt.Sprintf("%s-%d", base, i)
		if err := r.Record(ctx, key, p21Cards(now, "h", "x", "y")); err != nil {
			t.Fatal(err)
		}
		groups := [][]string{{"h", "x"}, {"h", "y"}}
		oks := make([]bool, 2)
		errs := make([]error, 2)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for g := range groups {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				<-start
				oks[g], errs[g] = r.RecordAttempt(ctx, key, FeedAttempt{Nonce: "h", Members: groups[g], ChannelID: "ch", Owner: fmt.Sprint("p", g), At: now}, false)
			}(g)
		}
		close(start)
		wg.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("round %d: %v / %v", i, errs[0], errs[1])
		}
		if oks[0] == oks[1] {
			t.Fatalf("round %d: recorded %v and %v, want exactly one", i, oks[0], oks[1])
		}
		open := p21Open(t, r, key)
		won, lost := "x", "y"
		if oks[1] {
			won, lost = "y", "x"
		}
		if open["h"].AttemptSize != 2 || open[won].AttemptNonce != "h" || open[won].AttemptPos != 1 || open[lost].AttemptNonce != "" {
			t.Fatalf("round %d: %+v", i, open)
		}
	}
	_, _ = db.Pool.Exec(ctx, `DELETE FROM discord_feed_cards WHERE feed_key LIKE $1`, base+"%")
}
