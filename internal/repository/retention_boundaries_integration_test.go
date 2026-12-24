//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/livesync"
)

// Protected behaviour (audit C02): the three retention jobs prune three different tables and
// none of them removes another job's rows, a kill or a death.
//
//   - runLocationRetention  (internal/app/location_retention.go)     -> LocationRepository.DeleteOlderThan      -> player_location_events
//   - runLiveSyncRetention  (internal/app/live_sync.go)              -> LiveSyncRepository.PruneRecords         -> live_sync_records
//   - runDataRetention      (internal/app/data_retention_worker.go)  -> DataRetentionRepository.PruneOlderThan  -> combat_anomaly_flags
//
// Every row below is 60 days old, past every job's window, so each job would delete it if its
// statement reached the table.
func TestRetentionJobsPruneOnlyTheirOwnTable(t *testing.T) {
	w := newLocationWorld(t)
	ctx := context.Background()
	now := time.Now()
	old := now.Add(-60 * 24 * time.Hour)
	killer, victim := w.seedPlayer("C02Killer"), w.seedPlayer("C02Victim")

	if _, err := w.repo.InsertLocationEvents(ctx, []LocationEventInput{
		{GuildID: w.guildID, ServerID: w.serverID, PlayerID: killer, Gamertag: "C02Killer", X: 1, Z: 1, EventType: "HIT", ObservedAt: old},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Pool.Exec(ctx, `UPDATE player_location_events SET created_at=$1 WHERE guild_id=$2`, old, w.guildID); err != nil {
		t.Fatal(err)
	}
	const file = "dayzps/config/DayZServer_PS4_x64_2026-09-20_04-15-07.RPT"
	liveSync := NewLiveSyncRepository(w.db.Pool)
	src := livesync.SourceState{Family: livesync.FamilyRPT, SourceFile: file, RemotePath: file, Checkpoint: 20, AttachedAt: old}
	if _, err := liveSync.CommitSource(ctx, w.guildID, w.serverID, src, []livesync.StoredRecord{
		lsRecord(w.serverID, file, 10, livesync.CategoryModelWarning, livesync.StatusParsed, livesync.DeliveryLive, old),
		lsRecord(w.serverID, file, 20, livesync.CategoryShutdownComplete, livesync.StatusParsed, livesync.DeliveryLive, old),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Pool.Exec(ctx, `INSERT INTO combat_anomaly_flags(guild_id,killer_player_id,victim_player_id,flag_type,window_started_at,window_ended_at,created_at)
VALUES($1,$2,$3,'REPEATED_PAIR_KILLS',$4,$4,$4)`, w.guildID, killer, victim, old); err != nil {
		t.Fatal(err)
	}
	if _, err := NewKillRepository(w.db.Pool).InsertKillReturning(ctx, KillRecord{GuildID: w.guildID, ServerID: w.serverID, SessionID: "c02-retention",
		Fingerprint: fmt.Sprintf("c02-retention-%d", w.suffix), KillerPlayerID: killer, VictimPlayerID: victim, EventTime: &old}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Pool.Exec(ctx, `UPDATE kills SET created_at=$1 WHERE guild_id=$2`, old, w.guildID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Pool.Exec(ctx, `UPDATE deaths SET created_at=$1 WHERE guild_id=$2`, old, w.guildID); err != nil {
		t.Fatal(err)
	}

	type counts struct{ location, liveSync, anomaly, kills, deaths int }
	read := func() counts {
		t.Helper()
		var c counts
		for table, dst := range map[string]*int{"player_location_events": &c.location, "live_sync_records": &c.liveSync,
			"combat_anomaly_flags": &c.anomaly, "kills": &c.kills, "deaths": &c.deaths} {
			if err := w.db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM `+table+` WHERE guild_id=$1`, w.guildID).Scan(dst); err != nil {
				t.Fatalf("count %s: %v", table, err)
			}
		}
		return c
	}
	expect := func(step string, want counts) {
		t.Helper()
		if got := read(); got != want {
			t.Fatalf("%s: rows left %+v, want %+v", step, got, want)
		}
	}
	// drain runs one job's statement until it reports nothing left, as the production sweeps do.
	drain := func(step string, prune func() (int64, error)) {
		t.Helper()
		for i := 0; i < 200; i++ {
			n, err := prune()
			if err != nil {
				t.Fatalf("%s: %v", step, err)
			}
			if n == 0 {
				return
			}
		}
		t.Fatalf("%s: still deleting after 200 batches", step)
	}
	expect("fixture", counts{location: 1, liveSync: 2, anomaly: 1, kills: 1, deaths: 1})

	drain("location retention", func() (int64, error) { return w.repo.DeleteOlderThan(ctx, now.Add(-30*24*time.Hour), 0) })
	expect("after location retention", counts{location: 0, liveSync: 2, anomaly: 1, kills: 1, deaths: 1})

	drain("live sync retention", func() (int64, error) {
		return liveSync.PruneRecords(ctx, now.Add(-3*24*time.Hour), now.Add(-14*24*time.Hour), 5000)
	})
	expect("after live sync retention", counts{location: 0, liveSync: 0, anomaly: 1, kills: 1, deaths: 1})

	diagnostics := NewDataRetentionRepository(w.db.Pool)
	drain("diagnostics retention", func() (int64, error) {
		return diagnostics.PruneOlderThan(ctx, RetentionTable{Table: "combat_anomaly_flags", TimeColumn: "created_at"}, now.Add(-14*24*time.Hour), MaxRetentionBatch)
	})
	expect("after diagnostics retention", counts{location: 0, liveSync: 0, anomaly: 0, kills: 1, deaths: 1})
}
