package app

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/ownerops"
	"github.com/yourname/dayz-killfeed/internal/permissions"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Server status for server owners (docs/SERVER_STATUS.md): "is my killfeed working", answered
// with plain facts for one installation. Read-only. Everything comes from memory or from rows
// Champion already keeps; this route never calls Nitrado or Discord, and never returns a token, a
// credential, a log path or anything belonging to another installation.
//
// The JSON shape below is a contract the website is built against. Add fields; do not rename,
// retype or remove them.

type serverStatusFeedDTO struct {
	State  string `json:"state"` // RUNNING | QUIET | DEGRADED | DOWN
	Reason string `json:"reason"`
}

type serverStatusPlayersDTO struct {
	Online *int   `json:"online"` // null while unknown; never a guess
	Source string `json:"source"` // NITRADO_QUERY | NITRADO_SERVER_STOPPED | ADM_PLAYER_LIST | ADM_BOOT_RESET | UNKNOWN

	// Added fields (older bots do not send them). Together with online and source they keep
	// five cases apart: a verified zero (online 0, FRESH), a confirmed stopped server (stopped),
	// stale data (STALE), an unknown count (online null, UNKNOWN) and a known count.
	Capacity   *int    `json:"capacity"`   // slot count when a provider read stated it; null otherwise
	ObservedAt *string `json:"observedAt"` // when the count (or lastKnownOnline) was established
	// Freshness: FRESH (online is current), STALE (online, or lastKnownOnline while online is
	// null, is older than Champion trusts) or UNKNOWN (no observation).
	Freshness string `json:"freshness"`
	Stopped   bool   `json:"stopped"` // the provider confirmed the server is stopped
	// LastKnownOnline is the last count Champion knew, only while online is null and one exists.
	LastKnownOnline *int `json:"lastKnownOnline"`
}

const (
	playersFresh   = "FRESH"
	playersStale   = "STALE"
	playersUnknown = "UNKNOWN"
)

type serverStatusNitradoDTO struct {
	Reachable     *bool   `json:"reachable"` // null when Champion has not tried yet
	LastSuccessAt *string `json:"lastSuccessAt"`
	LastFailureAt *string `json:"lastFailureAt"`
	ErrorClass    *string `json:"errorClass"` // set only while not reachable
}

type serverStatusDiscordProblemDTO struct {
	Feed      string  `json:"feed"`    // the Champion feed, e.g. KILLFEED
	Problem   string  `json:"problem"` // CHANNEL_OR_PERMISSION | FAILING
	ChannelID *string `json:"channelId"`
	Since     *string `json:"since"`
}

// serverStatusDeliveryDTO is how far this server's kill cards got on the way to Discord, counted
// by this process since the server's worker started. Each stage is its own number, so a card that
// is only waiting is never read as delivered.
type serverStatusDeliveryDTO struct {
	// State: OK | FAILING | CONFIG_FAULT | IDLE (cards seen, no result yet) | UNKNOWN (no evidence
	// for this server in this process - not the same as healthy).
	State          string  `json:"state"`
	Queued         int64   `json:"queued"`    // cards handed to the feed
	Journaled      int64   `json:"journaled"` // cards recorded for restart recovery (immediate mode)
	Sent           int64   `json:"sent"`      // Discord requests made, retries included
	Accepted       int64   `json:"accepted"`  // cards Discord confirmed
	Failed         int64   `json:"failed"`    // sends given up on (retried later where possible)
	Dropped        int64   `json:"dropped"`   // cards discarded by a backlog bound or as too old to replay
	Hidden         int64   `json:"hidden"`    // cards left out on purpose by the display limit (newest cards only)
	Unrouted       int64   `json:"unrouted"`  // cards that had no channel to go to
	LastAcceptedAt *string `json:"lastAcceptedAt"`
	LastFailedAt   *string `json:"lastFailedAt"`
	// Added, optional fields (saas_api_server_status_delivery.go): absent means "cannot say".
	serverStatusDeliveryExtraDTO
}

