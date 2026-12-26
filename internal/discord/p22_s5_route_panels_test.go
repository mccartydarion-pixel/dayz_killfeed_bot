package discord

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Phase 2.2, section 5: routed panels. One intended panel per slot (guild, route key, channel);
// nothing that is not Champion's is edited or deleted; a deleted panel is found even when its
// content never changes; a panel that could not be retired is not forgotten. The first three
// tests are the baseline reproductions (they use nothing Phase 2.2 added).

// p22PanelAPI is the routed-panel fake with two more refusals: a delete that fails, and a
// message that reports its author.
type p22PanelAPI struct {
	*fakeDiscord
	mu2       sync.Mutex
	deleteErr map[string]error  // "channel/id"
	authors   map[string]string // "channel/id" -> author id
}

func newP22PanelAPI() *p22PanelAPI {
	return &p22PanelAPI{fakeDiscord: newFakeDiscord(), deleteErr: map[string]error{}, authors: map[string]string{}}
}

func (f *p22PanelAPI) ChannelMessageDelete(channelID, messageID string) error {
	f.mu2.Lock()
	err := f.deleteErr[channelID+"/"+messageID]
	f.mu2.Unlock()
	if err != nil {
		f.fakeDiscord.mu.Lock()
		f.fakeDiscord.deletes = append(f.fakeDiscord.deletes, channelID+"/"+messageID)
		f.fakeDiscord.mu.Unlock()
		return err
	}
	return f.fakeDiscord.ChannelMessageDelete(channelID, messageID)
}

func (f *p22PanelAPI) ChannelMessage(channelID, messageID string) (*discordgo.Message, error) {
	msg, err := f.fakeDiscord.ChannelMessage(channelID, messageID)
	if err != nil {
		return nil, err
	}
	f.mu2.Lock()
	defer f.mu2.Unlock()
	if author := f.authors[channelID+"/"+messageID]; author != "" {
		msg.Author = &discordgo.User{ID: author}
	}
	return msg, nil
}

func (f *p22PanelAPI) deleteAttempts(key string) int {
	f.fakeDiscord.mu.Lock()
	defer f.fakeDiscord.mu.Unlock()
	n := 0
	for _, d := range f.fakeDiscord.deletes {
		if d == key {
			n++
		}
	}
	return n
}

type p22PanelFixture struct {
	api    *p22PanelAPI
	store  *memPanelStore
	panels *RoutePanels
	clock  *p21Clock
}

func newP22Panels() *p22PanelFixture {
	f := &p22PanelFixture{api: newP22PanelAPI(), store: newMemPanelStore(), clock: &p21Clock{at: time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)}}
	f.restart()
	return f
}

// restart is a process restart: the records stay, everything in memory is new.
func (f *p22PanelFixture) restart() {
	f.panels = NewRoutePanels(f.api, f.store)
	f.panels.now = f.clock.now
	f.panels.after = func(time.Duration, func()) {}
}

func p22Static(string) (PanelContent, error) {
	return PanelContent{Embed: &discordgo.MessageEmbed{Title: "Board", Description: "unchanged"}}, nil
}

