package app

import (
	"net/http"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
)

// Phase 2.2, section 5: one server's counter is never another server's evidence.
//
// Reproduction (it uses nothing Phase 2.2 added). The process runs the public counter for
// server 11 and a guild counter for server 22 of another Discord server. The guild counter's
// channel was deleted; the public counter keeps renaming successfully. On the baseline the
// health of EVERY server reported the public counter: server 22 looked fine while its channel
// was gone, and the public counter's success stood for it.
func TestP22CounterHealthIsTheCounterThatShowsTheServer(t *testing.T) {
	publicChannel := &fakeVoiceChannel{name: "", edited: make(chan string, 16)}
	public := discord.NewVoiceChannelCounter(publicChannel, "vc-public")
	public.SetDebounce(0)
	public.SetMinRenameInterval(0)
	gone := &fakeVoiceChannel{name: "", edited: make(chan string, 16),
		err: &discordgo.RESTError{Response: &http.Response{StatusCode: 404}, Message: &discordgo.APIErrorMessage{Code: 10003}}}
	guild := discord.NewVoiceChannelCounter(gone, "vc-guild")
	guild.SetDebounce(0)
	guild.SetMinRenameInterval(0)

	a := &App{onlineCounter: public}
	a.publicCounterServerID = 11
	l := a.counterLoop()
	l.mu.Lock()
	l.guilds[5] = &guildCounter{guildRowID: 5, serverID: 22, counter: guild}
	l.mu.Unlock()

	if err := public.Reconcile(discord.CounterReading{Count: 3, Slots: 18, Known: true}); err != nil {
		t.Fatal(err)
	}
	_ = guild.Reconcile(discord.CounterReading{Count: 1, Slots: 18, Known: true})
	if !guild.Faulted() || public.Faulted() {
		t.Fatal("setup: the guild counter is faulted, the public one is not")
	}

	own := a.runtimeHealth(11, "BOUND")
	if own.OnlineCounter.ChannelID != "vc-public" || own.OnlineCounter.State != "OK" || strings.Contains(strings.Join(own.Reasons, " "), "online counter") {
		t.Errorf("the public server reports its own healthy counter: %+v reasons=%v", own.OnlineCounter, own.Reasons)
	}
	other := a.runtimeHealth(22, "BOUND")
	if other.OnlineCounter.ChannelID != "vc-guild" || other.OnlineCounter.State != "CONFIG_FAULT" || other.OnlineCounter.FaultClass != discord.CounterFaultUnknownChannel {
		t.Errorf("server 22 must report ITS counter, which is faulted; got %+v", other.OnlineCounter)
	}
	// (No worker runs in this test, so the overall state is UNKNOWN and its reasons say so; with
	// a worker the fault is a DEGRADED reason of server 22 and of no other server - see
	// TestP22CounterFaultDegradesOnlyItsOwnServer.)
	if other.LastDiscordDeliveryAt != nil {
		t.Errorf("the public counter's rename is not a delivery of server 22: %v", *other.LastDiscordDeliveryAt)
	}
	// A server no counter shows reports no counter at all.
	none := a.runtimeHealth(33, "BOUND")
	if none.OnlineCounter.ChannelID != "" || none.OnlineCounter.State != "UNBOUND" || !none.OnlineCounter.LastSuccessAt.IsZero() {
		t.Errorf("a server without a counter must not show another server's: %+v", none.OnlineCounter)
	}
}

func TestP22CounterFaultDegradesOnlyItsOwnServer(t *testing.T) {
	faulted := discord.CounterHealth{State: "CONFIG_FAULT", FaultClass: discord.CounterFaultUnknownChannel, ChannelID: "vc-guild"}
	owner := evaluateRuntimeHealth(healthInputs{Binding: "BOUND", WorkerFound: true, Counter: faulted, CounterOwned: true})
	if !strings.Contains(strings.Join(owner.Reasons, " "), "online counter channel fault: UNKNOWN_CHANNEL") {
		t.Fatalf("the server whose counter is faulted says so: %v", owner.Reasons)
	}
	bystander := evaluateRuntimeHealth(healthInputs{Binding: "BOUND", WorkerFound: true, Counter: discord.CounterHealth{State: "UNBOUND"}})
	if strings.Contains(strings.Join(bystander.Reasons, " "), "online counter") {
		t.Fatalf("a server no counter shows is not degraded by a counter: %v", bystander.Reasons)
	}
}
