package discord

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/admin"
	"github.com/yourname/dayz-killfeed/internal/server"
)

// B03 (core optimization audit): the diagnostics subcommands must not show a
// default as if it were a reading.

var diagnosticsInteractionSeq atomic.Int64

// diagnosticsReply runs /admin <sub> as a member with Manage Server against a
// service whose process state is known (7 players online, database connected)
// and whose selected worker reports ev (nil: no worker reader installed). It
// asserts exactly one private answer and that no slow diagnostics query or
// maintenance action ran, and returns the answer's text.
func diagnosticsReply(t *testing.T, sub string, ev *admin.WorkerEvidence) string {
	t.Helper()
	state := server.NewState()
	state.SetOnlinePlayers(7)
	state.SetDatabase(true, 4, 2)
	service := admin.NewService(state, nil)
	var others atomic.Int64
	count := func(context.Context) map[string]any { others.Add(1); return map[string]any{} }
	service.SetLinkDiagnostics(count)
	service.SetPresenceDiagnostics(count)
	service.SetPipelineDiagnostics(count)
	service.SetLeaderboardRefresh(func(context.Context) error { others.Add(1); return nil })
	if ev != nil {
		service.SetWorkerEvidence(func(context.Context) admin.WorkerEvidence { return *ev })
	}

	id := "admin-b03-" + strings.Repeat("i", int(diagnosticsInteractionSeq.Add(1)))
	i := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID: id, AppID: "app", Token: "tok-" + id, Type: discordgo.InteractionApplicationCommand, GuildID: "guild-1",
		Member: &discordgo.Member{Permissions: discordgo.PermissionManageServer, User: &discordgo.User{ID: "user-1"}},
		Data: discordgo.ApplicationCommandInteractionData{Name: "admin", Options: []*discordgo.ApplicationCommandInteractionDataOption{
			{Name: sub, Type: discordgo.ApplicationCommandOptionSubCommand}}},
	}}
	t.Cleanup(func() { deferredReplies.Delete(id) })
	s, rec := recordingSession(t)
	NewAdminCommandHandler(service).Handle(s, i)

	if len(rec.reqs) != 1 {
		t.Fatalf("want exactly one reply, got %d requests: %+v", len(rec.reqs), rec.reqs)
	}
	r := rec.reqs[0]
	data, _ := r.body["data"].(map[string]any)
	if r.method != http.MethodPost || !strings.HasSuffix(r.path, "/interactions/"+id+"/tok-"+id+"/callback") || data["flags"] != float64(discordgo.MessageFlagsEphemeral) {
		t.Fatalf("the reply must be one private answer to the interaction: %+v", r)
	}
	if n := others.Load(); n != 0 {
		t.Fatalf("/admin %s ran %d diagnostics queries or actions; it must only read the status", sub, n)
	}
	content, _ := data["content"].(string)
	return content
}

// TestAdminDiagnosticsDoNotShowDefaultsAsFacts: nothing reports a persistence
// queue or a checkpoint to this service, so /admin checkpoint and the status
// family must say the values are unavailable - never "Loaded: false",
// "Offset: 0" or "Persistence Queue: 0", which read as facts.
func TestAdminDiagnosticsDoNotShowDefaultsAsFacts(t *testing.T) {
	reply := func(t *testing.T, sub string) string {
		t.Helper()
		return diagnosticsReply(t, sub, nil)
	}
	t.Run("checkpoint", func(t *testing.T) {
		got := reply(t, "checkpoint")
		if strings.Contains(got, "Loaded: false") || strings.Contains(got, "Offset: 0") {
			t.Errorf("checkpoint defaults are shown as facts: %q", got)
		}
		if !strings.Contains(got, "Loaded: unavailable") || !strings.Contains(got, "Offset: unavailable") {
			t.Errorf("an unknown checkpoint must be shown as unavailable: %q", got)
		}
	})
	for _, sub := range []string{"status", "diagnostics", "pipeline", "health", "logs", "permissions"} {
		t.Run(sub, func(t *testing.T) {
			got := reply(t, sub)
			if strings.Contains(got, "Persistence Queue: 0") {
				t.Errorf("the queue default is shown as a fact: %q", got)
			}
			if !strings.Contains(got, "Persistence Queue: unavailable") {
				t.Errorf("an unknown queue depth must be shown as unavailable: %q", got)
			}
			if !strings.Contains(got, "Online Players: 7") || !strings.Contains(got, "Database: true") {
				t.Errorf("the rest of the status reply must be unchanged: %q", got)
			}
		})
	}
}

