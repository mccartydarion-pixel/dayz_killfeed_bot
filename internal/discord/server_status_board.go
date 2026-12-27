package discord

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/presentation"
)

const routeKeyServerStatus = "SERVER_STATUS"

const (
	serverStatusInterval = RouteSyncInterval
	// serverStatusLinkStale: no successful ADM poll for this long means
	// Champion's link to the server's logs is degraded.
	serverStatusLinkStale = 3 * time.Minute
)

// ServerStatusBoard keeps one persistent server-status message per
// SERVER_STATUS-routed channel of every guild, edited in place through
// RoutePanels (so restarts and route changes never duplicate it). It shows
// only what the server workers actually observe - Champion's ADM link, log
// freshness and the tracked online count. There is no uptime, latency or
// game-server power state: Champion does not measure them.
type ServerStatusBoard struct {
	resolver    RouteResolver
	servers     AllGuildServersFunc
	panels      *RoutePanels
	serverNames ServerNameFunc
	// maintenance reports a server whose maintenance switch is on; nil: none is.
	maintenance func(serverID int64) bool
	// facts adds what the host and the owner's settings say; nil: nothing.
	facts   func(ctx context.Context, guildRowID, serverID int64) ServerStatusFacts
	now     func() time.Time
	trigger chan struct{}

	mu        sync.Mutex
	snapshots map[int64]killfeed.AdmSnapshot
	games     map[int64]GameServerStatus
	syncMu    sync.Mutex
}

// GameServerStatus is what Champion can tell about the game process itself from its log files
// (docs/SERVER_DOWN_ALERT.md). The zero value means "nothing known" and adds nothing to the board.
type GameServerStatus struct {
	// State is "ONLINE", "RESTARTING" or "DOWN"; anything else is shown as unknown.
	State string
	// StartedAt is when the current run started; NextRestart is about when the next start is
	// expected. Both are zero when unknown.
	StartedAt   time.Time
	NextRestart time.Time
	// DownSince is when the logs stopped, while State is "DOWN".
	DownSince time.Time
}

// SetMaintenance sets the check for servers under maintenance, which the board says. Call before
// Run.
func (b *ServerStatusBoard) SetMaintenance(f func(serverID int64) bool) { b.maintenance = f }

// ServerStatusFacts is what is known about a server besides its logs. Zero values are unknown and
// add nothing to the board.
type ServerStatusFacts struct {
	Slots   int
	MapName string
	// HostStopped: the host itself says, in a current answer, that the game server is stopped.
	HostStopped bool
}

// SetFacts sets where the board reads them. With it, a server whose logs went quiet is called "not
// running" only when the host confirms it. Call before Run.
func (b *ServerStatusBoard) SetFacts(f func(ctx context.Context, guildRowID, serverID int64) ServerStatusFacts) {
	b.facts = f
}

// ObserveGame records one server's game status and refreshes the board when it changed. The
// board is one message edited in place, so a restart never adds a message.
func (b *ServerStatusBoard) ObserveGame(serverID int64, g GameServerStatus) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.games == nil {
		b.games = map[int64]GameServerStatus{}
	}
	changed := b.games[serverID] != g
	b.games[serverID] = g
	b.mu.Unlock()
	if changed {
		b.Trigger()
	}
}

func NewServerStatusBoard(resolver RouteResolver, servers AllGuildServersFunc, panels *RoutePanels) *ServerStatusBoard {
	return &ServerStatusBoard{resolver: resolver, servers: servers, panels: panels, now: time.Now, trigger: make(chan struct{}, 1), snapshots: map[int64]killfeed.AdmSnapshot{}}
}

// SetServerNames labels each server's section.
func (b *ServerStatusBoard) SetServerNames(f ServerNameFunc) {
	if b != nil {
		b.serverNames = f
	}
}

// Observe records one server's latest ADM snapshot (fed by its worker).
func (b *ServerStatusBoard) Observe(serverID int64, snap killfeed.AdmSnapshot) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.snapshots[serverID] = snap
	b.mu.Unlock()
}

// Trigger asks for an immediate reconcile (non-blocking, coalesced); nil-safe.
func (b *ServerStatusBoard) Trigger() {
	if b == nil {
		return
	}
	select {
	case b.trigger <- struct{}{}:
	default:
	}
}

// Run reconciles at startup, on Trigger and every interval. Unchanged content
// is never re-edited (RoutePanels.SyncEach skips it).
func (b *ServerStatusBoard) Run(ctx context.Context) {
	if b == nil {
		return
	}
	ticker := time.NewTicker(serverStatusInterval)
	defer ticker.Stop()
	b.SyncOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.trigger:
			b.SyncOnce(ctx)
		case <-ticker.C:
			b.SyncOnce(ctx)
		}
	}
}

