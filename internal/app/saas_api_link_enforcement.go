package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/yourname/dayz-killfeed/internal/permissions"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The website's "Account Linking Enforcement" section (docs/LINK_ENFORCEMENT.md).

const (
	linkEnforceDefaultReason = "Account Linking Required — Join {invite} and link your account through CHAMPIONS®."
	linkEnforcePlayersShown  = 100
	linkEnforceHistoryShown  = 100
)

type linkEnforcementSettingsDTO struct {
	Mode          string `json:"mode"`
	GraceMinutes  int    `json:"graceMinutes"`
	BanMinutes    int    `json:"banMinutes"`
	RepeatMinutes int    `json:"repeatMinutes"`
	InviteURL     string `json:"inviteUrl"`
	BanReason     string `json:"banReason"`
	NotifyBans    bool   `json:"notifyBans"`
	NotifyLifts   bool   `json:"notifyLifts"`
	// BanChecked: the owner confirmed that a ban starts and ends on this server without a restart.
	// In a request, true confirms it now; it can't be taken back.
	BanChecked bool `json:"banChecked"`
}

type linkEnforcementPlayerDTO struct {
	PlayerID       int64   `json:"playerId"`
	Name           string  `json:"name"`
	Linked         bool    `json:"linked"`
	Exempt         bool    `json:"exempt"`
	Online         bool    `json:"online"`
	Hold           string  `json:"hold"`
	CountedMinutes int64   `json:"countedMinutes"`
	LeftMinutes    int64   `json:"leftMinutes"`
	FirstSeenAt    *string `json:"firstSeenAt"`
	LastSeenAt     *string `json:"lastSeenAt"`
	BanStatus      string  `json:"banStatus"`
	BanEndsAt      *string `json:"banEndsAt"`
}

type linkEnforcementBanDTO struct {
	ID             int64   `json:"id"`
	PlayerID       int64   `json:"playerId"`
	Name           string  `json:"name"`
	Status         string  `json:"status"`
	Outcome        string  `json:"outcome"`
	Manual         bool    `json:"manual"`
	CountedMinutes int64   `json:"countedMinutes"`
	BanMinutes     int     `json:"banMinutes"`
	StillPlaying   bool    `json:"stillPlaying"`
	CreatedAt      *string `json:"createdAt"`
	AppliedAt      *string `json:"appliedAt"`
	EndsAt         *string `json:"endsAt"`
	EndedAt        *string `json:"endedAt"`
}

type linkEnforcementDTO struct {
	// Available is false while the feature is not released to this installation.
	Available bool                       `json:"available"`
	Settings  linkEnforcementSettingsDTO `json:"settings"`
	// LastLogAt is the newest complete player list counted. Without one no time is counted.
	LastLogAt *string                    `json:"lastLogAt"`
	LogFresh  bool                       `json:"logFresh"`
	Players   []linkEnforcementPlayerDTO `json:"players"`
	History   []linkEnforcementBanDTO    `json:"history"`
}

