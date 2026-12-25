package discord

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
)

// D06: who owns a live board's message, and what each Discord failure does to it. The boards in
// production (server status, bounty, heatmap, ranks, auto leaderboard, the static button panels)
// all write through RoutePanels, which records one message id per (guild, route key, channel).
// These tests drive the status board and the route syncer over the in-memory Discord.

// d06API counts edit and send attempts (the fake below it only lists the ones that succeeded).
type d06API struct {
	*fakeDiscord
	mu           sync.Mutex
	edits, posts int
}

func (a *d06API) ChannelMessageEditComplex(channelID, messageID string, embed *discordgo.MessageEmbed, c []discordgo.MessageComponent) (*discordgo.Message, error) {
	a.mu.Lock()
	a.edits++
	a.mu.Unlock()
	return a.fakeDiscord.ChannelMessageEditComplex(channelID, messageID, embed, c)
}

func (a *d06API) ChannelMessageSendComplex(channelID string, embed *discordgo.MessageEmbed, c []discordgo.MessageComponent) (*discordgo.Message, error) {
	a.mu.Lock()
	a.posts++
	a.mu.Unlock()
	return a.fakeDiscord.ChannelMessageSendComplex(channelID, embed, c)
}

func (a *d06API) attempts() (edits, posts int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.edits, a.posts
}

// d06Timeout is a network timeout as net/http reports one.
type d06Timeout struct{}

func (d06Timeout) Error() string   { return "net/http: request canceled (Client.Timeout exceeded)" }
func (d06Timeout) Timeout() bool   { return true }
func (d06Timeout) Temporary() bool { return true }

func d06Forbidden() error {
	return &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusForbidden}, Message: &discordgo.APIErrorMessage{Code: discordCodeMissingAccess, Message: "Missing Access"}}
}

// d06Transient are the failures that say nothing about whether the message still exists.
func d06Transient() map[string]error {
	return map[string]error{
		"429 response":      &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusTooManyRequests}, Message: &discordgo.APIErrorMessage{Message: "You are being rate limited."}},
		"rate limit error":  &discordgo.RateLimitError{RateLimit: &discordgo.RateLimit{TooManyRequests: &discordgo.TooManyRequests{RetryAfter: time.Second}}},
		"deadline exceeded": context.DeadlineExceeded,
		"network timeout":   d06Timeout{},
		"500 response":      &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusInternalServerError}},
	}
}

const d06Channel = "chan-status"

// d06Status is a status board with one routed channel and a clock the test moves.
type d06Status struct {
	f     *routedFixture
	api   *d06API
	board *ServerStatusBoard
	now   time.Time
	count int
}

func newD06Status(t *testing.T) *d06Status {
	t.Helper()
	f := newRoutedFixture(t)
	s := &d06Status{f: f, api: &d06API{fakeDiscord: f.api}, now: time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)}
	f.panels = NewRoutePanels(s.api, f.store)
	f.panels.now = func() time.Time { return s.now }
	f.resolver.set(f.guild, 1, routeKeyServerStatus, d06Channel)
	s.board = NewServerStatusBoard(f.resolver, SingleGuild(func(context.Context) (int64, []int64, error) { return f.guild, f.servers, nil }), f.panels)
	s.board.now = func() time.Time { return s.now }
	s.change()
	s.board.SyncOnce(context.Background())
	if id := s.id(); id == "" || f.api.sendCount() != 1 || f.api.liveIn(d06Channel) != 1 {
		t.Fatalf("the board places one recorded message, id=%q live=%v", id, f.api.live())
	}
	return s
}

// change gives the board something new to show, so its next sync must write.
func (s *d06Status) change() {
	s.count++
	s.board.Observe(1, killfeed.AdmSnapshot{State: killfeed.StatePolling, LastPoll: s.now, OnlineCount: s.count})
}

func (s *d06Status) id() string {
	return s.f.store.messageFor(s.f.guild, routeKeyServerStatus, d06Channel)
}

func (s *d06Status) sync() { s.board.SyncOnce(context.Background()) }

