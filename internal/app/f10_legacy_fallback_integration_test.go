//go:build integration

package app

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/config"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/routing"
)

// F10 (follow-up of F2, evidence/F10-death-adm-fallback-bot.md): a server of another guild row
// with no PVE_FEED / ADMIN_LOGS route never falls back to the bound guild's legacy death channel
// or legacy ADM monitor channel.
// F11 (evidence/F11-routes-only-bot.md): it has no legacy fallback at all, not even the channels
// stored on its own guild row (retired /setup channels): routes only. The bound guild's own
// servers keep their legacy fallback.
//
// The tests drive the functions the server worker builds the death feed and the ADM monitor with
// (App.deathfeedDelivery, App.admMonitorDelivery), over real guild rows, the real setup store and
// the real guild repository on the disposable database. Routes come from a fake route store and
// Discord is a recorder: nothing leaves the process.

// f10Routes is a route store with at most one channel per (route key, server).
type f10Routes map[string]map[int64]string

func (r f10Routes) ResolveChannel(_ context.Context, _, serverID int64, routeKey string) (string, bool, error) {
	ch, ok := r[routeKey][serverID]
	return ch, ok, nil
}

// f10Editor records the channel of every message the ADM monitor posts or edits.
type f10Editor struct {
	mu   sync.Mutex
	sent []string
}

func (e *f10Editor) ChannelMessageSendEmbed(channelID string, _ *discordgo.MessageEmbed) (*discordgo.Message, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sent = append(e.sent, channelID)
	return &discordgo.Message{ID: fmt.Sprintf("m%d", len(e.sent))}, nil
}

func (e *f10Editor) ChannelMessageEditEmbed(channelID, messageID string, _ *discordgo.MessageEmbed) (*discordgo.Message, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sent = append(e.sent, channelID)
	return &discordgo.Message{ID: messageID}, nil
}

// newF10Guild is one guild row with one active server and, where given, a stored legacy death
// channel and a stored legacy ADM monitor channel. No id is fixed: newKillWorld generates them.
func newF10Guild(t *testing.T, label, death, monitor string) f2Guild {
	t.Helper()
	g := newF2Guild(t, label, "")
	if _, err := g.pool.Exec(context.Background(), `UPDATE guilds SET death_channel_id=NULLIF($2,''), adm_monitor_channel_id=NULLIF($3,'') WHERE id=$1`, g.rowID, death, monitor); err != nil {
		t.Fatal(err)
	}
	return g
}

func newF10App(t *testing.T, primary f2Guild, routes f10Routes) (*App, discord.SetupStore) {
	t.Helper()
	guilds := repository.NewGuildRepository(primary.pool)
	client, err := discord.New("f10-test-token") // never connected: everything posts through the recorders
	if err != nil {
		t.Fatal(err)
	}
	a := &App{
		Config:        &config.Config{DiscordGuildID: primary.discordID},
		Guilds:        guilds,
		Discord:       client,
		ChannelRoutes: routing.NewResolver(routes, time.Hour),
	}
	return a, discord.NewPostgresSetupStore(guilds)
}

