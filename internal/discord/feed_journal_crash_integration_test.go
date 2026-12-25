//go:build integration

package discord

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/database"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Crash-loss regression test with a REAL crash: a child process running an
// immediate-mode feed with the Postgres journal is killed with SIGKILL (no
// shutdown, no final flush) while three cards are queued - the first one
// already created in Discord, its confirmation never received. A new process
// on the same journal must then deliver all three exactly once, in order.
//
// Before the journal (096f90e) the same kill loses the queued cards; see the
// "crash" part of TestImmediateFailureRecovery.

const crashChildEnv = "FEED_CRASH_CHILD"

func crashDB(t *testing.T) *database.DB {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	if os.Getenv("ALLOW_INTEGRATION_DB_TESTS") != "true" {
		t.Fatal("set ALLOW_INTEGRATION_DB_TESTS=true for an explicit non-production integration database")
	}
	db, err := database.Connect(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return db
}

func openCards(t *testing.T, j *repository.FeedCardRepository, key string) []repository.FeedCard {
	t.Helper()
	cards, err := j.Open(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return cards
}

// TestJournalCrashChildProcess is the process that gets killed. It only runs
// when started by TestJournalSurvivesSIGKILL.
func TestJournalCrashChildProcess(t *testing.T) {
	if os.Getenv(crashChildEnv) != "1" {
		t.Skip("child process of TestJournalSurvivesSIGKILL")
	}
	discordgo.EndpointChannels = os.Getenv("FEED_CRASH_ENDPOINT")
	db := crashDB(t)
	ch := os.Getenv("FEED_CRASH_CHANNEL")
	s := newTestSession(t, time.Minute)
	store := NewInMemorySetupStore()
	_ = store.Save(GuildSetup{GuildID: "g1", KillfeedChannelID: ch})
	f := NewRotatingFeed(NewFeedSession(s), store, "g1", func(g *GuildSetup) string { return g.KillfeedChannelID }, time.Hour, 10)
	mode := FeedModeImmediate
	if os.Getenv("FEED_CRASH_MODE") == FeedModeRotating {
		mode = FeedModeRotating // PH04: a rotating feed's cards survive the kill too
	}
	f.SetMode(mode)
	// Per-card crash accounting: one card per message, so exactly kill-01 is in flight when the
	// parent kills this process. Grouped-message replay after a restart is covered by
	// rotating_feed_group_test.go.
	f.SetMaxCardsPerMessage(1)
	f.SetJournal(repository.NewFeedCardRepository(db.Pool), os.Getenv("FEED_CRASH_KEY"))
	go f.Run(context.Background())
	if os.Getenv("FEED_CRASH_OWED") == "1" {
		crashOwedChild(t, db, f) // PH04b: killed between a kill's commit and its card's intent
	}
	for n := 1; n <= 3; n++ {
		f.EnqueueDetected(card(n), time.Now())
	}
	if marker := os.Getenv("FEED_CRASH_MARKER"); marker != "" {
		// EnqueueDetected has returned three times: every card's intent is committed. The
		// parent may kill this process from here on, at any instant.
		_ = os.WriteFile(marker, []byte("enqueued"), 0o600)
	}
	select {} // killed by the parent
}

// crashRun is one row of the PH04/PH05 crash table: a child process in childMode is killed with
// SIGKILL once its three cards are accepted (EnqueueDetected returned), and a new process in
// restartMode starts on the same journal. Every card must then be in the channel exactly once,
// in order, whichever mode either process ran in.
func crashRun(t *testing.T, childMode, restartMode string, nonceForgotten bool) {
	db := crashDB(t)
	freshLedger(t)
	j := repository.NewFeedCardRepository(db.Pool)
	key := fmt.Sprintf("KILLFEED:crash-%s-%s-%d", childMode, restartMode, time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM discord_feed_cards WHERE feed_key=$1`, key)
	})
	emu := newDiscordEmu()
	emu.hangFor = time.Hour // a create that is sent lands in Discord; its reply never arrives
	ch := testChannel(t, emu, "crash-"+childMode+"-"+restartMode)
	marker := t.TempDir() + "/enqueued"

	child := exec.Command(os.Args[0], "-test.run=^TestJournalCrashChildProcess$", "-test.count=1")
	child.Env = append(os.Environ(), crashChildEnv+"=1", "FEED_CRASH_ENDPOINT="+discordgo.EndpointChannels,
		"FEED_CRASH_CHANNEL="+ch, "FEED_CRASH_KEY="+key, "FEED_CRASH_MODE="+childMode, "FEED_CRASH_MARKER="+marker)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	killed := false
	t.Cleanup(func() {
		if !killed {
			_ = child.Process.Kill()
			_, _ = child.Process.Wait()
		}
	})
	// The crash point: the three events were answered. An immediate child has by then sent
	// kill-01 (unconfirmed); a rotating child has sent nothing - its cycle is an hour away.
	wantCreates := 0
	if childMode == FeedModeImmediate {
		wantCreates = 1
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, err := os.Stat(marker)
		if err == nil && emu.count(emu.creates, ch) == wantCreates {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child never reached the crash point: journal=%d creates=%d", len(openCards(t, j, key)), emu.count(emu.creates, ch))
		}
		time.Sleep(20 * time.Millisecond)
	}
	// SIGKILL: no ctx cancel, no final flush, no deferred code.
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_, _ = child.Process.Wait()
	killed = true
	// What survives is what was committed before the events were answered: all three cards.
	left := openCards(t, j, key)
	if len(left) != 3 {
		t.Fatalf("%d cards survived the kill, want 3: every accepted card must have a durable intent", len(left))
	}
	for _, c := range left {
		if c.MessageID != "" {
			t.Fatalf("setup: no card may be confirmed before the crash: %+v", c)
		}
	}

	emu.mu.Lock()
	emu.hangFor = 0
	if nonceForgotten {
		// PH05: the restart comes after Discord has forgotten the nonce of the create that
		// landed. A second create would make a second message; the feed has to find the first.
		emu.nonces = map[string]string{}
	}
	emu.mu.Unlock()
	if nonceForgotten {
		oldTrust := feedNonceTrust
		feedNonceTrust = -time.Second
		t.Cleanup(func() { feedNonceTrust = oldTrust })
	}
	s := newTestSession(t, 5*time.Second)
	store := NewInMemorySetupStore()
	_ = store.Save(GuildSetup{GuildID: "g1", KillfeedChannelID: ch})
	f := NewRotatingFeed(NewFeedSession(s), store, "g1", func(g *GuildSetup) string { return g.KillfeedChannelID }, 400*time.Millisecond, 10)
	f.SetMode(restartMode)
	f.SetMaxCardsPerMessage(1)
	f.SetJournal(j, key)
	ctx, cancel := context.WithCancel(context.Background())
	go f.Run(ctx)
	t.Cleanup(func() { cancel(); f.WaitDone() })

	eventually(t, "all three cards delivered after the crash", func() bool {
		return reflect.DeepEqual(emu.titles(ch), titlesRange(1, 3))
	})
	if c := emu.count(emu.creates, ch); c != 3 {
		t.Fatalf("expected exactly 3 cards created (none twice), got %d", c)
	}
	eventually(t, "journal confirms all three", func() bool {
		cards := openCards(t, j, key)
		if len(cards) != 3 {
			return false
		}
		for _, c := range cards {
			if c.MessageID == "" || c.ChannelID != ch {
				return false
			}
		}
		return true
	})
	r := ledger("KILLFEED")
	if r.Replayed != 3 || r.Dropped != 0 || r.Hidden != 0 {
		t.Fatalf("ledger replayed %d dropped %d hidden %d, want 3, 0, 0", r.Replayed, r.Dropped, r.Hidden)
	}
	emu.mu.Lock()
	reads := emu.reads
	emu.mu.Unlock()
	switch {
	case nonceForgotten && (r.Reconciled != int64(wantCreates) || reads != 1):
		t.Fatalf("reconciled %d with %d channel reads, want %d found by one read", r.Reconciled, reads, wantCreates)
	case !nonceForgotten && reads != 0:
		t.Fatalf("%d channel reads inside the nonce window, want none", reads)
	}
	// A rotating restart replaces its batch at the next cycle - the cards are its own now.
	if restartMode == FeedModeRotating {
		eventually(t, "the next cycle removes the recovered batch", func() bool { return len(emu.titles(ch)) == 0 })
		eventually(t, "and closes its rows", func() bool { return len(openCards(t, j, key)) == 0 })
		if c := emu.count(emu.creates, ch); c != 3 {
			t.Fatalf("a later cycle must not post the batch again, %d creates", c)
		}
	}
}

// PH04/PH05: the forced-stop loss path, with a real SIGKILL on real PostgreSQL, in both modes and
// through both mode changes.
func TestJournalSurvivesSIGKILLInBothModes(t *testing.T) {
	if os.Getenv(crashChildEnv) == "1" {
		t.Skip("parent only")
	}
	for _, c := range []struct{ child, restart string }{
		{FeedModeRotating, FeedModeRotating},
		{FeedModeRotating, FeedModeImmediate}, // roll forward after a crash
		{FeedModeImmediate, FeedModeRotating}, // roll back after a crash
		{FeedModeImmediate, FeedModeImmediate},
	} {
		t.Run(c.child+" then "+c.restart, func(t *testing.T) { crashRun(t, c.child, c.restart, false) })
		// PH05: the same crash, and Discord no longer remembers the nonce at the restart.
		t.Run(c.child+" then "+c.restart+", nonce forgotten", func(t *testing.T) { crashRun(t, c.child, c.restart, true) })
	}
}

func TestJournalSurvivesSIGKILL(t *testing.T) {
	if os.Getenv(crashChildEnv) == "1" {
		t.Skip("parent only")
	}
	db := crashDB(t)
	freshLedger(t)
	j := repository.NewFeedCardRepository(db.Pool)
	key := fmt.Sprintf("KILLFEED:crash-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM discord_feed_cards WHERE feed_key=$1`, key)
	})

	emu := newDiscordEmu()
	emu.hangFor = time.Hour // the first create lands in Discord; its reply never arrives
	ch := testChannel(t, emu, "crash-kf")

	child := exec.Command(os.Args[0], "-test.run=^TestJournalCrashChildProcess$", "-test.count=1")
	child.Env = append(os.Environ(), crashChildEnv+"=1", "FEED_CRASH_ENDPOINT="+discordgo.EndpointChannels,
		"FEED_CRASH_CHANNEL="+ch, "FEED_CRASH_KEY="+key)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	killed := false
	t.Cleanup(func() {
		if !killed {
			_ = child.Process.Kill()
			_, _ = child.Process.Wait()
		}
	})
	deadline := time.Now().Add(30 * time.Second)
	for !(len(openCards(t, j, key)) == 3 && emu.count(emu.creates, ch) == 1) {
		if time.Now().After(deadline) {
			t.Fatalf("child never reached the crash point: journal=%d creates=%d", len(openCards(t, j, key)), emu.count(emu.creates, ch))
		}
		time.Sleep(20 * time.Millisecond)
	}

	// SIGKILL: no ctx cancel, no final flush, no deferred code.
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_, _ = child.Process.Wait()
	killed = true
	for _, c := range openCards(t, j, key) {
		if c.MessageID != "" {
			t.Fatalf("setup: no card may be confirmed before the crash: %+v", c)
		}
	}
	if got := emu.titles(ch); !reflect.DeepEqual(got, titlesRange(1, 1)) {
		t.Fatalf("setup: expected only kill-01 created before the crash, channel %v", got)
	}

	// New process (here: a new feed in this process) on the same journal.
	emu.mu.Lock()
	emu.hangFor = 0
	emu.mu.Unlock()
	s := newTestSession(t, 5*time.Second)
	store := NewInMemorySetupStore()
	_ = store.Save(GuildSetup{GuildID: "g1", KillfeedChannelID: ch})
	f := NewRotatingFeed(NewFeedSession(s), store, "g1", func(g *GuildSetup) string { return g.KillfeedChannelID }, time.Hour, 10)
	f.SetMode(FeedModeImmediate)
	f.SetMaxCardsPerMessage(1) // per-card accounting below: one message per card, kill-01 recovered by nonce
	f.SetJournal(j, key)
	ctx, cancel := context.WithCancel(context.Background())
	go f.Run(ctx)
	t.Cleanup(func() { cancel(); f.WaitDone() })

	eventually(t, "all three queued cards delivered after the crash", func() bool {
		return reflect.DeepEqual(emu.titles(ch), titlesRange(1, 3))
	})
	if c := emu.count(emu.creates, ch); c != 3 {
		t.Fatalf("expected exactly 3 cards created (kill-01 not duplicated), got %d", c)
	}
	eventually(t, "journal confirms all three", func() bool {
		cards := openCards(t, j, key)
		if len(cards) != 3 {
			return false
		}
		for _, c := range cards {
			if c.MessageID == "" {
				return false
			}
		}
		return true
	})
	if r := ledger("KILLFEED"); r.Replayed != 3 {
		t.Fatalf("ledger replayed %d, want 3", r.Replayed)
	}
}

