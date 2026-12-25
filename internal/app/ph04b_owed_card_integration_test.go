//go:build integration

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// PH04b on PostgreSQL, through the production engine, queue, store adapter and repositories:
// the card owed to a stored event is rebuilt by reads alone.

// owedPublisher stands where the Discord publishers stand. While dying is set it is a process
// that stops before the card's intent exists: it builds the card and records nothing, so the
// owed row stays. Otherwise it does what the feed does with the card: one RecordClaim.
type owedPublisher struct {
	mu      sync.Mutex
	cards   *repository.FeedCardRepository
	feedKey string
	dying   bool
	embeds  map[string]string         // card name -> the embed as JSON, at the moment of the hook
	events  map[string]killfeed.Event // card name -> the event, copied at the moment of the hook
	handoff map[string]killfeed.CardHandoff
	rebuilt map[string]bool
}

func newOwedPublisher(cards *repository.FeedCardRepository, feedKey string, dying bool) *owedPublisher {
	return &owedPublisher{cards: cards, feedKey: feedKey, dying: dying, embeds: map[string]string{}, events: map[string]killfeed.Event{}, handoff: map[string]killfeed.CardHandoff{}, rebuilt: map[string]bool{}}
}

func (p *owedPublisher) publish(name string, ev *killfeed.Event, embed any) error {
	raw, err := json.Marshal(embed)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.embeds[name], p.events[name], p.rebuilt[name] = string(raw), *ev, ev.CardRecovered
	switch {
	case p.dying:
		ev.CardHandoff = killfeed.CardHeld // in this process's memory only, and the process is about to stop
	case ev.CardOwed == nil:
		ev.CardHandoff = killfeed.CardNotTaken
	default:
		claimed, err := p.cards.RecordClaim(context.Background(), p.feedKey, repository.FeedCard{Nonce: fmt.Sprintf("%s-%d", name, time.Now().UnixNano()), Embed: raw, EnqueuedAt: time.Now(), Owed: ev.CardOwed})
		switch {
		case err != nil:
			ev.CardHandoff = killfeed.CardLater
		case claimed:
			ev.CardHandoff = killfeed.CardRecorded
		default:
			ev.CardHandoff = killfeed.CardElsewhere
		}
	}
	p.handoff[name] = ev.CardHandoff
	return nil
}

func (p *owedPublisher) PublishKill(ev *killfeed.Event) error {
	return p.publish("kill:"+ev.Victim.Name, ev, discord.BuildKillEmbed(ev))
}

func (p *owedPublisher) PublishDeath(ev *killfeed.Event) error {
	return p.publish("death:"+ev.Player.Name, ev, discord.BuildDeathEmbed(ev))
}

func (p *owedPublisher) names() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.embeds)
}

// owedBot is one bot process for the server with the owed-card record on, as runServerWorker
// wires it: the production engine and queue over the production adapter.
func (w *killWorld) owedBot(files *p6Files, pub *owedPublisher) (q *killfeed.PersistenceQueue, bot *p6Bot) {
	w.t.Helper()
	q = killfeed.NewPersistenceQueueWithServerID(w.adapter, w.guildID, w.servers[0], "ph04b-"+w.label)
	q.SetKillPostProcessor(w.adapter)
	q.SetDeathPostProcessor(w.adapter)
	// No waiting age: the test stops one "process" before it starts the next.
	q.SetCardRecovery(killfeed.CardRecoveryConfig{Window: discord.FeedReplayWindow(), MinAge: time.Nanosecond})
	e := killfeed.NewEngine(files, fmt.Sprintf("p6-svc-%d", w.servers[0]), killfeed.NewADMParser())
	e.SetDurableCheckpoint(&admCheckpointStoreAdapter{repo: repository.NewCheckpointRepository(w.pool)}, w.guildID, w.servers[0])
	e.SetServerUTCOffset(func() (int, bool) { return 0, true })
	e.SetPersistence(q)
	e.SetKillPublisher(pub)
	e.SetDeathPublisher(pub)
	ctx, cancel := context.WithCancel(context.Background())
	go q.Run(ctx)
	var once sync.Once
	stop := func() { once.Do(func() { cancel(); q.Close() }) }
	w.t.Cleanup(stop)
	return q, &p6Bot{t: w.t, engine: e, stop: stop}
}

