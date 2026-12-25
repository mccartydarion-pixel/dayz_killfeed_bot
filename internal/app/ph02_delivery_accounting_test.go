package app

// Production hardening PH02: the delivery accounting of the server status route - the holdup
// classifier, the optional fields, and what an older client or a restarted process sees.

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
)

// The exit test of Phase 1: given a saved kill, the status keeps apart delayed input, an
// intentional batch delay, an unavailable route, a backlog, rate limiting, confirmed acceptance
// and an unknown outcome - and says UNKNOWN, never a guess, when it cannot tell.
func TestPH02HoldupKeepsEveryCaseApart(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	rotating := func(pending int, lastCycle time.Time) *discord.FeedHealth {
		return &discord.FeedHealth{Mode: discord.FeedModeRotating, Interval: 10 * time.Minute, Pending: pending, LastCycleAt: lastCycle, OldestPendingAt: now.Add(-time.Minute)}
	}
	immediate := func(pending, uncertain int) *discord.FeedHealth {
		return &discord.FeedHealth{Mode: discord.FeedModeImmediate, Interval: 10 * time.Minute, Pending: pending, Uncertain: uncertain, OldestPendingAt: now.Add(-time.Minute)}
	}
	okRecord := discord.RouteDelivery{Route: "KILLFEED", Delivered: 3, LastSuccessAt: now.Add(-time.Minute)}
	failing := discord.RouteDelivery{Route: "KILLFEED", ConsecutiveFailures: 1, LastErrorClass: discord.DeliveryRateLimited}
	cases := []struct {
		name string
		in   holdupInputs
		want string
	}{
		{"the log is not arriving", holdupInputs{InputArriving: false, Feed: immediate(0, 0), Record: okRecord, HasRecord: true}, holdupDelayedInput},
		{"rotating, inside the cycle", holdupInputs{InputArriving: true, Feed: rotating(4, now.Add(-3*time.Minute)), Destination: discord.DestinationOK}, holdupBatchDelay},
		{"rotating, first cycle not run yet", holdupInputs{InputArriving: true, Feed: rotating(4, time.Time{}), Destination: discord.DestinationUnverified}, holdupBatchDelay},
		{"rotating, a cycle overdue", holdupInputs{InputArriving: true, Feed: rotating(4, now.Add(-25*time.Minute)), Destination: discord.DestinationOK}, holdupBacklog},
		{"no channel assigned", holdupInputs{InputArriving: true, Feed: immediate(6, 0), Destination: discord.DestinationNoRoute}, holdupRouteUnavailable},
		{"channel deleted", holdupInputs{InputArriving: true, Feed: immediate(6, 0), Destination: discord.DestinationChannelDeleted}, holdupRouteUnavailable},
		{"maintenance", holdupInputs{InputArriving: true, Feed: immediate(0, 0), Destination: destinationPausedMaintenance}, holdupRouteUnavailable},
		{"immediate, cards waiting", holdupInputs{InputArriving: true, Feed: immediate(6, 0), Destination: discord.DestinationOK}, holdupBacklog},
		{"immediate, rate limited", holdupInputs{InputArriving: true, Feed: immediate(6, 0), Destination: discord.DestinationRateLimited, Record: failing, HasRecord: true}, holdupRateLimited},
		{"a send was never answered", holdupInputs{InputArriving: true, Feed: immediate(2, 1), Destination: discord.DestinationFailing}, holdupUnknownOutcome},
		{"nothing waiting, last card accepted", holdupInputs{InputArriving: true, Feed: immediate(0, 0), Destination: discord.DestinationOK, Record: okRecord, HasRecord: true}, holdupConfirmed},
		{"quiet and healthy: nothing posted yet", holdupInputs{InputArriving: true, Feed: immediate(0, 0), Destination: discord.DestinationUnverified}, holdupNone},
		{"the feed could not be read", holdupInputs{InputArriving: true, Feed: nil, Destination: discord.DestinationOK, Record: okRecord, HasRecord: true}, holdupUnknown},
	}
	seen := map[string]bool{}
	for _, c := range cases {
		c.in.Now = now
		if got := deliveryHoldup(c.in); got != c.want {
			t.Errorf("%s: holdup = %s, want %s", c.name, got, c.want)
		}
		seen[c.want] = true
	}
	for _, want := range []string{holdupDelayedInput, holdupBatchDelay, holdupRouteUnavailable, holdupBacklog, holdupRateLimited, holdupConfirmed, holdupUnknownOutcome} {
		if !seen[want] {
			t.Errorf("the exit test must cover %s", want)
		}
	}
}

