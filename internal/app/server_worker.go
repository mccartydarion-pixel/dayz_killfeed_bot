package app

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// bindLegacyOnlineCounter binds the legacy GuildSetup channel. Only
// bindCounterChannel calls it, and only when the ONLINE_COUNTER route is
// confirmed absent.
func bindLegacyOnlineCounter(store discord.SetupStore, guildID string, counter *discord.VoiceChannelCounter) {
	if store == nil || counter == nil || guildID == "" {
		return
	}
	setup, err := store.Get(guildID)
	if err == nil && setup != nil && setup.OnlinePlayersChannelID != "" {
		counter.SetChannelID(setup.OnlinePlayersChannelID)
	}
}

// runServerWorker builds and runs one fully isolated ADM pipeline for a single
// game_servers row: its own Engine (own PlayerTracker and checkpoint tracker),
// its own PersistenceQueue, and its own killfeed publisher binding. It blocks
// until workerCtx is cancelled (by WorkerManager.Stop/StopAll or shutdown).
// A panic here is caught by WorkerManager's recover() boundary, not here, so
// that the failure is always logged with server_id context in one place.
// rotatingFeedInterval/rotatingFeedBatchSize control the killfeed and
// death-feed channels' rolling display: up to rotatingFeedBatchSize embeds
// visible at once, the whole batch replaced every rotatingFeedInterval.
const (
	rotatingFeedInterval  = 10 * time.Minute
	rotatingFeedBatchSize = 50
)

// feedDeliveryMode reads KILLFEED_DELIVERY_MODE. Only the exact value
// "immediate" enables immediate delivery (each kill/death card posted as soon
// as it is persisted, with a separate rolling 50-card window per feed); anything else, including
// unset, keeps the production rotating cycle unchanged.
func feedDeliveryMode() string {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("KILLFEED_DELIVERY_MODE")), discord.FeedModeImmediate) {
		return discord.FeedModeImmediate
	}
	return discord.FeedModeRotating
}

// feedRotatingJournal reads FEED_ROTATING_JOURNAL. A rotating feed records its cards unless the
// value is exactly "off" (or "false" / "0"): the switch exists to turn the PH04 behaviour off
// without a deploy of other code, never to turn anything else on.
func feedRotatingJournal() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("FEED_ROTATING_JOURNAL"))) {
	case "off", "false", "0":
		return false
	}
	return true
}

// feedCardRecovery reads FEED_CARD_RECOVERY. The owed-card record (killfeed/card_recovery.go:
// a stored kill or death whose process stopped before its card was recorded gets its card from
// the next start) is on unless the value is exactly "off" (or "false" / "0"). Off, events are
// stored and published exactly as before the record existed: no owed row is written and none
// is looked for.
func feedCardRecovery() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("FEED_CARD_RECOVERY"))) {
	case "off", "false", "0":
		return false
	}
	return true
}

// owedCardRoute is the delivery route a kind of owed card (repository.OwedCardKill or
// OwedCardDeath) is counted under.
func owedCardRoute(kind string) string {
	if kind == repository.OwedCardDeath {
		return "DEATH_FEED"
	}
	return "KILLFEED"
}