type serverStatusDiscordDTO struct {
	Reachable  bool                            `json:"reachable"`
	BotInGuild bool                            `json:"botInGuild"`
	Problems   []serverStatusDiscordProblemDTO `json:"problems"`
	// Killfeed is this server's own kill-card delivery evidence (added field).
	Killfeed serverStatusDeliveryDTO `json:"killfeed"`
	// Destinations says, per feed, whether its cards can reach their channel and what repairs it
	// (added field; absent when this process has no evidence for the server).
	Destinations []serverStatusDestinationDTO `json:"destinations,omitempty"`
	// Deathfeed is the death feed's delivery evidence, in the shape of Killfeed (added field;
	// absent when this process has no evidence for it).
	Deathfeed *serverStatusDeliveryDTO `json:"deathfeed,omitempty"`
}

type serverStatusPositionDTO struct {
	State                string  `json:"state"` // OK | NOT_ARRIVING | UNKNOWN
	LastPositionAt       *string `json:"lastPositionAt"`
	PlayersOnlineMinutes int     `json:"playersOnlineMinutes"`
	Advice               *string `json:"advice"`
}

type serverStatusMapRotationDTO struct {
	CurrentMap    *string `json:"currentMap"`
	NextMap       *string `json:"nextMap"`
	SwitchAt      *string `json:"switchAt"`
	VoteOpen      bool    `json:"voteOpen"`
	Stopped       bool    `json:"stopped"`
	StoppedReason *string `json:"stoppedReason"`
}

type serverStatusResponse struct {
	InstallationID   int64                       `json:"installationId"`
	ServerID         *int64                      `json:"serverId"`
	ServerName       *string                     `json:"serverName"`
	CheckedAt        string                      `json:"checkedAt"`
	Feed             serverStatusFeedDTO         `json:"feed"`
	LastLogCheckAt   *string                     `json:"lastLogCheckAt"`
	LastLogLineAt    *string                     `json:"lastLogLineAt"`
	LastKillAt       *string                     `json:"lastKillAt"`
	LastKillPostedAt *string                     `json:"lastKillPostedAt"`
	Players          serverStatusPlayersDTO      `json:"players"`
	Nitrado          serverStatusNitradoDTO      `json:"nitrado"`
	Discord          serverStatusDiscordDTO      `json:"discord"`
	PositionLogging  serverStatusPositionDTO     `json:"positionLogging"`
	MapRotation      *serverStatusMapRotationDTO `json:"mapRotation"`
}

// serverStatusInputs is everything the response is built from, gathered by the handler so the
// building itself is a pure function.
type serverStatusInputs struct {
	Now          time.Time
	Fact         repository.FleetFact
	Served       bool // this process serves the installation's Discord server
	RuntimeReady bool
	Runtime      serverRuntime
	Watch        feedWatchView
	// DiscordConnected is this process's gateway connection.
	DiscordConnected bool
	// Deliveries are this server's own delivery records (discord.Deliveries.SnapshotServer):
	// never the process totals, which span servers and installations.
	Deliveries  []discord.RouteDelivery
	MapRotation *serverStatusMapRotationDTO
	// Maintenance: the server's feeds are switched off on purpose.
	Maintenance bool
	// DiscordGuildID is the installation's Discord server; ChannelGuild answers, from the bot's
	// memory only, which Discord server a channel belongs to (nil: not asked).
	DiscordGuildID string
	ChannelGuild   func(channelID string) (guildID string, known bool)
	// Feeds are the live readings of this server's own feeds, by ledger route (KILLFEED,
	// DEATH_FEED); a missing entry means the feed could not be read.
	Feeds map[string]*discord.FeedHealth
	// Batches is the server's batch totals in this process (killfeed.Batches.Totals); nil when
	// it has read no batch of the server.
	Batches *killfeed.BatchTotals
}