// PH04b: the row the journal could not cover - the process is killed AFTER a kill committed and
// BEFORE its card's intent exists. The kills go through the production persistence queue and the
// production repositories on PostgreSQL; only Discord is emulated.

// crashOwedStore is the persistence queue's store over the real repositories, with the owed-card
// record (as internal/app's adapter has it).
type crashOwedStore struct {
	players *repository.PlayerRepository
	kills   *repository.KillRepository
	deaths  *repository.DeathRepository
	cards   *repository.FeedCardRepository
}

func newCrashOwedStore(db *database.DB) *crashOwedStore {
	return &crashOwedStore{players: repository.NewPlayerRepository(db.Pool), kills: repository.NewKillRepository(db.Pool),
		deaths: repository.NewDeathRepository(db.Pool), cards: repository.NewFeedCardRepository(db.Pool)}
}

func (s *crashOwedStore) UpsertPlayer(ctx context.Context, guildID int64, dayzID, name string, seenAt time.Time) (int64, error) {
	return s.players.UpsertPlayer(ctx, guildID, dayzID, name, seenAt)
}
func (s *crashOwedStore) InsertKill(ctx context.Context, k repository.KillRecord) error {
	_, _, err := s.kills.InsertKillIdentified(ctx, k)
	return err
}
func (s *crashOwedStore) InsertDeath(ctx context.Context, d repository.DeathRecord) error {
	_, err := s.deaths.InsertDeathIdentified(ctx, d)
	return err
}
func (s *crashOwedStore) InsertKillIdentified(ctx context.Context, k repository.KillRecord) (int64, string, error) {
	return s.kills.InsertKillIdentified(ctx, k)
}
func (s *crashOwedStore) OwedCards(ctx context.Context, guildID, serverID int64, minAge time.Duration, limit int) ([]repository.OwedCard, error) {
	return s.cards.OwedCards(ctx, guildID, serverID, minAge, limit)
}
func (s *crashOwedStore) SettleOwedCard(ctx context.Context, key repository.OwedCardKey) error {
	_, err := s.cards.SettleOwed(ctx, key)
	return err
}

