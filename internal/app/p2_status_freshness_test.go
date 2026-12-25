package app

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
)

// Production hardening phase 2, section 4: what a status answer says about time and about whose
// evidence it carries.

// A status answer states when it was made. Without that a reader has only the times inside it
// (the last provider read, the newest event), and a page that was refreshed a minute ago cannot
// be told from one that shows an answer cached an hour ago.
func TestP2RuntimeStatusStatesWhenItWasObserved(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 5, 0, time.UTC)
	raw, err := json.Marshal((&App{}).runtimeStatusBase("guild-fixture", now))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if string(got["observedAt"]) != `"2026-12-25T12:00:05Z"` {
		t.Fatalf("observedAt = %s, want the time the answer was made; response %s", got["observedAt"], raw)
	}
	// An answer built without it (an older build, or a fixture) carries no key at all: unknown,
	// never a zero time.
	older, err := json.Marshal(RuntimeStatusResponse{OK: true, GuildID: "guild-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	var without map[string]json.RawMessage
	if err := json.Unmarshal(older, &without); err != nil {
		t.Fatal(err)
	}
	if _, has := without["observedAt"]; has {
		t.Fatalf("an answer without an observation time must not carry the key: %s", older)
	}
}

// The voice counter belongs to one server of the guild. Its last successful rename is that
// server's Discord delivery and nobody else's: a server that has posted nothing must not show
// a delivery time borrowed from the counter of its neighbour.
func TestP2RuntimeHealthAnotherServersCounterIsNotThisServersDelivery(t *testing.T) {
	renamed := time.Date(2026, 12, 25, 11, 59, 0, 0, time.UTC)
	in := healthyInputs()
	in.Counter = discord.CounterHealth{ChannelID: "vc", State: "OK", LastSuccessAt: renamed, LastPublished: 7, LastName: "Online: 7/18"}

	in.CounterOwned = false
	other := evaluateRuntimeHealth(in)
	if other.LastDiscordDeliveryAt != nil {
		t.Fatalf("a server that does not drive the counter and has no delivery record reports a Discord delivery at %s", *other.LastDiscordDeliveryAt)
	}

	in.CounterOwned = true
	owner := evaluateRuntimeHealth(in)
	if owner.LastDiscordDeliveryAt == nil || *owner.LastDiscordDeliveryAt != "2026-12-25T11:59:00Z" {
		t.Fatalf("the counter's own server must keep its rename as a delivery, got %v", owner.LastDiscordDeliveryAt)
	}

	// A delivery of its own is reported whoever drives the counter.
	posted := renamed.Add(-10 * time.Minute)
	in.CounterOwned = false
	in.Deliveries = []discord.RouteDelivery{{Route: "KILLFEED", ServerID: 9, Delivered: 1, LastSuccessAt: posted}}
	if got := evaluateRuntimeHealth(in); got.LastDiscordDeliveryAt == nil || *got.LastDiscordDeliveryAt != "2026-12-25T11:49:00Z" {
		t.Fatalf("the server's own delivery time = %v, want its own card's", got.LastDiscordDeliveryAt)
	}
}
