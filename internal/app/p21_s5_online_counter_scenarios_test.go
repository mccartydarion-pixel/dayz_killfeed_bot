package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/nitrado"
)

// Phase 2.1 section 5: the online count's authority, freshness and expiry rules, as they are,
// each as a test. Nothing here changes a rule; the generation and server-change fixes have
// their own files (p21_s5_counter_generation_test.go, p21_s5_adm_stall_test.go).

// p21GrowingADM is one ADM file that grows between polls.
type p21GrowingADM struct {
	mu      sync.Mutex
	content string
}

func (f *p21GrowingADM) append(s string) {
	f.mu.Lock()
	f.content += s
	f.mu.Unlock()
}

func (f *p21GrowingADM) ListLogs(context.Context, string) ([]nitrado.LogFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []nitrado.LogFile{{Name: "DayZServer_PS4_x64_2026-09-24_08-08-14.ADM", Path: "/noftp/dayzps/config/DayZServer_PS4_x64_2026-09-24_08-08-14.ADM",
		Size: int64(len(f.content)), Modified: time.Now(), Type: "ADM"}}, nil
}

func (f *p21GrowingADM) ReadLog(context.Context, string, string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []byte(f.content), nil
}

func (h *counterHarness) followADM(t *testing.T, src *p21GrowingADM) {
	t.Helper()
	h.engine = killfeed.NewEngine(src, "19806451", killfeed.NewADMParser())
	h.pollADM(t)
	h.app.registerCounterSource(42, counterSource{serviceID: "19806451", live: h.live, engine: h.engine})
}

