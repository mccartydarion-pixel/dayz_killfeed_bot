package app

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Champion Channel System V2 (docs/SAAS_API.md "Channel layout").
//
// A route key names a feature (KILLFEED); a destination is the Discord
// channel one or more routes share. KILLFEED and PVE_FEED now have
// separate destinations. FEATURE ROUTE != DISCORD CHANNEL.
//
// NO BLANK CHANNEL policy: auto-setup creates a destination only when a
// route anchoring it has a working producer, and after setup every created
// channel must show Champion content - its persistent panel, or one starter
// card for a live feed that has not produced an event yet.

// ChannelHealth is one destination's or route's state after setup.
type ChannelHealth string

const (
	// HealthActive: a real publisher or panel is connected.
	HealthActive ChannelHealth = "ACTIVE"
	// HealthDisabled: the customer turned the feature off.
	HealthDisabled ChannelHealth = "DISABLED"
	// HealthNotRequired: the feature needs no Discord destination.
	HealthNotRequired ChannelHealth = "NOT_REQUIRED"
	// HealthBlocked: the backend or event source is not implemented yet.
	HealthBlocked ChannelHealth = "BLOCKED"
	// HealthBroken: it should work, but runtime verification failed.
	HealthBroken ChannelHealth = "BROKEN"
)

// Route-level details for mapped routes that do not produce yet.
const (
	detailNotYetProducing = "NOT_YET_PRODUCING_EVENTS"
	detailSourceBlocked   = "SOURCE_BLOCKED"
)

const (
	categoryLive  = "LIVE"
	categoryHub   = "HUB"
	categoryStaff = "STAFF"
	categoryCASE  = "CASE"
)

// championCategory is one Champion-managed Discord category.
type championCategory struct {
	Key     string
	Name    string
	Private bool // hidden from @everyone; channels under it inherit that
}

var championCategories = []championCategory{
	{categoryLive, "🏆 CHAMPION • LIVE", false},
	{categoryHub, "🏆 CHAMPION • HUB", false},
	{categoryStaff, "🔒 CHAMPION • STAFF", true},
	{categoryCASE, "🔒 CHAMPION • C.A.S.E.", true},
}

// starterCard is the single restrained message a live-feed channel gets
// until its first real event.
type starterCard struct {
	Title string
	Body  string
}

// championDestination is one logical Discord destination.
type championDestination struct {
	Key         string
	Label       string
	Category    string
	ChannelName string
	// FormerNames are what Champion called this channel before. Such a channel is used as it is,
	// not doubled and not renamed.
	FormerNames []string
	// Routes are every route key mapped to this channel. A route whose
	// producer does not exist yet (ADMIN_ALERTS, BUILD_FEED) is still mapped
	// so it is ready, but never justifies the channel on its own.
	Routes []string
	// Anchors are the routes whose working producer justifies creating the
	// channel. For a panel destination that is the panel itself.
	Anchors []string
	// Starter is posted once when a feed channel has no Champion content.
	// Panel destinations have none: their panel is their content.
	Starter *starterCard
	// Voice marks the online-players counter: a display-only voice channel
	// whose name is its content (ChannelName is its initial name).
	Voice bool
}

