package discord

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Phase 2.1 section 4: route panel fault state. Each test here failed on the audited build
// (22142df / a9c9be3) before its fix; the production case is seven panels of one guild whose
// channels answer 404 Unknown Channel.

func p21UnknownChannel() error {
	return &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusNotFound}, Message: &discordgo.APIErrorMessage{Code: discordgo.ErrCodeUnknownChannel, Message: "Unknown Channel"}}
}

func p21MissingPermission() error {
	return &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusForbidden}, Message: &discordgo.APIErrorMessage{Code: discordCodeMissingPermission, Message: "Missing Permissions"}}
}

// p21Clock is a RoutePanels clock a test moves.
type p21Clock struct{ at time.Time }

func (c *p21Clock) now() time.Time { return c.at }

func newP21Panels(t *testing.T) (*routedFixture, *p21Clock) {
	t.Helper()
	f := newRoutedFixture(t)
	clock := &p21Clock{at: time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)}
	f.panels.now = clock.now
	f.panels.after = func(time.Duration, func()) {} // no summary timer in tests
	return f, clock
}

// A route that pointed at a deleted channel is moved to a working one. The fault belonged to the
// old channel, which is no longer a destination: it must not stay listed as a standing fault
// (it used to stay for the life of the process, so a diagnosis would name a channel no route
// uses).
func TestP21FaultOfAChannelTheRouteLeftIsForgotten(t *testing.T) {
	f, _ := newP21Panels(t)
	ctx := context.Background()
	content := PanelContent{Embed: &discordgo.MessageEmbed{Title: "Board"}}
	f.api.sendErr["chan-gone"] = p21UnknownChannel()

	if _, err := f.panels.Sync(ctx, f.guild, routeKeyAutoLeaderboard, []string{"chan-gone"}, content, true, true); err != nil {
		t.Fatal(err)
	}
	if faults := f.panels.Faults(); len(faults) != 1 || faults[0].ChannelID != "chan-gone" || faults[0].Class != CounterFaultUnknownChannel {
		t.Fatalf("the deleted channel is a standing fault first: %+v", faults)
	}

	// The owner re-maps the route. The same sync that places the panel in the new channel
	// retires what was recorded for the old one.
	res, err := f.panels.Sync(ctx, f.guild, routeKeyAutoLeaderboard, []string{"chan-new"}, content, true, true)
	if err != nil || res.Created != 1 || f.api.liveIn("chan-new") != 1 {
		t.Fatalf("the panel goes up once in the new channel: %+v %v live=%v", res, err, f.api.live())
	}
	if faults := f.panels.Faults(); len(faults) != 0 {
		t.Fatalf("no route uses chan-gone any more, so nothing is faulted: %+v", faults)
	}
}

// While a route lookup is failing the desired list can be incomplete, and callers pass
// cleanup=false. A fault must survive that pass: nothing proved the channel left the route.
func TestP21FaultSurvivesAPassThatCannotSeeEveryRoute(t *testing.T) {
	f, _ := newP21Panels(t)
	ctx := context.Background()
	content := PanelContent{Embed: &discordgo.MessageEmbed{Title: "Board"}}
	f.api.sendErr["chan-gone"] = p21UnknownChannel()
	_, _ = f.panels.Sync(ctx, f.guild, routeKeyAutoLeaderboard, []string{"chan-gone", "chan-ok"}, content, true, true)

	if _, err := f.panels.Sync(ctx, f.guild, routeKeyAutoLeaderboard, []string{"chan-ok"}, content, true, false); err != nil {
		t.Fatal(err)
	}
	if faults := f.panels.Faults(); len(faults) != 1 || faults[0].ChannelID != "chan-gone" {
		t.Fatalf("an incomplete pass proves nothing about chan-gone: %+v", faults)
	}
}

