package killfeed

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Champion Phase 3 (docs/PLAYER_INTELLIGENCE.md): a bounded, batched, off-hot-path location-event
// pipeline. ADM parsing already extracts Position{X,Y,Z} on any event whose metadata block
// includes "pos=<...>" (parser.go's posRe) but it was previously read only transiently (kill
// distance, optional embed coordinates) and never persisted. This file adds that persistence path
// as a fully separate, additive component - internal/killfeed/persistence.go's PersistenceQueue
// (kills/deaths/connect/disconnect durable records) is completely untouched.
//
// The critical difference from PersistenceQueue: that queue's EnqueueAndWait blocks processLine
// until the database write completes (or times out) - acceptable there because a kill/death must
// be durable before Discord publish. A location event has no such ordering requirement, and the
// task's own instruction is explicit: "Do NOT add synchronous DB writes directly into the parser
// loop if it can stall ADM processing." LocationQueue.EnqueueEvent is therefore always
// fire-and-forget - a full queue drops the newest candidate and counts it, exactly like
// PersistenceQueue's own overflow policy, but processLine is never blocked waiting for the result.

// LocationStore is the database surface the location worker needs. UpsertPlayer intentionally
// reuses the exact PersistenceStore method signature (same repository, same idempotent
// ON CONFLICT upsert) - a location event never needs its own player-identity logic.
type LocationStore interface {
	UpsertPlayer(ctx context.Context, guildID int64, dayzID, displayName string, seenAt time.Time) (int64, error)
	// InsertLocationEvents durably inserts a batch in the given order, deduplicating a repeat ADM
	// line via ON CONFLICT DO NOTHING against the (player_id, server_id, event_type, observed_at)
	// constraint (task section 14: "no duplicate location events after ADM replay"). inserted is
	// the count of rows actually written (excluding conflicts), for the events_persisted metric.
	InsertLocationEvents(ctx context.Context, events []repository.LocationEventInput) (inserted int, err error)
}

// Location event type vocabulary (task section 3), independent of killfeed.EventType - a location
// event's own classification is coarser (e.g. PLAYER_DEATH and SUICIDE_ACTION both map to DEATH).
const (
	LocationEventConnect     = "CONNECT"
	LocationEventDisconnect  = "DISCONNECT"
	LocationEventHit         = "HIT"
	LocationEventKill        = "KILL"
	LocationEventDeath       = "DEATH"
	LocationEventRespawn     = "RESPAWN"
	LocationEventUnconscious = "UNCONSCIOUS"
	LocationEventOther       = "OTHER_ADM"
	// LocationEventPlayerList is a routine five-minute ADM player-list observation
	// (docs/CHAMPION_LIVE_SYNC.md). Every one is preserved.
	LocationEventPlayerList = "PLAYER_LIST"
)

// LocationSource is the physical origin of a location observation: the canonical ADM file name,
// the byte offset at the end of the line, and the line's server-local time (no timezone - see
// admClock). An empty File means "unknown source" (legacy path, tests).
type LocationSource struct {
	File      string
	Offset    int64
	LocalTime *time.Time
	Snapshot  string // player-list snapshot identity, when the observation came from one
}

// locationEventTypeFor maps an Engine EventType to the location_event_type vocabulary above.
func locationEventTypeFor(t EventType) string {
	switch t {
	case EventPlayerConnect:
		return LocationEventConnect
	case EventPlayerDisconnect:
		return LocationEventDisconnect
	case EventPlayerHit:
		return LocationEventHit
	case EventPlayerKill:
		return LocationEventKill
	case EventPlayerDeath, EventSuicideAction:
		return LocationEventDeath
	case EventPlayerRespawn:
		return LocationEventRespawn
	case EventPlayerUnconscious:
		return LocationEventUnconscious
	default:
		return LocationEventOther
	}
}

type locationCandidate struct {
	player     *PlayerRef
	eventType  string
	observedAt time.Time
	source     LocationSource
}