func (a *App) runServerWorker(workerCtx context.Context, row repository.GameServer, store *persistenceStoreAdapter, setupStore discord.SetupStore, onlineCounter *discord.VoiceChannelCounter) error {
	workerName := fmt.Sprintf("adm_worker_%d", row.ID)
	// Every goroutine this worker spawns runs under its own cancel so that an
	// early error return (or a panic unwinding through here) tears them down
	// too, not only a cancellation from WorkerManager.
	workerCtx, cancelWorker := context.WithCancel(workerCtx)
	// Per-worker registrations, undone below so a restarted server never leaves
	// a dead queue or feed in health reports or the shutdown drain.
	var ownedFeeds []*discord.RotatingFeed
	var ownedPQ *killfeed.PersistenceQueue
	var ownedLQ *killfeed.LocationQueue
	var ownedEQ *killfeed.EvidenceQueue // nil unless the server's evidence is written asynchronously
	// Delivery results of this run are recorded under this server only, and stop
	// counting as evidence about it once the worker has stopped (delivery.go).
	deliveryScope := discord.Deliveries.Activate(row.ID)
	// The kill and death feeds outlive the worker's own cancellation by one step: they stop
	// only after the persistence queue has drained (below), so a card for an event committed
	// during the drain still gets its final flush instead of landing in a feed that has
	// already ended. stopFeeds is what ends them.
	feedCtx, stopFeeds := context.WithCancel(context.WithoutCancel(workerCtx))
	// queueDone is set once the persistence queue's loop is running.
	var queueDone chan struct{}
	// locationQueueDone is the same for the location queue's loop.
	var locationQueueDone chan struct{}
	// ownedEngine is this run's engine once it exists: only its own registration is removed below.
	var ownedEngine *killfeed.Engine
	defer func() {
		cancelWorker()
		ownedEQ.Close()
		// An early return or a panic skipped the ordered stop below: the queue drains
		// (bounded by its own budget) before the feeds take their last cards.
		stopWorkerInOrder(feedFinalFlushWait, func() {
			if queueDone != nil {
				ownedPQ.Close()
				<-queueDone
			}
		}, stopFeeds, func() {
			if locationQueueDone != nil {
				ownedLQ.Close()
				<-locationQueueDone
			}
		})
		for _, f := range ownedFeeds {
			f.WaitDone() // registered only after Run started, so this returns
		}
		discord.Deliveries.Retire(deliveryScope)
		a.removeRotatingFeeds(ownedFeeds...)
		a.removePersistQueue(ownedPQ)
		a.removeLocationQueue(ownedLQ)
		a.removeEvidenceQueue(ownedEQ)
		caseCollectorRunning.Delete(row.ID)
		if a.Workers != nil {
			a.Workers.Stop(workerName)
		}
		a.releasePresence(row.ID, ownedEngine)
		a.unregisterCounterSource(row.ID)
		a.forgetServerPoll(row.ID)
	}()

	client, credentialErr := a.nitradoClientForServer(workerCtx, row)
	if credentialErr != nil {
		return credentialErr
	}
	if a.ActivityRepository != nil {
		if err := a.ActivityRepository.ResetConnectedForRestart(workerCtx, row.GuildID, row.ID); err != nil {
			return fmt.Errorf("reset stale activity session for server %d: %w", row.ID, err)
		}
	}
	a.backfillDailyPresence(workerCtx, row)
	engine := killfeed.NewEngine(client, row.ProviderServiceID, killfeed.NewADMParser())
	if a.State != nil {
		engine.SetStateSink(a.pollSinkFor(row.ID))
	}
	engine.SetDiagnostics(killfeed.NewRuntimeDiagnostics(row.ID))
	// Latency measurement only: lets the engine state a log line's own time in UTC.
	engine.SetServerUTCOffset(a.serverUTCOffsetSource(workerCtx, row))
	ownedEngine = engine
	a.registerPresenceEngine(row.ID, engine)
	if a.Checkpoints != nil {
		engine.SetDurableCheckpoint(&admCheckpointStoreAdapter{repo: a.Checkpoints}, row.GuildID, row.ID)
	}
	a.registerPresenceTracker(row.ID, engine.PlayerTracker())
	if a.consumeFirstConnect(row.ID) {
		engine.StartAtLogTail()
	}
	// ADM snapshot/download callbacks are single setters on the engine, so
	// every consumer is collected here and fanned out once below.
	var onSnapshot []func(killfeed.AdmSnapshot)
	var onDownload []func(killfeed.DownloadReport)
	if a.Discord != nil && a.Servers != nil {
		if config, configErr := a.Servers.EnsureConfig(workerCtx, row.ID); configErr == nil {
			monitor, monitorErr := a.admMonitorDelivery(workerCtx, row, setupStore, discord.NewSessionAPI(a.Discord.Session()), config.ADMMonitorMessageID, func(messageID string) {
				if err := a.Servers.SetADMMonitorMessage(context.Background(), row.ID, messageID); err != nil {
					slog.Warn("component=adm", "event", "monitor_message_save_failed", "server_id", row.ID, "err", err.Error())
				}
			})
			if monitorErr != nil {
				return monitorErr
			}
			onSnapshot = append(onSnapshot, monitor.Update)
			onDownload = append(onDownload, monitor.HandleDownload)
		}
	}
	if a.ServerStatusBoard != nil {
		board, serverID := a.ServerStatusBoard, row.ID
		onSnapshot = append(onSnapshot, func(s killfeed.AdmSnapshot) { board.Observe(serverID, s) })
	}
	if a.AdminAlerts != nil {
		alerts, guildRowID, serverID := a.AdminAlerts, row.GuildID, row.ID
		onSnapshot = append(onSnapshot, func(s killfeed.AdmSnapshot) { alerts.ObserveSnapshot(guildRowID, serverID, s) })
		onDownload = append(onDownload, func(r killfeed.DownloadReport) { alerts.ObserveDownload(guildRowID, r) })
	}
	if len(onSnapshot) > 0 {
		engine.OnAdmSnapshot(func(s killfeed.AdmSnapshot) {
			for _, f := range onSnapshot {
				f(s)
			}
		})
	}
	if len(onDownload) > 0 {
		engine.OnDownload(func(r killfeed.DownloadReport) {
			for _, f := range onDownload {
				f(r)
			}
		})
	}

	// Base Black Box: per-base history of nearby players and dismantles. Records
	// nothing until the server owner turns it on; never messages or acts.
	var blackBox *baseBlackBoxRecorder
	if a.DB != nil && a.DB.Pool != nil {
		blackBox = newBaseBlackBoxRecorder(repository.NewBaseBlackBoxRepository(a.DB.Pool), row.GuildID, row.ID)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("component=servers", "msg", "base black box panic recovered", "server_id", row.ID, "panic", fmt.Sprint(r))
				}
			}()
			blackBox.Run(workerCtx)
		}()
	}
	if a.ChannelRoutes != nil && a.Discord != nil && a.Discord.Session() != nil {
		// BUILD_FEED: ADM build/placement actions, present only when the server
		// enables adminLogPlacement / adminLogBuildActions. Bounded queue + one
		// goroutine; no route means nothing is sent.
		buildFeed := discord.NewBuildFeedPublisher(a.feedSender(row.ID), a.ChannelRoutes, row.GuildID, row.ID)
		buildFeed.SetServerName(a.serverNameFunc())
		buildFeed.OnSeen(func() { a.buildActionsSeen.Add(1) })
		gate := maintenanceGate{a: a, serverID: row.ID}
		var buildPublisher killfeed.BuildPublisher = gatedBuildPublisher{gate, buildFeed}
		if a.DB != nil && a.DB.Pool != nil {
			// Base Raid Alarm: DMs a base owner when someone else dismantles part of
			// their registered base. Off until the server owner turns it on.
			raidAlarm := discord.NewBaseRaidAlarmPublisher(repository.NewBaseRaidAlarmRepository(a.DB.Pool), a.Discord.Session(), row.GuildID, row.ID)
			raidAlarm.SetServerName(a.serverNameFunc())
			raidAlarm.SetFactionSecurity(repository.NewFactionSecurityRepository(a.DB.Pool))
			raidAlarm.SetBlackBoxURL(a.siteURL() + "/dashboard/player/security-store#black-box")
			buildPublisher = buildPublisherFanout{gatedBuildPublisher{gate, buildFeed}, raidAlarm, blackBox}
			go func() {
				defer func() {
					if r := recover(); r != nil {
						slog.Error("component=servers", "msg", "base raid alarm panic recovered", "server_id", row.ID, "panic", fmt.Sprint(r))
					}
				}()
				raidAlarm.Run(workerCtx)
			}()
		}
		engine.SetBuildPublisher(buildPublisher)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("component=servers", "msg", "build feed panic recovered", "server_id", row.ID, "panic", fmt.Sprint(r))
				}
			}()
			buildFeed.Run(workerCtx)
		}()
	}

	publisher, killFeed, err := a.killfeedDelivery(workerCtx, row, setupStore, a.feedSender(row.ID))
	if err != nil {
		return err
	}
	publisher.SetCustomizer(a.embedCustomizer(), row.DisplayName)
	publisher.SetServerNameFunc(a.serverNameFunc())
	// While the server is in maintenance its public feeds take no events (maintenance_mode.go).
	feedGate := maintenanceGate{a: a, serverID: row.ID}
	engine.SetKillPublisher(gatedKillPublisher{feedGate, publisher})

	if a.ChannelRoutes != nil && a.Discord != nil && a.Discord.Session() != nil {
		// HITFEED: only published when this server's installation has a HITFEED
		// route (no legacy channel, no KILLFEED fallback). Aggregated and rate
		// capped; all route lookups and Discord I/O happen on its own goroutine,
		// so a Discord/DB failure can never stall ADM parsing or kill processing.
		hitFeed := discord.NewHitfeedPublisher(a.feedSender(row.ID), a.ChannelRoutes, row.GuildID, row.ID)
		hitFeed.SetCustomizer(a.embedCustomizer(), a.serverNameFunc())
		engine.SetHitPublisher(gatedHitPublisher{feedGate, hitFeed})
		go func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("component=servers", "msg", "hitfeed panic recovered", "server_id", row.ID, "panic", fmt.Sprint(r))
				}
			}()
			hitFeed.Run(workerCtx)
		}()
	}

	if a.ChannelRoutes != nil && a.Discord != nil && a.Discord.Session() != nil {
		// CONNECTIONS: only published when this server's installation has a
		// CONNECTIONS route (no legacy channel, no KILLFEED or voice-counter
		// fallback). Bounded queue + a single goroutine; route lookups and Discord
		// I/O happen there, so a Discord/DB failure can never stall ADM parsing,
		// presence tracking or persistence.
		connectionsFeed := discord.NewConnectionsPublisher(a.feedSender(row.ID), a.ChannelRoutes, row.GuildID, row.ID)
		connectionsFeed.SetCustomizer(a.embedCustomizer(), a.serverNameFunc())
		connectionsFeed.SetEarnings(a.sessionEarningsFunc(row))
		engine.SetConnectionPublisher(gatedConnectionPublisher{feedGate, connectionsFeed})
		go func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("component=servers", "msg", "connections feed panic recovered", "server_id", row.ID, "panic", fmt.Sprint(r))
				}
			}()
			connectionsFeed.Run(workerCtx)
		}()
	}

	var pveFeed *discord.PveFeedPublisher
	if a.ChannelRoutes != nil && a.Discord != nil && a.Discord.Session() != nil {
		// PVE_FEED: provably non-PvP deaths (today: explicit suicides). Only a
		// death the feed CLAIMS (a PVE_FEED route exists for this server) is kept
		// off the legacy death feed; with no route nothing is claimed and the
		// legacy death feed behaves exactly as before. No KILLFEED fallback.
		// Bounded queue + a single goroutine; Discord/DB failures cannot reach
		// persistence, ADM parsing or the other feeds.
		pveFeed = discord.NewPveFeedPublisher(a.feedSender(row.ID), a.ChannelRoutes, row.GuildID, row.ID)
		pveFeed.SetCustomizer(a.embedCustomizer(), a.serverNameFunc())
		engine.SetPveDeathPublisher(gatedPveDeathPublisher{feedGate, pveFeed})
	}

	deathPublisher, deathFeed, err := a.deathfeedDelivery(workerCtx, row, setupStore, a.feedSender(row.ID))
	if err != nil {
		return err
	}
	deathPublisher.SetDeliveryScope(deliveryScope)
	engine.SetDeathPublisher(gatedDeathPublisher{feedGate, deathPublisher})
	killFeed.SetLatencyServerID(row.ID)
	deathFeed.SetLatencyServerID(row.ID)
	killFeed.SetDeliveryScope(deliveryScope)
	deathFeed.SetDeliveryScope(deliveryScope)
	if pveFeed != nil {
		pveFeed.SetFeed(deathFeed)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("component=servers", "msg", "pve feed panic recovered", "server_id", row.ID, "panic", fmt.Sprint(r))
				}
			}()
			pveFeed.Run(workerCtx)
		}()
	}
	if a.DB != nil && a.DB.Pool != nil {
		// Feed journal (migration 0066, no schema change since): every card is recorded
		// before its event is answered, in both delivery modes (production hardening PH04),
		// so a restart - a crash included - replays undelivered cards and takes back the
		// previous process's shown cards. FEED_ROTATING_JOURNAL=off is the way back to a
		// rotating feed that records nothing and only drains what an immediate-mode
		// process left (its waiting cards are then memory-only, and the status says so).
		journal := repository.NewFeedCardRepository(a.DB.Pool)
		killFeed.SetJournal(journal, fmt.Sprintf("KILLFEED:%d", row.ID))
		deathFeed.SetJournal(journal, fmt.Sprintf("DEATH_FEED:%d", row.ID))
		if !feedRotatingJournal() {
			killFeed.SetRotatingJournal(false)
			deathFeed.SetRotatingJournal(false)
		}
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("component=servers", "msg", "killfeed rotating feed panic recovered", "server_id", row.ID, "panic", fmt.Sprint(r))
			}
		}()
		killFeed.Run(feedCtx)
	}()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("component=servers", "msg", "death feed rotating feed panic recovered", "server_id", row.ID, "panic", fmt.Sprint(r))
			}
		}()
		deathFeed.Run(feedCtx)
	}()
	// Registered only now that both Run loops are started: the worker's exit
	// path waits on them (WaitDone) before dropping them from the registry.
	ownedFeeds = append(ownedFeeds, killFeed, deathFeed)
	a.addRotatingFeed(killFeed)
	a.addRotatingFeed(deathFeed)

	if store.ranked != nil {
		go func() {
			reconcile := func() {
				if count, err := store.ranked.ReconcileServerAwards(workerCtx, row.ID); err != nil && workerCtx.Err() == nil {
					slog.Warn("component=ranked", "event", "reconciliation_failed", "server_id", row.ID, "err", err.Error())
				} else if count > 0 {
					slog.Info("component=ranked", "event", "awards_reconciled", "server_id", row.ID, "count", count)
				}
			}
			reconcile()
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-workerCtx.Done():
					return
				case <-ticker.C:
					reconcile()
				}
			}
		}()
	}
	pq := killfeed.NewPersistenceQueueWithServerID(store, row.GuildID, row.ID, row.ProviderServiceID)
	pq.SetKillPostProcessor(store)
	pq.SetDeathPostProcessor(store)
	if a.LinkService != nil {
		pq.SetLinkChallengeObserver(a.LinkService)
	}
	if a.Identity != nil {
		engine.SetEmoteObserver(a)
	}
	engine.SetPresenceObserver(linkTimeRecorder{a: a, guildID: row.GuildID, serverID: row.ID})
	if feedCardRecovery() && killFeed.ClaimsOwedCards() && deathFeed.ClaimsOwedCards() {
		// Both feeds record their cards, so a card can be owed and claimed exactly once. With a
		// feed that keeps no record (no database, or FEED_ROTATING_JOURNAL=off) nothing is owed.
		serverID := row.ID
		pq.SetCardRecovery(killfeed.CardRecoveryConfig{Window: discord.FeedReplayWindow(), OnExpired: func(kind string) {
			discord.Deliveries.RecordOwedExpired(serverID, owedCardRoute(kind))
		}})
	}
	slog.Info("component=servers", "msg", "owed-card record", "server_id", row.ID, "enabled", pq.CardRecovery().Enabled, "switch_on", feedCardRecovery())
	engine.SetPersistence(pq)
	ownedPQ = pq
	a.addPersistQueue(pq)
	// C.A.S.E. Phase 2B is opt-in until source-addressed evidence and replay
	// verification are proven in production. It writes no detector verdicts.
	// Attach before engine.Start; all hit/lifecycle events use the SAME ADM
	// poller and the SAME durable checkpoint as the existing killfeed.
	if caseEvidenceEnabledForServer(row.ID) && a.DB != nil && a.DB.Pool != nil && a.Checkpoints != nil {
		evidence := repository.NewCaseEvidenceRepository(a.DB.Pool)
		async := caseEvidenceAsyncForServer(row.ID)
		if async {
			ownedEQ = killfeed.NewEvidenceQueue(evidence, row.ID)
			engine.SetEvidenceSink(ownedEQ)
			a.addEvidenceQueue(ownedEQ)
		} else {
			engine.SetEvidenceStore(evidence)
		}
		engine.SetBuildEvidenceEnabled(caseBuildEvidenceEnabledForServer(row.ID))
		caseCollectorRunning.Store(row.ID, true)
		slog.Info("component=case", "event", "evidence_collector_enabled", "server_id", row.ID, "async", async)
	}

	// Phase 3 (docs/PLAYER_INTELLIGENCE.md): the location-history pipeline, fully separate from
	// pq above - see internal/killfeed/location_queue.go's package doc for why it must never
	// share pq's blocking EnqueueAndWait semantics.
	lq := killfeed.NewLocationQueue(store, row.GuildID, row.ID)
	lq.SetIntrusionEngine(a.Intrusion)
	if a.DB != nil && a.DB.Pool != nil && a.Discord != nil && a.Discord.Session() != nil {
		// Perimeter Watch: DMs a base owner when someone else is seen near their
		// registered base. Off until the server owner turns it on.
		perimeter := discord.NewPerimeterWatchPublisher(repository.NewPerimeterWatchRepository(a.DB.Pool), a.Discord.Session(), row.GuildID, row.ID)
		perimeter.SetServerName(a.serverNameFunc())
		perimeter.SetFactionSecurity(repository.NewFactionSecurityRepository(a.DB.Pool))
		lq.SetLocationObserver(locationObserverFanout{perimeter, blackBox})
		go func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("component=servers", "msg", "perimeter watch panic recovered", "server_id", row.ID, "panic", fmt.Sprint(r))
				}
			}()
			perimeter.Run(workerCtx)
		}()
	}
	engine.SetLocationQueue(lq)
	// Live Sync phase 1: the selected ADM file is recorded as the server's current boot session,
	// which current-session location queries trust (docs/CHAMPION_LIVE_SYNC.md).
	if a.Locations != nil {
		engine.SetADMSessionStore(a.Locations)
	}
	ownedLQ = lq
	a.addLocationQueue(lq)

	// Presence changes only nudge the online counter loop (online_counter.go),
	// which resolves the authoritative count and renames the channel on its
	// own goroutine. This callback runs on the ADM pipeline and must never
	// make a Discord or Nitrado call itself: a rename rate limit here would
	// stall kill processing.
	engine.OnPlayersChanged(func(int) {
		if a.counterServes(row.ID) {
			a.pokeOnlineCounter()
		}
	})
	engine.OnNewBoot(func(cleared int) {
		// A server restart ended every open session of the previous boot:
		// close them in the activity store too, so phantom "connected" rows
		// stop accruing observed playtime for /link. Accrued time is kept.
		if a.ActivityRepository != nil {
			resetCtx, cancel := context.WithTimeout(workerCtx, 5*time.Second)
			if err := a.ActivityRepository.ResetConnectedForRestart(resetCtx, row.GuildID, row.ID); err != nil {
				slog.Warn("component=link_activity", "event", "server_restart_reset_failed", "server_id", row.ID, "err", err.Error())
			} else {
				slog.Info("component=link_activity", "event", "server_restart_reset", "server_id", row.ID, "cleared_presence", cleared)
			}
			cancel()
		}
	})
	a.registerCounterSource(row.ID, counterSource{serviceID: row.ProviderServiceID, live: client, engine: engine})

	if a.Workers != nil {
		a.Workers.Register(workerName)
		a.Workers.Heartbeat(workerName)
		// Live Sync phase 2.1: the heartbeat advances on every completed poll cycle - a quiet ADM is a
		// working worker. Nitrado failures are reported by the adm_source component, not by faking a
		// dead worker; a worker whose cycles stop still goes stale (WORKER_STALLED).
		engine.OnPollCycle(func(killfeed.PollOutcome) { a.Workers.Heartbeat(workerName) })
	}

	queueRunning := make(chan struct{})
	queueDone = queueRunning
	go func() {
		defer close(queueRunning)
		defer func() {
			if r := recover(); r != nil {
				slog.Error("component=servers", "msg", "persistence queue panic recovered", "server_id", row.ID, "panic", fmt.Sprint(r))
				if a.Workers != nil {
					a.Workers.Error(workerName, fmt.Errorf("persistence queue panic: %v", r))
				}
			}
		}()
		pq.Run(workerCtx)
	}()

	locationQueueRunning := make(chan struct{})
	locationQueueDone = locationQueueRunning
	go func() {
		defer close(locationQueueRunning)
		defer func() {
			if r := recover(); r != nil {
				slog.Error("component=servers", "msg", "location queue panic recovered", "server_id", row.ID, "panic", fmt.Sprint(r))
			}
		}()
		lq.Run(workerCtx)
	}()

	evidenceQueueDone := make(chan struct{})
	go func() {
		defer close(evidenceQueueDone)
		if ownedEQ != nil {
			ownedEQ.Run() // recovers a panic itself, per part; ends after Close
		}
	}()

	// Live Sync phase 2: the non-ADM log watchers run beside the engine, never inside it.
	liveSyncCtx, stopLiveSync := context.WithCancel(workerCtx)
	liveSyncDone := a.startLiveSync(liveSyncCtx, row, client)

	slog.Info("component=servers", "msg", "server worker running", "server_id", row.ID, "display_name", row.DisplayName)
	err = engine.Start(workerCtx)
	// The engine has handed over its last evidence. Its drain has its own short budget and runs
	// beside the ordered stop below, which never waits for it.
	ownedEQ.Close()
	// Ordered stop: intake has ended (the engine returned), the accepted events are written,
	// and only then do the feeds make their final flush - but never later than
	// feedFinalFlushWait, so a slow database cannot cost the cards already waiting. The location
	// queue has been draining since the cancellation; it is waited for last, so it never delays
	// a card.
	stopWorkerInOrder(feedFinalFlushWait, func() {
		stopLiveSync()
		<-liveSyncDone
		pq.Close()
		<-queueDone
	}, stopFeeds, func() {
		lq.Close()
		<-locationQueueDone
	})
	<-evidenceQueueDone
	if err != nil && a.Workers != nil {
		a.Workers.Error(workerName, err)
	}
	slog.Info("component=servers", "msg", "server worker stopped", "server_id", row.ID)
	return err
}

