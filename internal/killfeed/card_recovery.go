package killfeed

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The card owed to a stored event (production hardening PH04, the gap between an event's commit
// and its card).
//
// A kill or death is stored first and its card is made afterwards: the rewards run, the card is
// built, and the feed records the card's delivery intent. A process that stops in between leaves
// a stored event with no card - and when its log line is read again it is a duplicate, which
// must never run anything a second time.
//
// So the statement that stores the event also stores one row saying "a card is owed"
// (discord_feed_owed_cards, migration 0149), with the parsed fields of the line the card shows.
// The feed's intent write removes that row in the statement that records the card
// (repository.FeedCardRepository.RecordClaim): the row is there exactly while a stored event has
// no delivery record. The queue looks for its own server's rows that have been there a while -
// at its start and on its existing tick - rebuilds the card from the row with read-only lookups
// and hands it to the same publish hook. Nothing else of the event runs: no insert, no reward,
// no ledger entry, no streak, bounty, ranked award, life or tournament write.
//
// The duplicate path is untouched. A line read again is a duplicate and nothing more.

// CardHandoff is what became of an event's card when it was offered to its publisher.
type CardHandoff int

const (
	// CardNotTaken: nobody keeps the card - no publisher, no destination, the server's feeds are
	// paused, another feed took the event, or the feed keeps no record. The queue then closes the
	// owed row itself: the event's card was not made on purpose.
	CardNotTaken CardHandoff = iota
	// CardRecorded: the feed recorded the card's delivery intent and holds the card. The owed
	// row is gone (the same statement removed it).
	CardRecorded
	// CardElsewhere: the owed row was already gone - another process recorded this event's
	// card. This card was not queued.
	CardElsewhere
	// CardHeld: the feed holds the card in memory because its record could not be written just
	// now. The feed records it (removing the owed row) when it can; the queue leaves the row.
	CardHeld
	// CardLater: a rebuilt card could not be recorded just now and was not queued. The owed row
	// stays for the next look.
	CardLater
)

// CardRecoveryConfig switches the owed-card record on for a queue.
type CardRecoveryConfig struct {
	// Window is the stale policy: a card owed for longer is not posted as if it were live; its
	// row is closed and counted. It is the feed's replay window (one hour).
	Window time.Duration
	// MinAge is how long a row must have been owed before this queue rebuilds its card, so that
	// an event another live process is still working on keeps its own card. Default 20 s.
	MinAge time.Duration
	// Batch bounds the rows of one look. Default 50.
	Batch int
	// OnExpired, when set, is told the kind (repository.OwedCardKill or OwedCardDeath) of every
	// row closed because it was older than Window.
	OnExpired func(kind string)
}

const (
	defaultCardRecoveryMinAge = 20 * time.Second
	defaultCardRecoveryBatch  = 50
	// cardRecoveryBudget bounds one look, which runs on the queue's own goroutine between events.
	cardRecoveryBudget = 10 * time.Second
)

// OwedCardStore is the store surface of the owed-card record. A store that has it writes the
// owed row with the event when KillRecord.OwedCard / DeathRecord.OwedCard is set
// (IdentifiedKillStore, IdentifiedDeathStore).
type OwedCardStore interface {
	OwedCards(ctx context.Context, guildID, serverID int64, minAge time.Duration, limit int) ([]repository.OwedCard, error)
	SettleOwedCard(ctx context.Context, key repository.OwedCardKey) error
}

// KillCardRebuilder and DeathCardRebuilder fill a rebuilt event with what its card shows, from
// reads only: the kill's own row (streak, spree, war) and the lookups the card was built from
// the first time. They must write nothing. ok is false when the event's row is not there (the
// owed row is then closed); an error means it could not be read just now (the row stays).
type KillCardRebuilder interface {
	RebuildKillCard(ctx context.Context, key repository.OwedCardKey, ev *Event) (ok bool, err error)
}

type DeathCardRebuilder interface {
	RebuildDeathCard(ctx context.Context, key repository.OwedCardKey, ev *Event) (ok bool, err error)
}

// CardRecoveryStats counts what this queue's looks at the owed-card record did since it started.
type CardRecoveryStats struct {
	Enabled bool
	// Recovered: cards rebuilt and recorded by their feed. Elsewhere: found recorded by another
	// process at the moment of recording. NotMade: rebuilt and deliberately not made (no
	// destination, maintenance, another feed took it). Expired: older than the stale window.
	// Unreadable: the row could not be turned back into an event, or its event's row is gone.
	// Later: could not be recorded just now, left for the next look.
	Recovered, Elsewhere, NotMade, Expired, Unreadable, Later int64
	// Failures counts looks that could not read the record, and rows that could not be closed.
	Failures int64
	// Looks counts finished looks; LastAt is when the last one began.
	Looks  int64
	LastAt time.Time
}

// SetCardRecovery switches the owed-card record on. Must be called before Run. It does nothing
// unless the queue's store keeps the record (OwedCardStore): without it events are stored and
// published exactly as before.
func (q *PersistenceQueue) SetCardRecovery(cfg CardRecoveryConfig) {
	if q == nil {
		return
	}
	if _, ok := q.store.(OwedCardStore); !ok || cfg.Window <= 0 {
		return
	}
	if cfg.MinAge <= 0 {
		cfg.MinAge = defaultCardRecoveryMinAge
	}
	if cfg.Batch <= 0 {
		cfg.Batch = defaultCardRecoveryBatch
	}
	q.mu.Lock()
	q.cardRecovery = &cfg
	q.mu.Unlock()
}

func (q *PersistenceQueue) cardRecoveryConfig() *CardRecoveryConfig {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.cardRecovery
}

// CardRecovery reports the owed-card counters.
func (q *PersistenceQueue) CardRecovery() CardRecoveryStats {
	if q == nil {
		return CardRecoveryStats{}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	out := q.cardStats
	out.Enabled = q.cardRecovery != nil
	return out
}

// owedCardSnapshot is the card snapshot to store with ev, or nil when the record is off or the
// event cannot be described: the event is then stored as before, with no owed row.
func (q *PersistenceQueue) owedCardSnapshot(ev *Event) []byte {
	if q.cardRecoveryConfig() == nil {
		return nil
	}
	raw, err := CardSnapshot(ev)
	if err != nil {
		return nil
	}
	return raw
}

// settleOwedCard closes the owed row of an event whose publish hook has returned without anyone
// keeping its card. A failure leaves the row: the next look hands the card to the hook again,
// which decides again (and the stale window still ends it).
func (q *PersistenceQueue) settleOwedCard(ctx context.Context, ev *Event) {
	if ev == nil || ev.CardOwed == nil || ev.CardHandoff != CardNotTaken {
		return
	}
	store, ok := q.store.(OwedCardStore)
	if !ok {
		return
	}
	if err := store.SettleOwedCard(ctx, *ev.CardOwed); err != nil {
		q.mu.Lock()
		q.cardStats.Failures++
		q.mu.Unlock()
		slog.Warn("component=killfeed", "msg", "owed card row could not be closed; it is looked at again", "server_id", q.serverID, "kind", ev.CardOwed.Kind, "err", err.Error())
	}
}

// RecoverOwedCards looks once at this server's owed cards and hands every one that is due to
// its publish hook. It is called by Run on the queue's own goroutine (at the start and on the
// tick), between events, so an event this queue is working on is never looked at half-done.
// Exported for tests and diagnostics; it must not be called while Run is processing.
func (q *PersistenceQueue) RecoverOwedCards(ctx context.Context) {
	cfg := q.cardRecoveryConfig()
	if cfg == nil {
		return
	}
	store, ok := q.store.(OwedCardStore)
	if !ok {
		return
	}
	lookCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cardRecoveryBudget)
	defer cancel()
	rows, err := store.OwedCards(lookCtx, q.guildID, q.serverID, cfg.MinAge, cfg.Batch)
	q.mu.Lock()
	q.cardStats.LastAt = time.Now()
	if err != nil {
		q.cardStats.Failures++
	}
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		q.cardStats.Looks++
		q.mu.Unlock()
	}()
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			slog.Warn("component=killfeed", "msg", "owed cards could not be read", "server_id", q.serverID, "err", err.Error())
		}
		return
	}
	var tally CardRecoveryStats
	for _, row := range rows {
		if lookCtx.Err() != nil || ctx.Err() != nil {
			break // stopping, or out of time: the rest is still owed and is looked at next time
		}
		q.recoverOwedCard(lookCtx, store, cfg, row, &tally)
	}
	if len(rows) == 0 {
		return
	}
	q.mu.Lock()
	q.cardStats.Recovered += tally.Recovered
	q.cardStats.Elsewhere += tally.Elsewhere
	q.cardStats.NotMade += tally.NotMade
	q.cardStats.Expired += tally.Expired
	q.cardStats.Unreadable += tally.Unreadable
	q.cardStats.Later += tally.Later
	q.cardStats.Failures += tally.Failures
	q.mu.Unlock()
	slog.Info("component=killfeed", "msg", "owed cards looked at", "server_id", q.serverID, "rows", len(rows),
		"recovered", tally.Recovered, "recorded_elsewhere", tally.Elsewhere, "not_made", tally.NotMade,
		"expired", tally.Expired, "unreadable", tally.Unreadable, "later", tally.Later, "failures", tally.Failures)
}

