package app

import (
	"encoding/json"
	"reflect"
	"sort"
	"testing"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

func ph06bTopLevel(t *testing.T, resp RuntimeStatusResponse) map[string]json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// PH06b: the event-identity block is additive. A response with it has, for every field an older
// client reads, the same key and the same bytes as the response without it; the only difference
// is the one new key.
func TestPH06bEventIdentityBlockLeavesOlderFieldsUnchanged(t *testing.T) {
	online, status := 7, "ACTIVE"
	older := RuntimeStatusResponse{OK: true, GuildID: "guild-fixture", ServerID: 9, ServerName: "Fixture", PlayersOnline: &online, WorkerRunning: true,
		SourceStatus: &status, Build: &RuntimeBuild{Commit: "abc", AppEnv: "test", KillfeedDeliveryMode: "rotating", NitradoSource: "fixture"},
		Health: &RuntimeHealth{}, Leadership: &RuntimeLeadership{}, Deploy: &RuntimeDeploy{},
		Servers: []RuntimeServerStatus{{ServerID: 9, ServerName: "Fixture", Active: true}}}
	newer := older
	newer.EventIdentity = runtimeEventIdentity()

	before, after := ph06bTopLevel(t, older), ph06bTopLevel(t, newer)
	if _, has := before["eventIdentity"]; has {
		t.Fatal("a response without the block must not carry its key")
	}
	if _, has := after["eventIdentity"]; !has {
		t.Fatal("the block is missing")
	}
	if len(after) != len(before)+1 {
		t.Fatalf("exactly one key may be new: %d -> %d", len(before), len(after))
	}
	for key, want := range before {
		if got, ok := after[key]; !ok || string(got) != string(want) {
			t.Fatalf("field %q changed: %s -> %s", key, want, got)
		}
	}
	// The contract of docs/runtime-status-api.md from before the block, key for key.
	legacy := []string{"build", "deploy", "guildId", "health", "lastLogReadAt", "lastParsedEventAt", "lastPersistedEventAt", "leadership", "logSource", "ok",
		"pipelineClassification", "playersOnline", "serverId", "serverName", "servers", "sourceStatus", "trackerCount", "workerRunning"}
	var keys []string
	for key := range before {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if !reflect.DeepEqual(keys, legacy) {
		t.Fatalf("older keys = %v, want %v", keys, legacy)
	}
}

// The block reads the PH06 counters as they are: every outcome name is present, zero included,
// a counted outcome shows up, and nothing but a scope word and counts is in it.
func TestPH06bEventIdentityBlockReportsTheCounters(t *testing.T) {
	names := []string{repository.OutcomeReplay, repository.OutcomeRepeatRecord, repository.OutcomeUnsourcedRow,
		repository.OutcomeOccurrenceObserved, repository.OutcomeOccurrenceStored, repository.OutcomeOccurrenceUnknown}
	before := runtimeEventIdentity()
	if before.Scope != "PROCESS" || len(before.Outcomes) != len(names) {
		t.Fatalf("block = %+v", before)
	}
	for _, name := range names {
		if _, ok := before.Outcomes[name]; !ok {
			t.Fatalf("outcome %q is missing (a zero must be present)", name)
		}
	}
	repository.NoteEventIdentityOutcome(repository.OutcomeReplay, "kills", 9)
	repository.NoteEventIdentityOutcome(repository.OutcomeOccurrenceObserved, "kills", 9)
	repository.NoteEventIdentityOutcome(repository.OutcomeOccurrenceObserved, "deaths", 9)
	after := runtimeEventIdentity()
	for _, name := range names {
		want := before.Outcomes[name]
		switch name {
		case repository.OutcomeReplay:
			want++
		case repository.OutcomeOccurrenceObserved:
			want += 2
		}
		if after.Outcomes[name] != want {
			t.Fatalf("%s = %d, want %d", name, after.Outcomes[name], want)
		}
	}
	raw, _ := json.Marshal(after)
	var shape map[string]json.RawMessage
	_ = json.Unmarshal(raw, &shape)
	if len(shape) != 2 || shape["scope"] == nil || shape["outcomes"] == nil {
		t.Fatalf("the block holds a scope and counts only: %s", raw)
	}
	t.Logf("PH06b|eventIdentity = %s", raw)
}