func (h *counterHarness) pollADM(t *testing.T) {
	t.Helper()
	for i := 0; i < 3; i++ {
		if err := h.engine.PollOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func p21PlayerList(at string, names ...string) string {
	var b strings.Builder
	b.WriteString(at + " | ##### PlayerList log: " + itoa(len(names)) + " players\n")
	for i, n := range names {
		b.WriteString(at + ` | Player "` + n + `" (id=p00` + itoa(i) + ` pos=<1.0, 2.0, 3.0>)` + "\n")
	}
	b.WriteString(at + " | #####\n")
	return b.String()
}

func (h *counterHarness) renames() []string {
	h.channel.mu.Lock()
	defer h.channel.mu.Unlock()
	return append([]string(nil), h.channel.renames...)
}

// The production observation, exactly: Nitrado answers 2 while the ADM player list says 3 and
// later 0. The channel shows Nitrado's 2 throughout - never the larger value, never an
// average, never the 0 - the disagreement is recorded with the time it began (kept while the
// ADM number changes), it degrades health only after it has lasted longer than the ADM trust
// window, and it ends as soon as the two agree.
func TestP21NitradoTwoWhileTheADMListSaysThreeThenZero(t *testing.T) {
	h := newCounterHarness("")
	src := &p21GrowingADM{content: "AdminLog started on 2026-09-24 at 08:08:14\n" + p21PlayerList("08:15:00", "Alice", "Bob", "Cara")}
	h.followADM(t, src)
	h.live.set(started(2), nil)

	h.eval(t)
	h.waitName(t, "🟢・Online: 2/18")
	first := h.app.OnlineCounterStatus()
	if first.Source != counterSourceNitrado || !first.Reading.Known || first.Reading.Count != 2 || first.TrackerCount != 3 ||
		first.Disagreement == nil || first.Disagreement.NitradoCount != 2 || first.Disagreement.ADMCount != 3 {
		t.Fatalf("2 shown, 3 recorded as the ADM's: %+v", first)
	}

	// Five minutes later the ADM writes a list with nobody on it. Nitrado still answers 2.
	src.append(p21PlayerList("08:20:00"))
	h.pollADM(t)
	h.eval(t)
	second := h.app.OnlineCounterStatus()
	if second.Reading.Count != 2 || second.TrackerCount != 0 || second.Disagreement == nil ||
		second.Disagreement.NitradoCount != 2 || second.Disagreement.ADMCount != 0 || !second.Disagreement.Since.Equal(first.Disagreement.Since) {
		t.Fatalf("still 2 shown; the disagreement keeps its start while the ADM number changes: %+v", second)
	}
	time.Sleep(30 * time.Millisecond)
	if got := h.renames(); len(got) != 1 || got[0] != "🟢・Online: 2/18" {
		t.Fatalf("one rename to 2/18 and no flapping, got %v", got)
	}

	// Health: the same number as the channel, the disagreement visible at once, DEGRADED only
	// once it has outlasted the trust window - and then with both numbers and the start time.
	in := healthyInputs()
	in.Presence.OnlineCount = 0
	in.CounterStatus = &second
	in.Now = second.Disagreement.Since.Add(onlineCounterADMTrust - time.Second)
	early := evaluateRuntimeHealth(in)
	if early.State != HealthHealthy || early.PlayersOnline == nil || *early.PlayersOnline != 2 || early.PlayersSource != counterSourceNitrado || early.PresenceDisagreementSince == nil {
		t.Fatalf("inside the window: healthy, 2 from Nitrado, disagreement stated: %+v", early)
	}
	in.Now = second.Disagreement.Since.Add(onlineCounterADMTrust + time.Second)
	late := evaluateRuntimeHealth(in)
	if late.State != HealthDegraded || len(late.Reasons) != 1 || !strings.Contains(late.Reasons[0], "Nitrado (2) and ADM player list (0) have disagreed since") {
		t.Fatalf("past the window the disagreement degrades health and says why: %+v", late)
	}

	// Fresh evidence ends it: the next list agrees with Nitrado.
	src.append(`08:24:00 | Player "Alice" (id=p000 pos=<1.0, 2.0, 3.0>) is connected` + "\n" + p21PlayerList("08:25:00", "Alice", "Bob"))
	h.pollADM(t)
	h.eval(t)
	if st := h.app.OnlineCounterStatus(); st.Disagreement != nil || st.Reading.Count != 2 {
		t.Fatalf("agreement clears the disagreement: %+v", st)
	}
	in.CounterStatus = ptrStatus(h.app.OnlineCounterStatus())
	if got := evaluateRuntimeHealth(in); got.State != HealthHealthy || got.PresenceDisagreementSince != nil {
		t.Fatalf("recovered: %+v", got)
	}
}

func ptrStatus(s onlineCounterStatus) *onlineCounterStatus { return &s }

// The authority order and every expiry, as a table. A known zero is a different answer from an
// unknown count in every row; no row takes the larger of two sources or mixes them.
func TestP21OnlineCountPrecedenceAndExpiryRules(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	failed := errors.New("nitrado 503")
	known := func(n int) discord.CounterReading { return discord.CounterReading{Count: n, Slots: 18, Known: true} }
	unknown := discord.CounterReading{Slots: 18}
	for _, tc := range []struct {
		name   string
		in     onlineReadingInput
		want   discord.CounterReading
		source string
	}{
		{"Nitrado answers: its count, whatever the ADM says (ADM higher)",
			onlineReadingInput{LiveRead: true, Live: started(2), Tracker: 3, ADMProven: now.Add(-time.Minute)}, known(2), counterSourceNitrado},
		{"Nitrado answers: its count, whatever the ADM says (ADM lower)",
			onlineReadingInput{LiveRead: true, Live: started(2), Tracker: 0, ADMProven: now.Add(-time.Minute)}, known(2), counterSourceNitrado},
		{"genuinely empty running server is a known zero",
			onlineReadingInput{LiveRead: true, Live: started(0), Tracker: 0, ADMProven: now.Add(-time.Minute)}, known(0), counterSourceNitrado},
		{"stopped server is a known zero",
			onlineReadingInput{LiveRead: true, Live: nitrado.GameserverLive{ServiceID: 19806451, Status: "stopped", Slots: 18}, Tracker: 4}, known(0), counterSourceNitradoStopped},
		{"restarting server has no count: a fresh complete ADM list answers",
			onlineReadingInput{LiveRead: true, Live: nitrado.GameserverLive{ServiceID: 19806451, Status: "restarting", Slots: 18}, Tracker: 1, ADMProven: now.Add(-time.Minute)}, known(1), counterSourceADMPlayerList},
		{"restarting server and no ADM proof: unknown, not zero",
			onlineReadingInput{LiveRead: true, Live: nitrado.GameserverLive{ServiceID: 19806451, Status: "restarting", Slots: 18}, Tracker: 0}, unknown, counterSourceUnknown},
		{"failed query: the ADM list answers while it is fresh (one second inside the window)",
			onlineReadingInput{LiveRead: true, LiveErr: failed, Tracker: 3, ADMProven: now.Add(-onlineCounterADMTrust + time.Second), KnownSlots: 18}, known(3), counterSourceADMPlayerList},
		{"failed query and a stale list (one second past the window): unknown",
			onlineReadingInput{LiveRead: true, LiveErr: failed, Tracker: 3, ADMProven: now.Add(-onlineCounterADMTrust - time.Second), KnownSlots: 18}, unknown, counterSourceUnknown},
		{"failed query and an empty tracker without proof: unknown, never zero",
			onlineReadingInput{LiveRead: true, LiveErr: failed, Tracker: 0, KnownSlots: 18}, unknown, counterSourceUnknown},
		{"partial evidence (connect lines only, no complete list): unknown",
			onlineReadingInput{LiveRead: true, LiveErr: failed, Tracker: 4, ADMState: killfeed.PresenceUnknown, KnownSlots: 18}, unknown, counterSourceUnknown},
		{"no query attempted at all: only ADM proof can answer",
			onlineReadingInput{Tracker: 2, ADMProven: now.Add(-time.Minute), KnownSlots: 18}, known(2), counterSourceADMPlayerList},
		{"answer for another service is ignored even though it carries a count",
			onlineReadingInput{ServiceID: "19806451", LiveRead: true, Live: nitrado.GameserverLive{ServiceID: 777, Status: "started", Slots: 18, PlayerCurrent: intp(11)}, KnownSlots: 18}, unknown, counterSourceUnknown},
		{"rotation: a verified restart read from the new boot's start is a count while the worker is reading",
			onlineReadingInput{LiveRead: true, LiveErr: failed, Tracker: 0, ADMState: killfeed.PresenceBootReset, PipelineAt: now.Add(-onlineCounterPipelineFresh + time.Second), KnownSlots: 18}, known(0), counterSourceADMBootReset},
		{"rotation: the same once the worker has not checked its source recently: unknown",
			onlineReadingInput{LiveRead: true, LiveErr: failed, Tracker: 0, ADMState: killfeed.PresenceBootReset, PipelineAt: now.Add(-onlineCounterPipelineFresh - time.Second), KnownSlots: 18}, unknown, counterSourceUnknown},
		{"missed disconnect: with Nitrado down the tracker is believed inside the window, as it stands",
			onlineReadingInput{LiveRead: true, LiveErr: failed, Tracker: 3, ADMProven: now.Add(-4 * time.Minute), KnownSlots: 18}, known(3), counterSourceADMPlayerList},
		{"clock skew: a proof stamped after now is treated as fresh, and still only yields the tracker's count",
			onlineReadingInput{LiveRead: true, LiveErr: failed, Tracker: 1, ADMProven: now.Add(5 * time.Minute), KnownSlots: 18}, known(1), counterSourceADMPlayerList},
	} {
		tc.in.Now = now
		got, source := resolveOnlineReading(tc.in)
		if got != tc.want || source != tc.source {
			t.Errorf("%s: got %+v from %s, want %+v from %s", tc.name, got, source, tc.want, tc.source)
		}
	}
}

// A genuinely empty, healthy server: Nitrado says 0, the ADM list says 0, the log is quiet
// because nobody is there. The channel shows 0, the status says 0 (not null), nothing disagrees
// and health is HEALTHY.
func TestP21GenuinelyEmptyHealthyServerShowsZeroAndStaysHealthy(t *testing.T) {
	h := newCounterHarness("🟢・Online: 3/18")
	h.followADM(t, &p21GrowingADM{content: "AdminLog started on 2026-09-24 at 08:08:14\n" + p21PlayerList("08:15:00")})
	h.live.set(started(0), nil)
	h.eval(t)
	h.waitName(t, "🟢・Online: 0/18")
	st := h.app.OnlineCounterStatus()
	if !st.Reading.Known || st.Reading.Count != 0 || st.Disagreement != nil || st.Held {
		t.Fatalf("a known zero: %+v", st)
	}
	in := healthyInputs()
	in.Pipeline.ProbeClassification = killfeed.ProbeSourceQuiet // the log is quiet
	in.Presence.OnlineCount = 0
	in.CounterStatus = &st
	got := evaluateRuntimeHealth(in)
	if got.State != HealthHealthy || got.PlayersOnline == nil || *got.PlayersOnline != 0 {
		t.Fatalf("quiet with a known empty server is healthy and reports 0: %+v", got)
	}

	// Quiet logs are only a problem when players are believed online or the count is unknown.
	in.Presence.OnlineCount = 2
	if got := evaluateRuntimeHealth(in); got.State != HealthDegraded {
		t.Fatalf("quiet while the ADM tracker has players is degraded: %+v", got)
	}
	in.Presence = killfeed.PresenceSnapshot{Presence: killfeed.PresenceEvidence{State: killfeed.PresenceUnknown}}
	in.CounterStatus = &onlineCounterStatus{}
	got = evaluateRuntimeHealth(in)
	if got.State != HealthDegraded || got.PlayersOnline != nil {
		t.Fatalf("quiet with an unknown count is degraded and reports no number: %+v", got)
	}
}

// A provider query that fails, and one that never answers before the evaluation is cancelled,
// are not a zero: the last known count is held, the status reports no count of its own, and
// the first fresh answer is shown again.
func TestP21FailedOrSlowProviderQueryIsHeldNeverZeroThenRecovers(t *testing.T) {
	h, gated, _ := p21TwoServers(t, "")
	gated.set(p21Started(19806451, 4), nil)
	h.eval(t)
	h.waitName(t, "🟢・Online: 4/18")

	gated.set(nitrado.GameserverLive{}, errors.New("nitrado 503"))
	h.eval(t)
	st := h.app.OnlineCounterStatus()
	if st.Reading.Known || !st.Held || st.LastKnown.Count != 4 || st.NitradoError == "" {
		t.Fatalf("a failed query is unknown and held at the last known 4: %+v", st)
	}

	// A slow answer: the evaluation's context ends first.
	gated.set(p21Started(19806451, 0), nil)
	entered, release := gated.hold()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.app.evaluateOnlineCounter(ctx, h.counter); close(done) }()
	<-entered
	cancel()
	<-done
	release()
	if st := h.app.OnlineCounterStatus(); st.Reading.Known || !st.Held {
		t.Fatalf("an answer that did not arrive is unknown, not the 0 it would have carried: %+v", st)
	}
	time.Sleep(30 * time.Millisecond)
	if got := h.renames(); len(got) != 1 {
		t.Fatalf("the channel keeps 4/18 through both failures, got %v", got)
	}
	in := healthyInputs()
	in.Presence = killfeed.PresenceSnapshot{Presence: killfeed.PresenceEvidence{State: killfeed.PresenceUnknown}}
	in.CounterStatus = ptrStatus(h.app.OnlineCounterStatus())
	if got := evaluateRuntimeHealth(in); got.PlayersOnline != nil || got.State != HealthDegraded || got.PlayersSource != counterSourceUnknown {
		t.Fatalf("status reports no count and says so: %+v", got)
	}

	// Fresh evidence: the next answer is shown.
	gated.set(p21Started(19806451, 1), nil)
	h.eval(t)
	h.waitName(t, "🟢・Online: 1/18")
	if st := h.app.OnlineCounterStatus(); !st.Reading.Known || st.Held {
		t.Fatalf("recovered: %+v", st)
	}
}

// After a restart of the bot nothing is known yet. The channel keeps the name it has (it is
// not rewritten to "?" or 0 while the start-up grace lasts), and the first real answer
// reconciles it.
func TestP21RestartKeepsTheChannelUntilFreshEvidence(t *testing.T) {
	h := newCounterHarness("🟢・Online: 5/18") // what the previous process left
	h.live.set(nitrado.GameserverLive{}, errors.New("nitrado not reachable yet"))
	h.eval(t)
	h.eval(t)
	time.Sleep(30 * time.Millisecond)
	if name, renames := h.channel.current(); name != "🟢・Online: 5/18" || renames != 0 {
		t.Fatalf("no rename before any evidence, got %q after %d renames", name, renames)
	}
	if st := h.app.OnlineCounterStatus(); st.Reading.Known || !st.Held || st.LastKnown.Known {
		t.Fatalf("unknown, held, and no count of this process's own: %+v", st)
	}
	h.live.set(started(2), nil)
	h.eval(t)
	h.waitName(t, "🟢・Online: 2/18")
}

// The bot loses the right to rename the channel. The count itself is still known; what failed
// is the edit. Health says which: the name asked for, the name last known to be on the channel,
// the fault class. The channel is not hammered, and a different channel ends the fault.
func TestP21LostEditPermissionSeparatesRequestedFromShownName(t *testing.T) {
	h := newCounterHarness("")
	h.live.set(started(5), nil)
	h.eval(t)
	h.waitName(t, "🟢・Online: 5/18")
	before := h.counter.Health()
	if before.RequestedName != "🟢・Online: 5/18" || before.LastName != "🟢・Online: 5/18" || before.RequestedAt == nil || before.State != "OK" {
		t.Fatalf("requested and shown agree while edits work: %+v", before)
	}

	h.channel.mu.Lock()
	h.channel.err = &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusForbidden}, Message: &discordgo.APIErrorMessage{Code: 50013}}
	h.channel.mu.Unlock()
	h.live.set(started(2), nil)
	h.eval(t)
	deadline := time.Now().Add(3 * time.Second)
	for h.counter.Health().State != "CONFIG_FAULT" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	fault := h.counter.Health()
	if fault.State != "CONFIG_FAULT" || fault.FaultClass != discord.CounterFaultMissingPermissions ||
		fault.RequestedName != "🟢・Online: 2/18" || fault.LastName != "🟢・Online: 5/18" || !fault.LastSuccessAt.Equal(before.LastSuccessAt) {
		t.Fatalf("asked for 2/18, the channel still shows 5/18 from the last successful edit: %+v", fault)
	}
	attempts := h.counter.UpdateErrors()
	for i := 0; i < 5; i++ {
		h.eval(t)
	}
	time.Sleep(30 * time.Millisecond)
	if h.counter.UpdateErrors() != attempts {
		t.Fatalf("a permission fault is not retried on every evaluation: %d -> %d", attempts, h.counter.UpdateErrors())
	}
	// The count is still known and reported; only the counter delivery is degraded.
	st := h.app.OnlineCounterStatus()
	in := healthyInputs()
	in.CounterStatus, in.Counter = &st, h.counter.Health()
	got := evaluateRuntimeHealth(in)
	if got.PlayersOnline == nil || *got.PlayersOnline != 2 || got.State != HealthDegraded || len(got.Reasons) != 1 ||
		!strings.Contains(got.Reasons[0], "online counter channel fault: "+discord.CounterFaultMissingPermissions) ||
		got.OnlineCounter.RequestedName != "🟢・Online: 2/18" || got.OnlineCounter.LastName != "🟢・Online: 5/18" {
		t.Fatalf("health = %+v", got)
	}

	// Recovery as the code has it today: the fault ends when a different channel is bound.
	h.channel.mu.Lock()
	h.channel.err = nil
	h.channel.mu.Unlock()
	h.counter.SetChannelID("vc-online-2")
	h.eval(t)
	h.waitName(t, "🟢・Online: 2/18")
	if after := h.counter.Health(); after.State != "OK" || after.FaultClass != "" || after.LastName != after.RequestedName {
		t.Fatalf("recovered: %+v", after)
	}
}