// championDestinations is Champion's default Discord layout.
var championDestinations = []championDestination{
	{
		Key: "COMBAT_FEED", Label: "Combat Feed", Category: categoryLive, ChannelName: "🔫・combat-feed",
		Routes: []string{"KILLFEED"}, Anchors: []string{"KILLFEED"},
		Starter: &starterCard{"🔫 Combat feed", "Player-versus-player eliminations will appear here."},
	},
	{
		Key: "PVE_FEED", Label: "PvE & Death Feed", Category: categoryLive, ChannelName: "☠️・pve-feed",
		Routes: []string{"PVE_FEED"}, Anchors: []string{"PVE_FEED"},
		Starter: &starterCard{"☠️ PvE and death feed", "Deaths, suicides, and supported PvE events will appear here."},
	},
	{
		Key: "HITFEED", Label: "Hitfeed", Category: categoryLive, ChannelName: "🎯・hitfeed",
		Routes: []string{"HITFEED"}, Anchors: []string{"HITFEED"},
		Starter: &starterCard{"🎯 Hitfeed", "Champion hit reports will appear here."},
	},
	{
		Key: "BOUNTIES", Label: "Bounties", Category: categoryLive, ChannelName: "💀・bounties",
		Routes: []string{"BOUNTY", "BOUNTY_TRACKING"}, Anchors: []string{"BOUNTY"},
	},
	{
		Key: "CONNECTIONS", Label: "Connections", Category: categoryLive, ChannelName: "🟢・connections",
		Routes: []string{"CONNECTIONS"}, Anchors: []string{"CONNECTIONS"},
		Starter: &starterCard{"🟢 Connections", "Player connection and disconnection activity will appear here."},
	},
	{
		Key: "HEATMAPS", Label: "Heatmaps", Category: categoryLive, ChannelName: "🗺️・heatmaps",
		Routes: []string{"HEATMAPS"}, Anchors: []string{"HEATMAPS"},
	},
	{
		Key: "SERVER_STATUS", Label: "Server Status", Category: categoryHub, ChannelName: "📡・server-status",
		Routes: []string{"SERVER_STATUS"}, Anchors: []string{"SERVER_STATUS"},
	},
	{
		Key: "EVENTS", Label: "Events", Category: categoryHub, ChannelName: "🏁・events",
		Routes: []string{"EVENTS"}, Anchors: []string{"EVENTS"},
		Starter: &starterCard{"🏁 Server events", "Server events are announced here: an **upcoming** card when an event is scheduled, a **started** card when it goes live, and the **results** when it ends."},
	},
	{
		Key: "LEADERBOARDS", Label: "Leaderboards", Category: categoryHub, ChannelName: "📊・leaderboards",
		Routes: []string{"AUTO_LEADERBOARD", "STATS_LEADERBOARDS"}, Anchors: []string{"AUTO_LEADERBOARD", "STATS_LEADERBOARDS"},
	},
	{
		Key: "SERVER_RANKS", Label: "Server Ranks", Category: categoryHub, ChannelName: "🎖️・server-ranks",
		Routes: []string{"SERVER_RANKS"}, Anchors: []string{"SERVER_RANKS"},
	},
	{
		Key: "FACTION_RECRUITMENT", Label: "Faction Recruitment", Category: categoryHub, ChannelName: "🛡️・faction-recruitment",
		Routes: []string{"FACTION_RECRUITMENT"}, Anchors: []string{"FACTION_RECRUITMENT"},
		Starter: &starterCard{"🛡️ Faction recruitment", "Faction leaders post their recruitment cards here from the Champion website. Press **Join** on an open faction to join instantly, or **Apply** on an invite-only faction to send the leader a request."},
	},
	{
		Key: "PLAYER_LINK", Label: "Link Account", Category: categoryHub, ChannelName: "🔗・link-account", FormerNames: []string{"🔗・player-link"},
		Routes: []string{"LINK_GAMERTAG"}, Anchors: []string{"LINK_GAMERTAG"},
	},
	{
		Key: "ECONOMY", Label: "Economy", Category: categoryHub, ChannelName: "💰・economy",
		Routes: []string{"ECONOMY", "SHOP"}, Anchors: []string{"ECONOMY", "SHOP"},
		Starter: &starterCard{"💰 Champion economy", "Champion Points and shop activity will appear here."},
	},
	{
		Key: "DONATION_PERKS", Label: "Donations & Perks", Category: categoryHub, ChannelName: "💎・donations-perks",
		Routes: []string{"DONATION_PERKS"}, Anchors: []string{"DONATION_PERKS"},
		Starter: &starterCard{"💎 Donations and perks", "Supporters who pick up a perk in the Player Hub are thanked here, with this month's top supporters."},
	},
	{
		Key: "ONLINE_COUNTER", Label: "Players Online", Category: categoryHub, ChannelName: discord.OnlineCounterName(0, 0),
		Routes: []string{"ONLINE_COUNTER"}, Anchors: []string{"ONLINE_COUNTER"}, Voice: true,
	},
	{
		Key: "CASE_STATUS", Label: "C.A.S.E. Status", Category: categoryCASE, ChannelName: "🛡️・case-status",
		Routes: []string{"CASE_STATUS"}, Anchors: []string{"CASE_STATUS"},
		Starter: &starterCard{"🛡️ C.A.S.E. STATUS • INFORMATION ONLY", "C.A.S.E. evidence-quality and detector readiness are available in the authorized dashboard.\n\n**Current boundary**\n• CASE-MOV-001: BLOCKED\n• Safe speed pairs: 0\n• Enforcement: DISABLED\n\nThis channel is a setup information card, not live telemetry or a cheating verdict."},
	},
	{
		Key: "CASE_EVIDENCE", Label: "C.A.S.E. Evidence", Category: categoryCASE, ChannelName: "📁・case-evidence",
		Routes: []string{"CASE_EVIDENCE"}, Anchors: []string{"CASE_EVIDENCE"},
		Starter: &starterCard{"📁 C.A.S.E. EVIDENCE • STAFF GUIDE", "Review source quality through the authenticated, installation-scoped C.A.S.E. dashboard. No player evidence, ADM paths, coordinates, or private links are posted here automatically.\n\nThe retained sample is bounded and does not prove complete ADM coverage. No finding or case is currently generated."},
	},
	{
		Key: "CASE_ALERTS", Label: "C.A.S.E. Alerts", Category: categoryCASE, ChannelName: "🚨・case-alerts",
		Routes: []string{"CASE_ALERTS"}, Anchors: []string{"CASE_ALERTS"},
		Starter: &starterCard{"🚨 C.A.S.E. ALERTS • NOT ENABLED", "Reserved for a separately reviewed future staff finding publisher. **No live detection or cheating notifications are active.**\n\nCASE-MOV-001 remains BLOCKED; no scores, accusations, bans, kicks, or enforcement. This setup card is not evidence about any player."},
	},
	{
		Key: "ADMIN_LOGS", Label: "Admin Logs", Category: categoryStaff, ChannelName: "🛡️・admin-logs",
		Routes: []string{"ADMIN_LOGS", "ADMIN_ALERTS", "BUILD_FEED"}, Anchors: []string{"ADMIN_LOGS", "ADMIN_ALERTS", "BUILD_FEED"},
		Starter: &starterCard{"🛡️ Admin logs", "Champion staff operations will appear here.\n\n**Includes**\n• ADM log health\n• Operational alerts\n• Build activity, when the server logs it"},
	},
}

// routeProducer is what actually publishes a route today.
type routeProducer struct {
	Health ChannelHealth
	Detail string
}

// routeProducerAudit is the audited producer behind every route key -
// verified against the runtime code, never assumed from the layout. App.
// channelRouteProducers downgrades these to BROKEN when the producer is not
// instantiated in this process.
var routeProducerAudit = map[string]routeProducer{
	"KILLFEED":            {HealthActive, "KillfeedPublisher (per server worker)"},
	"PVE_FEED":            {HealthActive, "PveFeedPublisher (per server worker)"},
	"HITFEED":             {HealthActive, "HitfeedPublisher (per server worker)"},
	"BOUNTY":              {HealthActive, "BountyBoard persistent board"},
	"BOUNTY_TRACKING":     {HealthActive, "BountyTracker lifecycle feed"},
	"CONNECTIONS":         {HealthActive, "ConnectionsPublisher (per server worker)"},
	"HEATMAPS":            {HealthActive, "HeatmapBoard PvP heatmap summary (Phase 5 aggregates)"},
	"SERVER_STATUS":       {HealthActive, "ServerStatusBoard persistent server status (per-server ADM state)"},
	"EVENTS":              {HealthActive, "Event builder announcements (upcoming, started, results) via LiveCompletionPublisher"},
	"FACTION_RECRUITMENT": {HealthActive, "FactionRecruitment cards published by faction leaders from the website"},
	"ONLINE_COUNTER":      {HealthActive, "VoiceChannelCounter online-player count"},
	"AUTO_LEADERBOARD":    {HealthActive, "LeaderboardScheduler persistent leaderboard"},
	"SERVER_RANKS":        {HealthActive, "ServerRanksBoard persistent per-server panel"},
	"STATS_LEADERBOARDS":  {HealthActive, "RouteSyncer player stats panel"},
	"LINK_GAMERTAG":       {HealthActive, "RouteSyncer link panel"},
	"ECONOMY":             {HealthActive, "EconomyFeed"},
	"SHOP":                {HealthActive, "shop purchases/refunds, published by EconomyFeed on the ECONOMY route"},
	"DONATION_PERKS":      {HealthActive, "perk store purchase shout-outs with the month's top supporters"},
	"ADMIN_LOGS":          {HealthActive, "ADMMonitorPublisher ADM health (per server worker)"},
	"ADMIN_ALERTS":        {HealthActive, "AdminAlertPublisher: ADM stale, Nitrado download failures, zone/UAV/base radar intrusions"},
	// BUILD_FEED's publisher runs per server, but its source only exists when
	// the server logs build actions; channelRouteProducers reports it ACTIVE
	// once one has actually been parsed.
	"BUILD_FEED": {HealthBlocked, detailSourceBlocked + ": no build/placement line parsed yet - enable adminLogPlacement / adminLogBuildActions in the server config"},
	// Setup itself posts these fixed informational cards. These are NOT live
	// detector, evidence, or Discord finding publishers.
	"CASE_STATUS":   {HealthActive, "Setup-managed informational card; staff-requested paid Watch observation digests (privacy re-verified before every send); live diagnostics remain in the authorized dashboard"},
	"CASE_EVIDENCE": {HealthActive, "Setup-managed staff guidance only; no private evidence is published"},
	"CASE_ALERTS":   {HealthActive, "Setup-managed disabled-alert notice only; no C.A.S.E. finding publisher"},
}

