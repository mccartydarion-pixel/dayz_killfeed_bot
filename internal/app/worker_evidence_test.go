package app

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/admin"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/server"
	"github.com/yourname/dayz-killfeed/internal/servers"
)

// B03 (core optimization audit): the admin diagnostics read the persistence
// queue and the ADM checkpoint of the selected server's own worker. These tests
// build real queues, engines and a real worker manager for servers A and B and
// check an active, idle, missing, restarting and unselected worker against its
// true state, and that one server's numbers never appear for another.

const (
	evidenceServerA = int64(101)
	evidenceServerB = int64(102)
)

// evidenceQueue is a real persistence queue for serverID holding n events (it
// is never run, so the depth stays n).
func evidenceQueue(t *testing.T, serverID int64, n int) *killfeed.PersistenceQueue {
	t.Helper()
	pq := killfeed.NewPersistenceQueueWithServerID(nil, 1, serverID, "svc")
	for i := 0; i < n; i++ {
		pq.Enqueue(&killfeed.Event{Type: killfeed.EventPlayerKill})
	}
	return pq
}

// evidenceEngine is a real engine for serverID that has not polled yet.
func evidenceEngine(serverID int64) *killfeed.Engine {
	engine := killfeed.NewEngine(nil, "svc", nil)
	engine.SetDurableCheckpoint(nil, 1, serverID)
	return engine
}