// A message Discord says is gone (404, code 10008) is posted again once, and the stored id moves
// to the new message; later syncs edit that one.
func TestD06StatusBoardDeletedMessageIsRecreatedOnce(t *testing.T) {
	s := newD06Status(t)
	old := s.id()
	_ = s.f.api.ChannelMessageDelete(d06Channel, old)

	s.change()
	s.sync()
	fresh := s.id()
	if fresh == "" || fresh == old || s.f.api.sendCount() != 2 || s.f.api.liveIn(d06Channel) != 1 {
		t.Fatalf("expected one fresh recorded message: old=%s new=%s sends=%d live=%v", old, fresh, s.f.api.sendCount(), s.f.api.live())
	}
	if n := s.f.store.count(s.f.guild, routeKeyServerStatus); n != 1 {
		t.Fatalf("one row per channel, have %d", n)
	}
	for i := 0; i < 3; i++ {
		s.change()
		s.sync()
	}
	if s.id() != fresh || s.f.api.sendCount() != 2 || s.f.api.liveIn(d06Channel) != 1 {
		t.Fatalf("later syncs edit the new message: id=%s sends=%d live=%v", s.id(), s.f.api.sendCount(), s.f.api.live())
	}
}

// The board only finds a deleted message when it next has something to write: identical content
// is skipped without a Discord call, so the gap lasts until the status changes.
func TestD06StatusBoardFindsADeletedMessageOnItsNextChange(t *testing.T) {
	s := newD06Status(t)
	_ = s.f.api.ChannelMessageDelete(d06Channel, s.id())
	s.sync()
	if edits, posts := s.api.attempts(); edits != 0 || posts != 1 || s.f.api.liveIn(d06Channel) != 0 {
		t.Fatalf("unchanged content makes no Discord call: edits=%d posts=%d", edits, posts)
	}
	s.change()
	s.sync()
	if s.f.api.liveIn(d06Channel) != 1 || s.f.api.sendCount() != 2 {
		t.Fatalf("the next change recreates it once, live=%v", s.f.api.live())
	}
}