// owedDigest is every row of the guild that a kill or a death can write, with its physical row
// version: an UPDATE that changed nothing would still change it. players is left out where a log
// line is read again: the queue records "last seen" for the players of every line, duplicates
// included, as it always has.
func (w *killWorld) owedDigest(players bool) (digest string, rows int) {
	w.t.Helper()
	if err := w.pool.QueryRow(w.ctx, `
WITH t(name, row) AS (
  SELECT 'kills', k.ctid::text||k.xmin::text||to_jsonb(k)::text FROM kills k WHERE k.guild_id=$1
  UNION ALL SELECT 'deaths', d.ctid::text||d.xmin::text||to_jsonb(d)::text FROM deaths d WHERE d.guild_id=$1
  UNION ALL SELECT 'ranked_awards', a.ctid::text||a.xmin::text||to_jsonb(a)::text FROM ranked_awards a JOIN kills k ON k.id=a.kill_id WHERE k.guild_id=$1
  UNION ALL SELECT 'player_combat_stats', s.ctid::text||s.xmin::text||to_jsonb(s)::text FROM player_combat_stats s WHERE s.guild_id=$1
  UNION ALL SELECT 'bounties', b.ctid::text||b.xmin::text||to_jsonb(b)::text FROM bounties b WHERE b.guild_id=$1
  UNION ALL SELECT 'point_transactions', p.ctid::text||p.xmin::text||to_jsonb(p)::text FROM point_transactions p WHERE p.guild_id=$1
  UNION ALL SELECT 'event_kills', e.ctid::text||e.xmin::text||to_jsonb(e)::text FROM event_kills e WHERE e.event_id=$2
  UNION ALL SELECT 'event_scores', e.ctid::text||e.xmin::text||to_jsonb(e)::text FROM event_scores e WHERE e.event_id=$2
  UNION ALL SELECT 'player_lives', l.ctid::text||l.xmin::text||to_jsonb(l)::text FROM player_lives l WHERE l.guild_id=$1
  UNION ALL SELECT 'combat_anomaly_flags', f.ctid::text||f.xmin::text||to_jsonb(f)::text FROM combat_anomaly_flags f WHERE f.guild_id=$1
  UNION ALL SELECT 'players', p.ctid::text||p.xmin::text||to_jsonb(p)::text FROM players p WHERE p.guild_id=$1 AND $3
)
SELECT COALESCE(md5(string_agg(name||row, '|' ORDER BY name, row)), ''), COUNT(*) FROM t`, w.guildID, w.eventID, players).Scan(&digest, &rows); err != nil {
		w.t.Fatal(err)
	}
	return digest, rows
}

