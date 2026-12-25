//go:build integration

package app

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	competitiveevents "github.com/yourname/dayz-killfeed/internal/events"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// B08 (core optimization, phase 6): what the ordered persistence queue still waits for. Nothing
// in production is changed by this file. It drives the production queue and store adapter on
// PostgreSQL, counts the SQL round trips of every kill by stage, times them, and injects the
// faults the audit names: a failed streak increment, a slow stage before and after the card, a
// duplicate line and a burst.

// b08Event is a kill as the engine hands it to the queue: parsed from an ADM line, with the
// event time the engine would have derived.
func b08Event(t *testing.T, at time.Time, victim, killer string, meters float64) *killfeed.Event {
	t.Helper()
	ev, err := killfeed.NewADMParser().ParseLine(strings.TrimSuffix(p6KillLine(at.Format("15:04:05"), victim, killer, meters), "\n"))
	if err != nil || ev == nil || ev.Type != killfeed.EventPlayerKill {
		t.Fatalf("fixture line did not parse as a kill: %v %+v", err, ev)
	}
	ev.Timestamp, ev.TimestampDerived = at.UTC(), true
	ev.DetectedAt, ev.ReadAt = time.Now(), time.Now()
	return ev
}

// The stages of one kill, in the order the queue runs them. 08-12 run side by side on separate
// connections; everything else is one statement after another on the queue's goroutine.
const (
	b08Players    = "01 player upserts"
	b08Attribute  = "02 season and faction lookup"
	b08StreakRead = "03 streak read"
	b08KillInsert = "04 kill insert + victim death"
	b08Ranked     = "05 ranked award"
	b08StreakInc  = "06 killer streak increment"
	b08StreakRst  = "07 victim streak reset"
	b08Profiles   = "08 card read: both profiles"
	b08HeadToHead = "09 card read: head-to-head"
	b08Events     = "10 card read: active events"
	b08Supporter  = "11 card read: supporter badge"
	b08Bounty     = "12 bounty claim, streak bounty, wanted"
	b08Life       = "14 life tracking"
	b08Tournament = "15 tournament lookup"
	b08PairCheck  = "16 anti-farming pair check"
	b08EventScore = "17 event score writes"
	b08Other      = "99 unclassified"
)

// The card itself is "13 card queued": no SQL, a function call.

var b08Needles = []struct{ needle, stage string }{
	{"INSERT INTO players", b08Players},
	{"FROM seasons WHERE", b08Attribute},
	{"FROM live_faction_members", b08Attribute},
	{"SELECT current_streak,best_streak FROM player_combat_stats", b08StreakRead},
	{"INSERT INTO kills", b08KillInsert},
	{"FROM ranked_seasons", b08Ranked},
	{"ranked_awards", b08Ranked},
	{"ranked_rp_boosts", b08Ranked},
	{"INSERT INTO player_combat_stats(guild_id,player_id,current_streak,best_streak)", b08StreakInc},
	{"INSERT INTO player_combat_stats(guild_id,player_id,current_streak) VALUES($1,$2,0)", b08StreakRst},
	{"SELECT p.display_name, (SELECT COUNT(*) FROM kills", b08Profiles},
	{"LOWER(display_name)=LOWER($2)", b08HeadToHead},
	{"COUNT(*) FILTER(WHERE killer_player_id=$2 AND victim_player_id=$3)", b08HeadToHead},
	{"COALESCE(season_id,0),event_type", b08Events},
	{"FROM vip_members", b08Supporter},
	{"bounties", b08Bounty},
	{"point_transactions", b08Bounty},
	{"player_points", b08Bounty},
	{"player_lives", b08Life},
	{"total_observed_seconds", b08Life},
	{"SELECT MAX(at) FROM", b08Life},
	{"COUNT(*) FILTER (WHERE headshot)", b08Life},
	{"LAG(x)", b08Life},
	{"FROM tournaments", b08Tournament},
	{"combat_anomaly_flags", b08PairCheck},
	{"event_kills", b08EventScore},
	{"event_scores", b08EventScore},
}

func b08Match(sql string) string {
	for _, n := range b08Needles {
		if strings.Contains(sql, n.needle) {
			return n.stage
		}
	}
	return ""
}

