package app

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/yourname/dayz-killfeed/internal/featureflags"
	"github.com/yourname/dayz-killfeed/internal/permissions"
	"github.com/yourname/dayz-killfeed/internal/playercard"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/ranked"
	"github.com/yourname/dayz-killfeed/internal/rankroles"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The dashboard's rank role settings (docs/RANK_ROLES.md). Reading needs EVENTS_VIEW, changing
// EVENTS_MANAGE, like the ranked bonuses beside it.

const (
	rankRoleErrorsShown  = 50
	rankRolePreviewShown = 25
)

func (a *App) registerRankRoleRoutes(adminBase string) {
	h := a.HTTPServer.Handle
	h("GET "+adminBase+"/ranked/roles", a.handleRankRoles)
	h("PUT "+adminBase+"/ranked/roles", a.handleSaveRankRoles)
	h("GET "+adminBase+"/ranked/roles/preview", a.handlePreviewRankRoles)
	h("POST "+adminBase+"/ranked/roles/publish", a.handlePublishRankRoles)
	h("PUT "+adminBase+"/ranked/roles/icon", a.handleRankRoleIcon)
	h("POST "+adminBase+"/ranked/roles/resync", a.handleResyncRankRoles)
}

func rankTierColor(t ranked.Tier) int { return playercard.TierGlow(t) }

func pngDataURI(png []byte) string {
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
}

type rankRoleTierDTO struct {
	Tier         string `json:"tier"`
	Name         string `json:"name"`
	RoleID       string `json:"roleId"`
	Color        *int   `json:"color"` // null: the tier's own
	DefaultColor int    `json:"defaultColor"`
	Icon         string `json:"icon"`
	CustomIcon   string `json:"customIcon,omitempty"` // data URI of the uploaded picture
	// Problem is why Champion can't give this role now; "" when it can.
	Problem string `json:"problem"`
}

type rankRoleOption struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Color int    `json:"color"`
}

type rankRoleErrorDTO struct {
	Player  string     `json:"player"`
	Message string     `json:"message"`
	RetryAt *time.Time `json:"retryAt"`
}

type rankRoleView struct {
	Available bool `json:"available"` // the feature flag
	Enabled   bool `json:"enabled"`
	// OtherServer: another game server of this Discord server supplies the ranks.
	OtherServer string             `json:"otherServer"`
	Season      bool               `json:"season"`
	Tiers       []rankRoleTierDTO  `json:"tiers"`
	Roles       []rankRoleOption   `json:"roles"` // what an owner can choose from
	Icons       bool               `json:"icons"`
	Discord     bool               `json:"discord"` // Discord answered
	Synced      int                `json:"synced"`
	Unranked    int                `json:"unranked"`
	Waiting     int                `json:"waiting"`
	Pending     int                `json:"pending"`
	Failed      int                `json:"failed"`
	Strays      int                `json:"strays"`
	ComparedAt  *time.Time         `json:"comparedAt"`
	Errors      []rankRoleErrorDTO `json:"errors"`
}

// rankRoleAdmin is the common start of every handler: who, which server, and its settings.
func (a *App) rankRoleAdmin(w http.ResponseWriter, r *http.Request, capability permissions.Capability, write bool) (ac adminActor, serverID int64, s rankroles.Settings, ok bool) {
	if ac, serverID, ok = a.rpBoostAdmin(w, r, capability, write); !ok {
		return ac, 0, s, false
	}
	if a.RankRoles == nil {
		writeSaaSError(w, codeInternalError, "rank roles are unavailable")
		return ac, 0, s, false
	}
	s, err := a.RankRoles.Settings(r.Context(), ac.scope.GuildID)
	if err != nil {
		slog.Warn("component=rank_roles", "event", "settings_failed", "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not load the rank roles")
		return ac, 0, s, false
	}
	if write && !a.guildFlagOn(r.Context(), ac.scope.GuildID, featureflags.RankRoles) {
		writeSaaSError(w, codeForbidden, "rank roles are not available for this Discord server yet")
		return ac, 0, s, false
	}
	// Another server of the same Discord server may read these settings, but not change what it does
	// not own while they are in use.
	if write && s.Enabled && s.ServerID != serverID {
		writeSaaSError(w, codeConflict, "another DayZ server supplies this Discord server's rank roles; switch rank roles off there first")
		return ac, 0, s, false
	}
	return ac, serverID, s, true
}