// f10PublishDeath builds the server's death delivery as its worker does, publishes one death and
// returns every channel the death feed posted to, the number of cards the delivery ledger counted
// as having no channel, and PublishDeath's error.
func f10PublishDeath(t *testing.T, a *App, store discord.SetupStore, g f2Guild) (sent []string, unrouted int64, pubErr error) {
	t.Helper()
	api := &f2FeedAPI{}
	publisher, feed, err := a.deathfeedDelivery(context.Background(), g.row, store, api)
	if err != nil {
		t.Fatalf("death delivery of server %d: %v", g.serverID, err)
	}
	scope := discord.Deliveries.Activate(g.serverID)
	defer discord.Deliveries.Retire(scope)
	publisher.SetDeliveryScope(scope)
	feed.SetDeliveryScope(scope)
	ctx, cancel := context.WithCancel(context.Background())
	go feed.Run(ctx)
	pubErr = publisher.PublishDeath(&killfeed.Event{Type: killfeed.EventPlayerDeath, Player: &killfeed.PlayerRef{Name: "Victim"}})
	cancel()
	feed.WaitDone() // Run's last flush posts what was queued
	for _, r := range discord.Deliveries.SnapshotServer(g.serverID) {
		if r.Route == "DEATH_FEED" {
			unrouted = r.Unrouted
		}
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	return append([]string(nil), api.sent...), unrouted, pubErr
}

func TestF10LegacyDeathChannelIsTheServersOwnGuildsPostgres(t *testing.T) {
	primary := newF10Guild(t, "f10d-primary", "primary-death", "")
	other := newF10Guild(t, "f10d-other", "other-death", "")
	bare := newF10Guild(t, "f10d-bare", "", "") // a guild row with no legacy death channel
	routed := newF10Guild(t, "f10d-routed", "routed-death", "")
	a, store := newF10App(t, primary, f10Routes{routing.RoutePveFeed: {routed.serverID: "pve-route"}})

	// The bound guild's own server: its legacy death channel, as before.
	if sent, unrouted, err := f10PublishDeath(t, a, store, primary); err != nil || unrouted != 0 || !reflect.DeepEqual(sent, []string{"primary-death"}) {
		t.Errorf("bound guild's server, no route: posted to %v (unrouted %d, err %v), want [primary-death]", sent, unrouted, err)
	}
	// A server with a PVE_FEED route: the route, whatever legacy channels exist.
	if sent, unrouted, err := f10PublishDeath(t, a, store, routed); err != nil || unrouted != 0 || !reflect.DeepEqual(sent, []string{"pve-route"}) {
		t.Errorf("routed server: posted to %v (unrouted %d, err %v), want [pve-route]", sent, unrouted, err)
	}
	// Another guild's server with no route: no channel, although its own guild row has a stored
	// legacy death channel (F11: routes only). The card is accepted by the publisher, posted
	// nowhere and counted as unrouted.
	if sent, unrouted, err := f10PublishDeath(t, a, store, other); err != nil || len(sent) != 0 || unrouted != 1 {
		t.Errorf("another guild's server, no route: posted to %v (unrouted %d, err %v), want nothing posted and 1 card counted as unrouted: not its own guild's stored channel, never the bound guild's", sent, unrouted, err)
	}
	// Another guild's server with no route and no legacy death channel of its own: the same.
	if sent, unrouted, err := f10PublishDeath(t, a, store, bare); err != nil || len(sent) != 0 || unrouted != 1 {
		t.Errorf("another guild's server with no channel of its own: posted to %v (unrouted %d, err %v), want nothing posted and 1 card counted as unrouted", sent, unrouted, err)
	}
}

// f10Monitor builds the server's ADM monitor as its worker does, hands it one snapshot and one
// failed download, and returns every channel it posted to or edited in.
func f10Monitor(t *testing.T, a *App, store discord.SetupStore, g f2Guild) []string {
	t.Helper()
	editor := &f10Editor{}
	monitor, err := a.admMonitorDelivery(context.Background(), g.row, store, editor, "", func(string) {})
	if err != nil {
		t.Fatalf("ADM monitor of server %d: %v", g.serverID, err)
	}
	monitor.Update(killfeed.AdmSnapshot{CurrentFile: "a.ADM"})
	monitor.HandleDownload(killfeed.DownloadReport{ServerID: g.serverID, File: "a.ADM", Result: "failure", ErrorClass: "timeout"})
	editor.mu.Lock()
	defer editor.mu.Unlock()
	return append([]string(nil), editor.sent...)
}

func TestF10LegacyADMMonitorChannelIsTheServersOwnGuildsPostgres(t *testing.T) {
	primary := newF10Guild(t, "f10m-primary", "", "primary-monitor")
	other := newF10Guild(t, "f10m-other", "", "other-monitor")
	bare := newF10Guild(t, "f10m-bare", "", "") // a guild row with no legacy ADM monitor channel
	routed := newF10Guild(t, "f10m-routed", "", "routed-monitor")
	a, store := newF10App(t, primary, f10Routes{routing.RouteAdminLogs: {routed.serverID: "admin-route"}})

	// The status panel and the download report: two messages, same channel.
	// The bound guild's own server: its legacy monitor channel, as before.
	if sent := f10Monitor(t, a, store, primary); !reflect.DeepEqual(sent, []string{"primary-monitor", "primary-monitor"}) {
		t.Errorf("bound guild's server, no route: posted to %v, want [primary-monitor primary-monitor]", sent)
	}
	// A server with an ADMIN_LOGS route: the route, whatever legacy channels exist.
	if sent := f10Monitor(t, a, store, routed); !reflect.DeepEqual(sent, []string{"admin-route", "admin-route"}) {
		t.Errorf("routed server: posted to %v, want [admin-route admin-route]", sent)
	}
	// Another guild's server with no route: nothing, although its own guild row has a stored
	// legacy monitor channel (F11: routes only).
	if sent := f10Monitor(t, a, store, other); len(sent) != 0 {
		t.Errorf("another guild's server, no route: posted to %v, want nothing: not its own guild's stored channel, never the bound guild's", sent)
	}
	// Another guild's server with no route and no legacy monitor channel of its own: the same.
	if sent := f10Monitor(t, a, store, bare); len(sent) != 0 {
		t.Errorf("another guild's server with no channel of its own: posted to %v, want nothing", sent)
	}
}