// b08Classify names the stage of each statement. BEGIN, COMMIT, ROLLBACK and a statement the
// needles do not know belong to the transaction they are in, which is named by its first known
// statement (a transaction is on one connection).
func b08Classify(stmts []tracedStmt) []string {
	sort.SliceStable(stmts, func(a, b int) bool { return stmts[a].Start < stmts[b].Start })
	stages := make([]string, len(stmts))
	type txState struct {
		open    bool
		stage   string
		pending []int
	}
	txs := map[*pgx.Conn]*txState{}
	for i, s := range stmts {
		sql := strings.Join(strings.Fields(s.SQL), " ")
		tx := txs[s.Conn]
		if tx == nil {
			tx = &txState{}
			txs[s.Conn] = tx
		}
		switch strings.ToLower(sql) {
		case "begin":
			*tx = txState{open: true, pending: []int{i}}
			continue
		case "commit", "rollback":
			stage := tx.stage
			if stage == "" {
				stage = b08Other
			}
			for _, p := range tx.pending {
				stages[p] = stage
			}
			stages[i] = stage
			*tx = txState{}
			continue
		}
		stage := b08Match(sql)
		if !tx.open {
			if stage == "" {
				stage = b08Other
			}
			stages[i] = stage
			continue
		}
		if tx.stage == "" && stage != "" {
			tx.stage = stage
			for _, p := range tx.pending {
				stages[p] = stage
			}
			tx.pending = nil
		}
		if tx.stage == "" {
			tx.pending = append(tx.pending, i)
			continue
		}
		stages[i] = tx.stage
	}
	for i := range stages {
		if stages[i] == "" {
			stages[i] = b08Other
		}
	}
	return stages
}

// b08Sample is one kill through the queue: when it was handed over, when its card was queued,
// when the queue answered (and could take the next event), and its statements.
type b08Sample struct {
	t0, card, t1 int64
	stmts        []tracedStmt
	stages       []string
}

func b08Pct(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	s := append([]float64(nil), values...)
	sort.Float64s(s)
	idx := int(float64(len(s))*p+0.5) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(s) {
		idx = len(s) - 1
	}
	return s[idx]
}

// b08Burst is the synthetic burst of the measurement: `kills` kills on one server, one after the
// other as the engine sends them, by 20 linked killers on 40 victims, every killer-victim pair
// different (so no ranked cooldown shortens a kill), a manual bounty on 20 of the victims, the
// active MOST_KILLS event, the active ranked season. Killers are never killed, so each reaches a
// streak of kills/20.
func b08Burst(t *testing.T, w *killWorld, kills int) []b08Sample {
	t.Helper()
	cards := &cardRecorder{}
	q, stop := w.queue(0, cards)
	defer stop()
	for k := 0; k < 20; k++ {
		w.link(w.player(fmt.Sprintf("id-K%02d", k), fmt.Sprintf("K%02d", k)), fmt.Sprintf("p6-discord-%s-%d", w.label, k))
	}
	for v := 0; v < 40; v++ {
		id := w.player(fmt.Sprintf("id-V%02d", v), fmt.Sprintf("V%02d", v))
		if v < 20 {
			w.placeBounty(0, id, 250)
		}
	}
	// The bounties were placed "now"; the burst's kills carry event times of the last minutes.
	if _, err := w.pool.Exec(w.ctx, `UPDATE bounties SET starts_at=starts_at-INTERVAL '1 hour' WHERE guild_id=$1`, w.guildID); err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	events := make([]*killfeed.Event, kills)
	for i := range events {
		k, block := i%20, i/20
		events[i] = b08Event(t, base.Add(time.Duration(i)*time.Second), fmt.Sprintf("V%02d", (k+3*block)%40), fmt.Sprintf("K%02d", k), 40+float64(i%200))
	}
	samples := make([]b08Sample, kills)
	w.trace.take()
	w.trace.record(true)
	for i, ev := range events {
		t0 := p6Now()
		if err := q.EnqueueAndWait(w.ctx, ev); err != nil {
			t.Fatalf("kill %d: %v", i, err)
		}
		t1 := p6Now()
		stmts := w.trace.take()
		samples[i] = b08Sample{t0: t0, t1: t1, stmts: stmts, stages: b08Classify(stmts)}
	}
	w.trace.record(false)
	at := cards.queuedAt()
	if len(at) != kills {
		t.Fatalf("%d cards queued for %d kills", len(at), kills)
	}
	for i := range samples {
		samples[i].card = at[i]
	}
	return samples
}

