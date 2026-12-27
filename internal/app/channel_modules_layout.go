package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/channelmodules"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/entitlements"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Setup and repair of the official faction, recruitment and economy channels
// (docs/CHANNEL_MODULES.md). It is a part of the one setup/repair every client already has
// (saas_api_channel_layout.go), not a second one: the runs share the guild's channel list,
// permission check and route table. The rules, in order, for one switched-on channel:
//
//  1. The channel the installation already uses, while it exists. Its name does not matter, so a
//     renamed channel stays.
//  2. The channel another DayZ server of the same Discord server uses for the same type.
//  3. The one channel whose name says it is this one (channelmodules.MatchChannel). Two such
//     channels are reported for the owner to choose between, never guessed.
//  4. A new channel in the module's category.
//
// Nothing is ever deleted, moved or renamed, and one channel that fails does not stop the rest.

// What one run did for a channel.
const (
	moduleKept      = "KEPT"    // the stored channel, unchanged
	moduleAdopted   = "ADOPTED" // an existing channel recognised by name or shared with a sibling server
	moduleCreated   = "CREATED"
	moduleAmbiguous = "NEEDS_CHOICE"
	moduleFailed    = "FAILED"
	moduleSkipped   = "SKIPPED" // the plan does not include it
)

// ModuleCandidate is a channel the owner can choose.
type ModuleCandidate struct {
	ChannelID   string `json:"channelId"`
	ChannelName string `json:"channelName"`
}

// ModuleChannelResult is one channel's outcome in a setup or repair run.
type ModuleChannelResult struct {
	Type        string            `json:"type"`
	Label       string            `json:"label"`
	Module      string            `json:"module"`
	Outcome     string            `json:"outcome"`
	Detail      string            `json:"detail,omitempty"`
	ChannelID   string            `json:"channelId,omitempty"`
	ChannelName string            `json:"channelName,omitempty"`
	Candidates  []ModuleCandidate `json:"candidates,omitempty"`
	// AccessGranted: Champion could not use the channel and gave itself the missing permissions.
	AccessGranted bool `json:"accessGranted,omitempty"`
}

// moduleLayoutDiscord is the slice of Discord a run needs.
type moduleLayoutDiscord interface {
	ListAllGuildChannels(guildID string) ([]discord.RawGuildChannel, error)
	CreateGuildCategory(guildID, name string) (*discord.RawGuildChannel, error)
	CreateGuildPanelChannel(guildID, name, topic, parentCategoryID string) (*discord.RawGuildChannel, error)
	GrantBotChannelAccess(channelID string) error
	Verify(guildID, channelID string) discord.Verification
}

type moduleLayoutInput struct {
	OrganizationID, InstallationID int64
	GuildID                        string
	Types                          []channelmodules.ChannelType
	Existing                       []repository.ChannelRoute
	// Siblings maps a route key to the channel another installation of the same Discord server
	// uses for it.
	Siblings map[string]string
	Allowed  func(channelmodules.ChannelType) bool
}

func panelCapable(ch discord.RawGuildChannel) bool {
	return ch.Type == discordgo.ChannelTypeGuildText || ch.Type == discordgo.ChannelTypeGuildNews
}

