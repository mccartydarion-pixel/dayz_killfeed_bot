//go:build integration

package app

import (
	"reflect"
	"testing"

	"github.com/yourname/dayz-killfeed/internal/routing"
)

// F11 part 1 (evidence/F11-routes-only-bot.md): one rule for the kill feed, the death feed and the
// ADM monitor. A server outside the bound guild posts through its routes only; the channels
// stored on its own guild row are retired /setup channels and are never posted to. Same fixtures
// and recorders as the F2 and F10 tests: real guild rows on the disposable database, a fake route
// store, nothing leaves the process.
func TestF11AnotherGuildsServerPostsThroughRoutesOnlyPostgres(t *testing.T) {
	primary := newF10Guild(t, "f11-primary", "primary-death", "primary-monitor")
	unrouted := newF10Guild(t, "f11-unrouted", "own-death", "own-monitor")
	routed := newF10Guild(t, "f11-routed", "own-death-2", "own-monitor-2")
	for g, ch := range map[f2Guild]string{primary: "primary-kill", unrouted: "own-kill", routed: "own-kill-2"} {
		if _, err := g.pool.Exec(t.Context(), `UPDATE guilds SET killfeed_channel_id=$2 WHERE id=$1`, g.rowID, ch); err != nil {
			t.Fatal(err)
		}
	}
	a, store := newF10App(t, primary, f10Routes{
		routing.RouteKillfeed:  {routed.serverID: "kill-route"},
		routing.RoutePveFeed:   {routed.serverID: "pve-route"},
		routing.RouteAdminLogs: {routed.serverID: "admin-route"},
	})
	a.Config.KillfeedChannelID = "env-chan"

	// No route: nothing on any of the three feeds, although its own guild row stores a channel
	// for each of them.
	if sent, err := f2Publish(t, a, store, unrouted); err == nil || len(sent) != 0 {
		t.Errorf("kill feed, no route: posted to %v (err %v), want nothing and an error", sent, err)
	}
	if sent, n, err := f10PublishDeath(t, a, store, unrouted); err != nil || len(sent) != 0 || n != 1 {
		t.Errorf("death feed, no route: posted to %v (unrouted %d, err %v), want nothing posted and 1 card counted as unrouted", sent, n, err)
	}
	if sent := f10Monitor(t, a, store, unrouted); len(sent) != 0 {
		t.Errorf("ADM monitor, no route: posted to %v, want nothing", sent)
	}

	// With routes: the routes.
	if sent, err := f2Publish(t, a, store, routed); err != nil || !reflect.DeepEqual(sent, []string{"kill-route"}) {
		t.Errorf("kill feed, routed: posted to %v (err %v), want [kill-route]", sent, err)
	}
	if sent, n, err := f10PublishDeath(t, a, store, routed); err != nil || n != 0 || !reflect.DeepEqual(sent, []string{"pve-route"}) {
		t.Errorf("death feed, routed: posted to %v (unrouted %d, err %v), want [pve-route]", sent, n, err)
	}
	if sent := f10Monitor(t, a, store, routed); !reflect.DeepEqual(sent, []string{"admin-route", "admin-route"}) {
		t.Errorf("ADM monitor, routed: posted to %v, want [admin-route admin-route]", sent)
	}

	// The bound guild's own server keeps its legacy channels (the stored kill channel wins over
	// the environment channel, as before).
	if sent, err := f2Publish(t, a, store, primary); err != nil || !reflect.DeepEqual(sent, []string{"primary-kill"}) {
		t.Errorf("kill feed, bound guild: posted to %v (err %v), want [primary-kill]", sent, err)
	}
	if sent, n, err := f10PublishDeath(t, a, store, primary); err != nil || n != 0 || !reflect.DeepEqual(sent, []string{"primary-death"}) {
		t.Errorf("death feed, bound guild: posted to %v (unrouted %d, err %v), want [primary-death]", sent, n, err)
	}
	if sent := f10Monitor(t, a, store, primary); !reflect.DeepEqual(sent, []string{"primary-monitor", "primary-monitor"}) {
		t.Errorf("ADM monitor, bound guild: posted to %v, want [primary-monitor primary-monitor]", sent)
	}
}