func b08Report(t *testing.T, run int, samples []b08Sample) {
	t.Helper()
	n := float64(len(samples))
	ms := func(ns int64) float64 { return float64(ns) / 1e6 }
	var total, toCard, afterCard, stmtCount, sqlTime []float64
	perStageTime := map[string][]float64{}
	perStageCount := map[string]float64{}
	unknown := map[string]int{}
	for _, s := range samples {
		total = append(total, ms(s.t1-s.t0))
		toCard = append(toCard, ms(s.card-s.t0))
		afterCard = append(afterCard, ms(s.t1-s.card))
		stmtCount = append(stmtCount, float64(len(s.stmts)))
		sum := map[string]int64{}
		var all int64
		for i, st := range s.stmts {
			sum[s.stages[i]] += st.End - st.Start
			all += st.End - st.Start
			perStageCount[s.stages[i]]++
			if s.stages[i] == b08Other {
				sql := strings.Join(strings.Fields(st.SQL), " ")
				if len(sql) > 90 {
					sql = sql[:90]
				}
				unknown[sql]++
			}
		}
		sqlTime = append(sqlTime, ms(all))
		for stage, ns := range sum {
			perStageTime[stage] = append(perStageTime[stage], ms(ns))
		}
	}
	t.Logf("B08|run %d|kills %d|statements per kill p50 %.0f p95 %.0f max %.0f", run, len(samples), b08Pct(stmtCount, 0.5), b08Pct(stmtCount, 0.95), b08Pct(stmtCount, 1))
	t.Logf("B08|run %d|whole kill (handed over -> queue answers) ms|p50 %.2f|p95 %.2f|max %.2f", run, b08Pct(total, 0.5), b08Pct(total, 0.95), b08Pct(total, 1))
	t.Logf("B08|run %d|handed over -> card queued ms|p50 %.2f|p95 %.2f|max %.2f", run, b08Pct(toCard, 0.5), b08Pct(toCard, 0.95), b08Pct(toCard, 1))
	t.Logf("B08|run %d|card queued -> queue answers ms|p50 %.2f|p95 %.2f|max %.2f", run, b08Pct(afterCard, 0.5), b08Pct(afterCard, 0.95), b08Pct(afterCard, 1))
	t.Logf("B08|run %d|sum of SQL round trips per kill ms|p50 %.2f|p95 %.2f", run, b08Pct(sqlTime, 0.5), b08Pct(sqlTime, 0.95))
	stages := make([]string, 0, len(perStageTime))
	for stage := range perStageTime {
		stages = append(stages, stage)
	}
	sort.Strings(stages)
	for _, stage := range stages {
		v := perStageTime[stage]
		t.Logf("B08|run %d|stage|%s|statements per kill %.2f|kills with it %d|ms p50 %.2f|p95 %.2f", run, stage, perStageCount[stage]/n, len(v), b08Pct(v, 0.5), b08Pct(v, 0.95))
	}
	for sql, c := range unknown {
		t.Logf("B08|run %d|unclassified x%d|%s", run, c, sql)
	}
}

// The measurement. P6_B08_KILLS and P6_B08_RUNS size it (200 kills, 3 runs by default); every
// run has its own guild, so every run starts from the same empty tables of its own.
func TestB08BurstStagesPostgres(t *testing.T) {
	kills, runs := 200, 3
	fmt.Sscan(os.Getenv("P6_B08_KILLS"), &kills)
	fmt.Sscan(os.Getenv("P6_B08_RUNS"), &runs)
	for run := 1; run <= runs; run++ {
		w := newKillWorld(t, fmt.Sprintf("b08-burst%d", run), 1)
		samples := b08Burst(t, w, kills)
		b08Report(t, run, samples)
		got := w.totals()
		t.Logf("B08|run %d|totals %+v", run, got)
		// Every kill of the burst has every durable effect exactly once.
		if got.Kills != kills || got.PvPDeaths != kills || got.KillsWithoutVictimDeath != 0 || got.RankedAwards != kills || got.KillsWithoutRankedAward != 0 ||
			got.RankedRP != int64(100*kills) || got.EventKills != kills || got.EventScoreKills != int64(kills) || got.StreakSum != int64(kills) || got.Lives != kills {
			t.Fatalf("run %d: the burst's durable effects are not one per kill: %+v", run, got)
		}
		if kills >= 20 && (got.BountiesClaimed != 20 || got.BountyPayouts != 20 || got.BountyPoints != 20*250) {
			t.Fatalf("run %d: the 20 manual bounties were not each claimed once: %+v", run, got)
		}
		for i, s := range samples {
			for j, stage := range s.stages {
				if stage == b08Other {
					t.Fatalf("run %d kill %d: a statement no stage claims: %s", run, i, strings.Join(strings.Fields(s.stmts[j].SQL), " "))
				}
			}
		}
	}
}