// applyModuleLayout binds every requested type to a channel. The error is only for a run that
// could not start (the guild's channels could not be read); everything else is in the results.
func applyModuleLayout(ctx context.Context, d moduleLayoutDiscord, w channelRouteWriter, in moduleLayoutInput) ([]ModuleChannelResult, error) {
	if len(in.Types) == 0 {
		return []ModuleChannelResult{}, nil
	}
	channels, err := d.ListAllGuildChannels(in.GuildID)
	if err != nil {
		return nil, fmt.Errorf("list guild channels: %w", err)
	}
	byID := make(map[string]discord.RawGuildChannel, len(channels))
	for _, ch := range channels {
		byID[ch.ID] = ch
	}
	stored := make(map[string]repository.ChannelRoute, len(in.Existing))
	usedBy := map[string]string{} // channel ID -> a route key that uses it
	for _, r := range in.Existing {
		stored[r.RouteKey] = r
		usedBy[r.ChannelID] = r.RouteKey
	}
	categories := map[channelmodules.Module]string{}
	category := func(m channelmodules.Module) (string, error) {
		if id := categories[m]; id != "" {
			return id, nil
		}
		cat := channelmodules.CategoryOf(m)
		var named []channelmodules.Named
		// The category this module's channels already live in comes first, whatever it is called.
		for _, t := range channelmodules.OfModule(m) {
			if t.SharedRoute() {
				continue // it may live in the standard layout's own category
			}
			if ch, ok := byID[stored[t.RouteKey].ChannelID]; ok {
				if parent, ok := byID[ch.ParentID]; ok && parent.Type == discordgo.ChannelTypeGuildCategory {
					categories[m] = parent.ID
					return parent.ID, nil
				}
			}
		}
		for _, ch := range channels {
			if ch.Type == discordgo.ChannelTypeGuildCategory {
				named = append(named, channelmodules.Named{ID: ch.ID, Name: ch.Name})
			}
		}
		match := cat.MatchCategory(named)
		id := match.ID
		if id == "" && len(match.Candidates) > 0 {
			id = match.Candidates[0].ID // which of two like-named folders holds a new channel changes nothing
		}
		if id == "" {
			created, err := d.CreateGuildCategory(in.GuildID, cat.Name)
			if err != nil {
				return "", err
			}
			id = created.ID
			byID[id] = *created
			channels = append(channels, *created)
		}
		categories[m] = id
		return id, nil
	}

	out := make([]ModuleChannelResult, 0, len(in.Types))
	for _, t := range in.Types {
		res := ModuleChannelResult{Type: t.Key, Label: t.Label, Module: string(t.Module)}
		fail := func(detail string, err error) {
			res.Outcome, res.Detail = moduleFailed, detail
			slog.Warn("component=channel_modules", "event", "channel_failed", "installation_id", in.InstallationID, "type", t.Key, "err", err.Error())
			out = append(out, res)
		}
		if in.Allowed != nil && !in.Allowed(t) {
			res.Outcome, res.Detail = moduleSkipped, "This plan doesn't include it."
			out = append(out, res)
			continue
		}
		if err := ctx.Err(); err != nil {
			fail("There was no time left for this channel. Run it again to finish.", err)
			continue
		}

		route, had := stored[t.RouteKey]
		ch, live := byID[route.ChannelID]
		managed := route.ManagedByChampion
		switch {
		case had && live && panelCapable(ch):
			res.Outcome = moduleKept
		default:
			// The channel is not set, was deleted, or cannot hold a panel (a voice channel).
			var match channelmodules.Match
			if id := in.Siblings[t.RouteKey]; id != "" && panelCapable(byID[id]) {
				match.ID = id
			} else {
				var named []channelmodules.Named
				for _, c := range channels {
					if key := usedBy[c.ID]; panelCapable(c) && (key == "" || key == t.RouteKey) {
						named = append(named, channelmodules.Named{ID: c.ID, Name: c.Name})
					}
				}
				match = t.MatchChannel(named)
			}
			switch {
			case match.ID != "":
				ch, managed = byID[match.ID], false
				res.Outcome = moduleAdopted
			case len(match.Candidates) > 0:
				res.Outcome, res.Detail = moduleAmbiguous, "More than one channel has this name. Choose which one to use."
				for _, c := range match.Candidates {
					res.Candidates = append(res.Candidates, ModuleCandidate{ChannelID: c.ID, ChannelName: c.Name})
				}
				out = append(out, res)
				continue
			default:
				parent, err := category(t.Module)
				if err != nil {
					fail("Discord didn't let Champion create the category.", err)
					continue
				}
				created, err := d.CreateGuildPanelChannel(in.GuildID, t.Name, t.Summary, parent)
				if err != nil {
					fail("Discord didn't let Champion create the channel.", err)
					continue
				}
				ch, managed = *created, true
				channels = append(channels, ch)
				byID[ch.ID] = ch
				res.Outcome = moduleCreated
			}
			if err := w.UpsertRoute(ctx, in.OrganizationID, in.InstallationID, t.RouteKey, ch.ID, managed); err != nil {
				// The channel exists; the next run recognises it by name instead of making another.
				res.ChannelID, res.ChannelName = ch.ID, ch.Name
				fail("The channel is there, but it could not be saved. Run it again to finish.", err)
				continue
			}
			usedBy[ch.ID] = t.RouteKey
		}
		res.ChannelID, res.ChannelName = ch.ID, ch.Name
		out = append(out, res)
	}

	// Champion must be able to post where the panel goes. Checked together, a few at a time.
	forEachLimited(len(out), func(i int) {
		res := &out[i]
		if res.ChannelID == "" || res.Outcome == moduleFailed || res.Outcome == moduleCreated {
			return
		}
		if v := d.Verify(in.GuildID, res.ChannelID); !v.ChannelFound || len(v.Missing) > 0 {
			if err := d.GrantBotChannelAccess(res.ChannelID); err != nil {
				res.Detail = "Champion can't post in this channel. Give it View Channel, Send Messages, Embed Links and Read Message History there."
				slog.Warn("component=channel_modules", "event", "channel_access_missing", "installation_id", in.InstallationID, "type", res.Type, "err", err.Error())
				return
			}
			res.AccessGranted = true
		}
	})
	return out, nil
}

