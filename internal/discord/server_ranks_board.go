package discord

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

const ServerRanksRefreshInterval = 3 * time.Hour
const routeKeyServerRanks = "SERVER_RANKS"

type ServerRanksReader interface {
	ServerStandings(ctx context.Context, serverID int64, limit int) ([]repository.ServerStanding, error)
}

// ServerRanksBoards maintains a distinct persistent panel per game server, for
// every active server of every guild the provider lists on each sync - so a
// server connected from the website after startup gets its panel without a
// restart. A missing season gets an honest placeholder, never fixture ranks.
type ServerRanksBoards struct {
	resolver RouteResolver
	servers  AllGuildServersFunc
	panels   *RoutePanels
	reader   ServerRanksReader
	nameFn   ServerNameFunc
	syncMu   sync.Mutex // serializes the Run loop with setup-time SyncOnce

	// trigger wakes the loop for the guilds in asked (Trigger): a repaired route is acted on now,
	// not at the next three-hourly refresh.
	trigger chan struct{}
	askMu   sync.Mutex
	asked   map[int64]bool
}

// Trigger asks for one guild's rank panels to be synced now (non-blocking, coalesced; nil-safe).
// Other guilds' panels are not touched.
func (b *ServerRanksBoards) Trigger(guildRowID int64) {
	if b == nil || guildRowID <= 0 {
		return
	}
	b.askMu.Lock()
	if b.asked == nil {
		b.asked = map[int64]bool{}
	}
	b.asked[guildRowID] = true
	b.askMu.Unlock()
	select {
	case b.trigger <- struct{}{}:
	default:
	}
}

// SyncTriggered syncs every server of the guilds asked for since the last call.
func (b *ServerRanksBoards) SyncTriggered(ctx context.Context) {
	if b == nil {
		return
	}
	b.askMu.Lock()
	asked := b.asked
	b.asked = nil
	b.askMu.Unlock()
	if len(asked) == 0 {
		return
	}
	b.syncWhere(ctx, func(guildRowID, _ int64) bool { return asked[guildRowID] })
}

// RetryDue syncs the servers whose rank panel has a standing channel fault that is due for
// another try, and no other. The Run loop calls it every RouteSyncInterval; it makes no Discord
// call and no standings query while nothing is due.
func (b *ServerRanksBoards) RetryDue(ctx context.Context) {
	if b == nil || b.panels == nil {
		return
	}
	b.syncWhere(ctx, func(guildRowID, serverID int64) bool {
		return b.panels.RetryDue(guildRowID, fmt.Sprintf("%s:%d", routeKeyServerRanks, serverID))
	})
}

// syncWhere syncs the panels of the active servers want picks. Never fatal; panic-safe.
func (b *ServerRanksBoards) syncWhere(ctx context.Context, want func(guildRowID, serverID int64) bool) {
	if b == nil || b.resolver == nil || b.servers == nil || b.panels == nil || b.reader == nil {
		return
	}
	b.syncMu.Lock()
	defer b.syncMu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			slog.Error("component=ranked", "msg", "server ranks sync panic recovered", "panic", fmt.Sprint(r))
		}
	}()
	guilds, err := b.servers(ctx)
	if err != nil {
		slog.Warn("component=ranked", "event", "server_ranks_servers_failed", "err", err.Error())
		return
	}
	for _, g := range guilds {
		for _, serverID := range g.ServerIDs {
			if want(g.GuildRowID, serverID) {
				b.syncServer(ctx, g.GuildRowID, serverID)
			}
		}
	}
}

// SetServerNameFunc makes each panel show its server's current name on each refresh (an owner
// rename or a Nitrado name change). A nil function, or one that returns "", leaves the name off.
// Call it before Run.
func (b *ServerRanksBoards) SetServerNameFunc(f ServerNameFunc) {
	if b != nil {
		b.nameFn = f
	}
}

