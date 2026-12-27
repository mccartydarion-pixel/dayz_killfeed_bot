package discord

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/heatmap"
	"github.com/yourname/dayz-killfeed/internal/heatmapimage"
	"github.com/yourname/dayz-killfeed/internal/presentation"
)

const routeKeyHeatmaps = "HEATMAPS"

// HeatmapQuerier is the Phase 5 heatmap read path (docs/HEATMAPS.md);
// *heatmap.Service satisfies it. The board never touches Nitrado or raw
// events - it only reads Champion's persisted aggregates.
type HeatmapQuerier interface {
	Query(ctx context.Context, req heatmap.Request) (*heatmap.Result, error)
}

const (
	// heatmapRouteCheckInterval notices a route change made outside this
	// process; the aggregate query itself only runs every refresh interval.
	heatmapRouteCheckInterval = RouteSyncInterval
	heatmapWindow             = heatmap.DefaultWindow
	heatmapResolution         = heatmap.DefaultResolution
	heatmapHotZones           = 3
	heatmapTitle              = "🗺️ PvP heatmap update"
)

// HeatmapBoard keeps one persistent PvP heatmap summary per HEATMAPS-routed
// channel of every guild, edited in place (never a new message per refresh).
// The message is recorded through RoutePanels, so a restart edits the same
// message instead of posting another.
type HeatmapBoard struct {
	resolver    RouteResolver
	servers     AllGuildServersFunc
	panels      *RoutePanels
	heatmaps    HeatmapQuerier
	serverNames ServerNameFunc
	tiles       *heatmapimage.Tiles
	mapOf       MapOfServer
	interval    time.Duration
	now         func() time.Time
	trigger     chan struct{}

	mu   sync.Mutex // serializes the Run loop with setup-time SyncOnce
	last map[int64]heatmapRefresh
}

// heatmapRefresh is what one guild's board was last refreshed for and when.
type heatmapRefresh struct {
	sig string
	at  time.Time
	// faultRetry is the last pass made only because a faulted channel was due for another try.
	faultRetry time.Time
}

// heatmapFaultRetryGap bounds how often a due fault makes the board build its content between
// refreshes. The try itself restarts the channel's ten-minute wait; this only matters while the
// content cannot be built (the aggregate query fails), when no try is made at all.
const heatmapFaultRetryGap = time.Minute

func NewHeatmapBoard(resolver RouteResolver, servers AllGuildServersFunc, panels *RoutePanels, heatmaps HeatmapQuerier, interval time.Duration) *HeatmapBoard {
	return &HeatmapBoard{resolver: resolver, servers: servers, panels: panels, heatmaps: heatmaps, interval: interval, now: time.Now, trigger: make(chan struct{}, 1), last: map[int64]heatmapRefresh{}}
}

// MapOfServer returns a server's DayZ map key and edge in metres (ok=false when unknown).
type MapOfServer func(ctx context.Context, serverID int64) (mapKey string, sizeMetres float64, ok bool)

// SetPicture turns on the map picture (docs/HEATMAPS.md "Picture"): tiles draws the background
// and mapOf says which map each server runs.
func (b *HeatmapBoard) SetPicture(tiles *heatmapimage.Tiles, mapOf MapOfServer) {
	if b != nil {
		b.tiles, b.mapOf = tiles, mapOf
	}
}

const heatmapPictureName = "heatmap.png"

// attachPicture draws the first server's cells on its map and shows the picture in the card. A
// failure leaves the card as text.
func (b *HeatmapBoard) attachPicture(ctx context.Context, content *PanelContent, serverIDs []int64, sections []heatmapSection) {
	if b.mapOf == nil || len(serverIDs) == 0 || len(sections) == 0 || content.Embed == nil {
		return
	}
	mapKey, size, ok := b.mapOf(ctx, serverIDs[0])
	if !ok {
		return
	}
	var points []heatmapimage.Point
	if r := sections[0].Result; r != nil {
		for _, c := range r.Cells {
			points = append(points, heatmapimage.Point{X: c.CenterX, Z: c.CenterZ, Count: c.Count})
		}
	}
	png, err := heatmapimage.Render(b.tiles.Background(ctx, mapKey), size, points)
	if err != nil {
		slog.Warn("component=heatmap_board", "event", "heatmap_picture_failed", "err", err.Error())
		return
	}
	content.Files = []PanelFile{{Name: heatmapPictureName, ContentType: "image/png", Data: png}}
	content.Embed.Image = &discordgo.MessageEmbedImage{URL: "attachment://" + heatmapPictureName}
}

