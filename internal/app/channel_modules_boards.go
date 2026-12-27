package app

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yourname/dayz-killfeed/internal/channelmodules"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The panels of the official channels (docs/CHANNEL_MODULES.md). One worker keeps all of them: it
// asks once for every switched-on channel, builds each panel from the database and lets
// discord.RoutePanels write only what changed. There is no loop per channel, server or guild.
//
// The worker has its own RoutePanels over the same guild_route_panels table, so a slow or refused
// call for one of these panels never holds the lock the killfeed's boards use.

const (
	// moduleRefreshEvery is how often every panel is rebuilt. Changes made through Champion ask
	// for their panel at once (modulesChanged); this catches the rest (kills, balances).
	moduleRefreshEvery = 5 * time.Minute
	// moduleChangeDelay collects changes that arrive together into one refresh.
	moduleChangeDelay = 3 * time.Second
	// modulePanelTimeout bounds building and writing one panel.
	modulePanelTimeout = 20 * time.Second
	// moduleWriteGap spaces Discord writes out, so a restart that has every panel to check stays
	// far from Discord's limits.
	moduleWriteGap = 400 * time.Millisecond
)

// moduleScope is what one panel or button is about: one official channel of one DayZ server (or,
// for a PerGuild type, of the whole Discord server, with the first server standing for it).
type moduleScope struct {
	repository.ModuleTarget
	ServerName string
}

// modulePanelBuilder makes a panel's content from stored data.
type modulePanelBuilder func(ctx context.Context, sc moduleScope) (discord.PanelContent, error)

func modulePanelKey(t channelmodules.ChannelType, serverID int64) string {
	if t.Scope == channelmodules.PerGuild {
		return "MODULE:" + t.Key
	}
	return fmt.Sprintf("MODULE:%s:%d", t.Key, serverID)
}

type moduleAsk struct {
	installationID int64
	channel        string // a type key
}

// moduleBoards keeps the official channels' panels.
type moduleBoards struct {
	a      *App
	panels *discord.RoutePanels
	list   func(ctx context.Context) ([]repository.ModuleTarget, error)
	build  map[string]modulePanelBuilder
	gap    time.Duration

	// turn is held while one panel is written, never for a whole pass: a setup or a dashboard
	// refresh takes the next turn instead of waiting for every server's panels.
	turn chan struct{}
	// changes counts the directed syncs. A pass that sees it move reads its targets again before
	// its next panel, so it never writes a panel into a channel that was just replaced.
	changes atomic.Int64

	askMu sync.Mutex
	asked map[moduleAsk]bool
	wake  chan struct{}
}

func newModuleBoards(a *App, panels *discord.RoutePanels) *moduleBoards {
	return &moduleBoards{a: a, panels: panels, list: a.ChannelModules.Targets, build: a.modulePanelBuilders(), gap: moduleWriteGap, turn: make(chan struct{}, 1), wake: make(chan struct{}, 1)}
}

// modulesChanged asks for the panels of the listed types of an installation to be rebuilt soon. It never
// blocks and is safe to call without a running worker.
func (a *App) modulesChanged(installationID int64, types ...string) {
	if a == nil || a.moduleBoards == nil || installationID <= 0 {
		return
	}
	b := a.moduleBoards
	b.askMu.Lock()
	if b.asked == nil {
		b.asked = map[moduleAsk]bool{}
	}
	for _, t := range types {
		b.asked[moduleAsk{installationID, t}] = true
	}
	b.askMu.Unlock()
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// Run keeps the panels until ctx ends.
func (b *moduleBoards) Run(ctx context.Context) {
	if b == nil {
		return
	}
	ticker := time.NewTicker(moduleRefreshEvery)
	defer ticker.Stop()
	b.Sync(ctx, nil)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.Sync(ctx, nil)
		case <-b.wake:
			select {
			case <-ctx.Done():
				return
			case <-time.After(moduleChangeDelay):
			}
			b.askMu.Lock()
			asked := b.asked
			b.asked = nil
			b.askMu.Unlock()
			if len(asked) > 0 {
				b.Sync(ctx, func(t repository.ModuleTarget) bool { return asked[moduleAsk{t.InstallationID, t.Type.Key}] })
			}
		}
	}
}

// modulePanelGroup is one panel and every installation that shares it.
type modulePanelGroup struct {
	key   string
	first repository.ModuleTarget
	all   []repository.ModuleTarget
}

func (b *moduleBoards) groups(ctx context.Context) ([]*modulePanelGroup, error) {
	targets, err := b.list(ctx)
	if err != nil {
		return nil, err
	}
	var order []*modulePanelGroup
	byKey := map[string]*modulePanelGroup{}
	for _, t := range targets {
		key := fmt.Sprintf("%d|%s", t.GuildRowID, modulePanelKey(t.Type, t.ServerID))
		g := byKey[key]
		if g == nil {
			g = &modulePanelGroup{key: key, first: t}
			byKey[key] = g
			order = append(order, g)
		}
		g.all = append(g.all, t)
	}
	return order, nil
}