// A panel whose content never changes is deleted by hand. It must come back - once - without
// waiting for its content to change. (On the baseline an unchanged panel was never looked at
// again, so it stayed missing.)
func TestP22DeletedPanelWithUnchangedContentIsReposted(t *testing.T) {
	f := newP22Panels()
	ctx := context.Background()
	if res, err := f.panels.SyncEach(ctx, 7, "SERVER_STATUS", []string{"chan-status"}, p22Static, true); err != nil || res.Created != 1 {
		t.Fatalf("first post: %+v %v", res, err)
	}
	first := f.store.messageFor(7, "SERVER_STATUS", "chan-status")
	_ = f.api.fakeDiscord.ChannelMessageDelete("chan-status", first) // a moderator deletes the panel

	for i := 0; i < 5; i++ { // within the verify interval nothing is read
		if _, err := f.panels.SyncEach(ctx, 7, "SERVER_STATUS", []string{"chan-status"}, p22Static, true); err != nil {
			t.Fatal(err)
		}
	}
	f.clock.at = f.clock.at.Add(11 * time.Minute)
	for i := 0; i < 3; i++ {
		if _, err := f.panels.SyncEach(ctx, 7, "SERVER_STATUS", []string{"chan-status"}, p22Static, true); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.api.liveIn("chan-status"); got != 1 {
		t.Fatalf("the deleted panel must be back exactly once, live=%d", got)
	}
	if now := f.store.messageFor(7, "SERVER_STATUS", "chan-status"); now == first || now == "" {
		t.Fatalf("the record points at the new panel, got %q (was %q)", now, first)
	}
}

// The record points at a message Champion did not write (Discord: "cannot edit a message
// authored by another user"). That message must not be edited or deleted, the channel must not
// be declared unusable, and Champion's own panel must be posted and recorded.
func TestP22RecordPointingAtSomeoneElsesMessageIsNotEditedOrDeleted(t *testing.T) {
	f := newP22Panels()
	ctx := context.Background()
	f.api.seed("chan-bounty", "foreign-1")
	if err := f.store.Upsert(ctx, 7, "BOUNTY", "chan-bounty", "foreign-1"); err != nil {
		t.Fatal(err)
	}
	f.api.editErr["chan-bounty/foreign-1"] = restErr(403, 50005, "")

	for i := 0; i < 3; i++ {
		if _, err := f.panels.SyncEach(ctx, 7, "BOUNTY", []string{"chan-bounty"}, p22Static, true); err != nil {
			t.Fatal(err)
		}
	}
	if f.api.deleteAttempts("chan-bounty/foreign-1") != 0 {
		t.Fatal("somebody else's message was deleted")
	}
	if !f.api.messages["chan-bounty"]["foreign-1"] {
		t.Fatal("somebody else's message is gone")
	}
	if f.panels.HasFault(7, "BOUNTY", "chan-bounty") {
		t.Fatalf("the channel works; a foreign record is not a channel fault: %+v", f.panels.Faults())
	}
	own := f.store.messageFor(7, "BOUNTY", "chan-bounty")
	if own == "foreign-1" || own == "" || f.api.liveIn("chan-bounty") != 2 || f.api.sendCount() != 1 {
		t.Fatalf("Champion's own panel is posted once and recorded: record=%q live=%d sends=%d", own, f.api.liveIn("chan-bounty"), f.api.sendCount())
	}
}

// The route moves to another channel and the old panel cannot be deleted right now (Discord
// answers 503). The old panel is still live, so it must not be forgotten: it is retired once
// Discord accepts the delete. (On the baseline the record was dropped at once and the old panel
// stayed up for good, next to the new one.)
func TestP22RetiredPanelIsNotForgottenWhenItsDeleteFails(t *testing.T) {
	f := newP22Panels()
	ctx := context.Background()
	if _, err := f.panels.SyncEach(ctx, 7, "HEATMAPS", []string{"chan-old"}, p22Static, true); err != nil {
		t.Fatal(err)
	}
	old := f.store.messageFor(7, "HEATMAPS", "chan-old")
	f.api.mu2.Lock()
	f.api.deleteErr["chan-old/"+old] = restErr(503, 0, "")
	f.api.mu2.Unlock()

	if _, err := f.panels.SyncEach(ctx, 7, "HEATMAPS", []string{"chan-new"}, p22Static, true); err != nil {
		t.Fatal(err)
	}
	if f.api.liveIn("chan-new") != 1 {
		t.Fatal("the panel is up in the new channel")
	}
	// Discord recovers; later passes retire the old panel.
	f.api.mu2.Lock()
	delete(f.api.deleteErr, "chan-old/"+old)
	f.api.mu2.Unlock()
	f.clock.at = f.clock.at.Add(11 * time.Minute)
	for i := 0; i < 2; i++ {
		if _, err := f.panels.SyncEach(ctx, 7, "HEATMAPS", []string{"chan-new"}, p22Static, true); err != nil {
			t.Fatal(err)
		}
	}
	if f.api.liveIn("chan-old") != 0 || f.api.liveIn("chan-new") != 1 {
		t.Fatalf("one intended panel: old=%d new=%d", f.api.liveIn("chan-old"), f.api.liveIn("chan-new"))
	}
	if f.store.messageFor(7, "HEATMAPS", "chan-old") != "" {
		t.Fatal("the retired panel's record is gone once it was deleted")
	}
}

// --- end of the baseline reproductions ---------------------------------------------------------

// While the delete keeps failing, it is tried once per retry interval, not on every pass.
func TestP22FailingRetireIsRetriedAtABoundedRate(t *testing.T) {
	f := newP22Panels()
	ctx := context.Background()
	_, _ = f.panels.SyncEach(ctx, 7, "HEATMAPS", []string{"chan-old"}, p22Static, true)
	old := f.store.messageFor(7, "HEATMAPS", "chan-old")
	f.api.deleteErr["chan-old/"+old] = restErr(503, 0, "")
	for i := 0; i < 50; i++ {
		_, _ = f.panels.SyncEach(ctx, 7, "HEATMAPS", []string{"chan-new"}, p22Static, true)
	}
	if got := f.api.deleteAttempts("chan-old/" + old); got != 1 {
		t.Fatalf("50 passes inside one interval tried the delete %d times, want 1", got)
	}
	if f.store.messageFor(7, "HEATMAPS", "chan-old") != old || f.api.liveIn("chan-new") != 1 || f.api.sendCount() != 2 {
		t.Fatalf("the record is kept and nothing is duplicated: sends=%d", f.api.sendCount())
	}
	// A refusal that waiting cannot clear (the bot may no longer see the channel) ends it: the
	// record goes, with one log line telling the owner what is left.
	f.api.deleteErr["chan-old/"+old] = restErr(403, 50001, "")
	f.clock.at = f.clock.at.Add(routePanelFaultRetry)
	_, _ = f.panels.SyncEach(ctx, 7, "HEATMAPS", []string{"chan-new"}, p22Static, true)
	if f.store.messageFor(7, "HEATMAPS", "chan-old") != "" || f.api.deleteAttempts("chan-old/"+old) != 2 {
		t.Fatalf("a permanent refusal is not retried forever: attempts=%d", f.api.deleteAttempts("chan-old/"+old))
	}
}

// Cleanup validates ownership: a retired record whose message was written by someone else is
// dropped without deleting that message.
func TestP22RetireNeverDeletesAMessageChampionDidNotWrite(t *testing.T) {
	f := newP22Panels()
	ctx := context.Background()
	f.panels.SetBotID(func() string { return "champion-bot" })
	_, _ = f.panels.SyncEach(ctx, 7, "BOUNTY", []string{"chan-a", "chan-b"}, p22Static, true)
	a, b := f.store.messageFor(7, "BOUNTY", "chan-a"), f.store.messageFor(7, "BOUNTY", "chan-b")
	f.api.authors["chan-a/"+a] = "some-other-bot"
	f.api.authors["chan-b/"+b] = "champion-bot"

	res, err := f.panels.SyncEach(ctx, 7, "BOUNTY", []string{"chan-c"}, p22Static, true)
	if err != nil || res.Removed != 2 || res.Created != 1 {
		t.Fatalf("sync = %+v %v", res, err)
	}
	if f.api.deleteAttempts("chan-a/"+a) != 0 || f.api.liveIn("chan-a") != 1 {
		t.Fatal("a message Champion did not write was deleted")
	}
	if f.api.liveIn("chan-b") != 0 {
		t.Fatal("Champion's own retired panel is deleted")
	}
	if f.store.count(7, "BOUNTY") != 1 {
		t.Fatalf("only the live slot is recorded, got %d records", f.store.count(7, "BOUNTY"))
	}
}

// Simultaneous refreshes of one slot (a trigger, the periodic pass and a repair confirmation at
// once) post one panel.
func TestP22SimultaneousRefreshesPostOnePanel(t *testing.T) {
	f := newP22Panels()
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			content := func(string) (PanelContent, error) {
				return PanelContent{Embed: &discordgo.MessageEmbed{Title: "Board", Description: fmt.Sprint(i % 3)}}, nil
			}
			_, _ = f.panels.SyncEach(ctx, 7, "BOUNTY", []string{"chan-bounty"}, content, true)
		}(i)
	}
	wg.Wait()
	if f.api.liveIn("chan-bounty") != 1 || f.api.sendCount() != 1 || f.store.count(7, "BOUNTY") != 1 {
		t.Fatalf("24 simultaneous refreshes: live=%d sends=%d records=%d", f.api.liveIn("chan-bounty"), f.api.sendCount(), f.store.count(7, "BOUNTY"))
	}
}

