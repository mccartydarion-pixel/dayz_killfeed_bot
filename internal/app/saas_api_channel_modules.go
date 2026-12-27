package app

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/channelmodules"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/factionstats"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The dashboard side of the official channels (docs/CHANNEL_MODULES.md):
//
//	GET  …/channels/modules                 every channel with its status, and the settings
//	POST …/channels/modules/setup           switch types on, then find or create their channels
//	POST …/channels/modules/repair          repair switched-on types (all, or those listed)
//	PUT  …/channels/modules/settings        faction and economy settings
//	PUT  …/channels/modules/{type}          switch one on or off, or choose its channel
//	POST …/channels/modules/{type}/refresh  write its panel again
//	GET  …/channels/modules/{type}/preview  what its panel looks like now
//
// Reading needs membership of the organization; every change needs OWNER or ADMIN.

// Status of one channel.
const (
	moduleStatusOperational   = "OPERATIONAL"             // the panel is up and was confirmed in Discord
	moduleStatusConnected     = "CONNECTED"               // the channel and panel are there; not confirmed since the bot started
	moduleStatusMissing       = "MISSING_CHANNEL"         // the chosen channel no longer exists, or can't hold a panel
	moduleStatusPermissions   = "MISSING_PERMISSIONS"     // Champion can't post there
	moduleStatusPanelMissing  = "PANEL_MISSING"           // no panel yet, or its last write was refused
	moduleStatusOff           = "FEATURE_DISABLED"        // switched off
	moduleStatusPlan          = "SUBSCRIPTION_RESTRICTED" // the plan doesn't include it
	moduleStatusConfiguration = "CONFIGURATION_REQUIRED"  // no channel chosen, or a setting is missing
	moduleStatusUnknown       = "UNKNOWN"                 // Discord didn't answer
)

type ModuleChannelDTO struct {
	Type        string `json:"type"`
	Label       string `json:"label"`
	Summary     string `json:"summary"`
	DefaultName string `json:"defaultName"`
	Enabled     bool   `json:"enabled"`
	Available   bool   `json:"available"` // the plan includes it
	Status      string `json:"status"`
	Detail      string `json:"detail,omitempty"`
	ChannelID   string `json:"channelId,omitempty"`
	ChannelName string `json:"channelName,omitempty"`
	// PanelOutdated: the panel was published by an older version of Champion and will be replaced.
	PanelOutdated bool       `json:"panelOutdated,omitempty"`
	VerifiedAt    *time.Time `json:"verifiedAt,omitempty"`
}

type ModuleSectionDTO struct {
	Module   string             `json:"module"`
	Label    string             `json:"label"`
	Category string             `json:"category"`
	Channels []ModuleChannelDTO `json:"channels"`
}

type ModuleSettingsDTO struct {
	Factions repository.FactionChannelSettings `json:"factions"`
	// Economy applies to every DayZ server of the Discord server: they share one balance.
	Economy        repository.GuildEconomySettings `json:"economy"`
	RankingMetrics []string                        `json:"rankingMetrics"`
}

type ModulesResponse struct {
	Sections []ModuleSectionDTO `json:"sections"`
	Settings ModuleSettingsDTO  `json:"settings"`
	// Results is what a setup or repair did, by channel.
	Results []ModuleChannelResult `json:"results,omitempty"`
}

type modulesRequest struct {
	Types []string `json:"types"`
}

type moduleUpdateRequest struct {
	Enabled   *bool   `json:"enabled"`
	ChannelID *string `json:"channelId"`
}

type moduleSettingsRequest struct {
	Factions *repository.FactionChannelSettings `json:"factions"`
	// Economy replaces the settings it names and leaves the others as they are.
	Economy json.RawMessage `json:"economy"`
}

func (a *App) modulesReady(w http.ResponseWriter) bool {
	if a.ChannelModules == nil || a.FactionHub == nil || a.EconomyChannels == nil || a.Upgrades == nil {
		writeSaaSError(w, codeInternalError, "official channels are unavailable")
		return false
	}
	return true
}

// moduleAccount is the installation's stored ids. ServerID is 0 before a DayZ server is chosen.
type moduleAccount struct {
	org, inst, guildRowID, serverID int64
	guildID                         string
}

