//go:build integration

package repository_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// PH04b: the owed-card record on PostgreSQL (migration 0149; kill_repository.go,
// death_repository.go, feed_card_repository.go).

func owedRows(w *identityWorld) (n int) {
	w.t.Helper()
	if err := w.pool.QueryRow(w.ctx, `SELECT COUNT(*) FROM discord_feed_owed_cards WHERE guild_id=$1`, w.guildID).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

func journalRows(w *identityWorld, feedKey string) (n int) {
	w.t.Helper()
	if err := w.pool.QueryRow(w.ctx, `SELECT COUNT(*) FROM discord_feed_cards WHERE feed_key=$1`, feedKey).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

// The owed row is written by the statement that stores the event and only by it: with the
// event, never for a duplicate, never without a snapshot - and the event's rows are the same
// with and without it.
func TestOwedCardIsWrittenWithItsEvent(t *testing.T) {
	w := newIdentityWorld(t, "owed-write")
	cards := repository.NewFeedCardRepository(w.pool)

	// Without a snapshot: the statement of before, and no owed row.
	plain := w.kill("fp-plain", 0, f9BootA)
	if _, _, err := w.kills.InsertKillIdentified(w.ctx, plain); err != nil {
		t.Fatal(err)
	}
	plainDeath := w.death("fp-plain-death", 0, f9BootA)
	if _, err := w.deaths.InsertDeathIdentified(w.ctx, plainDeath); err != nil {
		t.Fatal(err)
	}
	if n := owedRows(w); n != 0 {
		t.Fatalf("%d owed rows without a snapshot", n)
	}

	// With one: the kill, its PvP victim death and the owed row, together.
	kill := w.kill("fp-owed", 0, f9BootA)
	kill.OwedCard = []byte(`{"v":1,"type":"PLAYER_KILL","weapon":"M4-A1"}`)
	killID, stored, err := w.kills.InsertKillIdentified(w.ctx, kill)
	if err != nil || killID == 0 {
		t.Fatalf("insert: id %d, %v", killID, err)
	}
	death := w.death("fp-owed-death", 0, f9BootA)
	death.OwedCard = []byte(`{"v":1,"type":"PLAYER_DEATH"}`)
	storedDeath, err := w.deaths.InsertDeathIdentified(w.ctx, death)
	if err != nil {
		t.Fatal(err)
	}
	w.wantCounts("two kills, two deaths", 2, 2)
	owed, err := cards.OwedCards(w.ctx, w.guildID, w.servers[0], 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(owed) != 2 || owed[0].Key != (repository.OwedCardKey{GuildID: w.guildID, Kind: repository.OwedCardKill, Ref: stored}) ||
		owed[1].Key != (repository.OwedCardKey{GuildID: w.guildID, Kind: repository.OwedCardDeath, Ref: storedDeath}) ||
		owed[0].ServerID != w.servers[0] || owed[0].CreatedAt.IsZero() || owed[0].Age < 0 || owed[0].Age > time.Minute {
		t.Fatalf("owed rows: %+v", owed)
	}
	if string(owed[0].Card) == "" || string(owed[1].Card) == "" {
		t.Fatalf("snapshots: %q / %q", owed[0].Card, owed[1].Card)
	}
	// Both rows of an event with a snapshot are column for column what they are without one.
	var differing int
	if err := w.pool.QueryRow(w.ctx, `
SELECT COUNT(*) FROM kills a, kills b WHERE a.guild_id=$1 AND b.guild_id=$1 AND a.event_fingerprint='fp-plain' AND b.event_fingerprint='fp-owed'
 AND (to_jsonb(a) - 'id' - 'event_fingerprint' - 'event_key_v2' - 'created_at') IS DISTINCT FROM (to_jsonb(b) - 'id' - 'event_fingerprint' - 'event_key_v2' - 'created_at')`, w.guildID).Scan(&differing); err != nil || differing != 0 {
		t.Fatalf("the kill stored with a snapshot differs from the one stored without (err %v)", err)
	}

	// The same events again: duplicates, and no second owed row.
	if _, _, err := w.kills.InsertKillIdentified(w.ctx, kill); !errors.Is(err, repository.ErrDuplicate) {
		t.Fatalf("second insert of the kill: %v", err)
	}
	if _, err := w.deaths.InsertDeathIdentified(w.ctx, death); !errors.Is(err, repository.ErrDuplicate) {
		t.Fatalf("second insert of the death: %v", err)
	}
	if n := owedRows(w); n != 2 {
		t.Fatalf("%d owed rows after the duplicates, want 2", n)
	}
	// A duplicate whose owed row is already gone (the card was recorded) gets no new one.
	if settled, err := cards.SettleOwed(w.ctx, owed[0].Key); err != nil || !settled {
		t.Fatalf("settle: %v, %v", settled, err)
	}
	if _, _, err := w.kills.InsertKillIdentified(w.ctx, kill); !errors.Is(err, repository.ErrDuplicate) {
		t.Fatalf("third insert of the kill: %v", err)
	}
	if n := owedRows(w); n != 1 {
		t.Fatalf("%d owed rows: a duplicate line brought back a closed owed row", n)
	}

	// The rows are found only for their own guild and server, and only when old enough.
	if other, err := cards.OwedCards(w.ctx, w.guildID, w.servers[1], 0, 10); err != nil || len(other) != 0 {
		t.Fatalf("server %d sees %d of server %d's rows (err %v)", w.servers[1], len(other), w.servers[0], err)
	}
	if young, err := cards.OwedCards(w.ctx, w.guildID, w.servers[0], time.Hour, 10); err != nil || len(young) != 0 {
		t.Fatalf("%d rows returned as an hour old (err %v)", len(young), err)
	}
	if _, err := w.pool.Exec(w.ctx, `UPDATE discord_feed_owed_cards SET created_at = NOW() - INTERVAL '2 hours' WHERE guild_id=$1`, w.guildID); err != nil {
		t.Fatal(err)
	}
	old, err := cards.OwedCards(w.ctx, w.guildID, w.servers[0], time.Hour, 10)
	if err != nil || len(old) != 1 || old[0].Age < 2*time.Hour-time.Minute || old[0].Age > 2*time.Hour+time.Minute {
		t.Fatalf("aged rows: %+v (err %v)", old, err)
	}

	// The read-only views of the stored events the card is rebuilt from.
	id, back, found, err := w.kills.KillCardContext(w.ctx, w.guildID, stored)
	if err != nil || !found || id != killID || back.KillerPlayerID != w.killer || back.VictimPlayerID != w.victim || back.ServerID != w.servers[0] || back.WeaponDisplay != "M4-A1" {
		t.Fatalf("kill context: id %d, %+v, found %v, err %v", id, back, found, err)
	}
	if _, _, found, err := w.kills.KillCardContext(w.ctx, w.guildID, "no-such-kill"); err != nil || found {
		t.Fatalf("an unknown kill: found %v, err %v", found, err)
	}
	backDeath, found, err := w.deaths.DeathCardContext(w.ctx, w.guildID, storedDeath)
	if err != nil || !found || backDeath.PlayerID != w.victim || backDeath.ServerID != w.servers[0] {
		t.Fatalf("death context: %+v, found %v, err %v", backDeath, found, err)
	}

	// Retention: the journal's purge removes owed rows older than its cutoff, whatever became of
	// their server.
	if _, err := cards.Purge(w.ctx, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := owedRows(w); n != 0 {
		t.Fatalf("%d owed rows survived the purge", n)
	}
}

// One card per owed row. Twenty connections claim the same event's card at once, each with its
// own card: exactly one is recorded, the others are told so and write nothing. The winner asking
// again (its answer was lost) is still the winner; a claim after the row was closed loses.
func TestOwedCardClaimIsExclusive(t *testing.T) {
	w := newIdentityWorld(t, "owed-claim")
	cards := repository.NewFeedCardRepository(w.pool)
	feedKey := fmt.Sprintf("KILLFEED:owed-%d", time.Now().UnixNano())
	t.Cleanup(func() { _, _ = w.pool.Exec(w.ctx, `DELETE FROM discord_feed_cards WHERE feed_key=$1`, feedKey) })

	for round := 0; round < 5; round++ {
		kill := w.kill(fmt.Sprintf("fp-claim-%d", round), 0, f9BootA)
		kill.OwedCard = []byte(`{"v":1,"type":"PLAYER_KILL"}`)
		_, stored, err := w.kills.InsertKillIdentified(w.ctx, kill)
		if err != nil {
			t.Fatal(err)
		}
		key := repository.OwedCardKey{GuildID: w.guildID, Kind: repository.OwedCardKill, Ref: stored}
		const claimers = 20
		var wg sync.WaitGroup
		start := make(chan struct{})
		won := make([]bool, claimers)
		errs := make([]error, claimers)
		for i := 0; i < claimers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				won[i], errs[i] = cards.RecordClaim(w.ctx, feedKey, repository.FeedCard{Nonce: fmt.Sprintf("r%d-c%d", round, i), Embed: []byte(`{"title":"card"}`), EnqueuedAt: time.Now(), Owed: &key})
			}(i)
		}
		close(start)
		wg.Wait()
		winners, winner := 0, -1
		for i := range won {
			if errs[i] != nil {
				t.Fatal(errs[i])
			}
			if won[i] {
				winners++
				winner = i
			}
		}
		if winners != 1 || journalRows(w, feedKey) != round+1 || owedRows(w) != 0 {
			t.Fatalf("round %d: %d winners, %d journal rows (want %d), %d owed rows", round, winners, journalRows(w, feedKey), round+1, owedRows(w))
		}
		again, err := cards.RecordClaim(w.ctx, feedKey, repository.FeedCard{Nonce: fmt.Sprintf("r%d-c%d", round, winner), Embed: []byte(`{"title":"card"}`), EnqueuedAt: time.Now(), Owed: &key})
		if err != nil || !again {
			t.Fatalf("the winner asking again: %v, %v", again, err)
		}
		late, err := cards.RecordClaim(w.ctx, feedKey, repository.FeedCard{Nonce: fmt.Sprintf("r%d-late", round), Embed: []byte(`{"title":"card"}`), EnqueuedAt: time.Now(), Owed: &key})
		if err != nil || late || journalRows(w, feedKey) != round+1 {
			t.Fatalf("a late claim: %v, %v, %d journal rows", late, err, journalRows(w, feedKey))
		}
	}

	// A claim against a row that was closed without a card records nothing.
	kill := w.kill("fp-claim-closed", 0, f9BootA)
	kill.OwedCard = []byte(`{"v":1,"type":"PLAYER_KILL"}`)
	_, stored, err := w.kills.InsertKillIdentified(w.ctx, kill)
	if err != nil {
		t.Fatal(err)
	}
	key := repository.OwedCardKey{GuildID: w.guildID, Kind: repository.OwedCardKill, Ref: stored}
	if settled, err := cards.SettleOwed(w.ctx, key); err != nil || !settled {
		t.Fatalf("settle: %v, %v", settled, err)
	}
	if settled, err := cards.SettleOwed(w.ctx, key); err != nil || settled {
		t.Fatalf("settling a closed row: %v, %v", settled, err)
	}
	before := journalRows(w, feedKey)
	if claimed, err := cards.RecordClaim(w.ctx, feedKey, repository.FeedCard{Nonce: "after-close", Embed: []byte(`{"title":"card"}`), EnqueuedAt: time.Now(), Owed: &key}); err != nil || claimed || journalRows(w, feedKey) != before {
		t.Fatalf("a claim after the row was closed: %v, %v", claimed, err)
	}
	// A card with no owed row is recorded as Record records it.
	if claimed, err := cards.RecordClaim(w.ctx, feedKey, repository.FeedCard{Nonce: "plain", Embed: []byte(`{"title":"card"}`), EnqueuedAt: time.Now()}); err != nil || !claimed || journalRows(w, feedKey) != before+1 {
		t.Fatalf("a plain card: %v, %v", claimed, err)
	}
}
