package app

import (
	"testing"

	"github.com/yourname/dayz-killfeed/internal/killfeed"
)

// A worker that is still exiting after its replacement started must not take the replacement's
// engine out of the registry: the running server would be reported as having no worker.
func TestStoppedWorkerRemovesOnlyItsOwnEngine(t *testing.T) {
	a := &App{}
	oldEngine := killfeed.NewEngine(nil, "svc", killfeed.NewADMParser())
	newEngine := killfeed.NewEngine(nil, "svc", killfeed.NewADMParser())
	a.registerPresenceEngine(5, oldEngine)
	a.registerPresenceTracker(5, oldEngine.PlayerTracker())
	// The replacement registers while the old run is still exiting.
	a.registerPresenceEngine(5, newEngine)
	a.registerPresenceTracker(5, newEngine.PlayerTracker())

	a.releasePresence(5, oldEngine)
	a.presenceMu.Lock()
	engine, tracker := a.presenceEngines[5], a.presenceTrackers[5]
	a.presenceMu.Unlock()
	if engine != newEngine || tracker != newEngine.PlayerTracker() {
		t.Fatal("the old run removed the replacement's engine or tracker")
	}

	a.releasePresence(5, nil) // a run that ended before it had an engine registered nothing
	if _, ok := a.livePresenceSnapshot(5); !ok {
		t.Fatal("a run without an engine must not remove another run's registration")
	}
	a.releasePresence(5, newEngine)
	if _, ok := a.livePresenceSnapshot(5); ok {
		t.Fatal("a stopped worker's own engine is removed")
	}
	if _, ok := a.livePresenceCount(5); ok {
		t.Fatal("a stopped worker's own tracker is removed")
	}
}