// A duplicate line costs the queue seven statements and changes nothing.
func TestB08DuplicateLinePostgres(t *testing.T) {
	w := newKillWorld(t, "b08-dup", 1)
	cards := &cardRecorder{}
	q, _ := w.queue(0, cards)
	at := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)
	if err := q.EnqueueAndWait(w.ctx, b08Event(t, at, "Target", "Hunter", 77)); err != nil {
		t.Fatal(err)
	}
	before := w.totals()
	w.trace.take()
	w.trace.record(true)
	if err := q.EnqueueAndWait(w.ctx, b08Event(t, at, "Target", "Hunter", 77)); err != nil {
		t.Fatal(err)
	}
	w.trace.record(false)
	stmts := w.trace.take()
	stages := b08Classify(stmts)
	count := map[string]int{}
	for _, s := range stages {
		count[s]++
	}
	t.Logf("B08|duplicate line|%d statements|%v", len(stmts), count)
	want := map[string]int{b08Players: 2, b08Attribute: 2, b08StreakRead: 2, b08KillInsert: 1}
	if len(stmts) != 7 || fmt.Sprint(count) != fmt.Sprint(want) {
		t.Fatalf("a duplicate line ran %d statements %v, want 7: %v", len(stmts), count, want)
	}
	if got := w.totals(); got != before {
		t.Fatalf("a duplicate line changed the totals:\n got  %+v\n want %+v", got, before)
	}
	if k, _ := cards.counts(); k != 1 {
		t.Fatalf("kill cards = %d, want 1", k)
	}
}

// b08Blocker holds a row lock in a transaction of its own until release, and can tell when
// another backend is waiting for it.
type b08Blocker struct {
	t    *testing.T
	pool *pgxpool.Pool
	tx   pgx.Tx
	pid  int
}

func b08Lock(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) *b08Blocker {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b := &b08Blocker{t: t, pool: pool, tx: tx}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&b.pid); err != nil {
		t.Fatal(err)
	}
	tag, err := tx.Exec(ctx, sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("the lock statement touched %d rows, want 1", tag.RowsAffected())
	}
	return b
}

// waitBlocked returns once a backend is waiting on this transaction's lock. It asks the server;
// it does not guess a duration.
func (b *b08Blocker) waitBlocked() {
	b.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := b.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, b.pid).Scan(&n); err != nil {
			b.t.Fatal(err)
		}
		if n > 0 {
			return
		}
		runtime.Gosched()
	}
	b.t.Fatal("no backend ever waited on the lock")
}

func (b *b08Blocker) release() {
	b.t.Helper()
	if err := b.tx.Rollback(context.Background()); err != nil {
		b.t.Fatal(err)
	}
}