// A board that skips unchanged content (server status, bounty, heatmap) lost its permission
// while it had something new to show, so the edit was refused and the channel faulted. The
// permission comes back and the board is again showing what the message already says. The
// retry must still probe the channel: otherwise the fault stands, and is reported, for as long
// as the content does not change.
func TestP21StandingFaultIsProbedEvenWhenTheContentIsUnchanged(t *testing.T) {
	f, clock := newP21Panels(t)
	ctx := context.Background()
	text := "two players"
	contentFor := func(string) (PanelContent, error) {
		return PanelContent{Embed: &discordgo.MessageEmbed{Title: "Status", Description: text}}, nil
	}
	sync := func() PanelSyncResult {
		res, err := f.panels.SyncEach(ctx, f.guild, routeKeyServerStatus, []string{"chan-status"}, contentFor, true)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	sync()
	id := f.store.messageFor(f.guild, routeKeyServerStatus, "chan-status")

	text = "three players"
	f.api.editErr["chan-status/"+id] = p21MissingPermission()
	sync()
	if len(f.panels.Faults()) != 1 {
		t.Fatalf("the refused edit is a fault: %+v", f.panels.Faults())
	}

	delete(f.api.editErr, "chan-status/"+id)
	text = "two players" // what the message still shows
	clock.at = clock.at.Add(routePanelFaultRetry + time.Second)
	sync()
	if faults := f.panels.Faults(); len(faults) != 0 {
		t.Fatalf("the retry found the channel working, so the fault is cleared: %+v", faults)
	}
	if f.api.sendCount() != 1 || f.api.liveIn("chan-status") != 1 || f.store.messageFor(f.guild, routeKeyServerStatus, "chan-status") != id {
		t.Fatalf("the same message is kept, nothing is posted: sends=%d live=%v", f.api.sendCount(), f.api.live())
	}
}

// The retry time of a faulted channel arrives on a pass that cannot render the panel (a failed
// query). No Discord call was made, so the retry is still due: the next pass that can render
// must try, not wait another ten minutes.
func TestP21RetryIsNotSpentByAPassThatMadeNoAttempt(t *testing.T) {
	f, clock := newP21Panels(t)
	ctx := context.Background()
	var renderErr error
	contentFor := func(string) (PanelContent, error) {
		return PanelContent{Embed: &discordgo.MessageEmbed{Title: "Bounties"}}, renderErr
	}
	sync := func() PanelSyncResult {
		res, err := f.panels.SyncEach(ctx, f.guild, routeKeyBounty, []string{"chan-bounty"}, contentFor, true)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	f.api.sendErr["chan-bounty"] = p21MissingPermission()
	sync()
	if len(f.panels.Faults()) != 1 || f.api.sendCount() != 0 {
		t.Fatalf("the refused post is a fault: %+v", f.panels.Faults())
	}

	delete(f.api.sendErr, "chan-bounty") // the owner gave the permission back
	clock.at = clock.at.Add(routePanelFaultRetry + time.Second)
	renderErr = errors.New("query failed")
	sync() // the retry is due, but there is nothing to post
	renderErr = nil
	clock.at = clock.at.Add(30 * time.Second)
	res := sync()
	if res.Created != 1 || f.api.liveIn("chan-bounty") != 1 || len(f.panels.Faults()) != 0 {
		t.Fatalf("the due retry is made as soon as there is content: %+v live=%v faults=%+v", res, f.api.live(), f.panels.Faults())
	}
}

// The primary guild still has its legacy Link / Player Stats panel, and a route for it now
// points at a channel the bot cannot use. Nothing was posted to the routed channel, so the
// legacy panel is the only copy there is: it must stay until the routed one really exists.
// It used to be deleted on the first sync, leaving the guild with no panel at all.
func TestP21LegacyPanelIsKeptWhileTheRoutedChannelIsFaulted(t *testing.T) {
	for name, failure := range map[string]error{"deleted channel": p21UnknownChannel(), "no permission": p21MissingPermission()} {
		t.Run(name, func(t *testing.T) {
			f, _ := newP21Panels(t)
			_ = f.setup.Save(GuildSetup{GuildID: "g1", LinkPanelChannelID: "legacy-chan", LinkPanelMessageID: "legacy-msg"})
			f.api.seed("legacy-chan", "legacy-msg")
			f.resolver.set(f.guild, 1, routeKeyLinkGamertag, "route-chan")
			f.api.sendErr["route-chan"] = failure

			f.syncer.SyncOnce(context.Background())
			f.syncer.SyncOnce(context.Background())

			if f.api.liveIn("route-chan") != 0 {
				t.Fatalf("nothing can be posted to the faulted channel, live=%v", f.api.live())
			}
			if f.api.liveIn("legacy-chan") != 1 {
				t.Fatalf("the legacy panel is the only copy and must stay, live=%v", f.api.live())
			}
			if got, _ := f.setup.Get("g1"); got == nil || got.LinkPanelMessageID != "legacy-msg" {
				t.Fatalf("the legacy message id must stay recorded: %+v", got)
			}

			// Repaired: the routed panel goes up once and only then is the legacy one retired.
			delete(f.api.sendErr, "route-chan")
			f.panels.now = func() time.Time {
				return time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC).Add(routePanelFaultRetry + time.Minute)
			}
			fresh := NewRouteSyncer(f.resolver, SingleGuild(func(context.Context) (int64, []int64, error) { return f.guild, f.servers, nil }), f.panels, f.api, f.setup, "g1", f.guild)
			fresh.SyncOnce(context.Background())
			if f.api.liveIn("route-chan") != 1 || f.api.liveIn("legacy-chan") != 0 {
				t.Fatalf("after the repair exactly the routed panel is live, live=%v", f.api.live())
			}
		})
	}
}

// The same for the auto leaderboard: its legacy board is retired only once the routed board is
// really up.
func TestP21LegacyLeaderboardIsKeptWhileTheRoutedChannelIsFaulted(t *testing.T) {
	f, _ := newP21Panels(t)
	s := newV3Scheduler(f, newFixtureStats())
	_ = f.setup.Save(GuildSetup{GuildID: "g1", LeaderboardsChannelID: "legacy-chan", LeaderboardMessageID: "legacy-board"})
	f.api.seed("legacy-chan", "legacy-board")
	f.resolver.set(f.guild, 1, routeKeyAutoLeaderboard, "route-chan")
	f.api.sendErr["route-chan"] = p21UnknownChannel()

	_ = s.RefreshOnce(context.Background())
	_ = s.RefreshOnce(context.Background())

	if f.api.liveIn("route-chan") != 0 {
		t.Fatalf("nothing can be posted to the deleted channel, live=%v", f.api.live())
	}
	if f.api.liveIn("legacy-chan") != 1 {
		t.Fatalf("the legacy board must stay while the routed one does not exist, live=%v", f.api.live())
	}
	if got, _ := f.setup.Get("g1"); got == nil || got.LeaderboardMessageID != "legacy-board" {
		t.Fatalf("the legacy board id must stay recorded: %+v", got)
	}
}

// What one refused call says about the channel, as finely as Discord's error allows. A reason
// never widens: an unrecognised error stays UNKNOWN, and a transient one is never a fault.
func TestP21ChannelFaultReasonIsAsFineAsTheErrorAllows(t *testing.T) {
	rest := func(status, code int) error {
		e := &discordgo.RESTError{Response: &http.Response{StatusCode: status}}
		if code != 0 {
			e.Message = &discordgo.APIErrorMessage{Code: code}
		}
		return e
	}
	for _, tc := range []struct {
		name          string
		err           error
		reason, class string
	}{
		{"deleted or never existed", rest(404, 10003), ChannelReasonNotFound, CounterFaultUnknownChannel},
		{"bot not in the server", rest(404, 10004), ChannelReasonGuildNotFound, CounterFaultUnknownChannel},
		{"404 that names nothing", rest(404, 0), ChannelReasonNotFoundUnspecified, CounterFaultUnknownChannel},
		{"cannot see the channel", rest(403, 50001), ChannelReasonMissingAccess, CounterFaultMissingPermissions},
		{"lacks send or embed", rest(403, 50013), ChannelReasonMissingPermission, CounterFaultMissingPermissions},
		{"voice channel", rest(403, 50008), ChannelReasonWrongType, CounterFaultMissingPermissions},
		{"wrong channel type", rest(400, 50024), ChannelReasonWrongType, ""},
		{"403 that names nothing", rest(403, 0), ChannelReasonForbiddenUnspecified, CounterFaultMissingPermissions},
		{"429 response", rest(429, 0), ChannelReasonRateLimited, ""},
		{"rate limit error", &discordgo.RateLimitError{RateLimit: &discordgo.RateLimit{TooManyRequests: &discordgo.TooManyRequests{RetryAfter: time.Second}}}, ChannelReasonRateLimited, ""},
		{"500", rest(500, 0), ChannelReasonTransient, ""},
		{"timeout", context.DeadlineExceeded, ChannelReasonTransient, ""},
		{"network", d06Timeout{}, ChannelReasonTransient, ""},
		{"other 4xx", rest(400, 50035), ChannelReasonUnknown, ""},
		{"not a Discord error", errors.New("boom"), ChannelReasonUnknown, ""},
	} {
		if got := ChannelFaultReason(tc.err); got != tc.reason {
			t.Errorf("%s: reason %q, want %q", tc.name, got, tc.reason)
		}
		if got := permanentCounterFault(tc.err); got != tc.class {
			t.Errorf("%s: standing fault class %q, want %q (unchanged by Phase 2.1)", tc.name, got, tc.class)
		}
		if ChannelReasonTransientKind(tc.reason) && permanentCounterFault(tc.err) != "" {
			t.Errorf("%s: a transient reason can never be a standing fault", tc.name)
		}
	}
	if ChannelFaultReason(nil) != "" {
		t.Fatal("no error, no reason")
	}
}

// The production case end to end at the panel layer: seven panels of one guild on six deleted
// channels (two panels share one). One alert per panel, one summary line, two-step probes every
// ten minutes and nothing posted anywhere; a restart finds the same faults again without a
// second message; and each fault names its route, reason, last attempt and next retry.
func TestP21SevenPanelsOnDeletedChannelsAreDiagnosedNotDuplicated(t *testing.T) {
	lines := captureLogs(t)
	f, clock := newP21Panels(t)
	var summary func()
	f.panels.after = func(_ time.Duration, fn func()) { summary = fn }
	reported := make(chan string, 32)
	f.panels.SetFaultHandler(func(_ int64, routeKey, _, class string) { reported <- routeKey + "/" + class })
	ctx := context.Background()
	routes := map[string]string{
		"BOUNTY": "c1", "HEATMAPS": "c2", "SERVER_STATUS": "c3", "SERVER_RANKS:30": "c4",
		"AUTO_LEADERBOARD": "c5", "LINK_GAMERTAG": "c6", "STATS_LEADERBOARDS": "c6", // two panels share c6
	}
	content := PanelContent{Embed: &discordgo.MessageEmbed{Title: "Panel"}}
	// Every panel was placed while its channel existed.
	for key, ch := range routes {
		if res, err := f.panels.Sync(ctx, f.guild, key, []string{ch}, content, true, true); err != nil || res.Created != 1 {
			t.Fatalf("%s: %+v %v", key, res, err)
		}
	}
	if f.api.liveIn("c6") != 2 {
		t.Fatalf("two panels may share one channel, live=%v", f.api.live())
	}
	sendsBefore := f.api.sendCount()
	// The owner deletes all six channels.
	for key, ch := range routes {
		f.api.editErr[ch+"/"+f.store.messageFor(f.guild, key, ch)] = p21UnknownChannel()
		f.api.sendErr[ch] = p21UnknownChannel()
	}
	syncAll := func(p *RoutePanels) (faulted int) {
		for key, ch := range routes {
			res, err := p.Sync(ctx, f.guild, key, []string{ch}, content, true, true)
			if err != nil || res.Created != 0 || res.Errors != 0 {
				t.Fatalf("%s: a deleted channel is a fault, not an error or a new panel: %+v %v", key, res, err)
			}
			faulted += res.Faulted
		}
		return faulted
	}
	for i := 0; i < 5; i++ { // repeated reconciliation inside the retry time
		if n := syncAll(f.panels); n != 7 {
			t.Fatalf("pass %d: every panel reports its channel as faulted, got %d", i, n)
		}
	}
	if f.api.sendCount() != sendsBefore {
		t.Fatalf("nothing is posted anywhere: sends %d -> %d", sendsBefore, f.api.sendCount())
	}
	// The handler runs on its own goroutine: wait for the seven reports.
	for deadline := time.Now().Add(5 * time.Second); len(reported) < 7 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if len(reported) != 7 {
		t.Fatalf("one report per panel, got %d", len(reported))
	}
	summary()
	if got := lines("route_panel_channel_fault "); len(got) != 1 {
		t.Fatalf("one summary line for the guild, got %d", len(got))
	}
	faults := f.panels.Faults()
	if len(faults) != 7 {
		t.Fatalf("seven standing faults, got %+v", faults)
	}
	channels := map[string]bool{}
	for _, pf := range faults {
		channels[pf.ChannelID] = true
		if pf.GuildRowID != f.guild || pf.Class != CounterFaultUnknownChannel || pf.Reason != ChannelReasonNotFound || routes[pf.RouteKey] != pf.ChannelID {
			t.Fatalf("fault scoped to its guild, route and channel with its reason: %+v", pf)
		}
		if !pf.LastTried.Equal(clock.at) || !pf.NextRetry.Equal(clock.at.Add(routePanelFaultRetry)) || pf.Attempts != 1 {
			t.Fatalf("last attempt and next retry are stated: %+v", pf)
		}
	}
	if len(channels) != 6 {
		t.Fatalf("six distinct channels, got %d", len(channels))
	}

	// Ten minutes later each panel is probed once more and reported no second time.
	clock.at = clock.at.Add(routePanelFaultRetry + time.Second)
	syncAll(f.panels)
	syncAll(f.panels)
	for _, pf := range f.panels.Faults() {
		if pf.Attempts != 2 || !pf.LastTried.Equal(clock.at) {
			t.Fatalf("one probe per retry time: %+v", pf)
		}
	}
	time.Sleep(20 * time.Millisecond) // a second report would arrive on its own goroutine
	if len(reported) != 7 {
		t.Fatalf("a probe that fails the same way is not reported again, got %d", len(reported))
	}

	// Restart: fault state is in memory, so the new process finds the faults again. It posts
	// nothing and keeps every recorded id.
	restarted := NewRoutePanels(f.api, f.store)
	restarted.now, restarted.after = clock.now, func(time.Duration, func()) {}
	if n := syncAll(restarted); n != 7 || len(restarted.Faults()) != 7 {
		t.Fatalf("after a restart the same seven faults stand, got %d", n)
	}
	if f.api.sendCount() != sendsBefore || f.store.count(f.guild, "BOUNTY") != 1 {
		t.Fatalf("a restart posts nothing and keeps the records: sends=%d", f.api.sendCount())
	}
}

// A confirmed repair asks for an immediate retry. Only that guild's route is retried; the fault
// is not cleared by the request, only by the Discord call that succeeds.
func TestP21RetryNowTriesOnlyTheNamedRouteAndClearsNothingItself(t *testing.T) {
	f, _ := newP21Panels(t)
	ctx := context.Background()
	content := PanelContent{Embed: &discordgo.MessageEmbed{Title: "Panel"}}
	for _, ch := range []string{"chan-a", "chan-b", "chan-ranks"} {
		f.api.sendErr[ch] = p21MissingPermission()
	}
	sync := func(guild int64, key, ch string) PanelSyncResult {
		res, err := f.panels.Sync(ctx, guild, key, []string{ch}, content, true, true)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	sync(f.guild, "BOUNTY", "chan-a")
	sync(f.guild, "HEATMAPS", "chan-b")
	sync(f.guild, "SERVER_RANKS:30", "chan-ranks")
	sync(99, "BOUNTY", "chan-a") // another guild's fault on the same key
	if n := f.panels.RetryNow(f.guild, "BOUNTY"); n != 1 {
		t.Fatalf("one faulted channel of this guild's BOUNTY route, got %d", n)
	}
	if len(f.panels.Faults()) != 4 {
		t.Fatalf("asking for a retry clears nothing: %+v", f.panels.Faults())
	}
	// Still refused: the fault stands, with one more attempt, and waits again.
	if res := sync(f.guild, "BOUNTY", "chan-a"); res.Faulted != 1 {
		t.Fatalf("the retry was made and refused: %+v", res)
	}
	for _, pf := range f.panels.Faults() {
		want := 1
		if pf.GuildRowID == f.guild && pf.RouteKey == "BOUNTY" {
			want = 2
		}
		if pf.Attempts != want {
			t.Fatalf("only the named route was retried: %+v", pf)
		}
	}
	// Permission restored, second confirmed repair: the panel goes up once and the fault ends.
	delete(f.api.sendErr, "chan-a")
	f.panels.RetryNow(f.guild, "BOUNTY")
	if res := sync(f.guild, "BOUNTY", "chan-a"); res.Created != 1 || res.Faulted != 0 {
		t.Fatalf("the repaired channel gets its panel: %+v", res)
	}
	if res := sync(f.guild, "BOUNTY", "chan-a"); res.Created != 0 || f.api.liveIn("chan-a") != 1 {
		t.Fatalf("a duplicate confirmation or a repeated sync never posts a second panel: %+v live=%v", res, f.api.live())
	}
	if f.panels.HasFault(f.guild, "BOUNTY", "chan-a") || !f.panels.HasFault(99, "BOUNTY", "chan-a") {
		t.Fatal("another guild's fault on the same channel id is its own")
	}
	// A route key also names its per-server panels.
	if n := f.panels.RetryNow(f.guild, "SERVER_RANKS"); n != 1 {
		t.Fatalf("SERVER_RANKS matches SERVER_RANKS:30, got %d", n)
	}
}

// A rate limit on the retry of a faulted channel: nothing is posted, the fault stands, and the
// channel is not hammered on every sync while Discord is asking the bot to wait.
func TestP21RateLimitedProbeKeepsTheFaultAndItsSlowRetry(t *testing.T) {
	f, clock := newP21Panels(t)
	ctx := context.Background()
	content := PanelContent{Embed: &discordgo.MessageEmbed{Title: "Panel"}}
	f.api.sendErr["chan-a"] = p21MissingPermission()
	api := &d06API{fakeDiscord: f.api}
	f.panels = NewRoutePanels(api, f.store)
	f.panels.now, f.panels.after = clock.now, func(time.Duration, func()) {}
	sync := func() PanelSyncResult {
		res, _ := f.panels.Sync(ctx, f.guild, "BOUNTY", []string{"chan-a"}, content, true, true)
		return res
	}
	sync()
	f.api.sendErr["chan-a"] = &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusTooManyRequests}}
	clock.at = clock.at.Add(routePanelFaultRetry + time.Second)
	for i := 0; i < 4; i++ {
		if res := sync(); res.Created != 0 || res.Faulted != 1 {
			t.Fatalf("pass %d: %+v", i, res)
		}
	}
	if _, posts := api.attempts(); posts != 2 {
		t.Fatalf("one refused post, one rate-limited probe, then the channel waits: %d posts", posts)
	}
	if f.api.liveIn("chan-a") != 0 || len(f.panels.Faults()) != 1 {
		t.Fatalf("live=%v faults=%+v", f.api.live(), f.panels.Faults())
	}
}