// 403: nothing is posted, the stored id stays, the fault is recorded and reported once, and the
// channel is left alone until its retry window passes. Access restored: the same message is edited.
func TestD06StatusBoardForbiddenKeepsTheMessageAndRecordsTheFault(t *testing.T) {
	s := newD06Status(t)
	id := s.id()
	reported := make(chan string, 8)
	s.f.panels.SetFaultHandler(func(_ int64, routeKey, channelID, class string) { reported <- routeKey + "/" + channelID + "/" + class })
	s.f.api.editErr[d06Channel+"/"+id] = d06Forbidden()

	for i := 0; i < 4; i++ {
		s.change()
		s.sync()
	}
	if edits, posts := s.api.attempts(); edits != 1 || posts != 1 {
		t.Fatalf("one refused edit, then the channel is left alone: edits=%d posts=%d", edits, posts)
	}
	if s.id() != id || s.f.api.liveIn(d06Channel) != 1 {
		t.Fatalf("a refusal must not move or duplicate the message: id=%s live=%v", s.id(), s.f.api.live())
	}
	faults := s.f.panels.Faults()
	if len(faults) != 1 || faults[0].Class != CounterFaultMissingPermissions || faults[0].ChannelID != d06Channel || faults[0].RouteKey != routeKeyServerStatus {
		t.Fatalf("Faults() = %+v", faults)
	}
	select {
	case got := <-reported:
		if got != routeKeyServerStatus+"/"+d06Channel+"/"+CounterFaultMissingPermissions {
			t.Fatalf("reported %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the fault was never reported")
	}

	s.now = s.now.Add(routePanelFaultRetry + time.Second)
	delete(s.f.api.editErr, d06Channel+"/"+id)
	s.change()
	s.sync()
	if s.id() != id || s.f.api.sendCount() != 1 || len(s.f.panels.Faults()) != 0 {
		t.Fatalf("access restored edits the same message and clears the fault: id=%s sends=%d faults=%+v", s.id(), s.f.api.sendCount(), s.f.panels.Faults())
	}
	if edits, _ := s.api.attempts(); edits != 2 {
		t.Fatalf("expected the retry edit, edits=%d", edits)
	}
	if len(reported) != 0 {
		t.Fatalf("one fault, one report; %d more queued", len(reported))
	}
}

// A rate limit, a timeout or a 5xx: nothing is posted, the stored id stays, no fault is recorded,
// and the same content is tried again on the next sync until it lands.
func TestD06StatusBoardTransientFailureNeverRecreatesAndIsRetried(t *testing.T) {
	for name, failure := range d06Transient() {
		t.Run(name, func(t *testing.T) {
			s := newD06Status(t)
			id := s.id()
			s.f.api.editErr[d06Channel+"/"+id] = failure
			s.change()
			s.sync()
			s.sync() // nothing new to show, but the last write did not land
			if edits, posts := s.api.attempts(); edits != 2 || posts != 1 {
				t.Fatalf("the edit is retried and nothing is posted: edits=%d posts=%d", edits, posts)
			}
			if s.id() != id || s.f.api.liveIn(d06Channel) != 1 || len(s.f.panels.Faults()) != 0 {
				t.Fatalf("id=%s live=%v faults=%+v", s.id(), s.f.api.live(), s.f.panels.Faults())
			}
			delete(s.f.api.editErr, d06Channel+"/"+id)
			s.sync()
			s.sync() // landed: identical content is now skipped
			if edits, posts := s.api.attempts(); edits != 3 || posts != 1 {
				t.Fatalf("one successful edit, then none: edits=%d posts=%d", edits, posts)
			}
			if got := s.f.api.edits; len(got) != 1 || got[0] != d06Channel+"/"+id {
				t.Fatalf("the stored message is the one edited: %v", got)
			}
		})
	}
}

// Identical content is never written again, on a timer or after a trigger.
func TestD06StatusBoardUnchangedContentIsNotEdited(t *testing.T) {
	s := newD06Status(t)
	id := s.id()
	for i := 0; i < 5; i++ {
		s.sync()
	}
	if edits, posts := s.api.attempts(); edits != 0 || posts != 1 || s.id() != id {
		t.Fatalf("edits=%d posts=%d id=%s", edits, posts, s.id())
	}
}

// A first post that fails records nothing, so the next sync posts once. A refused first post is a
// fault and is not retried inside its window.
func TestD06StatusBoardFailedFirstPostLeavesNothingBehind(t *testing.T) {
	for name, failure := range d06Transient() {
		t.Run(name, func(t *testing.T) {
			s := newD06Status(t)
			s.f.resolver.set(s.f.guild, 2, routeKeyServerStatus, "chan-second")
			s.f.api.sendErr["chan-second"] = failure
			s.sync()
			s.sync()
			if s.f.store.messageFor(s.f.guild, routeKeyServerStatus, "chan-second") != "" || s.f.api.liveIn("chan-second") != 0 {
				t.Fatal("a failed post must not be recorded")
			}
			delete(s.f.api.sendErr, "chan-second")
			s.sync()
			s.sync()
			if s.f.api.liveIn("chan-second") != 1 || s.f.api.liveIn(d06Channel) != 1 || s.f.store.count(s.f.guild, routeKeyServerStatus) != 2 {
				t.Fatalf("one message per channel, live=%v", s.f.api.live())
			}
		})
	}
	s := newD06Status(t)
	s.f.resolver.set(s.f.guild, 2, routeKeyServerStatus, "chan-second")
	s.f.api.sendErr["chan-second"] = d06Forbidden()
	for i := 0; i < 3; i++ {
		s.sync()
	}
	if _, posts := s.api.attempts(); posts != 2 || len(s.f.panels.Faults()) != 1 || s.f.api.liveIn("chan-second") != 0 {
		t.Fatalf("one refused post, then the channel waits: posts=%d faults=%+v", posts, s.f.panels.Faults())
	}
}

// A deleted channel (404, code 10003) on the edit: the post into it fails the same way, so nothing
// new appears anywhere and the channel is recorded as a fault.
func TestD06StatusBoardDeletedChannelIsAFaultNotANewMessage(t *testing.T) {
	s := newD06Status(t)
	id := s.id()
	gone := &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusNotFound}, Message: &discordgo.APIErrorMessage{Code: discordgo.ErrCodeUnknownChannel, Message: "Unknown Channel"}}
	s.f.api.editErr[d06Channel+"/"+id] = gone
	s.f.api.sendErr[d06Channel] = gone
	for i := 0; i < 3; i++ {
		s.change()
		s.sync()
	}
	if s.f.api.sendCount() != 1 || s.id() != id {
		t.Fatalf("nothing new is posted or recorded: sends=%d id=%s", s.f.api.sendCount(), s.id())
	}
	if faults := s.f.panels.Faults(); len(faults) != 1 || faults[0].Class != CounterFaultUnknownChannel {
		t.Fatalf("Faults() = %+v", faults)
	}
}