// killfeedDelivery builds the kill-card publisher of one server's worker and the feed its cards
// are posted through. Both resolve the channel the same way: the installation's KILLFEED route
// for (guild row, server) first, and the legacy stored channel only when no route is configured.
// Only a server of the bound guild has a legacy channel (killfeedLegacyGuild): a server of another
// guild row posts through its route only, and with no route its kill is stored and no card posted.
func (a *App) killfeedDelivery(ctx context.Context, row repository.GameServer, setupStore discord.SetupStore, api discord.FeedIdentityAPI) (*discord.KillfeedPublisher, *discord.RotatingFeed, error) {
	legacyGuildID, envChannel, err := a.killfeedLegacyGuild(ctx, row)
	if err != nil {
		return nil, nil, err
	}
	publisher := discord.NewKillfeedPublisher(a.Discord, envChannel)
	publisher.BindStore(setupStore, legacyGuildID)
	if a.ChannelRoutes != nil {
		// KILLFEED resolves per (guild, server) through the installation
		// route model first; the legacy GuildSetup/env channel is only the
		// fallback when no route is configured.
		publisher.SetRouting(a.ChannelRoutes, row.GuildID, row.ID)
	}
	killFeed := discord.NewRotatingFeed(api, setupStore, legacyGuildID, func(s *discord.GuildSetup) string { return s.KillfeedChannelID }, rotatingFeedInterval, rotatingFeedBatchSize)
	killFeed.SetRouteChannelResolver(publisher.RouteChannelID)
	killFeed.SetRouteLookup(publisher.RouteLookup)
	killFeed.SetMode(feedDeliveryMode())
	publisher.SetFeed(killFeed)
	return publisher, killFeed, nil
}

