package app

import (
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/routing"
)

// Production hardening phase 2, section 4: a route is the server's own. A server with no legacy
// channel (every server outside the bound guild) posts through its KILLFEED route only, and
// each state of that route - absent, assigned, moved by another process, removed or switched
// off, pointing into another Discord server - is that server's alone, whatever its neighbour
// in the same guild and process is doing. The states a failing Discord channel gives (deleted,
// forbidden, rate limited, timed out, restored) are TestPH01DestinationStatesOfAnActiveRoute
// and TestPH01SharedDestinationFaultIsNotClearedByTheOtherServer in internal/discord.
func TestP2RouteStatesBelongToTheirServer(t *testing.T) {
	const ttl = 300 * time.Millisecond
	w := newP2WorldTTL(t, ttl)
	const guildRow = 79
	serverA, serverB := p2ServerID(), p2ServerID()
	w.routes.set(serverB, routing.RouteKillfeed, "kills-b")
	a := w.server(serverA, guildRow, discord.FeedModeImmediate)
	b := w.server(serverB, guildRow, discord.FeedModeImmediate)

	n := 0
	kill := func(s *p2Server) {
		n++
		s.src.grow(p2Kill(time.Now().Add(-time.Second), "Victim"+string(rune('A'+n)), "Killer"+string(rune('A'+n))))
		s.poll(t)
		want := n
		p2Wait(t, "the kill to be stored", func() bool { kills, _ := w.store.totals(); return kills == want })
	}
	posted := func(channel string) int { return len(w.api.in(channel)) }
	record := func(s *p2Server) discord.RouteDelivery {
		for _, r := range discord.Deliveries.SnapshotServer(s.id) {
			if r.Route == "KILLFEED" {
				return r
			}
		}
		return discord.RouteDelivery{}
	}

	// Absent. The kill is stored, counted as unrouted, and posted nowhere: not in the
	// neighbour's channel and not in any fallback.
	kill(a)
	p2Wait(t, "the unrouted card to be counted", func() bool { return record(a).Unrouted == 1 })
	kill(b)
	p2Wait(t, "server B's card", func() bool { return posted("kills-b") == 1 })
	sa := w.status(a, time.Now())
	if d := ph01Dest(t, sa, "KILLFEED"); d.State != discord.DestinationNoRoute || d.Fix == nil || *d.Fix != destinationFixAssign || d.ChannelID != nil {
		t.Fatalf("absent route, after the neighbour posted: %+v", d)
	}
	if k := sa.Discord.Killfeed; k.Unrouted != 1 || k.Accepted != 0 || k.Sent != 0 || *k.Holdup != holdupRouteUnavailable {
		t.Fatalf("absent route delivery block: %+v holdup %s", k, *k.Holdup)
	}
	if got := posted("kills-a") + posted("kills-a2") + posted("kills-b"); got != 1 {
		t.Fatalf("%d card(s) posted while server A had no route, want only server B's", got)
	}

	// Assigned in this process (the route API invalidates the cache). The next kill is posted
	// in the new channel; the card that had no route is not posted late.
	w.routes.set(serverA, routing.RouteKillfeed, "kills-a")
	w.resolve.InvalidateAll()
	kill(a)
	p2Wait(t, "server A's card in its new channel", func() bool { return posted("kills-a") == 1 })
	// The message exists on Discord a moment before the feed has confirmed it: the state is read
	// once the confirmation is counted, not in between.
	p2Wait(t, "server A's card to be confirmed", func() bool { return record(a).State() == "OK" })
	if d := ph01Dest(t, w.status(a, time.Now()), "KILLFEED"); d.State != discord.DestinationOK || *d.ChannelID != "kills-a" || *d.Source != discord.DestinationRoute {
		t.Fatalf("assigned route: %+v", d)
	}

	// Moved by another process (no invalidation here). The old channel may be used for at most
	// the cache lifetime; after it the new channel is. Never the neighbour's.
	w.routes.set(serverA, routing.RouteKillfeed, "kills-a2")
	kill(a)
	p2Wait(t, "the card posted while the cached route may be stale", func() bool { return posted("kills-a")+posted("kills-a2") == 2 })
	time.Sleep(ttl + 50*time.Millisecond)
	before := posted("kills-a")
	kill(a)
	p2Wait(t, "the card in the moved channel", func() bool { return posted("kills-a")+posted("kills-a2") == 3 })
	p2Wait(t, "the moved card to be confirmed in its channel", func() bool { r := record(a); return r.State() == "OK" && r.ChannelID == "kills-a2" })
	if posted("kills-a") != before {
		t.Fatalf("a card went to the old channel after the route cache had expired (%d there, was %d)", posted("kills-a"), before)
	}
	if d := ph01Dest(t, w.status(a, time.Now()), "KILLFEED"); d.State != discord.DestinationOK || *d.ChannelID != "kills-a2" {
		t.Fatalf("moved route: %+v", d)
	}

	// The channel is in another Discord server (the bot's own memory says so): never a valid
	// destination, whatever was posted there.
	w.channelGuild = func(channelID string) (string, bool) {
		if channelID == "kills-a2" {
			return "another-guild", true
		}
		return "", false
	}
	if d := ph01Dest(t, w.status(a, time.Now()), "KILLFEED"); d.State != destinationWrongGuild || d.Fix == nil || *d.Fix != destinationFixAssign {
		t.Fatalf("route into another Discord server: %+v", d)
	}
	if d := ph01Dest(t, w.status(b, time.Now()), "KILLFEED"); d.State != discord.DestinationOK {
		t.Fatalf("server B beside a wrong-guild neighbour: %+v", d)
	}
	w.channelGuild = nil

	// Removed or switched off (a route the plan no longer includes resolves like no route).
	// Stored, unrouted, and again nothing is posted anywhere for server A.
	w.routes.set(serverA, routing.RouteKillfeed, "")
	w.resolve.InvalidateAll()
	total := len(w.api.in("kills-a")) + len(w.api.in("kills-a2")) + len(w.api.in("kills-b"))
	kill(a)
	p2Wait(t, "the second unrouted card to be counted", func() bool { return record(a).Unrouted == 2 })
	kill(b)
	p2Wait(t, "server B's second card", func() bool { return posted("kills-b") == 2 })
	if d := ph01Dest(t, w.status(a, time.Now()), "KILLFEED"); d.State != discord.DestinationNoRoute {
		t.Fatalf("removed route, after the neighbour posted again: %+v", d)
	}
	if got := len(w.api.in("kills-a")) + len(w.api.in("kills-a2")) + len(w.api.in("kills-b")); got != total+1 {
		t.Fatalf("%d card(s) posted after the route was removed, want only server B's one", got-total)
	}
	if d := ph01Dest(t, w.status(b, time.Now()), "KILLFEED"); d.State != discord.DestinationOK || w.status(b, time.Now()).Discord.Killfeed.Unrouted != 0 {
		t.Fatalf("server B carries server A's unrouted cards: %+v", d)
	}

	// Every kill was stored and scored once, whatever its route did: 5 of A and 2 of B.
	p2Wait(t, "every kill to be scored", func() bool { kills, points := w.store.totals(); return kills == 7 && points == 7 })
}
