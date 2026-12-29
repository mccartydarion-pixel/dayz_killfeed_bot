//go:build integration

package repository

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"
)

// TestIdentityReadSpeed measures the reads behind each screen of Account Link 2.0 with
// IDENTITY_SPEED_PLAYERS players in the community (default 3,000; the report used 50,000, which takes
// two minutes to clean up). It is a measurement: it only fails when a read is far off.
func TestIdentityReadSpeed(t *testing.T) {
	w := newIdentityWorld(t, nil)
	players, err := strconv.Atoi(os.Getenv("IDENTITY_SPEED_PLAYERS"))
	if err != nil || players < 1 {
		players = 3000
	}
	player, dayz := w.newPlayer()
	user := w.user()
	w.prove(user, player, dayz)
	w.exec(`INSERT INTO players(guild_id,dayz_player_id,display_name) SELECT $1,'speed-'||g,'Speed'||g FROM generate_series(1,$2::int) g`, w.GuildRowID, players)
	t.Cleanup(func() {
		w.exec(`DELETE FROM players WHERE guild_id=$1 AND dayz_player_id LIKE 'speed-%'`, w.GuildRowID)
	})
	w.exec(`ANALYZE players`)
	var discordGuild string
	if err := w.repo.pool.QueryRow(w.ctx(), `SELECT discord_guild_id FROM guilds WHERE id=$1`, w.GuildRowID).Scan(&discordGuild); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		name string
		run  func(n int) error
	}{
		{"find a name", func(n int) error {
			_, err := w.repo.FindIdentityPlayers(w.ctx(), w.GuildRowID, []string{fmt.Sprintf("speed%d", 1+n*97%players)})
			return err
		}},
		{"community and servers", func(int) error { _, err := w.repo.Community(w.ctx(), discordGuild); return err }},
		{"where a member stands", func(int) error { _, err := w.svc.Overview(w.ctx(), w.GuildRowID, user); return err }},
		{"services on the card", func(int) error {
			_, err := w.repo.Services(w.ctx(), w.GuildRowID, w.ServerRowID, player, user)
			return err
		}},
		{"a gesture nobody waits for", func(n int) error {
			_, err := w.repo.ApplyEmote(w.ctx(), w.GuildRowID, w.ServerRowID, fmt.Sprintf("speed-%d", n+1), "EmoteSalute", time.Now())
			return err
		}},
	} {
		took := make([]time.Duration, 0, 300)
		for n := 0; n < 300; n++ {
			at := time.Now()
			if err := m.run(n); err != nil {
				t.Fatal(m.name, err)
			}
			took = append(took, time.Since(at))
		}
		slices.Sort(took)
		t.Logf("%-28s median %-10s 95%% under %-10s slowest %s", m.name, took[150].Round(10*time.Microsecond), took[285].Round(10*time.Microsecond), took[299].Round(10*time.Microsecond))
		if took[150] > 200*time.Millisecond {
			t.Errorf("%s takes %s", m.name, took[150])
		}
	}
}
