package killfeed

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Deduplicator drops logically-duplicate events using a bounded TTL cache keyed
// by a stable fingerprint. It protects against replayed bytes, rotation overlap,
// duplicate explicit kills, and reprocessing after transient read failures.
type Deduplicator struct {
	mu      sync.Mutex
	seen    map[string]seenRecord
	ttl     time.Duration
	maxKeys int
}

// NewDeduplicator creates a dedupe cache with the given TTL and key bound.
func NewDeduplicator(ttl time.Duration, maxKeys int) *Deduplicator {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	if maxKeys <= 0 {
		maxKeys = 4096
	}
	return &Deduplicator{seen: make(map[string]seenRecord), ttl: ttl, maxKeys: maxKeys}
}

// seenRecord is when a key was last recorded and, for an event read from a file, which record
// recorded it: its byte offset and its clock epoch (occurrence.go). The record only describes a
// duplicate (Deduplicator.Match); it never decides one.
type seenRecord struct {
	at         time.Time
	sourced    bool
	offset     int64
	epoch      int
	epochKnown bool
}

func seenRecordOf(ev *Event, at time.Time) seenRecord {
	return seenRecord{at: at, sourced: ev.SourceFile != "", offset: ev.SourceOffset, epoch: ev.OccurrenceEpoch, epochKnown: ev.OccurrenceKnown}
}

// Match is Contains with the record that makes ev a duplicate.
func (d *Deduplicator) Match(ev *Event) (seenRecord, bool) {
	if d == nil || ev == nil {
		return seenRecord{}, false
	}
	look, _ := memoryKeys(ev)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pruneLocked(time.Now())
	for _, key := range look {
		if rec, exists := d.seen[key]; exists {
			return rec, true
		}
	}
	return seenRecord{}, false
}

// IsDuplicate reports whether the event was already seen within the TTL.
// The first occurrence returns false and records the event.
func (d *Deduplicator) IsDuplicate(ev *Event) bool {
	if d == nil || ev == nil {
		return false
	}
	look, keep := memoryKeys(ev)

	d.mu.Lock()
	defer d.mu.Unlock()

	d.pruneLocked(time.Now())
	for _, key := range look {
		if _, exists := d.seen[key]; exists {
			return true
		}
	}
	rec := seenRecordOf(ev, time.Now())
	for _, key := range keep {
		d.seen[key] = rec
	}
	return false
}

func (d *Deduplicator) Contains(ev *Event) bool {
	if d == nil || ev == nil {
		return false
	}
	look, _ := memoryKeys(ev)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pruneLocked(time.Now())
	for _, key := range look {
		if _, exists := d.seen[key]; exists {
			return true
		}
	}
	return false
}

func (d *Deduplicator) Remember(ev *Event) {
	if d == nil || ev == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pruneLocked(time.Now())
	_, keep := memoryKeys(ev)
	rec := seenRecordOf(ev, time.Now())
	for _, key := range keep {
		d.seen[key] = rec
	}
}

// memoryKeys are the in-memory dedupe keys of an event: look is what makes it a duplicate when
// already seen, keep is what seeing it records.
//
// Every event but the stored ones (kills, deaths, suicide emotes) has one key, its fingerprint.
// A stored event read from an ADM file is keyed by the fingerprint plus the file's boot, like
// its stored identity (eventIdentityKey): one engine reads one game server, and the same details
// in another boot of it are another event, which the 90 s window must not swallow when both
// boots are read in one go (the game server restarted while the bot was catching up). The same
// line read again comes from the same file and still matches. A stored event without a source
// file (tests, callers without a physical source) cannot be told from any other with its
// fingerprint, so it matches, and is matched by, every one of them: the rule before boots.
func memoryKeys(ev *Event) (look, keep []string) {
	key := fingerprint(ev)
	switch ev.Type {
	case EventPlayerKill, EventPlayerDeath, EventSuicideAction:
	default:
		return []string{key}, []string{key}
	}
	anyBoot := key + "|any"
	if boot := repository.ADMBoot(ev.SourceFile); boot != "" {
		own := key + "|boot:" + boot
		if ev.OccurrenceKnown && ev.OccurrenceEnforced {
			// Occurrence identity is enforced (occurrence.go): the same details in another
			// clock epoch of the boot are another event, which the window must not swallow
			// when both days are read in one go. An event of the boot seen WITHOUT an epoch
			// recorded only the boot key, so it is not matched here and the stored identity
			// decides; this event records the boot key too, so a later read of the same line
			// without an epoch still matches it.
			occurrence := own + "|epoch:" + strconv.Itoa(ev.OccurrenceEpoch)
			return []string{occurrence, key}, []string{occurrence, own, anyBoot}
		}
		return []string{own, key}, []string{own, anyBoot}
	}
	return []string{key, anyBoot}, []string{key, anyBoot}
}