func linkTime(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

func (a *App) registerLinkEnforcementRoutes(h func(string, http.HandlerFunc), base string) {
	h("GET "+base+"/link-enforcement", a.handleGetLinkEnforcement)
	h("PUT "+base+"/link-enforcement", a.handleSetLinkEnforcement)
	h("POST "+base+"/link-enforcement/players/{playerID}/{action}", a.handleLinkEnforcementPlayer)
}

// linkEnforcementActor is the preamble of the three routes.
func (a *App) linkEnforcementActor(w http.ResponseWriter, r *http.Request, c permissions.Capability) (adminActor, *linkEnforcement, bool) {
	ac, ok := a.requireCapability(w, r, c)
	if !ok {
		return ac, nil, false
	}
	if a.LinkEnforcement == nil {
		writeSaaSError(w, codeInternalError, "account-linking enforcement unavailable")
		return ac, nil, false
	}
	if ac.scope.ServerID == nil {
		writeSaaSError(w, codeInvalidRequest, "no DayZ server selected for this installation")
		return ac, nil, false
	}
	limiter := a.saasAdminActionLimiter
	if r.Method == http.MethodGet {
		limiter = a.saasAdminReadLimiter
	}
	return ac, a.LinkEnforcement, enforceRateLimit(w, limiter, rateLimitKey(r))
}

func linkEnforcementDefaults(serverID, installationID int64) *repository.LinkEnforcementSettings {
	return &repository.LinkEnforcementSettings{ServerID: serverID, InstallationID: installationID, Mode: repository.LinkEnforceOff,
		GraceMinutes: 60, BanMinutes: 30, RepeatMinutes: 10, BanReason: linkEnforceDefaultReason, NotifyBans: true, NotifyLifts: true}
}

func (a *App) handleGetLinkEnforcement(w http.ResponseWriter, r *http.Request) {
	ac, l, ok := a.linkEnforcementActor(w, r, permissions.CapBanlistManage)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	l.writeState(ctx, w, ac, strings.TrimSpace(r.URL.Query().Get("search")))
}

func (l *linkEnforcement) writeState(ctx context.Context, w http.ResponseWriter, ac adminActor, search string) {
	serverID := *ac.scope.ServerID
	s, err := l.store.Settings(ctx, serverID)
	if err == nil && s == nil {
		s = linkEnforcementDefaults(serverID, ac.scope.InstallationID)
	}
	var players []repository.LinkPlayer
	var bans []repository.LinkBan
	if err == nil {
		players, err = l.store.Players(ctx, serverID, search, l.now(), linkEnforcePlayersShown)
	}
	if err == nil {
		bans, err = l.store.History(ctx, serverID, linkEnforceHistoryShown)
	}
	if err != nil {
		slog.Warn("component=link_enforcement", "event", "state_read_failed", "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not load account-linking enforcement")
		return
	}
	out := linkEnforcementDTO{Available: l.allowed(ac.scope.InstallationID), LastLogAt: linkTime(s.LastEvidenceAt),
		LogFresh: s.LastEvidenceAt != nil && l.now().Sub(*s.LastEvidenceAt) <= repository.LinkEvidenceFresh,
		Settings: linkEnforcementSettingsDTO{Mode: s.Mode, GraceMinutes: s.GraceMinutes, BanMinutes: s.BanMinutes, RepeatMinutes: s.RepeatMinutes,
			InviteURL: s.InviteURL, BanReason: s.BanReason, NotifyBans: s.NotifyBans, NotifyLifts: s.NotifyLifts, BanChecked: s.BanCheckAt != nil},
		Players: []linkEnforcementPlayerDTO{}, History: []linkEnforcementBanDTO{}}
	for _, p := range players {
		out.Players = append(out.Players, linkEnforcementPlayerDTO{PlayerID: p.PlayerID, Name: p.Name, Linked: p.Linked, Exempt: p.Exempt, Online: p.Online, Hold: p.Hold,
			CountedMinutes: p.CountedSeconds / 60, LeftMinutes: max(0, (p.DueSeconds-p.CountedSeconds+59)/60), FirstSeenAt: linkTime(p.FirstSeenAt), LastSeenAt: linkTime(&p.LastEvidenceAt),
			BanStatus: p.BanStatus, BanEndsAt: linkTime(p.BanExpiresAt)})
	}
	for _, b := range bans {
		out.History = append(out.History, linkEnforcementBanDTO{ID: b.ID, PlayerID: b.PlayerID, Name: b.PlayerName, Status: b.Status, Outcome: b.Outcome, Manual: b.Manual,
			CountedMinutes: b.CountedSeconds / 60, BanMinutes: b.BanMinutes, StillPlaying: b.SeenPlayingAt != nil, CreatedAt: linkTime(&b.CreatedAt), AppliedAt: linkTime(b.AppliedAt), EndsAt: linkTime(b.ExpiresAt), EndedAt: linkTime(b.EndedAt)})
	}
	writeSaaSJSON(w, http.StatusOK, out)
}

// linkInvite cleans a Discord invite; "" when it is not one.
func linkInvite(raw string) string {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || len(raw) > 120 {
		return ""
	}
	code := ""
	switch strings.ToLower(u.Host) {
	case "discord.gg", "www.discord.gg":
		code = strings.Trim(u.Path, "/")
	case "discord.com", "www.discord.com":
		if rest, ok := strings.CutPrefix(u.Path, "/invite/"); ok {
			code = strings.Trim(rest, "/")
		}
	}
	if code == "" || strings.Trim(code, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_") != "" {
		return ""
	}
	return "https://discord.gg/" + code
}

func (a *App) handleSetLinkEnforcement(w http.ResponseWriter, r *http.Request) {
	ac, l, ok := a.linkEnforcementActor(w, r, permissions.CapServerSettingsManage)
	if !ok {
		return
	}
	req, ok := decodeJSONBody[linkEnforcementSettingsDTO](w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	before, err := l.store.Settings(ctx, *ac.scope.ServerID)
	if err != nil {
		slog.Warn("component=link_enforcement", "event", "settings_read_failed", "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not load account-linking enforcement")
		return
	}
	next := repository.LinkEnforcementSettings{ServerID: *ac.scope.ServerID, InstallationID: ac.scope.InstallationID, Mode: req.Mode, GraceMinutes: req.GraceMinutes, BanMinutes: req.BanMinutes,
		RepeatMinutes: req.RepeatMinutes, BanReason: strings.Join(strings.Fields(req.BanReason), " "), NotifyBans: req.NotifyBans, NotifyLifts: req.NotifyLifts}
	if strings.TrimSpace(req.InviteURL) != "" {
		if next.InviteURL = linkInvite(req.InviteURL); next.InviteURL == "" {
			writeSaaSError(w, codeInvalidRequest, "enter a Discord invite such as https://discord.gg/yourserver")
			return
		}
	}
	if next.BanReason == "" {
		next.BanReason = linkEnforceDefaultReason
	}
	next.BanReason = strings.ReplaceAll(next.BanReason, "{invite}", strings.TrimPrefix(next.InviteURL, "https://"))
	in := func(v, lo, hi int) bool { return v >= lo && v <= hi }
	running := next.Mode != repository.LinkEnforceOff
	switch {
	case next.Mode != repository.LinkEnforceOff && next.Mode != repository.LinkEnforceWatch && next.Mode != repository.LinkEnforceEnforce:
		writeSaaSError(w, codeInvalidRequest, "unknown mode")
		return
	case !in(next.GraceMinutes, 10, 1440):
		writeSaaSError(w, codeInvalidRequest, "the gameplay time must be between 10 minutes and 24 hours")
		return
	case !in(next.BanMinutes, 5, 1440):
		writeSaaSError(w, codeInvalidRequest, "the ban must be between 5 minutes and 24 hours")
		return
	case !in(next.RepeatMinutes, 5, 1440):
		writeSaaSError(w, codeInvalidRequest, "the time until the next ban must be between 5 minutes and 24 hours")
		return
	case len([]rune(next.BanReason)) > 200:
		writeSaaSError(w, codeInvalidRequest, "the reason can have up to 200 characters")
		return
	case running && !l.allowed(ac.scope.InstallationID):
		writeSaaSError(w, codeInvalidRequest, "account-linking enforcement is not released for this server yet")
		return
	case running && next.InviteURL == "":
		writeSaaSError(w, codeInvalidRequest, "add your Discord invite first, so players know where to link")
		return
	case next.Mode == repository.LinkEnforceEnforce && !req.BanChecked && (before == nil || before.BanCheckAt == nil):
		writeSaaSError(w, codeInvalidRequest, "test a ban on your server first and confirm the result: bans must start and end without a restart")
		return
	}
	checkedBy := ""
	if req.BanChecked {
		checkedBy = ac.user.DiscordUserID
	}
	if err := l.store.SaveSettings(ctx, next, checkedBy); err != nil {
		slog.Warn("component=link_enforcement", "event", "settings_write_failed", "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not save account-linking enforcement")
		return
	}
	a.recordAudit(ctx, ac, "LINK_ENFORCEMENT_SETTINGS", next.Mode, "", "success", before, req)
	l.refresh(ctx)
	l.writeState(ctx, w, ac, "")
}

func (a *App) handleLinkEnforcementPlayer(w http.ResponseWriter, r *http.Request) {
	ac, l, ok := a.linkEnforcementActor(w, r, permissions.CapBanlistManage)
	if !ok {
		return
	}
	playerID, ok := pathInt64(w, r, "playerID")
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	serverID, action := *ac.scope.ServerID, r.PathValue("action")
	found, err := true, error(nil)
	switch action {
	case "ban":
		if !l.allowed(ac.scope.InstallationID) {
			err = repository.ErrLinkNotEnforcing
			break
		}
		err = l.store.StartManual(ctx, ac.scope.GuildID, serverID, playerID, ac.user.DiscordUserID, l.now())
	case "lift":
		if found, err = l.store.RequestLift(ctx, serverID, playerID, l.now()); err == nil && !found {
			writeSaaSError(w, codeInvalidRequest, "this player has no temporary ban")
			return
		}
	case "exempt", "unexempt":
		found, err = l.store.SetExempt(ctx, serverID, playerID, action == "exempt")
	case "reset":
		found, err = l.store.ResetTime(ctx, serverID, playerID)
	default:
		writeSaaSError(w, codeInvalidRequest, "unknown action")
		return
	}
	message := map[error]string{
		repository.ErrLinkNotEnforcing:   "turn on enforcement first",
		repository.ErrLinkPlayerLinked:   "this player is linked",
		repository.ErrLinkPlayerExempt:   "this player is exempt",
		repository.ErrLinkBanOpen:        "this player already has a temporary ban",
		repository.ErrLinkPlayerOnReview: "this player is being linked right now: answer their link request first",
	}
	switch {
	case !found || errors.Is(err, repository.ErrLinkPlayerUnknown):
		writeSaaSError(w, codeNotFound, "player not found on this server")
		return
	case err != nil && message[err] != "":
		writeSaaSError(w, codeInvalidRequest, message[err])
		return
	case err != nil:
		slog.Warn("component=link_enforcement", "event", "action_failed", "action", action, "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not do that")
		return
	}
	a.recordAudit(ctx, ac, "LINK_ENFORCEMENT_"+strings.ToUpper(action), r.PathValue("playerID"), "", "success", nil, nil)
	l.writeState(ctx, w, ac, "")
}