func (a *App) moduleAccount(ctx context.Context, w http.ResponseWriter, org, inst int64) (moduleAccount, bool) {
	loaded, guildID, code, msg := a.loadInstallationGuildSnowflake(ctx, org, inst)
	if code != "" {
		writeSaaSError(w, code, msg)
		return moduleAccount{}, false
	}
	out := moduleAccount{org: org, inst: inst, guildRowID: loaded.guildRowID, guildID: guildID}
	if loaded.GameServerID != nil {
		out.serverID = *loaded.GameServerID
	}
	return out, true
}

// modulesOverview builds the response of a read and of every change.
func (a *App) modulesOverview(ctx context.Context, acc moduleAccount) (ModulesResponse, error) {
	var out ModulesResponse
	on, err := a.ChannelModules.List(ctx, acc.org, acc.inst)
	if err != nil {
		return out, err
	}
	allowed, err := a.moduleAllowed(ctx, acc.org)
	if err != nil {
		return out, err
	}
	routes, err := a.SaaSChannelRoutes.ListForInstallation(ctx, acc.org, acc.inst)
	if err != nil {
		return out, err
	}
	stored := map[string]string{}
	for _, r := range routes {
		stored[r.RouteKey] = r.ChannelID
	}
	panels, err := a.ChannelModules.Panels(ctx, acc.guildRowID)
	if err != nil {
		return out, err
	}
	if out.Settings.Factions, err = a.FactionHub.ChannelSettings(ctx, acc.inst); err != nil {
		return out, err
	}
	if out.Settings.Economy, err = a.EconomyChannels.Settings(ctx, acc.guildRowID); err != nil {
		return out, err
	}
	for _, m := range factionstats.LeaderboardMetrics {
		out.Settings.RankingMetrics = append(out.Settings.RankingMetrics, string(m))
	}
	dailySet := true
	if acc.serverID != 0 {
		set, err := a.Upgrades.Settings(ctx, acc.serverID)
		if err != nil {
			return out, err
		}
		dailySet = set.DailyLoginCredits > 0
	}
	channels := map[string]discord.RawGuildChannel{}
	list, listErr := a.saasDiscordVerifier.ListAllGuildChannels(acc.guildID)
	for _, ch := range list {
		channels[ch.ID] = ch
	}
	verified, faulted := a.moduleBoards.state(acc.guildRowID)

	var flat []ModuleChannelDTO
	for _, t := range channelmodules.Types {
		c := ModuleChannelDTO{Type: t.Key, Label: t.Label, Summary: t.Summary, DefaultName: t.Name, Enabled: on[t.Key].Enabled, Available: allowed(t), ChannelID: stored[t.RouteKey]}
		ch, exists := channels[c.ChannelID]
		c.ChannelName = ch.Name
		key := modulePanelKey(t, acc.serverID) + "|" + c.ChannelID
		_, hasPanel := panels[key]
		switch {
		case !c.Available:
			c.Status, c.Detail = moduleStatusPlan, "Your plan doesn't include this channel."
		case !c.Enabled:
			c.Status = moduleStatusOff
		case acc.serverID == 0:
			c.Status, c.Detail = moduleStatusConfiguration, "Connect a DayZ server first."
		case c.ChannelID == "":
			c.Status, c.Detail = moduleStatusConfiguration, "No channel is chosen yet."
		case listErr != nil:
			c.Status, c.Detail = moduleStatusUnknown, "Discord didn't answer, so this couldn't be checked."
		case !exists:
			c.Status, c.Detail = moduleStatusMissing, "The channel was deleted in Discord. Repair creates it again."
		case !panelCapable(ch):
			c.Status, c.Detail = moduleStatusMissing, "The chosen channel can't hold messages like these. Choose a text channel."
		case faulted[key] || !hasPanel:
			c.Status, c.Detail = moduleStatusPanelMissing, "The panel isn't up yet. Refresh it, or repair the channel."
		case t.Key == channelmodules.DailyRewards && !dailySet:
			c.Status, c.Detail = moduleStatusConfiguration, "The daily reward is 0. Set an amount under Server upgrades."
		default:
			c.Status = moduleStatusConnected
			if at, ok := verified[key]; ok {
				c.Status, c.VerifiedAt = moduleStatusOperational, &at
			}
			c.PanelOutdated = on[t.Key].PanelVersion != t.PanelVersion
		}
		flat = append(flat, c)
	}
	// Permissions, a few channels at a time, for the ones that otherwise look right.
	forEachLimited(len(flat), func(i int) {
		c := &flat[i]
		switch c.Status {
		case moduleStatusOperational, moduleStatusConnected, moduleStatusPanelMissing:
		default:
			return
		}
		v := a.saasDiscordVerifier.Verify(acc.guildID, c.ChannelID)
		switch {
		case v.GuildLookupFailed:
			c.Status, c.Detail = moduleStatusUnknown, "Discord didn't answer, so this couldn't be checked."
		case len(v.Missing) > 0:
			c.Status, c.Detail = moduleStatusPermissions, "Champion needs "+strings.Join(v.Missing, ", ")+" in this channel."
		}
	})
	for _, cat := range channelmodules.Categories {
		s := ModuleSectionDTO{Module: string(cat.Module), Label: cat.Label, Category: cat.Name}
		for i, t := range channelmodules.Types {
			if t.Module == cat.Module {
				s.Channels = append(s.Channels, flat[i])
			}
		}
		out.Sections = append(out.Sections, s)
	}
	return out, nil
}

