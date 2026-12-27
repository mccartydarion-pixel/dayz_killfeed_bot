package discord

// Production hardening PH01: a feed's destination is validated from the evidence its own work
// leaves, per server, and never changed. These tests run the real feed and persistence queue on
// the hardening world (hardening_world_test.go) with a fake Discord; nothing is sent anywhere.

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// hwSeparate is the world with A and B on separate channels (the default fixture shares one).
func hwSeparate() (a, b hwServer) {
	a, b = hwA, hwB
	a.Channel, b.Channel = "chan-one-a", "chan-one-b"
	return a, b
}

func hwHealth(t *testing.T, s hwServer) (RouteDelivery, string) {
	t.Helper()
	r, ok := serverRoute(t, s.ID, "KILLFEED")
	if !ok {
		return r, "NO_RECORD"
	}
	return r, r.DestinationHealth()
}

// awaitRecordedOK waits for the health of s to be OK. A card is in the channel, and gone from the
// feed's queue, a moment before its delivery is recorded; the health reads the record.
func awaitRecordedOK(t *testing.T, s hwServer) {
	t.Helper()
	b09Await(t, "the delivery of "+s.Name+" to be recorded", func() bool { _, got := hwHealth(t, s); return got == DestinationOK })
}

// scriptByServer answers a send by the server its first card belongs to.
func scriptByServer(verdicts map[string]b09Verdict) func(int, string, []string) b09Verdict {
	return func(_ int, _ string, titles []string) b09Verdict {
		if len(titles) == 0 {
			return b09Verdict{}
		}
		return verdicts[strings.SplitN(titles[0], "-", 2)[0]]
	}
}

func TestPH01FaultKindSeparatesDeletedChannelFromMissingPermission(t *testing.T) {
	cases := []struct {
		name string
		err  error
		kind string
	}{
		{"403 missing permission", restErr(403, discordCodeMissingPermission, ""), FaultMissingAccess},
		{"403 missing access", restErr(403, discordCodeMissingAccess, ""), FaultMissingAccess},
		{"403 without a code", restErr(403, 0, ""), FaultMissingAccess},
		{"404 unknown channel", restErr(404, discordCodeUnknownChannel, ""), FaultUnknownChannel},
		{"404 without a code", restErr(404, 0, ""), FaultUnknownChannel},
		{"unknown guild", restErr(404, discordCodeUnknownGuild, ""), FaultUnknownGuild},
		{"429", restErr(429, 0, "2"), FaultRateLimited},
		{"500", restErr(503, 0, ""), FaultServerError},
		{"400", restErr(400, 50035, ""), FaultRejected},
		{"timeout", errors.New("i/o timeout"), FaultNoResponse},
	}
	for _, c := range cases {
		if got := DeliveryFaultKind(c.err); got != c.kind {
			t.Errorf("%s: kind = %q, want %q", c.name, got, c.kind)
		}
	}
	if DeliveryFaultKind(nil) != "" {
		t.Error("no error has no fault kind")
	}
}

// Each failure of an active destination gives its own state, the server's events are stored and
// rewarded exactly once while posting is unavailable, and restored access clears the fault with
// the first card Discord accepts.
func TestPH01DestinationStatesOfAnActiveRoute(t *testing.T) {
	cases := []struct {
		name    string
		verdict b09Verdict
		want    string
	}{
		{"403", b09Verdict{kind: b09Forbidden}, DestinationMissingPermission},
		{"404", b09Verdict{kind: b09Gone}, DestinationChannelDeleted},
		{"429", b09Verdict{kind: b09RateLimited, retryAfter: "30"}, DestinationRateLimited},
		{"timeout", b09Verdict{kind: b09Timeout}, DestinationFailing},
	}
	for _, mode := range []string{FeedModeRotating, FeedModeImmediate} {
		for _, c := range cases {
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				b09Setup(t)
				a, b := hwSeparate()
				h := newHWWorld(t, mode, 50)
				h.w.script = scriptByServer(map[string]b09Verdict{"A": c.verdict})
				h.start(a)
				h.start(b)
				if _, got := hwHealth(t, a); got != "NO_RECORD" {
					t.Fatalf("before any card the destination of A is %s, want no evidence at all", got)
				}
				h.play(a, 1, 2)
				h.play(b, 1, 2)
				if mode == FeedModeImmediate {
					h.settle(b)
					awaitRecordedOK(t, b)
					b09Await(t, "A's failure to be recorded", func() bool { r, _ := hwHealth(t, a); return r.ConsecutiveFailures > 0 })
				} else {
					h.stop(a)
					h.stop(b)
				}
				// SnapshotAll: a stopped rotating worker's record is no longer "current".
				ra, rb := hwRecord(a), hwRecord(b)
				if got := ra.DestinationHealth(); got != c.want {
					t.Fatalf("A = %s, want %s (%+v)", got, c.want, ra)
				}
				// Fail A then succeed B: B is healthy and A's fault is still A's.
				if got := rb.DestinationHealth(); got != DestinationOK {
					t.Fatalf("B = %s, want OK (%+v)", got, rb)
				}
				if ra.ChannelID != a.Channel || rb.ChannelID != b.Channel || rb.LastFaultKind != "" || rb.Failed != 0 {
					t.Fatalf("each server's record must hold only its own channel and result: A %+v, B %+v", ra, rb)
				}
				l := h.ledger()
				if f := l.faults(); len(f) != 0 {
					t.Fatalf("scoring must proceed exactly once while posting is unavailable: %v", f)
				}
				if l.count("A", hwPosted) != 0 || l.WrongChannel != 0 {
					t.Fatalf("no card of A may be posted anywhere while its channel refuses it:\n%s", l)
				}

				// Restored access.
				h.w.mu.Lock()
				h.w.script = nil
				h.w.mu.Unlock()
				if mode == FeedModeRotating {
					h.start(a)
				}
				h.play(a, 3, 3)
				if mode == FeedModeImmediate {
					// The waiting cards go out with the feed's own retry, once any Retry-After
					// Discord gave has passed (PH03); the test says it has, and asks for the retry.
					feed := h.procs[a.Name].feed
					feed.mu.Lock()
					feed.rateLimitedUntil = time.Time{}
					feed.mu.Unlock()
					feed.poke()
					h.settle(a)
					awaitRecordedOK(t, a)
				} else {
					h.stop(a)
				}
				if got := hwRecord(a).DestinationHealth(); got != DestinationOK {
					t.Fatalf("after access is restored A = %s, want OK (%+v)", got, hwRecord(a))
				}
				h.stopAll()
				if f := h.ledger().faults(); len(f) != 0 {
					t.Fatalf("after recovery: %v", f)
				}
			})
		}
	}
}

