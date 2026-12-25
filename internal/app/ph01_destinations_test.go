package app

// Production hardening PH01: the destination block of the server status route. Pure functions
// over delivery records; nothing here talks to Discord.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

func ph01Inputs(now time.Time, deliveries ...discord.RouteDelivery) serverStatusInputs {
	ptr := func(t time.Time) *time.Time { return &t }
	fact := repository.FleetFact{InstallationID: 4, OrganizationID: 2, Status: repository.InstallationReady, BotInstalled: true, ServerID: 9, ServerName: "Fixture Server",
		ServerActive: true, NitradoStatus: "CONNECTED", NitradoLastOKAt: ptr(now.Add(-time.Hour))}
	return serverStatusInputs{Now: now, Fact: fact, Served: true, RuntimeReady: true, DiscordConnected: true, DiscordGuildID: "guild-one",
		Runtime: serverRuntime{WorkerRunning: true, SourceState: killfeed.ADMHealthy, LastCycleAt: ptr(now.Add(-20 * time.Second))},
		Watch: feedWatchView{Watching: true, PlayersOnlineFor: 40 * time.Minute, LogSilentFor: time.Minute, PlayerListSeen: true,
			Sample: feedSample{WorkerRunning: true, PlayersKnown: true, PlayersOnline: 7, PlayersSource: counterSourceNitrado, SourceState: killfeed.ADMHealthy,
				LastLogLineAt: now.Add(-time.Minute), LastLogCheckAt: now.Add(-20 * time.Second), LastPlayerList: now.Add(-3 * time.Minute)}},
		Deliveries: deliveries}
}

func ph01Dest(t *testing.T, out serverStatusResponse, feature string) serverStatusDestinationDTO {
	t.Helper()
	for _, d := range out.Discord.Destinations {
		if d.Feature == feature {
			return d
		}
	}
	t.Fatalf("no %s destination in %+v", feature, out.Discord.Destinations)
	return serverStatusDestinationDTO{}
}