// maxLocationQueue bounds in-flight location candidates so memory stays flat (task section 4:
// "bounded queue"). Larger than PersistenceQueue's 500: a candidate is produced for every
// position-carrying event (connect/disconnect/hit/kill/death/etc.), not just kill/death/
// connect/disconnect, so throughput is higher per poll.
const maxLocationQueue = 2000

// locationBatchSize/locationBatchInterval bound how long candidates wait before one batched
// insert (task section 4: "batched insert") - whichever limit is hit first triggers a flush, so a
// quiet period never leaves candidates sitting unpersisted indefinitely.
const (
	locationBatchSize     = 100
	locationBatchInterval = 500 * time.Millisecond
)

// locationDrainBudget bounds what a stopping queue may still write: the batch in flight when the
// worker is cancelled and everything queued behind it. It is half of persistDrainBudget because
// positions matter less than kills: with a database that hangs, this queue has given up (budget plus
// locationDrainFloor) before the persistence queue has, so it never makes a worker's stop longer.
const locationDrainBudget = 5 * time.Second

// locationDrainFloor is the least the drain gets when the batch in flight used up the budget.
const locationDrainFloor = 500 * time.Millisecond

// LocationQueue is a bounded, per-server queue of location-event candidates awaiting durable,
// batched persistence, entirely off the ADM parser's hot path. One instance per server (task
// section 4: "per-installation isolation"), mirroring PersistenceQueue's own per-server scoping.
type LocationQueue struct {
	store    LocationStore
	guildID  int64
	serverID int64
	// intrusion is the optional Phase 4 zone/UAV/Base Radar engine (docs/ZONES_UAV_RADAR.md) - nil-
	// safe throughout (Evaluate is a no-op on a nil engine), so a queue that never had one attached
	// behaves exactly as before this feature existed. Runs synchronously, right after this batch's
	// events were durably persisted, on the exact same consumer goroutine - still fully off the ADM
	// parser's hot path (that separation is LocationQueue's own reason to exist), just an additional
	// step of the same already-async pipeline.
	intrusion *IntrusionEngine
	observer  LocationObserver
	// drainBudget is locationDrainBudget (tests use a small one).
	drainBudget time.Duration

	queue  chan locationCandidate
	closed chan struct{}
	done   chan struct{}

	mu          sync.Mutex
	seen        int64
	persisted   int64
	dropped     int64
	highWater   int
	lastWriteMs int64
}

// NewLocationQueue creates the bounded, per-server location-event queue. A nil store is valid
// (Run then does nothing but drain) - matches PersistenceQueue's own defensive-nil style.
func NewLocationQueue(store LocationStore, guildID, serverID int64) *LocationQueue {
	return &LocationQueue{
		store:       store,
		guildID:     guildID,
		serverID:    serverID,
		drainBudget: locationDrainBudget,
		queue:       make(chan locationCandidate, maxLocationQueue),
		closed:      make(chan struct{}),
		done:        make(chan struct{}),
	}
}

// SetIntrusionEngine attaches the Phase 4 zone/UAV/Base Radar intrusion engine. Must be called
// before Run starts consuming (matches NewLocationQueue's other one-shot setup fields) - safe to
// leave unset entirely, in which case persist() never evaluates zones.
func (q *LocationQueue) SetIntrusionEngine(engine *IntrusionEngine) {
	if q == nil {
		return
	}
	q.intrusion = engine
}

// LocationSample is one durable player position, handed to a LocationObserver.
type LocationSample struct {
	GuildID, ServerID, PlayerID int64
	Gamertag                    string
	X, Z                        float64
	ObservedAt                  time.Time
}

// LocationObserver receives each persisted batch of positions (Perimeter Watch).
// It runs on the location worker goroutine and must not block.
type LocationObserver interface {
	ObserveLocations(samples []LocationSample)
}