// hwRecord is s's KILLFEED record whether or not its worker is still running.
func hwRecord(s hwServer) RouteDelivery {
	for _, r := range Deliveries.SnapshotAll() {
		if r.Route == "KILLFEED" && r.ServerID == s.ID {
			return r
		}
	}
	return RouteDelivery{}
}

// A shared channel: A's and B's cards go to one channel. A fault there is recorded for the
// server whose send met it; the other server's later success never clears it.
func TestPH01SharedDestinationFaultIsNotClearedByTheOtherServer(t *testing.T) {
	b09Setup(t)
	h := newHWWorld(t, FeedModeImmediate, 50)
	h.w.script = scriptByServer(map[string]b09Verdict{"A": {kind: b09Forbidden}})
	h.start(hwA)
	h.start(hwB)
	h.play(hwA, 1, 1)
	b09Await(t, "A's failure", func() bool { r, _ := hwHealth(t, hwA); return r.ConsecutiveFailures > 0 })
	for n := 1; n <= 5; n++ {
		h.play(hwB, n, n)
		h.settle(hwB)
		if _, got := hwHealth(t, hwA); got != DestinationMissingPermission {
			t.Fatalf("after B's success %d, A = %s, want MISSING_PERMISSION", n, got)
		}
	}
	if _, got := hwHealth(t, hwB); got != DestinationOK {
		t.Fatalf("B = %s, want OK", got)
	}
}

// No route and a failed route lookup are different facts: only the first is proof that no
// channel is assigned. The kills are stored and rewarded once in both cases.
func TestPH01NoRouteIsNotALookupFailure(t *testing.T) {
	for _, mode := range []string{FeedModeRotating, FeedModeImmediate} {
		t.Run(mode, func(t *testing.T) {
			b09Setup(t)
			h := newHWWorld(t, mode, 50)
			p := h.start(hwM)
			h.play(hwM, 1, 2)
			p.feed.channelID() // what every pass does first
			if r, got := hwHealth(t, hwM); got != DestinationNoRoute || r.Destination != DestinationNone {
				t.Fatalf("no route: %s (%+v)", got, r)
			}
			lookupErr := errors.New("route store unavailable")
			q := h.w.startServer(t, mode, 50, 9104, "")
			q.feed.SetRouteLookup(func() (string, bool, error) { return "", false, lookupErr })
			q.feed.channelID()
			r, ok := serverRoute(t, 9104, "KILLFEED")
			if !ok || r.DestinationHealth() != DestinationRouteLookupFailed {
				t.Fatalf("failed lookup: %+v, want LOOKUP_FAILED and never NO_ROUTE", r)
			}
			h.stopAll()
			if f := h.ledger().faults(); len(f) != 0 {
				t.Fatalf("%v", f)
			}
		})
	}
}

