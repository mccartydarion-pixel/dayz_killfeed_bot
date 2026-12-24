//go:build integration

package app

import (
	"testing"
	"time"
)

// B10, reward side (core optimization, phase 6; the two collision cases fixed by F9). On PostgreSQL
// with the production engine, queue and store adapter: an event answered as a duplicate by the
// durable key writes NO reward a second time - and the same details on another server of the
// guild, or in another ADM boot of the same server, are a second event with every reward of its
// own, once.
//
// Counted per guild (killWorld.totals): kills, PvP victim deaths, other deaths, ranked awards and
// RP, streak rows and sums, bounties and bounty payouts, event kills and score, ended lives, kill
// and death cards. A tournament round is not in this fixture (no live tournament).

// p6Clock is a game server's local clock (UTC here): an ADM file that started half an hour ago.
// The engine derives each line's event time from the file's date, the line's clock and the known
// UTC offset, as in production.
type p6Clock struct{ start time.Time }

func newP6Clock() p6Clock {
	return p6Clock{start: time.Now().UTC().Add(-30 * time.Minute).Truncate(time.Second)}
}

func (c p6Clock) file(dir string) string {
	return dir + "/DayZServer_PS4_x64_" + c.start.Format("2006-01-02_15-04-05") + ".ADM"
}

func (c p6Clock) head() string {
	return "\n\n******************************************************************************\nAdminLog started on " +
		c.start.Format("2006-01-02") + " at " + c.start.Format("15:04:05") + "\n"
}

// at is the clock n seconds after the test began (30 minutes into the file). A fixture written
// just before (a bounty, a streak) is therefore older than the line, and the line is at most a
// minute or two ahead of the bot's clock, inside the window the engine accepts.
func (c p6Clock) at(seconds int) string {
	return c.start.Add(30*time.Minute + time.Duration(seconds)*time.Second).Format("15:04:05")
}

const p6Dir = "/games/p6/noftp/dayzps/config"

// One kill with every reward attached, then the same bytes again: in the same read, by the same
// process after its in-memory key was lost, and by a new process. Every total stays where the
// first processing left it.
func TestB10ReplayRepeatsNoRewardPostgres(t *testing.T) {
	w := newKillWorld(t, "b10-replay", 1)
	clock := newP6Clock()
	files, cards := newP6Files(), &cardRecorder{}
	path := clock.file(p6Dir)
	files.put(path, clock.head(), clock.start)

	hunter, target := w.player("id-Hunter", "Hunter"), w.player("id-Target", "Target")
	w.link(hunter, "discord-hunter")
	w.placeBounty(0, target, 5000)
	// The target is on a streak of 3 that this kill ends.
	for i := 0; i < 3; i++ {
		if _, err := w.adapter.streaks.Increment(w.ctx, w.guildID, target); err != nil {
			t.Fatal(err)
		}
	}

	bot := w.bot(0, files, cards)
	bot.poll() // first install: baseline at the end of the header
	kill := p6KillLine(clock.at(60), "Target", "Hunter", 86.4)
	died := p6DeathLine(clock.at(90), "Starved")
	content := clock.head() + kill + kill + died + died
	files.put(path, content, clock.start.Add(31*time.Minute))
	bot.poll()

	want := killTotals{Kills: 1, PvPDeaths: 1, OtherDeaths: 1, RankedAwards: 1, RankedRP: 100,
		StreakRows: 2, StreakSum: 1, BestStreakSum: 4, // hunter 1 (best 1), target reset to 0 (best 3)
		BountiesClaimed: 1, BountyPayouts: 1, BountyPoints: 5000,
		EventKills: 1, EventScore: 1, EventScoreKills: 1, Lives: 2, AnomalyFlags: 1}
	check := func(what string) {
		t.Helper()
		if got := w.totals(); got != want {
			t.Fatalf("%s:\n got  %+v\n want %+v", what, got, want)
		}
		if k, d := cards.counts(); k != 1 || d != 1 {
			t.Fatalf("%s: %d kill cards and %d death cards, want 1 and 1", what, k, d)
		}
		if cur, best := w.streak(hunter); cur != 1 || best != 1 {
			t.Fatalf("%s: hunter streak %d (best %d), want 1 (1)", what, cur, best)
		}
		if cur, best := w.streak(target); cur != 0 || best != 3 {
			t.Fatalf("%s: target streak %d (best %d), want 0 (3)", what, cur, best)
		}
	}
	check("first processing, the line present twice")
	card := cards.killCards()[0]
	if !card.BountyClaimed || card.BountyPoints != 5000 || card.KillerStreak == nil || *card.KillerStreak != 1 {
		t.Fatalf("the card of the first processing: bounty=%v/%d killerStreak=%v", card.BountyClaimed, card.BountyPoints, card.KillerStreak)
	}

	// A new process reads the same bytes from byte zero (its checkpoint is gone).
	bot.stop()
	if _, err := w.pool.Exec(w.ctx, `UPDATE adm_checkpoints SET byte_offset=0, pending_partial_line='' WHERE guild_id=$1`, w.guildID); err != nil {
		t.Fatal(err)
	}
	files.put(path, content, clock.start.Add(32*time.Minute))
	second := w.bot(0, files, cards)
	second.poll()
	if got := second.engine.Metrics().ExplicitKillsParsed; got != 2 {
		t.Fatalf("the replay parsed %d kill lines, want 2", got)
	}
	check("after a new process replayed the file")

	// The award reconciler (the only automatic retry) finds nothing to repair and adds nothing.
	if _, err := w.adapter.ranked.ReconcileServerAwards(w.ctx, w.servers[0]); err != nil {
		t.Fatal(err)
	}
	check("after the ranked award reconcile")
}

