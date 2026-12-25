package killfeed

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/streaks"
)

// PersistenceStore is the database surface the persistence worker needs.
// Implemented by the real repositories; faked in tests.
type PersistenceStore interface {
	UpsertPlayer(ctx context.Context, guildID int64, dayzID, displayName string, seenAt time.Time) (int64, error)
	InsertKill(ctx context.Context, k repository.KillRecord) error
	InsertDeath(ctx context.Context, d repository.DeathRecord) error
}

type KillAttributionResolver interface {
	ResolveKillAttribution(ctx context.Context, guildID, serverID, killerID, victimID int64, at time.Time) (killerFactionID, victimFactionID, seasonID, warID *int64)
}

type DeathSeasonResolver interface {
	ResolveDeathSeason(ctx context.Context, guildID int64, at time.Time) *int64
}

// StreakContextResolver exposes read-only killer/victim streak snapshots
// (current_streak BEFORE this kill mutates them) so KILLING_SPREE/STREAK_ENDED
// can be classified and persisted on the kill row itself, before combat stats
// are actually mutated. Implementations must not mutate streak state here -
// that still happens afterward, in KillPostProcessor.ProcessPersistedKill,
// preserving persistence-before-publish (and now persistence-before-mutation)
// ordering: the kill row, including its streak context, is durable before any
// stat changes are applied.
type StreakContextResolver interface {
	ResolveStreakContext(ctx context.Context, guildID, killerPlayerID, victimPlayerID int64) (killerStreakBefore, victimStreakBefore int)
}

type KillIDStore interface {
	InsertKillReturning(ctx context.Context, k repository.KillRecord) (int64, error)
}

// IdentifiedKillStore and IdentifiedDeathStore are the inserts that also return the fingerprint
// the row was stored under. It differs from the record's own when the same details were already
// stored for another server or another ADM boot (repository event_identity.go); what is recorded
// about the event afterwards (the victim's ended life) must carry the stored one.
type IdentifiedKillStore interface {
	InsertKillIdentified(ctx context.Context, k repository.KillRecord) (id int64, storedFingerprint string, err error)
}

type IdentifiedDeathStore interface {
	InsertDeathIdentified(ctx context.Context, d repository.DeathRecord) (storedFingerprint string, err error)
}

type KillPostProcessor interface {
	ProcessPersistedKill(ctx context.Context, killID int64, record repository.KillRecord, event *Event)
}

// StagedKillPostProcessor is the optional two-stage form of KillPostProcessor. The queue calls
// ProcessPersistedKillStaged, which does only what the kill card needs (and the writes the next
// event's classification depends on), then publishes the card, and only then calls finish for
// the writes nothing on the card depends on (lives, tournaments, anomaly checks, event scores).
// finish may be nil. Both run on the queue's own goroutine, in log order, before the engine is
// answered, so every write still happens in the order the log reported it and EnqueueAndWait
// keeps its meaning; the card just enters the feed's queue before those writes instead of after.
type StagedKillPostProcessor interface {
	ProcessPersistedKillStaged(ctx context.Context, killID int64, record repository.KillRecord, event *Event) (finish func(context.Context))
}

// DeathPostProcessor enriches a persisted death/suicide's Event (e.g. with
// player stats for the death embed) before onDeathPersisted fires. Unlike
// KillPostProcessor, InsertDeath returns no ID, so there's nothing to pass
// beyond the record itself.
type DeathPostProcessor interface {
	ProcessPersistedDeath(ctx context.Context, record repository.DeathRecord, event *Event)
}

// StagedDeathPostProcessor is the two-stage form of DeathPostProcessor (see
// StagedKillPostProcessor).
type StagedDeathPostProcessor interface {
	ProcessPersistedDeathStaged(ctx context.Context, record repository.DeathRecord, event *Event) (finish func(context.Context))
}
type ActivityRecorder interface {
	RecordConnect(context.Context, int64, int64, int64, time.Time) error
	RecordDisconnect(context.Context, int64, int64, int64, time.Time) error
}
type ActivityCheckpointer interface {
	CheckpointConnected(context.Context, int64, int64, time.Time) error
}

