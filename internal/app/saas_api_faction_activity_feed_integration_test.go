//go:build integration

package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"testing"
	"time"
)

// The installation-wide faction activity read over the real route and a real PostgreSQL: its
// shape, its limits, its access, its tenancy, and that it is the per-faction reads merged.

func (w *factionWorld) feedPath(f installationFixture, query string) string {
	return fmt.Sprintf("/api/saas/organizations/%d/installations/%d/faction-activity%s", f.OrgID, f.InstallationID, query)
}

func TestInstallationFactionActivityEndpoint(t *testing.T) {
	w := newFactionWorld(t)
	leaderA, leaderB, joiner, reader := w.players[0], w.players[1], w.players[2], w.players[3]

	// An installation with no faction: a real, empty feed.
	if body := string(bytes.TrimSpace(w.expect(w.do(http.MethodGet, w.feedPath(w.a1, ""), reader, nil), http.StatusOK, "empty feed").Body)); body != `{"items":[],"limit":12}` {
		t.Fatalf("an installation without factions: %s", body)
	}

	playerA := w.linkPlayer(w.a1, leaderA, "Chief A")
	playerB := w.linkPlayer(w.a1, leaderB, "Chief B")
	fa := w.createFaction(w.a1, leaderA, "Feed Alpha", "FDA", "OPEN")
	fb := w.createFaction(w.a1, leaderB, "Feed Bravo", "FDB", "OPEN")
	ida, idb := idOf(fa), idOf(fb)
	secret := "MY PRIVATE APPLICATION TEXT"
	app := w.expect(w.do(http.MethodPost, w.path(w.a1, fmt.Sprintf("/%d/applications", ida)), joiner, map[string]any{"message": secret}), http.StatusCreated, "apply").JSON(t)
	w.expect(w.do(http.MethodPost, w.path(w.a1, fmt.Sprintf("/%d/applications/%d/accept", ida, idOf(app))), leaderA, nil), http.StatusOK, "accept")
	mid := w.memberIDByDiscord(ida, leaderA, joiner)
	w.expect(w.do(http.MethodDelete, w.path(w.a1, fmt.Sprintf("/%d/members/%d", ida, mid)), leaderA, nil), http.StatusOK, "remove")
	// Kills after everything above, two factions interleaved, several in one second.
	base := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	for i := 0; i < 14; i++ {
		w.insertKill(w.a1, playerA, base.Add(time.Duration(i/3)*time.Second+time.Duration(i)*time.Millisecond), i%4 == 0)
		w.insertKill(w.a1, playerB, base.Add(time.Duration(i/3)*time.Second+time.Duration(i)*time.Millisecond), i%5 == 0)
	}
	// Another tenant's faction and kill never show here.
	playerOther := w.linkPlayer(w.b1, leaderB, "Elsewhere")
	fo := w.createFaction(w.b1, leaderB, "Other Tenant", "OTH", "OPEN")
	w.insertKill(w.b1, playerOther, base.Add(time.Hour), false)

	type item struct {
		FactionID   int64           `json:"factionId"`
		FactionName string          `json:"factionName"`
		Event       json.RawMessage `json:"event"`
	}
	type event struct {
		ID         string `json:"id"`
		OccurredAt string `json:"occurredAt"`
	}
	feed := func(f installationFixture, query, actor string) (items []item, limit int, raw []byte) {
		t.Helper()
		raw = w.expect(w.do(http.MethodGet, w.feedPath(f, query), actor, nil), http.StatusOK, "feed "+query).Body
		var page struct {
			Items      []item `json:"items"`
			Limit      int    `json:"limit"`
			NextCursor *string
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatalf("%v: %s", err, raw)
		}
		return page.Items, page.Limit, raw
	}
	// What the website does today: each faction's own newest 20, in directory order (newest
	// faction first), sorted newest first on the published second, cut to n.
	names := map[int64]string{ida: "Feed Alpha", idb: "Feed Bravo"}
	oldWay := func(n int) []item {
		t.Helper()
		var all []item
		for _, id := range []int64{idb, ida} {
			var page struct {
				Items []json.RawMessage `json:"items"`
			}
			if err := json.Unmarshal(w.expect(w.do(http.MethodGet, w.path(w.a1, fmt.Sprintf("/%d/activity?limit=20", id)), reader, nil), http.StatusOK, "per-faction").Body, &page); err != nil {
				t.Fatal(err)
			}
			for _, e := range page.Items {
				all = append(all, item{id, names[id], e})
			}
		}
		at := func(i item) int64 {
			var e event
			if err := json.Unmarshal(i.Event, &e); err != nil {
				t.Fatal(err)
			}
			ts, err := time.Parse(time.RFC3339, e.OccurredAt)
			if err != nil {
				t.Fatal(err)
			}
			return ts.Unix()
		}
		sort.SliceStable(all, func(i, j int) bool { return at(all[i]) > at(all[j]) })
		if len(all) > n {
			all = all[:n]
		}
		return all
	}
	if idb < ida {
		t.Fatalf("the second faction must be the newer one: %d %d", ida, idb)
	}
	for _, c := range []struct {
		query string
		limit int
	}{{"", 12}, {"?limit=1", 1}, {"?limit=5", 5}, {"?limit=20", 20}, {"?limit=100000", 20}} {
		got, limit, raw := feed(w.a1, c.query, reader)
		want := oldWay(c.limit)
		if limit != c.limit || len(got) != c.limit {
			t.Fatalf("%q: limit %d with %d items, want %d", c.query, limit, len(got), c.limit)
		}
		a, _ := json.Marshal(got)
		b, _ := json.Marshal(want)
		if !bytes.Equal(a, b) {
			t.Fatalf("%q: the one read is not the per-faction reads merged\n one read: %s\n merged:   %s", c.query, a, b)
		}
		var top map[string]json.RawMessage
		if err := json.Unmarshal(raw, &top); err != nil || len(top) != 2 {
			t.Fatalf("%q: the page has exactly items and limit: %s", c.query, raw)
		}
	}
	// Both factions are in the default page, each item named, and nothing private is.
	items, _, raw := feed(w.a1, "?limit=20", reader)
	seen := map[int64]bool{}
	for _, it := range items {
		seen[it.FactionID] = true
		if it.FactionName != names[it.FactionID] {
			t.Fatalf("item of faction %d is named %q", it.FactionID, it.FactionName)
		}
	}
	if !seen[ida] || !seen[idb] {
		t.Fatalf("the feed mixes the installation's factions: %v", seen)
	}
	for _, banned := range []string{secret, "\"userId\"", "REMOVED", "reviewed", "message", "Other Tenant", "Elsewhere"} {
		if bytes.Contains(raw, []byte(banned)) {
			t.Errorf("the feed must not contain %q", banned)
		}
	}
	// The other tenant reads only its own.
	other, _, _ := feed(w.b1, "", leaderB)
	if len(other) == 0 {
		t.Fatal("the other tenant has a faction and a kill")
	}
	for _, it := range other {
		if it.FactionID != idOf(fo) || it.FactionName != "Other Tenant" {
			t.Fatalf("the other tenant read %+v", it)
		}
	}

	// Parameters.
	w.expect(w.do(http.MethodGet, w.feedPath(w.a1, "?limit=0"), reader, nil), http.StatusBadRequest, "limit=0")
	w.expect(w.do(http.MethodGet, w.feedPath(w.a1, "?limit=abc"), reader, nil), http.StatusBadRequest, "limit=abc")
	// Access is the per-faction read's: a synced user, any synced user, and nobody else.
	for _, c := range []struct {
		actor  string
		status int
	}{{"", http.StatusUnauthorized}, {"never-synced", http.StatusUnauthorized}, {reader, http.StatusOK}, {w.admin, http.StatusOK}} {
		one := w.do(http.MethodGet, w.feedPath(w.a1, ""), c.actor, nil)
		per := w.do(http.MethodGet, w.path(w.a1, fmt.Sprintf("/%d/activity", ida)), c.actor, nil)
		if one.Status != c.status || per.Status != c.status {
			t.Errorf("actor %q: the feed answered %d, the per-faction read %d, want %d", c.actor, one.Status, per.Status, c.status)
		}
	}
	// Tenancy: an installation under another organization, or another organization's installation.
	crossOrg := installationFixture{OrgID: w.b1.OrgID, InstallationID: w.a1.InstallationID}
	crossInst := installationFixture{OrgID: w.a1.OrgID, InstallationID: w.b1.InstallationID}
	for _, scope := range []installationFixture{crossOrg, crossInst} {
		for _, actor := range []string{leaderA, leaderB, w.admin} {
			if r := w.do(http.MethodGet, w.feedPath(scope, ""), actor, nil); r.Status != http.StatusNotFound || r.errCode(t) != "NOT_FOUND" {
				t.Errorf("feed under %+v as %s: want 404 NOT_FOUND, got %d %s", scope, actor, r.Status, r.Body)
			}
		}
	}
	w.expect(w.do(http.MethodPost, w.feedPath(w.a1, ""), reader, nil), http.StatusMethodNotAllowed, "read-only")
}
