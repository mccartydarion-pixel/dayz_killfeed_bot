package app

import (
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/nitrado"
)

// TestB06PanelWrongServiceReplyShowsNothingOfTheOtherServer: a reply that names a
// different service is another server's status. None of it - run state, capacity,
// players - may be shown on this server's panel.
func TestB06PanelWrongServiceReplyShowsNothingOfTheOtherServer(t *testing.T) {
	now := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	n := 31
	other := panelStatusFromLive(nitrado.GameserverLive{ServiceID: 999, Status: "stopped", Slots: 64, PlayerCurrent: &n, PlayerMax: 64}, "555", now)
	if other.State != "" || other.Capacity != 0 || other.Players != nil {
		t.Fatalf("another service's reply was shown on this server's panel: %+v", other)
	}
	if !other.ReadAt.Equal(now) {
		t.Fatalf("ReadAt = %v, want the read time", other.ReadAt)
	}
	// A reply that does not say which service it is for keeps today's reading: the run
	// state is shown, the player count is not.
	unnamed := panelStatusFromLive(nitrado.GameserverLive{Status: "started", Slots: 40, PlayerCurrent: &n, PlayerMax: 40}, "555", now)
	if unnamed.State != "started" || unnamed.Capacity != 40 || unnamed.Players != nil {
		t.Fatalf("a reply without a service id: %+v", unnamed)
	}
	mine := panelStatusFromLive(nitrado.GameserverLive{ServiceID: 555, Status: "started", Slots: 40, PlayerCurrent: &n, PlayerMax: 40}, "555", now)
	if mine.State != "started" || mine.Capacity != 40 || mine.Players == nil || *mine.Players != 31 {
		t.Fatalf("own service: %+v", mine)
	}
}