// TestAdminDiagnosticsShowTheSelectedWorkersEvidence: /admin checkpoint and
// /admin status for an active, idle, starting, missing, restarting and
// unselected worker. Real values are shown as before; anything the worker does
// not report reads "unavailable" with the reason - a real zero stays a zero.
func TestAdminDiagnosticsShowTheSelectedWorkersEvidence(t *testing.T) {
	cases := []struct {
		name           string
		ev             admin.WorkerEvidence
		wantCheckpoint string
		wantQueueLine  string
	}{
		{"active", admin.WorkerEvidence{ServerID: 101, Worker: admin.WorkerRunning, QueueAvailable: true, QueueDepth: 7, CheckpointAvailable: true, CheckpointLoaded: true, CheckpointOffset: 4096},
			"📍 **Checkpoint**\nLoaded: true\nOffset: 4096\nServer: 101", "Persistence Queue: 7\n"},
		{"idle", admin.WorkerEvidence{ServerID: 101, Worker: admin.WorkerRunning, QueueAvailable: true, CheckpointAvailable: true},
			"📍 **Checkpoint**\nLoaded: false\nOffset: 0\nServer: 101", "Persistence Queue: 0\n"},
		{"starting", admin.WorkerEvidence{ServerID: 101, Worker: admin.WorkerRunning},
			"📍 **Checkpoint**\nLoaded: unavailable\nOffset: unavailable\nThe selected server's worker has not read or saved a checkpoint yet.\nServer: 101", "Persistence Queue: unavailable (worker starting)\n"},
		{"missing", admin.WorkerEvidence{ServerID: 102, Worker: admin.WorkerNotRunning},
			"📍 **Checkpoint**\nLoaded: unavailable\nOffset: unavailable\nNo worker is running for the selected server.\nServer: 102", "Persistence Queue: unavailable (no running worker)\n"},
		{"restarting", admin.WorkerEvidence{ServerID: 101, Worker: admin.WorkerRestarting, QueueDepth: 9, CheckpointOffset: 512},
			"📍 **Checkpoint**\nLoaded: unavailable\nOffset: unavailable\nThe selected server's worker is restarting.\nServer: 101", "Persistence Queue: unavailable (worker restarting)\n"},
		{"unselected", admin.WorkerEvidence{Worker: admin.WorkerNotSelected},
			"📍 **Checkpoint**\nLoaded: unavailable\nOffset: unavailable\nNo game server is selected.", "Persistence Queue: unavailable (no server selected)\n"},
		{"selection unknown", admin.WorkerEvidence{Worker: admin.WorkerSelectionUnknown},
			"📍 **Checkpoint**\nLoaded: unavailable\nOffset: unavailable\nThe selected game server could not be read.", "Persistence Queue: unavailable (selected server unknown)\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reply := func(sub string) string {
				t.Helper()
				return diagnosticsReply(t, sub, &tc.ev)
			}
			if got := reply("checkpoint"); got != tc.wantCheckpoint {
				t.Errorf("/admin checkpoint:\n got %q\nwant %q", got, tc.wantCheckpoint)
			}
			status := reply("status")
			if !strings.HasSuffix(status, tc.wantQueueLine) {
				t.Errorf("/admin status queue line:\n got %q\nwant suffix %q", status, tc.wantQueueLine)
			}
			if !strings.HasPrefix(status, "🏆 **Champion system status**\n\nDatabase: true\n") || !strings.Contains(status, "Online Players: 7\n") {
				t.Errorf("the rest of /admin status must be unchanged: %q", status)
			}
		})
	}
}

// TestAdminDiagnosticsTreatAMissingMarkerAsUnknown: a runtime block without the
// availability markers (an older producer) is unknown, never a reading.
func TestAdminDiagnosticsTreatAMissingMarkerAsUnknown(t *testing.T) {
	legacy := map[string]any{"checkpoint_loaded": true, "checkpoint_offset": int64(77), "persistence_queue_depth": 5}
	if got := checkpointReply(legacy); strings.Contains(got, "77") || !strings.Contains(got, "Offset: unavailable") {
		t.Errorf("checkpoint without a marker: %q", got)
	}
	if got := persistenceQueueText(legacy); got != "unavailable" {
		t.Errorf("queue without a marker: %q", got)
	}
	if got := checkpointReply(nil); !strings.Contains(got, "Loaded: unavailable") {
		t.Errorf("no runtime block at all: %q", got)
	}
}
