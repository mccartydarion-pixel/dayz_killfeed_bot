//go:build integration

package app

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/routing"
)

// F11 part 2 (evidence/F11-routes-only-bot.md): a server outside the bound guild may still hold
// the id of an ADM monitor panel that was posted in the bound guild's legacy monitor channel
// before F10/F11. With no channel left for that server the panel would stay frozen there, showing
// another customer's server. At worker start that one message is deleted, once, and the stored id
// (server_configs.adm_monitor_message_id of that server only) is cleared.
//
// The tests drive App.admMonitorDelivery, the function the worker builds its monitor with, over
// real guild, server and server_configs rows on the disposable database. Discord is a recorder.

// f11Editor is the ADM monitor's Discord: it records posts and edits (f10Editor) and every
// delete, answering deletes with deleteErr and edits with editErr.
type f11Editor struct {
	f10Editor
	deletes   [][2]string // channel, message
	deleteErr error
	editErr   error
}

func (e *f11Editor) ChannelMessageDelete(channelID, messageID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.deletes = append(e.deletes, [2]string{channelID, messageID})
	return e.deleteErr
}

func (e *f11Editor) ChannelMessageEditEmbed(channelID, messageID string, embed *discordgo.MessageEmbed) (*discordgo.Message, error) {
	if e.editErr != nil {
		return nil, e.editErr
	}
	return e.f10Editor.ChannelMessageEditEmbed(channelID, messageID, embed)
}

func f11REST(status, code int) error {
	return &discordgo.RESTError{Response: &http.Response{StatusCode: status}, Message: &discordgo.APIErrorMessage{Code: code}}
}

// f11FailingRoutes is a route store whose every lookup fails.
type f11FailingRoutes struct{}

func (f11FailingRoutes) ResolveChannel(context.Context, int64, int64, string) (string, bool, error) {
	return "", false, errors.New("route store down")
}

// f11World is the bound guild (with a legacy ADM monitor channel and its own stored panel id) and
// the real server repository the stored ids are read from and written to.
type f11World struct {
	a       *App
	store   discord.SetupStore
	servers *repository.ServerRepository
	primary f2Guild
}

func newF11World(t *testing.T, label, primaryMonitor string, routes f10Routes) f11World {
	t.Helper()
	primary := newF10Guild(t, label+"-primary", "", primaryMonitor)
	a, store := newF10App(t, primary, routes)
	w := f11World{a: a, store: store, servers: repository.NewServerRepository(primary.pool), primary: primary}
	w.setStored(t, primary, "primary-panel")
	return w
}

func (w f11World) setStored(t *testing.T, g f2Guild, id string) {
	t.Helper()
	if _, err := w.servers.EnsureConfig(context.Background(), g.serverID); err != nil {
		t.Fatal(err)
	}
	if err := w.servers.SetADMMonitorMessage(context.Background(), g.serverID, id); err != nil {
		t.Fatal(err)
	}
}

func (w f11World) stored(t *testing.T, g f2Guild) string {
	t.Helper()
	cfg, err := w.servers.EnsureConfig(context.Background(), g.serverID)
	if err != nil {
		t.Fatal(err)
	}
	return cfg.ADMMonitorMessageID
}

// start builds the server's ADM monitor exactly as runServerWorker does at a worker start: the
// stored id is read from server_configs and the save callback writes it back.
func (w f11World) start(t *testing.T, g f2Guild, editor discord.MessageEditor) *discord.ADMMonitorPublisher {
	t.Helper()
	monitor, err := w.a.admMonitorDelivery(context.Background(), g.row, w.store, editor, w.stored(t, g), func(id string) {
		if err := w.servers.SetADMMonitorMessage(context.Background(), g.serverID, id); err != nil {
			t.Errorf("save monitor message of server %d: %v", g.serverID, err)
		}
	})
	if err != nil {
		t.Fatalf("ADM monitor of server %d: %v", g.serverID, err)
	}
	return monitor
}

// f11Run hands a started monitor one snapshot and one failed download, as a running worker would.
func f11Run(g f2Guild, monitor *discord.ADMMonitorPublisher) {
	monitor.Update(killfeed.AdmSnapshot{CurrentFile: "a.ADM"})
	monitor.HandleDownload(killfeed.DownloadReport{ServerID: g.serverID, File: "a.ADM", Result: "failure", ErrorClass: "timeout"})
}