// LinkChallengeObserver is notified of durably-persisted connect/disconnect
// activity so a pending /link request's disconnect-then-reconnect challenge
// can be observed and completed. Errors are logged only; they never block
// normal presence/activity persistence.
type LinkChallengeObserver interface {
	ObserveConnect(ctx context.Context, guildID, playerID int64, at time.Time) error
	ObserveDisconnect(ctx context.Context, guildID, playerID int64, at time.Time) error
}

// PersistenceQueue is a bounded, ordered queue of events awaiting durable
// persistence before Discord publish. Overflow drops the oldest-eligible policy
// is deterministic: when full, the newest event is dropped and counted.
type PersistenceQueue struct {
	store    PersistenceStore
	guildID  int64
	serverID int64
	session  string

	mu        sync.Mutex
	queue     chan *persistRequest
	dropped   int64
	persisted int64
	closed    chan struct{}
	done      chan struct{}

	// onKillPersisted is invoked after a kill is durably inserted. If the insert
	// is a duplicate (already persisted), it is NOT invoked — preventing reposts.
	onKillPersisted func(ev *Event)
	// onDeathPersisted is invoked after a PLAYER_DEATH/SUICIDE_ACTION is durably
	// inserted (same duplicate-guard placement as onKillPersisted).
	onDeathPersisted func(ev *Event)
	linkChallenge    LinkChallengeObserver
	postProcessor    KillPostProcessor
	deathProcessor   DeathPostProcessor
	enqueued         int64
	highWater        int
	oldestAt         time.Time

	// The owed-card record (card_recovery.go): nil while it is off.
	cardRecovery *CardRecoveryConfig
	cardStats    CardRecoveryStats
}

type persistRequest struct {
	event *Event
	ack   chan error
}

func (q *PersistenceQueue) SetKillPostProcessor(processor KillPostProcessor) {
	q.postProcessor = processor
}

// SetDeathPostProcessor attaches the death enrichment hook (e.g. player
// stats for the death embed). Optional: if unset, death events publish
// without it.
func (q *PersistenceQueue) SetDeathPostProcessor(processor DeathPostProcessor) {
	q.deathProcessor = processor
}

// SetLinkChallengeObserver attaches the /link disconnect-reconnect challenge
// tracker. Optional: if unset, connect/disconnect persistence is unaffected.
func (q *PersistenceQueue) SetLinkChallengeObserver(o LinkChallengeObserver) {
	q.linkChallenge = o
}

// ServerID returns the game_servers row this queue is scoped to (0 if unset).
func (q *PersistenceQueue) ServerID() int64 {
	if q == nil {
		return 0
	}
	return q.serverID
}

// maxPersistenceQueue bounds in-flight events so memory stays flat.
const maxPersistenceQueue = 500

// NewPersistenceQueue creates the bounded ordered queue.
func NewPersistenceQueue(store PersistenceStore, guildID int64, sessionID string) *PersistenceQueue {
	return &PersistenceQueue{
		store:   store,
		guildID: guildID,
		session: sessionID,
		queue:   make(chan *persistRequest, maxPersistenceQueue),
		closed:  make(chan struct{}),
		done:    make(chan struct{}),
	}
}
func NewPersistenceQueueWithServerID(store PersistenceStore, guildID, serverID int64, sessionID string) *PersistenceQueue {
	q := NewPersistenceQueue(store, guildID, sessionID)
	q.serverID = serverID
	return q
}

// SetKillPersistedHook registers the callback fired after a kill is durably
// persisted (and not a duplicate). This is where Discord publish happens.
func (q *PersistenceQueue) SetKillPersistedHook(fn func(ev *Event)) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.onKillPersisted = fn
}