// Slots are (guild, route key, channel). Two guilds, two servers of one guild (SERVER_RANKS:<n>)
// and two routes sharing a channel each keep their own panel, and retiring one slot touches no
// sibling.
func TestP22SlotsOfOtherGuildsServersAndRoutesAreNeverTouched(t *testing.T) {
	f := newP22Panels()
	ctx := context.Background()
	shared := []string{"chan-shared"}
	sync := func(guild int64, key string, desired []string) PanelSyncResult {
		t.Helper()
		res, err := f.panels.SyncEach(ctx, guild, key, desired, p22Static, true)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	sync(7, "SERVER_RANKS:1", shared) // two servers of guild 7 share one channel
	sync(7, "SERVER_RANKS:2", shared)
	sync(7, "STATS_LEADERBOARDS", shared) // another route in the same channel
	sync(8, "SERVER_RANKS:1", shared)     // another guild (its own channel id space in production)
	if f.api.liveIn("chan-shared") != 4 || f.api.sendCount() != 4 {
		t.Fatalf("four slots, four panels: live=%d sends=%d", f.api.liveIn("chan-shared"), f.api.sendCount())
	}
	keep := map[string]string{
		"7 SERVER_RANKS:2":     f.store.messageFor(7, "SERVER_RANKS:2", "chan-shared"),
		"7 STATS_LEADERBOARDS": f.store.messageFor(7, "STATS_LEADERBOARDS", "chan-shared"),
		"8 SERVER_RANKS:1":     f.store.messageFor(8, "SERVER_RANKS:1", "chan-shared"),
	}
	// Server 1 of guild 7 moves its ranks board elsewhere: exactly its own panel is retired.
	if res := sync(7, "SERVER_RANKS:1", []string{"chan-ranks-1"}); res.Removed != 1 || res.Created != 1 {
		t.Fatalf("move = %+v", res)
	}
	if f.api.liveIn("chan-shared") != 3 || f.api.liveIn("chan-ranks-1") != 1 {
		t.Fatalf("live after the move: shared=%d ranks-1=%d", f.api.liveIn("chan-shared"), f.api.liveIn("chan-ranks-1"))
	}
	for slot, id := range keep {
		if !f.api.messages["chan-shared"][id] {
			t.Fatalf("the panel of slot %s was deleted by another slot's move", slot)
		}
	}
	// Repeating every sync changes nothing: no second panel anywhere.
	sends := f.api.sendCount()
	sync(7, "SERVER_RANKS:1", []string{"chan-ranks-1"})
	sync(7, "SERVER_RANKS:2", shared)
	sync(7, "STATS_LEADERBOARDS", shared)
	sync(8, "SERVER_RANKS:1", shared)
	if f.api.sendCount() != sends {
		t.Fatalf("a repeated pass posted %d more panels", f.api.sendCount()-sends)
	}
	// A fault of one slot is that slot's: guild 8 and the sibling routes are not faulted.
	f.api.sendErr["chan-ranks-1"] = p21MissingPermission()
	_ = f.api.fakeDiscord.ChannelMessageDelete("chan-ranks-1", f.store.messageFor(7, "SERVER_RANKS:1", "chan-ranks-1"))
	f.clock.at = f.clock.at.Add(11 * time.Minute)
	sync(7, "SERVER_RANKS:1", []string{"chan-ranks-1"})
	if !f.panels.HasFault(7, "SERVER_RANKS:1", "chan-ranks-1") || len(f.panels.Faults()) != 1 {
		t.Fatalf("one fault, the slot's own: %+v", f.panels.Faults())
	}
	if f.panels.RetryNow(7, "SERVER_RANKS") != 1 || f.panels.RetryNow(8, "SERVER_RANKS") != 0 || f.panels.RetryNow(7, "STATS_LEADERBOARDS") != 0 {
		t.Fatal("a retry of the base route reaches its per-server panels and nothing else")
	}
}

// After a restart the recorded panel is edited in place: never a second copy. Permission
// revoked and granted again: one fault, then the same slot recovers without a duplicate.
func TestP22RestartAndRevokedPermissionNeverDuplicate(t *testing.T) {
	f := newP22Panels()
	ctx := context.Background()
	desired := []string{"chan-status"}
	_, _ = f.panels.SyncEach(ctx, 7, "SERVER_STATUS", desired, p22Static, true)
	id := f.store.messageFor(7, "SERVER_STATUS", "chan-status")
	for i := 0; i < 3; i++ {
		f.restart()
		res, err := f.panels.SyncEach(ctx, 7, "SERVER_STATUS", desired, p22Static, true)
		if err != nil || res.Created != 0 || res.Updated != 1 {
			t.Fatalf("restart %d: %+v %v", i, res, err)
		}
	}
	if f.api.sendCount() != 1 || f.store.messageFor(7, "SERVER_STATUS", "chan-status") != id {
		t.Fatalf("restarts posted %d panels", f.api.sendCount())
	}
	// Read Message History / View Channel revoked: the read-back is refused. The panel is not
	// re-posted blind (it may well still be there) and not deleted; the slot is faulted.
	f.api.getErr["chan-status/"+id] = p21MissingPermission()
	f.clock.at = f.clock.at.Add(11 * time.Minute)
	for i := 0; i < 4; i++ {
		_, _ = f.panels.SyncEach(ctx, 7, "SERVER_STATUS", desired, p22Static, true)
	}
	if !f.panels.HasFault(7, "SERVER_STATUS", "chan-status") || f.api.sendCount() != 1 || len(f.api.deletes) != 0 {
		t.Fatalf("revoked access: fault=%v sends=%d deletes=%v", f.panels.HasFault(7, "SERVER_STATUS", "chan-status"), f.api.sendCount(), f.api.deletes)
	}
	// Granted again and the repair confirmed: the same message is used, the fault ends.
	delete(f.api.getErr, "chan-status/"+id)
	f.panels.RetryNow(7, "SERVER_STATUS")
	res, _ := f.panels.SyncEach(ctx, 7, "SERVER_STATUS", desired, p22Static, true)
	if f.panels.HasFault(7, "SERVER_STATUS", "chan-status") || res.Updated != 1 || f.api.sendCount() != 1 || f.api.liveIn("chan-status") != 1 {
		t.Fatalf("after the grant: %+v faults=%+v sends=%d", res, f.panels.Faults(), f.api.sendCount())
	}
}

// Every panel route, every kind of refusal, with fakes: the slot is faulted (or simply retried
// for a refusal that waiting clears), nothing is posted anywhere else, repeating the pass does
// not call Discord again before the retry time, the fault ends only when Discord accepts a
// call for that slot, and the slot then holds exactly one panel.
func TestP22EveryPanelRouteFaultsAndRecoversWithoutDuplicates(t *testing.T) {
	routes := []string{"HEATMAPS", "SERVER_STATUS", "BOUNTY", "SERVER_RANKS:3", "LINK_GAMERTAG", "STATS_LEADERBOARDS", "AUTO_LEADERBOARD"}
	refusals := []struct {
		name      string
		err       error
		class     string // "" = not a standing fault
		reason    string
		permanent bool
	}{
		{"channel deleted", restErr(404, 10003, ""), CounterFaultUnknownChannel, ChannelReasonNotFound, true},
		{"channel hidden from the bot", restErr(403, 50001, ""), CounterFaultMissingPermissions, ChannelReasonMissingAccess, true},
		{"permission revoked", restErr(403, 50013, ""), CounterFaultMissingPermissions, ChannelReasonMissingPermission, true},
		{"Discord 503", restErr(503, 0, ""), "", "", false},
	}
	for _, route := range routes {
		for _, refusal := range refusals {
			t.Run(route+"/"+refusal.name, func(t *testing.T) {
				f := newP22Panels()
				ctx := context.Background()
				// The handler runs on its own goroutine: collect through a channel.
				told := make(chan string, 16)
				f.panels.SetFaultHandler(func(_ int64, routeKey, channelID, class string) {
					told <- routeKey + "|" + channelID + "|" + class
				})
				// handledNow waits for the first notice when one is expected (the goroutine may
				// not have run yet on a busy machine), then collects whatever else arrives.
				handledNow := func(expectOne bool) []string {
					var out []string
					if expectOne {
						select {
						case s := <-told:
							out = append(out, s)
						case <-time.After(5 * time.Second):
							return out
						}
					}
					for {
						select {
						case s := <-told:
							out = append(out, s)
						case <-time.After(50 * time.Millisecond):
							return out
						}
					}
				}
				channel := []string{"chan-1"}
				f.api.sendErr["chan-1"] = refusal.err
				for i := 0; i < 5; i++ {
					if _, err := f.panels.SyncEach(ctx, 7, route, channel, p22Static, true); err != nil {
						t.Fatal(err)
					}
				}
				if len(f.api.live()) != 0 {
					t.Fatalf("a refused slot never makes Champion post elsewhere: %v", f.api.live())
				}
				faults := f.panels.Faults()
				if refusal.permanent {
					if len(faults) != 1 || faults[0].RouteKey != route || faults[0].ChannelID != "chan-1" || faults[0].Class != refusal.class ||
						faults[0].Reason != refusal.reason || faults[0].Attempts != 1 {
						t.Fatalf("fault = %+v", faults)
					}
					if handled := handledNow(true); len(handled) != 1 || handled[0] != route+"|chan-1|"+refusal.class {
						t.Fatalf("the admins are told once per fault, got %v", handled)
					}
					// Before the retry time the slot is left alone, whatever the content does.
					delete(f.api.sendErr, "chan-1")
					_, _ = f.panels.SyncEach(ctx, 7, route, channel, func(string) (PanelContent, error) {
						return PanelContent{Embed: &discordgo.MessageEmbed{Title: "Board", Description: "changed"}}, nil
					}, true)
					if f.api.sendCount() != 0 || !f.panels.HasFault(7, route, "chan-1") {
						t.Fatal("a faulted slot is not tried before its retry time, and the fault is not cleared by anything but a success")
					}
					f.clock.at = f.clock.at.Add(routePanelFaultRetry)
				} else {
					if handled := handledNow(false); len(faults) != 0 || len(handled) != 0 {
						t.Fatalf("a refusal that waiting clears is not a standing fault: %+v", faults)
					}
					delete(f.api.sendErr, "chan-1")
				}
				for i := 0; i < 3; i++ {
					if _, err := f.panels.SyncEach(ctx, 7, route, channel, p22Static, true); err != nil {
						t.Fatal(err)
					}
				}
				if f.api.liveIn("chan-1") != 1 || f.api.sendCount() != 1 || len(f.panels.Faults()) != 0 || f.store.count(7, route) != 1 {
					t.Fatalf("after recovery: live=%d sends=%d faults=%+v records=%d", f.api.liveIn("chan-1"), f.api.sendCount(), f.panels.Faults(), f.store.count(7, route))
				}
			})
		}
	}
}
