package discord

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/heatmap"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Phase 2.3, section 2: the destinations as the workers that own them see them. The earlier
// route tests call RoutePanels directly; these run the real boards, the route syncer and the
// leaderboard scheduler over one fake Discord, for two guilds, the way the process does: a
// startup pass, then the short tick each Run loop keeps. Nothing here names a real guild,
// channel or server: guild rows 7 and 8 and servers 30 and 41 are fixture numbers.
//
// The same file compiles on the Phase 2.2 baseline (the new worker entry points are reached
// through optional interfaces), where the three "nobody clicks" and "owner retries" cases fail
// for HEATMAPS, SERVER_RANKS and AUTO_LEADERBOARD.

// p23RepairDiscord is the history fake with whole-channel refusals: every call that names a refused
// channel (send, edit, read, delete, list) gets that channel's error, as Discord answers for a
// deleted channel or one closed to the bot. Calls are counted per channel.
type p23RepairDiscord struct {
	*historyDiscord
	p23mu sync.Mutex
	down  map[string]error
	calls map[string]int
	// touched lists "op channel/id" for every edit and delete that reached a message.
	touched []string
	// during, when set, runs once inside the next Discord call to its channel.
	during map[string]func()
}

func newP23Discord() *p23RepairDiscord {
	return &p23RepairDiscord{historyDiscord: newHistoryDiscord(), down: map[string]error{}, calls: map[string]int{}}
}

func (d *p23RepairDiscord) refuse(err error, channels ...string) {
	d.p23mu.Lock()
	defer d.p23mu.Unlock()
	for _, ch := range channels {
		if err == nil {
			delete(d.down, ch)
		} else {
			d.down[ch] = err
		}
	}
}

func (d *p23RepairDiscord) gate(op, channelID, messageID string) error {
	d.p23mu.Lock()
	run := d.during[channelID]
	delete(d.during, channelID)
	d.p23mu.Unlock()
	if run != nil {
		run()
	}
	d.p23mu.Lock()
	defer d.p23mu.Unlock()
	d.calls[channelID]++
	if err := d.down[channelID]; err != nil {
		return err
	}
	if messageID != "" && (op == "edit" || op == "delete") {
		d.touched = append(d.touched, op+" "+channelID+"/"+messageID)
	}
	return nil
}

func (d *p23RepairDiscord) callsTo(channels ...string) int {
	d.p23mu.Lock()
	defer d.p23mu.Unlock()
	n := 0
	for _, ch := range channels {
		n += d.calls[ch]
	}
	return n
}

func (d *p23RepairDiscord) touchedMessages() []string {
	d.p23mu.Lock()
	defer d.p23mu.Unlock()
	return append([]string(nil), d.touched...)
}

func (d *p23RepairDiscord) ChannelMessageSendComplex(channelID string, e *discordgo.MessageEmbed, c []discordgo.MessageComponent) (*discordgo.Message, error) {
	if err := d.gate("send", channelID, ""); err != nil {
		return nil, err
	}
	return d.historyDiscord.ChannelMessageSendComplex(channelID, e, c)
}

func (d *p23RepairDiscord) ChannelMessageEditComplex(channelID, messageID string, e *discordgo.MessageEmbed, c []discordgo.MessageComponent) (*discordgo.Message, error) {
	if err := d.gate("edit", channelID, messageID); err != nil {
		return nil, err
	}
	return d.historyDiscord.ChannelMessageEditComplex(channelID, messageID, e, c)
}

func (d *p23RepairDiscord) ChannelMessageSendEmbeds(channelID string, e []*discordgo.MessageEmbed, c []discordgo.MessageComponent) (*discordgo.Message, error) {
	if err := d.gate("send", channelID, ""); err != nil {
		return nil, err
	}
	return d.historyDiscord.ChannelMessageSendEmbeds(channelID, e, c)
}

func (d *p23RepairDiscord) ChannelMessageEditEmbeds(channelID, messageID string, e []*discordgo.MessageEmbed, c []discordgo.MessageComponent) (*discordgo.Message, error) {
	if err := d.gate("edit", channelID, messageID); err != nil {
		return nil, err
	}
	return d.historyDiscord.ChannelMessageEditEmbeds(channelID, messageID, e, c)
}

