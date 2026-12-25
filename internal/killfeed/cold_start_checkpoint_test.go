package killfeed

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/nitrado"
)

type coldStartCheckpointStore struct{ checkpoint *DurableCheckpoint }

func (s *coldStartCheckpointStore) LoadADMCheckpoint(context.Context, int64, int64) (*DurableCheckpoint, error) {
	return s.checkpoint, nil
}
func (s *coldStartCheckpointStore) SaveADMCheckpoint(_ context.Context, _ int64, _ int64, _ string, checkpoint DurableCheckpoint) error {
	s.checkpoint = &checkpoint
	return nil
}

func TestColdStartMismatchedCheckpointBaselinesCurrentADM(t *testing.T) {
	engine, fake := newFakeEngine("historical connect\nhistorical disconnect\n", 39)
	store := &coldStartCheckpointStore{checkpoint: &DurableCheckpoint{Filename: "/logs/old.ADM", ProcessedOffset: 100}}
	engine.SetDurableCheckpoint(store, 1, 2)
	if err := engine.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if engine.tracker.LastByteOffset != fake.logs[0].Size {
		t.Fatalf("expected current ADM baseline at remote EOF, got %d", engine.tracker.LastByteOffset)
	}
	if engine.diagnostics == nil || !engine.diagnostics.Snapshot().ColdStartBaseline {
		t.Fatal("expected cold-start baseline diagnostic")
	}
}

// F3: a cold start recognises the stored checkpoint under the other mount of the same server
// root and resumes at the stored position; anything it cannot prove to be the same file is new.
func TestColdStartCheckpointAcrossMounts(t *testing.T) {
	const stored = "/games/svc/noftp/dayzps/config/X.ADM"
	content := "one\ntwo\nthree\n"
	size := int64(len(content))
	for _, tc := range []struct {
		name, listed string
		resume       bool
	}{
		{"same path", stored, true},
		{"other mount, same root and file", "/games/svc/ftproot/dayzps/config/X.ADM", true},
		{"other mount, other file", "/games/svc/ftproot/dayzps/config/Y.ADM", false},
		{"other mount, other directory", "/games/svc/ftproot/dayzps/profiles/X.ADM", false},
		{"other mount, other server root", "/games/other/ftproot/dayzps/config/X.ADM", false},
		{"no mount marker, same file name", "/logs/dayzps/config/X.ADM", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeLogSource{logs: []nitrado.LogFile{{Name: "X.ADM", Path: tc.listed, Size: size,
				Modified: time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC), Type: "ADM"}}, content: []byte(content)}
			engine := NewEngine(fake, "svc-1", testParser{})
			store := &coldStartCheckpointStore{checkpoint: &DurableCheckpoint{Filename: stored, RemoteSize: 4, ProcessedOffset: 4}}
			engine.SetDurableCheckpoint(store, 1, 2)
			if err := engine.PollOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			snap := engine.diagnostics.Snapshot()
			if tc.resume {
				if engine.tracker.LastByteOffset != 4 || !snap.CheckpointResumed || snap.CheckpointResumedOffset != 4 || snap.ColdStartBaseline {
					t.Fatalf("offset %d, resumed %v at %d, baseline %v; want a resume at the stored offset 4",
						engine.tracker.LastByteOffset, snap.CheckpointResumed, snap.CheckpointResumedOffset, snap.ColdStartBaseline)
				}
				return
			}
			if engine.tracker.LastByteOffset != size || snap.CheckpointResumed || !snap.ColdStartBaseline {
				t.Fatalf("offset %d, resumed %v, baseline %v; want the first-install baseline at the end (%d)",
					engine.tracker.LastByteOffset, snap.CheckpointResumed, snap.ColdStartBaseline, size)
			}
		})
	}
}

// failingCheckpointStore fails every read while fail is set and counts the attempts.
type failingCheckpointStore struct {
	coldStartCheckpointStore
	fail  bool
	loads int
}

func (s *failingCheckpointStore) LoadADMCheckpoint(ctx context.Context, guildID, serverID int64) (*DurableCheckpoint, error) {
	s.loads++
	if s.fail {
		return nil, errors.New("checkpoint read failed (injected)")
	}
	return s.coldStartCheckpointStore.LoadADMCheckpoint(ctx, guildID, serverID)
}