// SetDeathPersistedHook registers the callback fired after a PLAYER_DEATH or
// SUICIDE_ACTION is durably persisted (and not a duplicate). This is where
// death-feed Discord publish happens.
func (q *PersistenceQueue) SetDeathPersistedHook(fn func(ev *Event)) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.onDeathPersisted = fn
}
func (q *PersistenceQueue) Enqueue(ev *Event) bool {
	return q.enqueue(ev, nil)
}

// EnqueueAndWait preserves per-worker event order and returns only after the
// event's database work and post-persistence hooks have completed.
func (q *PersistenceQueue) EnqueueAndWait(ctx context.Context, ev *Event) error {
	if q == nil || ev == nil {
		return errors.New("persistence queue unavailable")
	}
	select {
	case <-q.done:
		return errPersistenceStopped
	default:
	}
	ack := make(chan error, 1)
	if !q.enqueue(ev, ack) {
		return errors.New("persistence queue full")
	}
	select {
	case err := <-ack:
		return err
	case <-q.done:
		// The consumer stopped (shutdown). Nobody will answer an event it did not take, so waiting
		// for ctx would hold the engine - and with it the worker's shutdown - for the whole
		// persistence timeout. It may have answered this event just before stopping.
		select {
		case err := <-ack:
			return err
		default:
		}
		return errPersistenceStopped
	case <-ctx.Done():
		return ctx.Err()
	}
}

// errPersistenceStopped is returned for an event the stopped queue never processed. The caller
// treats it like any persistence failure: the checkpoint stays before the event, so the next
// process reads it again.
var errPersistenceStopped = errors.New("persistence queue stopped")

func (q *PersistenceQueue) enqueue(ev *Event, ack chan error) bool {
	if q == nil || ev == nil {
		return false
	}
	// Stamp before sending to the channel. Assigning after enqueue creates a
	// race where the worker can consume the event before its tenant context is set.
	ev.GuildID = q.guildID
	ev.ServerID = q.serverID
	ev.SessionID = q.session
	select {
	case q.queue <- &persistRequest{event: ev, ack: ack}:
		q.mu.Lock()
		q.enqueued++
		if len(q.queue) > q.highWater {
			q.highWater = len(q.queue)
		}
		if q.oldestAt.IsZero() {
			q.oldestAt = time.Now()
		}
		q.mu.Unlock()
		return true
	default:
		q.mu.Lock()
		q.dropped++
		q.mu.Unlock()
		slog.Warn("component=killfeed", "msg", "persistence queue full; event dropped", "type", string(ev.Type))
		return false
	}
}

// Dropped returns the count of events dropped due to a full queue.
func (q *PersistenceQueue) Dropped() int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropped
}

// Depth returns the current queue depth.
func (q *PersistenceQueue) Depth() int {
	return len(q.queue)
}

func (q *PersistenceQueue) QueueHealth() (depth, capacity, highWater int, dropped int64, oldestAge time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	depth = len(q.queue)
	capacity = cap(q.queue)
	highWater = q.highWater
	dropped = q.dropped
	if !q.oldestAt.IsZero() {
		oldestAge = time.Since(q.oldestAt)
	}
	return
}

// persistDrainBudget bounds the flush of events still queued when Run's context is cancelled
// (a shutdown or a worker restart): each one is written with this much time left, so a slow
// database cannot hold the process past its shutdown budget, but a redeploy does not lose the
// kills the ADM checkpoint has already advanced past.
const persistDrainBudget = 10 * time.Second

// persistDrainFloor is the least the drain gets when the event in flight at cancellation used up
// most of the budget: enough for a few quick writes, never a second full budget.
const persistDrainFloor = time.Second

// drainBudgetLeft is what remains of budget for the drain when the stop began at cancelledAt
// (zero: the drain starts the stop and gets all of it). The event in flight and the drain share
// one budget, so a stop takes about budget in all, not budget twice.
func drainBudgetLeft(budget, floor time.Duration, cancelledAt, now time.Time) time.Duration {
	if cancelledAt.IsZero() {
		return budget
	}
	if left := budget - now.Sub(cancelledAt); left > floor {
		return left
	}
	return floor
}

