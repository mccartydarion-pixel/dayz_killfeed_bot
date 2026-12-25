//go:build integration

package repository

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/linking"
)

// These tests pin the outputs of two pairs of reads that share their internals (L04): the
// guild-scoped display-name read of the bounty and economy repositories, and the player profile
// by name and by player id.

// otherGuild adds a second guild with one player, for the tenant checks.
func (w *pvpDeathWorld) otherGuild(name string) (guildID, playerID int64) {
	w.t.Helper()
	ctx := context.Background()
	if err := w.db.Pool.QueryRow(ctx, `INSERT INTO guilds(discord_guild_id) VALUES($1) RETURNING id`,
		fmt.Sprintf("l04-other-%d-%d", w.suffix, pvpDeathSeq.Add(1))).Scan(&guildID); err != nil {
		w.t.Fatal(err)
	}
	if err := w.db.Pool.QueryRow(ctx, `INSERT INTO players(guild_id,dayz_player_id,display_name) VALUES($1,$2,$3) RETURNING id`,
		guildID, fmt.Sprintf("l04-%d-%d", w.suffix, pvpDeathSeq.Add(1)), name).Scan(&playerID); err != nil {
		w.t.Fatal(err)
	}
	return guildID, playerID
}

func TestBountyAndEconomyPlayerNameAgree(t *testing.T) {
	w := newPvPDeathWorld(t)
	bounty, economy := NewBountyRepository(w.db.Pool), NewEconomyRepository(w.db.Pool)
	plain := w.player("Target")
	odd := w.player(`O'Brien "x" <@&1> 名前`)
	blank := w.player("")
	otherGuild, foreign := w.otherGuild("Foreigner")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	cases := []struct {
		name     string
		ctx      context.Context
		guild    int64
		player   int64
		wantName string
		wantOK   bool
		wantErr  bool
	}{
		{name: "player of the guild", guild: w.guildID, player: plain, wantName: "Target", wantOK: true},
		{name: "name with quotes, mention syntax and non-ASCII", guild: w.guildID, player: odd, wantName: `O'Brien "x" <@&1> 名前`, wantOK: true},
		{name: "empty display name is found", guild: w.guildID, player: blank, wantName: "", wantOK: true},
		{name: "player of another guild", guild: w.guildID, player: foreign},
		{name: "guild's player asked for through another guild", guild: otherGuild, player: plain},
		{name: "other guild's own player", guild: otherGuild, player: foreign, wantName: "Foreigner", wantOK: true},
		{name: "player id that does not exist", guild: w.guildID, player: 1 << 62},
		{name: "player id zero", guild: w.guildID, player: 0},
		{name: "guild id zero", guild: 0, player: plain},
		{name: "cancelled context", ctx: cancelled, guild: w.guildID, player: plain, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			bName, bOK, bErr := bounty.PlayerName(ctx, tc.guild, tc.player)
			eName, eOK, eErr := economy.PlayerName(ctx, tc.guild, tc.player)
			t.Logf("bounty=(%q,%v,%v) economy=(%q,%v,%v)", bName, bOK, bErr, eName, eOK, eErr)
			if bName != eName || bOK != eOK || fmt.Sprint(bErr) != fmt.Sprint(eErr) {
				t.Fatalf("the two reads disagree: bounty=(%q,%v,%v) economy=(%q,%v,%v)", bName, bOK, bErr, eName, eOK, eErr)
			}
			if bName != tc.wantName || bOK != tc.wantOK || (bErr != nil) != tc.wantErr {
				t.Fatalf("got (%q,%v,%v), want (%q,%v,err=%v)", bName, bOK, bErr, tc.wantName, tc.wantOK, tc.wantErr)
			}
		})
	}
}

func profileText(p *PlayerProfile) string {
	if p == nil {
		return "<nil>"
	}
	longest := "none"
	if p.LongestKill != nil {
		longest = fmt.Sprintf("%.1f", *p.LongestKill)
	}
	return fmt.Sprintf("%q kills=%d deaths=%d pvp=%d longest=%s seen=%v", p.DisplayName, p.Kills, p.Deaths, p.PvPDeaths, longest, !p.LastSeen.IsZero())
}