// SyncOnce places or refreshes the status message in every routed channel of
// every guild.
func (b *ServerStatusBoard) SyncOnce(ctx context.Context) {
	if b == nil || b.resolver == nil || b.servers == nil || b.panels == nil {
		return
	}
	b.syncMu.Lock()
	defer b.syncMu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			slog.Error("component=server_status", "msg", "sync panic recovered", "panic", fmt.Sprint(r))
		}
	}()
	guilds, err := b.servers(ctx)
	if err != nil {
		slog.Warn("component=server_status", "event", "server_status_servers_failed", "err", err.Error())
		return
	}
	for _, g := range guilds {
		b.syncGuild(ctx, g)
	}
}

// syncGuild places or refreshes one guild's status messages.
func (b *ServerStatusBoard) syncGuild(ctx context.Context, g GuildServers) {
	guildRowID := g.GuildRowID
	byChannel := map[string][]int64{}
	var order []string
	lookupErrs := 0
	for _, serverID := range g.ServerIDs {
		ch, found, rerr := b.resolver.Resolve(ctx, guildRowID, serverID, routeKeyServerStatus)
		if rerr != nil {
			lookupErrs++
			slog.Warn("component=discord", "event", "channel_route_fallback", "route_key", routeKeyServerStatus, "guild_id", guildRowID, "server_id", serverID, "reason", "lookup_error", "err", rerr.Error())
			continue
		}
		if !found || ch == "" {
			continue
		}
		if _, seen := byChannel[ch]; !seen {
			order = append(order, ch)
		}
		byChannel[ch] = append(byChannel[ch], serverID)
	}
	if len(order) == 0 && lookupErrs > 0 {
		return // unknown state: leave whatever is live
	}
	now := b.now()
	contentFor := func(channelID string) (PanelContent, error) {
		sections := make([]ServerStatusSection, 0, len(byChannel[channelID]))
		// Read outside the lock: the check may go to the database.
		maintenance := map[int64]bool{}
		if b.maintenance != nil {
			for _, serverID := range byChannel[channelID] {
				maintenance[serverID] = b.maintenance(serverID)
			}
		}
		facts := map[int64]ServerStatusFacts{}
		if b.facts != nil {
			for _, serverID := range byChannel[channelID] {
				facts[serverID] = b.facts(ctx, guildRowID, serverID)
			}
		}
		b.mu.Lock()
		for _, serverID := range byChannel[channelID] {
			snap, seen := b.snapshots[serverID]
			name := ""
			if b.serverNames != nil {
				name = b.serverNames(serverID)
			}
			sections = append(sections, ServerStatusSection{ServerName: name, Seen: seen, Snapshot: snap, Game: b.games[serverID], Maintenance: maintenance[serverID],
				Facts: facts[serverID], Unconfirmed: b.facts != nil && !facts[serverID].HostStopped})
		}
		b.mu.Unlock()
		return PanelContent{Embed: BuildServerStatusEmbed(sections, now)}, nil
	}
	if _, err := b.panels.SyncEach(ctx, guildRowID, routeKeyServerStatus, order, contentFor, lookupErrs == 0); err != nil {
		slog.Warn("component=server_status", "event", "server_status_sync_failed", "guild_id", guildRowID, "err", err.Error())
	}
}

// ServerStatusSection is one server inside a status message.
type ServerStatusSection struct {
	ServerName string
	Seen       bool // a worker has reported at least one snapshot
	Snapshot   killfeed.AdmSnapshot
	Game       GameServerStatus
	// Maintenance is on while staff have paused the server's public feeds.
	Maintenance bool
	Facts       ServerStatusFacts
	// Unconfirmed: the host does not say the server is stopped, so quiet logs are only missing news.
	Unconfirmed bool
}