func (d *p23RepairDiscord) ChannelMessage(channelID, messageID string) (*discordgo.Message, error) {
	if err := d.gate("get", channelID, messageID); err != nil {
		return nil, err
	}
	msg, err := d.historyDiscord.ChannelMessage(channelID, messageID)
	if err != nil {
		return nil, err
	}
	d.historyDiscord.mu.Lock()
	if meta := d.historyDiscord.meta[channelID+"/"+messageID]; meta != nil {
		msg.Author = meta.Author
	}
	d.historyDiscord.mu.Unlock()
	return msg, nil
}

func (d *p23RepairDiscord) ChannelMessageDelete(channelID, messageID string) error {
	if err := d.gate("delete", channelID, messageID); err != nil {
		return err
	}
	return d.historyDiscord.ChannelMessageDelete(channelID, messageID)
}

func (d *p23RepairDiscord) ChannelMessages(channelID string, limit int) ([]*discordgo.Message, error) {
	if err := d.gate("list", channelID, ""); err != nil {
		return nil, err
	}
	return d.historyDiscord.ChannelMessages(channelID, limit)
}

// botMessagesIn is how many live messages of Champion's own are in the channel.
func (d *p23RepairDiscord) botMessagesIn(channelID string) int {
	n := 0
	for _, id := range d.liveIDs(channelID) {
		d.historyDiscord.mu.Lock()
		meta := d.historyDiscord.meta[channelID+"/"+id]
		d.historyDiscord.mu.Unlock()
		if meta != nil && meta.Author != nil && meta.Author.ID == sweepBotID {
			n++
		}
	}
	return n
}

type p23Bounties struct{}

func (p23Bounties) ListBoard(context.Context, int64, []int64, int) ([]repository.BoardEntry, error) {
	return nil, nil
}

// p23Slots are the seven panel slots of the observed guild, by base route.
var p23Routes = []string{routeKeyHeatmaps, routeKeyServerStatus, routeKeyBounty, routeKeyServerRanks, routeKeyLinkGamertag, routeKeyAutoLeaderboard, routeKeyStatsLeaderboards}

const (
	p23Faulty, p23FaultyServer   int64 = 7, 30
	p23Healthy, p23HealthyServer int64 = 8, 41
)

type p23World struct {
	t        *testing.T
	api      *p23RepairDiscord
	store    *memPanelStore
	resolver *keyedResolver
	clock    *p21Clock
	panels   *RoutePanels
	heat     *HeatmapBoard
	status   *ServerStatusBoard
	bounty   *BountyBoard
	ranks    *ServerRanksBoards
	syncer   *RouteSyncer
	sched    *LeaderboardScheduler
	// old and next are the faulty guild's channels per base route, before and after a move.
	old, next, healthy map[string]string
}

// slotKey is the panel key of a base route in a guild (one rank panel per server).
func p23SlotKey(route string, server int64) string {
	if route == routeKeyServerRanks {
		return fmt.Sprintf("%s:%d", route, server)
	}
	return route
}

