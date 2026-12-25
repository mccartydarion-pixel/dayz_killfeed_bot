//go:build integration

package factionstats

import (
	"encoding/json"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The installation-wide activity feed against the way the website built the same list before:
// list every faction (pages of 100, newest first), read each faction's own newest 20 events, put
// them in one list in that order and sort it newest first by the published timestamp, keeping the
// first N. The one read must give the same events with the same ids in the same order.

// perFactionMerge is that old way, with the real directory and the real per-faction feed. It
// returns the first n entries and how many repository reads it took.
func (w *world) perFactionMerge(org, inst int64, n int) (items []InstallationActivityItem, reads int) {
	w.t.Helper()
	type fac struct {
		id   int64
		name string
	}
	var factions []fac
	items = []InstallationActivityItem{}
	after := int64(0)
	for {
		page, more, err := w.hub.Directory(w.ctx, org, inst, repository.HubDirectoryQuery{Limit: 100, AfterID: after})
		if err != nil {
			w.t.Fatal(err)
		}
		reads++
		for _, f := range page {
			factions = append(factions, fac{f.ID, f.Name})
		}
		if !more || len(page) == 0 {
			break
		}
		after = page[len(page)-1].ID
	}
	for _, f := range factions {
		page, err := w.svc.GetFactionRecentActivity(w.ctx, org, inst, f.id, DefaultActivityLimit, nil)
		if err != nil {
			w.t.Fatal(err)
		}
		reads++
		for _, ev := range page.Items {
			items = append(items, InstallationActivityItem{FactionID: f.id, FactionName: f.name, Event: ev})
		}
	}
	stamp := func(s string) int64 {
		at, err := time.Parse(time.RFC3339, s)
		if err != nil {
			w.t.Fatalf("occurredAt %q: %v", s, err)
		}
		return at.UnixMilli()
	}
	// The website's sort: stable, newest first, on the parsed timestamp only.
	sort.SliceStable(items, func(i, j int) bool { return stamp(items[i].Event.OccurredAt) > stamp(items[j].Event.OccurredAt) })
	if len(items) > n {
		items = items[:n]
	}
	return items, reads
}

func activityKeys(items []InstallationActivityItem) []string {
	out := make([]string, len(items))
	for i, it := range items {
		// The id the website gives a faction event in its mixed list.
		out[i] = fmt.Sprintf("faction:%d:%s", it.FactionID, it.Event.ID)
	}
	return out
}

// sameAsPerFactionMerge compares the one read with the old way for several limits and returns the
// one read's items for the default limit.
func (w *world) sameAsPerFactionMerge(label string, org, inst int64) []InstallationActivityItem {
	w.t.Helper()
	var def []InstallationActivityItem
	for _, n := range []int{1, 5, DefaultInstallationActivityLimit, MaxInstallationActivityLimit} {
		want, _ := w.perFactionMerge(org, inst, n)
		page, err := w.svc.GetInstallationRecentActivity(w.ctx, org, inst, n)
		if err != nil {
			w.t.Fatalf("%s limit %d: %v", label, n, err)
		}
		if page.Limit != n {
			w.t.Fatalf("%s: limit %d echoed as %d", label, n, page.Limit)
		}
		got, exp := activityKeys(page.Items), activityKeys(want)
		if fmt.Sprint(got) != fmt.Sprint(exp) {
			w.t.Fatalf("%s limit %d: ids or order differ\n one read: %v\n old way:  %v", label, n, got, exp)
		}
		// Not only the ids: every field of every item.
		a, _ := json.Marshal(page.Items)
		b, _ := json.Marshal(want)
		if string(a) != string(b) {
			w.t.Fatalf("%s limit %d: item content differs\n one read: %s\n old way:  %s", label, n, a, b)
		}
		if n == DefaultInstallationActivityLimit {
			def = page.Items
		}
	}
	return def
}

func TestInstallationActivityEqualsThePerFactionMergeAtEveryFactionCount(t *testing.T) {
	w := newWorld(t)
	now := time.Now().UTC().Truncate(time.Second)
	victim := w.outsider(w.guild1, "Enemy One")

	// 0 factions: an empty list, not an error.
	if got := w.sameAsPerFactionMerge("0 factions", w.org1, w.inst1); len(got) != 0 {
		t.Fatalf("0 factions: %v", got)
	}

	type made struct {
		f      *repository.HubFaction
		lead   int64
		player int64
	}
	var all []made
	grow := func(to int) {
		for len(all) < to {
			i := len(all)
			lead, p := w.linked(w.guild1, fmt.Sprintf("Lead%d", i))
			f := w.faction(w.inst1, lead, fmt.Sprintf("Faction %d %d", i, w.suffix), fmt.Sprintf("F%d", i))
			w.periods(f, lead, span{From: now.Add(-24 * time.Hour)})
			// The creation events sit an hour back, four to a published second, so that the events
			// placed below are the newest ones and creations tie with each other inside a second.
			w.exec(`UPDATE hub_faction_activity SET occurred_at=$1 WHERE faction_id=$2`, now.Add(-time.Hour-time.Duration(i)*250*time.Millisecond), f.ID)
			all = append(all, made{f, lead, p})
		}
	}

	grow(1)
	if got := w.sameAsPerFactionMerge("1 faction", w.org1, w.inst1); len(got) != 1 || got[0].Event.Type != ActivityFactionCreated || got[0].FactionID != all[0].f.ID {
		t.Fatalf("1 faction: its creation is the whole feed: %+v", got)
	}

	// One faction with more events than any limit: the feed is still the newest ones.
	for i := 0; i < 30; i++ {
		w.kill(w.guild1, w.server1a, all[0].player, victim, now.Add(-time.Duration(i)*time.Minute), killOpt{headshot: i%3 == 0})
	}
	w.sameAsPerFactionMerge("1 faction, 30 kills", w.org1, w.inst1)

	grow(20)
	// Tied timestamps. Three factions' creation events at the very same instant...
	tie := now.Add(-10 * time.Second)
	w.exec(`UPDATE hub_faction_activity SET occurred_at=$1 WHERE faction_id = ANY($2)`, tie, []int64{all[3].f.ID, all[9].f.ID, all[15].f.ID})
	// ...kills of two factions at one instant, with a hub event and an unlock at it too...
	w.kill(w.guild1, w.server1a, all[4].player, victim, tie, killOpt{})
	w.kill(w.guild1, w.server1a, all[11].player, victim, tie, killOpt{longshot: true, distance: 412.5})
	w.exec(`INSERT INTO hub_faction_achievement_unlocks(organization_id, installation_id, faction_id, achievement_key, unlocked_at) VALUES($1,$2,$3,'FIRST_BLOOD',$4)`,
		w.org1, w.inst1, all[11].f.ID, tie)
	// ...and events inside one published second but at different instants, where the older faction
	// holds the later instant (the published timestamp cannot tell them apart).
	second := now.Add(-5 * time.Second)
	w.exec(`UPDATE hub_faction_activity SET occurred_at=$1 WHERE faction_id=$2`, second.Add(900*time.Millisecond), all[2].f.ID)
	w.exec(`UPDATE hub_faction_activity SET occurred_at=$1 WHERE faction_id=$2`, second.Add(100*time.Millisecond), all[17].f.ID)
	w.kill(w.guild1, w.server1a, all[2].player, victim, second.Add(500*time.Millisecond), killOpt{})
	w.kill(w.guild1, w.server1a, all[17].player, victim, second.Add(500*time.Millisecond), killOpt{})
	w.sameAsPerFactionMerge("20 factions, ties", w.org1, w.inst1)

	// A stacked bounty (two bounties, one kill, ONE event) and a server record.
	kb := w.kill(w.guild1, w.server1a, all[6].player, victim, now.Add(-3*time.Second), killOpt{})
	w.bounty(w.guild1, w.server1a, victim, all[6].player, kb, 100, now.Add(-3*time.Second))
	w.bounty(w.guild1, w.server1a, victim, all[6].player, kb, 40, now.Add(-3*time.Second))
	w.exec(`INSERT INTO record_events(guild_id, record_type, player_id, kill_id, new_value, created_at) VALUES($1,'LONGEST_KILL',$2,$3,312.34,$4)`, w.guild1, all[6].player, kb, now.Add(-2*time.Second))
	got := w.sameAsPerFactionMerge("20 factions, bounty and record", w.org1, w.inst1)
	types := map[string]int{}
	for _, it := range got {
		types[it.Event.Type]++
	}
	if types[ActivityBountyClaimed] != 1 || types[ActivityServerRecord] != 1 {
		t.Fatalf("the stacked bounty is one event and the record is listed: %v", types)
	}

	// A removed membership. The member's kill while a member is in the feed; the kill after the
	// removal is nobody's - it would be the newest event of all if it leaked.
	gone, goneP := w.linked(w.guild1, "Gone")
	memberID := w.join(all[8].f, all[8].lead, gone)
	if _, err := w.hub.RemoveMember(w.ctx, w.org1, w.inst1, all[8].f.ID, memberID, all[8].lead); err != nil {
		t.Fatal(err)
	}
	w.periods(all[8].f, gone, span{From: now.Add(-2 * time.Hour), To: now.Add(30 * time.Minute)})
	during := w.kill(w.guild1, w.server1a, goneP, victim, now.Add(20*time.Minute), killOpt{})
	after := w.kill(w.guild1, w.server1a, goneP, victim, now.Add(40*time.Minute), killOpt{})
	// A team kill (the victim is a fellow member at that time) is not an event either.
	fellow, fellowP := w.linked(w.guild1, "Fellow")
	w.join(all[8].f, all[8].lead, fellow)
	w.periods(all[8].f, fellow, span{From: now.Add(-2 * time.Hour)})
	team := w.kill(w.guild1, w.server1a, all[8].player, fellowP, now.Add(50*time.Minute), killOpt{})

	// Cross-server and cross-tenant records, all newer than anything above.
	other := w.kill(w.guild1, w.server1b, all[5].player, victim, now.Add(time.Hour), killOpt{}) // same guild, another server
	leadB, leadBP := w.linked(w.guild1, "OtherServerLead")
	fb := w.faction(w.inst1b, leadB, fmt.Sprintf("Other Server %d", w.suffix), "OS") // same guild, the other installation
	w.periods(fb, leadB, span{From: now.Add(-24 * time.Hour)})
	otherInst := w.kill(w.guild1, w.server1b, leadBP, victim, now.Add(2*time.Hour), killOpt{})
	w.exec(`UPDATE hub_faction_activity SET occurred_at=$1 WHERE faction_id=$2`, now.Add(2*time.Hour), fb.ID)
	leadC, leadCP := w.linked(w.guild2, "OtherTenantLead")
	fc := w.faction(w.inst2, leadC, fmt.Sprintf("Other Tenant %d", w.suffix), "OT") // another customer
	w.periods(fc, leadC, span{From: now.Add(-24 * time.Hour)})
	foreign := w.kill(w.guild2, w.server2, leadCP, w.outsider(w.guild2, "Far Away"), now.Add(3*time.Hour), killOpt{})
	w.exec(`UPDATE hub_faction_activity SET occurred_at=$1 WHERE faction_id=$2`, now.Add(3*time.Hour), fc.ID)

	got = w.sameAsPerFactionMerge("20 factions, removed member and other servers", w.org1, w.inst1)
	if got[0].Event.ID != "k"+fmt.Sprint(during) || got[0].FactionID != all[8].f.ID {
		t.Fatalf("the newest event is the removed member's kill while still a member (k%d), got %+v", during, got[0])
	}
	full, err := w.svc.GetInstallationRecentActivity(w.ctx, w.org1, w.inst1, MaxInstallationActivityLimit)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range full.Items {
		for name, id := range map[string]int64{"after the removal": after, "team kill": team, "another server": other, "another installation": otherInst, "another tenant": foreign} {
			if it.Event.ID == "k"+fmt.Sprint(id) {
				t.Fatalf("a kill that is not this installation's faction activity (%s) is in the feed: %+v", name, it)
			}
		}
		if it.FactionID == fb.ID || it.FactionID == fc.ID {
			t.Fatalf("another installation's faction is in the feed: %+v", it)
		}
	}
	// The other installation of the same guild reads its own faction only; so does the other tenant.
	for label, c := range map[string][3]int64{"other installation": {w.org1, w.inst1b, fb.ID}, "other tenant": {w.org2, w.inst2, fc.ID}} {
		for _, it := range w.sameAsPerFactionMerge(label, c[0], c[1]) {
			if it.FactionID != c[2] {
				t.Fatalf("%s reads faction %d", label, it.FactionID)
			}
		}
	}

	grow(100)
	w.sameAsPerFactionMerge("100 factions", w.org1, w.inst1)
	_, reads100 := w.perFactionMerge(w.org1, w.inst1, DefaultInstallationActivityLimit)

	grow(101) // one more than a directory page
	w.sameAsPerFactionMerge("101 factions", w.org1, w.inst1)
	_, reads101 := w.perFactionMerge(w.org1, w.inst1, DefaultInstallationActivityLimit)
	if reads100 != 101 || reads101 != 103 {
		t.Fatalf("the old way read %d and %d times for 100 and 101 factions, want 101 and 103", reads100, reads101)
	}
	t.Logf("old way: %d reads for 100 factions, %d for 101; the one read: 1 (plus the installation lookup)", reads100, reads101)
}

// The feed is refused for an installation that is not the organization's, in both directions.
func TestInstallationActivityIsTenantScoped(t *testing.T) {
	w := newWorld(t)
	lead, _ := w.linked(w.guild1, "Lead")
	w.faction(w.inst1, lead, fmt.Sprintf("Scoped %d", w.suffix), "SC")
	for _, c := range [][2]int64{{w.org2, w.inst1}, {w.org1, w.inst2}, {w.org1, 999999999}} {
		if page, err := w.svc.GetInstallationRecentActivity(w.ctx, c[0], c[1], 12); err == nil {
			t.Fatalf("organization %d, installation %d: got %+v, want not found", c[0], c[1], page)
		}
	}
	if _, err := w.store.InstallationActivity(w.ctx, w.org1, w.inst1, w.guild1, 0); err == nil {
		t.Fatal("limit 0 must be refused by the repository")
	}
	if _, err := w.store.InstallationActivity(w.ctx, w.org1, w.inst1, w.guild1, MaxInstallationActivityLimit+1); err == nil {
		t.Fatal("a limit above the maximum must be refused by the repository")
	}
	// Even handed the right guild, the wrong organization's installation yields nothing.
	rows, err := w.store.InstallationActivity(w.ctx, w.org2, w.inst1, w.guild1, 12)
	if err != nil || len(rows) != 0 {
		t.Fatalf("organization mismatch inside the query: %d rows, %v", len(rows), err)
	}
}
