package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/yourname/dayz-killfeed/internal/permissions"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Rolling kill summary (docs/KILL_SUMMARY.md): how many kills one server recorded in each of the
// last 12 hours. Counts only: no player, weapon or position leaves this route, so unlike the
// recent-kills list it writes no audit row.

// killSummaryHours is the window of the contract. It is a constant of the contract, not a setting.
const killSummaryHours = 12

// killSummaryStore is the one read the route needs (*repository.KillSummaryRepository).
type killSummaryStore interface {
	KillsPerHour(ctx context.Context, guildID, serverID int64, end time.Time, hours int) ([]int64, error)
}

type killSummaryResponse struct {
	ServerID int64 `json:"serverId"`
	// ObservedAt is the one server-side instant the whole answer is computed for (UTC, whole second).
	ObservedAt  string `json:"observedAt"`
	WindowStart string `json:"windowStart"`
	WindowHours int    `json:"windowHours"`
	Total       int64  `json:"total"`
	// Buckets holds WindowHours hourly counts, oldest first; bucket i covers
	// (observedAt-(WindowHours-i)h, observedAt-(WindowHours-1-i)h]. Their sum is Total.
	Buckets []int64 `json:"buckets"`
}

// buildKillSummary turns the store's counts into the response. A count list of the wrong length
// or with a negative entry is an error: the route never pads or guesses.
func buildKillSummary(serverID int64, observedAt time.Time, counts []int64) (killSummaryResponse, error) {
	if len(counts) != killSummaryHours {
		return killSummaryResponse{}, fmt.Errorf("kill summary: %d buckets, want %d", len(counts), killSummaryHours)
	}
	out := killSummaryResponse{
		ServerID:    serverID,
		ObservedAt:  observedAt.UTC().Format(time.RFC3339),
		WindowStart: observedAt.Add(-killSummaryHours * time.Hour).UTC().Format(time.RFC3339),
		WindowHours: killSummaryHours,
		Buckets:     make([]int64, killSummaryHours),
	}
	for i, n := range counts {
		if n < 0 {
			return killSummaryResponse{}, fmt.Errorf("kill summary: negative count in bucket %d", i)
		}
		out.Buckets[i] = n
		out.Total += n
	}
	return out, nil
}

// killSummaryReader returns the store, or nil when there is no database.
func (a *App) killSummaryReader() killSummaryStore {
	if a.killSummary != nil {
		return a.killSummary
	}
	if a.DB == nil || a.DB.Pool == nil {
		return nil
	}
	return repository.NewKillSummaryRepository(a.DB.Pool)
}

// handleKillSummary is GET .../admin/kill-summary (PLAYER_DIRECTORY_VIEW, the capability of the
// recent-kills list). Both guild_id and server_id scope the one query: another server of the same
// Discord guild is never counted.
func (a *App) handleKillSummary(w http.ResponseWriter, r *http.Request) {
	ac, ok := a.requireCapability(w, r, permissions.CapPlayerDirectoryView)
	if !ok {
		return
	}
	if ac.scope.ServerID == nil {
		writeSaaSError(w, codeInvalidRequest, "no DayZ server selected for this installation")
		return
	}
	store := a.killSummaryReader()
	if store == nil {
		writeSaaSError(w, codeInternalError, "kill summary unavailable")
		return
	}
	if !enforceRateLimit(w, a.saasAdminReadLimiter, rateLimitKey(r)) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	a.writeKillSummary(ctx, w, store, ac.scope.GuildID, *ac.scope.ServerID, a.killSummaryNow())
}

// killSummaryNow is the observation instant: the server clock, UTC, cut to the whole second so the
// observedAt the client reads is exactly the instant the buckets were computed for.
func (a *App) killSummaryNow() time.Time {
	now := time.Now
	if a.killSummaryClock != nil {
		now = a.killSummaryClock
	}
	return now().UTC().Truncate(time.Second)
}

// writeKillSummary reads and answers. A failed read is an error response, never a zero summary.
func (a *App) writeKillSummary(ctx context.Context, w http.ResponseWriter, store killSummaryStore, guildID, serverID int64, observedAt time.Time) {
	counts, err := store.KillsPerHour(ctx, guildID, serverID, observedAt, killSummaryHours)
	if err == nil {
		var out killSummaryResponse
		if out, err = buildKillSummary(serverID, observedAt, counts); err == nil {
			writeSaaSJSON(w, http.StatusOK, out)
			return
		}
	}
	slog.Warn("component=saas_api", "msg", "kill summary read failed", "err", err.Error())
	writeSaaSError(w, codeInternalError, "could not load the kill summary")
}