func (a *App) writeModules(ctx context.Context, w http.ResponseWriter, acc moduleAccount, results []ModuleChannelResult) {
	resp, err := a.modulesOverview(ctx, acc)
	if err != nil {
		slog.Warn("component=channel_modules", "event", "overview_failed", "installation_id", acc.inst, "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not load the official channels")
		return
	}
	resp.Results = results
	writeSaaSJSON(w, http.StatusOK, resp)
}

// moduleRequest opens a request about the official channels. A read ends with the request; a change
// finishes even when the website stops waiting.
func (a *App) moduleRequest(w http.ResponseWriter, r *http.Request, write bool, limit time.Duration) (context.Context, context.CancelFunc, moduleAccount, bool) {
	org, inst, _, ok := a.requireLayoutScope(w, r, write)
	if !ok || !a.modulesReady(w) {
		return nil, nil, moduleAccount{}, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), limit)
	if write {
		cancel()
		ctx, cancel = layoutContext(r, limit)
	}
	acc, ok := a.moduleAccount(ctx, w, org, inst)
	if !ok {
		cancel()
		return nil, nil, acc, false
	}
	return ctx, cancel, acc, true
}

func (a *App) handleModules(w http.ResponseWriter, r *http.Request) {
	ctx, cancel, acc, ok := a.moduleRequest(w, r, false, 20*time.Second)
	if !ok {
		return
	}
	defer cancel()
	a.writeModules(ctx, w, acc, nil)
}

// parseModuleTypes resolves the requested keys. Unknown ones refuse the request: nothing is
// guessed.
func parseModuleTypes(keys []string) ([]channelmodules.ChannelType, []string, bool) {
	var types []channelmodules.ChannelType
	var names []string
	seen := map[string]bool{}
	for _, k := range keys {
		t, ok := channelmodules.ByKey(k)
		if !ok {
			return nil, nil, false
		}
		if !seen[t.Key] {
			seen[t.Key] = true
			types, names = append(types, t), append(names, t.Key)
		}
	}
	return types, names, true
}

func (a *App) handleModulesSetup(w http.ResponseWriter, r *http.Request)  { a.modulesRun(w, r, true) }
func (a *App) handleModulesRepair(w http.ResponseWriter, r *http.Request) { a.modulesRun(w, r, false) }