func newP23World(t *testing.T) *p23World {
	t.Helper()
	w := &p23World{t: t, api: newP23Discord(), store: newMemPanelStore(), resolver: newKeyedResolver(),
		clock: &p21Clock{at: time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)}, old: map[string]string{}, next: map[string]string{}, healthy: map[string]string{}}
	for _, route := range p23Routes {
		name := strings.ToLower(route)
		w.old[route], w.next[route], w.healthy[route] = "old-"+name, "new-"+name, "ok-"+name
	}
	// Seven slots on six channels: the two leaderboard routes share one, on purpose.
	for _, m := range []map[string]string{w.old, w.next, w.healthy} {
		m[routeKeyStatsLeaderboards] = m[routeKeyAutoLeaderboard]
	}
	for _, route := range p23Routes {
		w.resolver.set(p23Faulty, p23FaultyServer, route, w.old[route])
		w.resolver.set(p23Healthy, p23HealthyServer, route, w.healthy[route])
	}
	servers := AllGuildServersFunc(func(context.Context) ([]GuildServers, error) {
		return []GuildServers{{GuildRowID: p23Faulty, ServerIDs: []int64{p23FaultyServer}}, {GuildRowID: p23Healthy, ServerIDs: []int64{p23HealthyServer}}}, nil
	})
	w.panels = NewRoutePanels(w.api, w.store)
	w.panels.now = w.clock.now
	w.panels.after = func(time.Duration, func()) {}
	w.panels.SetBotID(func() string { return sweepBotID })
	w.heat = NewHeatmapBoard(w.resolver, servers, w.panels, &heatmapFake{results: map[int64]*heatmap.Result{}}, 6*time.Hour)
	w.heat.now = w.clock.now
	w.status = NewServerStatusBoard(w.resolver, servers, w.panels)
	w.status.now = func() time.Time { return time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC) } // the displayed data never changes
	w.bounty = NewBountyBoard(w.resolver, servers, w.panels, p23Bounties{})
	w.ranks = NewServerRanksBoards(w.resolver, servers, w.panels, &fixtureServerRanks{err: repository.ErrRankedIneligible})
	setup := NewInMemorySetupStore()
	w.syncer = NewRouteSyncer(w.resolver, servers, w.panels, w.api, setup, "g-healthy", p23Healthy)
	panel := NewLeaderboardPanel(w.api, "", "", DefaultLeaderboardConfig())
	w.sched = NewLeaderboardScheduler(panel, emptyStats{}, p23Healthy, DefaultLeaderboardConfig(), func(string) {})
	w.sched.SetRouting(w.resolver, servers, w.panels, func() {})
	w.syncer.SetLeaderboard(w.sched)
	return w
}

// advance moves the clock. The route syncer measures its ten-minute verification with the wall
// clock, so its remembered times are aged by the same amount.
func (w *p23World) advance(d time.Duration) {
	w.clock.at = w.clock.at.Add(d)
	w.syncer.mu.Lock()
	for _, st := range w.syncer.state {
		st.verified = st.verified.Add(-d)
	}
	w.syncer.mu.Unlock()
}

// boot is the startup pass of every worker (each Run begins with one).
func (w *p23World) boot() {
	ctx := context.Background()
	w.heat.SyncOnce(ctx)
	w.status.SyncOnce(ctx)
	w.bounty.SyncOnce(ctx)
	w.ranks.SyncOnce(ctx)
	_ = w.sched.RefreshOnce(ctx)
	w.syncer.SyncOnce(ctx)
}

// tick is what the Run loops do on their short tickers (30 s each), and nothing else: no
// three-hourly refresh happens here.
func (w *p23World) tick() {
	ctx := context.Background()
	w.heat.sync(ctx, false)
	w.status.SyncOnce(ctx)
	w.bounty.SyncOnce(ctx)
	if r, ok := any(w.ranks).(interface{ RetryDue(context.Context) }); ok {
		r.RetryDue(ctx)
	}
	w.syncer.SyncOnce(ctx)
}

// ownerRetries is what a confirmed repair of one route asks of the runtime
// (App.refreshRepairedRoute): the route's faults are due, and its worker is woken.
func (w *p23World) ownerRetries(route string) {
	ctx := context.Background()
	w.panels.RetryNow(p23Faulty, route)
	switch route {
	case routeKeyHeatmaps:
		w.heat.SyncOnce(ctx) // Trigger
	case routeKeyServerStatus:
		w.status.SyncOnce(ctx)
	case routeKeyBounty:
		w.bounty.SyncOnce(ctx)
	case routeKeyServerRanks:
		if r, ok := any(w.ranks).(interface {
			Trigger(int64)
			SyncTriggered(context.Context)
		}); ok {
			r.Trigger(p23Faulty)
			r.SyncTriggered(ctx)
		}
	default:
		w.syncer.Recheck(p23Faulty, route)
		w.syncer.SyncOnce(ctx)
	}
}

