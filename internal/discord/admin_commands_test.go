package discord

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/admin"
	"github.com/yourname/dayz-killfeed/internal/health"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/server"
)

// B02 (core optimization audit): /admin resync and /admin
// pipeline-reset-diagnostics only reply. These tests pin who may run them, that
// each answers exactly once and privately, that nothing at all is called or
// changed, and that the reply does not claim work was scheduled or reset.

// adminSpy is an admin.Service whose every operation counts its calls, plus the
// handler's two other dependencies (manual link approval and the guild store).
type adminSpy struct {
	service     *admin.Service
	state       *server.State
	registry    *health.Registry
	refresh     atomic.Int64
	scan        atomic.Int64
	link        atomic.Int64
	presence    atomic.Int64
	pipeline    atomic.Int64
	approvals   atomic.Int64
	guildReads  atomic.Int64
	guildWrites atomic.Int64
	refreshErr  error
}

func (a *adminSpy) ApproveManually(context.Context, int64, string) (string, error) {
	a.approvals.Add(1)
	return "", nil
}

func (a *adminSpy) GetGuild(context.Context, string) (*repository.GuildRecord, int64, error) {
	a.guildReads.Add(1)
	return nil, 0, nil
}

func (a *adminSpy) UpsertGuild(context.Context, repository.GuildRecord) (int64, error) {
	a.guildWrites.Add(1)
	return 0, nil
}

func (a *adminSpy) calls() map[string]int64 {
	return map[string]int64{
		"leaderboard_refresh": a.refresh.Load(), "adm_source_scan": a.scan.Load(), "link_diagnostics": a.link.Load(),
		"presence_diagnostics": a.presence.Load(), "pipeline_diagnostics": a.pipeline.Load(),
		"link_approval": a.approvals.Load(), "guild_read": a.guildReads.Load(), "guild_write": a.guildWrites.Load(),
	}
}

func newAdminSpy() (*adminSpy, *AdminCommandHandler) {
	spy := &adminSpy{state: server.NewState(), registry: health.NewRegistry()}
	spy.state.SetOnlinePlayers(7)
	spy.state.SetDatabase(true, 4, 2)
	spy.service = admin.NewService(spy.state, spy.registry)
	spy.service.SetLeaderboardRefresh(func(context.Context) error { spy.refresh.Add(1); return spy.refreshErr })
	spy.service.SetADMSourceScan(func(context.Context) (map[string]any, error) { spy.scan.Add(1); return nil, nil })
	spy.service.SetLinkDiagnostics(func(context.Context) map[string]any { spy.link.Add(1); return map[string]any{} })
	spy.service.SetPresenceDiagnostics(func(context.Context) map[string]any { spy.presence.Add(1); return map[string]any{} })
	spy.service.SetPipelineDiagnostics(func(context.Context) map[string]any { spy.pipeline.Add(1); return map[string]any{} })
	return spy, NewAdminCommandHandler(spy.service, spy)
}

var adminInteractionSeq atomic.Int64

// adminInteraction is an /admin <sub> slash command from a member with the
// given Discord permissions.
func adminInteraction(t *testing.T, sub string, permissions int64) *discordgo.InteractionCreate {
	t.Helper()
	id := "admin-b02-" + strings.Repeat("i", int(adminInteractionSeq.Add(1)))
	i := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID: id, AppID: "app", Token: "tok-" + id, Type: discordgo.InteractionApplicationCommand, GuildID: "guild-1",
		Member: &discordgo.Member{Permissions: permissions, User: &discordgo.User{ID: "user-1"}},
		Data: discordgo.ApplicationCommandInteractionData{Name: "admin", Options: []*discordgo.ApplicationCommandInteractionDataOption{
			{Name: sub, Type: discordgo.ApplicationCommandOptionSubCommand}}},
	}}
	t.Cleanup(func() { deferredReplies.Delete(id) })
	return i
}