func TestPH01DestinationBlock(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	at := now.Add(-time.Minute)
	noRoute := discord.RouteDelivery{Route: "KILLFEED", ServerID: 9, Unrouted: 3, Destination: discord.DestinationNone, DestinationAt: at}

	t.Run("no route, intake proven: the exact sentence and the setup step", func(t *testing.T) {
		d := ph01Dest(t, buildServerStatus(ph01Inputs(now, noRoute)), "KILLFEED")
		if d.State != "NO_ROUTE" || d.Message == nil || *d.Message != "Kills are being saved. Discord posting is paused because no killfeed channel is assigned." {
			t.Fatalf("destination = %+v (%v)", d, d.Message)
		}
		if d.Fix == nil || *d.Fix != "ASSIGN_CHANNEL" || d.Saving == nil || !*d.Saving || d.ChannelID != nil || d.Source != nil {
			t.Fatalf("destination = %+v", d)
		}
		if d.CheckedAt == nil || *d.CheckedAt != "2026-12-24T11:59:00Z" {
			t.Fatalf("checkedAt = %v", d.CheckedAt)
		}
	})
	t.Run("no route, intake NOT proven: saving is not claimed", func(t *testing.T) {
		for name, mutate := range map[string]func(*serverStatusInputs){
			"worker not running":   func(in *serverStatusInputs) { in.Runtime.WorkerRunning = false },
			"nitrado unreachable":  func(in *serverStatusInputs) { in.Runtime.SourceState = "TRANSPORT_ERROR" },
			"log reader stalled":   func(in *serverStatusInputs) { in.Runtime.SourceState = "WORKER_STALLED" },
			"installation stopped": func(in *serverStatusInputs) { in.Fact.ServerActive = false },
		} {
			in := ph01Inputs(now, noRoute)
			mutate(&in)
			d := ph01Dest(t, buildServerStatus(in), "KILLFEED")
			if d.Saving != nil || d.Message == nil || strings.Contains(*d.Message, "saved") || *d.Message != "Discord posting is paused because no killfeed channel is assigned." {
				t.Fatalf("%s: %+v (%v)", name, d, d.Message)
			}
		}
	})
	t.Run("a failed lookup or an unverified route never says paused or saved", func(t *testing.T) {
		for _, r := range []discord.RouteDelivery{
			{Route: "KILLFEED", ServerID: 9, Destination: discord.DestinationLookupFailed, DestinationAt: at},
			{Route: "KILLFEED", ServerID: 9, Destination: discord.DestinationRoute, DestinationChannelID: "111", DestinationAt: at},
			{Route: "KILLFEED", ServerID: 9, Queued: 2},
		} {
			d := ph01Dest(t, buildServerStatus(ph01Inputs(now, r)), "KILLFEED")
			if d.Saving != nil || d.Fix != nil || (d.Message != nil && (strings.Contains(*d.Message, "paused") || strings.Contains(*d.Message, "saved"))) {
				t.Fatalf("%+v -> %+v (%v)", r, d, d.Message)
			}
			if d.State != "LOOKUP_FAILED" && d.State != "UNVERIFIED" {
				t.Fatalf("state = %s", d.State)
			}
		}
	})
	t.Run("deleted channel, missing permission, rate limit, transient failure", func(t *testing.T) {
		fault := func(class, kind string) discord.RouteDelivery {
			return discord.RouteDelivery{Route: "KILLFEED", ServerID: 9, ChannelID: "111", ConsecutiveFailures: 2, Failed: 2, LastFailureAt: at, LastErrorClass: class,
				LastFaultKind: kind, Destination: discord.DestinationRoute, DestinationChannelID: "111", DestinationAt: at}
		}
		for _, c := range []struct {
			r             discord.RouteDelivery
			state, fix    string
			saving        bool
			messageSuffix string
		}{
			{fault(discord.DeliveryConfigFault, discord.FaultUnknownChannel), "CHANNEL_DELETED", "ASSIGN_CHANNEL", true, "because the assigned killfeed channel no longer exists."},
			{fault(discord.DeliveryConfigFault, discord.FaultMissingAccess), "MISSING_PERMISSION", "BOT_PERMISSIONS", true, "because the bot is not allowed to post in the killfeed channel."},
			{fault(discord.DeliveryRateLimited, discord.FaultRateLimited), "RATE_LIMITED", "", false, "waiting cards are retried."},
			{fault(discord.DeliveryTransient, discord.FaultNoResponse), "FAILING", "", false, "it is being retried."},
		} {
			d := ph01Dest(t, buildServerStatus(ph01Inputs(now, c.r)), "KILLFEED")
			if d.State != c.state || d.Message == nil || !strings.HasSuffix(*d.Message, c.messageSuffix) || (d.Saving != nil) != c.saving || (d.Fix != nil) != (c.fix != "") {
				t.Fatalf("%s: %+v (%v)", c.state, d, d.Message)
			}
			if c.fix != "" && *d.Fix != c.fix {
				t.Fatalf("%s: fix = %s", c.state, *d.Fix)
			}
			if d.ChannelID == nil || *d.ChannelID != "111" || d.Source == nil || *d.Source != "ROUTE" {
				t.Fatalf("%s: %+v", c.state, d)
			}
		}
	})
	t.Run("a channel of another Discord server is WRONG_GUILD, from memory only", func(t *testing.T) {
		okRecord := discord.RouteDelivery{Route: "KILLFEED", ServerID: 9, ChannelID: "111", Delivered: 4, LastSuccessAt: at, Destination: discord.DestinationRoute, DestinationChannelID: "111", DestinationAt: at}
		in := ph01Inputs(now, okRecord)
		in.ChannelGuild = func(string) (string, bool) { return "guild-two", true }
		d := ph01Dest(t, buildServerStatus(in), "KILLFEED")
		if d.State != "WRONG_GUILD" || d.Fix == nil || *d.Fix != "ASSIGN_CHANNEL" {
			t.Fatalf("%+v", d)
		}
		in.ChannelGuild = func(string) (string, bool) { return "", false } // not in memory: proves nothing
		if d := ph01Dest(t, buildServerStatus(in), "KILLFEED"); d.State != "OK" || d.Message != nil {
			t.Fatalf("an unknown channel must not be called wrong: %+v", d)
		}
		in.ChannelGuild = func(string) (string, bool) { return "guild-one", true }
		if d := ph01Dest(t, buildServerStatus(in), "KILLFEED"); d.State != "OK" {
			t.Fatalf("%+v", d)
		}
	})
	t.Run("maintenance is a deliberate pause, not a fault", func(t *testing.T) {
		in := ph01Inputs(now, noRoute)
		in.Maintenance = true
		d := ph01Dest(t, buildServerStatus(in), "KILLFEED")
		if d.State != "PAUSED_MAINTENANCE" || d.Fix != nil || d.Saving != nil || d.Message == nil || !strings.Contains(*d.Message, "maintenance") {
			t.Fatalf("%+v (%v)", d, d.Message)
		}
	})
	t.Run("a fault from before the restart is marked last-known", func(t *testing.T) {
		r := discord.RouteDelivery{Route: "KILLFEED", ServerID: 9, ChannelID: "111", ConsecutiveFailures: 1, LastErrorClass: discord.DeliveryConfigFault, LastFaultKind: discord.FaultMissingAccess, LastFailureAt: at, Carried: true}
		d := ph01Dest(t, buildServerStatus(ph01Inputs(now, r)), "KILLFEED")
		if d.State != "MISSING_PERMISSION" || !d.LastKnown || d.CheckedAt == nil {
			t.Fatalf("%+v", d)
		}
	})
	t.Run("death feed and admin log use their own route keys and words", func(t *testing.T) {
		out := buildServerStatus(ph01Inputs(now, noRoute,
			discord.RouteDelivery{Route: "DEATH_FEED", ServerID: 9, Destination: discord.DestinationNone, DestinationAt: at},
			discord.RouteDelivery{Route: "ADMIN_LOGS", ServerID: 9, Destination: discord.DestinationNone, DestinationAt: at}))
		if len(out.Discord.Destinations) != 3 {
			t.Fatalf("destinations = %+v", out.Discord.Destinations)
		}
		if d := ph01Dest(t, out, "PVE_FEED"); *d.Message != "Deaths are being saved. Discord posting is paused because no death feed channel is assigned." {
			t.Fatalf("%v", *d.Message)
		}
		if d := ph01Dest(t, out, "ADMIN_LOGS"); *d.Message != "Discord posting is paused because no admin log channel is assigned." || d.Saving != nil {
			t.Fatalf("%v", *d.Message)
		}
	})
	t.Run("another server's record never appears", func(t *testing.T) {
		other := noRoute
		other.ServerID = 10
		out := buildServerStatus(ph01Inputs(now, other))
		// buildServerStatus is only ever given SnapshotServer(own id); a foreign record is skipped
		// by the delivery loop and must not leak a message through the destination block either.
		for _, d := range out.Discord.Destinations {
			if d.State == "NO_ROUTE" {
				t.Fatalf("a record of server 10 described server 9: %+v", d)
			}
		}
	})
}