// p6Replay makes a new process for one server read its file again from byte zero and checks that
// the bytes really were parsed again.
func p6Replay(t *testing.T, w *killWorld, serverIdx int, files *p6Files, cards *cardRecorder, path, content string, modified time.Time, wantKills, wantDeaths int64) {
	t.Helper()
	if _, err := w.pool.Exec(w.ctx, `UPDATE adm_checkpoints SET byte_offset=0, pending_partial_line='' WHERE guild_id=$1 AND server_id=$2`,
		w.guildID, w.servers[serverIdx]); err != nil {
		t.Fatal(err)
	}
	files.put(path, content, modified)
	again := w.bot(serverIdx, files, cards)
	again.poll()
	if m := again.engine.Metrics(); m.ExplicitKillsParsed != wantKills || m.DeathsParsed != wantDeaths {
		t.Fatalf("the replay on server %d parsed %d kills and %d deaths, want %d and %d", serverIdx, m.ExplicitKillsParsed, m.DeathsParsed, wantKills, wantDeaths)
	}
	again.stop()
}

// F9 (was the pinned known limit "the durable key has no server in it"): the same two players at
// the same clock second with the same weapon and distance on ANOTHER server of the guild are that
// server's own kill. It gets its row, its victim death, its card, ranked RP in its own season, its
// streak step, its own bounty claim and its event point - once, also when both files are read again.
func TestB10SameSecondOnTwoServersRewardsEachPostgres(t *testing.T) {
	w := newKillWorld(t, "b10-servers", 2)
	clock := newP6Clock()
	hunter, target := w.player("id-Hunter", "Hunter"), w.player("id-Target", "Target")
	w.placeBounty(0, target, 1000)
	w.placeBounty(1, target, 2000) // server B's own bounty on the same player

	line := p6KillLine(clock.at(60), "Target", "Hunter", 86.4)
	died := p6DeathLine(clock.at(90), "Starved")
	content := clock.head() + line + died
	cards := []*cardRecorder{{}, {}}
	var bots []*p6Bot
	var files []*p6Files
	for i := range w.servers {
		f := newP6Files()
		f.put(clock.file(p6Dir), clock.head(), clock.start)
		b := w.bot(i, f, cards[i])
		b.poll()
		bots, files = append(bots, b), append(files, f)
	}
	files[0].put(clock.file(p6Dir), content, clock.start.Add(31*time.Minute))
	bots[0].poll()
	afterA := w.totals()
	wantA := killTotals{Kills: 1, PvPDeaths: 1, OtherDeaths: 1, RankedAwards: 1, RankedRP: 100, StreakRows: 2, StreakSum: 1, BestStreakSum: 1,
		BountiesActive: 1, BountiesClaimed: 1, BountyPayouts: 1, BountyPoints: 1000, EventKills: 1, EventScore: 1, EventScoreKills: 1, Lives: 2, AnomalyFlags: 1}
	if afterA != wantA {
		t.Fatalf("server A:\n got  %+v\n want %+v", afterA, wantA)
	}

	// Server B writes the same two lines (the same file name too: both servers booted in the
	// same second).
	files[1].put(clock.file(p6Dir), content, clock.start.Add(31*time.Minute))
	bots[1].poll()
	if m := bots[1].engine.Metrics(); m.ExplicitKillsParsed != 1 || m.DeathsParsed != 1 {
		t.Fatalf("server B parsed %d kill lines and %d death lines, want 1 and 1", m.ExplicitKillsParsed, m.DeathsParsed)
	}
	wantBoth := killTotals{Kills: 2, PvPDeaths: 2, OtherDeaths: 2, RankedAwards: 2, RankedRP: 200,
		StreakRows: 2, StreakSum: 2, BestStreakSum: 2, // the hunter's streak is the guild's: 2 kills
		BountiesClaimed: 2, BountyPayouts: 2, BountyPoints: 3000,
		EventKills: 2, EventScore: 2, EventScoreKills: 2, Lives: 4}
	check := func(what string) {
		t.Helper()
		got := w.totals()
		wantBoth.AnomalyFlags = got.AnomalyFlags // the pair check's own rule; not part of this test
		if got != wantBoth {
			t.Fatalf("%s:\n got  %+v\n want %+v", what, got, wantBoth)
		}
		for i, c := range cards {
			if k, d := c.counts(); k != 1 || d != 1 {
				t.Fatalf("%s: server %d queued %d kill cards and %d death cards, want 1 and 1", what, i, k, d)
			}
		}
		for i, season := range w.seasons {
			var awards int
			var rp int64
			if err := w.pool.QueryRow(w.ctx, `SELECT COUNT(*), COALESCE(SUM(amount),0) FROM ranked_awards WHERE season_id=$1`, season).Scan(&awards, &rp); err != nil {
				t.Fatal(err)
			}
			if awards != 1 || rp != 100 {
				t.Fatalf("%s: server %d's season has %d awards worth %d RP, want 1 and 100", what, i, awards, rp)
			}
		}
		var onA, onB int
		if err := w.pool.QueryRow(w.ctx, `SELECT COUNT(*) FILTER (WHERE server_id=$2), COUNT(*) FILTER (WHERE server_id=$3) FROM kills WHERE guild_id=$1`,
			w.guildID, w.servers[0], w.servers[1]).Scan(&onA, &onB); err != nil {
			t.Fatal(err)
		}
		if onA != 1 || onB != 1 {
			t.Fatalf("%s: kills per server = %d / %d, want 1 / 1", what, onA, onB)
		}
		if cur, best := w.streak(hunter); cur != 2 || best != 2 {
			t.Fatalf("%s: hunter streak %d (best %d), want 2 (2)", what, cur, best)
		}
	}
	check("after server B read the same lines")
	if card := cards[1].killCards()[0]; !card.BountyClaimed || card.BountyPoints != 2000 {
		t.Fatalf("server B's card: bounty=%v/%d, want its own bounty of 2000 claimed", card.BountyClaimed, card.BountyPoints)
	}

	// Both files read again by new processes: nothing moves.
	bots[0].stop()
	bots[1].stop()
	p6Replay(t, w, 0, files[0], cards[0], clock.file(p6Dir), content, clock.start.Add(32*time.Minute), 1, 1)
	check("after server A's file was read again")
	p6Replay(t, w, 1, files[1], cards[1], clock.file(p6Dir), content, clock.start.Add(32*time.Minute), 1, 1)
	check("after server B's file was read again")
	for i := range w.servers {
		if _, err := w.adapter.ranked.ReconcileServerAwards(w.ctx, w.servers[i]); err != nil {
			t.Fatal(err)
		}
	}
	check("after the ranked award reconcile")
}