func ph02Keys(t *testing.T, v any) []string {
	t.Helper()
	raw, _ := json.Marshal(v)
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Older website clients: the delivery block keeps every key it had, with the same values; all
// added keys are optional. Unavailable evidence is an absent key, never a zero.
func TestPH02DeliveryFieldsAreOptionalAndUnavailableIsNotZero(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	legacy := "accepted dropped failed hidden journaled lastAcceptedAt lastFailedAt queued sent state unrouted"

	// No evidence at all (a process that just started, or one that does not serve the server).
	out := buildServerStatus(ph01Inputs(now))
	if got := strings.Join(ph02Keys(t, out.Discord.Killfeed), " "); got != legacy+"" && got != "accepted dropped failed hidden holdup journaled lastAcceptedAt lastFailedAt queued sent state unrouted" {
		t.Fatalf("no evidence: keys = %s", got)
	}
	if out.Discord.Killfeed.State != "UNKNOWN" || out.Discord.Killfeed.Pending != nil || out.Discord.Killfeed.Evidence != nil || out.Discord.Deathfeed != nil {
		t.Fatalf("no evidence must read as unknown with no numbers: %+v", out.Discord.Killfeed)
	}
	notServed := ph01Inputs(now, discord.RouteDelivery{Route: "KILLFEED", ServerID: 9, Queued: 4})
	notServed.Served = false
	if got := strings.Join(ph02Keys(t, buildServerStatus(notServed).Discord.Killfeed), " "); got != legacy {
		t.Fatalf("not served: keys = %s, want exactly the older shape", got)
	}

	// Counters without a readable feed (its worker is not running here): the waiting numbers
	// are absent, the counters and their start are present.
	since := now.Add(-2 * time.Hour)
	rec := discord.RouteDelivery{Route: "KILLFEED", ServerID: 9, Queued: 9, Delivered: 7, Sent: 9, Retries: 2, Expired: 1, Dropped: 1, Withheld: 3, UnknownOutcomes: 1,
		LastSuccessAt: now.Add(-time.Minute), Since: since, RunSince: now.Add(-time.Hour), LastError: "HTTP 403 Forbidden, {\"message\": \"Missing Access\"}"}
	in := ph01Inputs(now, rec)
	k := buildServerStatus(in).Discord.Killfeed
	if k.Pending != nil || k.MemoryOnly != nil || k.Uncertain != nil || k.Mode != nil || k.ObservedAt != nil {
		t.Fatalf("an unreadable feed must not report waiting numbers: %+v", k)
	}
	if k.Evidence == nil || *k.Evidence != "COUNTERS_ONLY" || *k.Holdup != holdupUnknown {
		t.Fatalf("evidence = %v holdup = %v", k.Evidence, k.Holdup)
	}
	if *k.Retries != 2 || *k.Expired != 1 || *k.Withheld != 3 || *k.UnknownOutcomes != 1 || *k.CountersSince != "2026-12-24T10:00:00Z" || *k.RunSince != "2026-12-24T11:00:00Z" {
		t.Fatalf("counters = %+v", k)
	}
	// The older keys keep their meaning: accepted is cards Discord confirmed, and nothing new
	// was folded into them.
	if k.Queued != 9 || k.Accepted != 7 || k.Sent != 9 || k.Dropped != 1 {
		t.Fatalf("older fields changed: %+v", k)
	}

	// A live feed: the reading, its time, and the mode.
	in.Feeds = map[string]*discord.FeedHealth{"KILLFEED": {Route: "KILLFEED", ServerID: 9, Mode: discord.FeedModeRotating, Interval: 10 * time.Minute, Pending: 2,
		OldestPendingAt: now.Add(-90 * time.Second), MemoryOnly: 2, Journal: discord.FeedJournalOff, LastCycleAt: now.Add(-4 * time.Minute), ObservedAt: now}}
	k = buildServerStatus(in).Discord.Killfeed
	if *k.Evidence != "LIVE" || *k.Pending != 2 || *k.MemoryOnly != 2 || *k.Uncertain != 0 || *k.Mode != "rotating" || *k.Journal != "OFF" ||
		*k.OldestPendingAt != "2026-12-24T11:58:30Z" || *k.NextCycleAt != "2026-12-24T12:06:00Z" || *k.ObservedAt != "2026-12-24T12:00:00Z" || *k.Holdup != holdupBatchDelay {
		raw, _ := json.Marshal(k)
		t.Fatalf("live feed = %s", raw)
	}

	// Bounded and redacted: no provider error text, no channel of anything but the server's own
	// feed, no player detail can be in the block - it holds numbers, times and fixed words only.
	raw, _ := json.Marshal(buildServerStatus(in))
	for _, forbidden := range []string{"Missing Access", "403", "Forbidden", "last_error", "lastError"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("the status leaks provider error text (%q): %s", forbidden, raw)
		}
	}
}

// A quiet but healthy server is not a fault: no cards, no holdup, nothing to repair.
func TestPH02QuietHealthyServerIsNotAFault(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	in := ph01Inputs(now, discord.RouteDelivery{Route: "KILLFEED", ServerID: 9, Destination: discord.DestinationRoute, DestinationChannelID: "111", DestinationAt: now, Since: now.Add(-time.Hour), RunSince: now.Add(-time.Hour)})
	in.Runtime.SourceState = killfeed.ADMQuiet
	in.Watch.Sample.SourceState = killfeed.ADMQuiet
	in.Feeds = map[string]*discord.FeedHealth{"KILLFEED": {Route: "KILLFEED", ServerID: 9, Mode: discord.FeedModeRotating, Interval: 10 * time.Minute, Journal: discord.FeedJournalOff, ObservedAt: now}}
	out := buildServerStatus(in)
	k := out.Discord.Killfeed
	if *k.Holdup != holdupNone || *k.Pending != 0 || len(out.Discord.Problems) != 0 {
		t.Fatalf("quiet server: holdup %s, problems %+v", *k.Holdup, out.Discord.Problems)
	}
	if d := ph01Dest(t, out, "KILLFEED"); d.State != "UNVERIFIED" || d.Message != nil || d.Fix != nil {
		t.Fatalf("quiet server destination = %+v", d)
	}
}