// crashOwedKill is kill n as the engine hands it to the queue. Its card is card(n).
func crashOwedKill(n int) *killfeed.Event {
	return &killfeed.Event{Type: killfeed.EventPlayerKill, Timestamp: time.Date(2026, 12, 24, 12, 0, n, 0, time.UTC), TimeOfDay: fmt.Sprintf("12:00:%02d", n), Weapon: strconv.Itoa(n),
		Killer: &killfeed.PlayerRef{ID: "crash-killer", Name: "Killer"}, Victim: &killfeed.PlayerRef{ID: fmt.Sprintf("crash-victim-%d", n), Name: "Victim"}}
}

// crashOwedQueue is a server's persistence queue with the owed-card record on, publishing to f.
// beforeCard runs on the queue's goroutine after the kill committed, before its card is offered.
func crashOwedQueue(db *database.DB, f *RotatingFeed, guildID, serverID int64, minAge time.Duration, beforeCard func(n int)) *killfeed.PersistenceQueue {
	q := killfeed.NewPersistenceQueueWithServerID(newCrashOwedStore(db), guildID, serverID, "crash")
	q.SetCardRecovery(killfeed.CardRecoveryConfig{Window: FeedReplayWindow(), MinAge: minAge})
	q.SetKillPersistedHook(func(ev *killfeed.Event) {
		n, _ := strconv.Atoi(ev.Weapon)
		if beforeCard != nil {
			beforeCard(n)
		}
		ev.CardHandoff = f.EnqueueCard(card(n), killfeed.TimingOf(ev), CardIntentOf(ev))
	})
	return q
}

