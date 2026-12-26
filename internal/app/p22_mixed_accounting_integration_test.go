//go:build integration

package app

// Phase 2.2, section 4: the mixed fixture, end to end. ADM lines go through the production
// engine, persistence queue, rewards, publishers, feeds and journal of one server; the cards
// arrive at a fake Discord; the server-status API is read as an owner reads it. Three ledgers are
// compared: what the database holds (kills, deaths, awards, streaks), what Discord accepted, and
// what the status reports - and they must agree on every card, including the one that is missing.

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/routing"
)

const p22DeathChannel = "p22-mixed-deaths"

type p22Proc struct {
	engine *killfeed.Engine
	stop   func()
}

func (p *p22Proc) poll(t *testing.T) { (&p21Proc{engine: p.engine}).poll(t) }

// startMixed boots one process with every card producer of the server: the kill feed as
// tr.start wires it, and the death feed with the PvE publisher sharing it, as runServerWorker
// and deathfeedDelivery wire them.
func (tr *p21Trace) startMixed() *p22Proc {
	tr.t.Helper()
	a, id := tr.w.a, tr.w.serverID
	ctx, cancel := context.WithCancel(context.Background())
	scope := discord.Deliveries.Activate(id)

	e := killfeed.NewEngine(tr.files, fmt.Sprintf("p22-svc-%d", id), killfeed.NewADMParser())
	e.SetDiagnostics(killfeed.NewRuntimeDiagnostics(id))
	e.SetDurableCheckpoint(&admCheckpointStoreAdapter{repo: repository.NewCheckpointRepository(tr.kw.pool)}, tr.w.guildID, id)
	e.SetServerUTCOffset(func() (int, bool) { return 0, true })
	a.registerPresenceEngine(id, e)

	killPub := discord.NewKillfeedPublisher(tr.client, "")
	killPub.SetRouting(a.ChannelRoutes, tr.w.guildID, id)
	killFeed := discord.NewRotatingFeed(tr.api, nil, "", func(*discord.GuildSetup) string { return "" }, time.Hour, 50)
	killFeed.SetRouteChannelResolver(killPub.RouteChannelID)
	killFeed.SetRouteLookup(killPub.RouteLookup)
	killFeed.SetMode(discord.FeedModeImmediate)
	killFeed.SetLatencyServerID(id)
	killFeed.SetDeliveryScope(scope)
	killFeed.SetJournal(tr.journal, tr.feedKey)
	killPub.SetFeed(killFeed)

	deathPub := discord.NewDeathfeedPublisher(tr.client, nil, "")
	deathFeed := discord.NewRotatingFeed(tr.api, nil, "", func(*discord.GuildSetup) string { return "" }, time.Hour, 50)
	lookup := func() (string, bool, error) {
		c, done := context.WithTimeout(context.Background(), 2*time.Second)
		defer done()
		return a.ChannelRoutes.Resolve(c, tr.w.guildID, id, "PVE_FEED")
	}
	deathFeed.SetRouteChannelResolver(func() string { ch, _, _ := lookup(); return ch })
	deathFeed.SetRouteLookup(lookup)
	deathFeed.SetRoute("DEATH_FEED")
	deathFeed.SetMode(discord.FeedModeImmediate)
	deathFeed.SetLatencyServerID(id)
	deathFeed.SetDeliveryScope(scope)
	deathFeed.SetJournal(tr.journal, fmt.Sprintf("DEATH_FEED:%d", id))
	deathPub.SetFeed(deathFeed)
	deathPub.SetDeliveryScope(scope)
	pve := discord.NewPveFeedPublisher(tr.api, a.ChannelRoutes, tr.w.guildID, id)
	pve.SetFeed(deathFeed)

	q := killfeed.NewPersistenceQueueWithServerID(tr.kw.adapter, tr.w.guildID, id, fmt.Sprintf("p22-%d", id))
	q.SetKillPostProcessor(tr.kw.adapter)
	q.SetDeathPostProcessor(tr.kw.adapter)
	e.SetPersistence(q)
	e.SetKillPublisher(killPub)
	e.SetDeathPublisher(deathPub)
	e.SetPveDeathPublisher(pve)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); q.Run(ctx) }()
	go func() { defer wg.Done(); pve.Run(ctx) }()
	go killFeed.Run(ctx)
	go deathFeed.Run(ctx)
	a.addRotatingFeed(killFeed)
	a.addRotatingFeed(deathFeed)
	pve.Flush() // the route is read now, as Run's first tick does

	p := &p22Proc{engine: e}
	var once sync.Once
	p.stop = func() {
		once.Do(func() {
			q.Close()
			cancel()
			wg.Wait()
			killFeed.WaitDone()
			deathFeed.WaitDone()
			a.removeRotatingFeeds(killFeed)
			a.removeRotatingFeeds(deathFeed)
			discord.Deliveries.Retire(scope)
		})
	}
	tr.t.Cleanup(p.stop)
	return p
}

