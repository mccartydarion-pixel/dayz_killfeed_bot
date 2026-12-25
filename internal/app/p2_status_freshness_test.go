package app

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/nitrado"
)

// Production hardening phase 2, section 4: what a status answer says about time and about whose
// evidence it carries.

// A status answer states when it was made. Without that a reader has only the times inside it
// (the last provider read, the newest event), and a page that was refreshed a minute ago cannot
// be told from one that shows an answer cached an hour ago.
func TestP2RuntimeStatusStatesWhenItWasObserved(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 5, 0, time.UTC)
	raw, err := json.Marshal((&App{}).runtimeStatusBase("guild-fixture", now))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if string(got["observedAt"]) != `"2026-12-25T12:00:05Z"` {
		t.Fatalf("observedAt = %s, want the time the answer was made; response %s", got["observedAt"], raw)
	}
	// An answer built without it (an older build, or a fixture) carries no key at all: unknown,
	// never a zero time.
	older, err := json.Marshal(RuntimeStatusResponse{OK: true, GuildID: "guild-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	var without map[string]json.RawMessage
	if err := json.Unmarshal(older, &without); err != nil {
		t.Fatal(err)
	}
	if _, has := without["observedAt"]; has {
		t.Fatalf("an answer without an observation time must not carry the key: %s", older)
	}
}

// The voice counter belongs to one server of the guild. Its last successful rename is that
// server's Discord delivery and nobody else's: a server that has posted nothing must not show
// a delivery time borrowed from the counter of its neighbour.
func TestP2RuntimeHealthAnotherServersCounterIsNotThisServersDelivery(t *testing.T) {
	renamed := time.Date(2026, 12, 25, 11, 59, 0, 0, time.UTC)
	in := healthyInputs()
	in.Counter = discord.CounterHealth{ChannelID: "vc", State: "OK", LastSuccessAt: renamed, LastPublished: 7, LastName: "Online: 7/18"}

	in.CounterOwned = false
	other := evaluateRuntimeHealth(in)
	if other.LastDiscordDeliveryAt != nil {
		t.Fatalf("a server that does not drive the counter and has no delivery record reports a Discord delivery at %s", *other.LastDiscordDeliveryAt)
	}

	in.CounterOwned = true
	owner := evaluateRuntimeHealth(in)
	if owner.LastDiscordDeliveryAt == nil || *owner.LastDiscordDeliveryAt != "2026-12-25T11:59:00Z" {
		t.Fatalf("the counter's own server must keep its rename as a delivery, got %v", owner.LastDiscordDeliveryAt)
	}

	// A delivery of its own is reported whoever drives the counter.
	posted := renamed.Add(-10 * time.Minute)
	in.CounterOwned = false
	in.Deliveries = []discord.RouteDelivery{{Route: "KILLFEED", ServerID: 9, Delivered: 1, LastSuccessAt: posted}}
	if got := evaluateRuntimeHealth(in); got.LastDiscordDeliveryAt == nil || *got.LastDiscordDeliveryAt != "2026-12-25T11:49:00Z" {
		t.Fatalf("the server's own delivery time = %v, want its own card's", got.LastDiscordDeliveryAt)
	}
}

// A -> B -> A. The voice counter shows one server at a time. Once it has moved on to another
// server nobody reads the first one's provider count any more, and the last number read for it
// must stop being reported as that server's current count: after the age the owner's server
// status already applies, the count is unknown until someone reads it again.
func TestP2CounterCountOfAServerNoLongerReadIsNotItsCurrentCount(t *testing.T) {
	h := newCounterHarness("")
	const serverA, serverB = 42, 43
	h.live.set(started(5), nil)
	h.eval(t)
	if n, known := h.app.knownPresenceCount(serverA); !known || n != 5 {
		t.Fatalf("server A while the counter shows it: %d known=%v, want 5", n, known)
	}

	// A -> B.
	liveB := &fakeLive{}
	liveB.set(nitrado.GameserverLive{ServiceID: 777, Status: "started", Slots: 18, PlayerCurrent: intp(2), PlayerMax: 18}, nil)
	h.app.registerCounterSource(serverB, counterSource{serviceID: "777", live: liveB, engine: killfeed.NewEngine(nil, "777", killfeed.NewADMParser())})
	h.app.counterOwnerMu.Lock()
	h.app.publicCounterServerID = serverB
	h.app.counterOwnerMu.Unlock()
	h.eval(t)
	if n, known := h.app.knownPresenceCount(serverB); !known || n != 2 {
		t.Fatalf("server B after the switch: %d known=%v, want 2", n, known)
	}
	// Server A's count was read seconds ago: still its count, and never server B's.
	if n, known := h.app.knownPresenceCount(serverA); !known || n != 5 {
		t.Fatalf("server A right after the switch: %d known=%v, want its own 5", n, known)
	}

	// Time passes and nobody reads server A.
	l := h.app.counterLoop()
	l.mu.Lock()
	st := l.serverStatus[serverA]
	st.EvaluatedAt = time.Now().Add(-onlineCounterStatusFresh - time.Second)
	l.serverStatus[serverA] = st
	l.mu.Unlock()
	if n, known := h.app.knownPresenceCount(serverA); known {
		t.Fatalf("server A, not read for over %v, still reports %d as its current count", onlineCounterStatusFresh, n)
	}
	in := healthInputs{Binding: "BOUND", WorkerFound: true, Pipeline: healthyInputs().Pipeline, Now: time.Now()}
	if st, ok := h.app.freshOnlineCounterStatusFor(serverA, time.Now()); ok {
		in.CounterStatus = &st
	}
	if got := evaluateRuntimeHealth(in); got.PlayersOnline != nil || got.PlayersSource != counterSourceUnknown {
		t.Fatalf("server A's health shows %d from %s; want unknown", *got.PlayersOnline, got.PlayersSource)
	}
	if n, known := h.app.knownPresenceCount(serverB); !known || n != 2 {
		t.Fatalf("server B lost its count: %d known=%v", n, known)
	}

	// B -> A: read again, current again, and it is server A's own number.
	h.app.counterOwnerMu.Lock()
	h.app.publicCounterServerID = serverA
	h.app.counterOwnerMu.Unlock()
	h.live.set(started(1), nil)
	h.eval(t)
	if n, known := h.app.knownPresenceCount(serverA); !known || n != 1 {
		t.Fatalf("server A after the counter came back: %d known=%v, want 1", n, known)
	}
}

// A replaced worker. While the worker a restart replaced is still finishing (its feed has not
// returned yet), the server's status must read the feed of the worker that now owns the server:
// the old feed's waiting cards are not what the server is waiting on.
func TestP2ReplacedWorkersFeedIsNotTheServersLiveReading(t *testing.T) {
	a := &App{}
	const serverID = 4260001
	start := func(pending int) (*discord.RotatingFeed, func()) {
		feed := discord.NewRotatingFeed(&ph03Discord{}, nil, "", func(*discord.GuildSetup) string { return "chan" }, time.Hour, 50)
		feed.SetRouteChannelResolver(func() string { return "chan" })
		feed.SetDeliveryScope(discord.Deliveries.Activate(serverID))
		ctx, cancel := context.WithCancel(context.Background())
		go feed.Run(ctx)
		for i := 0; i < pending; i++ {
			feed.Enqueue(&discordgo.MessageEmbed{Title: "card"})
		}
		a.addRotatingFeed(feed)
		return feed, func() { cancel(); feed.WaitDone(); a.removeRotatingFeeds(feed) }
	}
	_, stopOld := start(3) // the replaced worker: three cards still waiting for its cycle
	defer stopOld()
	_, stopNew := start(1) // the worker that owns the server now
	defer stopNew()

	h := a.feedHealthFor(serverID, killfeedDeliveryRoute)
	if h == nil {
		t.Fatal("no live reading for a server with a running feed")
	}
	if h.Pending != 1 {
		t.Fatalf("the status reads %d waiting card(s): the replaced worker's feed, not the current one's (1)", h.Pending)
	}
	// Another server's feed is never read for this one.
	if other := a.feedHealthFor(serverID+1, killfeedDeliveryRoute); other != nil {
		t.Fatalf("a server without a feed got a reading: %+v", other)
	}
}

// The owner's server status keeps four clocks apart: when the page was refreshed (checkedAt),
// when the provider was last read (lastLogCheckAt), when the log last grew (lastLogLineAt) and
// the newest event (lastKillAt) with its card (lastKillPostedAt). A refresh never moves the
// other three, and a missing reading is null - never a zero, never a neighbour's.
func TestP2ServerStatusKeepsTheRefreshApartFromTheReadAndTheNewestEvent(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	str := func(p *string) string {
		if p == nil {
			return "null"
		}
		return *p
	}
	type want struct {
		feed, holdup, dest      string
		online                  string // "null" or the number
		freshness               string
		logCheck, logLine, kill string
		posted                  string
		problems                int
	}
	killAt, postedAt := base.Add(-11*time.Hour), base.Add(-11*time.Hour+40*time.Second)
	cases := map[string]struct {
		mutate func(in *serverStatusInputs)
		want   want
	}{
		// Nobody is playing: zero is a verified zero, the newest card is hours old, nothing is wrong.
		"healthy empty server": {func(in *serverStatusInputs) {
			in.Runtime.SourceState, in.Watch.Sample.SourceState = killfeed.ADMQuiet, killfeed.ADMQuiet
			in.Watch.Sample.PlayersOnline, in.Watch.Sample.PlayersTrusted, in.Watch.Sample.PlayersObservedAt = 0, true, base.Add(-30*time.Second)
			in.Watch.PlayersOnlineFor = 0
			in.Watch.Sample.LastLogLineAt = base.Add(-3 * time.Hour)
		}, want{feed: "QUIET", holdup: holdupConfirmed, dest: discord.DestinationOK, online: "0", freshness: playersFresh,
			logCheck: "2026-12-25T11:59:40Z", logLine: "2026-12-25T09:00:00Z", kill: "2026-12-25T01:00:00Z", posted: "2026-12-25T01:00:40Z"}},
		// The log stopped growing while players are on: the read is recent, the line is not.
		"stale logs": {func(in *serverStatusInputs) {
			in.Runtime.SourceState, in.Watch.Sample.SourceState = killfeed.ADMSourceLagging, killfeed.ADMSourceLagging
			in.Watch.Sample.PlayersTrusted = true
			in.Watch.Sample.LastLogLineAt = base.Add(-50 * time.Minute)
			in.Watch.LogSilentFor, in.Watch.SourceBadFor = 50*time.Minute, 50*time.Minute
		}, want{feed: "DEGRADED", holdup: holdupDelayedInput, dest: discord.DestinationOK, online: "7", freshness: playersFresh,
			logCheck: "2026-12-25T11:59:40Z", logLine: "2026-12-25T11:10:00Z", kill: "2026-12-25T01:00:00Z", posted: "2026-12-25T01:00:40Z"}},
		// The provider does not answer: the last successful read is old and says so; the count
		// is the last one known, marked stale, not a current number and not zero.
		"slow source": {func(in *serverStatusInputs) {
			in.Runtime.SourceState, in.Watch.Sample.SourceState = killfeed.ADMTransportError, killfeed.ADMTransportError
			in.Runtime.ErrorClass = "timeout"
			in.Watch.Sample.LastLogCheckAt = base.Add(-9 * time.Minute)
			in.Watch.Sample.PlayersKnown, in.Watch.Sample.PlayersOnline = false, 0
			in.Watch.Sample.HasLastKnown, in.Watch.Sample.LastKnownOnline = true, 6
			in.Watch.SourceBadFor = 9 * time.Minute
		}, want{feed: "DEGRADED", holdup: holdupDelayedInput, dest: discord.DestinationOK, online: "null", freshness: playersStale,
			logCheck: "2026-12-25T11:51:00Z", logLine: "2026-12-25T11:59:00Z", kill: "2026-12-25T01:00:00Z", posted: "2026-12-25T01:00:40Z"}},
		// The bot lost Send Messages in the channel: kills are read and saved, the card is not
		// posted, and the last posted time stays where it was.
		"missing permission": {func(in *serverStatusInputs) {
			in.Watch.Sample.PlayersTrusted = true
			d := &in.Deliveries[0]
			d.Failed, d.ConsecutiveFailures, d.LastFailureAt = 2, 2, base.Add(-time.Minute)
			d.LastErrorClass, d.LastFaultKind = discord.DeliveryConfigFault, discord.FaultMissingAccess
		}, want{feed: "DEGRADED", holdup: holdupRouteUnavailable, dest: discord.DestinationMissingPermission, online: "7", freshness: playersFresh,
			logCheck: "2026-12-25T11:59:40Z", logLine: "2026-12-25T11:59:00Z", kill: "2026-12-25T01:00:00Z", posted: "2026-12-25T01:00:40Z", problems: 1}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			build := func(now time.Time) serverStatusResponse {
				in := ph01Inputs(base, discord.RouteDelivery{Route: "KILLFEED", ServerID: 9, ChannelID: "111", Delivered: 4, Queued: 4, Sent: 4, LastSuccessAt: postedAt,
					Destination: discord.DestinationRoute, DestinationChannelID: "111", DestinationAt: base.Add(-time.Minute), Since: base.Add(-12 * time.Hour), RunSince: base.Add(-12 * time.Hour)})
				in.Fact.LastKillAt = &killAt
				in.Feeds = map[string]*discord.FeedHealth{"KILLFEED": {Route: "KILLFEED", ServerID: 9, Mode: discord.FeedModeRotating, Interval: 10 * time.Minute, Journal: discord.FeedJournalOK, ObservedAt: base}}
				tc.mutate(&in)
				in.Now = now
				return buildServerStatus(in)
			}
			out := build(base)
			online := "null"
			if out.Players.Online != nil {
				online = fmt.Sprint(*out.Players.Online)
			}
			got := want{feed: out.Feed.State, holdup: str(out.Discord.Killfeed.Holdup), dest: ph01Dest(t, out, "KILLFEED").State, online: online, freshness: out.Players.Freshness,
				logCheck: str(out.LastLogCheckAt), logLine: str(out.LastLogLineAt), kill: str(out.LastKillAt), posted: str(out.LastKillPostedAt), problems: len(out.Discord.Problems)}
			if got != tc.want {
				t.Fatalf("\n got %+v\nwant %+v", got, tc.want)
			}
			if out.CheckedAt != "2026-12-25T12:00:00Z" {
				t.Fatalf("checkedAt = %s", out.CheckedAt)
			}
			// The page is refreshed a minute later and nothing happened in between: only the
			// refresh time moves.
			later := build(base.Add(time.Minute))
			if later.CheckedAt != "2026-12-25T12:01:00Z" {
				t.Fatalf("checkedAt after the refresh = %s", later.CheckedAt)
			}
			if str(later.LastLogCheckAt) != got.logCheck || str(later.LastLogLineAt) != got.logLine || str(later.LastKillAt) != got.kill || str(later.LastKillPostedAt) != got.posted {
				t.Fatalf("a refresh moved an evidence time: read %s line %s kill %s posted %s", str(later.LastLogCheckAt), str(later.LastLogLineAt), str(later.LastKillAt), str(later.LastKillPostedAt))
			}
		})
	}
}
