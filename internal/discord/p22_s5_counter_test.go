package discord

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Phase 2.2, section 5: the ONLINE_COUNTER voice channel. The first three tests are the
// baseline reproductions (they use nothing Phase 2.2 added, so they compile and fail before
// the fix); the rest pin the new behaviour.

// p22Voice is a fake Discord for the voice counter: per-channel names and errors, a count of
// every call, and a gate that holds a rename in flight until the test releases it.
type p22Voice struct {
	mu      sync.Mutex
	names   map[string]string
	fail    map[string]error
	edits   map[string]int
	reads   map[string]int
	guild   string
	hold    chan struct{} // when set, a rename waits here after it was counted
	entered chan string   // receives the channel id of a rename that is waiting
	kind    map[string]discordgo.ChannelType
}

func newP22Voice() *p22Voice {
	return &p22Voice{names: map[string]string{}, fail: map[string]error{}, edits: map[string]int{}, reads: map[string]int{}, guild: "g1", kind: map[string]discordgo.ChannelType{}}
}

func (f *p22Voice) ChannelEdit(channelID string, data *discordgo.ChannelEdit) (*discordgo.Channel, error) {
	f.mu.Lock()
	f.edits[channelID]++
	hold, entered := f.hold, f.entered
	f.mu.Unlock()
	if hold != nil {
		if entered != nil {
			entered <- channelID
		}
		<-hold
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail[channelID]; err != nil {
		return nil, err
	}
	f.names[channelID] = data.Name
	return &discordgo.Channel{ID: channelID, Name: data.Name}, nil
}

func (f *p22Voice) Channel(channelID string) (*discordgo.Channel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads[channelID]++
	if err := f.fail[channelID]; err != nil {
		return nil, err
	}
	kind, ok := f.kind[channelID]
	if !ok {
		kind = discordgo.ChannelTypeGuildVoice
	}
	return &discordgo.Channel{ID: channelID, GuildID: f.guild, Name: f.names[channelID], Type: kind}, nil
}

func (f *p22Voice) setFail(channelID string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.fail, channelID)
		return
	}
	f.fail[channelID] = err
}

func (f *p22Voice) name(channelID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.names[channelID]
}

func (f *p22Voice) editCount(channelID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.edits[channelID]
}

func (f *p22Voice) calls(channelID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.edits[channelID] + f.reads[channelID]
}

func p22Counter(f *p22Voice, channelID string) *VoiceChannelCounter {
	c := NewVoiceChannelCounter(f, channelID)
	c.debounce, c.minInterval = 0, 0
	c.SetGuildID(f.guild)
	return c
}

// p22RetryNow asks for an immediate retry where the build has one (the baseline does not).
func p22RetryNow(c *VoiceChannelCounter) {
	if r, ok := any(c).(interface{ RetryNow() bool }); ok {
		r.RetryNow()
	}
}

func p22WaitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// A rename of the old channel is still in flight when the route moves the counter to a new
// channel, and Discord then refuses the old one (403). That refusal is about a channel the
// counter no longer uses: it must not fault the new binding, which would stop the new channel
// from ever being renamed.
func TestP22LateRefusalForThePreviousChannelDoesNotFaultTheNewOne(t *testing.T) {
	f := newP22Voice()
	f.hold, f.entered = make(chan struct{}), make(chan string, 1)
	c := p22Counter(f, "vc-old")
	c.Publish(known(3))
	done := make(chan struct{})
	go func() { c.flush(); close(done) }()
	<-f.entered // the rename of vc-old is in flight

	c.SetChannelID("vc-new")
	f.setFail("vc-old", restErr(403, 50013, ""))
	close(f.hold)
	<-done
	f.mu.Lock()
	f.hold, f.entered = nil, nil
	f.mu.Unlock()

	if c.Faulted() {
		t.Fatalf("a late refusal for the previous channel faulted the new binding: %+v", c.Health())
	}
	c.Publish(known(4))
	c.flush()
	if got := f.name("vc-new"); got != known(4).Name() {
		t.Fatalf("the new channel must be renamed, shows %q", got)
	}
}

