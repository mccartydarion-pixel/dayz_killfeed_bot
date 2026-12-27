package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/yourname/dayz-killfeed/internal/linking"
)

// The Player Hub's side of Account Link 2.0 (docs/PLAYER_API.md "Identity"). The Hub shows and
// repairs the link; linking itself has one home, the link channel in Discord, so there is never a
// second process with its own rules. Everything here is about the acting user and nobody else.

func (a *App) registerIdentityAPIRoutes() {
	if a.HTTPServer == nil {
		return
	}
	a.HTTPServer.Handle("GET /api/saas/player/identity", a.handlePlayerIdentity)
	a.HTTPServer.Handle("POST /api/saas/player/identity/sync", a.handlePlayerIdentitySync)
}

type identityLinkDTO struct {
	DiscordGuildID string  `json:"discordGuildId"`
	CommunityName  string  `json:"communityName"`
	Gamertag       string  `json:"gamertag"`
	Platform       string  `json:"platform"` // "" when it was never recorded
	Reference      string  `json:"reference"`
	Method         string  `json:"method"` // IN_GAME, STAFF, PASSPORT, or "" for a link from before ownership checks
	OwnershipShown bool    `json:"ownershipShown"`
	VerifiedAt     *string `json:"verifiedAt"`
	RoleSync       string  `json:"roleSync"`
	NicknameSync   string  `json:"nicknameSync"`
	// Guided: the community uses Account Link 2.0, so sync works here.
	Guided  bool    `json:"guided"`
	LinkURL *string `json:"linkUrl"`
}

// identityCommunityDTO is where the user stands in one community they are a member of. It is what
// the Hub's onboarding shows a player who isn't linked yet.
type identityCommunityDTO struct {
	DiscordGuildID string   `json:"discordGuildId"`
	CommunityName  string   `json:"communityName"`
	Guided         bool     `json:"guided"`
	State          string   `json:"state"` // UNLINKED, CHECKING, WITH_STAFF, LINKED
	Platforms      []string `json:"platforms"`
	LinkURL        *string  `json:"linkUrl"` // the link channel in Discord
	StepsDone      int      `json:"stepsDone"`
	Steps          int      `json:"steps"`
	ExpiresAt      *string  `json:"expiresAt"`
}

type identityResponseDTO struct {
	Links     []identityLinkDTO     `json:"links"`
	Community *identityCommunityDTO `json:"community"` // only with ?discordGuildId=
}

var snowflakeRe = regexp.MustCompile(`^[0-9]{15,20}$`)

// linkChannelURL opens a community's link channel in Discord.
func (a *App) linkChannelURL(ctx context.Context, guildRowID int64, discordGuildID string, servers []int64) *string {
	if a.ChannelRoutes == nil {
		return nil
	}
	for _, id := range servers {
		if ch, _, err := a.ChannelRoutes.Resolve(ctx, guildRowID, id, "LINK_GAMERTAG"); err == nil && ch != "" {
			u := "https://discord.com/channels/" + discordGuildID + "/" + ch
			return &u
		}
	}
	return nil
}

// isGuildMember asks Discord whether the user is in the Discord server. No answer is no.
func (a *App) isGuildMember(guildID, userID string) bool {
	if a.identityMember != nil { // tests
		return a.identityMember(guildID, userID)
	}
	if a.Discord == nil || a.Discord.Session() == nil {
		return false
	}
	m, err := a.Discord.Session().GuildMember(guildID, userID)
	return err == nil && m != nil
}

