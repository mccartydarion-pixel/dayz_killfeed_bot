//go:build integration

package repository

import (
	"context"
	"testing"
	"time"
)

// F7 (evidence/F7-stats-duplicate-names-bot.md): a display name several players of a guild share.
// The by-name profile lookup returns the most recently seen of them (players.last_seen_at, the
// convention of PlayerRepository.FindByDisplayName), the lowest player id on a tie, and says how
// many others share the name. It never returns or counts a player of another guild.

// f7Seen sets a player's last_seen_at. The UPDATE also moves the row to a new place in the table,
// so a lookup with no ORDER BY does not happen to return rows in the order they were inserted.
func (w *pvpDeathWorld) f7Seen(guildID, playerID int64, at time.Time) {
	w.t.Helper()
	if _, err := w.db.Pool.Exec(context.Background(), `UPDATE players SET last_seen_at=$3 WHERE guild_id=$1 AND id=$2`, guildID, playerID, at); err != nil {
		w.t.Fatal(err)
	}
}

func TestF7ProfileByNameWithDuplicateDisplayNames(t *testing.T) {
	w := newPvPDeathWorld(t)
	ctx := context.Background()
	base := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	idle := w.player("F7Idle")
	kills := func(killer int64, n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			w.kill(killer, idle, base.Add(time.Duration(i)*time.Second))
		}
	}

	// Three players named Twin (one in another letter case). They are told apart by their kill
	// counts: 1, 2 and 3. The most recently seen is the middle one by id.
	twinOld, twinNew, twinMid := w.player("Twin"), w.player("tWIN"), w.player("Twin")
	kills(twinOld, 1)
	kills(twinNew, 2)
	kills(twinMid, 3)
	w.f7Seen(w.guildID, twinMid, base.Add(2*time.Hour))
	w.f7Seen(w.guildID, twinOld, base.Add(1*time.Hour))
	w.f7Seen(w.guildID, twinNew, base.Add(3*time.Hour)) // most recently seen, updated last

	// Two players named Tie seen at the same instant: the lowest player id is shown.
	tieLow, tieHigh := w.player("Tie"), w.player("Tie")
	kills(tieLow, 4)
	kills(tieHigh, 5)
	w.f7Seen(w.guildID, tieHigh, base.Add(time.Hour))
	w.f7Seen(w.guildID, tieLow, base.Add(time.Hour)) // updated last: stored after tieHigh

	// One player named Solo. Another guild has a Solo and a Twin, both seen later than anyone here.
	solo := w.player("Solo")
	kills(solo, 6)
	otherGuild, otherSolo := w.otherGuild("Solo")
	w.f7Seen(otherGuild, otherSolo, base.Add(100*time.Hour))
	var otherTwin int64
	if err := w.db.Pool.QueryRow(ctx, `INSERT INTO players(guild_id,dayz_player_id,display_name,last_seen_at) VALUES($1,$2,'Twin',$3) RETURNING id`,
		otherGuild, "f7-other-twin", base.Add(100*time.Hour)).Scan(&otherTwin); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		guild      int64
		lookup     string
		wantName   string
		wantKills  int64
		wantOthers int
	}{
		{"one match is unchanged", w.guildID, "Solo", "Solo", 6, 0},
		{"one match, other case", w.guildID, "sOLO", "Solo", 6, 0},
		{"several: the most recently seen", w.guildID, "Twin", "tWIN", 2, 2},
		{"several, other case: the same player", w.guildID, "TWIN", "tWIN", 2, 2},
		{"a tie on last seen: the lowest player id", w.guildID, "Tie", "Tie", 4, 1},
		{"another guild sees only its own Solo", otherGuild, "Solo", "Solo", 0, 0},
		{"another guild sees only its own Twin", otherGuild, "Twin", "Twin", 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Asked several times: the answer does not change between calls.
			for i := 0; i < 3; i++ {
				prof, err := w.stats.GetPlayerProfile(ctx, tc.guild, tc.lookup)
				if err != nil || prof == nil {
					t.Fatalf("got %v, err %v", prof, err)
				}
				if prof.DisplayName != tc.wantName || prof.Kills != tc.wantKills || prof.SameNameOthers != tc.wantOthers {
					t.Fatalf("got %q kills=%d others=%d, want %q kills=%d others=%d", prof.DisplayName, prof.Kills, prof.SameNameOthers, tc.wantName, tc.wantKills, tc.wantOthers)
				}
			}
		})
	}

	t.Run("no match", func(t *testing.T) {
		if prof, err := w.stats.GetPlayerProfile(ctx, w.guildID, "F7Nobody"); prof != nil || err != nil {
			t.Fatalf("got %v, err %v; want nil, nil", prof, err)
		}
	})
	t.Run("the by-id lookup reports no shared name", func(t *testing.T) {
		prof, err := w.stats.GetPlayerProfileByPlayerID(ctx, w.guildID, twinOld)
		if err != nil || prof == nil || prof.Kills != 1 || prof.SameNameOthers != 0 {
			t.Fatalf("got %+v, err %v", prof, err)
		}
	})
}