// The same race with a late SUCCESS: the old channel was renamed, the new one was not. The
// counter must not believe the new channel already shows that name (it would then skip the
// rename as "no change" for as long as the count stays the same).
func TestP22LateSuccessForThePreviousChannelIsNotTheNewChannelsName(t *testing.T) {
	f := newP22Voice()
	f.hold, f.entered = make(chan struct{}), make(chan string, 1)
	c := p22Counter(f, "vc-old")
	c.Publish(known(3))
	done := make(chan struct{})
	go func() { c.flush(); close(done) }()
	<-f.entered

	c.SetChannelID("vc-new")
	close(f.hold)
	<-done
	f.mu.Lock()
	f.hold, f.entered = nil, nil
	f.mu.Unlock()

	if got := c.LastName(); got != "" {
		t.Fatalf("the new binding's name is unknown until it is read or set, got %q", got)
	}
	c.Publish(known(3)) // the same count, now for the new channel
	c.flush()
	if got := f.name("vc-new"); got != known(3).Name() {
		t.Fatalf("the new channel must be renamed to the current count, shows %q", got)
	}
}

// The bot loses Manage Channels on the counter channel, the owner grants it again and confirms
// the repair. The same channel must work again without being re-created or re-mapped. (On the
// baseline a fault ended only when a DIFFERENT channel was bound.)
func TestP22PermissionFaultRecoversOnTheSameChannelAfterRepair(t *testing.T) {
	f := newP22Voice()
	c := p22Counter(f, "vc-1")
	f.setFail("vc-1", restErr(403, 50013, ""))
	c.Publish(known(2))
	c.flush()
	if !c.Faulted() {
		t.Fatal("setup: a 403 faults the channel")
	}

	f.setFail("vc-1", nil) // permission granted in Discord
	p22RetryNow(c)         // the owner confirmed the repair
	c.Publish(known(2))
	p22WaitFor(t, "the repaired channel to be renamed", func() bool { return f.name("vc-1") == known(2).Name() })
	if c.Faulted() {
		t.Fatalf("a verified rename of the bound channel ends its fault: %+v", c.Health())
	}
}

// A faulted channel is probed, not hammered: nothing between probes, one attempt per interval,
// and an unchanged name does not stop a due probe.
func TestP22FaultedCounterIsProbedAtABoundedRate(t *testing.T) {
	f := newP22Voice()
	c := p22Counter(f, "vc-1")
	c.faultProbeInterval = time.Hour
	var faults int
	var mu sync.Mutex
	c.OnFault(func(string, string) { mu.Lock(); faults++; mu.Unlock() })
	f.setFail("vc-1", unknownChannelErr())
	c.Publish(known(5))
	c.flush()
	before := f.calls("vc-1")
	for i := 0; i < 200; i++ {
		c.Publish(known(5 + i%3))
		_ = c.Reconcile(known(5))
	}
	time.Sleep(20 * time.Millisecond)
	if got := f.calls("vc-1"); got != before {
		t.Fatalf("a faulted channel got %d Discord calls between probes", got-before)
	}
	h := c.Health()
	if h.State != "CONFIG_FAULT" || h.FaultClass != CounterFaultUnknownChannel || h.FaultReason != ChannelReasonNotFound || h.NextProbeAt == nil || !h.NextProbeAt.After(time.Now()) {
		t.Fatalf("health = %+v", h)
	}

	// A probe is due; the channel is still gone: one attempt, the fault and its time unchanged,
	// no second alert.
	faultAt := h.FaultAt
	c.mu.Lock()
	c.faultAt = time.Now().Add(-2 * time.Hour)
	faultAt = c.faultAt
	c.mu.Unlock()
	if err := c.Reconcile(known(5)); err == nil {
		t.Fatal("the probe of a missing channel reports the refusal")
	}
	if got := f.calls("vc-1"); got != before+1 {
		t.Fatalf("one probe is one Discord call, got %d", got-before)
	}
	_ = c.Reconcile(known(5))
	c.Publish(known(6))
	time.Sleep(20 * time.Millisecond)
	if got := f.calls("vc-1"); got != before+1 {
		t.Fatalf("after a failed probe the next one waits a full interval, got %d calls", got-before)
	}
	if h := c.Health(); !h.FaultAt.Equal(faultAt) || h.State != "CONFIG_FAULT" || h.LastProbeAt == nil {
		t.Fatalf("a failed probe leaves the fault as it was: %+v", h)
	}
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if faults != 1 {
		t.Fatalf("the fault was reported %d times, want once", faults)
	}
}