// SetLocationObserver attaches an extra consumer of persisted positions. Must be
// called before Run starts; safe to leave unset.
func (q *LocationQueue) SetLocationObserver(o LocationObserver) {
	if q == nil {
		return
	}
	q.observer = o
}

// ServerID returns the game_servers row this queue is scoped to (0 if unset).
func (q *LocationQueue) ServerID() int64 {
	if q == nil {
		return 0
	}
	return q.serverID
}

// EnqueueEvent submits every PlayerRef on ev that carries a non-nil Position as a separate
// location-event candidate (a kill can carry both a killer and a victim position - each becomes
// its own row). Never blocks the caller: on a full queue the candidate is dropped and counted.
func (q *LocationQueue) EnqueueEvent(ev *Event) { q.EnqueueEventAt(ev, LocationSource{}) }

// EnqueueEventAt is EnqueueEvent with the observation's physical source, which makes a replayed
// line deduplicate exactly (same file + offset) and lets current-session queries order
// observations within one ADM file.
func (q *LocationQueue) EnqueueEventAt(ev *Event, src LocationSource) {
	if q == nil || ev == nil {
		return
	}
	eventType := locationEventTypeFor(ev.Type)
	at := eventTime(ev)
	for _, ref := range []*PlayerRef{ev.Player, ev.Victim, ev.Killer, ev.Attacker} {
		if ref == nil || ref.Position == nil || ref.ID == "" {
			continue
		}
		q.enqueue(locationCandidate{player: ref, eventType: eventType, observedAt: at, source: src})
	}
}

// EnqueueObservation submits one player's position observation of an explicit type (the
// player-list path). Non-blocking, like EnqueueEvent.
func (q *LocationQueue) EnqueueObservation(ref *PlayerRef, eventType string, observedAt time.Time, src LocationSource) {
	if q == nil || ref == nil || ref.Position == nil || ref.ID == "" {
		return
	}
	q.enqueue(locationCandidate{player: ref, eventType: eventType, observedAt: observedAt.UTC(), source: src})
}

func (q *LocationQueue) enqueue(c locationCandidate) {
	q.mu.Lock()
	q.seen++
	q.mu.Unlock()
	select {
	case q.queue <- c:
		q.mu.Lock()
		if len(q.queue) > q.highWater {
			q.highWater = len(q.queue)
		}
		q.mu.Unlock()
	default:
		q.mu.Lock()
		q.dropped++
		q.mu.Unlock()
		slog.Debug("component=location", "msg", "location queue full; candidate dropped", "server_id", q.serverID)
	}
}

// Run consumes queued candidates, batching them into bounded, periodic inserts until the queue is
// closed or ctx is cancelled, and then drains what is still queued. Within one batch, candidates are
// inserted in the exact order they were enqueued (task section 4: "no event reordering where order
// matters") - a single goroutine both reads the channel and builds the batch, so ordering is
// structural, not a property that needs separate enforcement.
//
// A cancelled context drains too, like PersistenceQueue.Run: the ADM checkpoint has already moved
// past the queued lines, so a position dropped here is never read again. The batch being written when
// the cancellation arrives and the drain share one locationDrainBudget.
func (q *LocationQueue) Run(ctx context.Context) {
	defer close(q.done)
	ticker := time.NewTicker(locationBatchInterval)
	defer ticker.Stop()
	// When the worker was cancelled, so the drain can take what the in-flight batch left.
	var cancelledAt atomic.Int64
	unwatch := context.AfterFunc(ctx, func() { cancelledAt.Store(time.Now().UnixNano()) })
	defer unwatch()
	stopBegan := func() time.Time {
		if ns := cancelledAt.Load(); ns != 0 {
			return time.Unix(0, ns)
		}
		return time.Time{}
	}
	batch := make([]locationCandidate, 0, locationBatchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		// A batch already taken is finished even if the worker is cancelled meanwhile.
		writeCtx, release := detachBounded(ctx, q.drainBudget)
		records := q.persist(writeCtx, batch)
		release()
		batch = batch[:0]
		q.notify(ctx, records)
	}
	// Checked before each select, which picks at random among ready cases: a tick must not start
	// another write under a fresh budget once the worker is cancelled.
	for ctx.Err() == nil {
		select {
		case c := <-q.queue:
			batch = append(batch, c)
			if len(batch) >= locationBatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-q.closed:
			q.drain(ctx, batch, stopBegan())
			return
		case <-ctx.Done():
		}
	}
	q.drain(ctx, batch, stopBegan())
}