func TestPlayerProfileByNameAndByID(t *testing.T) {
	w := newPvPDeathWorld(t)
	ctx := context.Background()
	at := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	tick := func() time.Time { at = at.Add(time.Minute); return at }
	killAt := func(killer, victim int64, distance float64) {
		t.Helper()
		rec := w.record(killer, victim, tick())
		rec.Distance = &distance
		if _, err := w.kills.InsertKillReturning(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	linked, unlinked, idle := w.player("Linked"), w.player("Unlinked"), w.player("Idle")
	twinA, twinB, twinC := w.player("Twin"), w.player("Twin"), w.player("tWIN")
	otherGuild, foreign := w.otherGuild("Linked") // same name in another guild

	// Linked has a VERIFIED Discord link; nobody else has a link of any kind.
	links := NewLinkRepository(w.db.Pool)
	discordUser := fmt.Sprintf("l04-user-%d", w.suffix)
	if err := links.CreatePending(ctx, linking.LinkRecord{GuildID: w.guildID, DiscordUserID: discordUser, PlayerID: linked, RequestedName: "Linked",
		Status: linking.StatusPending, ChallengeHash: "hash", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := links.Verify(ctx, w.guildID, discordUser, linked); err != nil {
		t.Fatal(err)
	}
	if got, err := links.GetVerifiedPlayerByDiscord(ctx, w.guildID, discordUser); err != nil || got != linked {
		t.Fatalf("fixture: verified link = %d, %v", got, err)
	}

	// Linked: 3 kills (longest 250.5), killed once by a player, one other death.
	killAt(linked, unlinked, 120)
	killAt(linked, unlinked, 250.5)
	killAt(linked, unlinked, 30)
	killAt(unlinked, linked, 80)
	w.otherDeath(linked, DeathTypeSuicide, tick())
	// Unlinked: 1 kill (above), 3 PvP deaths (above). Idle: nothing at all.
	// The three twins differ by their kill counts: 1, 2 and 4.
	for i, twin := range []int64{twinA, twinB, twinB, twinC, twinC, twinC, twinC} {
		killAt(twin, idle, float64(10+i))
	}

	// By player id: exact, one row per id.
	byID := []struct {
		name   string
		guild  int64
		player int64
		want   string
	}{
		{"linked player", w.guildID, linked, `"Linked" kills=3 deaths=2 pvp=1 longest=250.5 seen=true`},
		{"unlinked player", w.guildID, unlinked, `"Unlinked" kills=1 deaths=3 pvp=3 longest=80.0 seen=true`},
		{"player with no kills", w.guildID, idle, `"Idle" kills=0 deaths=7 pvp=7 longest=none seen=true`},
		{"first of two identical names", w.guildID, twinA, `"Twin" kills=1 deaths=0 pvp=0 longest=10.0 seen=true`},
		{"second of two identical names", w.guildID, twinB, `"Twin" kills=2 deaths=0 pvp=0 longest=12.0 seen=true`},
		{"same name in another case", w.guildID, twinC, `"tWIN" kills=4 deaths=0 pvp=0 longest=16.0 seen=true`},
		{"missing player", w.guildID, 1 << 62, "<nil>"},
		{"player id zero", w.guildID, 0, "<nil>"},
		{"player of another guild", w.guildID, foreign, "<nil>"},
		{"this guild's player through another guild", otherGuild, linked, "<nil>"},
		{"other guild's own player", otherGuild, foreign, `"Linked" kills=0 deaths=0 pvp=0 longest=none seen=true`},
	}
	for _, tc := range byID {
		t.Run("by id/"+tc.name, func(t *testing.T) {
			prof, err := w.stats.GetPlayerProfileByPlayerID(ctx, tc.guild, tc.player)
			t.Logf("%s err=%v", profileText(prof), err)
			if err != nil || profileText(prof) != tc.want {
				t.Fatalf("got %s err=%v, want %s", profileText(prof), err, tc.want)
			}
		})
	}

	// By name: case-insensitive within the guild. A name several players share returns one of them
	// (the query has no ORDER BY, so which one is not defined); the id lookup tells them apart.
	twins := []string{
		`"Twin" kills=1 deaths=0 pvp=0 longest=10.0 seen=true`,
		`"Twin" kills=2 deaths=0 pvp=0 longest=12.0 seen=true`,
		`"tWIN" kills=4 deaths=0 pvp=0 longest=16.0 seen=true`,
	}
	byName := []struct {
		name   string
		guild  int64
		lookup string
		want   []string
	}{
		{"linked player", w.guildID, "Linked", []string{`"Linked" kills=3 deaths=2 pvp=1 longest=250.5 seen=true`}},
		{"linked player, other case", w.guildID, "lINKED", []string{`"Linked" kills=3 deaths=2 pvp=1 longest=250.5 seen=true`}},
		{"unlinked player", w.guildID, "Unlinked", []string{`"Unlinked" kills=1 deaths=3 pvp=3 longest=80.0 seen=true`}},
		{"player with no kills", w.guildID, "idle", []string{`"Idle" kills=0 deaths=7 pvp=7 longest=none seen=true`}},
		{"duplicate display names", w.guildID, "Twin", twins},
		{"duplicate display names, other case", w.guildID, "TWIN", twins},
		{"missing player", w.guildID, "Nobody", []string{"<nil>"}},
		{"empty name", w.guildID, "", []string{"<nil>"}},
		{"a prefix is not a match", w.guildID, "Link", []string{"<nil>"}},
		{"LIKE wildcards are literal", w.guildID, "Link%", []string{"<nil>"}},
		{"name only present in another guild", w.guildID, "Foreigner", []string{"<nil>"}},
		{"same name, other guild's own row", otherGuild, "Linked", []string{`"Linked" kills=0 deaths=0 pvp=0 longest=none seen=true`}},
	}
	for _, tc := range byName {
		t.Run("by name/"+tc.name, func(t *testing.T) {
			prof, err := w.stats.GetPlayerProfile(ctx, tc.guild, tc.lookup)
			got := profileText(prof)
			if len(tc.want) == 1 {
				t.Logf("%s err=%v", got, err)
			} else {
				t.Logf("one of %d candidates returned, err=%v", len(tc.want), err)
			}
			ok := false
			for _, want := range tc.want {
				ok = ok || got == want
			}
			if err != nil || !ok {
				t.Fatalf("got %s err=%v, want one of %v", got, err, tc.want)
			}
		})
	}

	// Errors keep each lookup's own prefix.
	t.Run("cancelled context", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		prof, err := w.stats.GetPlayerProfile(cancelled, w.guildID, "Linked")
		t.Logf("by name: %s err=%v", profileText(prof), err)
		if prof != nil || err == nil || !strings.HasPrefix(err.Error(), "get player profile: ") {
			t.Fatalf("by name: got %s err=%v", profileText(prof), err)
		}
		prof, err = w.stats.GetPlayerProfileByPlayerID(cancelled, w.guildID, linked)
		t.Logf("by id: %s err=%v", profileText(prof), err)
		if prof != nil || err == nil || !strings.HasPrefix(err.Error(), "get player profile by id: ") {
			t.Fatalf("by id: got %s err=%v", profileText(prof), err)
		}
	})
}