// The due probe goes out although the wanted name equals the last known name, and a channel
// that already shows it is verified by the read alone: the fault ends without a rename.
func TestP22UnchangedNameDoesNotPreventADueProbe(t *testing.T) {
	f := newP22Voice()
	c := p22Counter(f, "vc-1")
	c.Publish(known(7))
	c.flush()
	if c.LastName() != known(7).Name() {
		t.Fatal("setup: the channel shows the count")
	}
	// The channel becomes unreadable while the count stays 7.
	f.setFail("vc-1", restErr(403, 50001, ""))
	c.Publish(known(8))
	c.flush()
	if !c.Faulted() {
		t.Fatal("setup: faulted")
	}
	f.mu.Lock()
	f.names["vc-1"] = known(7).Name() // what the channel really shows
	f.mu.Unlock()
	f.setFail("vc-1", nil)
	edits := f.editCount("vc-1")

	c.RetryNow()
	c.Publish(known(7)) // the same name the counter last knew
	p22WaitFor(t, "the probe to verify the channel", func() bool { return !c.Faulted() })
	if f.editCount("vc-1") != edits {
		t.Fatal("a channel that already shows the wanted name is verified without a rename")
	}
	if c.LastName() != known(7).Name() {
		t.Fatalf("the verified name is recorded, got %q", c.LastName())
	}
}

// Only a verified success on the channel that is bound now ends the fault: a probe that finds
// the channel replaced by a text channel, or owned by another guild, keeps it.
func TestP22ProbeValidatesOwnershipBeforeItWrites(t *testing.T) {
	f := newP22Voice()
	c := p22Counter(f, "vc-1")
	f.setFail("vc-1", restErr(403, 50013, ""))
	c.Publish(known(1))
	c.flush()
	f.setFail("vc-1", nil)
	f.mu.Lock()
	f.kind["vc-1"] = discordgo.ChannelTypeGuildText
	f.mu.Unlock()
	edits := f.editCount("vc-1")
	c.RetryNow()
	_ = c.Reconcile(known(1))
	if !c.Faulted() || c.Health().FaultClass != CounterFaultWrongType || f.editCount("vc-1") != edits {
		t.Fatalf("a channel of the wrong type is not renamed: %+v edits=%d", c.Health(), f.editCount("vc-1")-edits)
	}
	f.mu.Lock()
	delete(f.kind, "vc-1")
	f.guild = "another-guild"
	f.mu.Unlock()
	c.RetryNow()
	_ = c.Reconcile(known(1))
	if !c.Faulted() || c.Health().FaultClass != CounterFaultNotOwned || f.editCount("vc-1") != edits {
		t.Fatalf("a channel of another guild is not renamed: %+v", c.Health())
	}
}

// Two counters (two guilds, or the public counter and a guild's): one renames successfully
// while the other is faulted. The success is not the other's.
func TestP22ASuccessfulRenameElsewhereDoesNotClearAFault(t *testing.T) {
	f := newP22Voice()
	a, b := p22Counter(f, "vc-a"), p22Counter(f, "vc-b")
	f.setFail("vc-b", unknownChannelErr())
	a.Publish(known(1))
	a.flush()
	b.Publish(known(9))
	b.flush()
	for i := 2; i < 6; i++ {
		a.Publish(known(i))
		a.flush()
	}
	if a.Faulted() || f.name("vc-a") != known(5).Name() {
		t.Fatalf("the healthy counter keeps working: %q", f.name("vc-a"))
	}
	if h := b.Health(); !b.Faulted() || h.FaultChannelID != "vc-b" || h.LastSuccessAt != (time.Time{}) {
		t.Fatalf("the faulted counter stays faulted and records no success: %+v", h)
	}
}

// A rename waiting for its spacing belongs to the server and worker generation that produced
// it. When the counter starts showing another server, or the worker restarts, it is dropped:
// the number of the previous server is never written afterwards.
func TestP22QueuedRenameIsDroppedWhenTheServerOrGenerationChanges(t *testing.T) {
	for _, tc := range []struct {
		name string
		next CounterCorrelation
		drop bool
	}{
		{"another server", CounterCorrelation{GuildRowID: 7, ServerID: 2, Generation: 1}, true},
		{"the same server after its worker restarted", CounterCorrelation{GuildRowID: 7, ServerID: 1, Generation: 2}, true},
		{"the same server and generation", CounterCorrelation{GuildRowID: 7, ServerID: 1, Generation: 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newP22Voice()
			c := p22Counter(f, "vc-1")
			c.debounce = 40 * time.Millisecond
			c.SetCorrelation(CounterCorrelation{GuildRowID: 7, ServerID: 1, Generation: 1})
			c.Publish(known(12)) // waits for its debounce
			c.SetCorrelation(tc.next)
			time.Sleep(120 * time.Millisecond)
			renamed := f.name("vc-1") == known(12).Name()
			if renamed == tc.drop {
				t.Fatalf("queued rename written=%v, want dropped=%v", renamed, tc.drop)
			}
			if h := c.Health(); h.ServerID != tc.next.ServerID || h.Generation != tc.next.Generation || h.GuildRowID != 7 || h.BindingRevision != 0 {
				t.Fatalf("health correlation = %+v", h)
			}
		})
	}
}

