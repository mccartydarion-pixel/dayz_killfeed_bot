//go:build integration

package discord

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/nitrado"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/repository/prev0147"
)

// F9, journal replay: a process stores kills and queues their cards, then crashes before a card
// is posted and before its read position is saved. The next process replays the queued cards from
// the feed journal AND reads the same lines again. The event key answers "already stored" for
// those lines, so the journal's cards are the only ones: each kill is in the channel once.
//
// Run for kills recorded before the change (the crashed process is the binary before migration
// 0147, package prev0147), after it, and for a rollback (the next process is the previous binary).
// Production engine, parser, persistence queue, kill and death repositories, checkpoint row and
// feed journal on PostgreSQL; the real discordgo client against the emulated Discord API; only the
// Nitrado file server is a fake.

type f9Files struct {
	mu       sync.Mutex
	path     string
	content  []byte
	modified time.Time
}

func (f *f9Files) put(content string, modified time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.content, f.modified = []byte(content), modified
}

func (f *f9Files) entry() nitrado.LogFile {
	name := f.path[strings.LastIndex(f.path, "/")+1:]
	return nitrado.LogFile{Name: name, Path: f.path, Directory: strings.TrimSuffix(f.path, "/"+name), Size: int64(len(f.content)), Modified: f.modified, Type: "ADM", Source: "file_server"}
}

func (f *f9Files) ListLogs(context.Context, string) ([]nitrado.LogFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []nitrado.LogFile{f.entry()}, nil
}

func (f *f9Files) ListLogsInDir(_ context.Context, _ string, dir string) ([]nitrado.LogFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e := f.entry(); e.Directory == dir {
		return []nitrado.LogFile{e}, nil
	}
	return nil, nil
}

func (f *f9Files) StatFile(_ context.Context, _ string, path string) (*nitrado.LogFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if path != f.path {
		return nil, &nitrado.RequestError{Op: "stat", Kind: nitrado.KindNotFound, StatusCode: 404}
	}
	e := f.entry()
	return &e, nil
}

func (f *f9Files) ReadLog(_ context.Context, _ string, path string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if path != f.path {
		return nil, &nitrado.RequestError{Op: "read", Kind: nitrado.KindNotFound, StatusCode: 404}
	}
	return append([]byte(nil), f.content...), nil
}

// f9Checkpoints is the real adm_checkpoints row.
type f9Checkpoints struct {
	repo *repository.CheckpointRepository
}

func (s f9Checkpoints) LoadADMCheckpoint(ctx context.Context, guildID, serverID int64) (*killfeed.DurableCheckpoint, error) {
	cp, err := s.repo.LoadADMCheckpoint(ctx, guildID, serverID)
	if err != nil || cp == nil {
		return nil, err
	}
	return &killfeed.DurableCheckpoint{Filename: cp.Filename, RemoteModifiedAt: cp.RemoteModifiedAt, RemoteSize: cp.RemoteSize,
		ProcessedOffset: cp.ProcessedOffset, PendingPartialLine: cp.PendingPartialLine}, nil
}

func (s f9Checkpoints) SaveADMCheckpoint(ctx context.Context, guildID, serverID int64, sessionID string, cp killfeed.DurableCheckpoint) error {
	return s.repo.SaveADMCheckpoint(ctx, repository.ADMCheckpoint{ServerID: serverID, SessionID: sessionID, Filename: cp.Filename,
		RemoteModifiedAt: cp.RemoteModifiedAt, RemoteSize: cp.RemoteSize, ProcessedOffset: cp.ProcessedOffset, PendingPartialLine: cp.PendingPartialLine}, guildID)
}

// f9CardPublisher stands where the killfeed publisher stands: a persisted kill becomes one card
// in the feed's queue, titled with the victim.
type f9CardPublisher struct{ feed *RotatingFeed }

func (p f9CardPublisher) PublishKill(ev *killfeed.Event) error {
	p.feed.EnqueueDetected(&discordgo.MessageEmbed{Title: ev.Victim.Name, Description: "killed by " + ev.Killer.Name}, time.Now())
	return nil
}

// thisBinaryStore is today's persistence store over the real repositories.
type thisBinaryStore struct {
	players *repository.PlayerRepository
	kills   *repository.KillRepository
	deaths  *repository.DeathRepository
}