func TestF11StrandedMonitorMessageIsDeletedOnceAndItsIdClearedPostgres(t *testing.T) {
	w := newF11World(t, "f11c", "primary-monitor", nil)
	other := newF10Guild(t, "f11c-other", "", "other-monitor")
	w.setStored(t, other, "stranded-1")

	editor := &f11Editor{}
	f11Run(other, w.start(t, other, editor))
	if want := [][2]string{{"primary-monitor", "stranded-1"}}; !reflect.DeepEqual(editor.deletes, want) {
		t.Fatalf("deletes at the first start: %v, want exactly %v (the bound guild's legacy monitor channel, the stored id)", editor.deletes, want)
	}
	if id := w.stored(t, other); id != "" {
		t.Errorf("stored id after a successful delete: %q, want it cleared", id)
	}
	if len(editor.sent) != 0 {
		t.Errorf("the monitor posted to %v, want nothing (no route)", editor.sent)
	}
	if id := w.stored(t, w.primary); id != "primary-panel" {
		t.Errorf("the bound guild's own stored panel id is %q, want it untouched (primary-panel)", id)
	}

	// The next worker start has nothing to delete.
	f11Run(other, w.start(t, other, editor))
	if len(editor.deletes) != 1 {
		t.Errorf("deletes after the second start: %v, want still one", editor.deletes)
	}
}

func TestF11StrandedMonitorMessageAlreadyGoneCountsAsClearedPostgres(t *testing.T) {
	w := newF11World(t, "f11g", "primary-monitor", nil)
	other := newF10Guild(t, "f11g-other", "", "")
	w.setStored(t, other, "stranded-2")

	editor := &f11Editor{deleteErr: f11REST(http.StatusNotFound, discordgo.ErrCodeUnknownMessage)}
	f11Run(other, w.start(t, other, editor))
	if want := [][2]string{{"primary-monitor", "stranded-2"}}; !reflect.DeepEqual(editor.deletes, want) {
		t.Fatalf("deletes: %v, want exactly %v", editor.deletes, want)
	}
	if id := w.stored(t, other); id != "" {
		t.Errorf("stored id after an unknown-message answer: %q, want it cleared", id)
	}
	f11Run(other, w.start(t, other, editor))
	if len(editor.deletes) != 1 {
		t.Errorf("deletes after the second start: %v, want no further call", editor.deletes)
	}
}

func TestF11FailedDeleteKeepsTheIdAndIsRetriedAtTheNextStartPostgres(t *testing.T) {
	failures := map[string]error{
		"403":     f11REST(http.StatusForbidden, discordgo.ErrCodeMissingPermissions),
		"429":     f11REST(http.StatusTooManyRequests, 0),
		"500":     f11REST(http.StatusInternalServerError, 0),
		"503":     f11REST(http.StatusServiceUnavailable, 0),
		"timeout": &url.Error{Op: "Delete", URL: "discord", Err: context.DeadlineExceeded},
	}
	w := newF11World(t, "f11f", "primary-monitor", nil)
	for name, failure := range failures {
		t.Run(name, func(t *testing.T) {
			other := newF10Guild(t, "f11f-other", "", "other-monitor")
			w.setStored(t, other, "stranded-"+name)
			want := [2]string{"primary-monitor", "stranded-" + name}

			editor := &f11Editor{deleteErr: failure}
			f11Run(other, w.start(t, other, editor)) // one start, then the worker runs
			if !reflect.DeepEqual(editor.deletes, [][2]string{want}) {
				t.Fatalf("deletes at the first start: %v, want exactly one attempt %v", editor.deletes, want)
			}
			if id := w.stored(t, other); id != want[1] {
				t.Fatalf("stored id after a failed delete: %q, want it kept (%s)", id, want[1])
			}
			if len(editor.sent) != 0 {
				t.Errorf("the monitor posted to %v, want nothing (no route)", editor.sent)
			}

			// The next worker start tries again, once; this time Discord accepts it.
			editor.deleteErr = nil
			f11Run(other, w.start(t, other, editor))
			if !reflect.DeepEqual(editor.deletes, [][2]string{want, want}) {
				t.Fatalf("deletes after the second start: %v, want one retry of %v", editor.deletes, want)
			}
			if id := w.stored(t, other); id != "" {
				t.Errorf("stored id after the retry succeeded: %q, want it cleared", id)
			}
		})
	}
	if id := w.stored(t, w.primary); id != "primary-panel" {
		t.Errorf("the bound guild's own stored panel id is %q, want it untouched (primary-panel)", id)
	}
}