// killfeedLegacyGuild names where a server's legacy kill channel may come from when it has no
// KILLFEED route: for a server of the bound guild, that guild (legacyChannelGuild), whose stored
// setup is then read, and the KILLFEED_CHANNEL_ID environment channel, which belongs to the bound
// guild. For every other server both are empty: routes only.
func (a *App) killfeedLegacyGuild(ctx context.Context, row repository.GameServer) (discordGuildID, envChannel string, err error) {
	discordGuildID, err = a.legacyChannelGuild(ctx, row, "killfeed")
	if err != nil || discordGuildID == "" {
		return "", "", err
	}
	if discordGuildID == a.Config.DiscordGuildID {
		envChannel = a.Config.KillfeedChannelID
	}
	return discordGuildID, envChannel, nil
}

// legacyChannelGuild is the one rule for every legacy (pre-route) channel of a server's worker:
// the kill feed, the death feed and the ADM monitor. Only a server of the bound guild
// (a.Config.DiscordGuildID is the Discord guild of its own guild row, guilds.id =
// game_servers.guild_id) may fall back to a legacy channel when it has no route for a feed; this
// then returns the bound guild, whose stored setup the feed reads. For every other server it
// returns an empty guild: routes only. The channels stored on another guild's row are retired
// /setup channels (legacySetupReplacements) and are not posted to, and the bound guild's channels
// are never another guild's fallback; with no route the server's events are stored and nothing is
// posted for that feed until a route exists. A failed lookup is an error, so the worker is
// started again later; it is never answered with a legacy channel. feed only names the caller in
// the log line.
func (a *App) legacyChannelGuild(ctx context.Context, row repository.GameServer, feed string) (string, error) {
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	discordGuildID, err := a.discordGuildIDFor(lookupCtx, row.GuildID)
	if err != nil {
		return "", fmt.Errorf("resolve the Discord guild of server %d (guild row %d): %w", row.ID, row.GuildID, err)
	}
	if discordGuildID == "" {
		slog.Warn("component=servers", "event", feed+"_legacy_channel_unavailable", "server_id", row.ID, "guild_id", row.GuildID, "reason", "guild_row_has_no_discord_guild")
		return "", nil
	}
	if a.Config == nil || discordGuildID != a.Config.DiscordGuildID {
		// The usual state of every server outside the bound guild, so not a warning.
		slog.Debug("component=servers", "event", feed+"_legacy_channel_unavailable", "server_id", row.ID, "guild_id", row.GuildID, "reason", "server_not_of_the_bound_guild")
		return "", nil
	}
	return discordGuildID, nil
}