// layoutLockWait is how long a setup or repair waits for another one of the same Discord server.
const layoutLockWait = 10 * time.Second

// localLayoutLocks keeps runs of one guild apart in a process without a database (tests).
var localLayoutLocks sync.Map

// withLayoutLock lets one setup or repair at a time work on a Discord server.
func (a *App) withLayoutLock(ctx context.Context, guildID string, fn func() error) error {
	if a.ChannelModules == nil || a.Guilds == nil {
		m, _ := localLayoutLocks.LoadOrStore(guildID, &sync.Mutex{})
		m.(*sync.Mutex).Lock()
		defer m.(*sync.Mutex).Unlock()
		return fn()
	}
	_, guildRowID, err := a.Guilds.GetGuild(ctx, guildID)
	if err != nil || guildRowID == 0 {
		return fn() // the run itself reports what is wrong with the guild
	}
	return a.ChannelModules.WithLayoutLock(ctx, guildRowID, layoutLockWait, fn)
}

// moduleAllowed answers whether the organization's plan includes a channel type.
func (a *App) moduleAllowed(ctx context.Context, organizationID int64) (func(channelmodules.ChannelType) bool, error) {
	plan, err := a.organizationPlan(ctx, organizationID)
	if err != nil {
		return nil, err
	}
	return func(t channelmodules.ChannelType) bool { return entitlements.RouteAllowed(plan, t.RouteKey) }, nil
}

// runModuleLayout sets up or repairs the listed types of one installation (nil: every type it has
// switched on). The caller holds the guild's layout lock.
func (a *App) runModuleLayout(ctx context.Context, organizationID, installationID int64, guildID string, types []channelmodules.ChannelType) ([]ModuleChannelResult, error) {
	if a.ChannelModules == nil {
		return []ModuleChannelResult{}, nil
	}
	if types == nil {
		on, err := a.ChannelModules.List(ctx, organizationID, installationID)
		if err != nil {
			return nil, err
		}
		for _, t := range channelmodules.Types {
			if on[t.Key].Enabled {
				types = append(types, t)
			}
		}
	}
	if len(types) == 0 {
		return []ModuleChannelResult{}, nil
	}
	perms, err := a.saasDiscordVerifier.GuildPermissions(guildID)
	if err != nil {
		return nil, fmt.Errorf("guild permissions: %w", err)
	}
	if perms&discordgo.PermissionManageChannels == 0 {
		return nil, errMissingManageChannels
	}
	allowed, err := a.moduleAllowed(ctx, organizationID)
	if err != nil {
		return nil, fmt.Errorf("plan: %w", err)
	}
	existing, err := a.SaaSChannelRoutes.ListForInstallation(ctx, organizationID, installationID)
	if err != nil {
		return nil, fmt.Errorf("load channel routes: %w", err)
	}
	siblings := map[string]string{}
	targets, err := a.ChannelModules.GuildTargets(ctx, guildID)
	if err != nil {
		return nil, err
	}
	for _, t := range targets {
		if t.InstallationID != installationID && t.OrganizationID == organizationID && t.Enabled && t.ChannelID != "" && siblings[t.Type.RouteKey] == "" {
			siblings[t.Type.RouteKey] = t.ChannelID
		}
	}
	results, err := applyModuleLayout(ctx, a.saasDiscordVerifier, a.SaaSChannelRoutes, moduleLayoutInput{
		OrganizationID: organizationID, InstallationID: installationID, GuildID: guildID,
		Types: types, Existing: existing, Siblings: siblings, Allowed: allowed,
	})
	if a.ChannelRoutes != nil {
		a.ChannelRoutes.InvalidateAll()
	}
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, r := range results {
		counts[r.Outcome]++
	}
	slog.Info("component=channel_modules", "event", "layout_applied", "installation_id", installationID, "kept", counts[moduleKept], "adopted", counts[moduleAdopted],
		"created", counts[moduleCreated], "needs_choice", counts[moduleAmbiguous], "failed", counts[moduleFailed], "skipped", counts[moduleSkipped])
	return results, nil
}

// seedFreshModules switches every official channel the plan includes on for an installation that
// is being set up for the first time: it has no channel at all yet. An installation that was set up
// before these channels existed is never changed by this.
func (a *App) seedFreshModules(ctx context.Context, organizationID, installationID int64, existing []repository.ChannelRoute) error {
	if a.ChannelModules == nil || len(existing) > 0 {
		return nil
	}
	on, err := a.ChannelModules.List(ctx, organizationID, installationID)
	if err != nil || len(on) > 0 {
		return err
	}
	allowed, err := a.moduleAllowed(ctx, organizationID)
	if err != nil {
		return err
	}
	var types []string
	for _, t := range channelmodules.Types {
		if allowed(t) {
			types = append(types, t.Key)
		}
	}
	return a.ChannelModules.SetEnabled(ctx, organizationID, installationID, types, true, "setup")
}

