package app

import (
	"context"
	"testing"
	"time"
)

// Protected behaviour (audit C02): the server-of-the-week pass uses the due check it shares with
// the other automations (upgradeThrottle), under its own key "spotlight". It looks at most once
// per spotlightEvery in a process; another automation's key neither uses up nor resets that slot.
func TestSpotlightUsesTheSharedDueCheckUnderItsOwnKey(t *testing.T) {
	var th upgradeThrottle
	now := time.Date(2030, 1, 7, 12, 0, 0, 0, time.UTC)
	if !th.due("spotlight", spotlightEvery, now) {
		t.Fatal("the first look must be due")
	}
	// Other automations run between two spotlight looks on the same throttle.
	if !th.due("daily:1", time.Minute, now) || !th.due("daily:1", time.Minute, now.Add(2*time.Minute)) {
		t.Fatal("another key must keep its own schedule")
	}
	if th.due("spotlight", spotlightEvery, now.Add(spotlightEvery-time.Second)) {
		t.Fatal("a look inside the interval must not be due")
	}
	if !th.due("spotlight", spotlightEvery, now.Add(spotlightEvery)) {
		t.Fatal("a look after the interval must be due")
	}
}

// A process with no network directory or no automation store returns before the due check, so it
// does not use up the slot: the first pass after they exist still runs.
func TestSpotlightWithoutItsStoresLeavesTheDueSlotFree(t *testing.T) {
	a := &App{}
	now := time.Date(2030, 1, 7, 12, 0, 0, 0, time.UTC)
	a.runSpotlight(context.Background(), now)
	if !a.upgradeRuns.due("spotlight", spotlightEvery, now) {
		t.Fatal("a pass that could not run must not mark the spotlight as looked at")
	}
}