func (w *p23World) faultsOf(guild int64) []string {
	var out []string
	for _, f := range w.panels.Faults() {
		if f.GuildRowID == guild {
			out = append(out, f.RouteKey+"@"+f.ChannelID+"="+f.Class)
		}
	}
	sort.Strings(out)
	return out
}

// requireOnePanelPerSlot checks that every slot of guild holds exactly one recorded, live,
// Champion-written panel in the channel channels names, and nothing of Champion's anywhere else.
func (w *p23World) requireOnePanelPerSlot(guild, server int64, channels map[string]string, elsewhere ...map[string]string) {
	w.t.Helper()
	perChannel := map[string]int{}
	for _, route := range p23Routes {
		key, channel := p23SlotKey(route, server), channels[route]
		recorded, _ := w.store.List(context.Background(), guild, key)
		if len(recorded) != 1 || recorded[0].ChannelID != channel {
			w.t.Fatalf("guild %d slot %s: recorded %v, want exactly one in %s", guild, key, recorded, channel)
		}
		live := false
		for _, id := range w.api.liveIDs(channel) {
			live = live || id == recorded[0].MessageID
		}
		if !live {
			w.t.Fatalf("guild %d slot %s: recorded panel %s is not live in %s (%v)", guild, key, recorded[0].MessageID, channel, w.api.liveIDs(channel))
		}
		perChannel[channel]++
	}
	for channel, want := range perChannel {
		if got := w.api.botMessagesIn(channel); got != want {
			w.t.Fatalf("guild %d channel %s holds %d Champion messages, want %d (one per slot)", guild, channel, got, want)
		}
	}
	for _, other := range elsewhere {
		for _, channel := range other {
			if got := w.api.botMessagesIn(channel); got != 0 {
				w.t.Fatalf("channel %s must hold nothing of Champion's, has %d", channel, got)
			}
		}
	}
}

