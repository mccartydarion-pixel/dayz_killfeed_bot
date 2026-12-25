package admin

import (
	"context"
	"fmt"
	"sort"
	"testing"

	"github.com/yourname/dayz-killfeed/internal/server"
)

func TestStatusWithBuildsOnlyTheNamedDiagnostics(t *testing.T) {
	s := NewService(nil, nil)
	calls := map[string]int{}
	diag := func(name string) func(context.Context) map[string]any {
		return func(context.Context) map[string]any { calls[name]++; return map[string]any{} }
	}
	s.SetLinkDiagnostics(diag("link"))
	s.SetPresenceDiagnostics(diag("presence"))
	s.SetPipelineDiagnostics(diag("pipeline"))

	if out := s.StatusWith(context.Background()); len(calls) != 0 || out["uptime"] == nil {
		t.Fatalf("plain status ran diagnostics: %v", calls)
	}
	out := s.StatusWith(context.Background(), "presence_diagnostics")
	if calls["presence"] != 1 || calls["link"] != 0 || calls["pipeline"] != 0 || out["presence_diagnostics"] == nil {
		t.Fatalf("calls = %v", calls)
	}
	s.Status(context.Background())
	if calls["link"] != 1 || calls["presence"] != 2 || calls["pipeline"] != 1 {
		t.Fatalf("full status calls = %v", calls)
	}
}

// B03 (core optimization audit): the runtime block of the admin status must say
// whether its persistence-queue and checkpoint values are evidence.

// TestStatusWithoutWorkerEvidenceMarksQueueAndCheckpointUnavailable: with no
// worker reporting, the legacy keys keep their types and zero values, and a
// separate marker says they are not evidence.
func TestStatusWithoutWorkerEvidenceMarksQueueAndCheckpointUnavailable(t *testing.T) {
	s := NewService(server.NewState(), nil)
	runtime, ok := s.StatusWith(context.Background())["runtime"].(map[string]any)
	if !ok {
		t.Fatal("runtime block missing")
	}
	for _, key := range []string{"persistence_queue_available", "checkpoint_available"} {
		v, present := runtime[key]
		if !present {
			t.Errorf("%q is missing: the default queue/checkpoint values are presented as facts", key)
			continue
		}
		if v != false {
			t.Errorf("%q must be false while no worker reports, got %v", key, v)
		}
	}
	if d, ok := runtime["persistence_queue_depth"].(int); !ok || d != 0 {
		t.Errorf("persistence_queue_depth must stay an int 0, got %T %v", runtime["persistence_queue_depth"], runtime["persistence_queue_depth"])
	}
	if d, ok := runtime["persistence_queue_dropped"].(int64); !ok || d != 0 {
		t.Errorf("persistence_queue_dropped must stay an int64 0, got %T %v", runtime["persistence_queue_dropped"], runtime["persistence_queue_dropped"])
	}
	if l, ok := runtime["checkpoint_loaded"].(bool); !ok || l {
		t.Errorf("checkpoint_loaded must stay a bool false, got %T %v", runtime["checkpoint_loaded"], runtime["checkpoint_loaded"])
	}
	if o, ok := runtime["checkpoint_offset"].(int64); !ok || o != 0 {
		t.Errorf("checkpoint_offset must stay an int64 0, got %T %v", runtime["checkpoint_offset"], runtime["checkpoint_offset"])
	}
}

// legacyRuntimeTypes are the Go types the four legacy keys always had in the
// runtime block (server.State.Snapshot); consumers type-assert on them.
func requireLegacyRuntimeTypes(t *testing.T, runtime map[string]any) {
	t.Helper()
	if _, ok := runtime["persistence_queue_depth"].(int); !ok {
		t.Errorf("persistence_queue_depth must stay an int, got %T", runtime["persistence_queue_depth"])
	}
	if _, ok := runtime["persistence_queue_dropped"].(int64); !ok {
		t.Errorf("persistence_queue_dropped must stay an int64, got %T", runtime["persistence_queue_dropped"])
	}
	if _, ok := runtime["checkpoint_loaded"].(bool); !ok {
		t.Errorf("checkpoint_loaded must stay a bool, got %T", runtime["checkpoint_loaded"])
	}
	if _, ok := runtime["checkpoint_offset"].(int64); !ok {
		t.Errorf("checkpoint_offset must stay an int64, got %T", runtime["checkpoint_offset"])
	}
}