// Older clients: with no delivery evidence the block is absent and every earlier key is
// unchanged; with evidence only one key is added, and the existing ones keep their values.
func TestPH01DestinationBlockIsOptionalAndAdditive(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	empty, _ := json.Marshal(buildServerStatus(ph01Inputs(now)))
	if strings.Contains(string(empty), "destinations") {
		t.Fatalf("no evidence must not produce a destinations key: %s", empty)
	}
	in := ph01Inputs(now, discord.RouteDelivery{Route: "KILLFEED", ServerID: 9, Unrouted: 1, Destination: discord.DestinationNone, DestinationAt: now})
	var with, without map[string]any
	raw, _ := json.Marshal(buildServerStatus(in))
	_ = json.Unmarshal(raw, &with)
	in.Deliveries[0].Destination = "" // the same record as an older bot would hold it
	rawOld, _ := json.Marshal(buildServerStatus(in))
	_ = json.Unmarshal(rawOld, &without)
	d := with["discord"].(map[string]any)
	if _, ok := d["destinations"]; !ok {
		t.Fatalf("destinations missing: %s", raw)
	}
	delete(d, "destinations")
	delete(without["discord"].(map[string]any), "destinations")
	// The holdup (PH02, also optional) follows the destination; every other field must not.
	delete(d["killfeed"].(map[string]any), "holdup")
	delete(without["discord"].(map[string]any)["killfeed"].(map[string]any), "holdup")
	a, _ := json.Marshal(with)
	b, _ := json.Marshal(without)
	if string(a) != string(b) {
		t.Fatalf("the added block changed an existing field:\n%s\n%s", a, b)
	}
	// A not-served installation gets no block: this process has no evidence for it.
	in.Served = false
	if out := buildServerStatus(in); out.Discord.Destinations != nil {
		t.Fatalf("not served: %+v", out.Discord.Destinations)
	}
}
