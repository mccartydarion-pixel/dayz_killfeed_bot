package channelmodules

import "testing"

func TestRegistryIsConsistent(t *testing.T) {
	if len(Types) != 18 {
		t.Fatalf("%d types, want 18", len(Types))
	}
	want := map[Module]int{Factions: 8, Recruitment: 3, Economy: 7}
	for m, n := range want {
		if got := len(OfModule(m)); got != n {
			t.Errorf("%s has %d types, want %d", m, got, n)
		}
	}
	keys, routes, names := map[string]bool{}, map[string]bool{}, map[string]string{}
	for _, ty := range Types {
		if keys[ty.Key] || routes[ty.RouteKey] {
			t.Errorf("%s: key or route used twice", ty.Key)
		}
		keys[ty.Key], routes[ty.RouteKey] = true, true
		if ty.Label == "" || ty.Summary == "" || ty.PanelVersion < 1 || CategoryOf(ty.Module).Name == "" {
			t.Errorf("%s: incomplete entry", ty.Key)
		}
		// Every way a channel can be recognised belongs to one type only.
		for _, n := range append([]string{Normalize(ty.Name)}, ty.Aliases...) {
			if Normalize(n) != n {
				t.Errorf("%s: alias %q is not normalised", ty.Key, n)
			}
			if other, taken := names[n]; taken {
				t.Errorf("%q names both %s and %s", n, other, ty.Key)
			}
			names[n] = ty.Key
		}
		if got, ok := ByKey(ty.Key); !ok || got.RouteKey != ty.RouteKey {
			t.Errorf("ByKey(%s)", ty.Key)
		}
	}
	if OnlyRoute("BOUNTY") || OnlyRoute("FACTION_RECRUITMENT") || OnlyRoute("KILLFEED") || !OnlyRoute("BANK") {
		t.Error("OnlyRoute")
	}
}

func TestNormalizeAndMatch(t *testing.T) {
	for in, want := range map[string]string{
		"🏦・bank": "bank", "「 🔻 ECONOMY 🔻 」": "economy", "🏳️・Faction-Registration": "factionregistration",
		"𝗕𝗮𝗻𝗸": "bank", "| daily_rewards |": "dailyrewards", "🎯": "",
	} {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
	bank, _ := ByKey(Bank)
	one := func(names ...string) []Named {
		var out []Named
		for i, n := range names {
			out = append(out, Named{ID: string(rune('a' + i)), Name: n})
		}
		return out
	}
	if m := bank.MatchChannel(one("general", "💵┃BANK")); m.ID != "b" {
		t.Errorf("official name: %+v", m)
	}
	if m := bank.MatchChannel(one("banking", "bank")); m.ID != "b" {
		t.Errorf("the official name wins over an alias: %+v", m)
	}
	if m := bank.MatchChannel(one("bank", "🏦-bank")); m.ID != "" || len(m.Candidates) != 2 {
		t.Errorf("two channels are never guessed between: %+v", m)
	}
	if m := bank.MatchChannel(one("bank-robbery", "blood-bank")); m.ID != "" || m.Candidates != nil {
		t.Errorf("a longer name is another channel: %+v", m)
	}
}
