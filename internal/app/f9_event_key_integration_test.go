//go:build integration

package app

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/killfeed"
)

// F9, reward side, for kills recorded BEFORE the change. On PostgreSQL with the production engine,
// queue and store adapter: a kill and a death with every reward attached are turned into rows of
// the old format (the fingerprint, no identity key - what the binary before migration 0147 wrote
// and what every existing production row looks like), and then the same lines go through this
// binary again: the whole log by a new process, a restart in the middle of the file, two
// overlapping processes. No reward is written a second time. The same lines on another server of
// the guild are that server's own events and get their own rewards, once.
func TestF9OldFormatRowsAreNeverRewardedAgainPostgres(t *testing.T) {
	w := newKillWorld(t, "f9-old-rows", 2)
	clock := newP6Clock()
	hunter, target := w.player("id-Hunter", "Hunter"), w.player("id-Target", "Target")
	w.link(hunter, "discord-hunter-f9")
	w.placeBounty(0, target, 5000)
	w.placeBounty(1, target, 2000)

	path := clock.file(p6Dir)
	kill, died := p6KillLine(clock.at(60), "Target", "Hunter", 86.4), p6DeathLine(clock.at(90), "Starved")
	content := clock.head() + kill + died
	filesA, cardsA := newP6Files(), &cardRecorder{}
	filesA.put(path, clock.head(), clock.start)
	bot := w.bot(0, filesA, cardsA)
	bot.poll()
	filesA.put(path, content, clock.start.Add(31*time.Minute))
	bot.poll()
	bot.stop()

	want := killTotals{Kills: 1, PvPDeaths: 1, OtherDeaths: 1, RankedAwards: 1, RankedRP: 100, StreakRows: 2, StreakSum: 1, BestStreakSum: 1,
		BountiesActive: 1, BountiesClaimed: 1, BountyPayouts: 1, BountyPoints: 5000, EventKills: 1, EventScore: 1, EventScoreKills: 1, Lives: 2, AnomalyFlags: 1}
	wantKillCards, wantDeathCards := 1, 1
	check := func(what string) {
		t.Helper()
		if got := w.totals(); got != want {
			t.Fatalf("%s:\n got  %+v\n want %+v", what, got, want)
		}
		if k, d := cardsA.counts(); k != wantKillCards || d != wantDeathCards {
			t.Fatalf("%s: server A queued %d kill cards and %d death cards, want %d and %d", what, k, d, wantKillCards, wantDeathCards)
		}
	}
	check("first processing")

	// The rows as the previous binary wrote them: the same fingerprint, no identity key.
	var underKey int
	if err := w.pool.QueryRow(w.ctx, `SELECT (SELECT COUNT(*) FROM kills WHERE guild_id=$1 AND event_fingerprint LIKE 'v2:%') +
 (SELECT COUNT(*) FROM deaths WHERE guild_id=$1 AND event_fingerprint LIKE '%v2:%')`, w.guildID).Scan(&underKey); err != nil || underKey != 0 {
		t.Fatalf("setup: %d rows stored under a version-2 key (err %v), want none", underKey, err)
	}
	for _, table := range []string{"kills", "deaths"} {
		if _, err := w.pool.Exec(w.ctx, `UPDATE `+table+` SET event_key_v2=NULL WHERE guild_id=$1`, w.guildID); err != nil {
			t.Fatal(err)
		}
	}

	// 1. The old log read again from byte zero by a new process.
	p6Replay(t, w, 0, filesA, cardsA, path, content, clock.start.Add(32*time.Minute), 1, 1)
	check("old log read again")

	// 2. A restart in the middle of the file: the stored position is before the death line, and
	// a new kill (another victim) was written while no bot was running.
	if _, err := w.pool.Exec(w.ctx, `UPDATE adm_checkpoints SET byte_offset=$3, pending_partial_line='' WHERE guild_id=$1 AND server_id=$2`,
		w.guildID, w.servers[0], len(clock.head()+kill)); err != nil {
		t.Fatal(err)
	}
	content += p6KillLine(clock.at(120), "Other", "Hunter", 40.5)
	filesA.put(path, content, clock.start.Add(33*time.Minute))
	resumed := w.bot(0, filesA, cardsA)
	resumed.poll()
	if m := resumed.engine.Metrics(); m.ExplicitKillsParsed != 1 || m.DeathsParsed != 1 {
		t.Fatalf("the restart mid-file parsed %d kills and %d deaths, want 1 (the new one) and 1 (the old one, again)", m.ExplicitKillsParsed, m.DeathsParsed)
	}
	resumed.stop()
	want.Kills, want.PvPDeaths = 2, 2
	want.RankedAwards, want.RankedRP = 2, 200
	want.StreakRows, want.StreakSum, want.BestStreakSum = 3, 2, 2
	want.EventKills, want.EventScore, want.EventScoreKills = 2, 2, 2
	want.Lives = 3
	want.AnomalyFlags = w.totals().AnomalyFlags // the pair check's own rule; fixed from here on
	wantKillCards = 2
	check("restart mid-file with one new kill")

	// 3. Two overlapping processes read the whole file from byte zero at the same time.
	if _, err := w.pool.Exec(w.ctx, `UPDATE adm_checkpoints SET byte_offset=0, pending_partial_line='' WHERE guild_id=$1 AND server_id=$2`, w.guildID, w.servers[0]); err != nil {
		t.Fatal(err)
	}
	filesA.put(path, content, clock.start.Add(34*time.Minute))
	overlap := []*p6Bot{w.bot(0, filesA, cardsA), w.bot(0, filesA, cardsA)}
	var wg sync.WaitGroup
	for _, b := range overlap {
		wg.Add(1)
		go func(b *p6Bot) {
			defer wg.Done()
			for i := 0; i < 4; i++ {
				if err := b.engine.PollOnce(context.Background()); err != nil {
					t.Error(err)
				}
			}
		}(b)
	}
	wg.Wait()
	for i, b := range overlap {
		if got := b.engine.Metrics().ExplicitKillsParsed; got != 2 {
			t.Fatalf("overlapping process %d parsed %d kill lines, want 2", i, got)
		}
		b.stop()
	}
	check("two overlapping processes from byte zero")

	// 4. The same first two lines on server B: its own kill and death, rewarded once.
	filesB, cardsB := newP6Files(), &cardRecorder{}
	filesB.put(path, clock.head(), clock.start)
	botB := w.bot(1, filesB, cardsB)
	botB.poll()
	contentB := clock.head() + kill + died
	filesB.put(path, contentB, clock.start.Add(35*time.Minute))
	botB.poll()
	botB.stop()
	want.Kills, want.PvPDeaths, want.OtherDeaths = 3, 3, 2
	want.RankedAwards, want.RankedRP = 3, 300
	want.StreakSum, want.BestStreakSum = 3, 3
	want.BountiesActive, want.BountiesClaimed, want.BountyPayouts, want.BountyPoints = 0, 2, 2, 7000
	want.EventKills, want.EventScore, want.EventScoreKills = 3, 3, 3
	want.Lives = 5
	want.AnomalyFlags = w.totals().AnomalyFlags
	check("the same lines on server B")
	if k, d := cardsB.counts(); k != 1 || d != 1 {
		t.Fatalf("server B queued %d kill cards and %d death cards, want 1 and 1", k, d)
	}
	p6Replay(t, w, 1, filesB, cardsB, path, contentB, clock.start.Add(36*time.Minute), 1, 1)
	p6Replay(t, w, 0, filesA, cardsA, path, content, clock.start.Add(36*time.Minute), 2, 1)
	for i := range w.servers {
		if _, err := w.adapter.ranked.ReconcileServerAwards(w.ctx, w.servers[i]); err != nil {
			t.Fatal(err)
		}
	}
	check("both servers read again, and the ranked award reconcile")
	if k, d := cardsB.counts(); k != 1 || d != 1 {
		t.Fatalf("after the replay server B has %d kill cards and %d death cards, want 1 and 1", k, d)
	}
	// The old-format rows are still old-format rows: nothing rewrote them.
	var oldKills, oldDeaths int
	if err := w.pool.QueryRow(w.ctx, `SELECT (SELECT COUNT(*) FROM kills WHERE guild_id=$1 AND event_key_v2 IS NULL),
 (SELECT COUNT(*) FROM deaths WHERE guild_id=$1 AND event_key_v2 IS NULL)`, w.guildID).Scan(&oldKills, &oldDeaths); err != nil {
		t.Fatal(err)
	}
	if oldKills != 1 || oldDeaths != 2 {
		t.Fatalf("%d kill rows and %d death rows without a key, want 1 and 2 (the rows from before the change, untouched)", oldKills, oldDeaths)
	}
}