// runningWorkers starts a real worker manager whose workers run until the test
// ends, and returns once every listed server's worker is running.
func runningWorkers(t *testing.T, serverIDs ...int64) *servers.WorkerManager {
	t.Helper()
	started := make(chan int64, len(serverIDs))
	manager := servers.NewWorkerManager(func(ctx context.Context, id int64) error {
		started <- id
		<-ctx.Done()
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); manager.StopAll() })
	for _, id := range serverIDs {
		if err := manager.Start(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	for range serverIDs {
		<-started
	}
	return manager
}

func TestWorkerEvidenceReadsTheSelectedWorkersOwnState(t *testing.T) {
	a := &App{WorkerManager: runningWorkers(t, evidenceServerA, evidenceServerB)}

	// A is active: 3 events waiting, resumed from a stored checkpoint and has saved since.
	queueA, engineA := evidenceQueue(t, evidenceServerA, 3), evidenceEngine(evidenceServerA)
	engineA.Diagnostics().Update(func(s *killfeed.RuntimeDiagnosticSnapshot) {
		s.CheckpointResumed, s.CheckpointResumedOffset = true, 2048
		s.CheckpointOffset, s.CheckpointLastSaved = 4096, time.Now()
	})
	a.addPersistQueue(queueA)
	a.registerPresenceEngine(evidenceServerA, engineA)

	// B is idle: nothing waiting, cold-start baseline saved at offset 0 of an empty log.
	queueB, engineB := evidenceQueue(t, evidenceServerB, 0), evidenceEngine(evidenceServerB)
	engineB.Diagnostics().Update(func(s *killfeed.RuntimeDiagnosticSnapshot) {
		s.ColdStartBaseline, s.CheckpointOffset, s.CheckpointLastSaved = true, 0, time.Now()
	})
	a.addPersistQueue(queueB)
	a.registerPresenceEngine(evidenceServerB, engineB)

	t.Run("active worker", func(t *testing.T) {
		want := admin.WorkerEvidence{ServerID: evidenceServerA, Worker: admin.WorkerRunning,
			QueueAvailable: true, QueueDepth: 3, CheckpointAvailable: true, CheckpointLoaded: true, CheckpointOffset: 4096}
		if got := a.workerEvidence(evidenceServerA); got != want {
			t.Fatalf("got  %+v\nwant %+v", got, want)
		}
	})
	t.Run("idle worker: zeros are real readings", func(t *testing.T) {
		want := admin.WorkerEvidence{ServerID: evidenceServerB, Worker: admin.WorkerRunning,
			QueueAvailable: true, QueueDepth: 0, CheckpointAvailable: true, CheckpointLoaded: false, CheckpointOffset: 0}
		if got := a.workerEvidence(evidenceServerB); got != want {
			t.Fatalf("got  %+v\nwant %+v", got, want)
		}
	})
	t.Run("dropped events are the server's own count", func(t *testing.T) {
		full := evidenceQueue(t, 103, 503) // capacity 500: three are dropped
		b := &App{}
		b.addPersistQueue(full)
		b.addPersistQueue(queueA)
		b.registerPresenceEngine(103, evidenceEngine(103))
		b.registerPresenceEngine(evidenceServerA, engineA)
		if got := b.workerEvidence(103); !got.QueueAvailable || got.QueueDepth != 500 || got.QueueDropped != 3 {
			t.Fatalf("full queue: %+v", got)
		}
		if got := b.workerEvidence(evidenceServerA); got.QueueDepth != 3 || got.QueueDropped != 0 {
			t.Fatalf("server A must not show another server's dropped count: %+v", got)
		}
	})
	t.Run("missing worker", func(t *testing.T) {
		// Server 104 has no worker at all; A and B are busy beside it.
		want := admin.WorkerEvidence{ServerID: 104, Worker: admin.WorkerNotRunning}
		if got := a.workerEvidence(104); got != want {
			t.Fatalf("a server without a worker has no evidence and borrows none:\ngot  %+v\nwant %+v", got, want)
		}
	})
	t.Run("unselected", func(t *testing.T) {
		want := admin.WorkerEvidence{Worker: admin.WorkerNotSelected}
		for _, id := range []int64{0, -1} {
			if got := a.workerEvidence(id); got != want {
				t.Fatalf("no selected server (%d) must give no evidence, never a sum of the others:\ngot  %+v\nwant %+v", id, got, want)
			}
		}
		// The selection cannot be read (no guild store): unknown, not zero.
		if got := a.selectedWorkerEvidence(context.Background()); got != (admin.WorkerEvidence{Worker: admin.WorkerSelectionUnknown}) {
			t.Fatalf("unreadable selection: %+v", got)
		}
	})
	t.Run("worker starting: queue up, no checkpoint yet", func(t *testing.T) {
		b := &App{WorkerManager: runningWorkers(t, evidenceServerA)}
		b.addPersistQueue(evidenceQueue(t, evidenceServerA, 0))
		b.registerPresenceEngine(evidenceServerA, evidenceEngine(evidenceServerA))
		want := admin.WorkerEvidence{ServerID: evidenceServerA, Worker: admin.WorkerRunning, QueueAvailable: true}
		if got := b.workerEvidence(evidenceServerA); got != want {
			t.Fatalf("a worker that has not read a checkpoint must not report offset 0 as one:\ngot  %+v\nwant %+v", got, want)
		}
		// Engine registered, queue not created yet (earlier in the same start).
		c := &App{WorkerManager: runningWorkers(t, evidenceServerA)}
		c.registerPresenceEngine(evidenceServerA, evidenceEngine(evidenceServerA))
		if got := c.workerEvidence(evidenceServerA); got != (admin.WorkerEvidence{ServerID: evidenceServerA, Worker: admin.WorkerRunning}) {
			t.Fatalf("no queue yet must be unavailable, not depth 0: %+v", got)
		}
	})
	t.Run("stopped worker", func(t *testing.T) {
		// A's worker stops exactly as runServerWorker's exit path does.
		a.WorkerManager.Stop(evidenceServerA)
		a.removePersistQueue(queueA)
		a.unregisterPresenceTracker(evidenceServerA)
		if got := a.workerEvidence(evidenceServerA); got != (admin.WorkerEvidence{ServerID: evidenceServerA, Worker: admin.WorkerNotRunning}) {
			t.Fatalf("a stopped worker leaves no evidence: %+v", got)
		}
		if got := a.workerEvidence(evidenceServerB); !got.QueueAvailable || !got.CheckpointAvailable || got.Worker != admin.WorkerRunning {
			t.Fatalf("server B must be unaffected by A stopping: %+v", got)
		}
	})
}

// TestWorkerEvidenceOfARestartingWorkerIsUnavailable: while the manager waits to
// restart a failed worker - or has stopped it - whatever queue or engine is
// still registered is a leftover, not the server's current state.
func TestWorkerEvidenceOfARestartingWorkerIsUnavailable(t *testing.T) {
	queue, engine := evidenceQueue(t, evidenceServerA, 4), evidenceEngine(evidenceServerA)
	engine.Diagnostics().Update(func(s *killfeed.RuntimeDiagnosticSnapshot) {
		s.CheckpointOffset, s.CheckpointLastSaved = 4096, time.Now()
	})

	restarting := workerStateOf(servers.WorkerStatus{Running: true, Restarting: true, Restarts: 2, LastError: "boom"})
	if restarting != admin.WorkerRestarting {
		t.Fatalf("a worker in restart backoff must be RESTARTING, got %s", restarting)
	}
	if got := buildWorkerEvidence(evidenceServerA, restarting, queue, engine); got != (admin.WorkerEvidence{ServerID: evidenceServerA, Worker: admin.WorkerRestarting}) {
		t.Fatalf("restarting worker: leftovers must not be reported: %+v", got)
	}
	stopped := workerStateOf(servers.WorkerStatus{})
	if got := buildWorkerEvidence(evidenceServerA, stopped, queue, engine); got != (admin.WorkerEvidence{ServerID: evidenceServerA, Worker: admin.WorkerNotRunning}) {
		t.Fatalf("stopped worker: leftovers must not be reported: %+v", got)
	}
	if got := workerStateOf(servers.WorkerStatus{Running: true}); got != admin.WorkerRunning {
		t.Fatalf("running: %s", got)
	}
	// The same leftovers under a worker that really runs again are its state.
	if got := buildWorkerEvidence(evidenceServerA, admin.WorkerRunning, queue, engine); !got.QueueAvailable || got.QueueDepth != 4 || !got.CheckpointAvailable || got.CheckpointOffset != 4096 || got.CheckpointLoaded {
		t.Fatalf("running worker: %+v", got)
	}
}

// TestWorkerEvidenceUsesTheNewestQueueOfTheServer: if a replaced worker's queue
// is still registered beside its successor's, the successor's is read.
func TestWorkerEvidenceUsesTheNewestQueueOfTheServer(t *testing.T) {
	a := &App{}
	a.registerPresenceEngine(evidenceServerA, evidenceEngine(evidenceServerA))
	a.addPersistQueue(evidenceQueue(t, evidenceServerA, 9)) // the old run's
	a.addPersistQueue(evidenceQueue(t, evidenceServerB, 6))
	a.addPersistQueue(evidenceQueue(t, evidenceServerA, 1)) // the current run's
	if got := a.workerEvidence(evidenceServerA); got.QueueDepth != 1 {
		t.Fatalf("want the newest queue of server A (depth 1), got %+v", got)
	}
}

// TestAdminStatusCarriesTheSelectedWorkersEvidence: the admin status (the
// Discord /admin replies and GET /api/admin/ops/status) shows the selected
// worker's values under the legacy keys with their legacy types, marks them
// available, and switches to "unavailable" with typed zeros when the selection
// moves to a server without a worker.
func TestAdminStatusCarriesTheSelectedWorkersEvidence(t *testing.T) {
	a := &App{WorkerManager: runningWorkers(t, evidenceServerA)}
	engine := evidenceEngine(evidenceServerA)
	engine.Diagnostics().Update(func(s *killfeed.RuntimeDiagnosticSnapshot) {
		s.CheckpointResumed, s.CheckpointResumedOffset = true, 2048
	})
	a.addPersistQueue(evidenceQueue(t, evidenceServerA, 2))
	a.registerPresenceEngine(evidenceServerA, engine)

	selected := evidenceServerA
	service := admin.NewService(server.NewState(), nil)
	service.SetWorkerEvidence(func(context.Context) admin.WorkerEvidence { return a.workerEvidence(selected) })

	runtime := func() map[string]any {
		t.Helper()
		raw, err := json.Marshal(service.Status(context.Background())["runtime"])
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	got := runtime()
	if got["persistence_queue_available"] != true || got["persistence_queue_depth"] != float64(2) || got["persistence_queue_dropped"] != float64(0) ||
		got["checkpoint_available"] != true || got["checkpoint_loaded"] != true || got["checkpoint_offset"] != float64(2048) ||
		got["evidence_server_id"] != float64(evidenceServerA) || got["evidence_worker_state"] != admin.WorkerRunning {
		t.Fatalf("selected worker A: %v", got)
	}

	selected = evidenceServerB // the owner selects a server that has no worker here
	got = runtime()
	if got["persistence_queue_available"] != false || got["persistence_queue_depth"] != float64(0) || got["persistence_queue_dropped"] != float64(0) ||
		got["checkpoint_available"] != false || got["checkpoint_loaded"] != false || got["checkpoint_offset"] != float64(0) ||
		got["evidence_server_id"] != float64(evidenceServerB) || got["evidence_worker_state"] != admin.WorkerNotRunning {
		t.Fatalf("after selecting B, nothing of A may remain: %v", got)
	}
}