// Run processes queued events in order until the queue is closed and drained. A cancelled
// context drains too: the events already accepted are written under persistDrainBudget rather
// than dropped, and the event being written when the cancellation arrives is finished under the
// same budget (detachBounded): the two share it (drainBudgetLeft), so a stop is bounded by about
// one budget in all.
func (q *PersistenceQueue) Run(ctx context.Context) {
	defer close(q.done)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	// When the worker was cancelled, so the drain can take what the in-flight event left.
	var cancelledAt atomic.Int64
	unwatch := context.AfterFunc(ctx, func() { cancelledAt.Store(time.Now().UnixNano()) })
	defer unwatch()
	stopBegan := func() time.Time {
		if ns := cancelledAt.Load(); ns != 0 {
			return time.Unix(0, ns)
		}
		return time.Time{}
	}
	// Cards a stopped process still owes (card_recovery.go) are looked for before the first
	// event and then on the tick below, always between events.
	q.RecoverOwedCards(ctx)
	for {
		select {
		case request := <-q.queue:
			if request == nil || request.event == nil {
				continue
			}
			// An event already taken is finished even if the worker is cancelled meanwhile:
			// once its row is committed it is deduplicated for good, so the writes that follow
			// the commit (victim death, streaks, awards, the card) would never run again.
			eventCtx, release := detachBounded(ctx, persistDrainBudget)
			err := q.persistOne(eventCtx, request.event)
			release()
			if request.ack != nil {
				request.ack <- err
			}
			q.mu.Lock()
			if len(q.queue) == 0 {
				q.oldestAt = time.Time{}
			}
			q.mu.Unlock()
		case <-ticker.C:
			if checkpointer, ok := q.store.(ActivityCheckpointer); ok && q.serverID > 0 {
				_ = checkpointer.CheckpointConnected(ctx, q.guildID, q.serverID, time.Now().UTC())
			}
			q.RecoverOwedCards(ctx)
		case <-q.closed:
			q.drain(ctx, stopBegan())
			return
		case <-ctx.Done():
			q.drain(ctx, stopBegan())
			return
		}
	}
}

// detachBounded returns a context for one piece of accepted work: it carries ctx's values and
// stays usable after ctx is cancelled, but only for grace - then it is cancelled too, so a stuck
// write cannot hold a shutdown open. release frees it when the work is done.
func detachBounded(ctx context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	out, cancel := context.WithCancel(context.WithoutCancel(ctx))
	var mu sync.Mutex
	var timer *time.Timer
	released := false
	stop := context.AfterFunc(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		if !released {
			timer = time.AfterFunc(grace, cancel)
		}
	})
	return out, func() {
		stop()
		mu.Lock()
		released = true
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
		cancel()
	}
}

// drain writes everything still queued. The context may already be cancelled, so the writes
// run under what is left of persistDrainBudget since the stop began, detached from it.
func (q *PersistenceQueue) drain(ctx context.Context, stopBegan time.Time) {
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), drainBudgetLeft(persistDrainBudget, persistDrainFloor, stopBegan, time.Now()))
	defer cancel()
	for {
		select {
		case request := <-q.queue:
			if request != nil && request.event != nil {
				err := q.persistOne(drainCtx, request.event)
				if request.ack != nil {
					request.ack <- err
				}
			}
		default:
			q.mu.Lock()
			q.oldestAt = time.Time{}
			q.mu.Unlock()
			return
		}
	}
}