// crashOwedChild is the child's part: kill 1 is stored and its card recorded as usual; kill 2 is
// stored, and the process stands still right after that commit until the parent kills it.
func crashOwedChild(t *testing.T, db *database.DB, f *RotatingFeed) {
	guildID, _ := strconv.ParseInt(os.Getenv("FEED_CRASH_GUILD"), 10, 64)
	serverID, _ := strconv.ParseInt(os.Getenv("FEED_CRASH_SERVER"), 10, 64)
	marker := os.Getenv("FEED_CRASH_MARKER")
	q := crashOwedQueue(db, f, guildID, serverID, 0, func(n int) {
		if n == 2 {
			// Kill 2 is committed (with its owed row); nothing of its card exists.
			_ = os.WriteFile(marker, []byte("committed"), 0o600)
			select {} // killed by the parent, here
		}
	})
	go q.Run(context.Background())
	for n := 1; n <= 2; n++ {
		if err := q.EnqueueAndWait(context.Background(), crashOwedKill(n)); err != nil {
			t.Fatal(err)
		}
	}
	select {}
}

func crashOwedCounts(t *testing.T, db *database.DB, guildID int64) (kills, deaths, owed int) {
	t.Helper()
	if err := db.Pool.QueryRow(context.Background(), `SELECT (SELECT COUNT(*) FROM kills WHERE guild_id=$1), (SELECT COUNT(*) FROM deaths WHERE guild_id=$1),
 (SELECT COUNT(*) FROM discord_feed_owed_cards WHERE guild_id=$1)`, guildID).Scan(&kills, &deaths, &owed); err != nil {
		t.Fatal(err)
	}
	return
}