// deathfeedDelivery builds the death-card publisher of one server's worker and the feed its cards
// are posted through. The feed resolves the installation's PVE_FEED route for (guild row, server)
// first, separate from KILLFEED; the legacy stored death channel is the fallback only when that
// route does not exist or cannot be resolved. Only a server of the bound guild has that legacy
// channel (legacyChannelGuild): a server of another guild row posts through its route only. With
// no channel, the death is stored and its card is posted nowhere (the feed counts it as unrouted).
func (a *App) deathfeedDelivery(ctx context.Context, row repository.GameServer, setupStore discord.SetupStore, api discord.FeedIdentityAPI) (*discord.DeathfeedPublisher, *discord.RotatingFeed, error) {
	legacyGuildID, err := a.legacyChannelGuild(ctx, row, "deathfeed")
	if err != nil {
		return nil, nil, err
	}
	deathPublisher := discord.NewDeathfeedPublisher(a.Discord, setupStore, legacyGuildID)
	deathFeed := discord.NewRotatingFeed(api, setupStore, legacyGuildID, func(s *discord.GuildSetup) string { return s.DeathChannelID }, rotatingFeedInterval, rotatingFeedBatchSize)
	if a.ChannelRoutes != nil {
		lookup := func() (string, bool, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			channelID, found, err := a.ChannelRoutes.Resolve(ctx, row.GuildID, row.ID, "PVE_FEED")
			if err != nil {
				slog.Warn("component=discord", "event", "channel_route_fallback", "route_key", "PVE_FEED", "server_id", row.ID, "reason", "lookup_error", "err", err.Error())
				return "", false, err
			}
			if !found {
				return "", false, nil
			}
			return channelID, true, nil
		}
		deathFeed.SetRouteChannelResolver(func() string {
			channelID, _, _ := lookup()
			return channelID
		})
		// The same lookup with its outcome kept, so "no route" and "could not look" stay apart.
		deathFeed.SetRouteLookup(lookup)
	}
	deathFeed.SetRoute("DEATH_FEED")
	deathFeed.SetMode(feedDeliveryMode())
	deathPublisher.SetFeed(deathFeed)
	return deathPublisher, deathFeed, nil
}

