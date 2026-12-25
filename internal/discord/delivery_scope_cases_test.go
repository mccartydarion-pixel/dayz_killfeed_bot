package discord

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// B01 (core optimization audit): cases of per-server delivery health that
// delivery_scope_test.go does not exercise - journal replay, retries, a quiet
// server, a late callback against a failing new run, stopping one of two
// workers, and the legacy JSON keys of a delivery record.

// TestJournalReplayAfterRestartStaysWithItsServer: server A stops with a card
// it could not post; the next run of A restores it from the journal and posts
// it. The replay is recorded under A only, A recovers on that delivery alone,
// and neighbour B (same guild) sees none of it.
func TestJournalReplayAfterRestartStaysWithItsServer(t *testing.T) {
	freshLedger(t)
	noFaultPause(t)
	const serverA, serverB = int64(101), int64(102)
	api := newScopedFeedAPI()
	chanA, chanB := "chan-A", "chan-B"
	journal := newMemJournal()

	api.fault(chanA, restErr(503, 0, ""))
	firstA := scopedFeed(api, serverA, &chanA)
	firstA.SetJournal(journal, "KILLFEED:101")
	feedB := scopedFeed(api, serverB, &chanB)
	kill(firstA, "a1") // journaled, every attempt refused
	kill(feedB, "b1")
	if a, _ := serverRoute(t, serverA, "KILLFEED"); a.State() != "FAILING" || a.Journaled != 1 || a.Delivered != 0 {
		t.Fatalf("before the restart A must be failing with one journaled card: %+v", a)
	}
	bBefore, _ := serverRoute(t, serverB, "KILLFEED")

	// A's worker restarts: a new run, a new feed, the same journal.
	Deliveries.Retire(firstA.scope)
	api.fault(chanA, nil)
	secondA := scopedFeed(api, serverA, &chanA)
	secondA.SetJournal(journal, "KILLFEED:101")
	if got := Deliveries.SnapshotServer(serverA); len(got) != 0 {
		t.Fatalf("a transient failure of the stopped run is not evidence about the new one: %+v", got)
	}
	secondA.restore()
	a, ok := serverRoute(t, serverA, "KILLFEED")
	if !ok || a.Replayed != 1 || a.State() != "IDLE" || a.ChannelID != "" || !a.LastFailureAt.IsZero() || a.LastError != "" {
		t.Fatalf("a replayed card is queued work, not a delivery and not the old run's failure: %+v (found=%v)", a, ok)
	}
	secondA.postImmediate()
	a, _ = serverRoute(t, serverA, "KILLFEED")
	if a.State() != "OK" || a.ChannelID != chanA || a.Delivered != 1 || a.Replayed != 1 || a.ConsecutiveFailures != 0 || a.LastSuccessAt.IsZero() {
		t.Fatalf("A must recover on its own replayed delivery: %+v", a)
	}
	if a.Failed != 1 {
		t.Fatalf("A's totals must still span both runs (1 failed before the restart): %+v", a)
	}
	bAfter, _ := serverRoute(t, serverB, "KILLFEED")
	if bAfter != bBefore {
		t.Fatalf("server B changed during A's replay:\nbefore %+v\nafter  %+v", bBefore, bAfter)
	}
	if bAfter.Replayed != 0 || bAfter.Journaled != 0 || bAfter.Failed != 0 {
		t.Fatalf("server B must carry nothing of A's journal: %+v", bAfter)
	}
	if got := Deliveries.SnapshotUnbound(); len(got) != 0 {
		t.Fatalf("a replay must not be recorded under no server: %+v", got)
	}
	totals := Deliveries.SnapshotTotals()
	if len(totals) != 1 || totals[0].Delivered != 2 || totals[0].Replayed != 1 || totals[0].Failed != 1 {
		t.Fatalf("process total must count A's replayed card and B's card once each: %+v", totals)
	}
}