// onlyPrivateAnswer asserts the handler made exactly one Discord request: an
// immediate answer visible to the caller only. It returns the answer's text.
func onlyPrivateAnswer(t *testing.T, rec *recordingTransport, i *discordgo.InteractionCreate) string {
	t.Helper()
	if len(rec.reqs) != 1 {
		t.Fatalf("want exactly one reply, got %d requests: %+v", len(rec.reqs), rec.reqs)
	}
	r := rec.reqs[0]
	if r.method != http.MethodPost || !strings.HasSuffix(r.path, "/interactions/"+i.ID+"/"+i.Token+"/callback") || r.body["type"] != float64(discordgo.InteractionResponseChannelMessageWithSource) {
		t.Fatalf("the reply must be one immediate answer to the interaction: %+v", r)
	}
	data, _ := r.body["data"].(map[string]any)
	if data["flags"] != float64(discordgo.MessageFlagsEphemeral) {
		t.Fatalf("the reply must stay private (ephemeral): %+v", r.body)
	}
	content, _ := data["content"].(string)
	return content
}

func requireNoCalls(t *testing.T, spy *adminSpy) {
	t.Helper()
	for name, n := range spy.calls() {
		if n != 0 {
			t.Errorf("%s was called %d time(s); the command must call nothing", name, n)
		}
	}
}

const (
	memberNoPermissions = int64(discordgo.PermissionSendMessages | discordgo.PermissionViewChannel)
	memberManageServer  = int64(discordgo.PermissionManageServer)
)

var replyOnlySubcommands = []string{"resync", "pipeline-reset-diagnostics"}

func TestAdminReplyOnlyCommandsAreDeniedWithoutPermission(t *testing.T) {
	for _, sub := range append([]string{"leaderboard-refresh"}, replyOnlySubcommands...) {
		t.Run(sub, func(t *testing.T) {
			spy, handler := newAdminSpy()
			before := spy.state.Snapshot()
			s, rec := recordingSession(t)
			i := adminInteraction(t, sub, memberNoPermissions)
			handler.Handle(s, i)
			if got := onlyPrivateAnswer(t, rec, i); got != ReplyNeedsManageServer {
				t.Fatalf("a member without permission must get the standard refusal, got %q", got)
			}
			requireNoCalls(t, spy)
			if after := spy.state.Snapshot(); !reflect.DeepEqual(before, after) {
				t.Fatalf("a refused command changed the runtime state:\nbefore %v\nafter  %v", before, after)
			}
		})
	}
}

// TestAdminReplyOnlyCommandsAnswerOnceAndChangeNothing: an allowed admin gets
// exactly one private answer and nothing is called or changed - no service
// method, no diagnostics query, no guild read or write, no runtime state
// (checkpoint fields included), no health component.
func TestAdminReplyOnlyCommandsAnswerOnceAndChangeNothing(t *testing.T) {
	for _, sub := range replyOnlySubcommands {
		for _, permission := range []int64{memberManageServer, discordgo.PermissionAdministrator} {
			t.Run(sub, func(t *testing.T) {
				spy, handler := newAdminSpy()
				stateBefore, healthBefore := spy.state.Snapshot(), spy.registry.Snapshot()
				s, rec := recordingSession(t)
				i := adminInteraction(t, sub, permission)
				handler.Handle(s, i)
				if got := onlyPrivateAnswer(t, rec, i); strings.TrimSpace(got) == "" || got == ReplyNeedsManageServer {
					t.Fatalf("an allowed admin must get the command's own reply, got %q", got)
				}
				requireNoCalls(t, spy)
				if after := spy.state.Snapshot(); !reflect.DeepEqual(stateBefore, after) {
					t.Fatalf("the command changed the runtime state:\nbefore %v\nafter  %v", stateBefore, after)
				}
				if after := spy.registry.Snapshot(); !reflect.DeepEqual(healthBefore.Components, after.Components) {
					t.Fatalf("the command changed component health:\nbefore %+v\nafter  %+v", healthBefore.Components, after.Components)
				}
			})
		}
	}
}