func (w *killWorld) owedCount() (n int) {
	w.t.Helper()
	if err := w.pool.QueryRow(w.ctx, `SELECT COUNT(*) FROM discord_feed_owed_cards WHERE guild_id=$1`, w.guildID).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

// Two kills with every reward attached (ranked RP, a streak, a claimed bounty paid in points, an
// event score, the victim's life) and a death are stored by a process that stops before any of
// the three cards has a delivery record. The next process finds the three owed rows and makes
// the three cards - by reads and one claim statement per card. No kill, death, award, ledger,
// streak, bounty, event, life or player row is written or even rewritten, the same lines read
// again change nothing either, and a third process finds nothing left to do.
func TestPH04bRecoveredCardRunsNothingPostgres(t *testing.T) {
	w := newKillWorld(t, "ph04b-recover", 1)
	cards := repository.NewFeedCardRepository(w.pool)
	w.adapter.feedCards = cards
	w.adapter.rankedTags = func(context.Context, int64) bool { return true } // the RP tag is on the card
	feedKey := fmt.Sprintf("KILLFEED:ph04b-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = w.pool.Exec(context.Background(), `DELETE FROM discord_feed_cards WHERE feed_key=$1`, feedKey)
	})

	clock := newP6Clock()
	files := newP6Files()
	path := clock.file(p6Dir)
	files.put(path, clock.head(), clock.start)
	hunter, target := w.player("id-Hunter", "Hunter"), w.player("id-Target", "Target")
	w.link(hunter, "discord-hunter-ph04b")
	w.placeBounty(0, target, 5000)
	for i := 0; i < 3; i++ { // the target is on a streak of 3 that the first kill ends
		if _, err := w.adapter.streaks.Increment(w.ctx, w.guildID, target); err != nil {
			t.Fatal(err)
		}
	}

	// Process 1 stores everything and stops before any card is recorded.
	first := newOwedPublisher(cards, feedKey, true)
	_, bot := w.owedBot(files, first)
	bot.poll()
	content := clock.head() + p6KillLine(clock.at(60), "Target", "Hunter", 86.4) + p6DeathLine(clock.at(75), "Starved") + p6KillLine(clock.at(90), "Second", "Hunter", 240.5)
	files.put(path, content, clock.start.Add(31*time.Minute))
	bot.poll()
	bot.stop()
	if first.names() != 3 {
		t.Fatalf("the fixture is wrong: process 1 built %d cards, want 3", first.names())
	}
	before := w.totals()
	if before.Kills != 2 || before.PvPDeaths != 2 || before.OtherDeaths != 1 || before.RankedAwards != 2 || before.RankedRP == 0 || before.BountiesClaimed != 1 || before.BountyPoints != 5000 || before.EventKills != 2 || before.StreakSum != 2 {
		t.Fatalf("the fixture is wrong: %+v", before)
	}
	digestBefore, rowsBefore := w.owedDigest(true)
	eventsBefore, _ := w.owedDigest(false)
	if n := w.owedCount(); n != 3 {
		t.Fatalf("%d owed rows after process 1, want 3 (two kills, one death)", n)
	}
	if n := journalCount(t, w, feedKey); n != 0 {
		t.Fatalf("the fixture is wrong: %d cards are recorded", n)
	}

	// Process 2 starts: its queue looks at the owed rows before anything else.
	second := newOwedPublisher(cards, feedKey, false)
	w.trace.take()
	w.trace.record(true)
	q2, bot2 := w.owedBot(files, second)
	p6Await(t, "the look at the owed cards", func() bool { return q2.CardRecovery().Looks > 0 })
	w.trace.record(false)
	statements := w.trace.take()
	if s := q2.CardRecovery(); s.Recovered != 3 || s.Elsewhere+s.NotMade+s.Expired+s.Unreadable+s.Later+s.Failures != 0 {
		t.Fatalf("the look: %+v", s)
	}
	if n, j := w.owedCount(), journalCount(t, w, feedKey); n != 0 || j != 3 {
		t.Fatalf("%d owed rows and %d recorded cards after the look, want 0 and 3", n, j)
	}
	if got := w.totals(); got != before {
		t.Fatalf("the look changed a total:\n before %+v\n after  %+v", before, got)
	}
	if digest, rows := w.owedDigest(true); digest != digestBefore || rows != rowsBefore {
		t.Fatalf("the look wrote or rewrote a row of the guild's events, awards, ledger, streaks, bounties, lives or players (%d rows before, %d after)", rowsBefore, rows)
	}
	// What the look sent to the database: reads, and the three claims.
	reads, claims := 0, 0
	for _, s := range statements {
		sql := strings.ToUpper(strings.Join(strings.Fields(s.SQL), " "))
		switch {
		case strings.HasPrefix(sql, "WITH OWED AS ( DELETE FROM DISCORD_FEED_OWED_CARDS"):
			claims++
		case strings.HasPrefix(sql, "SELECT") && !strings.Contains(sql, "INSERT ") && !strings.Contains(sql, "UPDATE ") && !strings.Contains(sql, "DELETE ") && !strings.Contains(sql, "FOR UPDATE"):
			reads++
		case sql == "BEGIN" || sql == "COMMIT":
		default:
			t.Fatalf("the look sent a statement that is neither a read nor a card claim:\n%s", s.SQL)
		}
	}
	if claims != 3 {
		t.Fatalf("%d claim statements for 3 cards", claims)
	}
	t.Logf("PH04b|recovery of 3 cards (2 kills with every lookup, 1 death): %d statements = %d reads + %d claims; 0 writes to any other table", len(statements), reads, claims)

	// The cards. The last kill's card is the card process 1 built, byte for byte: nothing was
	// stored between that kill and the rebuild. So is the death's.
	for _, name := range []string{"kill:Second", "death:Starved"} {
		if !second.rebuilt[name] || second.handoff[name] != killfeed.CardRecorded {
			t.Fatalf("%s: rebuilt %v, handoff %d", name, second.rebuilt[name], second.handoff[name])
		}
		if first.embeds[name] != second.embeds[name] {
			t.Fatalf("%s: the rebuilt card differs from the original:\n original %s\n rebuilt  %s", name, first.embeds[name], second.embeds[name])
		}
	}
	// The first kill's card: everything stored with the kill is the same - the streak it ended,
	// the bounty it claimed, the RP it earned - and only what is read at build time moved on
	// with the kill stored after it (the killer's record).
	orig, back := first.events["kill:Target"], second.events["kill:Target"]
	intOf := func(p *int) string {
		if p == nil {
			return "none"
		}
		return fmt.Sprint(*p)
	}
	if orig.RankedTag == "" || back.RankedTag != orig.RankedTag || !orig.BountyClaimed || back.BountyClaimed != orig.BountyClaimed || back.BountyPoints != orig.BountyPoints ||
		orig.KillerStreak == nil || intOf(back.KillerStreak) != intOf(orig.KillerStreak) || back.StreakEnded != orig.StreakEnded ||
		intOf(back.EndedStreakCount) != intOf(orig.EndedStreakCount) || back.KillingSpree != orig.KillingSpree ||
		back.Weapon != orig.Weapon || *back.Distance != *orig.Distance || back.Killer.Name != orig.Killer.Name || back.Victim.Name != orig.Victim.Name ||
		!back.Timestamp.Equal(orig.Timestamp) || fmt.Sprint(back.ActiveEventBadges) != fmt.Sprint(orig.ActiveEventBadges) || back.BountyTarget != orig.BountyTarget ||
		orig.Encounters == nil || back.Encounters == nil || *back.Encounters != *orig.Encounters || orig.VictimStats == nil || back.VictimStats == nil || *back.VictimStats != *orig.VictimStats {
		t.Fatalf("the first kill's rebuilt card lost something stored with the kill:\n original %+v\n rebuilt  %+v", orig, back)
	}
	if orig.KillerStats == nil || back.KillerStats == nil || orig.KillerStats.Kills != 1 || back.KillerStats.Kills != 2 {
		t.Fatalf("the killer's record: %+v at the kill, %+v at the rebuild; want 1 kill then 2 (read at build time)", orig.KillerStats, back.KillerStats)
	}
	t.Logf("PH04b|first kill's card, original vs rebuilt: killer record %d kills -> %d kills (read at build time); RP tag %q, bounty %d, streak %s, head-to-head, victim record and event badge identical",
		orig.KillerStats.Kills, back.KillerStats.Kills, back.RankedTag, back.BountyPoints, intOf(back.KillerStreak))

	// The same lines are read again from byte zero: duplicates. Nothing is owed, built or changed.
	bot2.stop()
	if _, err := w.pool.Exec(w.ctx, `UPDATE adm_checkpoints SET byte_offset=0, pending_partial_line='' WHERE guild_id=$1`, w.guildID); err != nil {
		t.Fatal(err)
	}
	files.put(path, content, clock.start.Add(32*time.Minute))
	third := newOwedPublisher(cards, feedKey, false)
	q3, bot3 := w.owedBot(files, third)
	p6Await(t, "the third process's look", func() bool { return q3.CardRecovery().Looks > 0 })
	bot3.poll()
	if m := bot3.engine.Metrics(); m.ExplicitKillsParsed != 2 {
		t.Fatalf("the replay parsed %d kill lines, want 2", m.ExplicitKillsParsed)
	}
	bot3.stop()
	if s := q3.CardRecovery(); third.names() != 0 || s.Recovered != 0 || w.owedCount() != 0 || journalCount(t, w, feedKey) != 3 {
		t.Fatalf("after the replay: %d cards built, look %+v, %d owed rows, %d recorded cards", third.names(), s, w.owedCount(), journalCount(t, w, feedKey))
	}
	if got := w.totals(); got != before {
		t.Fatalf("the replay changed a total:\n before %+v\n after  %+v", before, got)
	}
	if digest, _ := w.owedDigest(false); digest != eventsBefore {
		t.Fatal("the replay wrote or rewrote a row of the guild's events, awards, ledger, streaks, bounties or lives")
	}
}