// championRouteKeys is the fixed set of valid route_key values - never an
// arbitrary client-supplied string.
var championRouteKeys = func() map[string]bool {
	out := map[string]bool{}
	for _, d := range championDestinations {
		for _, r := range d.Routes {
			out[r] = true
		}
	}
	return out
}()

// channelRouteProducers returns each route's producer state in this
// process: the audit, downgraded to BROKEN where the producer it names was
// never instantiated (routing disabled, or no service behind it).
func (a *App) channelRouteProducers() map[string]routeProducer {
	if a.channelProducersOverride != nil {
		return a.channelProducersOverride()
	}
	out := make(map[string]routeProducer, len(routeProducerAudit))
	for k, v := range routeProducerAudit {
		out[k] = v
	}
	broken := func(detail string, keys ...string) {
		for _, k := range keys {
			if out[k].Health == HealthActive {
				out[k] = routeProducer{HealthBroken, detail}
			}
		}
	}
	if a.ChannelRoutes == nil {
		broken("runtime routing is not enabled", "KILLFEED", "PVE_FEED", "HITFEED", "BOUNTY", "BOUNTY_TRACKING", "CONNECTIONS",
			"HEATMAPS", "SERVER_STATUS", "ONLINE_COUNTER", "AUTO_LEADERBOARD", "STATS_LEADERBOARDS", "LINK_GAMERTAG", "ECONOMY", "SHOP", "ADMIN_LOGS")
	}
	if a.BountyBoard == nil {
		broken("bounty board is not running", "BOUNTY", "BOUNTY_TRACKING")
	}
	if a.HeatmapBoard == nil {
		broken("heatmap publisher is not running", "HEATMAPS")
	}
	if a.CompletionPublisher == nil || a.ChannelRoutes == nil {
		broken("event announcements are not running", "EVENTS")
	}
	if a.AdminAlerts == nil {
		broken("admin alert publisher is not running", "ADMIN_ALERTS")
	}
	if a.ServerStatusBoard == nil {
		broken("server status publisher is not running", "SERVER_STATUS")
	}
	if a.onlineCounter == nil {
		broken("online-player counter is not running", "ONLINE_COUNTER")
	}
	if a.ChannelRoutes != nil && a.buildActionsSeen.Load() > 0 {
		out["BUILD_FEED"] = routeProducer{HealthActive, "BuildFeedPublisher: ADM build/placement actions"}
	}
	if a.LeaderboardScheduler == nil {
		broken("leaderboard scheduler is not running", "AUTO_LEADERBOARD")
	}
	if a.ServerRanksBoards == nil {
		broken("server ranks board is not running", "SERVER_RANKS")
	}
	if a.RouteSyncer == nil {
		broken("route panel syncer is not running", "STATS_LEADERBOARDS", "LINK_GAMERTAG")
	}
	if a.EconomyService == nil {
		broken("economy service is not running", "ECONOMY", "SHOP")
	}
	if a.Perks == nil || a.ChannelRoutes == nil {
		broken("the perk store is not running", "DONATION_PERKS")
	}
	return out
}

// destinationPlan is one destination's setup decision.
type destinationPlan struct {
	Destination championDestination
	Health      ChannelHealth // ACTIVE: create/reuse the channel; anything else: skip
	Detail      string
	Routes      []RouteHealthReport
}

// planChannelLayout decides which destinations get a channel. A destination
// is ACTIVE when any anchor route's producer is ACTIVE; otherwise it takes
// the most actionable anchor state (BROKEN over DISABLED over BLOCKED).
func planChannelLayout(producers map[string]routeProducer) []destinationPlan {
	rank := map[ChannelHealth]int{HealthBroken: 3, HealthDisabled: 2, HealthBlocked: 1, HealthNotRequired: 0}
	plans := make([]destinationPlan, 0, len(championDestinations))
	for _, d := range championDestinations {
		p := destinationPlan{Destination: d, Health: HealthNotRequired}
		for _, key := range d.Routes {
			prod, ok := producers[key]
			if !ok {
				prod = routeProducer{HealthBlocked, "no producer"}
			}
			p.Routes = append(p.Routes, RouteHealthReport{RouteKey: key, Health: prod.Health, Detail: prod.Detail})
		}
		for _, key := range d.Anchors {
			prod, ok := producers[key]
			if !ok {
				prod = routeProducer{HealthBlocked, "no producer"}
			}
			if prod.Health == HealthActive {
				p.Health, p.Detail = HealthActive, ""
				break
			}
			if rank[prod.Health] > rank[p.Health] {
				p.Health, p.Detail = prod.Health, prod.Detail
			}
		}
		plans = append(plans, p)
	}
	return plans
}

// --- report DTOs --------------------------------------------------------------

// RouteHealthReport is one route's state inside a destination.
type RouteHealthReport struct {
	RouteKey string        `json:"routeKey"`
	Health   ChannelHealth `json:"health"`
	Detail   string        `json:"detail,omitempty"`
}

// DestinationChecks is the post-setup verification of one created channel.
// A channel fails setup when it exists but its producer or its visible
// Champion content is missing.
type DestinationChecks struct {
	ChannelExists     bool `json:"channelExists"`
	RouteMapped       bool `json:"routeMapped"`
	ProducerConnected bool `json:"producerConnected"`
	BotCanSend        bool `json:"botCanSend"`
	VisibleContent    bool `json:"visibleContent"`
}

func (c DestinationChecks) passed() bool {
	return c.ChannelExists && c.RouteMapped && c.ProducerConnected && c.BotCanSend && c.VisibleContent
}

// ChannelDestinationReport is one destination's outcome.
type ChannelDestinationReport struct {
	Key         string              `json:"key"`
	Label       string              `json:"label"`
	Category    string              `json:"category"`
	ChannelID   string              `json:"channelId,omitempty"`
	ChannelName string              `json:"channelName"`
	Health      ChannelHealth       `json:"health"`
	Detail      string              `json:"detail,omitempty"`
	Created     bool                `json:"created"`
	StarterSent bool                `json:"starterSent"`
	Routes      []RouteHealthReport `json:"routes"`
	Checks      *DestinationChecks  `json:"checks,omitempty"`
	// Voice marks the online-players voice counter (no messages; its name is
	// its content).
	Voice bool `json:"voice,omitempty"`
}