// countingLogSource counts directory listings on top of fakeLogSource.
type countingLogSource struct {
	*fakeLogSource
	lists int
}

func (c *countingLogSource) ListLogs(ctx context.Context, serviceID string) ([]nitrado.LogFile, error) {
	c.lists++
	return c.fakeLogSource.ListLogs(ctx, serviceID)
}

// F4: a failed checkpoint read is not "no checkpoint". While it fails the engine lists, selects
// and reads nothing, retries every cycle and says so in its diagnostics. Only a successful read
// decides between resuming (a checkpoint) and the first-install baseline (none).
func TestColdStartFailedCheckpointReadWaits(t *testing.T) {
	const path = "/logs/DayZServer_x64.ADM"
	content := "one\ntwo\nthree\n"
	size := int64(len(content))
	for _, tc := range []struct {
		name   string
		stored *DurableCheckpoint
	}{
		{"existing install", &DurableCheckpoint{Filename: path, RemoteSize: 4, ProcessedOffset: 4}},
		{"first install", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, fake := newFakeEngine(content, size)
			src := &countingLogSource{fakeLogSource: fake}
			engine.client = src
			store := &failingCheckpointStore{coldStartCheckpointStore: coldStartCheckpointStore{checkpoint: tc.stored}, fail: true}
			engine.SetDurableCheckpoint(store, 1, 2)
			for i := 0; i < 3; i++ {
				if err := engine.PollOnce(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			snap := engine.diagnostics.Snapshot()
			if store.loads != 3 || src.lists != 0 || fake.reads != 0 || engine.selected != nil || engine.state != StateDiscovery {
				t.Fatalf("loads %d, listings %d, reads %d, selected %v, state %s; want 3 reads of the checkpoint and nothing else",
					store.loads, src.lists, fake.reads, engine.selected, engine.state)
			}
			if snap.CheckpointReadFailures != 3 || snap.CheckpointReadFailingSince.IsZero() || snap.Classification() != CheckpointReadFailure ||
				snap.CheckpointResumed || snap.ColdStartBaseline {
				t.Fatalf("diagnostics while failing: %+v", snap)
			}
			if store.checkpoint != tc.stored {
				t.Fatalf("the stored checkpoint was written while its read failed: %+v", store.checkpoint)
			}

			store.fail = false
			if err := engine.PollOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			snap = engine.diagnostics.Snapshot()
			if snap.CheckpointReadFailures != 0 || !snap.CheckpointReadFailingSince.IsZero() || snap.Classification() == CheckpointReadFailure {
				t.Fatalf("diagnostics after the read recovered: %+v", snap)
			}
			if engine.selected == nil || engine.selected.Path != path {
				t.Fatalf("selected %v after the read recovered", engine.selected)
			}
			if tc.stored != nil {
				if engine.tracker.LastByteOffset != 4 || !snap.CheckpointResumed || snap.ColdStartBaseline {
					t.Fatalf("offset %d, resumed %v, baseline %v; want a resume at the stored offset 4",
						engine.tracker.LastByteOffset, snap.CheckpointResumed, snap.ColdStartBaseline)
				}
				return
			}
			if engine.tracker.LastByteOffset != size || snap.CheckpointResumed || !snap.ColdStartBaseline {
				t.Fatalf("offset %d, resumed %v, baseline %v; want the first-install baseline at the end (%d)",
					engine.tracker.LastByteOffset, snap.CheckpointResumed, snap.ColdStartBaseline, size)
			}
		})
	}
}

// A caller that reaches selectLog without discoverOnce (no checkpoint read yet this cycle) gets
// the same rule: a failed read selects nothing.
func TestSelectLogRefusesWhenCheckpointReadFails(t *testing.T) {
	engine, fake := newFakeEngine("one\n", 4)
	store := &failingCheckpointStore{fail: true}
	engine.SetDurableCheckpoint(store, 1, 2)
	if engine.selectLog(fake.logs[0]) || engine.selected != nil || engine.state == StatePolling {
		t.Fatalf("selected %v, state %s; want no selection while the checkpoint read fails", engine.selected, engine.state)
	}
	store.fail = false
	if !engine.selectLog(fake.logs[0]) || engine.selected == nil || !engine.diagnostics.Snapshot().ColdStartBaseline {
		t.Fatalf("selected %v; want the first-install baseline once the read succeeds and finds none", engine.selected)
	}
}