// modulesRun is setup (switch the listed types on first) and repair (only what is already on).
func (a *App) modulesRun(w http.ResponseWriter, r *http.Request, setup bool) {
	ctx, cancel, acc, ok := a.moduleRequest(w, r, true, layoutRequestLimit)
	if !ok {
		return
	}
	defer cancel()
	req, ok := decodeJSONBody[modulesRequest](w, r)
	if !ok {
		return
	}
	types, names, known := parseModuleTypes(req.Types)
	if !known || (setup && len(types) == 0) {
		writeSaaSError(w, codeInvalidRequest, "types must list official channel types")
		return
	}
	var results []ModuleChannelResult
	err := a.withLayoutLock(ctx, acc.guildID, func() error {
		if setup {
			allowed, err := a.moduleAllowed(ctx, acc.org)
			if err != nil {
				return err
			}
			var on []string
			for _, t := range types {
				if allowed(t) {
					on = append(on, t.Key)
				}
			}
			if err := a.ChannelModules.SetEnabled(ctx, acc.org, acc.inst, on, true, "dashboard"); err != nil {
				return err
			}
		} else if len(types) > 0 {
			on, err := a.ChannelModules.List(ctx, acc.org, acc.inst)
			if err != nil {
				return err
			}
			kept := types[:0]
			for _, t := range types {
				if on[t.Key].Enabled {
					kept = append(kept, t)
				}
			}
			if types = kept; len(types) == 0 {
				return errModulesOff
			}
		} else {
			types = nil // everything switched on
		}
		var err error
		results, err = a.runModuleLayout(ctx, acc.org, acc.inst, acc.guildID, types)
		return err
	})
	if !a.moduleRunFailed(w, acc, err) {
		return
	}
	var only map[string]bool
	if len(names) > 0 {
		only = map[string]bool{}
		for _, n := range names {
			only[n] = true
		}
	}
	a.syncModulesNow(ctx, acc.inst, only)
	a.writeModules(ctx, w, acc, results)
}

var errModulesOff = errors.New("these channels are switched off")

// moduleRunFailed writes the answer of a run that failed and reports whether to go on.
func (a *App) moduleRunFailed(w http.ResponseWriter, acc moduleAccount, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, repository.ErrLayoutBusy):
		writeSaaSError(w, codeConflict, layoutBusyMessage)
	case errors.Is(err, errMissingManageChannels):
		writeSaaSError(w, codeConflict, "Champion needs the Manage Channels permission in this Discord server")
	case errors.Is(err, errModulesOff):
		writeSaaSError(w, codeConflict, "switch the channel on before repairing it")
	default:
		slog.Warn("component=channel_modules", "event", "run_failed", "installation_id", acc.inst, "err", err.Error())
		writeSaaSError(w, codeDiscordUnavailable, "could not finish the official channels; it is safe to run it again")
	}
	return false
}

// syncModulesNow writes the panels before the answer goes out, within a budget; the worker
// finishes whatever is left.
func (a *App) syncModulesNow(ctx context.Context, installationID int64, only map[string]bool) {
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	a.moduleBoards.SyncInstallation(sctx, installationID, only)
	if sctx.Err() != nil {
		for _, t := range channelmodules.Types {
			if only == nil || only[t.Key] {
				a.modulesChanged(installationID, t.Key)
			}
		}
	}
}

func (a *App) moduleTypeParam(w http.ResponseWriter, r *http.Request) (channelmodules.ChannelType, bool) {
	t, ok := channelmodules.ByKey(r.PathValue("type"))
	if !ok {
		writeSaaSError(w, codeNotFound, "unknown official channel")
	}
	return t, ok
}

// handleModuleUpdate is PUT …/{type}.
func (a *App) handleModuleUpdate(w http.ResponseWriter, r *http.Request) {
	t, ok := a.moduleTypeParam(w, r)
	if !ok {
		return
	}
	ctx, cancel, acc, ok := a.moduleRequest(w, r, true, layoutRequestLimit)
	if !ok {
		return
	}
	defer cancel()
	req, ok := decodeJSONBody[moduleUpdateRequest](w, r)
	if !ok {
		return
	}
	if req.Enabled == nil && req.ChannelID == nil {
		writeSaaSError(w, codeInvalidRequest, "enabled or channelId is required")
		return
	}
	turnsOn := req.Enabled != nil && *req.Enabled
	if turnsOn || req.ChannelID != nil {
		allowed, err := a.moduleAllowed(ctx, acc.org)
		if err != nil {
			writeSaaSError(w, codeInternalError, "could not verify your plan")
			return
		}
		if !allowed(t) {
			writeSaaSError(w, codePlanFeatureRequired, "your plan doesn't include this channel")
			return
		}
	}
	var refused string
	err := a.withLayoutLock(ctx, acc.guildID, func() error {
		if req.ChannelID != nil {
			var err error
			if refused, err = a.chooseModuleChannel(ctx, acc, t, strings.TrimSpace(*req.ChannelID)); err != nil || refused != "" {
				return err
			}
		}
		if req.Enabled != nil {
			return a.ChannelModules.SetEnabled(ctx, acc.org, acc.inst, []string{t.Key}, *req.Enabled, "dashboard")
		}
		return nil
	})
	if refused != "" {
		writeSaaSError(w, codeInvalidRequest, refused)
		return
	}
	if !a.moduleRunFailed(w, acc, err) {
		return
	}
	slog.Info("component=channel_modules", "event", "channel_updated", "installation_id", acc.inst, "type", t.Key)
	a.syncModulesNow(ctx, acc.inst, map[string]bool{t.Key: true})
	a.writeModules(ctx, w, acc, nil)
}