func (q *PersistenceQueue) recoverOwedCard(ctx context.Context, store OwedCardStore, cfg *CardRecoveryConfig, row repository.OwedCard, tally *CardRecoveryStats) {
	closeRow := func() {
		if err := store.SettleOwedCard(ctx, row.Key); err != nil {
			tally.Failures++
			slog.Warn("component=killfeed", "msg", "owed card row could not be closed", "server_id", q.serverID, "kind", row.Key.Kind, "err", err.Error())
		}
	}
	if row.Age > cfg.Window {
		// The stale policy: not posted as if it were live. Closed and counted, never silent.
		tally.Expired++
		closeRow()
		if cfg.OnExpired != nil {
			cfg.OnExpired(row.Key.Kind)
		}
		return
	}
	ev, err := EventFromCardSnapshot(row.Card)
	if err != nil || !snapshotMatchesKind(ev, row.Key.Kind) {
		tally.Unreadable++
		closeRow()
		return
	}
	ev.GuildID, ev.ServerID, ev.SessionID = q.guildID, q.serverID, q.session
	key := row.Key
	ev.CardOwed, ev.CardOwedAt, ev.CardRecovered = &key, row.CreatedAt, true

	q.mu.Lock()
	killHook, deathHook := q.onKillPersisted, q.onDeathPersisted
	q.mu.Unlock()
	hook := deathHook
	rebuilt := true
	var rebuildErr error
	if row.Key.Kind == repository.OwedCardKill {
		hook = killHook
		if r, ok := q.postProcessor.(KillCardRebuilder); ok {
			rebuilt, rebuildErr = r.RebuildKillCard(ctx, key, ev)
		}
	} else if r, ok := q.deathProcessor.(DeathCardRebuilder); ok {
		rebuilt, rebuildErr = r.RebuildDeathCard(ctx, key, ev)
	}
	if rebuildErr != nil {
		tally.Later++ // could not be read just now: still owed
		return
	}
	if !rebuilt {
		tally.Unreadable++
		closeRow()
		return
	}
	if hook != nil {
		hook(ev)
	}
	switch ev.CardHandoff {
	case CardRecorded:
		tally.Recovered++
	case CardElsewhere:
		tally.Elsewhere++
	case CardLater, CardHeld:
		tally.Later++
	default:
		tally.NotMade++
		closeRow()
	}
}

