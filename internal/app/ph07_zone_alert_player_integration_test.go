//go:build integration

package app

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// PH07, website half: a zone's alert player gets direct messages that say where a base is and
// who walked into it. PUT .../zones/{zoneID}/alert-player names the player by in-game name, and a
// name is not unique on a server: with several matches nothing is stored until the request says
// which one (playerId), and the pick is checked against the current matches.

func TestPH07ZoneAlertPlayerOnASharedNamePostgres(t *testing.T) {
	w := newZoneWorld(t)
	w.a.Upgrades = repository.NewUpgradeRepository(w.a.DB.Pool)
	ctx := context.Background()
	owner := w.f.OwnerDiscordID
	n := time.Now().UnixNano() % 1_000_000
	shared, solo := fmt.Sprintf("Twin%d", n), fmt.Sprintf("Solo%d", n)

	// Another guild with a player of the same name: never a candidate here.
	var otherGuild int64
	if err := w.a.DB.Pool.QueryRow(ctx, `INSERT INTO guilds(discord_guild_id) VALUES($1) RETURNING id`, fmt.Sprintf("ph07-zone-other-%d", time.Now().UnixNano())).Scan(&otherGuild); err != nil {
		t.Fatal(err)
	}
	seen := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	player := func(guild int64, name string, at time.Time) int64 {
		t.Helper()
		var id int64
		if err := w.a.DB.Pool.QueryRow(ctx, `INSERT INTO players(guild_id, dayz_player_id, display_name, first_seen_at, last_seen_at) VALUES($1,$2,$3,$4,$4) RETURNING id`,
			guild, fmt.Sprintf("PRIVATE-GAME-ID-%d-%s-%d", guild, name, at.Unix()), name, at).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	older := player(w.guildID, shared, seen)
	newer := player(w.guildID, strings.ToUpper(shared), seen.Add(time.Hour))
	only := player(w.guildID, solo, seen)
	foreign := player(otherGuild, shared, seen.Add(2*time.Hour))

	rr := w.call(w.a.handleCreateZone, http.MethodPost, w.path("/zones"), owner,
		createZoneRequest{Name: "Base", ZoneType: repository.ZoneTypeSafezone, CenterX: 0, CenterZ: 0, Radius: 50}, nil)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create zone: %d %s", rr.Code, rr.Body.String())
	}
	zone := decodeBody[zoneDTO](t, rr)
	vars := map[string]string{"zoneID": strconv.FormatInt(zone.ID, 10)}
	put := func(body any) (int, string) {
		t.Helper()
		rr := w.call(w.a.handlePutZoneAlertPlayer, http.MethodPut, w.path("/zones/x/alert-player"), owner, body, vars)
		return rr.Code, rr.Body.String()
	}
	stored := func() int64 {
		t.Helper()
		p, err := w.a.Upgrades.ZoneAlertPlayer(ctx, w.f.InstallationID, zone.ID)
		if err != nil {
			t.Fatal(err)
		}
		if p == nil {
			return 0
		}
		return p.PlayerID
	}

	// The name alone: refused, nothing stored, the candidates are this server's two players.
	code, body := put(map[string]any{"name": shared})
	if code != http.StatusConflict || !strings.Contains(body, `"code":"PLAYER_NAME_AMBIGUOUS"`) || stored() != 0 {
		t.Fatalf("a shared name must be refused with nothing stored: %d %s (stored %d)", code, body, stored())
	}
	for _, want := range []string{fmt.Sprintf(`"playerId":%d`, older), fmt.Sprintf(`"playerId":%d`, newer)} {
		if !strings.Contains(body, want) {
			t.Fatalf("the answer must list candidate %s: %s", want, body)
		}
	}
	if strings.Contains(body, fmt.Sprintf(`"playerId":%d`, foreign)) || strings.Contains(body, "PRIVATE-GAME-ID") {
		t.Fatalf("the answer shows another guild's player or a game account id: %s", body)
	}
	if strings.Index(body, fmt.Sprintf(`"playerId":%d`, newer)) > strings.Index(body, fmt.Sprintf(`"playerId":%d`, older)) {
		t.Fatalf("candidates must be most recently seen first: %s", body)
	}

	// A playerId that is not one of the name's players on this server: refused, nothing stored.
	for what, id := range map[string]int64{"another guild's player of that name": foreign, "this server's player of another name": only, "no such player": 1 << 60} {
		if code, body := put(map[string]any{"name": shared, "playerId": id}); code != http.StatusNotFound || stored() != 0 {
			t.Fatalf("%s: %d %s (stored %d)", what, code, body, stored())
		}
	}
	if code, body := put(map[string]any{"playerId": older}); code != http.StatusBadRequest || stored() != 0 {
		t.Fatalf("playerId without a name: %d %s", code, body)
	}

	// The pick: the older player, which the lookup before this change would not have chosen.
	if code, body := put(map[string]any{"name": shared, "playerId": older}); code != http.StatusOK || stored() != older {
		t.Fatalf("the pick: %d %s (stored %d, want %d)", code, body, stored(), older)
	}
	// The same request again changes nothing.
	if code, _ := put(map[string]any{"name": shared, "playerId": older}); code != http.StatusOK || stored() != older {
		t.Fatalf("the pick repeated: %d (stored %d)", code, stored())
	}

	// A pick that went stale: the listed player was renamed before the second request.
	if _, err := w.a.DB.Pool.Exec(ctx, `UPDATE players SET display_name='Renamed' || id WHERE id=$1`, newer); err != nil {
		t.Fatal(err)
	}
	if code, body := put(map[string]any{"name": shared, "playerId": newer}); code != http.StatusNotFound || stored() != older {
		t.Fatalf("a renamed pick: %d %s (stored %d, want it unchanged at %d)", code, body, stored(), older)
	}

	// Unchanged behaviour: a unique name is stored at once, an unknown name is 404, an empty name clears.
	if code, body := put(map[string]any{"name": solo}); code != http.StatusOK || stored() != only {
		t.Fatalf("a unique name: %d %s (stored %d)", code, body, stored())
	}
	if code, _ := put(map[string]any{"name": "nobody-by-this-name"}); code != http.StatusNotFound || stored() != only {
		t.Fatalf("an unknown name: %d (stored %d)", code, stored())
	}
	if code, _ := put(map[string]any{"name": ""}); code != http.StatusOK || stored() != 0 {
		t.Fatalf("clearing: %d (stored %d)", code, stored())
	}

	// A member without ZONE_MANAGE cannot learn the candidates.
	mod := zoneActor(t, w, "moderator")
	w.mapRole(mod, "role-mod", "MODERATOR")
	if _, err := w.a.DB.Pool.Exec(ctx, `UPDATE players SET display_name=$2 WHERE id=$1`, newer, shared); err != nil {
		t.Fatal(err)
	}
	rr = w.call(w.a.handlePutZoneAlertPlayer, http.MethodPut, w.path("/zones/x/alert-player"), mod, map[string]any{"name": shared}, vars)
	if rr.Code != http.StatusForbidden || strings.Contains(rr.Body.String(), "candidates") {
		t.Fatalf("a Moderator: %d %s", rr.Code, rr.Body.String())
	}
}