// drain writes batch (taken but not yet written) and everything still queued (task section 4:
// "shutdown flush"). ctx may already be cancelled, so the writes run detached from it, under what is
// left of the drain budget since the stop began. What does not fit is counted as dropped and logged.
func (q *LocationQueue) drain(ctx context.Context, batch []locationCandidate, stopBegan time.Time) {
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), drainBudgetLeft(q.drainBudget, locationDrainFloor, stopBegan, time.Now()))
	defer cancel()
	var records []repository.LocationEventInput
	taken, unwritten := len(batch), 0
	write := func() {
		if drainCtx.Err() != nil {
			unwritten += len(batch)
		} else {
			records = append(records, q.persist(drainCtx, batch)...)
		}
		batch = batch[:0]
	}
	for queued := true; queued; {
		select {
		case c := <-q.queue:
			taken++
			batch = append(batch, c)
			if len(batch) >= locationBatchSize {
				write()
			}
		default:
			write()
			queued = false
		}
	}
	if unwritten > 0 {
		q.mu.Lock()
		q.dropped += int64(unwritten)
		q.mu.Unlock()
	}
	if lost := taken - len(records); lost > 0 && q.store != nil {
		slog.Warn("component=location", "msg", "positions not saved when the location queue stopped", "server_id", q.serverID, "queued", taken, "lost", lost)
	}
	// Every write comes first, so zone checks cannot use up the time the positions need.
	q.notify(ctx, records)
}

// persist upserts each distinct player in the batch (once per player, not once per candidate -
// cheap since a batch typically has few distinct players across many events) then inserts every
// candidate as one ordered batch. A player-upsert failure drops just that player's candidates,
// never the whole batch. It returns the records that are now durable.
func (q *LocationQueue) persist(ctx context.Context, batch []locationCandidate) []repository.LocationEventInput {
	if q.store == nil || len(batch) == 0 {
		return nil
	}
	start := time.Now()
	records := make([]repository.LocationEventInput, 0, len(batch))
	resolved := make(map[string]int64, len(batch))
	for _, c := range batch {
		playerID, ok := resolved[c.player.ID]
		if !ok {
			id, err := q.store.UpsertPlayer(ctx, q.guildID, c.player.ID, c.player.Name, c.observedAt)
			if err != nil {
				slog.Debug("component=location", "msg", "player upsert failed", "err", err.Error())
				resolved[c.player.ID] = 0
				continue
			}
			playerID = id
			resolved[c.player.ID] = id
		}
		if playerID == 0 {
			continue
		}
		// ADM prints <x, z, altitude> (see Position), so map x/z/y come from the accessors, never
		// the raw fields - the heatmaps and zone distance checks all key on x/z.
		pos := *c.player.Position
		y := pos.Altitude()
		records = append(records, repository.LocationEventInput{
			GuildID: q.guildID, ServerID: q.serverID, PlayerID: playerID, Gamertag: c.player.Name,
			X: pos.MapX(), Z: pos.MapZ(), Y: &y,
			EventType: c.eventType, ObservedAt: c.observedAt, Source: "ADM",
			SourceFile: c.source.File, SourceOffset: c.source.Offset, SourceLocalTime: c.source.LocalTime, SnapshotRef: c.source.Snapshot,
		})
	}
	if len(records) == 0 {
		return nil
	}
	inserted, err := q.store.InsertLocationEvents(ctx, records)
	elapsed := time.Since(start)
	q.mu.Lock()
	q.lastWriteMs = elapsed.Milliseconds()
	if err != nil {
		q.dropped += int64(len(records))
		q.mu.Unlock()
		slog.Debug("component=location", "msg", "location batch insert failed", "err", err.Error(), "batch_size", len(records))
		return nil
	}
	q.persisted += int64(inserted)
	q.mu.Unlock()
	return records
}

