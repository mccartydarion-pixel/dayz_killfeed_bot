package app

import (
	"testing"

	"github.com/yourname/dayz-killfeed/internal/discord"
)

// TestAutopilotJudgesAServerByItsOwnDeliveriesOnly: three customers' servers run in one process.
// One killfeed channel is deleted. Autopilot's evidence for that server holds the fault, and its
// evidence for the others holds only their own healthy record - whichever server delivered last.
// Read from the process totals, the other two had no evidence at all or the first one's fault.
func TestAutopilotJudgesAServerByItsOwnDeliveriesOnly(t *testing.T) {
	old := discord.Deliveries
	discord.Deliveries = &discord.DeliveryLedger{}
	t.Cleanup(func() { discord.Deliveries = old })

	const broken, healthy, other = int64(101), int64(102), int64(201)
	api := &scopeTestDiscord{}
	api.setFault("chan-broken", unknownChannelErr())
	scopes := map[int64]discord.DeliveryScope{}
	for _, id := range []int64{broken, healthy, other} {
		scopes[id] = discord.Deliveries.Activate(id)
	}
	channel := map[int64]string{broken: "chan-broken", healthy: "chan-healthy", other: "chan-other"}

	check := func(step string) {
		t.Helper()
		for id, wantFault := range map[int64]bool{broken: true, healthy: false, other: false} {
			got := autopilotDeliveries(id)
			if len(got) != 1 {
				t.Fatalf("%s: server %d must have exactly its own killfeed record, got %+v", step, id, got)
			}
			if got[0].ChannelID != channel[id] {
				t.Fatalf("%s: server %d was given channel %q, want its own %q", step, id, got[0].ChannelID, channel[id])
			}
			if fault := got[0].ConsecutiveFailures > 0; fault != wantFault {
				t.Fatalf("%s: server %d failing=%v, want %v (%+v)", step, id, fault, wantFault, got[0])
			}
		}
	}
	for _, order := range [][]int64{{broken, healthy, other}, {other, healthy, broken}, {healthy, broken, other}} {
		for _, id := range order {
			postKill(t, api, scopes[id], channel[id], "kill")
		}
		check("after a round ending with another server")
	}
	if got := autopilotDeliveries(999); len(got) != 0 {
		t.Fatalf("a server with no worker here has no delivery evidence, got %+v", got)
	}
	if got := autopilotDeliveries(0); len(got) != 0 {
		t.Fatalf("no server, no evidence, got %+v", got)
	}
}