// persistOne persists a single event. Kills and deaths are persisted; other
// event types only upsert the player identity.
func (q *PersistenceQueue) persistOne(ctx context.Context, ev *Event) error {
	if q.store == nil {
		return errors.New("persistence store unavailable")
	}

	// Persist based on event type. Only kills/deaths become durable records here;
	// all events upsert their player identities for last_seen tracking.
	switch ev.Type {
	case EventPlayerConnect, EventPlayerDisconnect:
		playerID, err := q.upsertPlayer(ctx, ev.Player)
		if err != nil {
			return err
		}
		if recorder, ok := q.store.(ActivityRecorder); ok && playerID > 0 {
			at := eventTime(ev)
			if ev.Type == EventPlayerConnect {
				if err := recorder.RecordConnect(ctx, q.guildID, q.serverID, playerID, at); err != nil {
					slog.Warn("component=activity", "msg", "connect activity persistence failed", "err", err.Error())
					return err
				}
			} else if err := recorder.RecordDisconnect(ctx, q.guildID, q.serverID, playerID, at); err != nil {
				slog.Warn("component=activity", "msg", "disconnect activity persistence failed", "err", err.Error())
				return err
			}
		}
		if q.linkChallenge != nil && playerID > 0 {
			at := eventTime(ev)
			var challengeErr error
			if ev.Type == EventPlayerConnect {
				challengeErr = q.linkChallenge.ObserveConnect(ctx, q.guildID, playerID, at)
			} else {
				challengeErr = q.linkChallenge.ObserveDisconnect(ctx, q.guildID, playerID, at)
			}
			if challengeErr != nil {
				slog.Debug("component=link", "msg", "challenge observation failed", "err", challengeErr.Error())
			}
		}
		return nil
	case EventPlayerKill:
		killerID, err := q.upsertPlayer(ctx, ev.Killer)
		if err != nil {
			return err
		}
		victimID, err := q.upsertPlayer(ctx, ev.Victim)
		if err != nil {
			return err
		}
		var killerFactionID, victimFactionID, seasonID, warID *int64
		if resolver, ok := q.store.(KillAttributionResolver); ok {
			killerFactionID, victimFactionID, seasonID, warID = resolver.ResolveKillAttribution(ctx, q.guildID, q.serverID, killerID, victimID, eventTime(ev))
		}
		// Streak context is captured here, BEFORE the kill row is persisted and
		// BEFORE combat stats are mutated (mutation still happens afterward, in
		// ProcessPersistedKill via StreakRepository.Increment/Reset) - so the
		// persisted classification always reflects the streak state at the
		// moment of this specific kill, never a value re-derived later from
		// player_combat_stats after it has moved on.
		var killingSpree, streakEnded bool
		var killerStreakAfter, endedStreakCount *int
		if resolver, ok := q.store.(StreakContextResolver); ok {
			killerBefore, victimBefore := resolver.ResolveStreakContext(ctx, q.guildID, killerID, victimID)
			if killerID > 0 {
				after := killerBefore + 1
				killerStreakAfter = &after
				killingSpree = after >= streaks.KillingSpreeThreshold()
			}
			if victimID > 0 && streaks.EndedAnnouncement(victimBefore) {
				streakEnded = true
				endedCount := victimBefore
				endedStreakCount = &endedCount
			}
		}
		rec := repository.KillRecord{
			GuildID:           q.guildID,
			ServerID:          q.serverID,
			SessionID:         q.session,
			Fingerprint:       eventFingerprint(ev),
			IdentityKey:       eventIdentityKey(ev, q.serverID),
			Occurrence:        eventOccurrence(ev),
			KillerPlayerID:    killerID,
			VictimPlayerID:    victimID,
			KillerFactionID:   killerFactionID,
			VictimFactionID:   victimFactionID,
			SeasonID:          seasonID,
			WarID:             warID,
			WeaponRaw:         ev.Weapon,
			WeaponDisplay:     ev.Weapon,
			Distance:          ev.Distance,
			Headshot:          isHeadshotEvent(ev),
			Longshot:          isLongshotEvent(ev),
			KillStyle:         "",
			EventTime:         eventTimePtr(ev),
			SourceFile:        ev.SourceFile,
			SourceOffset:      ev.SourceOffset,
			SourceLocalTime:   ev.SourceLocalTime,
			KillingSpree:      killingSpree,
			KillerStreakAfter: killerStreakAfter,
			StreakEnded:       streakEnded,
			EndedStreakCount:  endedStreakCount,
		}
		var killID int64
		if inserter, ok := q.store.(IdentifiedKillStore); ok {
			// The card the kill owes is stored by the same statement as the kill (nil while
			// the owed-card record is off: the statement is then the one it always was).
			rec.OwedCard = q.owedCardSnapshot(ev)
			var stored string
			if killID, stored, err = inserter.InsertKillIdentified(ctx, rec); err == nil && stored != "" {
				rec.Fingerprint = stored
			}
			if err == nil && len(rec.OwedCard) > 0 {
				ev.CardOwed = &repository.OwedCardKey{GuildID: q.guildID, Kind: repository.OwedCardKill, Ref: rec.Fingerprint}
			}
		} else if inserter, ok := q.store.(KillIDStore); ok {
			killID, err = inserter.InsertKillReturning(ctx, rec)
		} else {
			err = q.store.InsertKill(ctx, rec)
		}
		if errors.Is(err, repository.ErrDuplicate) {
			// Durable dedupe: already persisted — do NOT publish again.
			slog.Debug("component=killfeed", "msg", "kill already persisted; skipping publish", "fingerprint", rec.Fingerprint)
			return nil
		}
		if err != nil {
			slog.Warn("component=killfeed", "msg", "kill persistence failed; not published", "err", err.Error())
			return err
		}
		var finish func(context.Context)
		if q.postProcessor != nil && killID > 0 {
			if staged, ok := q.postProcessor.(StagedKillPostProcessor); ok {
				finish = staged.ProcessPersistedKillStaged(ctx, killID, rec, ev)
			} else {
				q.postProcessor.ProcessPersistedKill(ctx, killID, rec, ev)
			}
		}
		// Publish only after a successful, non-duplicate durable insert.
		q.mu.Lock()
		hook := q.onKillPersisted
		q.mu.Unlock()
		if hook != nil {
			hook(ev)
		}
		// Nobody kept the card (no destination, feeds paused, no publisher): its owed row is
		// closed here. A card the feed recorded removed the row itself.
		q.settleOwedCard(ctx, ev)
		q.mu.Lock()
		q.persisted++
		q.mu.Unlock()
		// The card is queued; the writes nothing on it depends on come last,
		// still before the engine is answered and the next event is taken.
		if finish != nil {
			finish(ctx)
		}
		return nil
	case EventPlayerDeath, EventSuicideAction:
		playerID, err := q.upsertPlayer(ctx, ev.Player)
		if err != nil {
			return err
		}
		var seasonID *int64
		if resolver, ok := q.store.(DeathSeasonResolver); ok {
			seasonID = resolver.ResolveDeathSeason(ctx, q.guildID, eventTime(ev))
		}
		deathType := repository.DeathTypeUnknown
		if ev.Type == EventSuicideAction || ev.Cause == DeathCauseSuicide {
			deathType = repository.DeathTypeSuicide
		}
		rec := repository.DeathRecord{
			GuildID:     q.guildID,
			ServerID:    q.serverID,
			SessionID:   q.session,
			Fingerprint: eventFingerprint(ev),
			IdentityKey: eventIdentityKey(ev, q.serverID),
			Occurrence:  eventOccurrence(ev),
			PlayerID:    playerID,
			SeasonID:    seasonID,
			DeathType:   deathType,
			EventTime:   eventTimePtr(ev),
			// Same physical source as the DEATH location row from this line (heatmap join).
			SourceFile:      ev.SourceFile,
			SourceOffset:    ev.SourceOffset,
			SourceLocalTime: ev.SourceLocalTime,
		}
		if inserter, ok := q.store.(IdentifiedDeathStore); ok {
			rec.OwedCard = q.owedCardSnapshot(ev) // as for a kill: stored with the death
			var stored string
			if stored, err = inserter.InsertDeathIdentified(ctx, rec); err == nil && stored != "" {
				rec.Fingerprint = stored
			}
			if err == nil && len(rec.OwedCard) > 0 {
				ev.CardOwed = &repository.OwedCardKey{GuildID: q.guildID, Kind: repository.OwedCardDeath, Ref: rec.Fingerprint}
			}
		} else {
			err = q.store.InsertDeath(ctx, rec)
		}
		if err != nil {
			if !errors.Is(err, repository.ErrDuplicate) {
				slog.Warn("component=killfeed", "msg", "death persistence failed", "err", err.Error())
				return err
			}
			// Durable dedupe: already persisted — do NOT publish again.
			slog.Debug("component=killfeed", "msg", "death already persisted; skipping publish", "fingerprint", rec.Fingerprint)
		} else {
			var finish func(context.Context)
			if q.deathProcessor != nil {
				if staged, ok := q.deathProcessor.(StagedDeathPostProcessor); ok {
					finish = staged.ProcessPersistedDeathStaged(ctx, rec, ev)
				} else {
					q.deathProcessor.ProcessPersistedDeath(ctx, rec, ev)
				}
			}
			q.mu.Lock()
			hook := q.onDeathPersisted
			q.mu.Unlock()
			if hook != nil {
				hook(ev)
			}
			q.settleOwedCard(ctx, ev)
			if finish != nil {
				finish(ctx)
			}
		}
	default:
		// connect/disconnect/hit/etc: just track the player's identity/last_seen.
		_, _ = q.upsertPlayer(ctx, ev.Player)
		_, _ = q.upsertPlayer(ctx, ev.Victim)
		_, _ = q.upsertPlayer(ctx, ev.Attacker)
	}

	q.mu.Lock()
	q.persisted++
	q.mu.Unlock()
	return nil
}