// b08ImpatientStreaks makes the adapter's streak repository give up on a row lock after
// lockTimeout, and returns the healthy repository for building the fixture. With another
// transaction holding the killer's player_combat_stats row, the killer's streak increment fails
// for real: no production code is replaced.
func b08ImpatientStreaks(t *testing.T, w *killWorld, lockTimeout string) *repository.StreakRepository {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = lockTimeout
	cfg.MaxConns = 2
	impatient, err := pgxpool.NewWithConfig(w.ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(impatient.Close)
	healthy := w.adapter.streaks
	w.adapter.streaks = repository.NewStreakRepository(impatient)
	return healthy
}

// b08StreakFailWorld is the fixture of the failed-increment tests: a hunter on a streak of 2, a
// target on a streak of 5 with a 5000-point bounty, the world's MOST_KILLS event and a
// KILL_STREAK event (minimum 3) whose score is the streak value the kill was scored with.
func b08StreakFailWorld(t *testing.T, label, lockTimeout string) (w *killWorld, hunter, target, streakEvent int64) {
	t.Helper()
	w = newKillWorld(t, label, 1)
	healthy := b08ImpatientStreaks(t, w, lockTimeout)
	hunter, target = w.player("id-Hunter", "Hunter"), w.player("id-Target", "Target")
	for i := 0; i < 2; i++ {
		if _, err := healthy.Increment(w.ctx, w.guildID, hunter); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		if _, err := healthy.Increment(w.ctx, w.guildID, target); err != nil {
			t.Fatal(err)
		}
	}
	w.placeBounty(0, target, 5000)
	if _, err := w.pool.Exec(w.ctx, `UPDATE bounties SET starts_at=starts_at-INTERVAL '1 hour' WHERE guild_id=$1`, w.guildID); err != nil {
		t.Fatal(err)
	}
	starts := time.Now().UTC().Add(-48 * time.Hour)
	ev, err := w.adapter.events.CreateEvent(w.ctx, repository.CompetitiveEvent{GuildID: w.guildID, Type: competitiveevents.TypeKillStreak, Name: "P6 streak",
		Status: competitiveevents.StatusActive, StartsAt: &starts, Config: []byte(`{"minimum_streak":3}`)}, "p6-test")
	if err != nil {
		t.Fatal(err)
	}
	return w, hunter, target, ev.ID
}

// b08StreakFailWant is every durable effect of the one kill whose streak increment failed: all of
// them, once. Only the hunter's stored streak is behind (2, not 3).
var b08StreakFailWant = killTotals{Kills: 1, PvPDeaths: 1, RankedAwards: 1, RankedRP: 100,
	StreakRows: 2, StreakSum: 2, BestStreakSum: 7, // hunter still 2 (the increment failed), target reset 5 -> 0
	BountiesClaimed: 1, BountyPayouts: 1, BountyPoints: 5000,
	EventKills: 1, EventScore: 1, EventScoreKills: 1, // the MOST_KILLS point
	Lives:        1,
	AnomalyFlags: 1, // the pair check saw the kill (it writes one row per kill it sees)
}

// b08StreakEventScore is what the KILL_STREAK event holds for the guild: kills scored, their
// points and the best streak.
func b08StreakEventScore(t *testing.T, w *killWorld, eventID int64) (kills int, points float64, best int) {
	t.Helper()
	if err := w.pool.QueryRow(w.ctx, `SELECT (SELECT COUNT(*) FROM event_kills WHERE event_id=$1), (SELECT COALESCE(SUM(points),0) FROM event_kills WHERE event_id=$1),
 (SELECT COALESCE(MAX(best_streak),0) FROM event_scores WHERE event_id=$1)`, eventID).Scan(&kills, &points, &best); err != nil {
		t.Fatal(err)
	}
	return
}

// F1 (was the B08 data-integrity finding, evidence/F1-streak-bot.md): a failed streak increment
// must not leave the kill half processed.
//
// When the killer's streak increment fails, the kill row, the victim's PvP death and the ranked
// award are already committed and nothing reads the line again (it is a duplicate). So the rest
// of the kill must still happen, once: the victim's streak is reset, the bounty on the victim is
// claimed by this killer, the events score the kill, the pair check sees it, and the card carries
// what a card carries. The streak value used for the rest of the kill is the one the kill row
// durably holds (killer_streak_after, 3 here); the stored counter stays where it was (2).
//
// The failure is injected without touching production code: the adapter's streak repository
// runs on a pool whose lock_timeout is 200 ms, and another transaction holds the killer's
// player_combat_stats row.
func TestB08FailedStreakIncrementStillFinishesTheKillPostgres(t *testing.T) {
	w, hunter, target, streakEvent := b08StreakFailWorld(t, "f1-streakfail", "200ms")
	cards := &cardRecorder{}
	q, _ := w.queue(0, cards)
	at := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)

	lock := b08Lock(t, w.pool, `UPDATE player_combat_stats SET updated_at=updated_at WHERE guild_id=$1 AND player_id=$2`, w.guildID, hunter)
	kill := b08Event(t, at, "Target", "Hunter", 77)
	if err := q.EnqueueAndWait(w.ctx, kill); err != nil {
		t.Fatalf("the queue reported the kill as failed: %v", err)
	}
	lock.release()

	want := b08StreakFailWant
	if got := w.totals(); got != want {
		t.Fatalf("after a failed streak increment:\n got  %+v\n want %+v", got, want)
	}
	if cur, best := w.streak(hunter); cur != 2 || best != 2 {
		t.Fatalf("hunter stored streak = %d (best %d), want 2 (2): the failed increment is not made up afterwards", cur, best)
	}
	if cur, best := w.streak(target); cur != 0 || best != 5 {
		t.Fatalf("target streak = %d (best %d), want 0 (5): the dead player's streak is reset", cur, best)
	}
	var rowStreak *int
	if err := w.pool.QueryRow(w.ctx, `SELECT killer_streak_after FROM kills WHERE guild_id=$1`, w.guildID).Scan(&rowStreak); err != nil {
		t.Fatal(err)
	}
	if rowStreak == nil || *rowStreak != 3 {
		t.Fatalf("the kill row's killer_streak_after = %v, want 3", rowStreak)
	}
	var claimedBy string
	if err := w.pool.QueryRow(w.ctx, `SELECT p.display_name FROM bounties b JOIN players p ON p.id=b.claimed_by_player_id WHERE b.guild_id=$1 AND b.status='CLAIMED'`, w.guildID).Scan(&claimedBy); err != nil {
		t.Fatal(err)
	}
	if claimedBy != "Hunter" {
		t.Fatalf("the bounty was claimed by %q, want Hunter", claimedBy)
	}
	// The streak value the rest of the kill ran with is the kill row's: the KILL_STREAK event
	// scored this kill with 3, not with the stored counter's 2 (which would not have qualified).
	if kills, points, best := b08StreakEventScore(t, w, streakEvent); kills != 1 || points != 3 || best != 3 {
		t.Fatalf("the KILL_STREAK event holds %d kills, %.0f points, best streak %d; want 1, 3, 3 (the kill row's streak)", kills, points, best)
	}
	if k, _ := cards.counts(); k != 1 {
		t.Fatalf("kill cards = %d, want 1", k)
	}
	card := cards.killCards()[0]
	if card.KillerStreak == nil || *card.KillerStreak != 3 {
		t.Fatalf("the card's killer streak = %v, want 3 (the kill row's)", card.KillerStreak)
	}
	if !card.StreakEnded || card.EndedStreakCount == nil || *card.EndedStreakCount != 5 {
		t.Fatalf("the card's ended streak = %v %v, want the target's 5", card.StreakEnded, card.EndedStreakCount)
	}
	if card.KillerStats == nil || card.KillerStats.Kills != 1 || card.VictimStats == nil || card.VictimStats.Deaths != 1 {
		t.Fatalf("the card's stats = %+v / %+v, want the killer's 1 kill and the victim's 1 death", card.KillerStats, card.VictimStats)
	}
	if !card.BountyClaimed || card.BountyPoints != 5000 {
		t.Fatalf("the card's bounty = %v %d, want claimed 5000", card.BountyClaimed, card.BountyPoints)
	}
	if len(card.ActiveEventBadges) != 2 {
		t.Fatalf("the card's event badges = %v, want both events", card.ActiveEventBadges)
	}

	// Exactly once. The line read again is a duplicate; the ranked reconciler has nothing to do.
	if err := q.EnqueueAndWait(w.ctx, b08Event(t, at, "Target", "Hunter", 77)); err != nil {
		t.Fatal(err)
	}
	if _, err := w.adapter.ranked.ReconcileServerAwards(w.ctx, w.servers[0]); err != nil {
		t.Fatal(err)
	}
	if again := w.totals(); again != want {
		t.Fatalf("after the line was read again:\n got  %+v\n want %+v", again, want)
	}
	if kills, points, _ := b08StreakEventScore(t, w, streakEvent); kills != 1 || points != 3 {
		t.Fatalf("after the line was read again the KILL_STREAK event holds %d kills, %.0f points; want 1, 3", kills, points)
	}
	if k, _ := cards.counts(); k != 1 {
		t.Fatalf("kill cards after the line was read again = %d, want 1", k)
	}

	// What used to go wrong next, with the database healthy again. The target's next kill starts a
	// new streak (it was 5 -> 6 across its own death).
	if err := q.EnqueueAndWait(w.ctx, b08Event(t, at.Add(30*time.Second), "Bystander", "Target", 12)); err != nil {
		t.Fatal(err)
	}
	if cur, _ := w.streak(target); cur != 1 {
		t.Fatalf("target streak after its next kill = %d, want 1", cur)
	}
	// Somebody else kills the target a minute later: there is no bounty left to collect.
	if err := q.EnqueueAndWait(w.ctx, b08Event(t, at.Add(60*time.Second), "Target", "Latecomer", 30)); err != nil {
		t.Fatal(err)
	}
	after := w.totals()
	if after.BountiesClaimed != 1 || after.BountyPayouts != 1 || after.BountyPoints != 5000 || after.BountiesActive != 0 {
		t.Fatalf("after a later kill of the target the bounty was paid again: %+v", after)
	}
	if err := w.pool.QueryRow(w.ctx, `SELECT p.display_name FROM bounties b JOIN players p ON p.id=b.claimed_by_player_id WHERE b.guild_id=$1 AND b.status='CLAIMED'`, w.guildID).Scan(&claimedBy); err != nil {
		t.Fatal(err)
	}
	if claimedBy != "Hunter" {
		t.Fatalf("the bounty is held by %q, want Hunter", claimedBy)
	}
	// The hunter's next kill counts on from the stored counter: 2 -> 3.
	if err := q.EnqueueAndWait(w.ctx, b08Event(t, at.Add(90*time.Second), "Bystander", "Hunter", 40)); err != nil {
		t.Fatal(err)
	}
	if cur, _ := w.streak(hunter); cur != 3 {
		t.Fatalf("hunter stored streak after its next kill = %d, want 3 (one behind the 4 kills in a row)", cur)
	}
}

