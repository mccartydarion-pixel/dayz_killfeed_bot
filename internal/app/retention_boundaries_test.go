package app

import (
	"os"
	"strings"
	"testing"
)

// Protected behaviour (audit C02): three retention jobs, three tables. The generic diagnostics
// sweep (runDataRetention) must not list a table that has its own job with its own rule:
// player_location_events (runLocationRetention, its own window and environment variable) and
// live_sync_records (runLiveSyncRetention, a shorter window for noise categories). A table on two
// lists would be pruned by whichever window is shorter.
func TestRetentionJobsOwnDistinctTables(t *testing.T) {
	ownedElsewhere := map[string]string{"player_location_events": "runLocationRetention", "live_sync_records": "runLiveSyncRetention"}
	seen := map[string]bool{}
	for _, tb := range dataRetentionTables {
		if owner, taken := ownedElsewhere[tb.Table]; taken {
			t.Fatalf("%s is pruned by %s; it must not also be on the diagnostics list", tb.Table, owner)
		}
		if seen[tb.Table] {
			t.Fatalf("%s is listed twice", tb.Table)
		}
		seen[tb.Table] = true
	}
	// Each job reaches its table through its own repository call, and only that one.
	for file, calls := range map[string]struct{ own, foreign []string }{
		"location_retention.go":    {own: []string{"a.Locations.DeleteOlderThan("}, foreign: []string{"PruneRecords(", "PruneOlderThan("}},
		"live_sync.go":             {own: []string{"a.LiveSync.PruneRecords("}, foreign: []string{"DeleteOlderThan(", "PruneOlderThan("}},
		"data_retention_worker.go": {own: []string{"repo.PruneOlderThan("}, foreign: []string{"DeleteOlderThan(", "PruneRecords("}},
	} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, call := range calls.own {
			if !strings.Contains(string(src), call) {
				t.Fatalf("%s no longer calls %s", file, call)
			}
		}
		for _, call := range calls.foreign {
			if strings.Contains(string(src), call) {
				t.Fatalf("%s calls %s, another retention job's statement", file, call)
			}
		}
	}
}