// TestRetriesCountOnlyForTheServerThatRetried: A's send fails twice with a
// transient error and succeeds on the third attempt, while B sends once. Each
// request is counted under its own server; A ends healthy without a recorded
// failure, B is untouched, and the process total is the exact sum.
func TestRetriesCountOnlyForTheServerThatRetried(t *testing.T) {
	freshLedger(t)
	const serverA, serverB = int64(101), int64(102)
	scopeA, scopeB := Deliveries.Activate(serverA), Deliveries.Activate(serverB)
	flaky := &scriptedSender{errs: []error{restErr(502, 0, ""), errors.New("connection reset")}}
	if _, err := deliverMessageScoped(scopeA, flaky, "KILLFEED", "chan-A", &discordgo.MessageSend{}); err != nil {
		t.Fatalf("A must succeed on the third attempt: %v", err)
	}
	if _, err := deliverMessageScoped(scopeB, &scriptedSender{}, "KILLFEED", "chan-B", &discordgo.MessageSend{}); err != nil {
		t.Fatal(err)
	}
	a, _ := serverRoute(t, serverA, "KILLFEED")
	if a.Sent != 3 || a.Delivered != 1 || a.Failed != 0 || a.State() != "OK" || a.ChannelID != "chan-A" || a.LastError != "" {
		t.Fatalf("A: 3 requests, 1 delivery, no failure kept: %+v", a)
	}
	b, _ := serverRoute(t, serverB, "KILLFEED")
	if b.Sent != 1 || b.Delivered != 1 || b.Failed != 0 || b.ChannelID != "chan-B" {
		t.Fatalf("B must count only its own single request: %+v", b)
	}

	// A now exhausts its retries; B must not inherit the failure or the requests.
	down := &scriptedSender{errs: []error{restErr(503, 0, ""), restErr(503, 0, ""), restErr(503, 0, "")}}
	if _, err := deliverMessageScoped(scopeA, down, "KILLFEED", "chan-A", &discordgo.MessageSend{}); err == nil {
		t.Fatal("A's exhausted retries must return the error")
	}
	a, _ = serverRoute(t, serverA, "KILLFEED")
	if a.Sent != 6 || a.Failed != 1 || a.ConsecutiveFailures != 1 || a.State() != "FAILING" || a.LastErrorClass != DeliveryTransient {
		t.Fatalf("A after exhausted retries: one failure for three requests: %+v", a)
	}
	if got, _ := serverRoute(t, serverB, "KILLFEED"); got != b {
		t.Fatalf("B changed while A retried:\nbefore %+v\nafter  %+v", b, got)
	}
	totals := Deliveries.SnapshotTotals()
	if len(totals) != 1 || totals[0].Sent != 7 || totals[0].Delivered != 2 || totals[0].Failed != 1 {
		t.Fatalf("process total must be the exact sum (7 requests, 2 delivered, 1 failed): %+v", totals)
	}
}

// TestQuietServerHasNoEvidenceBesideBusyNeighbours: a server whose worker runs
// but has had nothing to post has no delivery evidence at all - not healthy,
// not failing - whatever its neighbours (same guild, other guild) report, and
// stopping a neighbour's worker changes nothing for the others.
func TestQuietServerHasNoEvidenceBesideBusyNeighbours(t *testing.T) {
	freshLedger(t)
	noFaultPause(t)
	const serverA, serverB, serverQuiet, serverOtherGuild = int64(101), int64(102), int64(103), int64(201)
	api := newScopedFeedAPI()
	chanA, chanB, chanC := "chan-A", "chan-B", "chan-C"
	api.fault(chanA, restErr(404, 10003, ""))
	feedA, feedB, feedC := scopedFeed(api, serverA, &chanA), scopedFeed(api, serverB, &chanB), scopedFeed(api, serverOtherGuild, &chanC)
	quiet := Deliveries.Activate(serverQuiet)
	kill(feedA, "a1")
	kill(feedB, "b1")
	kill(feedC, "c1")

	if got := Deliveries.SnapshotServer(serverQuiet); len(got) != 0 {
		t.Fatalf("a quiet server must have no evidence (unknown), got %+v", got)
	}
	// Cards merely queued for the quiet server are not a delivery either.
	Deliveries.recordQueued(quiet, "KILLFEED", 2)
	q, ok := serverRoute(t, serverQuiet, "KILLFEED")
	if !ok || q.State() != "IDLE" || q.Queued != 2 || q.Delivered != 0 || q.ChannelID != "" || q.LastError != "" || !q.LastSuccessAt.IsZero() || !q.LastFailureAt.IsZero() {
		t.Fatalf("queued cards are not delivery evidence and carry no neighbour's detail: %+v (found=%v)", q, ok)
	}

	// B's worker stops (stale-state cleanup): only B loses its evidence.
	Deliveries.Retire(feedB.scope)
	if got := Deliveries.SnapshotServer(serverB); len(got) != 0 {
		t.Fatalf("stopped server B must leave no evidence: %+v", got)
	}
	if a, _ := serverRoute(t, serverA, "KILLFEED"); a.State() != DeliveryConfigFault || a.ChannelID != chanA {
		t.Fatalf("server A must keep its own fault when B stops: %+v", a)
	}
	if c, _ := serverRoute(t, serverOtherGuild, "KILLFEED"); c.State() != "OK" || c.ChannelID != chanC {
		t.Fatalf("the other guild's server must keep its own state when B stops: %+v", c)
	}
	if q, _ := serverRoute(t, serverQuiet, "KILLFEED"); q.State() != "IDLE" {
		t.Fatalf("the quiet server must stay without evidence when B stops: %+v", q)
	}
	for _, total := range Deliveries.SnapshotTotals() {
		if total.Route == "KILLFEED" && (total.Delivered != 2 || total.Failed != 1 || total.Queued != 5) {
			t.Fatalf("totals must keep B's counts after it stopped, each counted once: %+v", total)
		}
	}
}