func (a *App) handlePlayerIdentity(w http.ResponseWriter, r *http.Request) {
	if !a.requireSaaSServiceAuth(w, r) {
		return
	}
	user := a.resolveActingUser(w, r)
	if user == nil {
		return
	}
	if a.Identity == nil {
		writeSaaSError(w, codeInternalError, "player identity unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), playerTimeout)
	defer cancel()
	fail := func(err error) {
		slog.Error("component=saas_api", "event", "player_identity_failed", "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not read the identity")
	}
	out := identityResponseDTO{Links: []identityLinkDTO{}}
	guilds, err := a.Identities.LinkedGuilds(ctx, user.DiscordUserID)
	if err != nil {
		fail(err)
		return
	}
	for _, id := range guilds {
		discordGuild, err := a.discordGuildIDFor(ctx, id)
		if err != nil {
			fail(err)
			return
		}
		c, err := a.Identities.Community(ctx, discordGuild)
		if err != nil {
			fail(err)
			return
		}
		l, err := a.Identities.IdentityLink(ctx, id, user.DiscordUserID)
		if err != nil {
			fail(err)
			return
		}
		if c == nil || l == nil {
			continue
		}
		var servers []int64
		for _, s := range c.Servers {
			servers = append(servers, s.ServerID)
		}
		out.Links = append(out.Links, identityLinkDTO{DiscordGuildID: discordGuild, CommunityName: c.Name, Gamertag: l.Gamertag, Platform: l.Platform, Reference: identityReference(l.PlayerID),
			Method: l.Method, OwnershipShown: l.Strong(), VerifiedAt: nullableTimeStr(l.VerifiedAt), RoleSync: l.RoleSync, NicknameSync: l.Nickname, Guided: a.identityOn(ctx, id), LinkURL: a.linkChannelURL(ctx, id, discordGuild, servers)})
	}
	if guild := r.URL.Query().Get("discordGuildId"); guild != "" {
		if !snowflakeRe.MatchString(guild) {
			writeSaaSError(w, codeInvalidRequest, "discordGuildId must be a Discord server ID")
			return
		}
		// Only for members: whether a Discord server uses Champion is not everyone's business.
		if a.isGuildMember(guild, user.DiscordUserID) {
			dto, err := a.identityCommunity(ctx, guild, user.DiscordUserID)
			if err != nil {
				fail(err)
				return
			}
			out.Community = dto
		}
	}
	writeSaaSJSON(w, http.StatusOK, out)
}

func (a *App) identityCommunity(ctx context.Context, discordGuildID, discordUserID string) (*identityCommunityDTO, error) {
	c, err := a.Identities.Community(ctx, discordGuildID)
	if err != nil || c == nil {
		return nil, err
	}
	dto := &identityCommunityDTO{DiscordGuildID: discordGuildID, CommunityName: c.Name, Guided: a.identityOn(ctx, c.GuildRowID), State: "UNLINKED", Platforms: (&identityPress{c: c}).platforms()}
	if dto.Platforms == nil {
		dto.Platforms = []string{}
	}
	var servers []int64
	for _, s := range c.Servers {
		servers = append(servers, s.ServerID)
	}
	dto.LinkURL = a.linkChannelURL(ctx, c.GuildRowID, discordGuildID, servers)
	o, err := a.Identity.Overview(ctx, c.GuildRowID, discordUserID)
	if err != nil {
		return nil, err
	}
	switch {
	case o.Challenge.Usable(time.Now()), o.Challenge.Waiting(time.Now()):
		dto.State, dto.StepsDone, dto.Steps, dto.ExpiresAt = "CHECKING", o.Challenge.StepIndex, len(o.Challenge.Steps), nullableTimeStr(&o.Challenge.ExpiresAt)
	case o.Review != nil:
		dto.State = "WITH_STAFF"
	case o.Link != nil:
		dto.State = "LINKED"
	}
	return dto, nil
}

type identitySyncRequest struct {
	DiscordGuildID string `json:"discordGuildId"`
}

// handlePlayerIdentitySync is POST /api/saas/player/identity/sync: give the acting user's Verified
// role and nickname another try in one community where they are linked.
func (a *App) handlePlayerIdentitySync(w http.ResponseWriter, r *http.Request) {
	if !a.requireSaaSServiceAuth(w, r) {
		return
	}
	user := a.resolveActingUser(w, r)
	if user == nil {
		return
	}
	body, ok := decodeJSONBody[identitySyncRequest](w, r)
	if !ok {
		return
	}
	if a.Identity == nil {
		writeSaaSError(w, codeInternalError, "player identity unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), playerTimeout)
	defer cancel()
	c, err := a.Identities.Community(ctx, body.DiscordGuildID)
	var l *linking.IdentityLink
	if err == nil && c != nil && a.identityOn(ctx, c.GuildRowID) {
		l, err = a.Identities.IdentityLink(ctx, c.GuildRowID, user.DiscordUserID)
	}
	if err != nil {
		slog.Error("component=saas_api", "event", "player_identity_sync_failed", "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not sync")
		return
	}
	if l == nil { // the same answer whether the community is unknown or the user isn't linked in it
		writeSaaSError(w, codePlayerIdentityRequired, "no linked player in that community")
		return
	}
	if err := a.Identity.Resync(ctx, c.GuildRowID, user.DiscordUserID); errors.Is(err, linking.ErrTooManyTries) {
		writeSaaSJSON(w, http.StatusTooManyRequests, apiErrorEnvelope{Error: apiError{Code: "RATE_LIMITED", Message: "synced a moment ago; wait a few minutes"}})
		return
	} else if err != nil {
		slog.Error("component=saas_api", "event", "player_identity_sync_failed", "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not sync")
		return
	}
	if l, err = a.Identities.IdentityLink(ctx, c.GuildRowID, user.DiscordUserID); err != nil || l == nil {
		writeSaaSError(w, codeInternalError, "could not read the result")
		return
	}
	writeSaaSJSON(w, http.StatusOK, map[string]any{"roleSync": l.RoleSync, "nicknameSync": l.Nickname})
}