func snapshotMatchesKind(ev *Event, kind string) bool {
	if ev == nil {
		return false
	}
	switch kind {
	case repository.OwedCardKill:
		return ev.Type == EventPlayerKill
	case repository.OwedCardDeath:
		return ev.Type == EventPlayerDeath || ev.Type == EventSuicideAction
	}
	return false
}

// cardSnapshot is what is stored with an event so that its card can be built again: the parsed
// fields of the log line that a kill or death card shows, and the times the card and the
// latency figures use. It holds no coordinates and no raw log line, and nothing computed after
// the event was stored (those are read again when the card is rebuilt).
type cardSnapshot struct {
	V                int          `json:"v"`
	Type             EventType    `json:"type"`
	Timestamp        time.Time    `json:"ts,omitempty"`
	TimestampDerived bool         `json:"tsDerived,omitempty"`
	TimeOfDay        string       `json:"tod,omitempty"`
	DetectedAt       time.Time    `json:"detectedAt,omitempty"`
	ReadAt           time.Time    `json:"readAt,omitempty"`
	LoggedAt         time.Time    `json:"loggedAt,omitempty"`
	Player           *snapshotRef `json:"player,omitempty"`
	Victim           *snapshotRef `json:"victim,omitempty"`
	Killer           *snapshotRef `json:"killer,omitempty"`
	Weapon           string       `json:"weapon,omitempty"`
	Ammo             string       `json:"ammo,omitempty"`
	Distance         *float64     `json:"distance,omitempty"`
	Damage           *float64     `json:"damage,omitempty"`
	HitZone          string       `json:"hitZone,omitempty"`
	HitZoneID        string       `json:"hitZoneId,omitempty"`
	Dead             bool         `json:"dead,omitempty"`
	Cause            DeathCause   `json:"cause,omitempty"`
	FinalHit         *FinalHit    `json:"finalHit,omitempty"`
}