// ServerRanksInactiveEmbed is the honest notice shown while a server has no
// active Ranked (RP) season. It names the server and says plainly that the
// guild's stats season (/season) is a different thing, so "Season 1 — ACTIVE"
// in /season status and this notice never read as a contradiction.
func ServerRanksInactiveEmbed(serverName string) *discordgo.MessageEmbed {
	desc := "This server's **Ranked (RP) season has not started yet.** Every player is Unranked and no RP is awarded until the server owner starts it in Champion Server Admin → Server Controls → Server Ranked.\n\n" +
		"_The stats season shown by `/season status` is separate: it labels kill/death history and does not award RP._"
	if name := strings.TrimSpace(serverName); name != "" {
		desc = "**" + presentation.SafeName(name, 100) + "**\n\n" + desc
	}
	return &discordgo.MessageEmbed{Author: presentation.ChampionAuthor(), Title: serverRanksTitle, Description: desc, Color: presentation.Neutral, Footer: presentation.AutoRefreshFooter()}
}

func NewServerRanksBoards(resolver RouteResolver, servers AllGuildServersFunc, panels *RoutePanels, reader ServerRanksReader) *ServerRanksBoards {
	return &ServerRanksBoards{resolver: resolver, servers: servers, panels: panels, reader: reader, trigger: make(chan struct{}, 1)}
}

// Run syncs at startup and every ServerRanksRefreshInterval until ctx ends. In between it acts
// on Trigger and gives a faulted channel its due retry (RetryDue).
func (b *ServerRanksBoards) Run(ctx context.Context) {
	if b == nil {
		return
	}
	ticker := time.NewTicker(ServerRanksRefreshInterval)
	defer ticker.Stop()
	faults := time.NewTicker(RouteSyncInterval)
	defer faults.Stop()
	b.SyncOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.SyncOnce(ctx)
		case <-b.trigger:
			b.SyncTriggered(ctx)
		case <-faults.C:
			b.RetryDue(ctx)
		}
	}
}

// SyncOnce refreshes the panel of every active server of every guild. Never
// fatal; panic-safe.
func (b *ServerRanksBoards) SyncOnce(ctx context.Context) {
	if b == nil || b.resolver == nil || b.servers == nil || b.panels == nil || b.reader == nil {
		return
	}
	b.syncWhere(ctx, func(int64, int64) bool { return true })
}

// syncServer places or refreshes one server's panel on its SERVER_RANKS route.
func (b *ServerRanksBoards) syncServer(ctx context.Context, guildRowID, serverID int64) {
	if guildRowID <= 0 || serverID <= 0 {
		return
	}
	channel, found, err := b.resolver.Resolve(ctx, guildRowID, serverID, routeKeyServerRanks)
	if err != nil {
		slog.Warn("component=ranked", "event", "route_lookup_failed", "guild_id", guildRowID, "server_id", serverID, "err", err.Error())
		return // unknown route state: keep the last good panel
	}
	key := fmt.Sprintf("%s:%d", routeKeyServerRanks, serverID)
	if !found || channel == "" {
		_, _ = b.panels.Sync(ctx, guildRowID, key, nil, PanelContent{}, false, true)
		return
	}
	rows, err := b.reader.ServerStandings(ctx, serverID, presentation.MaxBoardEntries)
	name := serverNameOf(b.nameFn, serverID)
	var embed *discordgo.MessageEmbed
	switch {
	case err == nil:
		embed = BuildServerRanksEmbed(ServerRanksSnapshot{ServerName: name, UpdatedAt: time.Now().UTC(), Standings: rows})
	case errors.Is(err, repository.ErrRankedIneligible):
		embed = ServerRanksInactiveEmbed(name)
	default:
		slog.Warn("component=ranked", "event", "standings_failed", "server_id", serverID, "err", err.Error())
		return // query failure: preserve last good panel
	}
	if _, err := b.panels.Sync(ctx, guildRowID, key, []string{channel}, PanelContent{Embed: embed}, true, true); err != nil {
		slog.Warn("component=ranked", "event", "panel_sync_failed", "server_id", serverID, "err", err.Error())
	}
}
