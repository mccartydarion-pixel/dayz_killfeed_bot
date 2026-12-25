package app

import (
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// FEED_CARD_RECOVERY: on unless it says off. Only the three words that already turn the other
// feed switches off do so; anything else, a typo included, leaves the record on.
func TestPH04bCardRecoverySwitch(t *testing.T) {
	for value, want := range map[string]bool{"": true, "on": true, "true": true, "1": true, "yes": true, "offf": true,
		"off": false, "OFF": false, " off ": false, "false": false, "False": false, "0": false} {
		t.Setenv("FEED_CARD_RECOVERY", value)
		if got := feedCardRecovery(); got != want {
			t.Errorf("FEED_CARD_RECOVERY=%q: %v, want %v", value, got, want)
		}
	}
	if owedCardRoute(repository.OwedCardKill) != killfeedDeliveryRoute || owedCardRoute(repository.OwedCardDeath) != deathfeedDeliveryRoute {
		t.Fatalf("routes: %q, %q", owedCardRoute(repository.OwedCardKill), owedCardRoute(repository.OwedCardDeath))
	}
}

// The status of a server gains "recovered" only once a card was recovered: a response for a
// server that never needed it has exactly the keys it had before.
func TestPH04bRecoveredIsAbsentUntilACardWasRecovered(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	rec := discord.RouteDelivery{Route: "KILLFEED", ServerID: 9, Queued: 9, Delivered: 7, Sent: 9, Since: now.Add(-2 * time.Hour), RunSince: now.Add(-time.Hour)}
	without := buildServerStatus(ph01Inputs(now, rec)).Discord.Killfeed
	keysWithout := strings.Join(ph02Keys(t, without), " ")
	if without.Recovered != nil || strings.Contains(keysWithout, "recovered") {
		t.Fatalf("no card was recovered, yet: %s", keysWithout)
	}
	rec.Recovered = 2
	with := buildServerStatus(ph01Inputs(now, rec)).Discord.Killfeed
	if with.Recovered == nil || *with.Recovered != 2 {
		t.Fatalf("recovered = %v, want 2", with.Recovered)
	}
	keysWith := ph02Keys(t, with)
	var others []string
	for _, k := range keysWith {
		if k != "recovered" {
			others = append(others, k)
		}
	}
	if strings.Join(others, " ") != keysWithout || len(others) != len(keysWith)-1 {
		t.Fatalf("the new field changed the others:\n without %s\n with    %s", keysWithout, strings.Join(keysWith, " "))
	}
	if with.Queued != without.Queued || with.Accepted != without.Accepted || with.Sent != without.Sent || with.Dropped != without.Dropped {
		t.Fatalf("older fields changed: %+v / %+v", without, with)
	}
}
