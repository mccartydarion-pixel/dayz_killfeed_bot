//go:build integration

package discord

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yourname/dayz-killfeed/internal/database"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// PH04b, the cost of recording a rotating feed's cards (hardening/evidence/PH04b-journal-cost.md).
// Not a load test: one producer, a local PostgreSQL, a few hundred cards. It counts what a card
// costs the database - statements, round trips, rows - and how long a producer is held when the
// journal does not answer.

// costTracer counts the statements (and the prepares) a pool sends while it is switched on.
type costTracer struct {
	mu       sync.Mutex
	on       bool
	stmts    map[string]int
	prepares int
}

func (c *costTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.mu.Lock()
	if c.on {
		c.stmts[costKind(data.SQL)]++
	}
	c.mu.Unlock()
	return ctx
}
func (c *costTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (c *costTracer) TracePrepareStart(ctx context.Context, _ *pgx.Conn, _ pgx.TracePrepareStartData) context.Context {
	return ctx
}
func (c *costTracer) TracePrepareEnd(_ context.Context, _ *pgx.Conn, data pgx.TracePrepareEndData) {
	c.mu.Lock()
	if c.on && !data.AlreadyPrepared {
		c.prepares++ // a statement text's first use on a connection: one more round trip
	}
	c.mu.Unlock()
}

// costKind names a statement by what it does to which table.
func costKind(sql string) string {
	s := strings.Join(strings.Fields(sql), " ")
	has := func(sub string) bool { return strings.Contains(s, sub) }
	switch {
	case has("DELETE FROM discord_feed_owed_cards WHERE created_at <"), has("DELETE FROM discord_feed_cards WHERE"):
		// The feed's purge of rows past their retention: at start and then hourly, never per card.
		return "housekeeping: purge of old rows"
	case has("DELETE FROM discord_feed_owed_cards") && has("INSERT INTO discord_feed_cards"):
		return "journal: claim (delete owed row + insert card row, one statement)"
	case has("INSERT INTO discord_feed_cards"):
		return "journal: insert card row"
	case has("UPDATE discord_feed_cards"):
		return "journal: update card rows"
	case has("DELETE FROM discord_feed_cards"):
		return "journal: delete card rows"
	case has("FROM discord_feed_cards"):
		return "journal: read"
	case has("INSERT INTO kills") && has("discord_feed_owed_cards"):
		return "event: insert kill + its owed row (one statement)"
	case has("INSERT INTO deaths") && has("discord_feed_owed_cards"):
		return "event: insert death + its owed row (one statement)"
	case has("discord_feed_owed_cards"):
		return "owed: other (" + costHead(s) + ")"
	case has("INSERT INTO kills"):
		return "event: insert kill"
	case has("INSERT INTO deaths"):
		return "event: insert death"
	case has("players"):
		return "event: player upsert/read"
	}
	return "other: " + costHead(s)
}

func costHead(s string) string {
	if len(s) > 48 {
		return s[:48]
	}
	return s
}

// measure runs fn with counting on and returns what the pool sent meanwhile.
func (c *costTracer) measure(fn func()) (stmts map[string]int, prepares int) {
	c.mu.Lock()
	c.on, c.stmts, c.prepares = true, map[string]int{}, 0
	c.mu.Unlock()
	fn()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.on = false
	return c.stmts, c.prepares
}

func costSum(stmts map[string]int, prefix string) (n int) {
	for kind, count := range stmts {
		if strings.HasPrefix(kind, prefix) {
			n += count
		}
	}
	return n
}

func costLog(t *testing.T, label string, cards int, stmts map[string]int, prepares int) {
	t.Helper()
	kinds := make([]string, 0, len(stmts))
	total := 0
	for kind, n := range stmts {
		kinds = append(kinds, kind)
		total += n
	}
	sort.Strings(kinds)
	for _, kind := range kinds {
		t.Logf("PH04b-COST|%s|%d cards|%s|%d|%.2f per card", label, cards, kind, stmts[kind], float64(stmts[kind])/float64(cards))
	}
	t.Logf("PH04b-COST|%s|%d cards|TOTAL statements %d (%.2f per card), first-use prepares %d, round trips %d (%.2f per card)",
		label, cards, total, float64(total)/float64(cards), prepares, total+prepares, float64(total+prepares)/float64(cards))
}

func costTimes(d []time.Duration) string {
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	at := func(q float64) time.Duration { return d[int(q*float64(len(d)-1))].Round(10 * time.Microsecond) }
	var sum time.Duration
	for _, v := range d {
		sum += v
	}
	// (the mean is the number to read on Windows, whose clock steps in about half a millisecond)
	return fmt.Sprintf("mean %s, p50 %s, p90 %s, p99 %s, max %s", (sum / time.Duration(len(d))).Round(10*time.Microsecond), at(0.5), at(0.9), at(0.99), d[len(d)-1].Round(10*time.Microsecond))
}

// costPool is a second pool on the test database that counts what it sends.
func costPool(t *testing.T) (*pgxpool.Pool, *costTracer) {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	tracer := &costTracer{stmts: map[string]int{}}
	cfg.ConnConfig.Tracer = tracer
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, tracer
}

func costFeed(t *testing.T, emu *discordEmu, name string, j FeedJournal, key string) (*RotatingFeed, string) {
	t.Helper()
	ch := testChannel(t, emu, name)
	s := newTestSession(t, 5*time.Second)
	store := NewInMemorySetupStore()
	_ = store.Save(GuildSetup{GuildID: "g1", KillfeedChannelID: ch})
	// A cycle no test waits for: the cycles are run by hand, so nothing but the enqueue path
	// touches the journal while that path is measured.
	f := NewRotatingFeed(NewFeedSession(s), store, "g1", func(g *GuildSetup) string { return g.KillfeedChannelID }, time.Hour, 10)
	f.SetMode(FeedModeRotating)
	f.SetJournal(j, key)
	ctx, cancel := context.WithCancel(context.Background())
	go f.Run(ctx)
	t.Cleanup(func() { cancel(); f.WaitDone() })
	eventually(t, "the feed to have read its journal", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.restored
	})
	return f, ch
}