// SetServerNames labels each server's section when several servers share
// one channel.
func (b *HeatmapBoard) SetServerNames(f ServerNameFunc) {
	if b != nil {
		b.serverNames = f
	}
}

// Trigger asks for an immediate refresh (non-blocking, coalesced); nil-safe.
func (b *HeatmapBoard) Trigger() {
	if b == nil {
		return
	}
	select {
	case b.trigger <- struct{}{}:
	default:
	}
}

// Run refreshes at startup, on Trigger, when the routed channels change, and
// every interval.
func (b *HeatmapBoard) Run(ctx context.Context) {
	if b == nil {
		return
	}
	ticker := time.NewTicker(heatmapRouteCheckInterval)
	defer ticker.Stop()
	b.SyncOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.trigger:
			b.SyncOnce(ctx)
		case <-ticker.C:
			b.sync(ctx, false)
		}
	}
}

// SyncOnce refreshes every routed channel of every guild now.
func (b *HeatmapBoard) SyncOnce(ctx context.Context) { b.sync(ctx, true) }

func (b *HeatmapBoard) sync(ctx context.Context, force bool) {
	if b == nil || b.resolver == nil || b.servers == nil || b.panels == nil || b.heatmaps == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			slog.Error("component=heatmap_board", "msg", "sync panic recovered", "panic", fmt.Sprint(r))
		}
	}()
	guilds, err := b.servers(ctx)
	if err != nil {
		slog.Warn("component=heatmap_board", "event", "heatmap_board_servers_failed", "err", err.Error())
		return
	}
	for _, g := range guilds {
		b.syncGuild(ctx, g, force)
	}
}