func p22SuicideLine(clock, player string) string {
	return fmt.Sprintf(`%s | Player "%s" (id=id-%s pos=<1234.5, 6789.5, 3.0>) performed EmoteSuicide with Fists`+"\n", clock, player, player)
}

func TestP22MixedFeedsReconcileWithStoredEventsAndDiscordPostgres(t *testing.T) {
	tr := newP21Trace(t)
	w, kw := tr.w, tr.kw
	a := w.a
	deathKey := fmt.Sprintf("DEATH_FEED:%d", w.serverID)
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := kw.pool.Exec(c, `DELETE FROM discord_feed_cards WHERE feed_key=$1`, deathKey); err != nil {
			t.Logf("cleanup of the death feed journal: %v", err)
		}
	})
	// The PvE route beside the kill route, through the API an owner uses.
	seedGuildChannels(w.verifier, w.f.DiscordGuildID, fakeGuildChannel{ID: p22DeathChannel, Name: "deaths", Type: discordgo.ChannelTypeGuildText})
	if rr := saveChannelRoutes(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID, map[string]string{"KILLFEED": p21KillChannel, "PVE_FEED": p22DeathChannel}); rr.Code != http.StatusOK {
		t.Fatalf("save the routes: %d %s", rr.Code, rr.Body.String())
	}
	a.ChannelRoutes = routing.NewResolver(a.SaaSChannelRoutes, time.Hour)

	boot := newP6Clock()
	earlier := p6Clock{start: boot.start.Add(-3 * time.Hour)}
	tr.files.put(earlier.file(p6Dir), earlier.head(), earlier.start)
	proc := tr.startMixed()
	proc.poll(t)
	path := boot.file(p6Dir)
	tr.files.put(path, boot.head(), boot.start)
	(&p21Proc{engine: proc.engine}).follow(t, p21Name(path))
	base, known := killfeed.Batches.Totals(w.serverID)
	if known && (base.CardsIntended != 0 || base.Open != 0) {
		t.Fatalf("setup: the server already has batches with cards: %+v", base)
	}

	// --- Read 1: three kills (two of them the same to the letter but for the clock), one ordinary
	// death, one PvE death. One read, five cards, two feeds.
	content := boot.head() +
		p6KillLine(boot.at(60), "Target", "Hunter", 86.4) +
		p6KillLine(boot.at(70), "Twin", "Hunter", 50) +
		p6KillLine(boot.at(75), "Twin", "Hunter", 50) +
		p6DeathLine(boot.at(90), "Starved") +
		p22SuicideLine(boot.at(95), "Walker")
	tr.files.put(path, content, boot.start.Add(31*time.Minute))
	proc.poll(t)
	p2Wait(t, "three kill cards", func() bool { return len(tr.api.in(p21KillChannel)) == 3 })
	p2Wait(t, "the death card and the PvE card", func() bool { return len(tr.api.in(p22DeathChannel)) == 2 })

	// The database: every event once, with its effects.
	first := kw.totals()
	if first.Kills != 3 || first.PvPDeaths != 3 || first.OtherDeaths != 2 || first.RankedAwards != 3 || first.EventKills != 3 || first.KillsWithoutVictimDeath != 0 {
		t.Fatalf("stored after read 1: %+v, want 3 kills with their victims' deaths, awards and event points, and 2 other deaths", first)
	}
	tr.awardsPerKill("read 1")

	// The status, as the owner's page reads it.
	var st serverStatusResponse
	p2Wait(t, "the status to show every confirmation", func() bool {
		st, _ = tr.status()
		return st.Discord.Killfeed.Accepted == 3 && st.Discord.Deathfeed != nil && st.Discord.Deathfeed.Accepted == 2 &&
			st.Discord.Killfeed.Accounting != nil && st.Discord.Killfeed.Accounting.Batches != nil && st.Discord.Killfeed.Accounting.Batches.Open == 0
	})
	ka, da := st.Discord.Killfeed.Accounting, st.Discord.Deathfeed.Accounting
	if ka.InBatch != 3 || ka.AfterBatchReport != 0 || ka.CarriedIn != 0 || ka.Unattributed != 0 || ka.Unclassified != nil || !ka.Balanced || ka.QueuedPve != nil {
		t.Fatalf("kill accounting %+v, want 3 cards confirmed inside their batch and nothing else", *ka)
	}
	if da == nil || da.InBatch != 2 || da.CarriedIn != 0 || da.Unattributed != 0 || !da.Balanced || da.QueuedPve == nil || *da.QueuedPve != 1 || da.ConfirmedPve == nil || *da.ConfirmedPve != 1 || da.Batches != nil {
		t.Fatalf("death accounting %+v, want 2 cards inside their batch, one of them PvE", da)
	}
	b := ka.Batches
	if got := b.FullyDelivered - base.FullyDelivered; got != 1 || b.CardsIntended != 5 || b.CardsConfirmed != 5 || b.CardsExcepted != 0 || b.CardsTimedOut != 0 || b.TimedOut != 0 || b.OpenWaiting != 0 {
		t.Fatalf("batches %+v, want one read of 5 cards, all confirmed", *b)
	}
	// One boundary, two sides: the feeds' in-batch confirmations are the batches' confirmed cards.
	if ka.InBatch+da.InBatch != b.CardsConfirmed {
		t.Fatalf("feeds confirmed %d cards inside batches, the batches hold %d", ka.InBatch+da.InBatch, b.CardsConfirmed)
	}
	if st.Discord.Killfeed.TerminalUnknown != nil || st.Discord.Killfeed.Held != nil || st.Discord.Killfeed.RecoveryAction != nil {
		t.Fatalf("a healthy feed reports held or unknown cards: %+v", st.Discord.Killfeed.serverStatusDeliveryExtraDTO)
	}

	// --- Read 2: a kill whose card Discord refuses. The kill is stored and scored; its card is
	// missing, and everything says so.
	tr.api.setFault(p21KillChannel, &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusForbidden}, Message: &discordgo.APIErrorMessage{Code: 50013}})
	content += p6KillLine(boot.at(120), "Late", "Hunter", 31.5)
	tr.files.put(path, content, boot.start.Add(32*time.Minute))
	proc.poll(t)
	p2Wait(t, "the fourth kill to be stored", func() bool { return kw.totals().Kills == 4 })
	p2Wait(t, "the status to show the missing card", func() bool {
		st, _ = tr.status()
		k := st.Discord.Killfeed
		return k.Pending != nil && *k.Pending == 1 && k.Accounting != nil && k.Accounting.Batches != nil && k.Accounting.Batches.OpenWaiting == 1
	})
	second := kw.totals()
	if second.Kills != 4 || second.RankedAwards != 4 || second.EventKills != 4 {
		t.Fatalf("stored after read 2: %+v, want the fourth kill with its award", second)
	}
	tr.awardsPerKill("read 2")
	k := st.Discord.Killfeed
	if k.Accepted != 3 || k.Accounting.InBatch != 3 || k.Accounting.Batches.Open != 1 || k.Accounting.Batches.OldestOpenAt == nil ||
		k.Accounting.Batches.CardsConfirmed != 5 || k.Accounting.Batches.FullyDelivered-base.FullyDelivered != 1 {
		t.Fatalf("with a card missing: accepted=%d accounting=%+v batches=%+v; want 3 accepted, the read open, one card outstanding",
			k.Accepted, *k.Accounting, *k.Accounting.Batches)
	}
	if n := len(tr.api.in(p21KillChannel)); n != 3 {
		t.Fatalf("Discord holds %d kill cards, want 3", n)
	}

	// --- A process reset. The stopping feed keeps the card for the next start and tells its
	// batch; the next process sends it once. Nothing stored changes.
	proc.stop()
	tr.api.setFault(p21KillChannel, nil)
	proc = tr.startMixed()
	proc.poll(t)
	p2Wait(t, "the missing card", func() bool { return len(tr.api.in(p21KillChannel)) == 4 })
	p2Wait(t, "the status to show it", func() bool {
		st, _ = tr.status()
		return st.Discord.Killfeed.Accepted == 4
	})
	ka = st.Discord.Killfeed.Accounting
	if ka.InBatch != 3 || ka.CarriedIn != 1 || ka.Replayed != 1 || ka.Recovered != 0 || ka.Unattributed != 0 || ka.AfterBatchReport != 0 || !ka.Balanced {
		t.Fatalf("kill accounting after the reset %+v, want 3 inside their batch and 1 carried in (replayed)", *ka)
	}
	b = ka.Batches
	if b.Open != 0 || b.OpenWaiting != 0 || b.WithExceptions-base.WithExceptions != 1 || b.CardsIntended != 6 || b.CardsConfirmed != 5 || b.CardsExcepted != 1 || b.CardsTimedOut != 0 {
		t.Fatalf("batches after the reset %+v, want read 2 settled with its one card as an exception - never as delivered", *b)
	}
	// Confirmed route cards = confirmed batch members + confirmed out-of-batch, on both sides.
	// The death feed has had no result in this run yet: its record is the stopped run's and is
	// not shown as this run's. Absent - not zero. Its two cards were counted before the reset.
	if df := st.Discord.Deathfeed; df != nil && df.Accounting != nil && df.Accounting.InBatch != 2 {
		t.Fatalf("death accounting after the reset: %+v", *df.Accounting)
	}
	const deathInBatch = 2
	if st.Discord.Killfeed.Accepted != ka.InBatch+ka.AfterBatchReport+ka.CarriedIn+ka.Unattributed || ka.InBatch+deathInBatch != b.CardsConfirmed {
		t.Fatalf("the sides do not add up: accepted=%d accounting=%+v batches=%+v", st.Discord.Killfeed.Accepted, *ka, *b)
	}
	time.Sleep(300 * time.Millisecond) // anything sent twice would arrive now
	if nk, nd := len(tr.api.in(p21KillChannel)), len(tr.api.in(p22DeathChannel)); nk != 4 || nd != 2 {
		t.Fatalf("Discord holds %d kill cards and %d death cards, want 4 and 2: one card for each stored event", nk, nd)
	}
	after := kw.totals()
	after.Lives, after.AnomalyFlags = second.Lives, second.AnomalyFlags
	if after != second {
		t.Fatalf("the reset and the replayed card changed what is stored:\n got  %+v\n want %+v", after, second)
	}
	tr.awardsPerKill("after the reset")
}