func costRows(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) (n int) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// One journal write per card on the enqueue path - one statement, one row - whether the card
// is recorded on its own or by claiming its owed row; and nothing else of the journal is touched
// on that path.
func TestPH04bRotatingJournalCostPerCard(t *testing.T) {
	if os.Getenv(crashChildEnv) == "1" {
		t.Skip("parent only")
	}
	db := crashDB(t)
	freshLedger(t)
	pool, tracer := costPool(t)
	journal := repository.NewFeedCardRepository(pool)
	suffix := time.Now().UnixNano()
	emu := newDiscordEmu()

	t.Run("a card recorded on its own (no owed row)", func(t *testing.T) {
		const cards = 200
		key := fmt.Sprintf("KILLFEED:cost-plain-%d", suffix)
		t.Cleanup(func() {
			_, _ = db.Pool.Exec(context.Background(), `DELETE FROM discord_feed_cards WHERE feed_key=$1`, key)
		})
		f, _ := costFeed(t, emu, "cost-plain", journal, key)
		waits := make([]time.Duration, 0, cards)
		stmts, prepares := tracer.measure(func() {
			for n := 1; n <= cards; n++ {
				start := time.Now()
				f.EnqueueTimed(card(n), killfeed.FeedTiming{ParsedAt: start})
				waits = append(waits, time.Since(start))
			}
		})
		costLog(t, "enqueue, plain card", cards, stmts, prepares)
		t.Logf("PH04b-COST|enqueue, plain card|producer wait per card: %s", costTimes(waits))
		rows := costRows(t, db.Pool, `SELECT COUNT(*) FROM discord_feed_cards WHERE feed_key=$1`, key)
		if got := costSum(stmts, "journal:"); got != cards || stmts["journal: insert card row"] != cards || rows != cards {
			t.Fatalf("%d cards: %d journal statements (%v), %d rows; want one insert and one row per card", cards, got, stmts, rows)
		}
		if len(stmts)-costSum(stmts, "housekeeping:") > 1 || costSum(stmts, "housekeeping:") > 2 {
			// (the feed's start-up purge, two statements once, may still be on its way)
			t.Fatalf("the enqueue path sent something besides the card's insert: %v", stmts)
		}
		if h := f.Health(); h.Pending != cards || h.MemoryOnly != 0 {
			t.Fatalf("every card must be waiting and recorded: %+v", h)
		}
	})

	t.Run("a card recorded by claiming its owed row (kill through the queue)", func(t *testing.T) {
		const cards = 100
		key := fmt.Sprintf("KILLFEED:cost-owed-%d", suffix)
		guildID, err := repository.NewGuildRepository(db.Pool).UpsertGuild(context.Background(), repository.GuildRecord{DiscordGuildID: fmt.Sprintf("cost-owed-%d", suffix)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = db.Pool.Exec(context.Background(), `DELETE FROM discord_feed_cards WHERE feed_key=$1`, key)
			_, _ = db.Pool.Exec(context.Background(), `DELETE FROM guilds WHERE id=$1`, guildID) // this test's guild only
		})
		server, err := repository.NewServerRepository(db.Pool).UpsertGameServer(context.Background(), repository.GameServer{GuildID: guildID, Provider: "fixture",
			ProviderServiceID: fmt.Sprintf("cost-owed-%d", suffix), Game: "dayz", Platform: "PLAYSTATION", Status: "CONNECTED", Active: true})
		if err != nil {
			t.Fatal(err)
		}
		f, _ := costFeed(t, emu, "cost-owed", journal, key)
		// The production queue and repositories on the counting pool; the default waiting age, so
		// the queue's own look takes nothing that is being worked on.
		q := crashOwedQueue(&database.DB{Pool: pool}, f, guildID, server.ID, 0, nil)
		ctx, cancel := context.WithCancel(context.Background())
		go q.Run(ctx)
		t.Cleanup(func() { cancel(); q.Close() })
		eventually(t, "the queue's first look", func() bool { return q.CardRecovery().Looks > 0 })

		waits := make([]time.Duration, 0, cards)
		stmts, prepares := tracer.measure(func() {
			for n := 1; n <= cards; n++ {
				start := time.Now()
				if err := q.EnqueueAndWait(context.Background(), crashOwedKill(n)); err != nil {
					t.Fatal(err)
				}
				waits = append(waits, time.Since(start))
			}
		})
		costLog(t, "kill stored + card recorded", cards, stmts, prepares)
		t.Logf("PH04b-COST|kill stored + card recorded|whole event (players, kill, death, card) per kill: %s", costTimes(waits))
		journalRows := costRows(t, db.Pool, `SELECT COUNT(*) FROM discord_feed_cards WHERE feed_key=$1`, key)
		owedRows := costRows(t, db.Pool, `SELECT COUNT(*) FROM discord_feed_owed_cards WHERE guild_id=$1`, guildID)
		kills := costRows(t, db.Pool, `SELECT COUNT(*) FROM kills WHERE guild_id=$1`, guildID)
		t.Logf("PH04b-COST|kill stored + card recorded|rows afterwards: kills %d, journal rows %d, owed rows %d (each owed row lived from its kill's commit to its card's claim)", kills, journalRows, owedRows)
		claim := "journal: claim (delete owed row + insert card row, one statement)"
		if got := costSum(stmts, "journal:"); got != cards || stmts[claim] != cards {
			t.Fatalf("%d kills: %d journal statements (%v); want exactly one claim per card", cards, got, stmts)
		}
		if stmts["event: insert kill + its owed row (one statement)"] != cards || costSum(stmts, "owed:") != 0 {
			t.Fatalf("the owed row must ride on the kill's own insert and need no statement of its own: %v", stmts)
		}
		if kills != cards || journalRows != cards || owedRows != 0 {
			t.Fatalf("rows: kills %d, journal %d, owed %d; want %d, %d, 0", kills, journalRows, owedRows, cards, cards)
		}
	})

	t.Run("the rest of a card's life (one cycle of 10, then the next cycle)", func(t *testing.T) {
		const cards = 10
		key := fmt.Sprintf("KILLFEED:cost-cycle-%d", suffix)
		t.Cleanup(func() {
			_, _ = db.Pool.Exec(context.Background(), `DELETE FROM discord_feed_cards WHERE feed_key=$1`, key)
		})
		f, ch := costFeed(t, emu, "cost-cycle", journal, key)
		for n := 1; n <= cards; n++ {
			f.EnqueueTimed(card(n), killfeed.FeedTiming{ParsedAt: time.Now()})
		}
		stmts, prepares := tracer.measure(f.flush)
		costLog(t, "cycle that posts the batch", cards, stmts, prepares)
		if got := len(emu.titles(ch)); got != cards {
			t.Fatalf("%d cards in the channel after the cycle, want %d", got, cards)
		}
		stmts, prepares = tracer.measure(f.flush)
		costLog(t, "next cycle (removes the batch)", cards, stmts, prepares)
		if got := len(emu.titles(ch)); got != 0 {
			t.Fatalf("%d cards still in the channel after the next cycle", got)
		}
		t.Logf("PH04b-COST|cycle|rows still open for the feed afterwards: %d", len(openCards(t, repository.NewFeedCardRepository(db.Pool), key)))
	})
}