// What the identity key costs. The B08 measurements hand the queue events without a source file;
// production events always have one. A first kill read from an ADM file runs the same statements
// as one without (the key is one more column of the same insert). A duplicate of it runs ONE more
// statement than B08's seven: the read of the stored row that decides whether the same details
// are this event or another one. Nothing is written.
func TestF9SourcedDuplicateLineCostsOneReadPostgres(t *testing.T) {
	w := newKillWorld(t, "f9-dup-cost", 1)
	cards := &cardRecorder{}
	q, _ := w.queue(0, cards)
	at := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)
	event := func(sourced bool, meters float64) *killfeed.Event {
		ev := b08Event(t, at, "Target", "Hunter", meters)
		if sourced {
			ev.SourceFile, ev.SourceOffset = p6Dir+"/DayZServer_PS4_x64_2026_12_01_100000.ADM", 4096
		}
		return ev
	}
	run := func(ev *killfeed.Event) (int, map[string]int) {
		t.Helper()
		w.trace.take()
		w.trace.record(true)
		if err := q.EnqueueAndWait(w.ctx, ev); err != nil {
			t.Fatal(err)
		}
		w.trace.record(false)
		stmts := w.trace.take()
		count := map[string]int{}
		for _, s := range b08Classify(stmts) {
			count[s]++
		}
		return len(stmts), count
	}
	// Warm both shapes once (first-kill-only statements), then compare like with like.
	run(event(false, 70))
	run(event(true, 71))
	plain, _ := run(event(false, 72))
	sourced, _ := run(event(true, 73))
	t.Logf("F9|a new kill|without a source file %d statements|read from an ADM file %d statements", plain, sourced)
	if plain != sourced {
		t.Fatalf("a new kill read from an ADM file ran %d statements, one without a source file %d: the key must not add a statement", sourced, plain)
	}
	before := w.totals()
	n, count := run(event(true, 73))
	t.Logf("F9|duplicate line read from an ADM file|%d statements|%v", n, count)
	want := map[string]int{b08Players: 2, b08Attribute: 2, b08StreakRead: 2, b08KillInsert: 1, b08Other: 1}
	if n != 8 || fmt.Sprint(count) != fmt.Sprint(want) {
		t.Fatalf("a duplicate line read from an ADM file ran %d statements %v, want 8: %v", n, count, want)
	}
	if got := w.totals(); got != before {
		t.Fatalf("a duplicate line changed the totals:\n got  %+v\n want %+v", got, before)
	}
	if k, _ := cards.counts(); k != 4 {
		t.Fatalf("kill cards = %d, want 4", k)
	}
}