func (s thisBinaryStore) UpsertPlayer(ctx context.Context, guild int64, id, name string, at time.Time) (int64, error) {
	return s.players.UpsertPlayer(ctx, guild, id, name, at)
}
func (s thisBinaryStore) InsertKill(ctx context.Context, k repository.KillRecord) error {
	return s.kills.InsertKill(ctx, k)
}
func (s thisBinaryStore) InsertKillReturning(ctx context.Context, k repository.KillRecord) (int64, error) {
	return s.kills.InsertKillReturning(ctx, k)
}
func (s thisBinaryStore) InsertDeath(ctx context.Context, d repository.DeathRecord) error {
	return s.deaths.InsertDeath(ctx, d)
}
func (s thisBinaryStore) InsertKillIdentified(ctx context.Context, k repository.KillRecord) (int64, string, error) {
	return s.kills.InsertKillIdentified(ctx, k)
}
func (s thisBinaryStore) InsertDeathIdentified(ctx context.Context, d repository.DeathRecord) (string, error) {
	return s.deaths.InsertDeathIdentified(ctx, d)
}

type f9Process struct {
	engine *killfeed.Engine
	stop   func()
}

func (p *f9Process) poll(t *testing.T) {
	t.Helper()
	for i := 0; i < 5; i++ {
		if err := p.engine.PollOnce(context.Background()); err != nil {
			t.Fatalf("poll: %v", err)
		}
	}
}

func f9KillLine(clock, victim string) string {
	return fmt.Sprintf(`%s | Player "%s" (DEAD) (id=id-%s pos=<4500.0, 9800.0, 12.0>) killed by Player "Hunter" (id=id-Hunter pos=<4520.0, 9810.0, 12.0>) with M4-A1 from 62.1978 meters`+"\n", clock, victim, victim)
}

