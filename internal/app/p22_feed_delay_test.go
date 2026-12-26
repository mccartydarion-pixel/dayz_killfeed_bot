package app

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
)

// Phase 2.2 section 6: the owner's status says whether a delay is the game host's log or the
// bot's own backlog.

func TestFeedDelayTellsProviderFreshnessFromBotBacklog(t *testing.T) {
	now := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	source := func(edit func(*killfeed.ADMSourceHealth)) *killfeed.ADMSourceHealth {
		h := killfeed.ADMSourceHealth{LastCycleAt: now.Add(-2 * time.Second), LastChangeAt: now.Add(-20 * time.Second), SelectedFile: "dayzps/config/A.ADM",
			AcceptedFile: "dayzps/config/A.ADM", NewestListedFile: "dayzps/config/A.ADM"}
		if edit != nil {
			edit(&h)
		}
		return &h
	}
	cases := []struct {
		name                 string
		edit                 func(*healthInputs)
		where, provider, bot string
	}{
		{"all current", nil, "NONE", "CURRENT", "CLEAR"},
		{"quiet server", func(in *healthInputs) {
			in.Source = source(func(h *killfeed.ADMSourceHealth) { h.LastChangeAt = now.Add(-20 * time.Minute) })
		}, "NONE", "QUIET", "CLEAR"},
		{"players online, log not advancing", func(in *healthInputs) {
			in.Source = source(func(h *killfeed.ADMSourceHealth) { h.LastChangeAt, h.OnlinePlayers = now.Add(-6*time.Minute), 4 })
		}, "PROVIDER", "LAGGING", "CLEAR"},
		{"provider calls failing", func(in *healthInputs) {
			in.Source = source(func(h *killfeed.ADMSourceHealth) {
				h.TransportStreak, h.LastErrorClass = 4, "temporary"
				h.Incidents = []killfeed.OpenSourceIncident{{Kind: "download_failed", Reason: "temporary", Since: now.Add(-3 * time.Minute), Occurrences: 4}}
			})
		}, "PROVIDER", "UNREACHABLE", "CLEAR"},
		{"events waiting in the bot", func(in *healthInputs) {
			in.Pending = &killfeed.PendingEvents{Depth: 12, Capacity: 256, OldestAge: 3 * time.Minute, OldestAgeSec: 180}
		}, "BOT", "CURRENT", "BACKLOG"},
		{"events dropped by the bot", func(in *healthInputs) {
			in.Pending = &killfeed.PendingEvents{Capacity: 256, Dropped: 2}
		}, "BOT", "CURRENT", "BACKLOG"},
		{"a feed's delivery failing", func(in *healthInputs) {
			in.Deliveries = []discord.RouteDelivery{{Route: "KILLFEED", ConsecutiveFailures: 5, LastFailureAt: now, LastErrorClass: "discord_5xx"}}
		}, "BOT", "CURRENT", "BACKLOG"},
		{"both sides", func(in *healthInputs) {
			in.Source = source(func(h *killfeed.ADMSourceHealth) { h.TransportStreak, h.LastErrorClass = 3, "temporary" })
			in.Pending = &killfeed.PendingEvents{Depth: 3, Capacity: 256, OldestAge: 2 * time.Minute, OldestAgeSec: 120}
		}, "BOTH", "UNREACHABLE", "BACKLOG"},
		{"worker not polling", func(in *healthInputs) {
			in.Source = source(func(h *killfeed.ADMSourceHealth) { h.LastCycleAt = now.Add(-5 * time.Minute) })
		}, "BOT", "UNKNOWN", "STALLED"},
		{"no queue evidence", func(in *healthInputs) { in.Pending = nil }, "UNKNOWN", "CURRENT", "UNKNOWN"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := healthyInputs()
			in.Now, in.Source = now, source(nil)
			if c.edit != nil {
				c.edit(&in)
			}
			before := evaluateRuntimeHealth(func() healthInputs { x := in; x.Source = nil; return x }())
			h := evaluateRuntimeHealth(in)
			if h.State != before.State || strings.Join(h.Reasons, "|") != strings.Join(before.Reasons, "|") {
				t.Fatalf("feedDelay adds no rule to state and reasons: %s %v, without the source %s %v", h.State, h.Reasons, before.State, before.Reasons)
			}
			d := h.FeedDelay
			if d == nil {
				t.Fatal("feedDelay missing")
			}
			if d.Where != c.where || d.ProviderState != c.provider || d.BotState != c.bot {
				t.Fatalf("where=%s provider=%s bot=%s, want %s %s %s (%+v)", d.Where, d.ProviderState, d.BotState, c.where, c.provider, c.bot, d)
			}
			if d.ProviderLastCheckedAt == nil || d.ProviderLastChangeAt == nil {
				t.Fatalf("observation times: %+v", d)
			}
			if c.name == "provider calls failing" && (d.ProviderFailingSince == nil || *d.ProviderFailingSince != "2026-09-26T11:57:00Z" || d.ProviderFailures != 4) {
				t.Fatalf("the lasting fault's onset and count: %+v", d)
			}
		})
	}
}

// Without a worker, or before its first completed poll, nothing is known: the block is absent
// from the JSON, not a zero-valued "no delay".
func TestFeedDelayIsAbsentUntilThereIsEvidence(t *testing.T) {
	for name, edit := range map[string]func(*healthInputs){
		"no worker":         func(in *healthInputs) { in.WorkerFound = false },
		"no source":         func(in *healthInputs) { in.Source = nil },
		"no completed poll": func(in *healthInputs) { in.Source = &killfeed.ADMSourceHealth{} },
	} {
		in := healthyInputs()
		in.Source = &killfeed.ADMSourceHealth{LastCycleAt: time.Now()}
		edit(&in)
		h := evaluateRuntimeHealth(in)
		raw, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		if h.FeedDelay != nil || strings.Contains(string(raw), "feedDelay") {
			t.Fatalf("%s: feedDelay must be absent: %s", name, raw)
		}
	}
	in := healthyInputs()
	in.Source = &killfeed.ADMSourceHealth{LastCycleAt: time.Now()}
	raw, _ := json.Marshal(evaluateRuntimeHealth(in))
	if !strings.Contains(string(raw), `"feedDelay":{"where":"NONE","providerState":"QUIET"`) || !strings.Contains(string(raw), `"providerLastChangeAt":null`) {
		t.Fatalf("a log not yet seen to change has a null change time: %s", raw)
	}
}