// Two bot processes read the same line while the streak increment of the one that stores the
// kill is failing: the other finds a duplicate and does nothing, and the kill still has every
// effect once.
func TestB08FailedStreakIncrementOverlappingProcessesPostgres(t *testing.T) {
	w, hunter, target, streakEvent := b08StreakFailWorld(t, "f1-overlap", "3s")
	cards := &cardRecorder{}
	q1, _ := w.queue(0, cards)
	q2, _ := w.queue(0, cards)
	at := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)

	lock := b08Lock(t, w.pool, `UPDATE player_combat_stats SET updated_at=updated_at WHERE guild_id=$1 AND player_id=$2`, w.guildID, hunter)
	first := make(chan error, 1)
	go func() { first <- q1.EnqueueAndWait(w.ctx, b08Event(t, at, "Target", "Hunter", 77)) }()
	lock.waitBlocked() // the first process has stored the kill and is inside the failing increment
	if err := q2.EnqueueAndWait(w.ctx, b08Event(t, at, "Target", "Hunter", 77)); err != nil {
		t.Fatalf("the second process: %v", err)
	}
	select {
	case err := <-first:
		t.Fatalf("the first process finished before the second one ran: no overlap (%v)", err)
	default:
	}
	if err := <-first; err != nil {
		t.Fatalf("the first process: %v", err)
	}
	lock.release()

	want := b08StreakFailWant
	if got := w.totals(); got != want {
		t.Fatalf("after two overlapping processes:\n got  %+v\n want %+v", got, want)
	}
	if cur, _ := w.streak(hunter); cur != 2 {
		t.Fatalf("hunter stored streak = %d, want 2", cur)
	}
	if cur, _ := w.streak(target); cur != 0 {
		t.Fatalf("target streak = %d, want 0", cur)
	}
	if kills, points, _ := b08StreakEventScore(t, w, streakEvent); kills != 1 || points != 3 {
		t.Fatalf("the KILL_STREAK event holds %d kills, %.0f points; want 1, 3", kills, points)
	}
	if k, _ := cards.counts(); k != 1 {
		t.Fatalf("kill cards = %d, want 1", k)
	}
	// Both processes read the line once more.
	for i, q := range []*killfeed.PersistenceQueue{q1, q2} {
		if err := q.EnqueueAndWait(w.ctx, b08Event(t, at, "Target", "Hunter", 77)); err != nil {
			t.Fatalf("replay on process %d: %v", i+1, err)
		}
	}
	if again := w.totals(); again != want {
		t.Fatalf("after both processes read the line again:\n got  %+v\n want %+v", again, want)
	}
	if k, _ := cards.counts(); k != 1 {
		t.Fatalf("kill cards after the replays = %d, want 1", k)
	}
}