func (a *App) handleRankRoles(w http.ResponseWriter, r *http.Request) {
	ac, serverID, s, ok := a.rankRoleAdmin(w, r, permissions.CapEventsView, false)
	if !ok {
		return
	}
	a.writeRankRoles(w, r, ac, serverID, s)
}

func (a *App) writeRankRoles(w http.ResponseWriter, r *http.Request, ac adminActor, serverID int64, s rankroles.Settings) {
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	v := rankRoleView{Available: a.guildFlagOn(ctx, s.GuildRowID, featureflags.RankRoles), Enabled: s.Enabled, Tiers: []rankRoleTierDTO{}, Roles: []rankRoleOption{}, Errors: []rankRoleErrorDTO{}, Strays: s.Strays, ComparedAt: s.SweptAt}
	if s.Enabled && s.ServerID != serverID {
		v.Enabled, v.OtherServer = false, orUnknownServer(a.serverName(s.ServerID))
	}
	fail := func(what string, err error) {
		slog.Warn("component=rank_roles", "event", what, "guild_id", s.GuildRowID, "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not load the rank roles")
	}
	season, err := a.Ranked.ActiveServerSeason(ctx, ac.scope.GuildID, serverID)
	if err != nil {
		fail("season_failed", err)
		return
	}
	v.Season = season != nil
	custom, err := a.RankRoles.CustomIcons(ctx, s.GuildRowID)
	if err != nil {
		fail("icons_failed", err)
		return
	}
	var pass *rankPass
	if a.rankRoles.api != nil {
		if pass, err = a.newRankRolePass(ctx, s); err != nil {
			slog.Warn("component=rank_roles", "event", "discord_failed", "guild_id", s.GuildRowID, "err", err.Error())
		} else if g, err := a.rankRoles.api.Guild(s.DiscordGuildID); err == nil {
			v.Discord, v.Icons = true, rankIconsAllowed(g)
		}
	}
	for _, tier := range rankroles.Tiers {
		t := s.Roles[tier]
		d := rankRoleTierDTO{Tier: string(tier), Name: repository.TierName(tier), RoleID: t.RoleID, Color: t.Color, DefaultColor: rankTierColor(tier), Icon: t.Icon}
		if d.Icon == "" {
			d.Icon = rankroles.IconDefault
		}
		if png := custom[tier]; len(png) > 0 {
			d.CustomIcon = pngDataURI(png)
		}
		if t.RoleID != "" && pass != nil {
			d.Problem = pass.refusal(t.RoleID)
		}
		v.Tiers = append(v.Tiers, d)
	}
	if pass != nil {
		for _, role := range pass.roles {
			if role != nil && pass.refusal(role.ID) == "" {
				v.Roles = append(v.Roles, rankRoleOption{role.ID, role.Name, role.Color})
			}
		}
		slices.SortFunc(v.Roles, func(x, y rankRoleOption) int {
			return strings.Compare(strings.ToLower(x.Name), strings.ToLower(y.Name))
		})
	}
	if v.Enabled {
		members, err := a.RankRoles.Members(ctx, s, "")
		if err != nil {
			fail("members_failed", err)
			return
		}
		for _, m := range members {
			switch {
			case m.LastError != "":
				v.Failed++
				if len(v.Errors) < rankRoleErrorsShown {
					name := presentation.SafeName(m.Name, 40)
					if m.Name == "" {
						name = "A member who is no longer linked"
					}
					v.Errors = append(v.Errors, rankRoleErrorDTO{name, m.LastError, m.RetryAt})
				}
			case m.Waiting:
				v.Waiting++
			case m.GivenRoleID != m.Want(s) || (m.Known && m.CheckedAt == nil):
				v.Pending++
			case m.Tier == ranked.Unranked:
				v.Unranked++
			default:
				v.Synced++
			}
		}
	}
	writeSaaSJSON(w, http.StatusOK, v)
}