// Sync puts up, updates or retires the panels want picks (nil: all). A panel that fails is logged
// and left as it was; the others go on. Passes take turns panel by panel, and one whose ctx ends
// stops waiting for its turn.
func (b *moduleBoards) Sync(ctx context.Context, want func(repository.ModuleTarget) bool) {
	if b == nil || b.panels == nil {
		return
	}
	done := map[string]bool{}
	var groups []*modulePanelGroup
	seen := int64(-1)
	// next writes one panel in its turn and reports whether to go on and whether Discord was written.
	next := func() (more, wrote bool) {
		select {
		case b.turn <- struct{}{}:
			defer func() { <-b.turn }()
		case <-ctx.Done():
			return false, false
		}
		if ctx.Err() != nil {
			return false, false
		}
		if now := b.changes.Load(); now != seen {
			var err error
			if groups, err = b.groups(ctx); err != nil {
				slog.Warn("component=channel_modules", "event", "targets_failed", "err", err.Error())
				return false, false // unknown is not "switched off": every panel stays
			}
			seen = now
		}
		for _, g := range groups {
			if done[g.key] {
				continue
			}
			done[g.key] = true
			picked := want == nil
			for _, t := range g.all {
				picked = picked || want(t)
			}
			if picked {
				return true, b.syncPanel(ctx, g.first, g.all)
			}
		}
		return false, false
	}
	for {
		more, wrote := next()
		if !more {
			return
		}
		if wrote && b.gap > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(b.gap):
			}
		}
	}
}

// syncPanel writes one panel and reports whether anything changed in Discord.
func (b *moduleBoards) syncPanel(ctx context.Context, first repository.ModuleTarget, all []repository.ModuleTarget) (wrote bool) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("component=channel_modules", "event", "panel_panic", "type", first.Type.Key, "guild_id", first.GuildRowID, "panic", fmt.Sprint(r))
		}
	}()
	pctx, cancel := context.WithTimeout(ctx, modulePanelTimeout)
	defer cancel()
	var channels []string
	at := map[string]repository.ModuleTarget{}
	for _, t := range all {
		if t.Live() {
			if _, seen := at[t.ChannelID]; !seen {
				at[t.ChannelID] = t
				channels = append(channels, t.ChannelID)
			}
		}
	}
	build := b.build[first.Type.Key]
	if build == nil {
		return false
	}
	res, err := b.panels.SyncEach(pctx, first.GuildRowID, modulePanelKey(first.Type, first.ServerID), channels, func(channelID string) (discord.PanelContent, error) {
		sc := moduleScope{ModuleTarget: at[channelID]}
		if name := b.a.serverNameFunc(); name != nil {
			sc.ServerName = name(sc.ServerID)
		}
		return build(pctx, sc)
	}, true)
	if err != nil {
		slog.Warn("component=channel_modules", "event", "panel_sync_failed", "type", first.Type.Key, "guild_id", first.GuildRowID, "err", err.Error())
		return false
	}
	if res.Errors == 0 && res.Faulted == 0 && b.a.ChannelModules != nil {
		for _, t := range all {
			if t.Live() {
				if err := b.a.ChannelModules.SetPanelVersion(pctx, t.InstallationID, t.Type.Key, t.Type.PanelVersion); err != nil {
					slog.Warn("component=channel_modules", "event", "panel_version_failed", "type", t.Type.Key, "err", err.Error())
				}
			}
		}
	}
	return res.Created+res.Updated+res.Removed > 0
}

// SyncInstallation puts up the panels of one installation now, for a setup, a repair or the
// dashboard. A channel whose last attempt was refused is tried again at once.
func (b *moduleBoards) SyncInstallation(ctx context.Context, installationID int64, types map[string]bool) {
	if b == nil {
		return
	}
	b.changes.Add(1)
	b.Sync(ctx, func(t repository.ModuleTarget) bool {
		if t.InstallationID != installationID || (types != nil && !types[t.Type.Key]) {
			return false
		}
		b.panels.RetryNow(t.GuildRowID, modulePanelKey(t.Type, t.ServerID))
		if t.Live() {
			b.panels.VerifyNow(t.GuildRowID, modulePanelKey(t.Type, t.ServerID), t.ChannelID)
		}
		return true
	})
}

// state is what this process knows about a guild's panels, by "<panel key>|<channel id>": when
// each was last confirmed in Discord, and which are refused.
func (b *moduleBoards) state(guildRowID int64) (verified map[string]time.Time, faulted map[string]bool) {
	faulted = map[string]bool{}
	if b == nil || b.panels == nil {
		return map[string]time.Time{}, faulted
	}
	for _, f := range b.panels.Faults() {
		if f.GuildRowID == guildRowID {
			faulted[f.RouteKey+"|"+f.ChannelID] = true
		}
	}
	return b.panels.VerifiedPanels(guildRowID), faulted
}