const (
	killfeedDeliveryRoute  = "KILLFEED"
	deathfeedDeliveryRoute = "DEATH_FEED"
)

func buildServerStatus(in serverStatusInputs) serverStatusResponse {
	f := in.Fact
	out := serverStatusResponse{InstallationID: f.InstallationID, CheckedAt: in.Now.UTC().Format(time.RFC3339),
		Players: serverStatusPlayersDTO{Source: counterSourceUnknown, Freshness: playersUnknown},
		Discord: serverStatusDiscordDTO{Reachable: in.DiscordConnected, BotInGuild: f.BotInstalled, Problems: []serverStatusDiscordProblemDTO{},
			Killfeed: serverStatusDeliveryDTO{State: "UNKNOWN"}},
		MapRotation: in.MapRotation, LastKillAt: nullableTimeStr(f.LastKillAt)}
	if f.ServerID > 0 {
		id := f.ServerID
		out.ServerID = &id
		out.ServerName = nullableString(f.ServerName)
	}
	if !in.Served {
		// Another Champion process owns this Discord server: this one has no worker for it and
		// must not describe its own.
		in.Runtime, in.Watch, in.Deliveries = serverRuntime{}, feedWatchView{}, nil
	}

	state := serverState(f, in.Runtime, in.RuntimeReady)
	sample := in.Watch.Sample
	if in.Watch.Watching {
		state.PlayersKnown, state.PlayersOnline, state.ServerStopped = sample.PlayersKnown, sample.PlayersOnline, sample.ServerStopped
		state.PlayersOnlineFor, state.LogSilentFor, state.SourceBadFor, state.PlayerListSeen = in.Watch.PlayersOnlineFor, in.Watch.LogSilentFor, in.Watch.SourceBadFor, in.Watch.PlayerListSeen
		out.LastLogCheckAt, out.LastLogLineAt = nullableTime(sample.LastLogCheckAt), nullableTime(sample.LastLogLineAt)
		if sample.PlayersKnown {
			n := sample.PlayersOnline
			out.Players.Online = &n
		}
		if sample.PlayersSource != "" {
			out.Players.Source = sample.PlayersSource
		}
		out.Players.Stopped = sample.ServerStopped
		out.Players.ObservedAt = nullableTime(sample.PlayersObservedAt)
		if sample.PlayersCapacity > 0 {
			c := sample.PlayersCapacity
			out.Players.Capacity = &c
		}
		switch {
		case sample.PlayersKnown && sample.PlayersTrusted:
			out.Players.Freshness = playersFresh
		case sample.PlayersKnown:
			out.Players.Freshness = playersStale
		case sample.HasLastKnown:
			out.Players.Freshness = playersStale
			n := sample.LastKnownOnline
			out.Players.LastKnownOnline = &n
		}
	}

	killfeedDelivery := ""
	for _, d := range in.Deliveries {
		st := d.State()
		if d.ServerID != 0 && f.ServerID != 0 && d.ServerID != f.ServerID {
			continue // another server's record can never describe this one
		}
		if d.Route == killfeedDeliveryRoute {
			killfeedDelivery = st
			out.LastKillPostedAt = nullableTime(d.LastSuccessAt)
			out.Discord.Killfeed = serverStatusDeliveryDTO{State: st, Queued: d.Queued, Journaled: d.Journaled, Sent: d.Sent, Accepted: d.Delivered,
				Failed: d.Failed, Dropped: d.Dropped, Hidden: d.Hidden, Unrouted: d.Unrouted, LastAcceptedAt: nullableTime(d.LastSuccessAt), LastFailedAt: nullableTime(d.LastFailureAt)}
		}
		if st != discord.DeliveryConfigFault && st != "FAILING" {
			continue
		}
		p := serverStatusDiscordProblemDTO{Feed: d.Route, Problem: "FAILING", ChannelID: nullableString(d.ChannelID), Since: nullableTime(d.LastFailureAt)}
		if st == discord.DeliveryConfigFault {
			p.Problem = "CHANNEL_OR_PERMISSION"
		}
		out.Discord.Problems = append(out.Discord.Problems, p)
	}

	out.Feed.State, out.Feed.Reason = ownerops.ServerStatus(ownerops.StatusInput{Server: state, ServerSelected: f.ServerID > 0, KillfeedDelivery: killfeedDelivery})
	if len(in.Deliveries) > 0 {
		// Intake is proven when the same facts, with delivery left out, say the log is being read.
		intake, _ := ownerops.ServerStatus(ownerops.StatusInput{Server: state, ServerSelected: f.ServerID > 0})
		out.Discord.Destinations = buildDestinations(in.Deliveries, destinationInputs{
			IntakeProven: in.Runtime.WorkerRunning && (intake == ownerops.StatusRunning || intake == ownerops.StatusQuiet),
			Maintenance:  in.Maintenance, DiscordGuildID: in.DiscordGuildID, ChannelGuild: in.ChannelGuild, ServerID: f.ServerID})
		if len(out.Discord.Destinations) == 0 {
			out.Discord.Destinations = nil
		}
	}
	if in.Served && f.ServerID > 0 {
		intake, _ := ownerops.ServerStatus(ownerops.StatusInput{Server: state, ServerSelected: true})
		arriving := in.Runtime.WorkerRunning && (intake == ownerops.StatusRunning || intake == ownerops.StatusQuiet)
		destinationOf := func(feature string) string {
			for _, d := range out.Discord.Destinations {
				if d.Feature == feature {
					return d.State
				}
			}
			return ""
		}
		record := func(route string) (discord.RouteDelivery, bool) {
			for _, d := range in.Deliveries {
				if d.Route == route && d.ServerID == f.ServerID {
					return d, true
				}
			}
			return discord.RouteDelivery{}, false
		}
		kr, kok := record(killfeedDeliveryRoute)
		out.Discord.Killfeed.serverStatusDeliveryExtraDTO = deliveryExtra(in.Now, kr, kok, in.Feeds[killfeedDeliveryRoute], arriving, destinationOf("KILLFEED"))
		if b := batchesDTO(in.Batches); b != nil {
			// The server's batches hold the cards of all its feeds: shown once, with the killfeed.
			if out.Discord.Killfeed.Accounting == nil {
				out.Discord.Killfeed.Accounting = &serverStatusCardAccountingDTO{Balanced: true}
			}
			out.Discord.Killfeed.Accounting.Batches = b
		}
		if dr, dok := record(deathfeedDeliveryRoute); dok || in.Feeds[deathfeedDeliveryRoute] != nil {
			block := serverStatusDeliveryDTO{State: "UNKNOWN"}
			if dok {
				block = serverStatusDeliveryDTO{State: dr.State(), Queued: dr.Queued, Journaled: dr.Journaled, Sent: dr.Sent, Accepted: dr.Delivered,
					Failed: dr.Failed, Dropped: dr.Dropped, Hidden: dr.Hidden, Unrouted: dr.Unrouted, LastAcceptedAt: nullableTime(dr.LastSuccessAt), LastFailedAt: nullableTime(dr.LastFailureAt)}
			}
			block.serverStatusDeliveryExtraDTO = deliveryExtra(in.Now, dr, dok, in.Feeds[deathfeedDeliveryRoute], arriving, destinationOf("PVE_FEED"))
			out.Discord.Deathfeed = &block
		}
	}

	// Nitrado: what the worker sees now wins over the last recorded check of the connection.
	out.Nitrado.LastSuccessAt, out.Nitrado.LastFailureAt = nullableTimeStr(f.NitradoLastOKAt), nullableTimeStr(f.NitradoLastFailAt)
	switch {
	case in.Runtime.WorkerRunning && in.Runtime.SourceState == "TRANSPORT_ERROR":
		no := false
		out.Nitrado.Reachable = &no
		out.Nitrado.ErrorClass = nullableString(in.Runtime.ErrorClass)
		if out.Nitrado.ErrorClass == nil {
			out.Nitrado.ErrorClass = nullableString("unknown")
		}
	case in.Runtime.WorkerRunning && in.Runtime.LastCycleAt != nil && in.Runtime.SourceState != "WORKER_STALLED":
		yes := true
		out.Nitrado.Reachable = &yes
		out.Nitrado.LastSuccessAt = nullableTimeStr(in.Runtime.LastCycleAt)
	case f.NitradoStatus != "" && (f.NitradoLastOKAt != nil || f.NitradoLastFailAt != nil):
		ok := f.NitradoLastOKAt != nil && (f.NitradoLastFailAt == nil || f.NitradoLastOKAt.After(*f.NitradoLastFailAt))
		out.Nitrado.Reachable = &ok
		if !ok {
			out.Nitrado.ErrorClass = nullableString(f.NitradoErrorClass)
		}
	}

	pos := ownerops.PositionInput{WorkerRunning: in.Runtime.WorkerRunning && in.Watch.Watching, PlayersKnown: sample.PlayersKnown, PlayersOnline: sample.PlayersOnline,
		PlayersOnlineFor: in.Watch.PlayersOnlineFor, PlayerListSeen: in.Watch.PlayerListSeen}
	if in.Watch.PlayerListSeen {
		pos.SinceLastPlayerList = in.Now.Sub(sample.LastPlayerList)
		out.PositionLogging.LastPositionAt = nullableTime(sample.LastPlayerList)
	}
	advice := ""
	out.PositionLogging.State, advice = ownerops.PositionLogging(pos)
	out.PositionLogging.Advice = nullableString(advice)
	out.PositionLogging.PlayersOnlineMinutes = int(in.Watch.PlayersOnlineFor / time.Minute)
	return out
}