func p23Distinct(m map[string]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range m {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

// faulted boots a world whose faulty guild has all six channels refused with err, and checks
// the diagnosis: seven slots, six channels, the healthy guild whole.
func p23Faulted(t *testing.T, err error, class string) *p23World {
	t.Helper()
	w := newP23World(t)
	// Messages that are not Champion's, in channels of both guilds and in the channels a repair
	// will move to: they must be exactly as they are at the end of every test.
	for _, channel := range []string{w.healthy[routeKeyBounty], w.healthy[routeKeyAutoLeaderboard], w.next[routeKeyHeatmaps], w.next[routeKeyAutoLeaderboard]} {
		w.api.seedMessage(channel, "player-post-"+channel, "player-9", AutoLeaderboardTitle)
		w.api.seedMessage(channel, "other-bot-"+channel, "bot-2", "Board")
	}
	w.api.refuse(err, p23Distinct(w.old)...)
	w.boot()
	var want []string
	for _, route := range p23Routes {
		want = append(want, p23SlotKey(route, p23FaultyServer)+"@"+w.old[route]+"="+class)
	}
	sort.Strings(want)
	if got := w.faultsOf(p23Faulty); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("faults of the faulty guild:\n got %v\nwant %v", got, want)
	}
	if len(p23Distinct(w.old)) != 6 {
		t.Fatalf("fixture: want six distinct channels, got %v", p23Distinct(w.old))
	}
	if got := w.faultsOf(p23Healthy); len(got) != 0 {
		t.Fatalf("the healthy guild has no fault, got %v", got)
	}
	w.requireOnePanelPerSlot(p23Healthy, p23HealthyServer, w.healthy, w.old)
	return w
}

func (w *p23World) requireForeignUntouched() {
	w.t.Helper()
	for _, channel := range []string{w.healthy[routeKeyBounty], w.healthy[routeKeyAutoLeaderboard], w.next[routeKeyHeatmaps], w.next[routeKeyAutoLeaderboard]} {
		for _, id := range []string{"player-post-" + channel, "other-bot-" + channel} {
			found := false
			for _, live := range w.api.liveIDs(channel) {
				found = found || live == id
			}
			if !found {
				w.t.Fatalf("a message Champion did not write was removed: %s/%s", channel, id)
			}
			for _, op := range w.api.touchedMessages() {
				if strings.HasSuffix(op, " "+channel+"/"+id) {
					w.t.Fatalf("a message Champion did not write was touched: %s", op)
				}
			}
		}
	}
}

// The observed situation: seven slots on six deleted channels. While the retry is not due
// nothing calls Discord for them; the healthy guild keeps working; nothing is posted elsewhere.
func TestP23SevenSlotsOnSixChannelsAreDiagnosedAndLeftAlone(t *testing.T) {
	w := p23Faulted(t, restErr(404, 10003, ""), CounterFaultUnknownChannel)
	before := w.api.callsTo(p23Distinct(w.old)...)
	for i := 0; i < 5; i++ {
		w.advance(30 * time.Second)
		w.tick()
	}
	if after := w.api.callsTo(p23Distinct(w.old)...); after != before {
		t.Fatalf("faulted channels were called %d more times inside their retry wait", after-before)
	}
	if len(w.faultsOf(p23Faulty)) != 7 {
		t.Fatalf("a fault ends only when Discord accepts a call: %v", w.faultsOf(p23Faulty))
	}
	w.requireOnePanelPerSlot(p23Healthy, p23HealthyServer, w.healthy, w.old, w.next)
	w.requireForeignUntouched()
}

// The owner gives Champion access again in Discord and presses nothing. Every slot is tried
// when the retry time the diagnosis shows has come, by its own worker's short tick, and each
// then holds exactly one panel. (Baseline: the heatmap waited for its next refresh, the ranks
// panel and the auto leaderboard for their three-hourly pass.)
func TestP23RevokedPermissionsRecoverAtTheShownRetryTimeWithoutAClick(t *testing.T) {
	w := p23Faulted(t, restErr(403, 50013, ""), CounterFaultMissingPermissions)
	for _, f := range w.panels.Faults() {
		if want := w.clock.at.Add(routePanelFaultRetry); !f.NextRetry.Equal(want) {
			t.Fatalf("%s: next retry %v, want %v", f.RouteKey, f.NextRetry, want)
		}
	}
	w.api.refuse(nil, p23Distinct(w.old)...)
	w.advance(routePanelFaultRetry + time.Second)
	w.tick()
	if got := w.faultsOf(p23Faulty); len(got) != 0 {
		t.Fatalf("still faulted after the retry time passed and Discord accepts every call: %v", got)
	}
	w.tick() // a second pass must not post again
	w.requireOnePanelPerSlot(p23Faulty, p23FaultyServer, w.old, w.next)
	w.requireOnePanelPerSlot(p23Healthy, p23HealthyServer, w.healthy)
	w.requireForeignUntouched()
}

// The owner fixes access and retries each route from the page. Only that route's slot is tried;
// the fault stays until Discord accepts the call; repeated clicks post nothing twice.
func TestP23OwnerRetryRecoversEachSlotAndOnlyThatSlot(t *testing.T) {
	w := p23Faulted(t, restErr(403, 50001, ""), CounterFaultMissingPermissions)
	// A retry while Discord still refuses: tried once, still faulted.
	w.ownerRetries(routeKeyBounty)
	if len(w.faultsOf(p23Faulty)) != 7 {
		t.Fatalf("a retry that Discord refuses clears nothing: %v", w.faultsOf(p23Faulty))
	}
	w.api.refuse(nil, p23Distinct(w.old)...)
	remaining := 7
	for _, route := range p23Routes {
		for click := 0; click < 3; click++ { // repeated clicks
			w.ownerRetries(route)
		}
		remaining--
		if got := w.faultsOf(p23Faulty); len(got) != remaining {
			t.Fatalf("after retrying %s: %d faults left, want %d: %v", route, len(got), remaining, got)
		}
		for _, f := range w.faultsOf(p23Faulty) {
			if strings.HasPrefix(f, p23SlotKey(route, p23FaultyServer)+"@") {
				t.Fatalf("%s is still faulted after Discord accepted its retry: %v", route, f)
			}
		}
	}
	w.requireOnePanelPerSlot(p23Faulty, p23FaultyServer, w.old, w.next)
	w.requireOnePanelPerSlot(p23Healthy, p23HealthyServer, w.healthy)
	w.requireForeignUntouched()
}

// The channels are gone for good: the owner maps each route to another channel. Each slot gets
// exactly one panel in its new channel, the per-server rank slot keeps its server, the two
// leaderboard routes keep sharing, and the fault of the channel a route left is forgotten.
func TestP23MovedRoutesGetOnePanelEachAndKeepTheirSlot(t *testing.T) {
	w := p23Faulted(t, restErr(404, 10003, ""), CounterFaultUnknownChannel)
	remaining := 7
	for _, route := range p23Routes {
		w.resolver.set(p23Faulty, p23FaultyServer, route, w.next[route])
		for click := 0; click < 2; click++ {
			w.ownerRetries(route)
		}
		remaining--
		if got := w.faultsOf(p23Faulty); len(got) != remaining {
			t.Fatalf("after moving %s: %d faults left, want %d: %v", route, len(got), remaining, got)
		}
	}
	w.tick()
	w.requireOnePanelPerSlot(p23Faulty, p23FaultyServer, w.next)
	w.requireOnePanelPerSlot(p23Healthy, p23HealthyServer, w.healthy)
	if rec, _ := w.store.List(context.Background(), p23Faulty, fmt.Sprintf("%s:%d", routeKeyServerRanks, p23FaultyServer)); len(rec) != 1 {
		t.Fatalf("the rank panel stays on its server's own slot: %v", rec)
	}
	if rec, _ := w.store.List(context.Background(), p23Faulty, routeKeyServerRanks); len(rec) != 0 {
		t.Fatalf("no panel is recorded under the bare route: %v", rec)
	}
	w.requireForeignUntouched()
}

// A panel is deleted by hand while what it shows does not change (server status, bounty board:
// the two that are compared before they are written). It comes back once.
func TestP23PanelRemovedWhileContentIsUnchangedComesBackOnce(t *testing.T) {
	w := newP23World(t)
	w.boot()
	for _, route := range []string{routeKeyServerStatus, routeKeyBounty} {
		channel := w.healthy[route]
		rec, _ := w.store.List(context.Background(), p23Healthy, route)
		if len(rec) != 1 {
			t.Fatalf("%s: %v", route, rec)
		}
		_ = w.api.historyDiscord.ChannelMessageDelete(channel, rec[0].MessageID) // a moderator, not Champion
		w.tick()
		if got := w.api.botMessagesIn(channel); got != 0 {
			t.Fatalf("%s: inside the verification interval an unchanged panel is not read back, got %d", route, got)
		}
		w.advance(routePanelVerifyEvery + time.Second)
		w.tick()
		w.tick()
		if got := w.api.botMessagesIn(channel); got != 1 {
			t.Fatalf("%s: want the panel back exactly once, got %d", route, got)
		}
	}
	w.requireOnePanelPerSlot(p23Healthy, p23HealthyServer, w.healthy)
}

// A 429 on the retry of a faulted slot keeps the fault and its slow retry; a 429 on a healthy
// slot is not a fault. Neither makes any worker post a second panel.
func TestP23RateLimitedRetryKeepsTheFaultAndPostsNothingTwice(t *testing.T) {
	w := p23Faulted(t, restErr(403, 50013, ""), CounterFaultMissingPermissions)
	w.api.refuse(restErr(429, 0, "30"), p23Distinct(w.old)...)
	w.api.refuse(restErr(429, 0, "30"), w.healthy[routeKeyBounty])
	w.advance(routePanelFaultRetry + time.Second)
	w.tick()
	if got := w.faultsOf(p23Faulty); len(got) != 7 {
		t.Fatalf("a rate-limited retry ends no fault: %v", got)
	}
	if got := w.faultsOf(p23Healthy); len(got) != 0 {
		t.Fatalf("a rate limit on a working slot is not a standing fault: %v", got)
	}
	calls := w.api.callsTo(p23Distinct(w.old)...)
	w.advance(time.Minute)
	w.tick()
	if again := w.api.callsTo(p23Distinct(w.old)...); again != calls {
		t.Fatalf("a rate-limited retry must wait out the slow retry, %d more calls", again-calls)
	}
	w.api.refuse(nil, append(p23Distinct(w.old), w.healthy[routeKeyBounty])...)
	w.advance(routePanelFaultRetry)
	w.tick()
	w.requireOnePanelPerSlot(p23Faulty, p23FaultyServer, w.old)
	w.requireOnePanelPerSlot(p23Healthy, p23HealthyServer, w.healthy)
}

// The auto leaderboard and the player stats panel share a channel on purpose. The leaderboard's
// sweep and refresh run on one goroutine, the static panels on another, the owner's retry on a
// third: whatever the interleaving, the channel ends with one board and one stats panel, and
// the sweep never takes the stats panel or anybody else's message.
func TestP23SharedLeaderboardChannelSurvivesConcurrentRefreshSweepAndRetry(t *testing.T) {
	w := newP23World(t)
	shared := w.healthy[routeKeyAutoLeaderboard]
	w.api.seedMessage(shared, "player-quote", "player-9", AutoLeaderboardTitle)
	w.api.seedMessage(shared, "stale-board", sweepBotID, "🏆 SEASON LEADERBOARD") // an old board of Champion's: the sweep's to remove
	w.boot()
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(3)
		go func() { defer wg.Done(); _ = w.sched.RefreshOnce(ctx) }()
		go func() { defer wg.Done(); w.syncer.SyncOnce(ctx) }()
		go func() {
			defer wg.Done()
			w.panels.RetryNow(p23Healthy, routeKeyAutoLeaderboard)
			w.syncer.Recheck(p23Healthy, routeKeyStatsLeaderboards)
			w.syncer.Recheck(p23Healthy, routeKeyAutoLeaderboard)
			w.syncer.SyncOnce(ctx)
		}()
	}
	wg.Wait()
	w.requireOnePanelPerSlot(p23Healthy, p23HealthyServer, w.healthy)
	live := strings.Join(w.api.liveIDs(shared), ",")
	if !strings.Contains(live, "player-quote") || strings.Contains(live, "stale-board") {
		t.Fatalf("the sweep removes Champion's stale board and nothing else: %s", live)
	}
	for _, op := range w.api.touchedMessages() {
		if strings.HasSuffix(op, "/player-quote") {
			t.Fatalf("a player's message was touched: %s", op)
		}
	}
}