// RetirableChannel is a Champion-managed channel or category no route
// references any more. Champion never deletes it; the customer may.
type RetirableChannel struct {
	ChannelID    string   `json:"channelId"`
	ChannelName  string   `json:"channelName,omitempty"`
	Kind         string   `json:"kind"`   // CHANNEL | CATEGORY
	Source       string   `json:"source"` // ROUTE | LEGACY_SETUP - how Champion ownership is proven
	FormerRoutes []string `json:"formerRoutes,omitempty"`
	// ManagedByChampion is always true: only Champion-owned channels are
	// ever listed. Customer channels never appear here.
	ManagedByChampion bool `json:"managedByChampion"`
	// Blocked is why cleanup would keep this channel right now; empty means it can be selected.
	// PROTECTED | UNVERIFIED | REFERENCED | NOT_EMPTY | NOT_RETIRABLE (saas_api_channel_cleanup.go). Set only
	// where the retirable list is read from the retirement records.
	Blocked string `json:"blocked,omitempty"`
	// Protection names, for PROTECTED, the Discord server settings that use the channel.
	Protection []string `json:"protection,omitempty"`
}

// --- applying the layout ---------------------------------------------------------

// channelLayoutDiscord is the Discord surface applying the layout needs;
// discordGuildVerifier satisfies it.
type channelLayoutDiscord interface {
	ListAllGuildChannels(guildID string) ([]discord.RawGuildChannel, error)
	CreateGuildCategory(guildID, name string) (*discord.RawGuildChannel, error)
	CreatePrivateGuildCategory(guildID, name string) (*discord.RawGuildChannel, error)
	CreateGuildTextChannel(guildID, name, parentCategoryID string) (*discord.RawGuildChannel, error)
	CreateGuildVoiceCounter(guildID, name, parentCategoryID string) (*discord.RawGuildChannel, error)
	Verify(guildID, channelID string) discord.Verification
	SendChannelEmbed(channelID string, embed *discordgo.MessageEmbed) error
	ChannelHasBotMessage(channelID string) (bool, error)
}

// channelRouteWriter persists route rows; *repository.ChannelRouteRepository
// satisfies it.
type channelRouteWriter interface {
	UpsertRoute(ctx context.Context, organizationID, installationID int64, routeKey, channelID string, managedByChampion bool) error
	DeleteRoute(ctx context.Context, organizationID, installationID int64, routeKey string) error
}

type channelLayoutInput struct {
	OrganizationID, InstallationID int64
	GuildID                        string
	Existing                       []repository.ChannelRoute
	Producers                      map[string]routeProducer
	// Preserve keeps every customer-owned route exactly as it is (repair and
	// Discord /setup). Without it (one-click setup, which only runs over
	// Champion-managed routing or with force=true) every route is mapped to
	// Champion's channel.
	Preserve bool
	// ModuleOwned are the routes whose channel belongs to the official faction, recruitment and
	// economy channels (channel_modules_layout.go): it is kept whatever it is called.
	ModuleOwned map[string]bool
	// SyncPanels posts/restores persistent panels for the just-written
	// routes before verification. Optional.
	SyncPanels func(ctx context.Context)
	// Run is shared by every installation of one guild-wide /setup run. Optional.
	Run *layoutRun
	// AlertsAudience answers who can read a channel the layout is about to map ADMIN_ALERTS to
	// (admin_alerts_privacy.go). A channel that is not staff-only is not mapped; every other
	// route of the run is unaffected. Every production caller sets it; nil skips the check and
	// exists only for tests of the layout mechanics.
	AlertsAudience func(ctx context.Context, channelID string) discord.StaffAudience
}

// layoutRun is shared by the installations of one guild-wide /setup run. They point at the same
// Discord channels, so each channel's live checks (can the bot send, has it posted) run once per
// run, and the guild's channel list and permissions are read once. With deferSync the caller
// writes every installation's routes first (prepareChannelLayout), syncs the guild-wide panels
// once, then finishes each installation; otherwise the sync runs once unless a later installation
// changed its routes. One run used to repeat all of that per installation: 11 installations took
// about two minutes.
type layoutRun struct {
	mu           sync.Mutex
	checks       map[string]channelLiveCheck // by channel ID, taken after the latest panel sync
	preSync      map[string]bool             // by channel ID: had bot content before the panel sync
	panelsSynced bool
	deferSync    bool // the caller syncs panels once after every installation's routes are written

	channels     []discord.RawGuildChannel // the guild's channels, valid while haveChannels
	haveChannels bool
	perms        int64
	havePerms    bool
}

type channelLiveCheck struct {
	botCanSend bool
	has        bool
	err        error
}

func newLayoutRun() *layoutRun {
	return &layoutRun{checks: map[string]channelLiveCheck{}, preSync: map[string]bool{}}
}

// guildChannels lists the guild's channels once per run (every call outside a run).
func (r *layoutRun) guildChannels(list func() ([]discord.RawGuildChannel, error)) ([]discord.RawGuildChannel, error) {
	if r != nil {
		r.mu.Lock()
		if r.haveChannels {
			out := append([]discord.RawGuildChannel(nil), r.channels...)
			r.mu.Unlock()
			return out, nil
		}
		r.mu.Unlock()
	}
	channels, err := list()
	if err == nil && r != nil {
		r.mu.Lock()
		r.channels, r.haveChannels = append([]discord.RawGuildChannel(nil), channels...), true
		r.mu.Unlock()
	}
	return channels, err
}

// forgetChannels makes the next installation list the guild again: this one created a category or
// channel, whose Discord-side details (privacy, parent) only a fresh listing has.
func (r *layoutRun) forgetChannels() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.channels, r.haveChannels = nil, false
	r.mu.Unlock()
}

// guildPermissions reads the bot's guild permissions once per run.
func (r *layoutRun) guildPermissions(read func() (int64, error)) (int64, error) {
	if r != nil {
		r.mu.Lock()
		if r.havePerms {
			perms := r.perms
			r.mu.Unlock()
			return perms, nil
		}
		r.mu.Unlock()
	}
	perms, err := read()
	if err == nil && r != nil {
		r.mu.Lock()
		r.perms, r.havePerms = perms, true
		r.mu.Unlock()
	}
	return perms, err
}

func (r *layoutRun) preSyncHas(channelID string) (has, ok bool) {
	if r == nil {
		return false, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	has, ok = r.preSync[channelID]
	return has, ok
}

func (r *layoutRun) storePreSync(channelID string, has bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.preSync[channelID] = has
}

func (r *layoutRun) syncDeferred() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.deferSync
}

func (r *layoutRun) cached(channelID string) (channelLiveCheck, bool) {
	if r == nil {
		return channelLiveCheck{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.checks[channelID]
	return c, ok
}

func (r *layoutRun) store(channelID string, c channelLiveCheck) {
	if r == nil || c.err != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.checks[channelID] = c
}

// needsPanelSync reports whether this installation must run the guild-wide panel sync: always
// outside a shared run, otherwise only the first time or when this installation changed routes.
func (r *layoutRun) needsPanelSync(changed bool) bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.panelsSynced || changed
}

// synced records a panel sync: checks taken before it may be stale (a panel may now exist).
func (r *layoutRun) synced() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.panelsSynced = true
	r.checks = map[string]channelLiveCheck{}
}