// serverStatusFactsTTL bounds how often the fleet query runs for this route: a dashboard polling
// several installations shares one read.
const serverStatusFactsTTL = 20 * time.Second

// serverStatusFact returns the stored facts of one installation. It reuses the Owner Hub's fleet
// read (one bounded statement), cached briefly, and hands back only the requested installation.
func (a *App) serverStatusFact(ctx context.Context, installationID int64, now time.Time) (repository.FleetFact, bool, error) {
	a.serverStatusMu.Lock()
	defer a.serverStatusMu.Unlock()
	if a.serverStatusFacts == nil || now.Sub(a.serverStatusFactsAt) > serverStatusFactsTTL {
		facts, err := a.PlatformOps.FleetFacts(ctx, now, true)
		if err != nil {
			return repository.FleetFact{}, false, err
		}
		byID := make(map[int64]repository.FleetFact, len(facts))
		for _, f := range facts {
			byID[f.InstallationID] = f
		}
		a.serverStatusFacts, a.serverStatusFactsAt = byID, now
	}
	f, ok := a.serverStatusFacts[installationID]
	return f, ok, nil
}

// serverStatusMapRotation is the map rotation block: null unless the feature is available to the
// installation and the owner switched it on.
func (a *App) serverStatusMapRotation(ctx context.Context, scope repository.AdminScope, now time.Time) *serverStatusMapRotationDTO {
	if a.MapRotation == nil {
		return nil
	}
	if reason, _, err := a.mapRotationAvailable(ctx, scope.OrganizationID, scope.InstallationID); err != nil || reason != "" {
		return nil
	}
	snap, err := a.MapRotation.Load(ctx, scope.InstallationID)
	if err != nil || !snap.Settings.Enabled {
		return nil
	}
	dto := toMapRotationAdminDTO(snap, "", now)
	out := &serverStatusMapRotationDTO{CurrentMap: dto.Current.Name, NextMap: dto.Next.Name, SwitchAt: dto.Next.SwitchAt,
		VoteOpen: dto.Vote != nil && dto.Vote.Status == "OPEN", Stopped: snap.Settings.HaltedReason != ""}
	out.StoppedReason = nullableString(snap.Settings.HaltedReason)
	return out
}