// gameServerLines are the board's lines about the game process: its state, when it last
// restarted and about when the next restart is due. Discord timestamps keep the text the same
// between refreshes, so the message is edited only when something changed.
func gameServerLines(g GameServerStatus, unconfirmed bool) []string {
	var lines []string
	switch g.State {
	case "ONLINE":
		lines = append(lines, "**Game server:** 🟢 Online")
	case "RESTARTING":
		lines = append(lines, "**Game server:** 🔄 Restarting")
	case "DOWN":
		line := "**Game server:** 🔴 Not running"
		if unconfirmed {
			line = "**Game server:** 🟡 No recent data"
		}
		if !g.DownSince.IsZero() {
			line += " since " + presentation.Timestamp(g.DownSince, 't') + " (" + presentation.Timestamp(g.DownSince, 'R') + ")"
		}
		lines = append(lines, line)
	default:
		return nil
	}
	if !g.StartedAt.IsZero() {
		lines = append(lines, "**Last restart:** "+presentation.Timestamp(g.StartedAt, 't')+" ("+presentation.Timestamp(g.StartedAt, 'R')+")")
	}
	if g.State == "ONLINE" && !g.NextRestart.IsZero() {
		lines = append(lines, "**Next restart:** about "+presentation.Timestamp(g.NextRestart, 't')+" ("+presentation.Timestamp(g.NextRestart, 'R')+")")
	}
	return lines
}

// The four states of Champion's link to a server's ADM logs, as the board words them.
const (
	ServerLinkWaiting   = "Waiting for first poll"
	ServerLinkDegraded  = "Degraded"
	ServerLinkLocating  = "Locating log"
	ServerLinkConnected = "Connected"
)

// ServerStatusLink classifies Champion's link to a server's ADM logs.
func ServerStatusLink(s ServerStatusSection, now time.Time) string {
	switch {
	case !s.Seen || s.Snapshot.LastPoll.IsZero():
		return ServerLinkWaiting
	case now.Sub(s.Snapshot.LastPoll) > serverStatusLinkStale:
		return ServerLinkDegraded
	case s.Snapshot.State != killfeed.StatePolling:
		return ServerLinkLocating
	default:
		return ServerLinkConnected
	}
}

// serverStatusColor is the board's colour, by meaning: red when a game server is not running,
// amber while one restarts or is under maintenance, or as soon as one server's link is degraded, green when every server is connected, neutral while there is nothing to judge yet
// (no server, or still waiting for a first poll or for the log).
func serverStatusColor(sections []ServerStatusSection, now time.Time) int {
	if len(sections) == 0 {
		return presentation.Neutral
	}
	color := presentation.Green
	for _, s := range sections {
		if s.Game.State == "DOWN" && !s.Unconfirmed {
			return presentation.ErrorRed
		}
	}
	for _, s := range sections {
		if s.Game.State == "RESTARTING" || s.Game.State == "DOWN" || s.Maintenance {
			return presentation.Amber
		}
	}
	for _, s := range sections {
		switch ServerStatusLink(s, now) {
		case ServerLinkDegraded:
			return presentation.Amber
		case ServerLinkWaiting, ServerLinkLocating:
			color = presentation.Neutral
		}
	}
	return color
}

// BuildServerStatusEmbed renders the status message from observed values
// only. Relative Discord timestamps keep the text stable between refreshes,
// so an unchanged server is never re-edited.
func BuildServerStatusEmbed(sections []ServerStatusSection, now time.Time) *discordgo.MessageEmbed {
	embed := presentation.NewChampionEmbed("📡 Server status", serverStatusColor(sections, now))
	if len(sections) == 0 {
		embed.Description = "No server is connected to this channel yet."
	}
	for _, s := range sections {
		title := "Server"
		if strings.TrimSpace(s.ServerName) != "" {
			title = presentation.SafeName(s.ServerName, 60)
		}
		var lines []string
		if s.Maintenance {
			lines = append(lines, "🛠️ **Under maintenance:** Champion's public feeds for this server are paused.")
		}
		lines = append(append(lines, gameServerLines(s.Game, s.Unconfirmed)...), "**Champion link:** "+ServerStatusLink(s, now))
		if s.Seen {
			if !s.Snapshot.LastLogChange.IsZero() {
				lines = append(lines, "**ADM log:** updated "+presentation.Timestamp(s.Snapshot.LastLogChange, 'R'))
			}
			label := "**Players online:** "
			if s.Game.State == "DOWN" {
				label = "**Last known players:** " // from before the logs went quiet
			}
			players := label + presentation.FormatThousands(int64(s.Snapshot.OnlineCount))
			if s.Facts.Slots > 0 {
				players += " / " + presentation.FormatThousands(int64(s.Facts.Slots))
			}
			if s.Game.State != "DOWN" || s.Unconfirmed {
				lines = append(lines, players)
			}
		}
		if s.Facts.MapName != "" {
			lines = append(lines, "**Map:** "+presentation.SafeName(s.Facts.MapName, 60))
		}
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: title, Value: strings.Join(lines, "\n")})
	}
	embed.Footer = presentation.Footer("", presentation.FooterAutoRefresh)
	return embed
}
