package killfeed

import (
	"context"
	"testing"
	"time"
)

// B03 (core optimization audit): a worker's checkpoint diagnostics must be
// evidence, never a default. CheckpointEvidence is unknown until the worker
// resumed from a stored checkpoint or wrote one itself.

func TestCheckpointEvidenceIsUnknownBeforeAnyCheckpoint(t *testing.T) {
	if offset, resumed, known := (RuntimeDiagnosticSnapshot{}).CheckpointEvidence(); known || resumed || offset != 0 {
		t.Fatalf("a fresh snapshot has no checkpoint evidence, got offset=%d resumed=%v known=%v", offset, resumed, known)
	}
	// An engine that has not selected a log yet (starting, or restarting).
	engine, _ := newFakeEngine("", 0)
	engine.SetDurableCheckpoint(&coldStartCheckpointStore{}, 1, 2)
	if _, _, known := engine.Diagnostics().Snapshot().CheckpointEvidence(); known {
		t.Fatal("a worker that has not polled yet must not report a checkpoint")
	}
	// A stored offset alone, with no save time and no resume, is not evidence.
	if _, _, known := (RuntimeDiagnosticSnapshot{CheckpointOffset: 512}).CheckpointEvidence(); known {
		t.Fatal("an offset with no save and no resume is not evidence")
	}
}

// TestCheckpointEvidenceAfterResume: the worker loads a stored checkpoint for
// the selected ADM and resumes from it. Before this change the diagnostics kept
// offset 0 until the next save, although the worker was really at the stored
// offset.
func TestCheckpointEvidenceAfterResume(t *testing.T) {
	content := "historical connect\nhistorical disconnect\n"
	engine, fake := newFakeEngine(content, int64(len(content)))
	stored := &DurableCheckpoint{Filename: fake.logs[0].Path, RemoteSize: int64(len(content)), RemoteModifiedAt: fake.logs[0].Modified, ProcessedOffset: int64(len(content))}
	engine.SetDurableCheckpoint(&coldStartCheckpointStore{checkpoint: stored}, 1, 2)
	if err := engine.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	snap := engine.Diagnostics().Snapshot()
	offset, resumed, known := snap.CheckpointEvidence()
	if !known || !resumed || offset != int64(len(content)) {
		t.Fatalf("a resumed worker must report the stored offset: offset=%d resumed=%v known=%v", offset, resumed, known)
	}
	if engine.tracker.LastByteOffset != offset {
		t.Fatalf("the evidence must equal the worker's real position: tracker=%d evidence=%d", engine.tracker.LastByteOffset, offset)
	}
	// The fields other consumers read are untouched by a resume: no save happened yet.
	if snap.CheckpointOffset != 0 || !snap.CheckpointLastSaved.IsZero() || snap.ColdStartBaseline {
		t.Fatalf("a resume must not be recorded as a save or a baseline: %+v", snap)
	}
}

// TestCheckpointEvidenceAfterColdStartBaseline: no usable stored checkpoint, so
// the worker baselines at the tail and saves that. The offset is real; the
// worker did not resume.
func TestCheckpointEvidenceAfterColdStartBaseline(t *testing.T) {
	engine, fake := newFakeEngine("historical connect\nhistorical disconnect\n", 39)
	store := &coldStartCheckpointStore{checkpoint: &DurableCheckpoint{Filename: "/logs/old.ADM", ProcessedOffset: 100}}
	engine.SetDurableCheckpoint(store, 1, 2)
	if err := engine.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	offset, resumed, known := engine.Diagnostics().Snapshot().CheckpointEvidence()
	if !known || resumed || offset != fake.logs[0].Size {
		t.Fatalf("a cold-start baseline is a real offset the worker did not resume from: offset=%d resumed=%v known=%v", offset, resumed, known)
	}
}

// TestCheckpointEvidencePrefersTheWorkersOwnSave: once the worker has saved a
// checkpoint of its own, that is the offset reported (resumed stays true).
func TestCheckpointEvidencePrefersTheWorkersOwnSave(t *testing.T) {
	snap := RuntimeDiagnosticSnapshot{CheckpointResumed: true, CheckpointResumedOffset: 100, CheckpointOffset: 260, CheckpointLastSaved: time.Now()}
	if offset, resumed, known := snap.CheckpointEvidence(); !known || !resumed || offset != 260 {
		t.Fatalf("offset=%d resumed=%v known=%v", offset, resumed, known)
	}
}