// servesInstallation reports whether this process can describe an installation from its own
// memory: its Discord server is the one this process is configured for, or this process runs a
// worker for its DayZ server. Every process starts a worker per active server, whichever Discord
// server it belongs to (docs/MULTI_PROCESS.md), so the second case is every customer's; without
// it only the configured Discord server ever got a player count or feed evidence. Everything read
// for a served installation is keyed by its own server id, so nothing of another's is shown.
func (a *App) servesInstallation(discordGuildID string, serverID int64) bool {
	if a.Config != nil && a.Config.DiscordGuildID != "" && discordGuildID == a.Config.DiscordGuildID {
		return true
	}
	if serverID <= 0 {
		return false
	}
	a.presenceMu.Lock()
	defer a.presenceMu.Unlock()
	return a.presenceEngines[serverID] != nil
}

// discordGatewayConnected reports whether this process's Discord gateway session is ready.
func (a *App) discordGatewayConnected() bool {
	if a.discordReady != nil {
		return a.discordReady()
	}
	if a.Discord == nil {
		return false
	}
	session := a.Discord.Session()
	if session == nil {
		return false
	}
	session.RLock()
	defer session.RUnlock()
	return session.DataReady
}

// handleServerStatus is GET .../admin/server-status (SERVER_STATUS_VIEW).
func (a *App) handleServerStatus(w http.ResponseWriter, r *http.Request) {
	ac, ok := a.requireCapability(w, r, permissions.CapServerStatusView)
	if !ok {
		return
	}
	if !enforceRateLimit(w, a.saasAdminReadLimiter, rateLimitKey(r)) {
		return
	}
	if a.PlatformOps == nil {
		writeSaaSError(w, codeInternalError, "server status is unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), adminTimeout)
	defer cancel()
	now := time.Now().UTC()
	fact, found, err := a.serverStatusFact(ctx, ac.scope.InstallationID, now)
	if err != nil {
		slog.Warn("component=saas_api", "msg", "server status facts failed", "installation_id", ac.scope.InstallationID, "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not load server status")
		return
	}
	if !found || fact.OrganizationID != ac.scope.OrganizationID {
		writeSaaSError(w, codeNotFound, "installation not found")
		return
	}
	in := serverStatusInputs{Now: now, Fact: fact, RuntimeReady: a.ownerOpsRuntimeReady(), DiscordConnected: a.discordGatewayConnected(),
		Served:      a.servesInstallation(ac.scope.DiscordGuildID, fact.ServerID),
		MapRotation: a.serverStatusMapRotation(ctx, ac.scope, now)}
	if in.Served {
		// A fresh sample, so the answer does not lag the 30-second watch.
		if fact.ServerID > 0 {
			a.feedWatch.observe(fact.ServerID, a.sampleServer(fact.ServerID, now), now)
		}
		in.Runtime = a.serverRuntime(fact.ServerID, now)
		in.Watch = a.feedWatch.view(fact.ServerID, now)
		// Only this server's own results. An installation without a server has no
		// delivery evidence (SnapshotServer(0) is empty): unknown, never borrowed.
		in.Deliveries = discord.Deliveries.SnapshotServer(fact.ServerID)
		in.Maintenance = fact.ServerID > 0 && a.serverInMaintenance(fact.ServerID)
		in.DiscordGuildID, in.ChannelGuild = ac.scope.DiscordGuildID, a.cachedChannelGuild
		in.Feeds = map[string]*discord.FeedHealth{}
		if t, ok := killfeed.Batches.Totals(fact.ServerID); ok {
			in.Batches = &t
		}
		for _, route := range []string{killfeedDeliveryRoute, deathfeedDeliveryRoute} {
			if h := a.feedHealthFor(fact.ServerID, route); h != nil {
				in.Feeds[route] = h
			}
		}
	}
	writeSaaSJSON(w, http.StatusOK, buildServerStatus(in))
}
