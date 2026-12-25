package repository

import (
	"strings"
	"testing"
)

// The two player profile lookups share their column list and scan (L04). These are the two query
// texts in full: nothing may change a byte of the SQL unnoticed, and the lookups must share
// everything before their WHERE. Since F7 the by-name lookup also orders its matches (most
// recently seen first, then lowest player id) and takes one, so a shared display name always
// gives the same player.
func TestPlayerProfileQueriesKeepTheirText(t *testing.T) {
	const byName = `
SELECT p.display_name,
       (SELECT COUNT(*) FROM kills k WHERE k.guild_id=$1 AND k.killer_player_id=p.id) AS kills,
       dc.deaths, dc.pvp_deaths,
       (SELECT MAX(k.distance) FROM kills k WHERE k.guild_id=$1 AND k.killer_player_id=p.id) AS longest,
       p.last_seen_at
FROM players p
` + profileDeathsJoin + `
WHERE p.guild_id=$1 AND LOWER(p.display_name)=LOWER($2)
ORDER BY p.last_seen_at DESC, p.id ASC
LIMIT 1`
	const byID = `
SELECT p.display_name,
       (SELECT COUNT(*) FROM kills k WHERE k.guild_id=$1 AND k.killer_player_id=p.id) AS kills,
       dc.deaths, dc.pvp_deaths,
       (SELECT MAX(k.distance) FROM kills k WHERE k.guild_id=$1 AND k.killer_player_id=p.id) AS longest,
       p.last_seen_at
FROM players p
` + profileDeathsJoin + `
WHERE p.guild_id=$1 AND p.id=$2`

	if playerProfileByNameQuery != byName {
		t.Errorf("the by-name query changed:\n%s", playerProfileByNameQuery)
	}
	if playerProfileByIDQuery != byID {
		t.Errorf("the by-id query changed:\n%s", playerProfileByIDQuery)
	}
	nameHead, nameWhere, okName := strings.Cut(playerProfileByNameQuery, "\nWHERE ")
	idHead, idWhere, okID := strings.Cut(playerProfileByIDQuery, "\nWHERE ")
	if !okName || !okID || nameHead != idHead {
		t.Fatal("the two lookups must share everything before their WHERE")
	}
	if nameWhere != "p.guild_id=$1 AND LOWER(p.display_name)=LOWER($2)\nORDER BY p.last_seen_at DESC, p.id ASC\nLIMIT 1" || idWhere != "p.guild_id=$1 AND p.id=$2" {
		t.Fatalf("WHERE clauses: by name %q, by id %q", nameWhere, idWhere)
	}
	if playerNameCountQuery != `SELECT COUNT(*) FROM players p WHERE p.guild_id=$1 AND LOWER(p.display_name)=LOWER($2)` {
		t.Errorf("the name count query changed:\n%s", playerNameCountQuery)
	}
}