// The static button panels are only verified, never edited. After a restart the route syncer
// checks the recorded message: a transient failure or a refusal leaves it alone, and only a
// message Discord says is gone is posted again, once, with the stored id updated.
func TestD06RouteSyncerVerifiesAndRepairsWithoutDuplicating(t *testing.T) {
	f := newRoutedFixture(t)
	f.resolver.set(f.guild, 1, routeKeyLinkGamertag, "chan-link")
	ctx := context.Background()
	f.syncer.SyncOnce(ctx)
	id := f.store.messageFor(f.guild, routeKeyLinkGamertag, "chan-link")
	if id == "" || f.api.liveIn("chan-link") != 1 {
		t.Fatalf("the syncer places the routed panel, live=%v", f.api.live())
	}
	// restarted is a new process over the same Discord and the same stored ids.
	restarted := func() *RouteSyncer {
		panels := NewRoutePanels(f.api, f.store)
		return NewRouteSyncer(f.resolver, SingleGuild(func(context.Context) (int64, []int64, error) { return f.guild, f.servers, nil }), panels, f.api, f.setup, "g1", f.guild)
	}
	failures := d06Transient()
	failures["403 response"] = d06Forbidden()
	for name, failure := range failures {
		f.api.getErr["chan-link/"+id] = failure
		s := restarted()
		s.SyncOnce(ctx)
		s.SyncOnce(ctx)
		if f.api.sendCount() != 1 || f.api.liveIn("chan-link") != 1 || f.store.messageFor(f.guild, routeKeyLinkGamertag, "chan-link") != id {
			t.Fatalf("%s: the panel must be left alone, sends=%d live=%v", name, f.api.sendCount(), f.api.live())
		}
	}
	delete(f.api.getErr, "chan-link/"+id)

	_ = f.api.ChannelMessageDelete("chan-link", id)
	s := restarted()
	s.SyncOnce(ctx)
	s.SyncOnce(ctx)
	restarted().SyncOnce(ctx)
	fresh := f.store.messageFor(f.guild, routeKeyLinkGamertag, "chan-link")
	if fresh == "" || fresh == id || f.api.sendCount() != 2 || f.api.liveIn("chan-link") != 1 || f.store.count(f.guild, routeKeyLinkGamertag) != 1 {
		t.Fatalf("a deleted panel is posted again once and recorded: old=%s new=%s sends=%d live=%v", id, fresh, f.api.sendCount(), f.api.live())
	}
}