// Every rename, success or failure, is logged with the channel, the binding revision and the
// scope, server and generation that produced it - and a late response is logged as discarded.
func TestP22CounterEditsAreCorrelatedInLogs(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)

	f := newP22Voice()
	c := p22Counter(f, "vc-1")
	c.SetCorrelation(CounterCorrelation{GuildRowID: 7, ServerID: 3, Generation: 9})
	c.Publish(known(1))
	c.flush()
	c.SetChannelID("vc-2")
	f.setFail("vc-2", restErr(500, 0, ""))
	c.Publish(known(2))
	c.flush()
	out := logs.String()
	for _, want := range []string{
		"event=channel_edit_success", "channel_id=vc-1", "binding_revision=0", "guild_row_id=7", "server_id=3", "generation=9", "guild_id=g1",
		"event=channel_edit_failed", "channel_id=vc-2", "binding_revision=1",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("log lacks %q:\n%s", want, out)
		}
	}
}

// Stop is a binding change too: a rename in flight when the route was removed records nothing.
func TestP22LateResponseAfterStopIsDiscarded(t *testing.T) {
	f := newP22Voice()
	f.hold, f.entered = make(chan struct{}), make(chan string, 1)
	c := p22Counter(f, "vc-1")
	c.Publish(known(3))
	done := make(chan struct{})
	go func() { c.flush(); close(done) }()
	<-f.entered
	c.Stop()
	f.setFail("vc-1", unknownChannelErr())
	close(f.hold)
	<-done
	if h := c.Health(); h.FaultClass != "" || h.FailedAttempts != 0 || h.State != "UNBOUND" {
		t.Fatalf("a stopped counter records nothing from a late answer: %+v", h)
	}
	if c.RetryNow() {
		t.Fatal("a stopped counter has nothing to retry")
	}
}

// What the channel name can say: a confirmed zero is a number, an unavailable count is "?",
// and neither is ever the other.
func TestP22ConfirmedZeroAndUnavailableAreDifferentNames(t *testing.T) {
	zero, unknown := CounterReading{Count: 0, Slots: 18, Known: true}, CounterReading{Slots: 18}
	if zero.Name() == unknown.Name() || !strings.Contains(zero.Name(), "0/18") || !strings.Contains(unknown.Name(), "?/18") {
		t.Fatalf("zero=%q unknown=%q", zero.Name(), unknown.Name())
	}
	if n, known := ParseOnlineCounterName(zero.Name()); !known || n != 0 {
		t.Fatal("a confirmed zero reads back as a known 0")
	}
	if _, known := ParseOnlineCounterName(unknown.Name()); known {
		t.Fatal("an unavailable count never reads back as a number")
	}
	f := newP22Voice()
	c := p22Counter(f, "vc-1")
	c.Publish(known(4))
	c.flush()
	c.Publish(unknown)
	c.flush()
	if f.name("vc-1") != unknown.Name() || c.LastPublished() != 4 {
		t.Fatalf("unknown is shown as unknown and the last KNOWN count is kept apart: name=%q last=%d", f.name("vc-1"), c.LastPublished())
	}
}

func TestP22CounterChannelPermissions(t *testing.T) {
	all := int64(discordgo.PermissionViewChannel | discordgo.PermissionVoiceConnect | discordgo.PermissionManageChannels)
	if got := counterChannelMissing(all); len(got) != 0 {
		t.Fatalf("nothing is missing: %v", got)
	}
	if got := counterChannelMissing(all &^ discordgo.PermissionManageChannels); len(got) != 1 || got[0] != "Manage Channels" {
		t.Fatalf("missing = %v", got)
	}
	if got := counterChannelMissing(0); len(got) != 3 {
		t.Fatalf("missing = %v", got)
	}
}