// The route is moved while cards wait (between queue and replay). The next owner posts them to
// the channel that is assigned when it posts, never to the old one, and the fault recorded for
// the old channel is not evidence about the new one.
func TestPH01RouteMovedBetweenQueueAndReplay(t *testing.T) {
	b09Setup(t)
	a, _ := hwSeparate()
	h := newHWWorld(t, FeedModeImmediate, 50)
	h.w.script = func(int, string, []string) b09Verdict { return b09Verdict{kind: b09Gone} }
	h.start(a)
	h.play(a, 1, 3)
	b09Await(t, "the deleted channel to be recorded", func() bool { _, got := hwHealth(t, a); return got == DestinationChannelDeleted })
	h.stop(a)
	if l := h.ledger(); l.count("A", hwWaiting) != 3 {
		t.Fatalf("want the three cards waiting across the stop:\n%s", l)
	}

	moved := a
	moved.Channel = "chan-one-a-new"
	h.w.mu.Lock()
	h.w.script = nil
	h.w.mu.Unlock()
	p := h.w.startServer(t, FeedModeImmediate, 50, moved.ID, moved.Channel)
	h.procs[a.Name] = p
	// Before the new run posts anything, the carried fault is last-known and about the old channel.
	b09Await(t, "the replay", func() bool { return len(h.w.visible(moved.Channel)) == 3 })
	awaitRecordedOK(t, a)
	if got := h.w.visible(a.Channel); len(got) != 0 {
		t.Fatalf("cards were posted to the old channel: %v", got)
	}
	r, got := hwHealth(t, a)
	if got != DestinationOK || r.ChannelID != moved.Channel || r.DestinationChannelID != moved.Channel {
		t.Fatalf("after the move A = %s on %q (destination %q)", got, r.ChannelID, r.DestinationChannelID)
	}
	h.stopAll()
}

// A result for the channel a route used to point at is not evidence about the channel it points
// at now: OK and a fault both become UNVERIFIED until a card is posted to the new destination.
func TestPH01ResultForAnotherChannelIsNotEvidence(t *testing.T) {
	ok := RouteDelivery{Route: "KILLFEED", Delivered: 3, ChannelID: "old", Destination: DestinationRoute, DestinationChannelID: "new"}
	ok.LastSuccessAt = ok.LastSuccessAt.AddDate(2026, 0, 0)
	if got := ok.DestinationHealth(); got != DestinationUnverified {
		t.Fatalf("a success in the old channel reads %s for the new one", got)
	}
	fault := RouteDelivery{Route: "KILLFEED", ConsecutiveFailures: 2, LastErrorClass: DeliveryConfigFault, LastFaultKind: FaultUnknownChannel,
		ChannelID: "old", Destination: DestinationRoute, DestinationChannelID: "new"}
	if got := fault.DestinationHealth(); got != DestinationUnverified {
		t.Fatalf("a fault of the old channel reads %s for the new one", got)
	}
	fault.DestinationChannelID = "old"
	if got := fault.DestinationHealth(); got != DestinationChannelDeleted {
		t.Fatalf("a fault of the current channel reads %s", got)
	}
}

// A worker that was replaced cannot change what is known about the server: its late results add
// to totals only, and its view of the destination is ignored.
func TestPH01StaleWorkerCannotChangeTheDestination(t *testing.T) {
	freshLedger(t)
	old := Deliveries.Activate(9101)
	current := Deliveries.Activate(9101)
	Deliveries.recordDestination(current, "KILLFEED", DestinationRoute, "chan-now")
	Deliveries.recordSuccess(current, "KILLFEED", "chan-now")

	Deliveries.recordDestination(old, "KILLFEED", DestinationNone, "")
	Deliveries.recordFailure(old, "KILLFEED", "chan-then", DeliveryConfigFault, restErr(404, discordCodeUnknownChannel, ""))
	r, _ := serverRoute(t, 9101, "KILLFEED")
	if got := r.DestinationHealth(); got != DestinationOK || r.DestinationChannelID != "chan-now" || r.Failed != 1 {
		t.Fatalf("the stale worker changed the server's state: %s %+v", got, r)
	}
}

// Issue 120: the startup check of the legacy environment channel (discord.Verify) is not a
// delivery result of any server. Whatever it reports - here recorded the only way a result
// without a server can be, unbound - a server's active route stays exactly what its own feed
// found: unverified until a card is posted, never "failed".
func TestPH01StartupLegacyChannelWarningIsNotARouteFailure(t *testing.T) {
	b09Setup(t)
	a, _ := hwSeparate()
	h := newHWWorld(t, FeedModeImmediate, 50)
	p := h.start(a)
	Deliveries.RecordFailure("KILLFEED", restErr(404, discordCodeUnknownChannel, "")) // no server binding
	p.feed.channelID()
	if r, got := hwHealth(t, a); got != DestinationUnverified || r.Failed != 0 || r.LastFaultKind != "" {
		t.Fatalf("A = %s (%+v), want UNVERIFIED: nothing was posted to its route yet", got, r)
	}
	h.play(a, 1, 1)
	h.settle(a)
	awaitRecordedOK(t, a)
	if _, got := hwHealth(t, a); got != DestinationOK {
		t.Fatalf("A = %s after an accepted card, want OK", got)
	}
}