// A slow stage BEFORE the card (here the killer's streak increment, held by a row lock): the
// kill is already stored and its ranked RP awarded, but its card is not queued and the queue
// takes no other event until the stage returns. Nothing is lost and the order is kept.
func TestB08SlowStageBeforeCardHoldsCardAndQueuePostgres(t *testing.T) {
	w := newKillWorld(t, "b08-slowpre", 1)
	hunter := w.player("id-Hunter", "Hunter")
	if _, err := w.adapter.streaks.Increment(w.ctx, w.guildID, hunter); err != nil {
		t.Fatal(err)
	}
	cards := &cardRecorder{}
	q, _ := w.queue(0, cards)
	at := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)

	lock := b08Lock(t, w.pool, `UPDATE player_combat_stats SET updated_at=updated_at WHERE guild_id=$1 AND player_id=$2`, w.guildID, hunter)
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- q.EnqueueAndWait(w.ctx, b08Event(t, at, "Target", "Hunter", 77)) }()
	lock.waitBlocked()
	go func() { second <- q.EnqueueAndWait(w.ctx, b08Event(t, at.Add(time.Second), "Other", "Third", 20)) }()
	p6Await(t, "the second kill to be accepted into the queue", func() bool { return q.Depth() == 1 })

	held := w.totals()
	if held.Kills != 1 || held.PvPDeaths != 1 || held.RankedAwards != 1 || held.EventKills != 0 {
		t.Fatalf("while the stage is held: %+v, want the first kill stored with its death and RP, nothing of the second", held)
	}
	if k, _ := cards.counts(); k != 0 {
		t.Fatalf("while the stage is held %d cards are queued, want 0", k)
	}
	lock.release()
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	got := w.totals()
	if got.Kills != 2 || got.PvPDeaths != 2 || got.RankedAwards != 2 || got.EventKills != 2 || got.StreakSum != 3 {
		t.Fatalf("after the stage returned: %+v", got)
	}
	order := cards.killCards()
	if len(order) != 2 || order[0].Killer.Name != "Hunter" || order[1].Killer.Name != "Third" {
		t.Fatalf("cards out of log order: %d", len(order))
	}
}

