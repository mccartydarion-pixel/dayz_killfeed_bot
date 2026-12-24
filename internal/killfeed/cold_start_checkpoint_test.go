package killfeed

import (
	"context"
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
