//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// rankedAwardRow is one ledger row as stored: the row id proves the row was never replaced.
type rankedAwardRow struct {
	ID      int64
	Outcome string
	Amount  int64
}

// Protected behaviour (audit C02): ranked reconciliation selects only the kills that have no
// ranked_awards row and never decides a recorded kill a second time. It is exercised the way a
// restart leaves the database: kills committed, some awards written, the rest missing.
//
// Every award is its own transaction (RecordServerKill begins and commits one), so a pass that
// stopped after its first award leaves exactly "one more row, the rest missing".
func TestRankedReconcileAwardsOnlyMissingKillsAcrossRestart(t *testing.T) {
	db, _ := newLocationTestDB(t)
	ctx := context.Background()
	suffix := time.Now().UnixNano()
	guild, err := NewGuildRepository(db.Pool).UpsertGuild(ctx, GuildRecord{DiscordGuildID: fmt.Sprintf("c02-ranked-%d", suffix)})
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServerRepository(db.Pool).UpsertGameServer(ctx, GameServer{GuildID: guild, Provider: "fixture", ProviderServiceID: fmt.Sprintf("c02-ranked-%d", suffix), Game: "dayz", Platform: "PLAYSTATION", Status: "CONNECTED", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	players := NewPlayerRepository(db.Pool)
	attacker, err := players.UpsertPlayer(ctx, guild, fmt.Sprintf("c02-attacker-%d", suffix), "Attacker", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// One victim per kill: the same-victim wait must not decide these outcomes.
	victims := make([]int64, 9)
	for i := range victims {
		if victims[i], err = players.UpsertPlayer(ctx, guild, fmt.Sprintf("c02-victim-%d-%d", suffix, i), fmt.Sprintf("Victim%d", i), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	var season int64
	if err := db.Pool.QueryRow(ctx, `INSERT INTO ranked_seasons(scope,platform,server_id,status,rp_per_kill,thresholds,starts_at)
VALUES('SERVER','PLAYSTATION',$1,'ACTIVE',100,ARRAY[100,300,600,1000,1500,2100,2800]::bigint[],$2) RETURNING id`, server.ID, start).Scan(&season); err != nil {
		t.Fatal(err)
	}
	kills := NewKillRepository(db.Pool)
	newKill := func(n int, victim int64, at time.Time) int64 {
		t.Helper()
		id, err := kills.InsertKillReturning(ctx, KillRecord{GuildID: guild, ServerID: server.ID, SessionID: "c02-ranked", Fingerprint: fmt.Sprintf("c02-ranked-%d-%d", suffix, n), KillerPlayerID: attacker, VictimPlayerID: victim, EventTime: &at})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	ledger := func() map[int64]rankedAwardRow {
		t.Helper()
		rows, err := db.Pool.Query(ctx, `SELECT kill_id,id,outcome,amount FROM ranked_awards WHERE season_id=$1`, season)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[int64]rankedAwardRow{}
		for rows.Next() {
			var kill int64
			var row rankedAwardRow
			if err := rows.Scan(&kill, &row.ID, &row.Outcome, &row.Amount); err != nil {
				t.Fatal(err)
			}
			if _, twice := out[kill]; twice {
				t.Fatalf("kill %d has two ranked_awards rows", kill)
			}
			out[kill] = row
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	// unchanged fails when any row of before is missing from, or different in, the current ledger.
	unchanged := func(step string, before map[int64]rankedAwardRow) map[int64]rankedAwardRow {
		t.Helper()
		now := ledger()
		for kill, row := range before {
			if now[kill] != row {
				t.Fatalf("%s: the recorded award for kill %d changed from %+v to %+v", step, kill, row, now[kill])
			}
		}
		return now
	}

	// Five kills are committed before the stop.
	k := make([]int64, 5)
	for i := range k {
		k[i] = newKill(i+1, victims[i], start.Add(time.Duration(i+1)*time.Minute))
	}
	// Kill 1 got its award on the live path.
	live := NewRankedRepository(db.Pool)
	if got, err := live.AwardActiveServerKill(ctx, server.ID, k[0]); err != nil || got.Outcome != "AWARDED" || got.Amount <= 0 {
		t.Fatalf("live award = %+v, %v", got, err)
	}
	// Kill 2 got its award from a reconcile pass that stopped right after it (one transaction per award).
	if got, err := live.RecordServerKill(ctx, season, k[1]); err != nil || got.Outcome != "AWARDED" {
		t.Fatalf("partial pass award = %+v, %v", got, err)
	}
	before := ledger()
	if len(before) != 2 {
		t.Fatalf("fixture: %d awards recorded before the restart, want 2", len(before))
	}

	// Restart: a new repository on the same database. Only the three missing kills are selected.
	restarted := NewRankedRepository(db.Pool)
	count, err := restarted.ReconcileServerAwards(ctx, server.ID)
	if err != nil || count != 3 {
		t.Fatalf("reconcile after restart: count=%d err=%v, want 3 (the kills with no award)", count, err)
	}
	after := unchanged("first pass after restart", before)
	if len(after) != 5 {
		t.Fatalf("%d awards after the first pass, want one per kill (5)", len(after))
	}
	for _, id := range k {
		if row := after[id]; row.Outcome != "AWARDED" || row.Amount <= 0 {
			t.Fatalf("kill %d = %+v, want AWARDED", id, row)
		}
	}

	// A second pass (the next minute's tick) finds nothing and changes nothing.
	if count, err = restarted.ReconcileServerAwards(ctx, server.ID); err != nil || count != 0 {
		t.Fatalf("second pass: count=%d err=%v, want 0", count, err)
	}
	after = unchanged("second pass", after)

	// A decided non-award is recorded too: a repeat on victim 0 inside the wait is decided once
	// as COOLDOWN and never re-decided into an award by a later pass.
	repeat := newKill(6, victims[0], start.Add(2*time.Minute))
	if count, err = restarted.ReconcileServerAwards(ctx, server.ID); err != nil || count != 1 {
		t.Fatalf("repeat kill pass: count=%d err=%v, want 1", count, err)
	}
	after = unchanged("repeat kill pass", after)
	if row := after[repeat]; row.Outcome != "COOLDOWN" || row.Amount != 0 {
		t.Fatalf("repeat kill = %+v, want COOLDOWN 0", row)
	}
	if count, err = restarted.ReconcileServerAwards(ctx, server.ID); err != nil || count != 0 {
		t.Fatalf("pass after the cooldown decision: count=%d err=%v, want 0", count, err)
	}
	after = unchanged("pass after the cooldown decision", after)

	// The reconcile runs in every process (docs/MULTI_PROCESS.md). Two processes that see the same
	// four missing kills at once must still leave one award per kill.
	for i := 0; i < 4; i++ {
		newKill(7+i, victims[5+i], start.Add(time.Duration(10+i)*time.Minute))
	}
	startBoth := make(chan struct{})
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		repo := NewRankedRepository(db.Pool)
		go func() {
			<-startBoth
			_, err := repo.ReconcileServerAwards(ctx, server.ID)
			errs <- err
		}()
	}
	close(startBoth)
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent reconcile: %v", err)
		}
	}
	after = unchanged("concurrent passes", after)
	if len(after) != 10 {
		t.Fatalf("%d awards after two concurrent passes, want one per kill (10)", len(after))
	}
	if count, err = restarted.ReconcileServerAwards(ctx, server.ID); err != nil || count != 0 {
		t.Fatalf("pass after the concurrent ones: count=%d err=%v, want 0", count, err)
	}
	after = unchanged("final pass", after)

	// The standings are the ledger: no kill counted twice.
	var total int64
	for _, row := range after {
		total += row.Amount
	}
	standings, err := restarted.ServerStandings(ctx, server.ID, 15)
	if err != nil || len(standings) != 1 || standings[0].PlayerID != attacker || standings[0].RP != total {
		t.Fatalf("standings = %+v, %v; want one row for the attacker with %d RP", standings, err, total)
	}
}