// forEachLimited runs fn(i) for i in [0, n) with at most layoutCheckConcurrency at once.
func forEachLimited(n int, fn func(i int)) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, layoutCheckConcurrency)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			fn(i)
		}(i)
	}
	wg.Wait()
}

// LayoutSummary condenses one setup/repair run for the website and /setup.
type LayoutSummary struct {
	Created        []string `json:"created"`        // channel names created
	Reused         []string `json:"reused"`         // channel names reused
	Remapped       []string `json:"remapped"`       // route keys moved to another channel
	PanelsRepaired []string `json:"panelsRepaired"` // destinations whose panel was (re)posted
	StartersSent   []string `json:"startersSent"`   // destinations that got their one starter card
	Preserved      []string `json:"preserved"`      // customer-owned route keys left untouched
	Broken         []string `json:"broken"`         // destination keys
	Blocked        []string `json:"blocked"`        // destination keys skipped (no producer yet)
	// Held are route keys the run did not map because the channel is not staff-only
	// (ADMIN_ALERTS). The route keeps whatever it pointed at before, or stays unmapped.
	Held      []string `json:"held,omitempty"`
	Retirable int      `json:"retirable"`
}

type channelLayoutResult struct {
	Categories   map[string]discord.RawGuildChannel // by category key
	Routes       map[string]ChannelRouteInfo
	Destinations []ChannelDestinationReport
	Retirable    []RetirableChannel
	Summary      LayoutSummary
}

// errKillfeedUnavailable: the combat feed cannot be created, so there is
// nothing Champion could configure.
var errKillfeedUnavailable = fmt.Errorf("killfeed producer unavailable")

// applyChannelLayout creates or reuses every ACTIVE destination, maps its
// routes, unmaps Champion routes of skipped destinations, posts one starter
// card where a feed channel would otherwise be blank, and verifies each
// channel. Reuse is ID-first (a persisted route channel already carrying the
// V2 name), then by name under the category; a channel is created only when
// neither exists, so repeat runs never duplicate. Nothing is ever deleted in
// Discord.
func applyChannelLayout(ctx context.Context, d channelLayoutDiscord, w channelRouteWriter, in channelLayoutInput) (*channelLayoutResult, error) {
	draft, err := prepareChannelLayout(ctx, d, w, in)
	if err != nil {
		return nil, err
	}
	return draft.finish(ctx, d), nil
}

// layoutDraft is one installation's layout after its channels and routes are written (steps
// 1-3) and its panel channels read, waiting for the panel sync and verification.
type layoutDraft struct {
	in              channelLayoutInput
	result          *channelLayoutResult
	byID            map[string]discord.RawGuildChannel
	finalChannel    map[string]bool
	customerChannel map[string]bool
	panelWasBlank   map[string]bool
	changed         bool
}

