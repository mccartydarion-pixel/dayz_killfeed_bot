package app

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// B01 (core optimization audit): the two legacy consumers of delivery health -
// the runtime status health block (runtime_status.go) and the owner-facing
// server status (saas_api_server_status.go) - keep the keys and JSON types they
// had before delivery health was kept per server, and each answer for a server
// is built from that server's records only.

func jsonObject(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%v in %s", err, raw)
	}
	return out
}

func jsonKind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "bool"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return "other"
}

func requireKeys(t *testing.T, where string, got map[string]any, want map[string]string) {
	t.Helper()
	for key, kinds := range want {
		v, ok := got[key]
		if !ok {
			t.Errorf("%s: legacy key %q is missing (have %v)", where, key, keysOf(got))
			continue
		}
		if !strings.Contains("|"+kinds+"|", "|"+jsonKind(v)+"|") {
			t.Errorf("%s: legacy key %q changed type: want %s, got %s", where, key, kinds, jsonKind(v))
		}
	}
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestLegacyDeliveryConsumersKeepTheirKeysPerServer(t *testing.T) {
	old := discord.Deliveries
	discord.Deliveries = &discord.DeliveryLedger{}
	t.Cleanup(func() { discord.Deliveries = old })

	const serverA, serverB = int64(101), int64(102)
	api := &scopeTestDiscord{}
	api.setFault("chan-A", unknownChannelErr())
	scopeA, scopeB := discord.Deliveries.Activate(serverA), discord.Deliveries.Activate(serverB)
	postKill(t, api, scopeA, "chan-A", "a1")
	postKill(t, api, scopeB, "chan-B", "b1")
	discord.Deliveries.RecordFailure("VERIFIED_ROLE", errors.New("timeout")) // unscoped: stays unassigned

	a := &App{}
	now := time.Now()

	// Consumer 1: runtime status health (GET /api/runtime/status -> health).
	for _, id := range []int64{serverA, serverB} {
		health := jsonObject(t, a.runtimeHealth(id, "BOUND"))
		requireKeys(t, "runtime health", health, map[string]string{
			"state": "string", "reasons": "array", "installationBinding": "string",
			"lastDiscordDeliveryAt": "string|null", "failedDeliveries": "number", "deliveries": "array",
			"onlineCounter": "object", "pendingEvents": "number|null", "droppedEvents": "number|null",
		})
		rows, _ := health["deliveries"].([]any)
		if len(rows) != 1 {
			t.Fatalf("server %d: want exactly its own KILLFEED record, got %v", id, rows)
		}
		row, _ := rows[0].(map[string]any)
		requireKeys(t, "runtime health delivery", row, map[string]string{
			"route": "string", "delivered": "number", "failed": "number", "consecutive_failures": "number", "channel_id": "string",
		})
		if row["server_id"] != float64(id) {
			t.Fatalf("server %d: the record must name its own server, got %v", id, row["server_id"])
		}
		raw, _ := json.Marshal(rows)
		other := "chan-B"
		if id == serverB {
			other = "chan-A"
		}
		if strings.Contains(string(raw), other) || strings.Contains(string(raw), "VERIFIED_ROLE") {
			t.Fatalf("server %d: another server's channel or an unscoped record is in its deliveries: %s", id, raw)
		}
	}
	healthA, healthB := a.runtimeHealth(serverA, "BOUND"), a.runtimeHealth(serverB, "BOUND")
	if healthA.FailedDeliveries != 1 || healthA.LastDiscordDeliveryAt != nil {
		t.Fatalf("server A: one failed delivery of its own and no delivery time, got failed=%d last=%v", healthA.FailedDeliveries, healthA.LastDiscordDeliveryAt)
	}
	if healthB.FailedDeliveries != 0 || healthB.LastDiscordDeliveryAt == nil {
		t.Fatalf("server B: no failure and its own delivery time, got failed=%d last=%v", healthB.FailedDeliveries, healthB.LastDiscordDeliveryAt)
	}
	if len(healthA.GuildDeliveries) != 1 || healthA.GuildDeliveries[0].ServerID != 0 || healthA.GuildDeliveries[0].Route != "VERIFIED_ROLE" {
		t.Fatalf("the unscoped record must stay unassigned, listed apart: %+v", healthA.GuildDeliveries)
	}

	// Consumer 2: owner-facing server status (GET .../admin/server-status).
	status := func(serverID int64) map[string]any {
		return jsonObject(t, buildServerStatus(serverStatusInputs{Now: now, Served: true, RuntimeReady: true, DiscordConnected: true,
			Fact:       repository.FleetFact{InstallationID: serverID * 10, Status: repository.InstallationReady, ServerID: serverID, ServerActive: true, BotInstalled: true},
			Runtime:    serverRuntime{WorkerRunning: true, SourceState: killfeed.ADMHealthy, LastCycleAt: &now},
			Deliveries: discord.Deliveries.SnapshotServer(serverID)}))
	}
	sA, sB := status(serverA), status(serverB)
	for name, s := range map[string]map[string]any{"A": sA, "B": sB} {
		requireKeys(t, "server status "+name, s, map[string]string{
			"installationId": "number", "serverId": "number|null", "serverName": "string|null", "checkedAt": "string",
			"feed": "object", "lastLogCheckAt": "string|null", "lastLogLineAt": "string|null", "lastKillAt": "string|null",
			"lastKillPostedAt": "string|null", "players": "object", "nitrado": "object", "discord": "object",
			"positionLogging": "object", "mapRotation": "object|null",
		})
		d, _ := s["discord"].(map[string]any)
		requireKeys(t, "server status "+name+" discord", d, map[string]string{"reachable": "bool", "botInGuild": "bool", "problems": "array"})
	}
	problemsA, _ := sA["discord"].(map[string]any)["problems"].([]any)
	if len(problemsA) != 1 {
		t.Fatalf("server A must list its own problem: %v", sA["discord"])
	}
	requireKeys(t, "server status problem", problemsA[0].(map[string]any), map[string]string{
		"feed": "string", "problem": "string", "channelId": "string|null", "since": "string|null"})
	if rawB, _ := json.Marshal(sB); strings.Contains(string(rawB), "chan-A") || sB["lastKillPostedAt"] == nil {
		t.Fatalf("server B's status must hold only its own delivery: %s", rawB)
	}
	if rawA, _ := json.Marshal(sA); strings.Contains(string(rawA), "chan-B") || sA["lastKillPostedAt"] != nil {
		t.Fatalf("server A's status must not borrow B's channel or delivery time: %s", rawA)
	}

	// Process totals (GET /api/admin/nitrado-usage -> delivery): one row per route, counted once.
	totals := discord.Deliveries.SnapshotTotals()
	var kill *discord.RouteDelivery
	for i := range totals {
		if totals[i].Route == "KILLFEED" {
			kill = &totals[i]
		}
	}
	if len(totals) != 2 || kill == nil || kill.Delivered != 1 || kill.Failed != 1 || kill.ServerID != 0 {
		t.Fatalf("process totals: one KILLFEED row with 1 delivered + 1 failed, got %+v", totals)
	}
}