// eventIdentityKey is the stored version-2 identity of a kill or death (repository
// event_identity.go): the fingerprint, the game server and the ADM boot file. "" when the server
// or the source file is unknown (tests and callers without a physical source).
func eventIdentityKey(ev *Event, serverID int64) string {
	return repository.EventIdentityKey(serverID, ev.SourceFile, fingerprint(ev))
}

// pruneLocked removes expired entries and evicts oldest if over capacity.
func (d *Deduplicator) pruneLocked(now time.Time) {
	for k, rec := range d.seen {
		if now.Sub(rec.at) > d.ttl {
			delete(d.seen, k)
		}
	}
	if len(d.seen) <= d.maxKeys {
		return
	}
	// Evict arbitrary excess keys; bounded to keep memory flat.
	excess := len(d.seen) - d.maxKeys
	for k := range d.seen {
		if excess <= 0 {
			break
		}
		delete(d.seen, k)
		excess--
	}
}

// fingerprint builds a stable identity for an event from its durable fields: what the line says.
// It is key version 1 and is frozen: every stored kill and death carries it in event_fingerprint,
// and both this binary and earlier ones recognise a stored event by it. Where the line was read
// (server, ADM boot) is key version 2, eventIdentityKey, kept beside it.
func fingerprint(ev *Event) string {
	var victimID, killerID, attackerID string
	if ev.Victim != nil {
		victimID = ev.Victim.ID
	}
	if ev.Killer != nil {
		killerID = ev.Killer.ID
	}
	if ev.Attacker != nil {
		attackerID = ev.Attacker.ID
	}
	dist := ""
	if ev.Distance != nil {
		dist = fmt.Sprintf("%.4f", *ev.Distance)
	}
	// The date part is the session date only when a full date was read from the line itself. A
	// Timestamp the engine derived from the clock (Event.TimestampDerived, event_time.go) is left
	// out: every ADM line was fingerprinted with a zero Timestamp before the derivation existed,
	// and the durable kill/death fingerprints must keep matching so a deploy never re-posts history.
	date := ev.Timestamp
	if ev.TimestampDerived {
		date = time.Time{}
	}
	parts := []string{
		string(ev.Type),
		ev.TimeOfDay,
		date.UTC().Format("2006-01-02"), // session date when known
		victimID,
		killerID,
		attackerID,
		ev.Weapon,
		dist,
	}
	if ev.Player != nil {
		// Presence events (connect/disconnect/death/...) identify their subject
		// only through ev.Player. Without it two DIFFERENT players connecting in
		// the same second (a server-restart burst) shared a fingerprint, so the
		// second was dropped as a "duplicate" - never persisted, never tracked.
		// A genuine replay is the same player and still matches.
		parts = append(parts, "player:"+playerKey(ev.Player))
	}
	if ev.Type == EventPlayerHit {
		// A hit line carries no unique id, and an automatic weapon fired at a
		// stationary target repeats time/weapon/distance within a second. The
		// hit zone and damage tell such distinct hits apart, so they must not
		// collapse into one; a genuine replay still matches on all of them.
		zone, dmg := ev.HitZone+"("+ev.HitZoneID+")", ""
		if ev.Damage != nil {
			dmg = fmt.Sprintf("%.4f", *ev.Damage)
		}
		parts = append(parts, zone, dmg)
	}
	if ev.Build != nil {
		// Two different parts built by one player in the same second are two
		// actions; a replayed line still matches.
		parts = append(parts, ev.Build.Action, ev.Build.Object, ev.Build.Target, ev.Build.Tool)
	}
	sum := sha1.Sum([]byte(joinParts(parts)))
	return hex.EncodeToString(sum[:])
}

// joinParts builds one fingerprint's "|"-separated source string. Uses
// strings.Join rather than repeated += (Champion Performance Phase 1,
// section 20): the += form reallocates and copies the growing string on
// every part, which is wasted work on the hot per-event fingerprint path -
// strings.Join pre-sizes a single allocation instead.
func joinParts(parts []string) string {
	return strings.Join(parts, "|")
}