// An owner confirms a repair while a pass is already talking to Discord. That pass is not the
// verification the repair asked for: the next one looks again, for a static panel and for the
// auto leaderboard, and a pass after that is quiet.
func TestP23RecheckDuringARunningPassIsNotLost(t *testing.T) {
	for _, route := range []string{routeKeyLinkGamertag, routeKeyAutoLeaderboard} {
		w := newP23World(t)
		ctx := context.Background()
		w.boot()
		channel := w.healthy[route]
		w.syncer.Recheck(p23Healthy, route)
		w.api.during = map[string]func(){channel: func() { w.syncer.Recheck(p23Healthy, route) }}
		w.syncer.SyncOnce(ctx)
		if len(w.api.during) != 0 {
			t.Fatalf("%s: setup: the pass did not reach Discord", route)
		}
		before := w.api.callsTo(channel)
		w.syncer.SyncOnce(ctx)
		if w.api.callsTo(channel) == before {
			t.Fatalf("%s: a repair confirmed during a pass was forgotten", route)
		}
		before = w.api.callsTo(channel)
		w.syncer.SyncOnce(ctx)
		if got := w.api.callsTo(channel); got != before {
			t.Fatalf("%s: %d calls after the repair was verified", route, got-before)
		}
		w.requireOnePanelPerSlot(p23Healthy, p23HealthyServer, w.healthy)
	}
}