// The boards that edit on every refresh without the unchanged-content check (the auto
// leaderboard, the ranks board, the event scoreboard) follow the same rule.
func TestD06EditedPanelsNeverRecreateOnAFailureThatIsNotGone(t *testing.T) {
	failures := d06Transient()
	failures["403 response"] = d06Forbidden()
	for name, failure := range failures {
		t.Run(name, func(t *testing.T) {
			f := newRoutedFixture(t)
			ctx := context.Background()
			content := PanelContent{Embed: &discordgo.MessageEmbed{Title: "Board", Description: "one"}}
			_, _ = f.panels.Sync(ctx, f.guild, routeKeyAutoLeaderboard, []string{"chan-A"}, content, true, true)
			id := f.store.messageFor(f.guild, routeKeyAutoLeaderboard, "chan-A")
			f.api.editErr["chan-A/"+id] = failure
			for i := 0; i < 3; i++ {
				res, err := f.panels.Sync(ctx, f.guild, routeKeyAutoLeaderboard, []string{"chan-A"}, content, true, true)
				if err != nil || res.Created != 0 {
					t.Fatalf("sync %d: %+v %v", i, res, err)
				}
			}
			if f.api.sendCount() != 1 || f.api.liveIn("chan-A") != 1 || f.store.messageFor(f.guild, routeKeyAutoLeaderboard, "chan-A") != id {
				t.Fatalf("sends=%d live=%v", f.api.sendCount(), f.api.live())
			}
		})
	}
	// Gone is the one case that posts again.
	f := newRoutedFixture(t)
	ctx := context.Background()
	content := PanelContent{Embed: &discordgo.MessageEmbed{Title: "Board"}}
	_, _ = f.panels.Sync(ctx, f.guild, routeKeyAutoLeaderboard, []string{"chan-A"}, content, true, true)
	id := f.store.messageFor(f.guild, routeKeyAutoLeaderboard, "chan-A")
	_ = f.api.ChannelMessageDelete("chan-A", id)
	res, err := f.panels.Sync(ctx, f.guild, routeKeyAutoLeaderboard, []string{"chan-A"}, content, true, true)
	if err != nil || res.Created != 1 || f.api.liveIn("chan-A") != 1 || f.store.messageFor(f.guild, routeKeyAutoLeaderboard, "chan-A") == id {
		t.Fatalf("gone: %+v %v live=%v", res, err, f.api.live())
	}
	if !errors.Is(context.DeadlineExceeded, context.DeadlineExceeded) || isUnknownMessage(context.DeadlineExceeded) || isUnknownMessage(d06Forbidden()) {
		t.Fatal("a timeout or a refusal is never read as a missing message")
	}
}

// The legacy leaderboard message (a guild with no AUTO_LEADERBOARD route) is owned by
// LeaderboardPanel, which keeps its id in guilds.leaderboard_message_id. Same rule.
func TestD06LegacyLeaderboardPanelRecreatesOnlyAMissingMessage(t *testing.T) {
	failures := d06Transient()
	failures["403 response"] = d06Forbidden()
	for name, failure := range failures {
		t.Run(name, func(t *testing.T) {
			api := newFakeDiscord()
			p := NewLeaderboardPanel(api, "chan-lb", "", DefaultLeaderboardConfig())
			s := FixtureAutoLeaderboardSnapshot()
			id, _, err := p.Update(s)
			if err != nil || id == "" {
				t.Fatalf("first board: %q %v", id, err)
			}
			api.editErr["chan-lb/"+id] = failure
			s.TopDeaths[12].Value = "201"
			for i := 0; i < 3; i++ {
				got, changed, err := p.Update(s)
				if err == nil || changed || got != id {
					t.Fatalf("update %d: id=%q changed=%v err=%v", i, got, changed, err)
				}
			}
			if api.sendCount() != 1 || api.liveIn("chan-lb") != 1 {
				t.Fatalf("nothing is posted, sends=%d", api.sendCount())
			}
			delete(api.editErr, "chan-lb/"+id)
			if got, changed, err := p.Update(s); err != nil || !changed || got != id || api.sendCount() != 1 {
				t.Fatalf("the same message is edited once the failure clears: %q %v %v", got, changed, err)
			}
		})
	}
	api := newFakeDiscord()
	p := NewLeaderboardPanel(api, "chan-lb", "", DefaultLeaderboardConfig())
	s := FixtureAutoLeaderboardSnapshot()
	id, _, _ := p.Update(s)
	_ = api.ChannelMessageDelete("chan-lb", id)
	s.TopDeaths[12].Value = "201"
	fresh, changed, err := p.Update(s)
	if err != nil || !changed || fresh == "" || fresh == id || api.sendCount() != 2 || api.liveIn("chan-lb") != 1 {
		t.Fatalf("a deleted board is posted again once: old=%s new=%s sends=%d err=%v", id, fresh, api.sendCount(), err)
	}
}