// prepareChannelLayout runs applyChannelLayout up to the panel sync.
func prepareChannelLayout(ctx context.Context, d channelLayoutDiscord, w channelRouteWriter, in channelLayoutInput) (*layoutDraft, error) {
	plans := planChannelLayout(in.Producers)
	for _, p := range plans {
		if p.Destination.Key == "COMBAT_FEED" && p.Health != HealthActive {
			return nil, errKillfeedUnavailable
		}
	}

	channels, err := in.Run.guildChannels(func() ([]discord.RawGuildChannel, error) { return d.ListAllGuildChannels(in.GuildID) })
	if err != nil {
		return nil, fmt.Errorf("list guild channels: %w", err)
	}
	byID := make(map[string]discord.RawGuildChannel, len(channels))
	for _, ch := range channels {
		byID[ch.ID] = ch
	}
	existing := make(map[string]repository.ChannelRoute, len(in.Existing))
	for _, r := range in.Existing {
		existing[r.RouteKey] = r
	}
	customer := func(key string) (repository.ChannelRoute, bool) {
		r, ok := existing[key]
		if _, live := byID[r.ChannelID]; key == routeRepairCounterRoute && !live {
			// The players-online counter's voice channel was deleted. Its route can only be moved
			// to another counter channel, so keeping a dead one would leave this repair - the way
			// back the diagnosis names - without any effect. Text routes stay the owner's choice.
			return r, false
		}
		return r, ok && in.Preserve && !r.ManagedByChampion
	}

	// 1. ID-first reuse: a persisted route channel that already is this
	//    destination's V2 channel. Its parent hints the category.
	reused := map[string]discord.RawGuildChannel{}
	categoryHint := map[string]string{}
	for _, p := range plans {
		if p.Health != HealthActive {
			continue
		}
		for _, key := range p.Destination.Routes {
			r, ok := existing[key]
			if !ok {
				continue
			}
			ch, ok := byID[r.ChannelID]
			if ok && in.ModuleOwned[key] && panelCapable(ch) {
				reused[p.Destination.Key] = ch // its category is not this layout's: no hint
				break
			}
			if ok && p.Destination.matches(ch) && (p.Destination.Category != categoryCASE || (byID[ch.ParentID].Private && !byID[ch.ParentID].PublicViewOverride && !ch.PublicViewOverride)) {
				reused[p.Destination.Key] = ch
				if parent, ok := byID[ch.ParentID]; ok && parent.Type == discordgo.ChannelTypeGuildCategory && categoryHint[p.Destination.Category] == "" {
					categoryHint[p.Destination.Category] = parent.ID
				}
				break
			}
		}
	}

	// A destination whose every route is customer-owned (and preserved)
	// needs no Champion channel at all.
	allCustomer := func(dest championDestination) bool {
		for _, key := range dest.Routes {
			if _, ok := customer(key); !ok {
				return false
			}
		}
		return true
	}

	// 2. Categories, only those an ACTIVE destination with a Champion channel
	//    needs.
	needed := map[string]bool{}
	for _, p := range plans {
		if p.Health == HealthActive && !allCustomer(p.Destination) {
			needed[p.Destination.Category] = true
		}
	}
	categories := map[string]discord.RawGuildChannel{}
	createdAny := false // a category or channel this installation created
	defer func() {
		if createdAny {
			in.Run.forgetChannels()
		}
	}()
	for _, cat := range championCategories {
		if !needed[cat.Key] {
			continue
		}
		resolved, err := resolveLayoutCategory(d, in.GuildID, channels, cat, categoryHint[cat.Key])
		if err != nil {
			return nil, fmt.Errorf("category %s: %w", cat.Key, err)
		}
		if _, known := byID[resolved.ID]; !known {
			createdAny = true
		}
		categories[cat.Key] = resolved
	}

	// 3. Channels, then routes.
	result := &channelLayoutResult{Categories: categories, Routes: map[string]ChannelRouteInfo{}}
	sum := &result.Summary
	changed := false // a channel created or a route written or removed by this installation
	finalChannel := map[string]bool{}
	customerChannel := map[string]bool{} // destination keys served by a customer channel
	for _, p := range plans {
		dest := p.Destination
		report := ChannelDestinationReport{Key: dest.Key, Label: dest.Label, Category: dest.Category, ChannelName: dest.ChannelName, Health: p.Health, Detail: p.Detail, Routes: p.Routes, Voice: dest.Voice}
		if p.Health != HealthActive {
			// No producer: no channel, and no Champion route left pointing
			// at a channel nothing will ever post to. A customer's own route
			// is left alone.
			for _, key := range dest.Routes {
				if r, ok := existing[key]; ok && r.ManagedByChampion {
					if err := w.DeleteRoute(ctx, in.OrganizationID, in.InstallationID, key); err != nil {
						return nil, fmt.Errorf("unmap route %s: %w", key, err)
					}
					changed = true
				}
			}
			if p.Health == HealthBlocked || p.Health == HealthDisabled || p.Health == HealthNotRequired {
				sum.Blocked = append(sum.Blocked, dest.Key)
			} else {
				sum.Broken = append(sum.Broken, dest.Key)
			}
			result.Destinations = append(result.Destinations, report)
			continue
		}

		var ch discord.RawGuildChannel
		if allCustomer(dest) {
			// Served entirely by the customer's own channel: verified, never
			// written to.
			r, _ := customer(dest.Routes[0])
			ch = byID[r.ChannelID]
			if ch.ID == "" {
				ch.ID = r.ChannelID
			}
			customerChannel[dest.Key] = true
			report.Detail = "customer-owned channel preserved"
		} else {
			var created bool
			ch, created, err = resolveLayoutChannel(d, in.GuildID, channels, categories[dest.Category].ID, dest, reused[dest.Key])
			if err != nil {
				return nil, fmt.Errorf("channel %s: %w", dest.Key, err)
			}
			report.Created = created
			if created {
				changed, createdAny = true, true
				sum.Created = append(sum.Created, ch.Name)
				channels = append(channels, ch)
				byID[ch.ID] = ch
			} else {
				sum.Reused = append(sum.Reused, ch.Name)
			}
			finalChannel[ch.ID] = true
		}
		// A customer can manually point a C.A.S.E. route at a public channel.
		// Preserve that choice without touching or posting to the channel, but
		// fail setup verification rather than claim that it is staff-private.
		if dest.Category == categoryCASE && customerChannel[dest.Key] &&
			(!byID[ch.ParentID].Private || byID[ch.ParentID].PublicViewOverride || ch.PublicViewOverride) {
			report.ChannelID = ch.ID
			report.Health = HealthBroken
			report.Detail = "customer-owned C.A.S.E. route is not in a private category; no content posted"
			sum.Preserved = append(sum.Preserved, dest.Routes...)
			sum.Broken = append(sum.Broken, dest.Key)
			result.Destinations = append(result.Destinations, report)
			for _, key := range dest.Routes {
				result.Routes[key] = ChannelRouteInfo{ChannelID: ch.ID, ChannelName: ch.Name, ManagedByChampion: false}
			}
			continue
		}
		report.ChannelID = ch.ID
		if ch.Name != "" {
			report.ChannelName = ch.Name
		}
		for _, key := range dest.Routes {
			if r, ok := customer(key); ok {
				sum.Preserved = append(sum.Preserved, key)
				result.Routes[key] = ChannelRouteInfo{ChannelID: r.ChannelID, ChannelName: byID[r.ChannelID].Name, ManagedByChampion: false}
				finalChannel[r.ChannelID] = true
				continue
			}
			prev, had := existing[key]
			if had && prev.ChannelID != ch.ID {
				sum.Remapped = append(sum.Remapped, key)
			}
			// Idempotent repair: a route already mapped to this channel as Champion-managed is left
			// untouched - no write, no updated_at churn.
			if key == routeRepairAlertsRoute && in.AlertsAudience != nil && (!had || prev.ChannelID != ch.ID) {
				// Staff alerts are mapped only to a channel that is staff-only right now. A reused
				// channel can have been opened to players (a public child of the private category),
				// so the name and the category prove nothing.
				if verdict := in.AlertsAudience(ctx, ch.ID); !verdict.StaffOnly() {
					sum.Held = append(sum.Held, key)
					report.Routes = append([]RouteHealthReport(nil), report.Routes...)
					for i := range report.Routes {
						if report.Routes[i].RouteKey == key {
							report.Routes[i].Health, report.Routes[i].Detail = HealthBroken, "not mapped: "+alertsAudienceSentence(verdict)
						}
					}
					if had {
						result.Routes[key] = ChannelRouteInfo{ChannelID: prev.ChannelID, ChannelName: byID[prev.ChannelID].Name, ManagedByChampion: prev.ManagedByChampion}
						finalChannel[prev.ChannelID] = true
					}
					slog.Warn("component=saas_api", "event", "layout_admin_alerts_not_mapped", "installation_id", in.InstallationID, "audience", verdict.State, "reason", verdict.Reason)
					continue
				}
			}
			if !had || prev.ChannelID != ch.ID || !prev.ManagedByChampion {
				if err := w.UpsertRoute(ctx, in.OrganizationID, in.InstallationID, key, ch.ID, true); err != nil {
					return nil, fmt.Errorf("map route %s: %w", key, err)
				}
				changed = true
			}
			result.Routes[key] = ChannelRouteInfo{ChannelID: ch.ID, ChannelName: ch.Name, ManagedByChampion: true}
		}
		report.Checks = &DestinationChecks{ChannelExists: byID[ch.ID].ID != "", RouteMapped: true, ProducerConnected: true}
		result.Destinations = append(result.Destinations, report)
	}
	// Stored routes outside the vocabulary (a removed route such as CASINO)
	// are unmapped too.
	for key := range existing {
		if !championRouteKeys[key] {
			if err := w.DeleteRoute(ctx, in.OrganizationID, in.InstallationID, key); err != nil {
				return nil, fmt.Errorf("unmap route %s: %w", key, err)
			}
			changed = true
		}
	}

	// 4. Persistent panels first, so verification sees them. Which panel
	//    channels had no Champion content before is remembered, to report
	//    what the sync repaired. The reads run together, a few at a time.
	var panelChecks []int
	for i, rep := range result.Destinations {
		dest := destinationByKey(rep.Key)
		if rep.Checks != nil && dest.Starter == nil && !dest.Voice && !customerChannel[rep.Key] {
			panelChecks = append(panelChecks, i)
		}
	}
	panelHas := make([]bool, len(panelChecks))
	panelErr := make([]error, len(panelChecks))
	forEachLimited(len(panelChecks), func(j int) {
		channelID := result.Destinations[panelChecks[j]].ChannelID
		if c, ok := in.Run.cached(channelID); ok {
			panelHas[j] = c.has
			return
		}
		if has, ok := in.Run.preSyncHas(channelID); ok {
			panelHas[j] = has
			return
		}
		panelHas[j], panelErr[j] = d.ChannelHasBotMessage(channelID)
		if panelErr[j] == nil {
			in.Run.storePreSync(channelID, panelHas[j])
		}
	})
	panelWasBlank := map[string]bool{}
	for j, i := range panelChecks {
		if panelErr[j] == nil && !panelHas[j] {
			panelWasBlank[result.Destinations[i].Key] = true
		}
	}
	return &layoutDraft{in: in, result: result, byID: byID, finalChannel: finalChannel, customerChannel: customerChannel, panelWasBlank: panelWasBlank, changed: changed}, nil
}