// admMonitorDelivery builds the ADM monitor of one server's worker. ADMIN_LOGS resolves per
// (guild row, server) first; the legacy GuildSetup.ADMMonitorChannelID is only the fallback, and
// only a server of the bound guild has it (legacyChannelGuild): a server of another guild row
// posts through its route only. With no channel, the monitor posts nothing, and a panel such a
// server left in the bound guild's legacy channel is retired first (retireStrandedADMMonitorMessage).
func (a *App) admMonitorDelivery(ctx context.Context, row repository.GameServer, setupStore discord.SetupStore, editor discord.MessageEditor, messageID string, saveMessage func(string)) (*discord.ADMMonitorPublisher, error) {
	legacyGuildID, err := a.legacyChannelGuild(ctx, row, "adm_monitor")
	if err != nil {
		return nil, err
	}
	if legacyGuildID == "" && messageID != "" {
		// Not a server of the bound guild (legacyChannelGuild), and it holds a panel id.
		messageID = a.retireStrandedADMMonitorMessage(ctx, row, setupStore, editor, messageID, saveMessage)
	}
	monitor := discord.NewADMMonitorPublisher(editor, setupStore, legacyGuildID, row.ID, messageID, saveMessage)
	if a.ChannelRoutes != nil {
		monitor.SetRouting(a.ChannelRoutes, row.GuildID)
	}
	return monitor, nil
}