// moduleBudget is the most of a combined setup or repair request the official channels may use, so
// that their panels and the answer still fit in it.
const moduleBudget = 22 * time.Second

// layoutRequestLimit is how long a setup, a repair or another change to channels may take.
const layoutRequestLimit = 45 * time.Second

// layoutContext is the context such a request works under. It does not end with the request: when
// the website stops waiting, a setup that is half done finishes instead of stopping there.
func layoutContext(r *http.Request, limit time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), limit)
}

// runModulesInLayout is the module part of a full setup or repair. Its failure is reported in the
// results and never fails the standard channels.
func (a *App) runModulesInLayout(ctx context.Context, organizationID, installationID int64, guildID string) []ModuleChannelResult {
	if a.ChannelModules == nil {
		return nil
	}
	mctx, cancel := context.WithTimeout(ctx, moduleBudget)
	defer cancel()
	results, err := a.runModuleLayout(mctx, organizationID, installationID, guildID, nil)
	if err != nil {
		if !errors.Is(err, errMissingManageChannels) { // the standard part reports that one
			slog.Warn("component=channel_modules", "event", "layout_failed", "installation_id", installationID, "err", err.Error())
		}
		return nil
	}
	return results
}

// moduleOwnedRoutes are the standard routes (BOUNTY, FACTION_RECRUITMENT) whose channel was
// chosen through the official channels. The standard layout keeps such a channel whatever its name
// or category.
func (a *App) moduleOwnedRoutes(ctx context.Context, organizationID, installationID int64) map[string]bool {
	if a.ChannelModules == nil {
		return nil
	}
	on, err := a.ChannelModules.List(ctx, organizationID, installationID)
	if err != nil {
		slog.Warn("component=channel_modules", "event", "list_failed", "installation_id", installationID, "err", err.Error())
		return nil
	}
	out := map[string]bool{}
	for _, t := range channelmodules.Types {
		if t.SharedRoute() && on[t.Key].Enabled {
			out[t.RouteKey] = true
		}
	}
	return out
}

// withoutModuleRoutes drops the routes only the official channels use. The standard layout does
// not know them: it would unmap them and offer their channels for deletion.
func withoutModuleRoutes(routes []repository.ChannelRoute) []repository.ChannelRoute {
	out := make([]repository.ChannelRoute, 0, len(routes))
	for _, r := range routes {
		if !channelmodules.OnlyRoute(r.RouteKey) {
			out = append(out, r)
		}
	}
	return out
}

const layoutBusyMessage = "Another setup or repair is still running for this Discord server. Give it a minute, then try again."

// runFullLayout is one complete setup or repair of an installation: the standard channels, then the
// official channels it switched on, then the official panels. The standard ones come first because
// the killfeed is among them: whatever happens to the rest, a customer has that. The official
// bounty and recruitment types then use the channels the standard layout made for those routes. One
// run at a time works on a Discord server; the panels are written after it.
func (a *App) runFullLayout(ctx context.Context, organizationID, installationID int64, guildID string, preserve bool) (resp AutoSetupChannelsResponse, err error) {
	lockErr := a.withLayoutLock(ctx, guildID, func() error {
		if resp, err = a.runChannelLayout(ctx, organizationID, installationID, guildID, preserve); err == nil {
			resp.Modules = a.runModulesInLayout(ctx, organizationID, installationID, guildID)
		}
		return nil
	})
	if lockErr != nil {
		return AutoSetupChannelsResponse{}, lockErr
	}
	if len(resp.Modules) > 0 {
		a.syncModulesNow(ctx, installationID, nil)
	}
	return resp, err
}

// addModulesToSetupResult folds the official channels into the /setup report.
func addModulesToSetupResult(out *discord.SetupLayoutResult, results []ModuleChannelResult) {
	for _, r := range results {
		switch r.Outcome {
		case moduleSkipped:
			out.AddBlockedSystem(r.Label)
			continue
		case moduleAmbiguous, moduleFailed:
			out.AddFailedSystem(r.Label)
			continue
		}
		outcome := discord.SetupChannelReused
		switch {
		case r.Detail != "":
			outcome = discord.SetupChannelFailed
		case r.Outcome == moduleCreated:
			outcome = discord.SetupChannelCreated
		case r.Outcome == moduleAdopted:
			outcome = discord.SetupChannelUpdated
		}
		if outcome != discord.SetupChannelFailed {
			out.AddVerifiedSystem(r.Label)
		}
		out.AddChannel(discord.SetupChannel{ID: r.ChannelID, Name: r.ChannelName, System: r.Label, Outcome: outcome})
	}
}
