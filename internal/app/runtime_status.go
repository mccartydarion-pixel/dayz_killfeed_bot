package app

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"log/slog"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

// RuntimeStatusResponse is the documented shape of GET /api/runtime/status.
// See docs/runtime-status-api.md for the website consumer contract. Every
// field is read from already-running in-memory state (the same source the
// Discord /admin diagnostics command uses) - this handler never talks to
// Nitrado or blocks on a second log reader.
type RuntimeStatusResponse struct {
	OK                     bool                  `json:"ok"`
	GuildID                string                `json:"guildId"`
	ServerID               int64                 `json:"serverId,omitempty"`
	ServerName             string                `json:"serverName,omitempty"`
	PlayersOnline          *int                  `json:"playersOnline"`
	TrackerCount           *int                  `json:"trackerCount"`
	WorkerRunning          bool                  `json:"workerRunning"`
	LogSource              *string               `json:"logSource"`
	SourceStatus           *string               `json:"sourceStatus"`
	PipelineClassification *string               `json:"pipelineClassification"`
	LastLogReadAt          *string               `json:"lastLogReadAt"`
	LastParsedEventAt      *string               `json:"lastParsedEventAt"`
	LastPersistedEventAt   *string               `json:"lastPersistedEventAt"`
	Servers                []RuntimeServerStatus `json:"servers,omitempty"`
	// Health is the evidence-based per-installation state (HEALTHY,
	// DEGRADED, UNAVAILABLE, UNKNOWN) with the reasons behind it.
	Health *RuntimeHealth `json:"health,omitempty"`
	// Build identifies what this process is running, so a deployment can be
	// checked against its pinned commit and configuration without shell
	// access. Names and modes only - never a credential.
	Build *RuntimeBuild `json:"build,omitempty"`
	// Leadership says whether THIS process runs the singleton background workers (the boards,
	// reminders and schedulers that must run once when several processes share the database).
	Leadership *RuntimeLeadership `json:"leadership,omitempty"`
	// FeedLatency is how long this server's kill and death cards took from the game log to
	// Discord, per stage, over the last hour and 24 hours (docs/PERFORMANCE.md section 19).
	// Absent until this process has delivered a card for the server. Numbers only.
	FeedLatency []killfeed.FeedLatencySnapshot `json:"feedLatency,omitempty"`
	// Deploy is the start-up self-check: its verdict, and whether migrations, leadership, the
	// Discord gateway and the server workers are in place right now (docs/DEPLOY.md).
	Deploy *RuntimeDeploy `json:"deploy,omitempty"`
	// EventIdentity is how this process's refused event inserts were classified since it
	// started (production hardening PH06): replays, repeated records, occurrences. Counts
	// only, for the whole process - no player, guild or server is in them.
	EventIdentity *RuntimeEventIdentity `json:"eventIdentity,omitempty"`
	// ObservedAt is when this answer was made (RFC 3339, UTC): the page-refresh time, apart from
	// lastLogReadAt (the last successful provider read) and lastParsedEventAt /
	// lastPersistedEventAt (the newest event). Absent on older builds: unknown, not "never".
	ObservedAt string `json:"observedAt,omitempty"`
}

// RuntimeEventIdentity is the event-identity block of GET /api/runtime/status. Outcomes always
// carries every outcome name (repository.Outcome...), zero included, so a missing name means an
// older process and never "none seen".
type RuntimeEventIdentity struct {
	// Scope is always "PROCESS": the counters are not per server and restart at zero with
	// the process (build.commit and deploy say which process answered).
	Scope    string           `json:"scope"`
	Outcomes map[string]int64 `json:"outcomes"`
}

// runtimeEventIdentity reads the PH06 outcome counters. In-memory only.
func runtimeEventIdentity() *RuntimeEventIdentity {
	return &RuntimeEventIdentity{Scope: "PROCESS", Outcomes: repository.EventIdentityOutcomes()}
}

// RuntimeBuild is the deployment identity block of GET /api/runtime/status.
type RuntimeBuild struct {
	Commit               string `json:"commit"`
	AppEnv               string `json:"appEnv"`
	KillfeedDeliveryMode string `json:"killfeedDeliveryMode"`
	// NitradoSource is "nitrado" (the real API) or "fixture"
	// (NITRADO_API_BASE_URL, staging only).
	NitradoSource string `json:"nitradoSource"`
}

// buildCommit is Railway's commit for GitHub-sourced deploys, else the VCS
// revision stamped by the Go toolchain, else "unknown".
func buildCommit() string {
	if sha := strings.TrimSpace(os.Getenv("RAILWAY_GIT_COMMIT_SHA")); sha != "" {
		return sha
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && s.Value != "" {
				return s.Value
			}
		}
	}
	return "unknown"
}