type snapshotRef struct {
	Name string `json:"name,omitempty"`
	ID   string `json:"id,omitempty"`
}

const cardSnapshotVersion = 1

func snapshotRefOf(p *PlayerRef) *snapshotRef {
	if p == nil {
		return nil
	}
	return &snapshotRef{Name: p.Name, ID: p.ID}
}

func (r *snapshotRef) player() *PlayerRef {
	if r == nil {
		return nil
	}
	return &PlayerRef{Name: r.Name, ID: r.ID}
}

// CardSnapshot is the card snapshot of a kill, death or suicide event.
func CardSnapshot(ev *Event) ([]byte, error) {
	if ev == nil {
		return nil, errors.New("no event")
	}
	switch ev.Type {
	case EventPlayerKill, EventPlayerDeath, EventSuicideAction:
	default:
		return nil, errors.New("event has no card")
	}
	s := cardSnapshot{V: cardSnapshotVersion, Type: ev.Type, Timestamp: ev.Timestamp, TimestampDerived: ev.TimestampDerived, TimeOfDay: ev.TimeOfDay,
		DetectedAt: ev.DetectedAt, ReadAt: ev.ReadAt, LoggedAt: ev.LoggedAt,
		Player: snapshotRefOf(ev.Player), Victim: snapshotRefOf(ev.Victim), Killer: snapshotRefOf(ev.Killer),
		Weapon: ev.Weapon, Ammo: ev.Ammo, Distance: ev.Distance, Damage: ev.Damage, HitZone: ev.HitZone, HitZoneID: ev.HitZoneID,
		Dead: ev.Dead, Cause: ev.Cause, FinalHit: ev.FinalHit}
	return json.Marshal(s)
}

// EventFromCardSnapshot is the event a card snapshot describes. It carries what the card shows
// from the log line; the rest of the card is read when it is rebuilt.
func EventFromCardSnapshot(raw []byte) (*Event, error) {
	var s cardSnapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	if s.V != cardSnapshotVersion {
		return nil, errors.New("unknown card snapshot version")
	}
	return &Event{Type: s.Type, Timestamp: s.Timestamp, TimestampDerived: s.TimestampDerived, TimeOfDay: s.TimeOfDay,
		DetectedAt: s.DetectedAt, ReadAt: s.ReadAt, LoggedAt: s.LoggedAt,
		Player: s.Player.player(), Victim: s.Victim.player(), Killer: s.Killer.player(),
		Weapon: s.Weapon, Ammo: s.Ammo, Distance: s.Distance, Damage: s.Damage, HitZone: s.HitZone, HitZoneID: s.HitZoneID,
		Dead: s.Dead, Cause: s.Cause, FinalHit: s.FinalHit}, nil
}
