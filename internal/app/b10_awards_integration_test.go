//go:build integration

package app

import (
	"testing"
	"time"
)

// B10 characterization, reward side (core optimization, phase 6). Nothing is changed here: these
// tests pin, on PostgreSQL with the production engine, queue and store adapter, that an event
// answered as a duplicate by the durable key writes NO reward a second time - and, for the two
// known collisions of that key, that a legitimate second event gets no reward at all.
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

// KNOWN LIMIT, pinned and not endorsed (see evidence/B10-identity-proposal.md). The durable key has
// no server in it: the same two players at the same clock second with the same weapon and distance
// on ANOTHER server of the guild are answered as a duplicate. Server B's kill gets no row, no
// victim death, no card, no ranked RP in server B's season, no streak, no bounty claim, no event
// point.
func TestB10SameSecondOnTwoServersRewardsOncePostgres(t *testing.T) {
	w := newKillWorld(t, "b10-servers", 2)
	clock := newP6Clock()
	_, target := w.player("id-Hunter", "Hunter"), w.player("id-Target", "Target")
	w.placeBounty(0, target, 1000)
	w.placeBounty(1, target, 2000) // server B's own bounty on the same player

	line := p6KillLine(clock.at(60), "Target", "Hunter", 86.4)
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
	files[0].put(clock.file(p6Dir), clock.head()+line, clock.start.Add(31*time.Minute))
	bots[0].poll()
	afterA := w.totals()
	wantA := killTotals{Kills: 1, PvPDeaths: 1, RankedAwards: 1, RankedRP: 100, StreakRows: 2, StreakSum: 1, BestStreakSum: 1,
		BountiesActive: 1, BountiesClaimed: 1, BountyPayouts: 1, BountyPoints: 1000, EventKills: 1, EventScore: 1, EventScoreKills: 1, Lives: 1, AnomalyFlags: 1}
	if afterA != wantA {
		t.Fatalf("server A:\n got  %+v\n want %+v", afterA, wantA)
	}

	files[1].put(clock.file(p6Dir), clock.head()+line, clock.start.Add(31*time.Minute))
	bots[1].poll()
	if got := bots[1].engine.Metrics().ExplicitKillsParsed; got != 1 {
		t.Fatalf("server B parsed %d kill lines, want 1", got)
	}
	if got := w.totals(); got != wantA {
		t.Fatalf("after server B read the same line the totals moved:\n got  %+v\n want %+v", got, wantA)
	}
	if k, _ := cards[1].counts(); k != 0 {
		t.Fatalf("server B queued %d kill cards, want 0 today", k)
	}
	var seasonB int
	if err := w.pool.QueryRow(w.ctx, `SELECT COUNT(*) FROM ranked_awards WHERE season_id=$1`, w.seasons[1]).Scan(&seasonB); err != nil {
		t.Fatal(err)
	}
	if seasonB != 0 {
		t.Fatalf("server B's season has %d awards, want 0 today", seasonB)
	}
	t.Log("PINNED: server B's kill at the same clock second was not stored, posted or rewarded; its bounty stays ACTIVE")
}

// KNOWN LIMIT, pinned and not endorsed. The durable key has no day in it: the same two players at
// the same clock second with the same weapon and distance on the NEXT day (another ADM file,
// another offset) are answered as a duplicate. A kill one second later is a new event and is
// rewarded normally.
func TestB10SameSecondOnTwoDaysRewardsOncePostgres(t *testing.T) {
	w := newKillWorld(t, "b10-days", 1)
	_, target := w.player("id-Hunter", "Hunter"), w.player("id-Target", "Target")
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
	before := w.totals()
	dayTwo := today.head() + p6KillLine(second, "Target", "Hunter", 86.4) + p6DeathLine(today.at(90), "Starved")
	files.put(today.file(p6Dir), dayTwo, today.start.Add(31*time.Minute))
	botTwo.poll()
	m := botTwo.engine.Metrics()
	if m.ExplicitKillsParsed != 1 || m.DeathsParsed != 1 {
		t.Fatalf("day two parsed %d kills and %d deaths, want 1 and 1 (the lines were read)", m.ExplicitKillsParsed, m.DeathsParsed)
	}
	if got := w.totals(); got != before {
		t.Fatalf("day two's kill and death at the same second changed the totals:\n got  %+v\n want %+v", got, before)
	}
	if k, d := cards.counts(); k != 1 || d != 1 {
		t.Fatalf("cards after day two: %d kills, %d deaths, want 1 and 1 (day one's only)", k, d)
	}
	t.Log("PINNED: day two's kill and death at the same clock second were not stored, posted or rewarded; the bounty stays ACTIVE")

	// One second later is a new event with every reward.
	files.put(today.file(p6Dir), dayTwo+p6KillLine(today.at(61), "Target", "Hunter", 86.4), today.start.Add(32*time.Minute))
	botTwo.poll()
	got := w.totals()
	want := before
	want.Kills, want.PvPDeaths = 2, 2
	want.RankedAwards, want.RankedRP = 2, 200
	want.StreakSum, want.BestStreakSum = 2, 2
	want.BountiesActive, want.BountiesClaimed, want.BountyPayouts, want.BountyPoints = 0, 1, 1, 3000
	want.EventKills, want.EventScore, want.EventScoreKills = 2, 2, 2
	want.Lives = 3
	want.AnomalyFlags = got.AnomalyFlags // the pair check's own rule; not part of this test
	if got != want {
		t.Fatalf("the kill one second later:\n got  %+v\n want %+v", got, want)
	}
	if k, _ := cards.counts(); k != 2 {
		t.Fatalf("kill cards = %d, want 2", k)
	}
}