func (a *App) runtimeBuild() *RuntimeBuild {
	b := &RuntimeBuild{Commit: buildCommit(), KillfeedDeliveryMode: feedDeliveryMode(), NitradoSource: "nitrado"}
	if a.Config != nil {
		b.AppEnv = a.Config.AppEnv
		if a.Config.NitradoAPIBaseURL != "" {
			b.NitradoSource = "fixture"
		}
	}
	return b
}

// RuntimeServerStatus is one entry in the "pick a server" fallback, returned
// when the guild has no single selected public server.
type RuntimeServerStatus struct {
	ServerID   int64  `json:"serverId"`
	ServerName string `json:"serverName"`
	Active     bool   `json:"active"`
}

func writeRuntimeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func nullableTime(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// validBearerToken reports whether the Authorization header carries the
// expected "Bearer <secret>" value, compared in constant time.
func validBearerToken(header, secret string) bool {
	const prefix = "Bearer "
	if secret == "" || !strings.HasPrefix(header, prefix) {
		return false
	}
	got := strings.TrimPrefix(header, prefix)
	return subtle.ConstantTimeCompare([]byte(got), []byte(secret)) == 1
}

// registerRuntimeStatusAPI wires GET /api/runtime/status onto the app's
// existing HTTP server (no second listener/port). Called once from New()
// after every dependency the handler reads is already assigned on a.
func (a *App) registerRuntimeStatusAPI() {
	if a.HTTPServer == nil {
		return
	}
	a.HTTPServer.Handle("/api/runtime/status", a.runtimeStatusHandler)
}

// runtimeStatusHandler serves the website's read-only runtime status API.
// It only ever reads state this process already holds in memory or in
// PostgreSQL - it never polls Nitrado and never accepts writes.
func (a *App) runtimeStatusHandler(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("component=runtime_api", "msg", "panic handling runtime status request", "err", fmt.Sprintf("%v", rec))
			writeRuntimeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "internal_error"})
		}
	}()

	if r.Method != http.MethodGet {
		writeRuntimeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method_not_allowed"})
		return
	}

	if a.Config == nil || a.Config.WebsiteAPISecret == "" || !validBearerToken(r.Header.Get("Authorization"), a.Config.WebsiteAPISecret) {
		writeRuntimeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
		return
	}
	// This route reads no identity, but a request that asserts one is held to
	// the same signed-identity rule (keyed by this route's secret).
	if !checkSignedIdentity(r, a.Config.WebsiteAPISecret, a.Config.RequireSignedIdentity) {
		writeRuntimeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
		return
	}

	requestedGuildID := strings.TrimSpace(r.URL.Query().Get("discord_guild_id"))
	if requestedGuildID == "" {
		requestedGuildID = a.Config.DiscordGuildID
	}
	// This process (one Railway service) owns exactly one Discord guild;
	// any other requested guild simply is not served here.
	if requestedGuildID == "" || a.Config == nil || requestedGuildID != a.Config.DiscordGuildID {
		writeRuntimeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "unknown_guild"})
		return
	}

	if a.Guilds == nil || a.Servers == nil {
		writeRuntimeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "database_unavailable"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	guild, guildRowID, err := a.Guilds.GetGuild(ctx, requestedGuildID)
	if err != nil {
		slog.Warn("component=runtime_api", "msg", "guild lookup failed", "err", err.Error())
		writeRuntimeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "internal_error"})
		return
	}
	if guild == nil {
		writeRuntimeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "unknown_guild"})
		return
	}

	resp := a.runtimeStatusBase(requestedGuildID, time.Now())

	serverID := guild.SelectedPublicServerID
	if raw := strings.TrimSpace(r.URL.Query().Get("server_id")); raw != "" {
		if parsed, parseErr := strconv.ParseInt(raw, 10, 64); parseErr == nil {
			serverID = parsed
		}
	}

	if serverID == 0 {
		// No single server selected for this guild: hand back the small set of
		// active servers instead of guessing which one the caller wants.
		activeServers, listErr := a.Servers.ListActiveByGuild(ctx, guildRowID)
		if listErr != nil {
			slog.Warn("component=runtime_api", "msg", "list active servers failed", "err", listErr.Error())
			writeRuntimeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "internal_error"})
			return
		}
		for _, row := range activeServers {
			resp.Servers = append(resp.Servers, RuntimeServerStatus{ServerID: row.ID, ServerName: row.DisplayName, Active: row.Active})
		}
		writeRuntimeJSON(w, http.StatusOK, resp)
		return
	}

	resp.ServerID = serverID
	binding := "NOT_FOUND"
	if row, rowErr := a.Servers.GetByID(ctx, serverID); rowErr == nil && row != nil {
		if row.GuildID != guildRowID {
			// Tenant isolation: another guild's server is never described here.
			writeRuntimeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "unknown_server"})
			return
		}
		resp.ServerName = row.DisplayName
		binding = "INACTIVE"
		if row.Active && !strings.EqualFold(row.Status, "DISCONNECTED") {
			binding = "BOUND"
		}
	}
	health := a.runtimeHealth(serverID, binding)
	resp.Health = &health
	resp.FeedLatency = killfeed.FeedLatency.SnapshotServer(serverID)

	if presence, found := a.livePresenceSnapshot(serverID); found {
		online := presence.OnlineCount
		tracked := presence.TrackedEntries
		resp.PlayersOnline = &online
		resp.TrackerCount = &tracked
	}

	if pipeline, found := a.livePipelineSnapshot(serverID); found {
		resp.WorkerRunning = pipeline.WorkerRunning
		resp.LogSource = nullableString(pipeline.SelectedADM)
		resp.LastLogReadAt = nullableTime(pipeline.LastDownloadSuccess)
		resp.LastParsedEventAt = nullableTime(pipeline.LastParsedEventAt)
		if pipeline.LastPersistenceResult == "SUCCESS" {
			resp.LastPersistedEventAt = nullableTime(pipeline.LastPersistenceAt)
		}
		classification := pipeline.Classification()
		resp.PipelineClassification = nullableString(classification)
		// One authority for the count: the same reading as health/the voice
		// counter. Unknown is null, never 0.
		if count, known := a.knownPresenceCount(serverID); known {
			resp.PlayersOnline = &count
		} else if presence, found := a.livePresenceSnapshot(serverID); found && !presence.Presence.Known {
			resp.PlayersOnline = nil
		}

		status := "STOPPED"
		switch {
		case pipeline.SelectedADM == "":
			status = "NO_SOURCE_SELECTED"
		case pipeline.WorkerRunning:
			status = "ACTIVE"
		}
		resp.SourceStatus = &status
	}

	writeRuntimeJSON(w, http.StatusOK, resp)
}