func TestF9JournalReplayAfterACrashPostsEachKillOncePostgres(t *testing.T) {
	db := crashDB(t)
	pool := db.Pool
	stores := map[string]func(*pgxpool.Pool) killfeed.PersistenceStore{
		"previous": func(p *pgxpool.Pool) killfeed.PersistenceStore { return prev0147.NewStore(p) },
		"this": func(p *pgxpool.Pool) killfeed.PersistenceStore {
			return thisBinaryStore{repository.NewPlayerRepository(p), repository.NewKillRepository(p), repository.NewDeathRepository(p)}
		},
	}
	for _, c := range []struct{ name, crashed, next string }{
		{"kills recorded before the change", "previous", "this"},
		{"kills recorded after the change", "this", "this"},
		{"code rollback", "this", "previous"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			suffix := time.Now().UnixNano()
			guildID, err := repository.NewGuildRepository(pool).UpsertGuild(ctx, repository.GuildRecord{DiscordGuildID: fmt.Sprintf("f9-journal-%d", suffix)})
			if err != nil {
				t.Fatal(err)
			}
			server, err := repository.NewServerRepository(pool).UpsertGameServer(ctx, repository.GameServer{GuildID: guildID, Provider: "fixture",
				ProviderServiceID: fmt.Sprintf("f9-journal-%d", suffix), Game: "dayz", Platform: "PLAYSTATION", Status: "CONNECTED", Active: true})
			if err != nil {
				t.Fatal(err)
			}
			feedKey := fmt.Sprintf("KILLFEED:%d", server.ID)
			t.Cleanup(func() {
				// Only this test's guild and its own feed's journal rows.
				_, _ = pool.Exec(context.Background(), `DELETE FROM discord_feed_cards WHERE feed_key=$1`, feedKey)
				if _, err := pool.Exec(context.Background(), `DELETE FROM guilds WHERE id=$1`, guildID); err != nil {
					t.Logf("cleanup of guild %d: %v", guildID, err)
				}
			})
			rig := newRecoveryRig(t, time.Hour, 5*time.Second)
			rig.cancel()
			rig.feed.WaitDone()
			journal := repository.NewFeedCardRepository(pool)

			startFeed := func(resolve func() string) (*RotatingFeed, func()) {
				setup := NewInMemorySetupStore()
				_ = setup.Save(GuildSetup{GuildID: "g1", KillfeedChannelID: rig.kf})
				f := NewRotatingFeed(NewFeedSession(newTestSession(t, 5*time.Second)), setup, "g1", func(g *GuildSetup) string { return g.KillfeedChannelID }, time.Hour, 10)
				if resolve != nil {
					f.SetRouteChannelResolver(resolve)
				}
				f.SetMode(FeedModeImmediate)
				f.SetMaxCardsPerMessage(1)
				f.SetJournal(journal, feedKey)
				fctx, cancel := context.WithCancel(context.Background())
				go f.Run(fctx)
				var once sync.Once
				stop := func() { once.Do(func() { cancel(); f.WaitDone() }) }
				t.Cleanup(stop)
				return f, stop
			}
			files := &f9Files{path: "/games/f9/noftp/dayzps/config/DayZServer_PS4_x64.ADM"}
			startProcess := func(store killfeed.PersistenceStore, feed *RotatingFeed) *f9Process {
				service := fmt.Sprintf("f9-journal-svc-%d", server.ID)
				e := killfeed.NewEngine(files, service, killfeed.NewADMParser())
				e.SetDurableCheckpoint(f9Checkpoints{repository.NewCheckpointRepository(pool)}, guildID, server.ID)
				e.SetKillPublisher(f9CardPublisher{feed})
				q := killfeed.NewPersistenceQueueWithServerID(store, guildID, server.ID, service)
				qctx, cancel := context.WithCancel(context.Background())
				go q.Run(qctx)
				e.SetPersistence(q)
				var once sync.Once
				p := &f9Process{engine: e, stop: func() { once.Do(func() { cancel(); q.Close() }) }}
				t.Cleanup(p.stop)
				return p
			}
			storedKills := func() int {
				var n int
				if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM kills WHERE guild_id=$1`, guildID).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			channel := func() []string {
				got := rig.emu.titles(rig.kf)
				sort.Strings(got)
				return got
			}

			// The process that will crash cannot reach Discord (its route answers 404): its cards
			// stay queued in the journal.
			t0 := time.Now().Add(-10 * time.Minute)
			files.put("", t0)
			feedA, stopFeedA := startFeed(func() string { return "nowhere" })
			a := startProcess(stores[c.crashed](pool), feedA)
			a.poll(t) // first install: baseline at the end of the (empty) file
			content := f9KillLine("10:00:01", "Victim1") + f9KillLine("10:00:02", "Victim2")
			files.put(content, t0.Add(time.Minute))
			a.poll(t)
			if got := storedKills(); got != 2 {
				t.Fatalf("the first process stored %d kills, want 2", got)
			}
			eventually(t, "both cards journaled, none posted", func() bool { return len(openCards(t, journal, feedKey)) == 2 })
			if got := channel(); len(got) != 0 {
				t.Fatalf("setup: nothing may reach the channel before the crash, got %v", got)
			}
			// The crash: the feed and the queue are gone, and the read position is back before the
			// two lines (it had not been saved).
			stopFeedA()
			a.stop()
			if tag, err := pool.Exec(ctx, `UPDATE adm_checkpoints SET byte_offset=0, pending_partial_line='' WHERE guild_id=$1 AND server_id=$2`, guildID, server.ID); err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("rewind: %d rows, %v", tag.RowsAffected(), err)
			}

			// The next process: the journal replays the two cards, and the engine reads the two
			// lines again.
			files.put(content, t0.Add(2*time.Minute))
			feedB, _ := startFeed(nil)
			b := startProcess(stores[c.next](pool), feedB)
			b.poll(t)
			if got := b.engine.Metrics().ExplicitKillsParsed; got != 2 {
				t.Fatalf("the next process parsed %d kill lines, want 2 (the lines really were read again)", got)
			}
			eventually(t, "the journal's two cards posted", func() bool { return reflect.DeepEqual(channel(), []string{"Victim1", "Victim2"}) })
			if got := storedKills(); got != 2 {
				t.Fatalf("after the lines were read again: %d kills stored, want 2", got)
			}

			// A new kill afterwards is stored and posted once.
			content += f9KillLine("10:00:03", "Victim3")
			files.put(content, t0.Add(3*time.Minute))
			b.poll(t)
			eventually(t, "the new kill posted", func() bool { return reflect.DeepEqual(channel(), []string{"Victim1", "Victim2", "Victim3"}) })
			b.poll(t)
			eventually(t, "every card confirmed in the journal", func() bool {
				cards := openCards(t, journal, feedKey)
				if len(cards) != 3 {
					return false
				}
				for _, card := range cards {
					if card.MessageID == "" {
						return false
					}
				}
				return true
			})
			if got := rig.emu.count(rig.emu.creates, rig.kf); got != 3 {
				t.Fatalf("Discord created %d cards, want 3 (2 replayed from the journal, 1 new; none for the lines read again)", got)
			}
			if got, want := channel(), []string{"Victim1", "Victim2", "Victim3"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("channel shows %v, want %v", got, want)
			}
			if got := storedKills(); got != 3 {
				t.Fatalf("%d kills stored, want 3", got)
			}
		})
	}
}