// finish syncs the panels (unless the run's caller syncs them once for every installation),
// verifies each channel and lists the retirable ones.
func (dr *layoutDraft) finish(ctx context.Context, d channelLayoutDiscord) *channelLayoutResult {
	in, result := dr.in, dr.result
	sum := &result.Summary
	byID, finalChannel, customerChannel, panelWasBlank := dr.byID, dr.finalChannel, dr.customerChannel, dr.panelWasBlank
	if in.SyncPanels != nil && !in.Run.syncDeferred() && in.Run.needsPanelSync(dr.changed) {
		in.SyncPanels(ctx)
		in.Run.synced()
	}

	// 5. Verify, posting one starter card where a Champion feed channel is
	//    blank. Customer channels are only read. The Discord reads run
	//    together, a few at a time (once per channel per /setup run); the
	//    results are applied in layout order.
	var liveChecks []int
	for i := range result.Destinations {
		rep := &result.Destinations[i]
		if rep.Checks == nil {
			continue
		}
		if destinationByKey(rep.Key).Voice {
			// A counter's content is its name, kept by the counter itself;
			// the bot only needs the channel to exist.
			rep.Checks.BotCanSend, rep.Checks.VisibleContent = rep.Checks.ChannelExists, rep.Checks.ChannelExists
			continue
		}
		liveChecks = append(liveChecks, i)
	}
	live := make([]channelLiveCheck, len(liveChecks))
	fromRun := make([]bool, len(liveChecks))
	forEachLimited(len(liveChecks), func(j int) {
		channelID := result.Destinations[liveChecks[j]].ChannelID
		if c, ok := in.Run.cached(channelID); ok {
			live[j], fromRun[j] = c, true
			return
		}
		v := d.Verify(in.GuildID, channelID)
		has, err := d.ChannelHasBotMessage(channelID)
		live[j] = channelLiveCheck{botCanSend: v.ChannelFound && len(v.Missing) == 0, has: has, err: err}
	})
	for j, i := range liveChecks {
		rep := &result.Destinations[i]
		dest := destinationByKey(rep.Key)
		c := live[j]
		rep.Checks.BotCanSend = c.botCanSend
		if c.err != nil {
			slog.Warn("component=saas_api", "msg", "read channel content failed", "destination", rep.Key, "err", c.err.Error())
		}
		// A result shared from an earlier installation of this run already
		// had its starter card sent if it needed one.
		if !fromRun[j] && c.err == nil && !c.has && dest.Starter != nil && c.botCanSend && !customerChannel[rep.Key] {
			if serr := d.SendChannelEmbed(rep.ChannelID, starterEmbed(*dest.Starter)); serr != nil {
				slog.Warn("component=saas_api", "msg", "starter card failed", "destination", rep.Key, "err", serr.Error())
			} else {
				c.has, rep.StarterSent = true, true
				sum.StartersSent = append(sum.StartersSent, rep.Key)
			}
		}
		if !fromRun[j] {
			in.Run.store(rep.ChannelID, c)
		}
		rep.Checks.VisibleContent = c.has
		if c.has && panelWasBlank[rep.Key] {
			sum.PanelsRepaired = append(sum.PanelsRepaired, rep.Key)
		}
	}
	for i := range result.Destinations {
		rep := &result.Destinations[i]
		if rep.Checks == nil {
			continue
		}
		if !rep.Checks.passed() {
			rep.Health = HealthBroken
			rep.Detail = brokenDetail(*rep.Checks, destinationByKey(rep.Key).Starter == nil)
			sum.Broken = append(sum.Broken, rep.Key)
		}
	}

	// 6. Champion-managed channels no route references any more. Reported,
	//    never deleted.
	result.Retirable = retirableRouteChannels(in.Existing, finalChannel, byID)
	sum.Retirable = len(result.Retirable)
	return result
}

// retirableRouteChannels lists channels that Champion-managed routes used to
// point at and nothing points at now.
func retirableRouteChannels(existing []repository.ChannelRoute, final map[string]bool, byID map[string]discord.RawGuildChannel) []RetirableChannel {
	former := map[string][]string{}
	var order []string
	for _, r := range existing {
		if !r.ManagedByChampion || final[r.ChannelID] {
			continue
		}
		if _, seen := former[r.ChannelID]; !seen {
			order = append(order, r.ChannelID)
		}
		former[r.ChannelID] = append(former[r.ChannelID], r.RouteKey)
	}
	var out []RetirableChannel
	for _, id := range order {
		ch, ok := byID[id]
		if !ok {
			continue // already gone from Discord
		}
		out = append(out, RetirableChannel{ChannelID: id, ChannelName: ch.Name, Kind: "CHANNEL", Source: "ROUTE", FormerRoutes: former[id]})
	}
	return out
}