// TestAdminReplyOnlyCommandsEditTheRoutersDeferral: in production the router
// acknowledges /admin privately first; the command's reply is then the single
// edit of that private placeholder (never a second, public message).
func TestAdminReplyOnlyCommandsEditTheRoutersDeferral(t *testing.T) {
	for _, sub := range replyOnlySubcommands {
		t.Run(sub, func(t *testing.T) {
			spy, handler := newAdminSpy()
			s, rec := recordingSession(t)
			i := adminInteraction(t, sub, memberManageServer)
			if !deferEphemeral(s, i) {
				t.Fatal("defer failed")
			}
			handler.Handle(s, i)
			if len(rec.reqs) != 2 {
				t.Fatalf("want the router's deferral and exactly one reply, got %+v", rec.reqs)
			}
			ack, reply := rec.reqs[0], rec.reqs[1]
			if data, _ := ack.body["data"].(map[string]any); ack.body["type"] != float64(discordgo.InteractionResponseDeferredChannelMessageWithSource) || data["flags"] != float64(discordgo.MessageFlagsEphemeral) {
				t.Fatalf("the deferral must be private: %+v", ack)
			}
			if reply.method != http.MethodPatch || !strings.HasSuffix(reply.path, "/webhooks/app/"+i.Token+"/messages/@original") || reply.body["content"] == "" {
				t.Fatalf("the reply must edit the private placeholder: %+v", reply)
			}
			requireNoCalls(t, spy)
		})
	}
}

// TestAdminReplyOnlyCommandsDoNotClaimWork: nothing is refreshed, scheduled or
// reset by these two commands, so their replies must say so and must not say
// (or imply) that work was requested, scheduled or will become available.
func TestAdminReplyOnlyCommandsDoNotClaimWork(t *testing.T) {
	cases := []struct {
		sub      string
		mustSay  string
		mustHint []string
	}{
		{"resync", "Nothing was refreshed", []string{"`/admin pipeline-diagnostics`", "`/admin leaderboard-refresh`"}},
		{"pipeline-reset-diagnostics", "Nothing was reset", []string{"`/admin pipeline-diagnostics`"}},
	}
	claims := []string{"requested", "scheduled", "is available after", "will be", "has been", "queued", "in progress", "✅"}
	for _, tc := range cases {
		t.Run(tc.sub, func(t *testing.T) {
			_, handler := newAdminSpy()
			s, rec := recordingSession(t)
			i := adminInteraction(t, tc.sub, memberManageServer)
			handler.Handle(s, i)
			reply := onlyPrivateAnswer(t, rec, i)
			lower := strings.ToLower(reply)
			for _, claim := range claims {
				if strings.Contains(lower, strings.ToLower(claim)) {
					t.Errorf("reply claims work that never happens (%q): %q", claim, reply)
				}
			}
			if !strings.Contains(reply, tc.mustSay) {
				t.Errorf("reply must say plainly that nothing happened (%q): %q", tc.mustSay, reply)
			}
			for _, hint := range tc.mustHint {
				if !strings.Contains(reply, hint) {
					t.Errorf("reply must name what the admin can use instead (%s): %q", hint, reply)
				}
			}
		})
	}
}