// notify hands durable positions to the zone checks and the location observer. It does nothing once
// ctx is cancelled, so neither runs for positions saved while a worker stops:
//   - a zone check can post to Discord from this goroutine and needs several queries per position,
//     which would hold up the stop, and one cut short can record an alert that was never sent;
//   - the observer's consumers (Perimeter Watch, the black box recorder) stop with the same context,
//     so nothing would read what they are handed.
//
// Zone presence is stored, so the next process sees the entry or exit at the player's next position.
func (q *LocationQueue) notify(ctx context.Context, records []repository.LocationEventInput) {
	if len(records) == 0 || ctx.Err() != nil {
		return
	}
	// Phase 4 zone/UAV/Base Radar intrusion evaluation (docs/ZONES_UAV_RADAR.md) - only after these
	// positions are confirmed durable, still on this same off-hot-path goroutine. A panic here must never
	// take down the location worker, exactly like every other fire-and-forget consumer in this
	// package (HitPublisher, ConnectionPublisher).
	if q.intrusion != nil {
		func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Warn("component=location", "msg", "intrusion engine panic recovered", "panic", r)
				}
			}()
			locs := make([]locationRecord, 0, len(records))
			for _, rec := range records {
				locs = append(locs, locationRecord{
					GuildID: rec.GuildID, ServerID: rec.ServerID, PlayerID: rec.PlayerID, Gamertag: rec.Gamertag,
					X: rec.X, Z: rec.Z, ObservedAt: rec.ObservedAt,
				})
			}
			q.intrusion.Evaluate(ctx, q.serverID, locs)
		}()
	}
	if q.observer != nil {
		func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Warn("component=location", "msg", "location observer panic recovered", "panic", r)
				}
			}()
			samples := make([]LocationSample, 0, len(records))
			for _, rec := range records {
				samples = append(samples, LocationSample{GuildID: rec.GuildID, ServerID: rec.ServerID, PlayerID: rec.PlayerID,
					Gamertag: rec.Gamertag, X: rec.X, Z: rec.Z, ObservedAt: rec.ObservedAt})
			}
			q.observer.ObserveLocations(samples)
		}()
	}
}

// LocationQueueHealth is a point-in-time snapshot for observability (task section 12).
type LocationQueueHealth struct {
	ServerID    int64
	Depth       int
	Capacity    int
	HighWater   int
	Seen        int64
	Persisted   int64
	Dropped     int64
	LastWriteMs int64
}

// Health returns a snapshot of this queue's counters. Safe on a nil queue.
func (q *LocationQueue) Health() LocationQueueHealth {
	if q == nil {
		return LocationQueueHealth{}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return LocationQueueHealth{
		ServerID: q.serverID, Depth: len(q.queue), Capacity: cap(q.queue), HighWater: q.highWater,
		Seen: q.seen, Persisted: q.persisted, Dropped: q.dropped, LastWriteMs: q.lastWriteMs,
	}
}

// Close signals the worker to drain and stop, flushing any partially-built or still-queued batch
// first (task section 4: "shutdown flush" - a process restart must never silently lose already-
// enqueued location candidates that haven't been batched yet), and waits for it. The drain is bounded
// by locationDrainBudget.
func (q *LocationQueue) Close() {
	if q == nil {
		return
	}
	select {
	case <-q.closed:
	default:
		close(q.closed)
	}
	<-q.done
}