// A slow stage AFTER the card (here the event score write, held by a row lock): the card is
// already queued, every reward the card shows is written, and still the queue takes no other
// event until the stage returns. This is the wait B08 asks about.
func TestB08SlowStageAfterCardHoldsQueueOnlyPostgres(t *testing.T) {
	w := newKillWorld(t, "b08-slowpost", 1)
	cards := &cardRecorder{}
	q, _ := w.queue(0, cards)
	at := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)
	// The hunter's first kill creates its event score row.
	if err := q.EnqueueAndWait(w.ctx, b08Event(t, at, "First", "Hunter", 50)); err != nil {
		t.Fatal(err)
	}
	hunter := w.player("id-Hunter", "Hunter")

	lock := b08Lock(t, w.pool, `UPDATE event_scores SET score=score WHERE event_id=$1 AND player_id=$2`, w.eventID, hunter)
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- q.EnqueueAndWait(w.ctx, b08Event(t, at.Add(time.Second), "Target", "Hunter", 77)) }()
	lock.waitBlocked()
	go func() { second <- q.EnqueueAndWait(w.ctx, b08Event(t, at.Add(2*time.Second), "Other", "Third", 20)) }()
	p6Await(t, "the third kill to be accepted into the queue", func() bool { return q.Depth() == 1 })

	if k, _ := cards.counts(); k != 2 {
		t.Fatalf("while the after-card stage is held %d cards are queued, want 2 (the held kill's card is out)", k)
	}
	held := w.totals()
	if held.Kills != 2 || held.RankedAwards != 2 || held.StreakSum != 2 || held.Lives != 2 || held.EventScoreKills != 1 {
		t.Fatalf("while the after-card stage is held: %+v", held)
	}
	select {
	case err := <-first:
		t.Fatalf("the queue answered the held kill before its last stage returned: %v", err)
	default:
	}
	lock.release()
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	got := w.totals()
	if got.Kills != 3 || got.EventKills != 3 || got.EventScoreKills != 3 || got.RankedAwards != 3 {
		t.Fatalf("after the stage returned: %+v", got)
	}
}