func (q *PersistenceQueue) upsertPlayer(ctx context.Context, p *PlayerRef) (int64, error) {
	if p == nil || p.ID == "" {
		return 0, nil
	}
	seen := time.Now()
	if p != nil && !q.sessionStart().IsZero() {
		seen = q.sessionStart()
	}
	id, err := q.store.UpsertPlayer(ctx, q.guildID, p.ID, p.Name, seen)
	if err != nil {
		slog.Debug("component=killfeed", "msg", "player upsert failed", "err", err.Error())
		return 0, err
	}
	return id, nil
}

func (q *PersistenceQueue) sessionStart() time.Time { return time.Time{} }

// Close signals the worker to drain and stop.
func (q *PersistenceQueue) Close() {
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

// eventFingerprint reuses the dedupe fingerprint as the durable dedupe key (key version 1). The
// version-2 identity beside it is eventIdentityKey (dedupe.go).
func eventFingerprint(ev *Event) string {
	return fingerprint(ev)
}

// isHeadshotEvent reports whether the event is a confirmed headshot.
func isHeadshotEvent(ev *Event) bool {
	return ev != nil && ev.HitZone == "Head"
}

// isLongshotEvent reports whether the kill's confirmed distance meets the
// authoritative longshot threshold. Classified once, here, at persistence
// time - never re-derived at read time - so it stays independent of (and can
// freely coexist with) headshot, server-record, and bounty classification.
func isLongshotEvent(ev *Event) bool {
	return ev != nil && ev.Distance != nil && *ev.Distance >= presentation.LongshotDistanceMeters
}

func eventTimePtr(ev *Event) *time.Time {
	if ev == nil || ev.Timestamp.IsZero() {
		return nil
	}
	t := ev.Timestamp.UTC()
	return &t
}

func eventTime(ev *Event) time.Time {
	if ev == nil || ev.Timestamp.IsZero() {
		return time.Now().UTC()
	}
	return ev.Timestamp.UTC()
}