// TestLateSuccessOfAnOldRunCannotHealTheNewRun: A's worker is replaced while a
// send of the old run is still in flight. The new run fails; the old run's
// success then arrives. A must stay failing on the new run's evidence (the
// late result is counted in totals only), and the reverse - a late failure of
// the old run - must not break a healthy new run.
func TestLateSuccessOfAnOldRunCannotHealTheNewRun(t *testing.T) {
	freshLedger(t)
	const serverA, serverB = int64(101), int64(102)
	scopeB := Deliveries.Activate(serverB)
	Deliveries.recordSuccess(scopeB, "KILLFEED", "chan-B")

	oldRun := Deliveries.Activate(serverA)
	newRun := Deliveries.Activate(serverA) // the worker was replaced (route change, restart)
	Deliveries.recordFailure(newRun, "KILLFEED", "chan-A-new", DeliveryConfigFault, restErr(403, 50013, ""))
	Deliveries.recordSuccess(oldRun, "KILLFEED", "chan-A-old") // late callback
	a, _ := serverRoute(t, serverA, "KILLFEED")
	if a.State() != DeliveryConfigFault || a.ChannelID != "chan-A-new" || !a.LastSuccessAt.IsZero() || a.ConsecutiveFailures != 1 {
		t.Fatalf("a late success of the old run must not heal the new run: %+v", a)
	}
	if a.Delivered != 1 || a.Failed != 1 {
		t.Fatalf("the late result must still be counted once in A's totals: %+v", a)
	}

	// The reverse order on another route.
	Deliveries.recordSuccess(newRun, "DEATH_FEED", "chan-A-deaths")
	Deliveries.recordFailure(oldRun, "DEATH_FEED", "chan-A-old", DeliveryConfigFault, restErr(404, 10003, ""))
	d, _ := serverRoute(t, serverA, "DEATH_FEED")
	if d.State() != "OK" || d.ChannelID != "chan-A-deaths" || d.LastError != "" || d.LastErrorClass != "" || !d.LastFailureAt.IsZero() {
		t.Fatalf("a late failure of the old run must not break the new run: %+v", d)
	}
	if b, _ := serverRoute(t, serverB, "KILLFEED"); b.State() != "OK" || b.ChannelID != "chan-B" || b.Delivered != 1 || b.Failed != 0 {
		t.Fatalf("server B must be untouched by A's generations: %+v", b)
	}
}

// TestRouteDeliveryKeepsItsLegacyJSONKeys pins the keys (and JSON types) a
// delivery record had before delivery health was kept per server, so the
// runtime status consumers that read them keep working. New keys may be added;
// none of these may disappear or change type.
func TestRouteDeliveryKeepsItsLegacyJSONKeys(t *testing.T) {
	freshLedger(t)
	scope := Deliveries.Activate(101)
	now := time.Now()
	Deliveries.recordQueued(scope, "KILLFEED", 1)
	Deliveries.recordSent(scope, "KILLFEED")
	Deliveries.recordSuccess(scope, "KILLFEED", "chan-A")
	Deliveries.recordLatency(scope, "KILLFEED", now.Add(-3*time.Second), now.Add(-2*time.Second), now)
	Deliveries.recordFailure(scope, "KILLFEED", "chan-A", DeliveryTransient, errors.New("boom"))
	Deliveries.recordCleanup(scope, "KILLFEED", 1, 1)
	Deliveries.recordCleanupState(scope, "KILLFEED", 1, 1)
	Deliveries.recordDropped(scope, "KILLFEED", 1)
	Deliveries.recordReplayed(scope, "KILLFEED", 1)
	Deliveries.recordJournalFailure(scope, "KILLFEED")

	legacy := map[string]string{ // key -> JSON type, as of audit revision 86c7366
		"route": "string", "channel_id": "string", "delivered": "number", "failed": "number",
		"consecutive_failures": "number", "last_success_at": "string", "last_failure_at": "string",
		"last_error_class": "string", "last_error": "string",
		"latency_samples": "number", "last_queue_wait_ms": "number", "max_queue_wait_ms": "number",
		"avg_queue_wait_ms": "number", "last_detect_to_deliver_ms": "number", "max_detect_to_deliver_ms": "number",
		"cleanup_failures": "number", "orphaned_cards": "number", "abandoned_cleanup": "number",
		"dropped": "number", "replayed": "number", "journal_failures": "number",
	}
	check := func(name string, rows []RouteDelivery) {
		t.Helper()
		if len(rows) != 1 {
			t.Fatalf("%s: want one KILLFEED record, got %+v", name, rows)
		}
		raw, err := json.Marshal(rows[0])
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		for key, want := range legacy {
			v, ok := got[key]
			if !ok {
				t.Errorf("%s: legacy key %q is missing from %s", name, key, raw)
				continue
			}
			kind := "other"
			switch v.(type) {
			case string:
				kind = "string"
			case float64:
				kind = "number"
			}
			if kind != want {
				t.Errorf("%s: legacy key %q changed type: want %s, got %T", name, key, want, v)
			}
		}
		if strings.Contains(string(raw), "retired") || strings.Contains(string(raw), "totalQueueWaitMs") {
			t.Errorf("%s: internal bookkeeping leaked into the JSON: %s", name, raw)
		}
	}
	check("SnapshotServer", Deliveries.SnapshotServer(101))
	check("SnapshotTotals", Deliveries.SnapshotTotals())
}