// The admin alerts channel keeps its own fault: what it is, since when, when it is tried next
// and how many alerts were held back, never which alerts. A confirmed repair lets the next
// alert through as the probe.
func TestP21AdminAlertChannelFaultIsReadableAndRetryable(t *testing.T) {
	sender := &countingAlertSender{attempts: map[string]int{}, fail: map[string]error{"chan-alerts": p21UnknownChannel()}}
	resolver := newKeyedResolver()
	resolver.set(7, 1, routeKeyAdminAlerts, "chan-alerts")
	clock := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	p := NewAdminAlertPublisher(sender, resolver)
	p.now = func() time.Time { return clock }
	alert := func() {
		p.Publish(AdminAlert{GuildRowID: 7, ServerID: 1, Kind: AlertKindChannelAccess, Severity: AlertCritical, Headline: "Channel missing", Detail: "private text"})
		drain(p)
	}
	if _, ok := p.ChannelFault("chan-alerts"); ok {
		t.Fatal("nothing was sent yet, so nothing is known")
	}
	alert()
	alert()
	alert()
	fault, ok := p.ChannelFault("chan-alerts")
	if !ok || fault.Class != CounterFaultUnknownChannel || fault.Reason != ChannelReasonNotFound || fault.Skipped != 2 ||
		!fault.Since.Equal(clock) || !fault.NextRetry.Equal(clock.Add(adminAlertChannelRetry)) {
		t.Fatalf("fault = %+v ok=%v", fault, ok)
	}
	if !p.RetryNow("chan-alerts") || p.RetryNow("chan-other") {
		t.Fatal("only a faulted channel can be retried")
	}
	alert()
	alert()
	if sender.attempts["chan-alerts"] != 2 {
		t.Fatalf("one probe after the confirmed repair, then the wait again: %d attempts", sender.attempts["chan-alerts"])
	}
	delete(sender.fail, "chan-alerts")
	p.RetryNow("chan-alerts")
	alert()
	if _, ok := p.ChannelFault("chan-alerts"); ok || sender.attempts["chan-alerts"] != 3 {
		t.Fatalf("a send that succeeds ends the fault: attempts=%d", sender.attempts["chan-alerts"])
	}
}