// crashOwedRun is the PH04b row of the crash table: SIGKILL between a kill's commit and its
// card's intent, in childMode; a new process in restartMode. Both stored kills must then have
// their card in the channel exactly once, in order, and nothing may be stored twice.
func crashOwedRun(t *testing.T, childMode, restartMode string) {
	db := crashDB(t)
	freshLedger(t)
	ctx := context.Background()
	j := repository.NewFeedCardRepository(db.Pool)
	suffix := time.Now().UnixNano()
	key := fmt.Sprintf("KILLFEED:crash-owed-%s-%s-%d", childMode, restartMode, suffix)
	guildID, err := repository.NewGuildRepository(db.Pool).UpsertGuild(ctx, repository.GuildRecord{DiscordGuildID: fmt.Sprintf("crash-owed-%d", suffix)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM discord_feed_cards WHERE feed_key=$1`, key)
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM guilds WHERE id=$1`, guildID) // only this test's guild and what hangs off it
	})
	server, err := repository.NewServerRepository(db.Pool).UpsertGameServer(ctx, repository.GameServer{GuildID: guildID, Provider: "fixture",
		ProviderServiceID: fmt.Sprintf("crash-owed-%d", suffix), Game: "dayz", Platform: "PLAYSTATION", Status: "CONNECTED", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	emu := newDiscordEmu()
	emu.hangFor = time.Hour // a create that is sent lands in Discord; its reply never arrives
	ch := testChannel(t, emu, "crash-owed-"+childMode+"-"+restartMode)
	marker := t.TempDir() + "/committed"

	child := exec.Command(os.Args[0], "-test.run=^TestJournalCrashChildProcess$", "-test.count=1")
	child.Env = append(os.Environ(), crashChildEnv+"=1", "FEED_CRASH_ENDPOINT="+discordgo.EndpointChannels,
		"FEED_CRASH_CHANNEL="+ch, "FEED_CRASH_KEY="+key, "FEED_CRASH_MODE="+childMode, "FEED_CRASH_MARKER="+marker,
		"FEED_CRASH_OWED=1", "FEED_CRASH_GUILD="+strconv.FormatInt(guildID, 10), "FEED_CRASH_SERVER="+strconv.FormatInt(server.ID, 10))
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	killed := false
	t.Cleanup(func() {
		if !killed {
			_ = child.Process.Kill()
			_, _ = child.Process.Wait()
		}
	})
	// The crash point: kill 2 is committed and its hook has not reached the feed. An immediate
	// child has by then sent kill-01 (unconfirmed); a rotating child has sent nothing.
	wantCreates := 0
	if childMode == FeedModeImmediate {
		wantCreates = 1
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, err := os.Stat(marker)
		if err == nil && emu.count(emu.creates, ch) == wantCreates {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child never reached the crash point: journal=%d creates=%d", len(openCards(t, j, key)), emu.count(emu.creates, ch))
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := child.Process.Kill(); err != nil { // SIGKILL: no ctx cancel, no final flush, no deferred code
		t.Fatal(err)
	}
	_, _ = child.Process.Wait()
	killed = true

	// What the kill left: both kills stored (each with its victim's death), one recorded card
	// (kill-01, unconfirmed) and one owed row (kill 2's). No trace of kill 2's card anywhere.
	kills, deaths, owed := crashOwedCounts(t, db, guildID)
	left := openCards(t, j, key)
	if kills != 2 || deaths != 2 || owed != 1 || len(left) != 1 || left[0].MessageID != "" {
		t.Fatalf("after the kill: %d kills, %d deaths, %d owed rows, journal %+v; want 2, 2, 1 and one unconfirmed card", kills, deaths, owed, left)
	}
	t.Logf("PH04b|%s|after SIGKILL: kills %d, deaths %d, recorded cards %d, owed rows %d, messages created %d", t.Name(), kills, deaths, len(left), owed, emu.count(emu.creates, ch))

	emu.mu.Lock()
	emu.hangFor = 0
	emu.mu.Unlock()
	s := newTestSession(t, 5*time.Second)
	store := NewInMemorySetupStore()
	_ = store.Save(GuildSetup{GuildID: "g1", KillfeedChannelID: ch})
	f := NewRotatingFeed(NewFeedSession(s), store, "g1", func(g *GuildSetup) string { return g.KillfeedChannelID }, 400*time.Millisecond, 10)
	f.SetMode(restartMode)
	f.SetMaxCardsPerMessage(1)
	f.SetJournal(j, key)
	runCtx, cancel := context.WithCancel(context.Background())
	go f.Run(runCtx)
	// No waiting age: the process that stored the kill is dead (the default 20 s only keeps a
	// LIVE process's event from being taken while it is still working on it).
	q := crashOwedQueue(db, f, guildID, server.ID, time.Nanosecond, nil)
	go q.Run(runCtx)
	t.Cleanup(func() { cancel(); q.Close(); f.WaitDone() })
	// The new process reads both log lines again: duplicates.
	for n := 1; n <= 2; n++ {
		if err := q.EnqueueAndWait(ctx, crashOwedKill(n)); err != nil {
			t.Fatal(err)
		}
	}

	eventually(t, "both stored kills have their card after the crash", func() bool {
		return reflect.DeepEqual(emu.titles(ch), titlesRange(1, 2))
	})
	if c := emu.count(emu.creates, ch); c != 2 {
		t.Fatalf("expected exactly 2 cards created (none twice), got %d", c)
	}
	eventually(t, "journal confirms both", func() bool {
		cards := openCards(t, j, key)
		if len(cards) != 2 {
			return false
		}
		for _, c := range cards {
			if c.MessageID == "" || c.ChannelID != ch {
				return false
			}
		}
		return true
	})
	kills, deaths, owed = crashOwedCounts(t, db, guildID)
	stats := q.CardRecovery()
	r := ledger("KILLFEED")
	if kills != 2 || deaths != 2 || owed != 0 || stats.Recovered != 1 || r.Recovered != 1 || r.Replayed != 1 || r.Dropped != 0 || r.Hidden != 0 {
		t.Fatalf("after the restart: %d kills, %d deaths, %d owed rows, look %+v, ledger recovered %d replayed %d dropped %d hidden %d", kills, deaths, owed, stats, r.Recovered, r.Replayed, r.Dropped, r.Hidden)
	}
	t.Logf("PH04b|%s|after restart: kills %d, deaths %d, owed rows %d, messages created %d, channel %v, recovered %d, replayed from journal %d", t.Name(), kills, deaths, owed, emu.count(emu.creates, ch), titlesRange(1, 2), r.Recovered, r.Replayed)
	if restartMode == FeedModeRotating {
		eventually(t, "the next cycle removes the recovered batch", func() bool { return len(emu.titles(ch)) == 0 })
		eventually(t, "and closes its rows", func() bool { return len(openCards(t, j, key)) == 0 })
		if c := emu.count(emu.creates, ch); c != 2 {
			t.Fatalf("a later cycle must not post the batch again, %d creates", c)
		}
	}
}

// PH04b: SIGKILL after a kill's commit and before its card's intent, on real PostgreSQL, in both
// modes and through both mode changes.
func TestOwedCardSurvivesSIGKILLInBothModes(t *testing.T) {
	if os.Getenv(crashChildEnv) == "1" {
		t.Skip("parent only")
	}
	for _, c := range []struct{ child, restart string }{
		{FeedModeRotating, FeedModeRotating},
		{FeedModeRotating, FeedModeImmediate},
		{FeedModeImmediate, FeedModeRotating},
		{FeedModeImmediate, FeedModeImmediate},
	} {
		t.Run(c.child+" then "+c.restart, func(t *testing.T) { crashOwedRun(t, c.child, c.restart) })
	}
}