// F9 (was the pinned known limit "the durable key has no day in it"): the same two players at the
// same clock second with the same weapon and distance on the NEXT day - another boot of the game
// server, so another ADM file - are that day's own kill, and the player who starves at the same
// second as yesterday dies again. Each gets every reward once, also when day two's file is read
// again. A kill one second later is a further event.
func TestB10SameSecondOnTwoDaysRewardsEachPostgres(t *testing.T) {
	w := newKillWorld(t, "b10-days", 1)
	hunter, target := w.player("id-Hunter", "Hunter"), w.player("id-Target", "Target")
	today := newP6Clock()
	yesterday := p6Clock{start: today.start.AddDate(0, 0, -1)}
	second := today.at(60) // the same wall-clock second on both days

	// Day one, read by yesterday's boot file. (Its lines are just under 24 hours old, so they
	// still get a derived event time: both days are stored with their own, different, date.)
	files, cards := newP6Files(), &cardRecorder{}
	files.put(yesterday.file(p6Dir), yesterday.head(), yesterday.start)
	bot := w.bot(0, files, cards)
	bot.poll()
	files.put(yesterday.file(p6Dir), yesterday.head()+p6KillLine(second, "Target", "Hunter", 86.4)+p6DeathLine(today.at(90), "Starved"), yesterday.start.Add(31*time.Minute))
	bot.poll()
	dayOne := w.totals()
	wantDayOne := killTotals{Kills: 1, PvPDeaths: 1, OtherDeaths: 1, RankedAwards: 1, RankedRP: 100, StreakRows: 2, StreakSum: 1, BestStreakSum: 1,
		EventKills: 1, EventScore: 1, EventScoreKills: 1, Lives: 2, AnomalyFlags: 1}
	if dayOne != wantDayOne {
		t.Fatalf("day one:\n got  %+v\n want %+v", dayOne, wantDayOne)
	}
	var storedDay time.Time
	if err := w.pool.QueryRow(w.ctx, `SELECT event_time FROM kills WHERE guild_id=$1`, w.guildID).Scan(&storedDay); err != nil {
		t.Fatal(err)
	}
	if storedDay.UTC().Format("2006-01-02") != yesterday.start.Add(31*time.Minute).Format("2006-01-02") {
		t.Fatalf("day one's kill is stored with event time %s, want yesterday's date", storedDay)
	}
	bot.stop()

	// Day two: the game server restarted (a new ADM file) and so did the bot. A bounty is placed
	// on the target. Then the same second comes round: same players, same weapon, same distance,
	// and the same player starves at the same second as yesterday.
	files.put(today.file(p6Dir), today.head(), today.start)
	botTwo := w.bot(0, files, cards)
	botTwo.poll() // selects today's boot; the stored checkpoint is yesterday's file, so it baselines
	w.placeBounty(0, target, 3000)
	dayTwo := today.head() + p6KillLine(second, "Target", "Hunter", 86.4) + p6DeathLine(today.at(90), "Starved")
	files.put(today.file(p6Dir), dayTwo, today.start.Add(31*time.Minute))
	botTwo.poll()
	m := botTwo.engine.Metrics()
	if m.ExplicitKillsParsed != 1 || m.DeathsParsed != 1 {
		t.Fatalf("day two parsed %d kills and %d deaths, want 1 and 1 (the lines were read)", m.ExplicitKillsParsed, m.DeathsParsed)
	}
	want := killTotals{Kills: 2, PvPDeaths: 2, OtherDeaths: 2, RankedAwards: 2, RankedRP: 200, StreakRows: 2, StreakSum: 2, BestStreakSum: 2,
		BountiesClaimed: 1, BountyPayouts: 1, BountyPoints: 3000, EventKills: 2, EventScore: 2, EventScoreKills: 2, Lives: 4}
	check := func(what string, killCards, deathCards int) {
		t.Helper()
		got := w.totals()
		want.AnomalyFlags = got.AnomalyFlags // the pair check's own rule; not part of this test
		if got != want {
			t.Fatalf("%s:\n got  %+v\n want %+v", what, got, want)
		}
		if k, d := cards.counts(); k != killCards || d != deathCards {
			t.Fatalf("%s: %d kill cards and %d death cards, want %d and %d", what, k, d, killCards, deathCards)
		}
	}
	check("day two's kill and death at the same second", 2, 2)
	var days []string
	rows, err := w.pool.Query(w.ctx, `SELECT to_char(event_time AT TIME ZONE 'UTC','YYYY-MM-DD') FROM kills WHERE guild_id=$1 ORDER BY event_time`, w.guildID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			t.Fatal(err)
		}
		days = append(days, d)
	}
	rows.Close()
	dayOf := func(c p6Clock) string { return c.start.Add(31 * time.Minute).Format("2006-01-02") }
	if len(days) != 2 || days[0] != dayOf(yesterday) || days[1] != dayOf(today) {
		t.Fatalf("the two kills are stored on %v, want %s and %s", days, dayOf(yesterday), dayOf(today))
	}
	if cur, best := w.streak(hunter); cur != 2 || best != 2 {
		t.Fatalf("hunter streak %d (best %d), want 2 (2)", cur, best)
	}

	// Day two's file read again from byte zero by a new process: nothing moves.
	botTwo.stop()
	p6Replay(t, w, 0, files, cards, today.file(p6Dir), dayTwo, today.start.Add(32*time.Minute), 1, 1)
	check("after day two's file was read again", 2, 2)
	if _, err := w.adapter.ranked.ReconcileServerAwards(w.ctx, w.servers[0]); err != nil {
		t.Fatal(err)
	}
	check("after the ranked award reconcile", 2, 2)

	// One second later is a further event: stored, given its victim death, posted and scored.
	// Its ranked award is this season's same-victim wait (COOLDOWN, 0 RP: the target was killed
	// by the same hunter a second earlier), which is the ranked rule and not the event key.
	botThree := w.bot(0, files, cards)
	botThree.poll()
	files.put(today.file(p6Dir), dayTwo+p6KillLine(today.at(61), "Target", "Hunter", 86.4), today.start.Add(33*time.Minute))
	botThree.poll()
	want.Kills, want.PvPDeaths = 3, 3
	want.RankedAwards = 3 // 2 AWARDED + 1 COOLDOWN
	want.StreakSum, want.BestStreakSum = 3, 3
	want.EventKills, want.EventScore, want.EventScoreKills = 3, 3, 3
	got := w.totals()
	want.Lives = got.Lives // the life tracker's own 10 s duplicate window; not part of this test
	check("the kill one second later", 3, 2)
}