// hungJournal is the journal with a database that stops answering: while down, a write waits
// until its caller gives up.
type hungJournal struct {
	*repository.FeedCardRepository
	down   atomic.Bool
	writes atomic.Int64
}

func (j *hungJournal) Record(ctx context.Context, feedKey string, cards []repository.FeedCard) error {
	if j.down.Load() {
		j.writes.Add(1)
		<-ctx.Done()
		return ctx.Err()
	}
	return j.FeedCardRepository.Record(ctx, feedKey, cards)
}

func (j *hungJournal) RecordClaim(ctx context.Context, feedKey string, c repository.FeedCard) (bool, error) {
	if j.down.Load() {
		j.writes.Add(1)
		<-ctx.Done()
		return false, ctx.Err()
	}
	return j.FeedCardRepository.RecordClaim(ctx, feedKey, c)
}

// A journal that does not answer holds ONE producer for its one write's timeout and no longer;
// the cards that follow are not made to wait at all, during the pause or after it, while
// unrecorded cards are ahead of them; none is lost; and when the journal answers again the feed
// records them itself. The production timeout and pause.
func TestPH04bJournalOutageDoesNotHoldTheProducerPastItsTimeout(t *testing.T) {
	if os.Getenv(crashChildEnv) == "1" {
		t.Skip("parent only")
	}
	db := crashDB(t)
	freshLedger(t)
	key := fmt.Sprintf("KILLFEED:cost-outage-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM discord_feed_cards WHERE feed_key=$1`, key)
	})
	j := &hungJournal{FeedCardRepository: repository.NewFeedCardRepository(db.Pool)}
	f, _ := costFeed(t, newDiscordEmu(), "cost-outage", j, key)
	const slack = 500 * time.Millisecond
	timed := func(fn func()) time.Duration { start := time.Now(); fn(); return time.Since(start) }

	healthy := timed(func() { f.EnqueueTimed(card(1), killfeed.FeedTiming{ParsedAt: time.Now()}) })
	j.down.Store(true)
	first := timed(func() { f.EnqueueTimed(card(2), killfeed.FeedTiming{ParsedAt: time.Now()}) })
	if first < feedIntentTimeout-slack || first > feedIntentTimeout+slack {
		t.Fatalf("the first card of the outage held its producer %s; want the write's timeout, %s", first, feedIntentTimeout)
	}
	var worst time.Duration
	following := timed(func() {
		for n := 3; n <= 102; n++ {
			if d := timed(func() { f.EnqueueTimed(card(n), killfeed.FeedTiming{ParsedAt: time.Now()}) }); d > worst {
				worst = d
			}
		}
	})
	if worst > 100*time.Millisecond || j.writes.Load() != 1 {
		t.Fatalf("cards behind a failed write must not wait: worst %s, %d writes attempted (want 1)", worst, j.writes.Load())
	}
	// The same bound for a card that comes with an owed row (the claim is the write).
	owed := timed(func() {
		f.EnqueueCard(card(103), killfeed.FeedTiming{ParsedAt: time.Now()}, CardIntent{Owed: &repository.OwedCardKey{GuildID: 1, Kind: repository.OwedCardKill, Ref: "cost-outage"}})
	})
	if owed > 100*time.Millisecond {
		t.Fatalf("a card with an owed row waited %s behind the failed write", owed)
	}
	h := f.Health()
	if h.Pending != 103 || h.MemoryOnly != 102 {
		t.Fatalf("no card may be lost, and the unrecorded ones must say so: %+v", h)
	}
	// The pause ends and the journal is still out. A producer is not held again: unrecorded
	// cards are waiting ahead of its card, so the write is the feed goroutine's, in order.
	time.Sleep(feedIntentBackoff + 100*time.Millisecond - following - owed)
	again := timed(func() { f.EnqueueTimed(card(104), killfeed.FeedTiming{ParsedAt: time.Now()}) })
	if again > 100*time.Millisecond || j.writes.Load() != 1 {
		t.Fatalf("after the pause a producer was held %s (%d writes attempted); want no wait behind unrecorded cards", again, j.writes.Load())
	}
	t.Logf("PH04b-COST|outage|journal answering, first card (new connection, statement prepared): %s; first card of the outage: %s (timeout %s); next 100 cards: %s in all, worst %s; card with an owed row: %s; first card after the %s pause: %s; journal writes a producer waited for during the outage: %d for 104 cards",
		healthy.Round(10*time.Microsecond), first.Round(time.Millisecond), feedIntentTimeout, following.Round(10*time.Microsecond), worst.Round(10*time.Microsecond),
		owed.Round(10*time.Microsecond), feedIntentBackoff, again.Round(10*time.Microsecond), j.writes.Load())

	// The journal answers again: the feed's own goroutine records what waited, in order.
	j.down.Store(false)
	f.journalPending()
	rows := 0
	if err := db.Pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM discord_feed_cards WHERE feed_key=$1`, key).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	h = f.Health()
	// The card with the owed row has no such row here (its event is not stored): its claim
	// finds nothing, which is the answer "another process has this card" - 103 remain.
	t.Logf("PH04b-COST|outage|after the journal came back: %d rows recorded, %d waiting, %d memory-only", rows, h.Pending, h.MemoryOnly)
	if rows != 103 || h.MemoryOnly != 0 || h.Pending != 103 {
		t.Fatalf("after the outage: %d rows, health %+v; want 103 recorded and none memory-only", rows, h)
	}
}
