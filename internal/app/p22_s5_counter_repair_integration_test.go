//go:build integration

package app

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
)

// Phase 2.2, section 5: ONLINE_COUNTER in the route diagnosis and the confirmed repair, against
// a real database with fakes for Discord. The counter is a voice channel with its own repair
// path: retried in place after a permission fix, moved only to another counter voice channel,
// and never to a text channel or a voice channel people use.

var (
	p22CounterMissingMu sync.Mutex
	p22CounterMissing   = map[string][]string{} // channel id -> permissions the fake bot lacks
)

func (f *fakeDiscordVerifier) CounterChannelMissing(_, channelID string) ([]string, error) {
	p22CounterMissingMu.Lock()
	defer p22CounterMissingMu.Unlock()
	return append([]string(nil), p22CounterMissing[channelID]...), nil
}

func p22SetCounterMissing(channelID string, missing ...string) {
	p22CounterMissingMu.Lock()
	defer p22CounterMissingMu.Unlock()
	if len(missing) == 0 {
		delete(p22CounterMissing, channelID)
		return
	}
	p22CounterMissing[channelID] = missing
}

func TestP22OnlineCounterFaultDiagnosisAndRepairPostgres(t *testing.T) {
	w := newP22World(t)
	a, ctx := w.a, context.Background()
	guildRowID := mustGuildRowID(t, a, w.guild)
	var serverID int64
	if err := a.DB.Pool.QueryRow(ctx, `SELECT game_server_id FROM installations WHERE id=$1`, w.f.InstallationID).Scan(&serverID); err != nil {
		t.Fatal(err)
	}
	counterCh, spareCounter, talk := w.kill+"-counter", w.kill+"-counter-2", w.kill+"-talk"
	voice := discordgo.ChannelTypeGuildVoice
	seedGuildChannels(w.v, w.guild,
		fakeGuildChannel{ID: counterCh, Name: discord.OnlineCounterName(3, 18), Type: voice},
		fakeGuildChannel{ID: spareCounter, Name: discord.OnlineCounterUnknownName(0), Type: voice},
		fakeGuildChannel{ID: talk, Name: "General voice", Type: voice})
	if err := a.SaaSChannelRoutes.UpsertRoute(ctx, w.f.OrgID, w.f.InstallationID, "ONLINE_COUNTER", counterCh, true); err != nil {
		t.Fatal(err)
	}

	// This guild's counter, as the counter loop would have built it, with a channel the bot may
	// not manage.
	refusal := &discordgo.RESTError{Response: &http.Response{StatusCode: 403}, Message: &discordgo.APIErrorMessage{Code: 50013}}
	channel := &fakeVoiceChannel{name: discord.OnlineCounterName(3, 18), edited: make(chan string, 16), err: refusal}
	counter := discord.NewVoiceChannelCounter(channel, counterCh)
	counter.SetDebounce(0)
	counter.SetMinRenameInterval(0)
	l := a.counterLoop()
	l.mu.Lock()
	l.guilds[guildRowID] = &guildCounter{guildRowID: guildRowID, discordGuildID: w.guild, serverID: serverID, counter: counter}
	l.mu.Unlock()
	a.onlineCounter = discord.NewVoiceChannelCounter(&fakeVoiceChannel{edited: make(chan string, 16)}, "") // the process has a public counter; it is not this guild's
	reading := discord.CounterReading{Count: 4, Slots: 18, Known: true}
	a.publishCounter(counter, reading, discord.CounterCorrelation{GuildRowID: guildRowID, ServerID: serverID, Generation: 1})
	p22Wait(t, "the counter fault", counter.Faulted)

	// Diagnosis: the counter's own route, class, reason, action and next probe.
	faults := p21Layout(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID).RouteFaults
	if faults == nil || len(*faults) != 1 {
		t.Fatalf("one fault, the counter's: %+v", faults)
	}
	f := (*faults)[0]
	if f.RouteKey != "ONLINE_COUNTER" || f.ChannelID != counterCh || f.Class != discord.CounterFaultMissingPermissions || f.Reason != discord.ChannelReasonMissingPermission ||
		f.PermittedAction != RepairGrantThenRetry || f.Since == "" || f.NextRetryAt == "" {
		t.Fatalf("diagnosis = %+v", f)
	}
	// Another customer sees nothing of it.
	if other := p21Layout(t, a, w.other.OrgID, w.other.InstallationID, w.other.OwnerDiscordID).RouteFaults; other != nil && len(*other) != 0 {
		t.Fatalf("another customer's diagnosis lists this guild's counter: %+v", other)
	}

	preview := func(channelID string) p22Repair {
		t.Helper()
		rr := w.repair(w.f.OwnerDiscordID, w.f, "ONLINE_COUNTER", channelID, "")
		if rr.Code != http.StatusOK {
			t.Fatalf("preview ONLINE_COUNTER -> %s: %d %s", channelID, rr.Code, rr.Body.String())
		}
		var out p22Repair
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := w.routes(w.f)["ONLINE_COUNTER"]
	// Refused targets, each for its reason, none with a token.
	for _, tc := range []struct{ name, channel, blocker string }{
		{"a text channel", w.kill, RepairBlockWrongChannelType},
		{"a voice channel people use", talk, RepairBlockNotCounterChannel},
		{"another server's channel", w.foreign, RepairBlockChannelNotInGuild},
	} {
		if got := preview(tc.channel); !p22Has(got.Blockers, tc.blocker) || got.ConfirmToken != "" {
			t.Errorf("%s: want blocker %s and no token, got %+v", tc.name, tc.blocker, got)
		}
	}
	// The same channel while the permission is still missing: refused, with what is missing.
	p22SetCounterMissing(counterCh, "Manage Channels")
	if got := preview(counterCh); got.Action != routeRepairActionRetry || !p22Has(got.Blockers, RepairBlockMissingPermission) || got.ConfirmToken != "" {
		t.Errorf("retry while Manage Channels is missing: %+v", got)
	}
	if now := w.routes(w.f)["ONLINE_COUNTER"]; now.ChannelID != before.ChannelID || !now.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("refused previews write nothing: %+v", now)
	}

	// The owner grants the permission in Discord, previews and confirms the retry. The
	// confirmation writes nothing and clears nothing: the counter's own probe does.
	p22SetCounterMissing(counterCh)
	channel.mu.Lock()
	channel.err = nil
	channel.mu.Unlock()
	good := preview(counterCh)
	if good.Action != routeRepairActionRetry || len(good.Blockers) != 0 || good.ConfirmToken == "" {
		t.Fatalf("retry preview = %+v", good)
	}
	rr := w.repair(w.f.OwnerDiscordID, w.f, "ONLINE_COUNTER", counterCh, good.ConfirmToken)
	if rr.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", rr.Code, rr.Body.String())
	}
	confirmed := decodeBody[RouteRepairResponse](t, rr)
	if !confirmed.Applied || confirmed.FaultStanding == nil || !*confirmed.FaultStanding || !counter.Faulted() {
		t.Fatalf("the fault stands until Discord accepts the counter's own call: %+v", confirmed)
	}
	if now := w.routes(w.f)["ONLINE_COUNTER"]; !now.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatal("retrying the same channel writes nothing")
	}
	if rr := w.repair(w.f.OwnerDiscordID, w.f, "ONLINE_COUNTER", counterCh, good.ConfirmToken); rr.Code != http.StatusConflict {
		t.Fatalf("a reused token: %d", rr.Code)
	}
	// The counter loop's next evaluation (asked for by the confirmation) probes the channel.
	a.publishCounter(counter, reading, discord.CounterCorrelation{GuildRowID: guildRowID, ServerID: serverID, Generation: 1})
	p22Wait(t, "the verified rename", func() bool { return !counter.Faulted() })
	if name, _ := channel.current(); name != reading.Name() {
		t.Fatalf("the repaired counter shows the current count, got %q", name)
	}
	if faults := p21Layout(t, a, w.f.OrgID, w.f.InstallationID, w.f.OwnerDiscordID).RouteFaults; faults == nil || len(*faults) != 0 {
		t.Fatalf("the diagnosis is clear after the verified rename: %+v", faults)
	}

	// Moving the route is allowed only to another counter voice channel, and is one route write.
	move := preview(spareCounter)
	if move.Action != routeRepairActionMove || len(move.Blockers) != 0 || move.ConfirmToken == "" {
		t.Fatalf("move preview = %+v", move)
	}
	if rr := w.repair(w.f.OwnerDiscordID, w.f, "ONLINE_COUNTER", spareCounter, move.ConfirmToken); rr.Code != http.StatusOK {
		t.Fatalf("confirm move: %d %s", rr.Code, rr.Body.String())
	}
	if got := w.routes(w.f); got["ONLINE_COUNTER"].ChannelID != spareCounter || got["ADMIN_ALERTS"].ChannelID != w.private || got["KILLFEED"].ChannelID != w.kill {
		t.Fatalf("exactly the counter route moved: %+v", got)
	}
}
