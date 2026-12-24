package repository

import (
	"strings"
	"testing"
)

// The two player profile lookups share their column list and scan (L04). These are the two query
// texts exactly as each lookup spelled them out before they shared it: the sharing must not change
// a byte of the SQL, and the lookups must differ in their WHERE line only.
func TestPlayerProfileQueriesKeepTheirText(t *testing.T) {
	const byName = `
SELECT p.display_name,
       (SELECT COUNT(*) FROM kills k WHERE k.guild_id=$1 AND k.killer_player_id=p.id) AS kills,
       dc.deaths, dc.pvp_deaths,
       (SELECT MAX(k.distance) FROM kills k WHERE k.guild_id=$1 AND k.killer_player_id=p.id) AS longest,
       p.last_seen_at
FROM players p
` + profileDeathsJoin + `
WHERE p.guild_id=$1 AND LOWER(p.display_name)=LOWER($2)`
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
	if nameWhere != "p.guild_id=$1 AND LOWER(p.display_name)=LOWER($2)" || idWhere != "p.guild_id=$1 AND p.id=$2" {
		t.Fatalf("WHERE clauses: by name %q, by id %q", nameWhere, idWhere)
	}
}