func TestF11BoundGuildsOwnMonitorMessageIsNeverDeletedPostgres(t *testing.T) {
	w := newF11World(t, "f11b", "primary-monitor", nil)
	editor := &f11Editor{}
	f11Run(w.primary, w.start(t, w.primary, editor))
	if len(editor.deletes) != 0 {
		t.Errorf("deletes for the bound guild's own server: %v, want none", editor.deletes)
	}
	if id := w.stored(t, w.primary); id != "primary-panel" {
		t.Errorf("stored id of the bound guild's server: %q, want primary-panel", id)
	}
	// Its panel is edited in place and its download report posted, as before.
	if want := []string{"primary-monitor", "primary-monitor"}; !reflect.DeepEqual(editor.sent, want) {
		t.Errorf("bound guild's server: posted to %v, want %v", editor.sent, want)
	}
}

func TestF11RoutedServersStoredMonitorMessageIsNotDeletedAtStartPostgres(t *testing.T) {
	routes := f10Routes{routing.RouteAdminLogs: {}}
	w := newF11World(t, "f11r", "primary-monitor", routes)
	routed := newF10Guild(t, "f11r-routed", "", "")
	routes[routing.RouteAdminLogs][routed.serverID] = "admin-route"
	w.setStored(t, routed, "routed-panel")

	// The stored id is the panel in the routed channel: edited there, nothing deleted.
	editor := &f11Editor{}
	f11Run(routed, w.start(t, routed, editor))
	if len(editor.deletes) != 0 {
		t.Errorf("deletes for a routed server: %v, want none", editor.deletes)
	}
	if id := w.stored(t, routed); id != "routed-panel" {
		t.Errorf("stored id of a routed server: %q, want it kept (routed-panel)", id)
	}
	if want := []string{"admin-route", "admin-route"}; !reflect.DeepEqual(editor.sent, want) {
		t.Errorf("routed server: posted to %v, want %v", editor.sent, want)
	}

	// The stored id is NOT in the routed channel (it was posted elsewhere before the route was
	// saved): the existing behaviour of Update posts a fresh panel in the routed channel and
	// stores the new id. Nothing is deleted anywhere: that is pinned here as it is, not wanted.
	editor = &f11Editor{editErr: f11REST(http.StatusNotFound, discordgo.ErrCodeUnknownMessage)}
	f11Run(routed, w.start(t, routed, editor))
	if len(editor.deletes) != 0 {
		t.Errorf("deletes for a routed server whose stored id is not in the routed channel: %v, want none", editor.deletes)
	}
	if id := w.stored(t, routed); id == "" || id == "routed-panel" {
		t.Errorf("stored id after the panel was posted again in the routed channel: %q, want the new message's id", id)
	}
}

func TestF11StrandedMonitorMessageIsLeftAloneWhenItCannotBePlacedPostgres(t *testing.T) {
	// The route lookup fails: a route may exist, so nothing is deleted and the id is kept.
	w := newF11World(t, "f11e", "primary-monitor", nil)
	w.a.ChannelRoutes = routing.NewResolver(f11FailingRoutes{}, 0)
	other := newF10Guild(t, "f11e-other", "", "")
	w.setStored(t, other, "stranded-e")
	editor := &f11Editor{}
	f11Run(other, w.start(t, other, editor))
	if len(editor.deletes) != 0 || w.stored(t, other) != "stranded-e" {
		t.Errorf("route lookup failed: deletes %v, stored id %q; want no delete and the id kept", editor.deletes, w.stored(t, other))
	}

	// The bound guild has no legacy monitor channel: there is no channel to delete from.
	w = newF11World(t, "f11n", "", nil)
	other = newF10Guild(t, "f11n-other", "", "other-monitor")
	w.setStored(t, other, "stranded-n")
	editor = &f11Editor{}
	f11Run(other, w.start(t, other, editor))
	if len(editor.deletes) != 0 || w.stored(t, other) != "stranded-n" {
		t.Errorf("bound guild without a legacy monitor channel: deletes %v, stored id %q; want no delete and the id kept", editor.deletes, w.stored(t, other))
	}
}