// TestAdminLeaderboardRefreshStillWorks: the one maintenance action that does
// call its service keeps doing so - exactly once for an allowed admin, with the
// existing success and failure replies - and calls nothing else.
func TestAdminLeaderboardRefreshStillWorks(t *testing.T) {
	run := func(t *testing.T, refreshErr error) (string, *adminSpy) {
		t.Helper()
		spy, handler := newAdminSpy()
		spy.refreshErr = refreshErr
		s, rec := recordingSession(t)
		i := adminInteraction(t, "leaderboard-refresh", memberManageServer)
		handler.Handle(s, i)
		if len(rec.reqs) != 2 {
			t.Fatalf("want a private deferral and one reply, got %+v", rec.reqs)
		}
		ack, reply := rec.reqs[0], rec.reqs[1]
		if data, _ := ack.body["data"].(map[string]any); ack.body["type"] != float64(discordgo.InteractionResponseDeferredChannelMessageWithSource) || data["flags"] != float64(discordgo.MessageFlagsEphemeral) {
			t.Fatalf("the deferral must be private: %+v", ack)
		}
		if reply.method != http.MethodPatch || !strings.HasSuffix(reply.path, "/messages/@original") {
			t.Fatalf("the reply must edit the private placeholder: %+v", reply)
		}
		content, _ := reply.body["content"].(string)
		return content, spy
	}
	t.Run("success", func(t *testing.T) {
		reply, spy := run(t, nil)
		if reply != "✅ Leaderboard refreshed." {
			t.Fatalf("success reply changed: %q", reply)
		}
		calls := spy.calls()
		if calls["leaderboard_refresh"] != 1 {
			t.Fatalf("the refresh must run exactly once, got %d", calls["leaderboard_refresh"])
		}
		delete(calls, "leaderboard_refresh")
		for name, n := range calls {
			if n != 0 {
				t.Errorf("%s was called %d time(s) by a leaderboard refresh", name, n)
			}
		}
	})
	t.Run("failure", func(t *testing.T) {
		reply, spy := run(t, errors.New("panel channel is missing"))
		if reply != ReplyCouldNotBecause("refresh the leaderboard", "panel channel is missing") || strings.Contains(reply, "✅") {
			t.Fatalf("a failed refresh must say so, got %q", reply)
		}
		if spy.refresh.Load() != 1 {
			t.Fatalf("the refresh must have been attempted exactly once, got %d", spy.refresh.Load())
		}
	})
}

// TestAdminSubcommandRegistrationIsUnchanged pins the registered subcommand
// names and descriptions: changing either re-registers a live Discord command.
// F8 changed the descriptions of resync and pipeline-reset-diagnostics, and
// nothing else (TestF8AdminCommandTreeDiffersOnlyInTheTwoDescriptions).
func TestAdminSubcommandRegistrationIsUnchanged(t *testing.T) {
	batch := NewCommandBatch("app")
	if err := RegisterAdminCommands(batch, "guild"); err != nil {
		t.Fatal(err)
	}
	cmds := batch.Commands()
	if len(cmds) != 1 || cmds[0].Name != "admin" || cmds[0].Description != "Champion operations and diagnostics" {
		t.Fatalf("admin command: %+v", cmds)
	}
	want := [][2]string{
		{"status", "Show system status"},
		{"diagnostics", "Show sanitized diagnostics"},
		{"link-diagnostics", "Show account-link readiness"},
		{"presence-diagnostics", "Show live presence and voice counter state"},
		{"pipeline-diagnostics", "Show live pipeline state"},
		{"pipeline-reset-diagnostics", "Does nothing: pipeline diagnostics are not cleared (use pipeline-diagnostics)"},
		{"leaderboard-refresh", "Manually refresh the public leaderboard panel"},
		{"adm-source-scan", "Scan live Nitrado ADM candidates for the actual actively-written source"},
		{"pipeline", "Show kill pipeline state"},
		{"workers", "Show worker state"},
		{"permissions", "Show Discord permission state"},
		{"health", "Show component health"},
		{"logs", "Show recent operational state"},
		{"checkpoint", "Show checkpoint state"},
		{"resync", "Does nothing: no runtime refresh is started (use leaderboard-refresh)"},
		{"verify-link", "Manually verify a pending /link request (fallback when ADM verification can't complete)"},
	}
	got := [][2]string{}
	for _, o := range cmds[0].Options {
		if o.Type != discordgo.ApplicationCommandOptionSubCommand {
			t.Fatalf("option %q is no longer a subcommand", o.Name)
		}
		got = append(got, [2]string{o.Name, o.Description})
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("registered /admin subcommands changed:\n got %v\nwant %v", got, want)
	}
}