// retireStrandedADMMonitorMessage runs once per worker start for a server outside the bound guild
// that still holds an ADM monitor message id (server_configs.adm_monitor_message_id, one per
// server). Before servers of other guilds were kept out of the bound guild's legacy channels,
// such a server's panel was posted in the bound guild's legacy ADM monitor channel; with no
// channel left for the server nothing edits it any more and it would stay there, showing another
// customer's server. When no ADMIN_LOGS route resolves for the server, that one message is
// deleted from that one channel and the stored id cleared; a message Discord no longer knows
// counts as deleted. A failed delete keeps the id: the next worker start tries again, once.
//
// Nothing is deleted when a route resolves (the stored id is then that channel's panel, or Update
// replaces it there), when the route lookup fails (a route may exist), or when the bound guild
// has no stored legacy monitor channel (there is no channel to look in). It returns the id the
// monitor starts with: empty once the message is gone.
func (a *App) retireStrandedADMMonitorMessage(ctx context.Context, row repository.GameServer, setupStore discord.SetupStore, editor discord.MessageEditor, messageID string, saveMessage func(string)) string {
	if a.Config == nil || a.Config.DiscordGuildID == "" || setupStore == nil {
		return messageID
	}
	if a.ChannelRoutes != nil {
		lookupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		channelID, found, err := a.ChannelRoutes.Resolve(lookupCtx, row.GuildID, row.ID, "ADMIN_LOGS")
		cancel()
		if err != nil {
			slog.Warn("component=adm", "event", "stranded_monitor_message_kept", "server_id", row.ID, "guild_id", row.GuildID, "reason", "route_lookup_error", "err", err.Error())
			return messageID
		}
		if found && channelID != "" {
			return messageID
		}
	}
	setup, err := setupStore.Get(a.Config.DiscordGuildID)
	if err != nil || setup == nil || setup.ADMMonitorChannelID == "" {
		reason := "bound_guild_has_no_legacy_monitor_channel"
		if err != nil {
			reason = "bound_guild_setup_unavailable"
		}
		slog.Warn("component=adm", "event", "stranded_monitor_message_kept", "server_id", row.ID, "guild_id", row.GuildID, "reason", reason)
		return messageID
	}
	var gone bool
	if botID := a.botUserID(); botID != "" && discord.CanReadMessages(editor) {
		// The stored id alone is not proof. The message is read first and deleted only when it is
		// provably the bot's own ADM monitor panel in that channel; this server owns the id (it
		// is the one stored for it). Anything else is left where it is, for review.
		var verdict discord.MonitorOwnership
		gone, verdict, err = discord.RetireVerifiedADMMonitorMessage(editor, botID, setup.ADMMonitorChannelID, messageID)
		if !gone && (verdict == discord.MonitorNotOurs || verdict == discord.MonitorUnknown) {
			slog.Warn("component=adm", "event", "stranded_monitor_message_kept", "server_id", row.ID, "guild_id", row.GuildID,
				"reason", "not_proven_to_be_this_bots_monitor_panel", "verdict", string(verdict), "err", fmt.Sprint(err))
			return messageID
		}
	} else {
		gone, err = discord.RetireADMMonitorMessage(editor, setup.ADMMonitorChannelID, messageID)
	}
	if !gone {
		slog.Warn("component=adm", "event", "stranded_monitor_message_kept", "server_id", row.ID, "guild_id", row.GuildID, "reason", "delete_failed_retry_at_next_worker_start", "err", fmt.Sprint(err))
		return messageID
	}
	if saveMessage != nil {
		saveMessage("")
	}
	slog.Info("component=adm", "event", "stranded_monitor_message_cleared", "server_id", row.ID, "guild_id", row.GuildID)
	return ""
}