func orUnknownServer(name string) string {
	if strings.TrimSpace(name) == "" {
		return "another server"
	}
	return name
}

type saveRankRolesRequest struct {
	Enabled bool `json:"enabled"`
	Tiers   []struct {
		Tier   string `json:"tier"`
		RoleID string `json:"roleId"`
		Color  *int   `json:"color"`
		Icon   string `json:"icon"`
	} `json:"tiers"`
}

func (a *App) handleSaveRankRoles(w http.ResponseWriter, r *http.Request) {
	ac, serverID, before, ok := a.rankRoleAdmin(w, r, permissions.CapEventsManage, true)
	if !ok {
		return
	}
	req, ok := decodeJSONBody[saveRankRolesRequest](w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	next := before
	next.ServerID, next.Enabled = serverID, req.Enabled
	next.Roles = map[ranked.Tier]rankroles.TierRole{}
	used := map[string]bool{}
	for _, t := range req.Tiers {
		tier := ranked.Tier(t.Tier)
		_, twice := next.Roles[tier]
		bad := !slices.Contains(rankroles.Tiers, tier) || twice || (t.Color != nil && (*t.Color < 1 || *t.Color > 0xFFFFFF)) ||
			!slices.Contains([]string{rankroles.IconDefault, rankroles.IconCustom, rankroles.IconNone}, t.Icon)
		if bad {
			writeSaaSError(w, codeInvalidRequest, "each rank needs one role, a colour and an icon choice")
			return
		}
		if t.RoleID != "" && used[t.RoleID] {
			writeSaaSError(w, codeValidationError, "each rank needs a role of its own")
			return
		}
		if t.Icon == rankroles.IconCustom && !before.Roles[tier].HasCustomIcon {
			writeSaaSError(w, codeValidationError, "upload an icon for "+repository.TierName(tier)+" first")
			return
		}
		used[t.RoleID] = true
		next.Roles[tier] = rankroles.TierRole{Tier: tier, RoleID: t.RoleID, Color: t.Color, Icon: t.Icon}
	}
	if len(next.Roles) != len(rankroles.Tiers) {
		writeSaaSError(w, codeInvalidRequest, "all seven ranks are needed")
		return
	}
	if next.Enabled && !next.Complete() {
		writeSaaSError(w, codeValidationError, "choose or create a role for all seven ranks before switching rank roles on")
		return
	}
	// Switching off must always work, so roles are only checked when they are new or about to be used.
	if next.Enabled || slices.ContainsFunc(rankroles.Tiers, func(t ranked.Tier) bool { return next.RoleFor(t) != "" && next.RoleFor(t) != before.RoleFor(t) }) {
		if a.rankRoles.api == nil {
			writeSaaSError(w, codeDiscordUnavailable, "Discord is not connected, so nothing was changed")
			return
		}
		pass, err := a.newRankRolePass(ctx, next)
		if err != nil {
			writeSaaSError(w, codeDiscordUnavailable, "Discord didn't answer, so nothing was changed")
			return
		}
		for _, tier := range rankroles.Tiers {
			id := next.RoleFor(tier)
			if id == "" || (!next.Enabled && id == before.RoleFor(tier)) {
				continue
			}
			if why := pass.refusal(id); why != "" {
				writeSaaSError(w, codeValidationError, repository.TierName(tier)+": "+why)
				return
			}
			if why, err := a.rankRoleInUse(ctx, ac.scope, id); err != nil {
				writeSaaSError(w, codeInternalError, "could not check the role")
				return
			} else if why != "" {
				writeSaaSError(w, codeValidationError, repository.TierName(tier)+": "+why)
				return
			}
		}
	}
	if err := a.RankRoles.Save(ctx, next, ac.user.DiscordUserID); err != nil {
		slog.Warn("component=rank_roles", "event", "save_failed", "guild_id", next.GuildRowID, "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not save the rank roles")
		return
	}
	a.recordAudit(ctx, ac, "RANK_ROLES_SAVE", fmt.Sprintf("server:%d", serverID), "", "success", rankRoleAudit(before), rankRoleAudit(next))
	a.rankRoles.sweepNow(next.GuildRowID)
	a.replyRankRoles(w, r, ac, serverID)
}

// rankRoleInUse is why a role already has another job in Champion, or "": staff access or a
// supporter tier would come and go with a rank.
func (a *App) rankRoleInUse(ctx context.Context, scope repository.AdminScope, roleID string) (string, error) {
	if a.Permissions != nil {
		levels, err := a.Permissions.LevelsForRoles(ctx, scope.InstallationID, []string{roleID})
		if err != nil {
			return "", err
		}
		if len(levels) > 0 {
			return "that role gives Champion staff access on the Staff page", nil
		}
	}
	if faction, err := a.RankRoles.FactionRole(ctx, scope.GuildID, roleID); err != nil {
		return "", err
	} else if faction {
		return "that role belongs to a faction", nil
	}
	if a.VIP != nil {
		tiers, err := a.VIP.ListTiers(ctx, scope.GuildID)
		if err != nil {
			return "", err
		}
		for _, t := range tiers {
			if t.DiscordRoleID == roleID {
				return "that role belongs to a supporter tier", nil
			}
		}
	}
	return "", nil
}

func rankRoleAudit(s rankroles.Settings) map[string]any {
	roles := map[string]string{}
	for _, t := range rankroles.Tiers {
		roles[string(t)] = s.RoleFor(t)
	}
	return map[string]any{"enabled": s.Enabled, "serverId": s.ServerID, "roles": roles}
}

func (a *App) replyRankRoles(w http.ResponseWriter, r *http.Request, ac adminActor, serverID int64) {
	s, err := a.RankRoles.Settings(r.Context(), ac.scope.GuildID)
	if err != nil {
		writeSaaSError(w, codeInternalError, "saved, but the rank roles could not be read back")
		return
	}
	a.writeRankRoles(w, r, ac, serverID, s)
}

func (a *App) handlePublishRankRoles(w http.ResponseWriter, r *http.Request) {
	ac, serverID, s, ok := a.rankRoleAdmin(w, r, permissions.CapEventsManage, true)
	if !ok {
		return
	}
	req, ok := decodeJSONBody[struct {
		Create bool `json:"create"`
		Look   bool `json:"look"`
	}](w, r)
	if !ok {
		return
	}
	if !req.Create && !req.Look {
		writeSaaSError(w, codeInvalidRequest, "nothing to do")
		return
	}
	if a.rankRoles.api == nil {
		writeSaaSError(w, codeDiscordUnavailable, "Discord is not connected, so nothing was changed")
		return
	}
	if s.ServerID == 0 { // the first thing an owner does here may be making the roles
		s.ServerID = serverID
		if err := a.RankRoles.Save(r.Context(), s, ac.user.DiscordUserID); err != nil {
			writeSaaSError(w, codeInternalError, "could not save the rank roles")
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Minute)
	defer cancel()
	done, err := a.publishRankRoles(ctx, s.GuildRowID, req.Create, req.Look)
	if err != nil {
		slog.Warn("component=rank_roles", "event", "publish_failed", "guild_id", s.GuildRowID, "err", err.Error())
		writeSaaSError(w, codeDiscordUnavailable, "Discord didn't finish this. Roles already made are kept; try again in a moment")
		return
	}
	a.recordAudit(ctx, ac, "RANK_ROLES_PUBLISH", fmt.Sprintf("server:%d", serverID), "", "success", nil, done)
	a.rankRoles.ask(s.GuildRowID)
	writeSaaSJSON(w, http.StatusOK, done)
}

func (a *App) handleRankRoleIcon(w http.ResponseWriter, r *http.Request) {
	ac, serverID, s, ok := a.rankRoleAdmin(w, r, permissions.CapEventsManage, true)
	if !ok {
		return
	}
	req, ok := decodeJSONBody[struct {
		Tier  string `json:"tier"`
		Image []byte `json:"image"` // base64
	}](w, r)
	if !ok {
		return
	}
	tier := ranked.Tier(req.Tier)
	if !slices.Contains(rankroles.Tiers, tier) {
		writeSaaSError(w, codeInvalidRequest, "choose one of the seven ranks")
		return
	}
	png, err := rankroles.UploadedIcon(req.Image)
	if errors.Is(err, rankroles.ErrIcon) {
		writeSaaSError(w, codeValidationError, err.Error())
		return
	}
	if err == nil {
		err = a.RankRoles.SaveIcon(r.Context(), s.GuildRowID, tier, png)
	}
	if err != nil {
		slog.Warn("component=rank_roles", "event", "icon_failed", "guild_id", s.GuildRowID, "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not save the icon")
		return
	}
	a.recordAudit(r.Context(), ac, "RANK_ROLES_ICON", fmt.Sprintf("server:%d", serverID), string(tier), "success", nil, map[string]any{"bytes": len(png)})
	a.replyRankRoles(w, r, ac, serverID)
}

func (a *App) handleResyncRankRoles(w http.ResponseWriter, r *http.Request) {
	ac, serverID, s, ok := a.rankRoleAdmin(w, r, permissions.CapEventsManage, true)
	if !ok {
		return
	}
	if !s.Enabled {
		writeSaaSError(w, codeInvalidRequest, "switch rank roles on first")
		return
	}
	if err := a.RankRoles.Recheck(r.Context(), s.GuildRowID, ""); err != nil {
		writeSaaSError(w, codeInternalError, "could not start the resync")
		return
	}
	a.rankRoles.sweepNow(s.GuildRowID)
	a.recordAudit(r.Context(), ac, "RANK_ROLES_RESYNC", fmt.Sprintf("server:%d", serverID), "", "success", nil, nil)
	a.replyRankRoles(w, r, ac, serverID)
}

type rankRolePreviewRow struct {
	Player string   `json:"player"`
	Rank   string   `json:"rank"`
	Gets   string   `json:"gets"`
	Loses  []string `json:"loses"`
}

// handlePreviewRankRoles says what switching on would do, for the roles that are saved. It changes nothing.
func (a *App) handlePreviewRankRoles(w http.ResponseWriter, r *http.Request) {
	_, serverID, s, ok := a.rankRoleAdmin(w, r, permissions.CapEventsManage, false)
	if !ok {
		return
	}
	if a.rankRoles.api == nil {
		writeSaaSError(w, codeDiscordUnavailable, "Discord is not connected")
		return
	}
	if !s.Enabled {
		s.ServerID = serverID
	}
	names := map[string]string{}
	for _, t := range rankroles.Tiers {
		if id := s.RoleFor(t); id != "" {
			names[id] = repository.TierName(t)
		}
	}
	name := func(id string) string {
		if n := names[id]; n != "" {
			return n
		}
		return "Earlier rank role"
	}
	out := struct {
		Changes []rankRolePreviewRow `json:"changes"`
		Total   int                  `json:"total"`
		Right   int                  `json:"right"`
		Waiting int                  `json:"waiting"`
		Strays  int                  `json:"strays"`
	}{Changes: []rankRolePreviewRow{}}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	err := a.rankRoleList(ctx, s, func(l rankRoleListed) error {
		if l.waiting {
			out.Waiting++
		}
		switch {
		case !l.known && !l.change.Empty():
			out.Strays++
		case !l.known:
		case l.change.Empty():
			out.Right++
		default:
			out.Total++
			if len(out.Changes) < rankRolePreviewShown {
				row := rankRolePreviewRow{Player: presentation.SafeName(l.member.Name, 40), Rank: repository.TierName(l.member.Tier), Loses: []string{}}
				if l.change.Add != "" {
					row.Gets = name(l.change.Add)
				}
				for _, id := range l.change.Remove {
					row.Loses = append(row.Loses, name(id))
				}
				out.Changes = append(out.Changes, row)
			}
		}
		return nil
	})
	if err != nil {
		slog.Warn("component=rank_roles", "event", "preview_failed", "guild_id", s.GuildRowID, "err", err.Error())
		writeSaaSError(w, codeDiscordUnavailable, "Discord didn't give Champion the member list. It needs the Server Members intent in the bot's Discord settings")
		return
	}
	writeSaaSJSON(w, http.StatusOK, out)
}