// TestStatusShowsTheSelectedWorkersEvidence covers an active, an idle, a
// missing, a restarting and an unselected worker: real values appear under the
// legacy keys only while they are available; otherwise the keys hold typed
// zeros and the markers say "unavailable". A value the reader left behind in an
// unavailable field never reaches the output.
func TestStatusShowsTheSelectedWorkersEvidence(t *testing.T) {
	type want struct {
		queueAvailable, checkpointAvailable, loaded bool
		depth                                       int
		dropped, offset, serverID                   int64
	}
	cases := []struct {
		name string
		ev   WorkerEvidence
		want want
	}{
		{"active", WorkerEvidence{ServerID: 101, Worker: WorkerRunning, QueueAvailable: true, QueueDepth: 7, QueueDropped: 2, CheckpointAvailable: true, CheckpointLoaded: true, CheckpointOffset: 4096},
			want{queueAvailable: true, checkpointAvailable: true, loaded: true, depth: 7, dropped: 2, offset: 4096, serverID: 101}},
		{"idle: real zeros", WorkerEvidence{ServerID: 101, Worker: WorkerRunning, QueueAvailable: true, CheckpointAvailable: true},
			want{queueAvailable: true, checkpointAvailable: true, serverID: 101}},
		{"starting: queue only", WorkerEvidence{ServerID: 101, Worker: WorkerRunning, QueueAvailable: true, QueueDepth: 1},
			want{queueAvailable: true, depth: 1, serverID: 101}},
		{"missing", WorkerEvidence{ServerID: 102, Worker: WorkerNotRunning}, want{serverID: 102}},
		{"restarting, with leftovers in unavailable fields", WorkerEvidence{ServerID: 101, Worker: WorkerRestarting, QueueDepth: 9, QueueDropped: 4, CheckpointLoaded: true, CheckpointOffset: 512},
			want{serverID: 101}},
		{"unselected", WorkerEvidence{Worker: WorkerNotSelected}, want{}},
		{"selection unknown", WorkerEvidence{Worker: WorkerSelectionUnknown}, want{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewService(server.NewState(), nil)
			calls := 0
			s.SetWorkerEvidence(func(context.Context) WorkerEvidence { calls++; return tc.ev })
			runtime, _ := s.StatusWith(context.Background())["runtime"].(map[string]any)
			if calls != 1 {
				t.Fatalf("the worker must be read exactly once per status, got %d", calls)
			}
			requireLegacyRuntimeTypes(t, runtime)
			got := want{
				queueAvailable: runtime[KeyPersistenceQueueAvailable] == true, checkpointAvailable: runtime[KeyCheckpointAvailable] == true,
				loaded: runtime["checkpoint_loaded"] == true, depth: runtime["persistence_queue_depth"].(int),
				dropped: runtime["persistence_queue_dropped"].(int64), offset: runtime["checkpoint_offset"].(int64),
			}
			got.serverID, _ = runtime[KeyEvidenceServerID].(int64)
			if got != tc.want {
				t.Fatalf("got  %+v\nwant %+v", got, tc.want)
			}
			if runtime[KeyEvidenceWorkerState] != tc.ev.Worker {
				t.Fatalf("worker state: got %v want %s", runtime[KeyEvidenceWorkerState], tc.ev.Worker)
			}
			for _, key := range []string{KeyPersistenceQueueAvailable, KeyCheckpointAvailable} {
				if _, ok := runtime[key].(bool); !ok {
					t.Errorf("%s must always be a bool, got %T", key, runtime[key])
				}
			}
		})
	}
}

// TestWorkerEvidenceOnlyAddsKeysToTheRuntimeBlock: against the process state's
// own snapshot, the admin runtime block changes no legacy key's presence or
// type and adds exactly the documented keys.
func TestWorkerEvidenceOnlyAddsKeysToTheRuntimeBlock(t *testing.T) {
	state := server.NewState()
	state.SetOnlinePlayers(5)
	base := state.Snapshot()
	s := NewService(state, nil)
	s.SetWorkerEvidence(func(context.Context) WorkerEvidence {
		return WorkerEvidence{ServerID: 101, Worker: WorkerRunning, QueueAvailable: true, QueueDepth: 3, CheckpointAvailable: true, CheckpointOffset: 99}
	})
	runtime, _ := s.StatusWith(context.Background())["runtime"].(map[string]any)
	evidenceKeys := map[string]bool{"persistence_queue_depth": true, "persistence_queue_dropped": true, "checkpoint_loaded": true,
		"checkpoint_offset": true, KeyPersistenceQueueAvailable: true, KeyCheckpointAvailable: true}
	for key, was := range base {
		now, ok := runtime[key]
		if !ok {
			t.Errorf("key %q disappeared from the runtime block", key)
			continue
		}
		if fmt.Sprintf("%T", was) != fmt.Sprintf("%T", now) {
			t.Errorf("key %q changed type: %T -> %T", key, was, now)
		}
		if !evidenceKeys[key] && fmt.Sprint(was) != fmt.Sprint(now) {
			t.Errorf("key %q is not worker evidence and must be untouched: %v -> %v", key, was, now)
		}
	}
	added := []string{}
	for key := range runtime {
		if _, ok := base[key]; !ok {
			added = append(added, key)
		}
	}
	sort.Strings(added)
	if want := []string{KeyEvidenceServerID, KeyEvidenceWorkerState}; fmt.Sprint(added) != fmt.Sprint(want) {
		t.Fatalf("keys added beside the process snapshot: got %v want %v", added, want)
	}
	if runtime["online_players"] != 5 {
		t.Fatalf("unrelated runtime values must pass through: %v", runtime["online_players"])
	}
}

// TestStatusWithoutStateHasNoRuntimeBlock: no process state, no runtime block -
// the worker is not even read, and nothing is invented.
func TestStatusWithoutStateHasNoRuntimeBlock(t *testing.T) {
	s := NewService(nil, nil)
	calls := 0
	s.SetWorkerEvidence(func(context.Context) WorkerEvidence { calls++; return WorkerEvidence{} })
	if out := s.StatusWith(context.Background()); out["runtime"] != nil || calls != 0 {
		t.Fatalf("runtime=%v calls=%d", out["runtime"], calls)
	}
}
