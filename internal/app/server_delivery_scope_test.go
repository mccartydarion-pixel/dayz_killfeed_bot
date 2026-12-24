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
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// scopeTestDiscord is a fake Discord whose channels can each refuse posts.
type scopeTestDiscord struct {
	mu     sync.Mutex
	faults map[string]error
	n      int
}

func (f *scopeTestDiscord) setFault(channel string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.faults == nil {
		f.faults = map[string]error{}
	}
	if err == nil {
		delete(f.faults, channel)
		return
	}
	f.faults[channel] = err
}

func (f *scopeTestDiscord) ChannelMessagesBulkDelete(string, []string, ...discordgo.RequestOption) error {
	return nil
}

func (f *scopeTestDiscord) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.faults[channelID]; err != nil {
		return nil, err
	}
	f.n++
	return &discordgo.Message{ID: "m" + strings.Repeat("x", f.n), Embeds: data.Embeds}, nil
}

func unknownChannelErr() error {
	return &discordgo.RESTError{Response: &http.Response{StatusCode: 404, Header: http.Header{}}, Message: &discordgo.APIErrorMessage{Code: 10003}}
}

// postKill runs one server's kill feed exactly as its worker does - bound to the
// server's delivery scope - through a full Run, including the shutdown flush.
func postKill(t *testing.T, api *scopeTestDiscord, scope discord.DeliveryScope, channel, title string) {
	t.Helper()
	feed := discord.NewRotatingFeed(api, nil, "", func(*discord.GuildSetup) string { return "" }, time.Hour, rotatingFeedBatchSize)
	feed.SetRouteChannelResolver(func() string { return channel })
	feed.SetDeliveryScope(scope)
	feed.Enqueue(&discordgo.MessageEmbed{Title: title})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	feed.Run(ctx)
}