// inspectChannelLayout reports the current layout without changing
// anything: each destination's plan, the channel its routes point at, and
// the same checks setup runs (read-only - no starter cards, no panel sync).
func inspectChannelLayout(d channelLayoutDiscord, guildID string, existingRoutes []repository.ChannelRoute, producers map[string]routeProducer) ([]ChannelDestinationReport, error) {
	channels, err := d.ListAllGuildChannels(guildID)
	if err != nil {
		return nil, fmt.Errorf("list guild channels: %w", err)
	}
	byID := make(map[string]discord.RawGuildChannel, len(channels))
	for _, ch := range channels {
		byID[ch.ID] = ch
	}
	existing := make(map[string]repository.ChannelRoute, len(existingRoutes))
	for _, r := range existingRoutes {
		existing[r.RouteKey] = r
	}
	var out []ChannelDestinationReport
	// A text destination's live checks (can the bot send, has it posted) cost several Discord
	// requests each. They are collected here and run together below: one after another, a full
	// layout took longer than the website waits for an answer.
	type liveCheck struct {
		index     int
		channelID string
		active    bool
		plain     bool // no starter embed: decides the wording of a failed check
	}
	var live []liveCheck
	for _, p := range planChannelLayout(producers) {
		dest := p.Destination
		rep := ChannelDestinationReport{Key: dest.Key, Label: dest.Label, Category: dest.Category, ChannelName: dest.ChannelName, Health: p.Health, Detail: p.Detail, Routes: p.Routes, Voice: dest.Voice}
		var route repository.ChannelRoute
		for _, key := range dest.Routes {
			if r, ok := existing[key]; ok {
				route = r
				break
			}
		}
		if route.ChannelID == "" {
			if p.Health == HealthActive {
				rep.Health, rep.Detail = HealthBroken, "not set up yet - run Repair Champion Discord Layout"
			}
			out = append(out, rep)
			continue
		}
		rep.ChannelID = route.ChannelID
		ch, exists := byID[route.ChannelID]
		if exists {
			rep.ChannelName = ch.Name
		}
		if dest.Category == categoryCASE && exists &&
			(!byID[ch.ParentID].Private || byID[ch.ParentID].PublicViewOverride || ch.PublicViewOverride) {
			rep.Health = HealthBroken
			rep.Detail = "C.A.S.E. channel is not staff-private; repair or choose a private destination"
			out = append(out, rep)
			continue
		}
		rep.Checks = &DestinationChecks{ChannelExists: exists, RouteMapped: true, ProducerConnected: p.Health == HealthActive}
		if exists && dest.Voice {
			rep.Checks.BotCanSend, rep.Checks.VisibleContent = true, true
		} else if exists {
			live = append(live, liveCheck{index: len(out), channelID: route.ChannelID, active: p.Health == HealthActive, plain: dest.Starter == nil})
			out = append(out, rep)
			continue
		}
		if p.Health == HealthActive && !rep.Checks.passed() {
			rep.Health = HealthBroken
			if !exists {
				rep.Detail = "the Discord channel no longer exists - run Repair Champion Discord Layout"
			} else {
				rep.Detail = brokenDetail(*rep.Checks, dest.Starter == nil)
			}
		}
		out = append(out, rep)
	}

	var wg sync.WaitGroup
	slots := make(chan struct{}, layoutCheckConcurrency)
	for _, check := range live {
		wg.Add(1)
		go func(check liveCheck) {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			// Each goroutine writes only its own report, so no lock is needed.
			rep := &out[check.index]
			v := d.Verify(guildID, check.channelID)
			rep.Checks.BotCanSend = v.ChannelFound && len(v.Missing) == 0
			has, err := d.ChannelHasBotMessage(check.channelID)
			rep.Checks.VisibleContent = err == nil && has
			if check.active && !rep.Checks.passed() {
				rep.Health = HealthBroken
				rep.Detail = brokenDetail(*rep.Checks, check.plain)
			}
		}(check)
	}
	wg.Wait()
	return out, nil
}

// layoutCheckConcurrency bounds how many destinations are checked against Discord at once.
const layoutCheckConcurrency = 6

func destinationByKey(key string) championDestination {
	for _, d := range championDestinations {
		if d.Key == key {
			return d
		}
	}
	return championDestination{}
}

func brokenDetail(c DestinationChecks, panel bool) string {
	switch {
	case !c.ChannelExists:
		return "the Discord channel no longer exists"
	case !c.BotCanSend:
		return "Champion cannot view, send or embed in this channel"
	case !c.VisibleContent && panel:
		return "the persistent panel did not appear in this channel"
	case !c.VisibleContent:
		return "no Champion content could be posted in this channel"
	}
	return "verification failed"
}

// resolveLayoutCategory: hinted ID (parent of a reused channel), then name,
// then create - private for the staff category.
func resolveLayoutCategory(d channelLayoutDiscord, guildID string, channels []discord.RawGuildChannel, cat championCategory, hintID string) (discord.RawGuildChannel, error) {
	if hintID != "" {
		for _, ch := range channels {
			if ch.ID == hintID && ch.Type == discordgo.ChannelTypeGuildCategory && (cat.Key != categoryCASE || (ch.Private && !ch.PublicViewOverride)) {
				return ch, nil
			}
		}
	}
	for _, ch := range channels {
		if ch.Type == discordgo.ChannelTypeGuildCategory && strings.EqualFold(strings.TrimSpace(ch.Name), cat.Name) && (cat.Key != categoryCASE || (ch.Private && !ch.PublicViewOverride)) {
			return ch, nil
		}
	}
	var created *discord.RawGuildChannel
	var err error
	if cat.Private {
		created, err = d.CreatePrivateGuildCategory(guildID, cat.Name)
	} else {
		created, err = d.CreateGuildCategory(guildID, cat.Name)
	}
	if err != nil {
		return discord.RawGuildChannel{}, err
	}
	return *created, nil
}

// resolveLayoutChannel: the ID-reused channel, then a matching channel under
// the category, then create. Name recovery never adopts a same-named channel
// elsewhere in the guild.
func resolveLayoutChannel(d channelLayoutDiscord, guildID string, channels []discord.RawGuildChannel, categoryID string, dest championDestination, reused discord.RawGuildChannel) (discord.RawGuildChannel, bool, error) {
	if reused.ID != "" && (dest.Category != categoryCASE || (reused.ParentID == categoryID && !reused.PublicViewOverride)) {
		return reused, false, nil
	}
	for _, ch := range channels {
		if ch.ParentID == categoryID && dest.matches(ch) && (dest.Category != categoryCASE || !ch.PublicViewOverride) {
			return ch, false, nil
		}
	}
	var created *discord.RawGuildChannel
	var err error
	if dest.Voice {
		created, err = d.CreateGuildVoiceCounter(guildID, dest.ChannelName, categoryID)
	} else {
		created, err = d.CreateGuildTextChannel(guildID, dest.ChannelName, categoryID)
	}
	if err != nil {
		return discord.RawGuildChannel{}, false, err
	}
	return *created, true, nil
}

// matches reports whether ch is this destination's channel: a text channel
// with its exact name, or - for the voice counter, whose name changes with
// the count - a voice channel whose name is a counter name in any format.
func (d championDestination) matches(ch discord.RawGuildChannel) bool {
	if d.Voice {
		return ch.Type == discordgo.ChannelTypeGuildVoice && discord.IsOnlineCounterName(ch.Name)
	}
	if ch.Type != discordgo.ChannelTypeGuildText {
		return false
	}
	for _, old := range d.FormerNames {
		if strings.EqualFold(ch.Name, old) {
			return true
		}
	}
	return strings.EqualFold(ch.Name, d.ChannelName)
}

// starterEmbed renders a starter card: compact, neutral, no giant welcome.
func starterEmbed(s starterCard) *discordgo.MessageEmbed {
	embed := presentation.NewChampionEmbed(s.Title, presentation.Steel)
	embed.Description = s.Body
	return embed
}