func journalCount(t *testing.T, w *killWorld, feedKey string) (n int) {
	t.Helper()
	if err := w.pool.QueryRow(w.ctx, `SELECT COUNT(*) FROM discord_feed_cards WHERE feed_key=$1`, feedKey).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The process stops after the kill's commit and before its rewards ran (the ranked award, the
// bounty claim). The card comes back; the rewards are NOT run by the recovery - the card shows
// no RP and no bounty, because there is none - and whatever repaired them before still does
// (here: the ranked award reconciler), without a second card.
func TestPH04bRecoveryDoesNotRunSkippedRewardsPostgres(t *testing.T) {
	w := newKillWorld(t, "ph04b-norewards", 1)
	cards := repository.NewFeedCardRepository(w.pool)
	w.adapter.feedCards = cards
	w.adapter.rankedTags = func(context.Context, int64) bool { return true }
	feedKey := fmt.Sprintf("KILLFEED:ph04b-nr-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = w.pool.Exec(context.Background(), `DELETE FROM discord_feed_cards WHERE feed_key=$1`, feedKey)
	})
	hunter, target := w.player("id-Hunter", "Hunter"), w.player("id-Target", "Target")
	w.placeBounty(0, target, 5000)

	// The kill as the queue stores it, and nothing after the commit.
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	ev, err := killfeed.NewADMParser().ParseLine(strings.TrimSuffix(p6KillLine(at.Format("15:04:05"), "Target", "Hunter", 86.4), "\n"))
	if err != nil || ev == nil {
		t.Fatalf("parse: %v", err)
	}
	ev.Timestamp = at
	snapshot, err := killfeed.CardSnapshot(ev)
	if err != nil {
		t.Fatal(err)
	}
	one := 1
	record := repository.KillRecord{GuildID: w.guildID, ServerID: w.servers[0], SessionID: "ph04b", Fingerprint: "ph04b-fp-" + w.label, KillerPlayerID: hunter, VictimPlayerID: target,
		WeaponRaw: "M4-A1", WeaponDisplay: "M4-A1", EventTime: &at, KillerStreakAfter: &one, OwedCard: snapshot}
	if _, _, err := w.adapter.InsertKillIdentified(w.ctx, record); err != nil {
		t.Fatal(err)
	}
	before := w.totals()
	if before.Kills != 1 || before.RankedAwards != 0 || before.BountiesClaimed != 0 || before.BountiesActive != 1 || w.owedCount() != 1 {
		t.Fatalf("the fixture is wrong: %+v, %d owed rows", before, w.owedCount())
	}
	digestBefore, _ := w.owedDigest(true)

	pub := newOwedPublisher(cards, feedKey, false)
	q, bot := w.owedBot(newP6Files(), pub)
	p6Await(t, "the look at the owed cards", func() bool { return q.CardRecovery().Looks > 0 })
	bot.stop()
	if s := q.CardRecovery(); s.Recovered != 1 || w.owedCount() != 0 || journalCount(t, w, feedKey) != 1 {
		t.Fatalf("the look: %+v, %d owed rows, %d recorded cards", s, w.owedCount(), journalCount(t, w, feedKey))
	}
	if got := w.totals(); got != before {
		t.Fatalf("the recovery ran a reward:\n before %+v\n after  %+v", before, got)
	}
	if digest, _ := w.owedDigest(true); digest != digestBefore {
		t.Fatal("the recovery wrote or rewrote a row")
	}
	card := pub.events["kill:Target"]
	if card.RankedTag != "" || card.BountyClaimed || card.KillerStreak == nil || *card.KillerStreak != 1 {
		t.Fatalf("the card shows a reward that never ran: RP %q, bounty %v, streak %v", card.RankedTag, card.BountyClaimed, card.KillerStreak)
	}
	// The existing repair of a missing ranked award still works, and makes no card.
	if _, err := w.adapter.ranked.ReconcileServerAwards(w.ctx, w.servers[0]); err != nil {
		t.Fatal(err)
	}
	after := w.totals()
	if after.RankedAwards != 1 || after.BountiesClaimed != 0 || pub.names() != 1 || journalCount(t, w, feedKey) != 1 {
		t.Fatalf("after the ranked reconcile: %+v, %d cards built, %d recorded", after, pub.names(), journalCount(t, w, feedKey))
	}
}