// chooseModuleChannel points a type at an existing channel. It returns why the channel can't be
// used, or "".
func (a *App) chooseModuleChannel(ctx context.Context, acc moduleAccount, t channelmodules.ChannelType, channelID string) (string, error) {
	list, err := a.saasDiscordVerifier.ListAllGuildChannels(acc.guildID)
	if err != nil {
		return "", err
	}
	found := false
	for _, ch := range list {
		if ch.ID == channelID {
			if !panelCapable(ch) {
				return "choose a text channel", nil
			}
			found = true
		}
	}
	if !found {
		return "that channel isn't in this Discord server", nil
	}
	routes, err := a.SaaSChannelRoutes.ListForInstallation(ctx, acc.org, acc.inst)
	if err != nil {
		return "", err
	}
	managed := false
	for _, rt := range routes {
		switch {
		case rt.RouteKey == t.RouteKey && rt.ChannelID == channelID:
			managed = rt.ManagedByChampion
		case rt.ChannelID != channelID || rt.RouteKey == t.RouteKey:
		case t.SharedRoute():
			// The standard layout itself puts several of its routes in one channel.
		default:
			if other, ok := channelmodules.ByRoute(rt.RouteKey); ok {
				return "that channel already shows " + other.Label, nil
			}
			return "that channel is already used for another Champion feed", nil
		}
	}
	if err := a.SaaSChannelRoutes.UpsertRoute(ctx, acc.org, acc.inst, t.RouteKey, channelID, managed); err != nil {
		return "", err
	}
	if a.ChannelRoutes != nil {
		a.ChannelRoutes.InvalidateAll()
	}
	return "", nil
}

// handleModuleRefresh is POST …/{type}/refresh.
func (a *App) handleModuleRefresh(w http.ResponseWriter, r *http.Request) {
	t, ok := a.moduleTypeParam(w, r)
	if !ok {
		return
	}
	ctx, cancel, acc, ok := a.moduleRequest(w, r, true, 30*time.Second)
	if !ok {
		return
	}
	defer cancel()
	a.syncModulesNow(ctx, acc.inst, map[string]bool{t.Key: true})
	a.writeModules(ctx, w, acc, nil)
}

type ModulePreviewResponse struct {
	Type    string                    `json:"type"`
	Embeds  []*discordgo.MessageEmbed `json:"embeds"`
	Buttons []string                  `json:"buttons"`
	Menus   []string                  `json:"menus"`
}