// feedSender is the Discord sender a server's feeds post through: the bot's feed session, wrapped
// so a server with a feed identity enabled posts under it (docs/FEED_IDENTITY.md).
func (a *App) feedSender(serverID int64) discord.FeedIdentityAPI {
	return a.FeedIdentity.Sender(discord.NewFeedSession(a.Discord.Session()), serverID)
}

// feedFinalFlushWait is the longest a stopping worker's kill and death feeds wait for the
// persistence drain before they make their final flush. It is half of shutdownWorkerStop, so the
// flush itself still fits in the time a shutdown gives a worker. A card whose event is committed
// after the feeds have stopped is journalled for replay (immediate mode) or counted as dropped
// (RotatingFeed.undeliveredAtStop); the event itself is stored either way.
const feedFinalFlushWait = 6 * time.Second

// stopWorkerInOrder is a worker's ordered stop: the persistence drain, then the feeds' final flush
// (stopFeedsAfter), and only then the wait for the location queue, whose positions no card needs.
func stopWorkerInOrder(limit time.Duration, drainEvents, stopFeeds, drainLocations func()) {
	stopFeedsAfter(limit, drainEvents, stopFeeds)
	drainLocations()
}

// stopFeedsAfter runs drain and then stop; if drain is still running after limit, stop is called
// then, without waiting for it. stop is a context cancel: calling it twice is harmless. It
// returns when drain has returned.
func stopFeedsAfter(limit time.Duration, drain, stop func()) {
	early := time.AfterFunc(limit, stop)
	drain()
	early.Stop()
	stop()
}
