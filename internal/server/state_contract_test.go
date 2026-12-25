package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
)

// B03 (core optimization audit): the runtime status contract.
//
// legacyStatusContract is every key GET /api/v1/status returned, with its JSON
// type, before the availability markers were added (base 0a70bed). Clients
// read these; none may disappear or change type. additiveStatusKeys are the
// only keys that may exist beside them.
var legacyStatusContract = map[string]string{
	"status": "string", "discord": "bool", "discord_connected": "bool", "bot_username": "string",
	"guild_found": "bool", "channel_found": "bool", "missing_perms": "array|null",
	"nitrado": "bool", "nitrado_connected": "bool", "service_verified": "bool", "service_game": "string",
	"service_type": "string", "service_status": "string", "discovery_state": "string",
	"directories_visited": "number", "files_discovered": "number", "log_source_found": "bool",
	"selected_log": "string", "log_filename": "string", "log_path": "string", "log_size": "number",
	"log_modified": "string", "last_poll": "string", "last_log_change": "string", "last_successful_poll": "string",
	"poll_interval": "string", "bytes_read": "number", "lines_discovered": "number",
	"adm_lines_processed": "number", "events_parsed": "number", "events_ignored": "number", "hits_parsed": "number",
	"explicit_kills_parsed": "number", "deaths_parsed": "number", "connects_parsed": "number",
	"disconnects_parsed": "number", "duplicate_events_dropped": "number", "discord_kills_published": "number",
	"discord_publish_errors": "number", "last_kill_time": "string", "online_players": "number",
	"selected_log_active": "bool", "setup_complete": "bool", "killfeed_channel_ready": "bool",
	"online_players_channel_ready": "bool", "server_status_channel_ready": "bool",
	"online_counter_last_published": "number", "online_counter_update_errors": "number",
	"online_counter_permission_blocked": "bool", "database_connected": "bool", "database_pool_total": "number",
	"database_pool_idle": "number", "persistence_queue_depth": "number", "persistence_queue_dropped": "number",
	"checkpoint_loaded": "bool", "checkpoint_offset": "number", "handlers_ready": "bool",
}

var additiveStatusKeys = map[string]string{
	"persistence_queue_available": "bool",
	"checkpoint_available":        "bool",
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

func statusPayload(t *testing.T, state *State) map[string]any {
	t.Helper()
	rr := httptest.NewRecorder()
	state.StatusHandler(rr, httptest.NewRequest(http.MethodGet, "/api/v1/status", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d", rr.Code)
	}
	var payload map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

// TestStatusContractKeepsEveryLegacyKeyAndType: the previous client contract is
// unchanged apart from additive keys.
func TestStatusContractKeepsEveryLegacyKeyAndType(t *testing.T) {
	payload := statusPayload(t, NewState())
	lines := make([]string, 0, len(payload))
	for key, v := range payload {
		lines = append(lines, fmt.Sprintf("%s: %s", key, jsonKind(v)))
	}
	sort.Strings(lines)
	t.Logf("GET /api/v1/status contract (%d keys):\n%s", len(lines), strings.Join(lines, "\n"))

	for key, kinds := range legacyStatusContract {
		v, ok := payload[key]
		if !ok {
			t.Errorf("legacy key %q is missing", key)
			continue
		}
		if !strings.Contains("|"+kinds+"|", "|"+jsonKind(v)+"|") {
			t.Errorf("legacy key %q changed type: want %s, got %s", key, kinds, jsonKind(v))
		}
	}
	for key, v := range payload {
		if _, legacy := legacyStatusContract[key]; legacy {
			continue
		}
		want, additive := additiveStatusKeys[key]
		if !additive {
			t.Errorf("unexpected new key %q: only %v may be added", key, additiveStatusKeys)
			continue
		}
		if jsonKind(v) != want {
			t.Errorf("additive key %q must be %s, got %s", key, want, jsonKind(v))
		}
	}
}

// TestStatusMarksQueueAndCheckpointUnavailable: the process-wide state has no
// per-server source for the persistence queue or the ADM checkpoint, so the
// legacy keys keep their zero values and types, and a separate marker says the
// values are not evidence. A zero here must never be read as "empty queue" or
// "no checkpoint".
func TestStatusMarksQueueAndCheckpointUnavailable(t *testing.T) {
	payload := statusPayload(t, NewState())
	for _, key := range []string{"persistence_queue_available", "checkpoint_available"} {
		v, ok := payload[key]
		if !ok {
			t.Errorf("%q is missing: the default queue/checkpoint values are presented as facts", key)
			continue
		}
		if v != false {
			t.Errorf("%q must be false while nothing reports the value, got %v", key, v)
		}
	}
	if payload["persistence_queue_depth"] != float64(0) || payload["persistence_queue_dropped"] != float64(0) ||
		payload["checkpoint_loaded"] != false || payload["checkpoint_offset"] != float64(0) {
		t.Errorf("legacy keys must keep their zero values: %v %v %v %v", payload["persistence_queue_depth"],
			payload["persistence_queue_dropped"], payload["checkpoint_loaded"], payload["checkpoint_offset"])
	}
}
