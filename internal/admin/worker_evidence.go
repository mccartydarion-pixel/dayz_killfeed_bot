package admin

import "context"

// Worker states of WorkerEvidence.
const (
	// WorkerRunning: the selected server has a running worker.
	WorkerRunning = "RUNNING"
	// WorkerRestarting: the worker failed and waits to be started again.
	WorkerRestarting = "RESTARTING"
	// WorkerNotRunning: no worker runs for the selected server in this process.
	WorkerNotRunning = "NOT_RUNNING"
	// WorkerNotSelected: the Discord server has no selected game server.
	WorkerNotSelected = "NOT_SELECTED"
	// WorkerSelectionUnknown: the selected game server could not be read.
	WorkerSelectionUnknown = "SELECTION_UNKNOWN"
)

// Keys StatusWith adds to the runtime block beside the legacy
// persistence_queue_* and checkpoint_* keys.
const (
	KeyPersistenceQueueAvailable = "persistence_queue_available"
	KeyCheckpointAvailable       = "checkpoint_available"
	KeyEvidenceServerID          = "evidence_server_id"
	KeyEvidenceWorkerState       = "evidence_worker_state"
)

// WorkerEvidence is what ONE game server's worker reports about its
// persistence queue and its ADM checkpoint, read from that worker at the moment
// of the request. A value counts only while its Available flag is true: a queue
// depth of 0 with QueueAvailable is an empty queue; without it, nothing is
// known. Values of different servers are never combined.
type WorkerEvidence struct {
	// ServerID is the game server the evidence belongs to (the Discord server's
	// selected one); 0 when none is selected or it could not be read.
	ServerID int64
	// Worker is one of the Worker* states above.
	Worker string

	QueueAvailable bool
	QueueDepth     int
	QueueDropped   int64

	CheckpointAvailable bool
	// CheckpointLoaded: the worker resumed from a stored checkpoint.
	CheckpointLoaded bool
	CheckpointOffset int64
}

// SetWorkerEvidence installs the reader of the selected server's worker. It
// must answer from memory or a bounded read and never return another server's
// values.
func (s *Service) SetWorkerEvidence(fn func(context.Context) WorkerEvidence) { s.workerEvidence = fn }

// applyWorkerEvidence writes the selected worker's queue and checkpoint into
// the runtime block. The four legacy keys keep their names and types; while a
// value is unavailable its legacy key holds the type's zero value and the
// matching *_available key is false. Without a reader the block is left as the
// process state produced it (both markers false).
func (s *Service) applyWorkerEvidence(ctx context.Context, runtime map[string]any) {
	if s.workerEvidence == nil || runtime == nil {
		return
	}
	ev := s.workerEvidence(ctx)
	runtime[KeyEvidenceServerID] = ev.ServerID
	runtime[KeyEvidenceWorkerState] = ev.Worker

	depth, dropped := 0, int64(0)
	if ev.QueueAvailable {
		depth, dropped = ev.QueueDepth, ev.QueueDropped
	}
	runtime[KeyPersistenceQueueAvailable] = ev.QueueAvailable
	runtime["persistence_queue_depth"] = depth
	runtime["persistence_queue_dropped"] = dropped

	loaded, offset := false, int64(0)
	if ev.CheckpointAvailable {
		loaded, offset = ev.CheckpointLoaded, ev.CheckpointOffset
	}
	runtime[KeyCheckpointAvailable] = ev.CheckpointAvailable
	runtime["checkpoint_loaded"] = loaded
	runtime["checkpoint_offset"] = offset
}