// syncGuild refreshes one guild's routed channels (when due, unless forced).
func (b *HeatmapBoard) syncGuild(ctx context.Context, g GuildServers, force bool) {
	guildRowID := g.GuildRowID
	byChannel := map[string][]int64{}
	var order []string
	lookupErrs := 0
	for _, serverID := range g.ServerIDs {
		ch, found, rerr := b.resolver.Resolve(ctx, guildRowID, serverID, routeKeyHeatmaps)
		if rerr != nil {
			lookupErrs++
			slog.Warn("component=discord", "event", "channel_route_fallback", "route_key", routeKeyHeatmaps, "guild_id", guildRowID, "server_id", serverID, "reason", "lookup_error", "err", rerr.Error())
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
	sig := routeSignature(byChannel, order)
	if last := b.last[guildRowID]; !force && sig == last.sig && now.Sub(last.at) < b.interval {
		// Nothing new to show. A channel that was refused is still tried again when its retry is
		// due: otherwise a repaired channel would stay empty until the next refresh, hours away.
		if now.Sub(last.faultRetry) < heatmapFaultRetryGap || !b.panels.RetryDue(guildRowID, routeKeyHeatmaps) {
			return
		}
		last.faultRetry = now
		b.last[guildRowID] = last
	}

	to := now.UTC()
	from := to.Add(-heatmapWindow)
	contentFor := func(channelID string) (PanelContent, error) {
		sections := make([]heatmapSection, 0, len(byChannel[channelID]))
		for _, serverID := range byChannel[channelID] {
			res, qerr := b.heatmaps.Query(ctx, heatmap.Request{GuildID: guildRowID, ServerID: serverID, Type: heatmap.TypePvPKills, From: from, To: to, Resolution: heatmapResolution})
			if qerr != nil {
				return PanelContent{}, qerr // this channel keeps its last good summary
			}
			name := ""
			if b.serverNames != nil {
				name = b.serverNames(serverID)
			}
			sections = append(sections, heatmapSection{ServerName: name, Result: res})
		}
		content := PanelContent{Embed: BuildHeatmapSummaryEmbed(sections, heatmapWindow, heatmapResolution, to)}
		b.attachPicture(ctx, &content, byChannel[channelID], sections)
		return content, nil
	}
	if _, err := b.panels.SyncEach(ctx, guildRowID, routeKeyHeatmaps, order, contentFor, lookupErrs == 0); err != nil {
		slog.Warn("component=heatmap_board", "event", "heatmap_board_sync_failed", "guild_id", guildRowID, "err", err.Error())
		return
	}
	b.last[guildRowID] = heatmapRefresh{sig: sig, at: now, faultRetry: b.last[guildRowID].faultRetry}
}

func routeSignature(byChannel map[string][]int64, order []string) string {
	keys := append([]string(nil), order...)
	sort.Strings(keys)
	var sb strings.Builder
	for _, ch := range keys {
		fmt.Fprintf(&sb, "%s=%v;", ch, byChannel[ch])
	}
	return sb.String()
}

// heatmapSection is one server's aggregate inside a channel's summary.
type heatmapSection struct {
	ServerName string
	Result     *heatmap.Result
}

// BuildHeatmapSummaryEmbed renders the PvP heatmap summary from real Phase 5
// aggregates only. Zero activity is reported as zero - never padded with
// invented hot zones.
func BuildHeatmapSummaryEmbed(sections []heatmapSection, window time.Duration, resolution int, at time.Time) *discordgo.MessageEmbed {
	embed := presentation.NewChampionEmbed(heatmapTitle, presentation.CombatRed)
	embed.Fields = []*discordgo.MessageEmbedField{
		{Name: "Window", Value: heatmapWindowLabel(window), Inline: true},
		{Name: "Type", Value: "PvP kills", Inline: true},
		{Name: "Resolution", Value: presentation.FormatWholeDistance(float64(resolution)), Inline: true},
	}
	multi := len(sections) > 1
	for _, s := range sections {
		var total int64
		var cells []heatmap.Cell
		if s.Result != nil {
			total, cells = s.Result.TotalEvents, s.Result.Cells
		}
		prefix := ""
		if multi && strings.TrimSpace(s.ServerName) != "" {
			prefix = presentation.SafeName(s.ServerName, 60) + " • "
		}
		embed.Fields = append(embed.Fields,
			&discordgo.MessageEmbedField{Name: prefix + "Activity", Value: presentation.Plural(total, "event", "events")},
			&discordgo.MessageEmbedField{Name: prefix + "Hot zones", Value: hotZonesText(cells)},
		)
	}
	embed.Footer = presentation.Footer("", presentation.FooterAutoRefresh)
	presentation.StampEmbed(embed, at)
	return embed
}

// hotZonesText lists the busiest cells, most kills first (ties by position
// so the text is stable between refreshes).
func hotZonesText(cells []heatmap.Cell) string {
	if len(cells) == 0 {
		return "No PvP kills recorded in this window."
	}
	sorted := append([]heatmap.Cell(nil), cells...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Count != sorted[j].Count {
			return sorted[i].Count > sorted[j].Count
		}
		if sorted[i].CellX != sorted[j].CellX {
			return sorted[i].CellX < sorted[j].CellX
		}
		return sorted[i].CellZ < sorted[j].CellZ
	})
	if len(sorted) > heatmapHotZones {
		sorted = sorted[:heatmapHotZones]
	}
	lines := make([]string, 0, len(sorted))
	for i, c := range sorted {
		lines = append(lines, fmt.Sprintf("`#%d` X: %s • Z: %s — **%s**", i+1,
			presentation.FormatThousands(int64(math.Round(c.CenterX))),
			presentation.FormatThousands(int64(math.Round(c.CenterZ))),
			presentation.Plural(c.Count, "kill", "kills")))
	}
	return strings.Join(lines, "\n")
}

func heatmapWindowLabel(d time.Duration) string {
	if h := int(d.Hours()); h > 0 && d%time.Hour == 0 {
		return "Last " + presentation.Plural(int64(h), "hour", "hours")
	}
	return "Last " + d.String()
}