// handleModulePreview is GET …/{type}/preview: the panel as it would be written now, from the
// server's own data. It sends nothing to Discord.
func (a *App) handleModulePreview(w http.ResponseWriter, r *http.Request) {
	t, ok := a.moduleTypeParam(w, r)
	if !ok {
		return
	}
	ctx, cancel, acc, ok := a.moduleRequest(w, r, false, modulePanelTimeout)
	if !ok {
		return
	}
	defer cancel()
	if acc.serverID == 0 {
		writeSaaSError(w, codeConflict, "connect a DayZ server first")
		return
	}
	sc := moduleScope{ModuleTarget: repository.ModuleTarget{OrganizationID: acc.org, InstallationID: acc.inst, GuildRowID: acc.guildRowID, ServerID: acc.serverID, DiscordGuildID: acc.guildID, Type: t}}
	if name := a.serverNameFunc(); name != nil {
		sc.ServerName = name(acc.serverID)
	}
	content, err := a.modulePanelBuilders()[t.Key](ctx, sc)
	if err != nil {
		slog.Warn("component=channel_modules", "event", "preview_failed", "installation_id", acc.inst, "type", t.Key, "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not build the preview")
		return
	}
	out := ModulePreviewResponse{Type: t.Key, Embeds: content.Embeds, Buttons: []string{}, Menus: []string{}}
	if len(out.Embeds) == 0 {
		out.Embeds = []*discordgo.MessageEmbed{content.Embed}
	}
	for i, e := range out.Embeds {
		if e != nil && e.Image != nil && strings.HasPrefix(e.Image.URL, "attachment://") {
			plain := *e // the picture is a file of the Discord message; a web page can't show it
			plain.Image = nil
			out.Embeds[i] = &plain
		}
	}
	for _, row := range content.Components {
		if ar, ok := row.(discordgo.ActionsRow); ok {
			for _, c := range ar.Components {
				switch c := c.(type) {
				case discordgo.Button:
					out.Buttons = append(out.Buttons, c.Label)
				case discordgo.SelectMenu:
					out.Menus = append(out.Menus, c.Placeholder)
				}
			}
		}
	}
	writeSaaSJSON(w, http.StatusOK, out)
}

// handleModuleSettings is PUT …/settings: the sections sent are replaced as a whole.
func (a *App) handleModuleSettings(w http.ResponseWriter, r *http.Request) {
	ctx, cancel, acc, ok := a.moduleRequest(w, r, true, 30*time.Second)
	if !ok {
		return
	}
	defer cancel()
	req, ok := decodeJSONBody[moduleSettingsRequest](w, r)
	if !ok {
		return
	}
	hasEconomy := len(req.Economy) > 0 && string(req.Economy) != "null"
	if req.Factions == nil && !hasEconomy {
		writeSaaSError(w, codeInvalidRequest, "factions or economy is required")
		return
	}
	if req.Factions != nil {
		metric, ok := factionstats.ParseLeaderboardMetric(req.Factions.RankingMetric)
		if !ok {
			writeSaaSError(w, codeInvalidRequest, "unknown ranking metric")
			return
		}
		req.Factions.RankingMetric = string(metric)
	}
	var limits repository.GuildEconomySettings
	if hasEconomy {
		var err error
		if limits, err = a.EconomyChannels.Settings(ctx, acc.guildRowID); err != nil {
			slog.Warn("component=channel_modules", "event", "settings_failed", "installation_id", acc.inst, "err", err.Error())
			writeSaaSError(w, codeInternalError, "could not read the settings")
			return
		}
		if err := json.Unmarshal(req.Economy, &limits); err != nil {
			writeSaaSError(w, codeInvalidRequest, "invalid request body")
			return
		}
		limits.BankName = strings.TrimSpace(limits.BankName)
		if err := limits.Validate(); err != nil {
			writeSaaSError(w, codeInvalidRequest, "the economy limits don't fit together: every minimum must be at least 1 and no higher than its maximum, a bounty lasts 1 to 90 days, a bank name has at most 40 characters, and the quick amounts rise, at most four of them")
			return
		}
	}
	if req.Factions != nil {
		if err := a.FactionHub.SaveChannelSettings(ctx, acc.org, acc.inst, *req.Factions); err != nil {
			slog.Warn("component=channel_modules", "event", "settings_failed", "installation_id", acc.inst, "err", err.Error())
			writeSaaSError(w, codeInternalError, "could not save the settings")
			return
		}
		a.modulesChanged(acc.inst, channelmodules.FactionRegistration, channelmodules.FactionRankings, channelmodules.ReigningFaction)
	}
	if hasEconomy {
		if err := a.EconomyChannels.SaveSettings(ctx, acc.guildRowID, limits); err != nil {
			slog.Warn("component=channel_modules", "event", "settings_failed", "installation_id", acc.inst, "err", err.Error())
			writeSaaSError(w, codeInternalError, "could not save the settings")
			return
		}
		a.modulesChanged(acc.inst, channelmodules.Bank, channelmodules.EconomyGuide, channelmodules.MoneyTransfers, channelmodules.Bounties, channelmodules.EconomyCommands)
	}
	slog.Info("component=channel_modules", "event", "settings_saved", "installation_id", acc.inst)
	a.writeModules(ctx, w, acc, nil)
}