// TestServerHealthUsesOnlyItsOwnDeliveryEvidence: two servers A and B of one guild in one
// process, then a server of a second guild. A's killfeed channel is permanently broken and B's
// works. Runtime health and the owner-facing server status must show A degraded with only A's
// channel, and B (and the other guild's server) healthy - whichever delivered last.
func TestServerHealthUsesOnlyItsOwnDeliveryEvidence(t *testing.T) {
	old := discord.Deliveries
	discord.Deliveries = &discord.DeliveryLedger{}
	t.Cleanup(func() { discord.Deliveries = old })

	const serverA, serverB, serverC = int64(101), int64(102), int64(201)
	api := &scopeTestDiscord{}
	api.setFault("chan-A", unknownChannelErr())
	scopeA, scopeB, scopeC := discord.Deliveries.Activate(serverA), discord.Deliveries.Activate(serverB), discord.Deliveries.Activate(serverC)
	a := &App{}
	now := time.Now()

	status := func(serverID int64) serverStatusResponse {
		return buildServerStatus(serverStatusInputs{Now: now, Served: true, RuntimeReady: true, DiscordConnected: true,
			Fact:       repository.FleetFact{InstallationID: serverID * 10, Status: repository.InstallationReady, ServerID: serverID, ServerActive: true, BotInstalled: true},
			Runtime:    serverRuntime{WorkerRunning: true, SourceState: killfeed.ADMHealthy, LastCycleAt: &now},
			Deliveries: discord.Deliveries.SnapshotServer(serverID)})
	}
	// evaluated is the health verdict for a server whose worker is otherwise healthy, given the
	// delivery evidence the runtime status handler reads for it.
	evaluated := func(serverID int64) RuntimeHealth {
		in := healthyInputs()
		in.Now = time.Now()
		in.Deliveries = a.runtimeHealth(serverID, "BOUND").Deliveries
		return evaluateRuntimeHealth(in)
	}
	check := func(step string) {
		t.Helper()
		hA := a.runtimeHealth(serverA, "BOUND")
		if len(hA.Deliveries) != 1 || hA.Deliveries[0].ServerID != serverA || hA.Deliveries[0].ChannelID != "chan-A" || hA.Deliveries[0].State() != discord.DeliveryConfigFault {
			t.Fatalf("%s: server A health must hold only its own failing record, got %+v", step, hA.Deliveries)
		}
		if hA.LastDiscordDeliveryAt != nil {
			t.Fatalf("%s: server A never delivered; it must not borrow a delivery time: %v", step, *hA.LastDiscordDeliveryAt)
		}
		if eA := evaluated(serverA); eA.State != HealthDegraded || !strings.Contains(strings.Join(eA.Reasons, "|"), "KILLFEED delivery configuration fault") {
			t.Fatalf("%s: server A with an otherwise healthy worker must be DEGRADED by its own fault, got %s %v", step, eA.State, eA.Reasons)
		}
		for _, id := range []int64{serverB, serverC} {
			h := a.runtimeHealth(id, "BOUND")
			if strings.Contains(strings.Join(h.Reasons, "|"), "delivery") || h.FailedDeliveries != 0 {
				t.Fatalf("%s: server %d must carry no delivery fault, reasons=%v failed=%d", step, id, h.Reasons, h.FailedDeliveries)
			}
			if e := evaluated(id); e.State != HealthHealthy {
				t.Fatalf("%s: server %d with a healthy worker must be HEALTHY, got %s %v", step, id, e.State, e.Reasons)
			}
			for _, d := range h.Deliveries {
				if d.ServerID != id || d.ChannelID == "chan-A" || d.LastError != "" {
					t.Fatalf("%s: server %d health leaked another server's record: %+v", step, id, d)
				}
			}
		}
		sA := status(serverA)
		if sA.Feed.State != "DEGRADED" || len(sA.Discord.Problems) != 1 || sA.Discord.Problems[0].ChannelID == nil || *sA.Discord.Problems[0].ChannelID != "chan-A" ||
			sA.Discord.Problems[0].Problem != "CHANNEL_OR_PERMISSION" || sA.LastKillPostedAt != nil || sA.Discord.Killfeed.State != discord.DeliveryConfigFault || sA.Discord.Killfeed.Accepted != 0 {
			t.Fatalf("%s: server A status: feed=%+v discord=%+v lastPosted=%v", step, sA.Feed, sA.Discord, sA.LastKillPostedAt)
		}
	}

	postKill(t, api, scopeA, "chan-A", "a1")
	if s := status(serverB); len(s.Discord.Problems) != 0 || s.Discord.Killfeed.State != "UNKNOWN" || s.LastKillPostedAt != nil {
		t.Fatalf("server B has no evidence yet: it must be unknown, not failing and not healthy: %+v", s.Discord)
	}
	postKill(t, api, scopeB, "chan-B", "b1") // B succeeds after A's fault
	check("A fault then B success")
	if s := status(serverB); len(s.Discord.Problems) != 0 || s.Discord.Killfeed.State != "OK" || s.Discord.Killfeed.Accepted != 1 || s.LastKillPostedAt == nil {
		t.Fatalf("server B must be healthy on its own delivery: %+v", s.Discord)
	}
	postKill(t, api, scopeC, "chan-C", "c1") // a second guild's server delivers
	postKill(t, api, scopeA, "chan-A", "a2") // and A fails last
	check("second guild, A fails last")
	postKill(t, api, scopeB, "chan-B", "b2")
	check("B succeeds last")

	// A is repaired: it recovers on its own delivery, and nobody else changes.
	api.setFault("chan-A", nil)
	postKill(t, api, scopeA, "chan-A", "a3")
	if s := status(serverA); len(s.Discord.Problems) != 0 || s.Discord.Killfeed.State != "OK" || s.Discord.Killfeed.Accepted != 1 || s.Discord.Killfeed.Failed != 2 || s.LastKillPostedAt == nil {
		t.Fatalf("server A after repair: %+v", s.Discord)
	}
	if e := evaluated(serverA); e.State != HealthHealthy {
		t.Fatalf("server A after repair must be HEALTHY: %s %v", e.State, e.Reasons)
	}

	// A record without a server binding never reaches a server's answer.
	discord.Deliveries.RecordFailure("VERIFIED_ROLE", errors.New("timeout"))
	for _, id := range []int64{serverA, serverB, serverC} {
		h := a.runtimeHealth(id, "BOUND")
		if strings.Contains(strings.Join(h.Reasons, "|"), "VERIFIED_ROLE") || len(status(id).Discord.Problems) != 0 {
			t.Fatalf("server %d: an unbound record changed a server's state: %v", id, h.Reasons)
		}
		if len(h.GuildDeliveries) != 1 || h.GuildDeliveries[0].Route != "VERIFIED_ROLE" {
			t.Fatalf("server %d: unbound records are listed separately: %+v", id, h.GuildDeliveries)
		}
	}

	// A's worker stops: no evidence is left, which is unknown - never healthy.
	discord.Deliveries.Retire(scopeA)
	if s := status(serverA); s.Discord.Killfeed.State != "UNKNOWN" || s.LastKillPostedAt != nil || len(s.Discord.Problems) != 0 {
		t.Fatalf("stopped server A must have no delivery evidence: %+v", s.Discord)
	}
}

// TestBuildServerStatusIgnoresAnotherServersRecord: even if a caller hands over a record bound
// to another server, the response does not describe this server with it.
func TestBuildServerStatusIgnoresAnotherServersRecord(t *testing.T) {
	now := time.Now()
	out := buildServerStatus(serverStatusInputs{Now: now, Served: true, RuntimeReady: true, DiscordConnected: true,
		Fact:    repository.FleetFact{InstallationID: 1, Status: repository.InstallationReady, ServerID: 101, ServerActive: true, BotInstalled: true},
		Runtime: serverRuntime{WorkerRunning: true, SourceState: killfeed.ADMHealthy, LastCycleAt: &now},
		Deliveries: []discord.RouteDelivery{{Route: "KILLFEED", ServerID: 102, ChannelID: "other", Failed: 3, ConsecutiveFailures: 3,
			LastErrorClass: discord.DeliveryConfigFault, LastFailureAt: now}}})
	if len(out.Discord.Problems) != 0 || out.Discord.Killfeed.State != "UNKNOWN" {
		t.Fatalf("another server's record must be ignored: %+v", out.Discord)
	}
}