// runtimeStatusBase is the part of the response that does not depend on a server: what this
// process is and how it started.
func (a *App) runtimeStatusBase(guildID string, now time.Time) RuntimeStatusResponse {
	return RuntimeStatusResponse{OK: true, GuildID: guildID, Build: a.runtimeBuild(), Leadership: a.runtimeLeadership(), Deploy: a.runtimeDeploy(now), EventIdentity: runtimeEventIdentity(),
		ObservedAt: now.UTC().Format(time.RFC3339)}
}

// runtimeHealth gathers in-memory evidence for one server and evaluates it.
func (a *App) runtimeHealth(serverID int64, binding string) RuntimeHealth {
	// Only this server's own delivery results: another server's success or fault in
	// the same process is not evidence about this one.
	in := healthInputs{Binding: binding, Deliveries: discord.Deliveries.SnapshotServer(serverID), GuildDeliveries: discord.Deliveries.SnapshotUnbound()}
	a.presenceMu.Lock()
	engine := a.presenceEngines[serverID]
	a.presenceMu.Unlock()
	if engine != nil && engine.Diagnostics() != nil {
		in.WorkerFound = true
		in.Pipeline = engine.Diagnostics().Snapshot()
		in.Presence = engine.PresenceSnapshot()
		source := engine.SourceHealth()
		in.Source = &source
		if pending, ok := engine.PendingEvents(); ok {
			in.Pending = &pending
		}
	}
	// The counter that shows THIS server, if any. A server no counter shows reports an unbound
	// counter: the public counter's last rename (or fault) is not this server's.
	if counter := a.counterForServer(serverID); counter != nil {
		in.Counter = counter.Health()
		in.CounterOwned = true
	} else {
		in.Counter = discord.CounterHealth{State: "UNBOUND"}
	}
	if st, ok := a.freshOnlineCounterStatusFor(serverID, time.Now()); ok {
		in.CounterStatus = &st
	}
	in.Now = time.Now()
	if a.Links != nil && a.Guilds != nil && a.Config != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if _, guildRowID, err := a.Guilds.GetGuild(ctx, a.Config.DiscordGuildID); err == nil && guildRowID > 0 {
			if counts, err := a.Links.RoleSyncCounts(ctx, guildRowID); err == nil {
				in.RoleSync = counts
			}
		}
		cancel()
	}
	h := evaluateRuntimeHealth(in)
	h.Episodes = a.serverHealthEpisodes(serverID)
	return h
}
