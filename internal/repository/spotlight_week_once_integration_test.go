//go:build integration

package repository

import (
	"context"
	"testing"
	"time"
)

// Protected behaviour (audit C02): the network keeps one server of the week per week. The
// in-process due check only limits how often a process looks; this stored row is what stops a
// second process, or the same process after a restart, from picking the week again.
func TestSpotlightWeekIsSavedOnce(t *testing.T) {
	db, _ := newLocationTestDB(t)
	ctx := context.Background()
	repo := NewUpgradeRepository(db.Pool)
	// A Monday far in the future, so it never meets a week another test or the running clock uses.
	week := RecapWeekStart(time.Date(2190, 1, 4, 0, 0, 0, 0, time.UTC)).AddDate(0, 0, 7*int(time.Now().UnixNano()%5000))
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(context.Background(), `DELETE FROM network_spotlight WHERE week_start=$1::DATE`, week.Format("2006-01-02"))
	})
	first := Spotlight{WeekStart: week, InstallationID: 11, ServerID: 21, GuildID: 31, Name: "First pick", Platform: "PLAYSTATION", ActivePlayers: 5, Kills: 9}
	if saved, err := repo.SaveSpotlight(ctx, first); err != nil || !saved {
		t.Fatalf("first save = %v, %v; want saved", saved, err)
	}
	second := first
	second.InstallationID, second.Name = 12, "Second pick"
	if saved, err := repo.SaveSpotlight(ctx, second); err != nil || saved {
		t.Fatalf("second save for the same week = %v, %v; want not saved", saved, err)
	}
	got, err := repo.SpotlightFor(ctx, week)
	if err != nil || got == nil || !got.WeekStart.Equal(week) || got.InstallationID != 11 || got.Name != "First pick" {
		t.Fatalf("stored pick = %+v, %v; want the first pick of %s", got, err, week.Format("2006-01-02"))
	}
}
