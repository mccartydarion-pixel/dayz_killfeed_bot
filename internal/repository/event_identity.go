package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Event identity, key version 2 (migration 0147, kills.event_key_v2 / deaths.event_key_v2).
//
// The fingerprint (key version 1, killfeed.fingerprint) is made of what an ADM line says: type,
// clock time of day, players, weapon, distance. It has no server and no day in it, and it is
// unique per guild, so the same details on a second server of the guild, or at the same clock
// second in another boot of the same server, used to be answered as a duplicate and were lost.
//
// Version 2 adds where the line was read: the game server and the ADM boot file.
//
//	key = SHA-256("v2|<game server id>|<ADM file name>|<fingerprint>")
//
// The ADM file name is the boot's own name (DayZServer_PS4_x64_2026-10-14_20-57-59.ADM carries
// the boot's date and time), without its directory, so the same file under either Nitrado mount
// is the same boot. Nothing derived while reading takes part - no byte offset, no derived date,
// no UTC offset - so the same line read again by any process, after any restart, gets the same
// key. (The line's own date cannot be used: it is counted from midnight rollovers seen since the
// file's start, which a process that resumes in the middle of a file has not seen.)
//
// How a row is stored and how a duplicate is decided (InsertKillIdentified, InsertDeathIdentified):
//
//  1. The row is inserted with event_fingerprint = fingerprint, exactly as before, and with
//     event_key_v2 = key. The unique constraint (guild_id, event_fingerprint) is unchanged and
//     still answers the common case, for this binary and for any earlier one.
//  2. Only when the fingerprint is taken: the row that holds it is read. It is THIS event when its
//     key equals ours; or, for a row without a key (stored before version 2, or by an earlier
//     binary still running), when nothing shows otherwise - see storedEventIsAnother. Then the
//     answer is ErrDuplicate, as before.
//  3. Otherwise it is another event with the same details. The row is inserted with
//     event_fingerprint = "v2:" + key (IdentityFingerprint); the same unique constraint makes
//     that exactly-once too. The victim's death follows as "pvp:" + that fingerprint.
//
// An earlier binary reading the same line again computes the fingerprint only, finds it taken (by
// the first event of step 1) and answers duplicate: it can lose the second event, as it always
// did, but it can never store, post or reward anything twice. That is what makes a code rollback
// safe without undoing the migration.

// Occurrence (PH06, migration "event occurrence"; killfeed/occurrence.go has the reasoning).
//
// Server and boot do not tell apart two events with the same details at the same clock second on
// two days of ONE boot. What can is the line's clock epoch within its file: how often the file's
// clock went back by more than an hour before the line. A reader that followed the file without
// a gap knows it, every such reader knows the same number, and it is stored beside the event
// (kills.occurrence_epoch / deaths.occurrence_epoch; NULL = the writer did not know it).
//
//  4. When the row that holds this event's identity (step 2: its fingerprint, or step 3: "v2:" +
//     its key) has the same key, both epochs are known and they differ, it is another occurrence
//     of the same identity. With EventOccurrence.Enforce the row is inserted with
//     event_fingerprint = "v2:" + OccurrenceKey; the same unique constraint makes that
//     exactly-once. Without it the answer stays ErrDuplicate and the case is counted
//     (OutcomeOccurrenceObserved): what enforcement would store, before it is switched on.
//
// A row or a reader without an epoch decides nothing: the answer is the one of steps 1 to 3.
// An earlier binary reading any of these lines again finds the fingerprint (or "v2:" + key)
// taken by a row with its own key and answers duplicate, so it can lose the later occurrence, as
// it always did, and can never store one twice.

// EventOccurrence is where in its ADM file an event's line stands, as far as the reader knows.
type EventOccurrence struct {
	// Epoch is the line's clock epoch within its file; meaningful only when Known.
	Epoch int
	// Known is false when the reader did not follow the file from its first byte (or from a
	// checkpoint that carried the state): nothing is assumed then.
	Known bool
	// Enforce makes a differing known epoch another event. False: observe and count only.
	Enforce bool
}

// epochArg is the stored occurrence_epoch: NULL when unknown.
func (o EventOccurrence) epochArg() any {
	if !o.Known {
		return nil
	}
	return o.Epoch
}

// OccurrenceKey is the key of the occurrence of identityKey in clock epoch epoch.
func OccurrenceKey(identityKey string, epoch int) string {
	if identityKey == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("v2o|" + identityKey + "|" + strconv.Itoa(epoch)))
	return hex.EncodeToString(sum[:])
}

// What a refused insert turned out to be. The counts are per process, carry no player, guild or
// server, and are read with EventIdentityOutcomes.
const (
	// OutcomeReplay: the stored row is this very record (same key, same byte offset).
	OutcomeReplay = "replay_same_record"
	// OutcomeRepeatRecord: the same identity at ANOTHER byte offset of the same boot, with no
	// epoch difference shown: a line the game wrote twice, or a second event the log cannot
	// tell from one. Kept as one event. This is the bounded ambiguity of PH06.
	OutcomeRepeatRecord = "repeat_record_same_identity"
	// OutcomeUnsourcedRow: the stored row carries no key and nothing shows it to be another
	// event (a row from before sources were recorded, or of an earlier binary).
	OutcomeUnsourcedRow = "stored_row_without_origin"
	// OutcomeOccurrenceObserved: same key, both epochs known and different, not enforced.
	OutcomeOccurrenceObserved = "occurrence_observed_not_enforced"
	// OutcomeOccurrenceStored: same key, both epochs known and different, enforced and stored.
	OutcomeOccurrenceStored = "occurrence_stored"
	// OutcomeOccurrenceUnknown: same key, another byte offset, and at least one side has no
	// epoch (a reader that resumed without the state, or a row of an earlier binary).
	OutcomeOccurrenceUnknown = "repeat_record_epoch_unknown"
)

var identityOutcomeNames = []string{OutcomeReplay, OutcomeRepeatRecord, OutcomeUnsourcedRow, OutcomeOccurrenceObserved, OutcomeOccurrenceStored, OutcomeOccurrenceUnknown}

var (
	identityOutcomeCounts [6]atomic.Int64
	identityOutcomeLogged atomic.Int64
)

// identityOutcomeLogLimit bounds the per-process log lines for the outcomes worth a line (all
// but a plain replay). The counters are not bounded by it.
const identityOutcomeLogLimit = 200

// NoteEventIdentityOutcome counts an outcome decided outside this package: the engine's 90 s
// window answers most repeats before the database is asked (killfeed.Engine.noteMemoryDuplicate).
func NoteEventIdentityOutcome(outcome, table string, serverID int64) {
	noteIdentityOutcome(outcome, table, serverID)
}

func noteIdentityOutcome(outcome, table string, serverID int64) {
	for i, name := range identityOutcomeNames {
		if name == outcome {
			identityOutcomeCounts[i].Add(1)
		}
	}
	if outcome == OutcomeReplay {
		return
	}
	if identityOutcomeLogged.Add(1) <= identityOutcomeLogLimit {
		slog.Info("component=event_identity", "event", "identity_outcome", "outcome", outcome, "table", table, "server_id", serverID)
	}
}

// EventIdentityOutcomes is how often each outcome was seen by this process since it started.
func EventIdentityOutcomes() map[string]int64 {
	out := make(map[string]int64, len(identityOutcomeNames))
	for i, name := range identityOutcomeNames {
		out[name] = identityOutcomeCounts[i].Load()
	}
	return out
}

// IdentityFingerprintPrefix marks an event_fingerprint that is a version-2 key: the row of an
// event whose version-1 fingerprint was already held by another event.
const IdentityFingerprintPrefix = "v2:"

// IdentityFingerprint is the event_fingerprint of a row stored under its version-2 key.
func IdentityFingerprint(identityKey string) string {
	return IdentityFingerprintPrefix + identityKey
}

// ADMBoot names the game-server boot an ADM source file belongs to: the file's own name, without
// its directory or mount.
func ADMBoot(sourceFile string) string {
	if i := strings.LastIndexAny(sourceFile, `/\`); i >= 0 {
		return sourceFile[i+1:]
	}
	return sourceFile
}

// EventIdentityKey is the version-2 key of the event with this fingerprint, read on this game
// server from this ADM file. It is "" when the server or the file is unknown: such an event has
// no version-2 identity and is decided by its fingerprint alone.
func EventIdentityKey(serverID int64, sourceFile, fingerprint string) string {
	boot := ADMBoot(sourceFile)
	if serverID <= 0 || boot == "" || fingerprint == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("v2|" + strconv.FormatInt(serverID, 10) + "|" + boot + "|" + fingerprint))
	return hex.EncodeToString(sum[:])
}

// storedEvent is what the row holding a fingerprint says about where its event was read. It is
// read only after the insert under that fingerprint was refused, so the row exists and is
// committed.
type storedEvent struct {
	server *int64
	file   *string
	key    *string
	offset *int64
	epoch  *int
}

func readStoredEvent(ctx context.Context, pool *pgxpool.Pool, table string, guildID int64, fingerprint string) (storedEvent, error) {
	var row storedEvent
	err := pool.QueryRow(ctx, `SELECT server_id, source_file, event_key_v2, source_offset, occurrence_epoch FROM `+table+` WHERE guild_id=$1 AND event_fingerprint=$2`,
		guildID, fingerprint).Scan(&row.server, &row.file, &row.key, &row.offset, &row.epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		// The row was removed between the refused insert and this read. Not an answer: the
		// caller fails this event and reads the line again on its next cycle.
		return row, errors.New("the row holding the event fingerprint is gone")
	}
	if err != nil {
		return row, fmt.Errorf("read the row holding the event fingerprint: %w", err)
	}
	return row, nil
}

func (row storedEvent) hasKey() bool { return row.key != nil && *row.key != "" }

// isAnother reports whether the row records a different server's or boot's event from the one
// being inserted.
//
// A row with a key is another event exactly when its key differs. A row without a key is another
// event only when it can be shown: it was read on a different game server, or from a different
// ADM boot file. A row that says neither (stored before sources were recorded) is taken to be the
// same event - the answer every binary gave before, and the one that can never reward twice.
func (row storedEvent) isAnother(identityKey string, serverID int64, sourceFile string) bool {
	if row.hasKey() {
		return *row.key != identityKey
	}
	if row.server != nil && serverID > 0 && *row.server != serverID {
		return true
	}
	if row.file != nil && *row.file != "" && sourceFile != "" && ADMBoot(*row.file) != ADMBoot(sourceFile) {
		return true
	}
	return false
}

// identifiedEvent is the part of a kill or death record that decides its identity.
type identifiedEvent struct {
	table       string
	guildID     int64
	serverID    int64
	fingerprint string
	identityKey string
	sourceFile  string
	sourceOff   int64
	occurrence  EventOccurrence
}

// sameIdentityOutcome names a duplicate whose stored row is not another server's or boot's
// event, and says whether it is a proven other occurrence (both epochs known and different,
// under one and the same key).
func (ev identifiedEvent) sameIdentityOutcome(row storedEvent) (outcome string, otherOccurrence bool) {
	if !row.hasKey() {
		return OutcomeUnsourcedRow, false
	}
	if *row.key == ev.identityKey && row.epoch != nil && ev.occurrence.Known && *row.epoch != ev.occurrence.Epoch {
		return OutcomeOccurrenceObserved, true
	}
	if row.offset == nil || ev.sourceFile == "" || *row.offset == ev.sourceOff {
		return OutcomeReplay, false
	}
	if row.epoch == nil || !ev.occurrence.Known {
		return OutcomeOccurrenceUnknown, false
	}
	return OutcomeRepeatRecord, false
}

// insertIdentified is the whole rule of this file for one event. insert stores the row under the
// fingerprint it is given and answers ErrDuplicate when (guild_id, that fingerprint) is taken.
// It returns the fingerprint the row was stored under.
func insertIdentified(ctx context.Context, pool *pgxpool.Pool, ev identifiedEvent, insert func(fingerprint string) error) (string, error) {
	err := insert(ev.fingerprint)
	if !errors.Is(err, ErrDuplicate) || ev.identityKey == "" {
		return ev.fingerprint, err
	}
	row, err := readStoredEvent(ctx, pool, ev.table, ev.guildID, ev.fingerprint)
	if err != nil {
		return "", err
	}
	if row.isAnother(ev.identityKey, ev.serverID, ev.sourceFile) {
		// Another server's or boot's event holds the fingerprint: this one lives under its key.
		stored := IdentityFingerprint(ev.identityKey)
		err = insert(stored)
		if !errors.Is(err, ErrDuplicate) {
			return stored, err
		}
		if row, err = readStoredEvent(ctx, pool, ev.table, ev.guildID, stored); err != nil {
			return "", err
		}
	}
	// row holds this event's own identity (or, without a key, cannot be shown to hold another).
	outcome, otherOccurrence := ev.sameIdentityOutcome(row)
	if !otherOccurrence || !ev.occurrence.Enforce {
		noteIdentityOutcome(outcome, ev.table, ev.serverID)
		return "", ErrDuplicate
	}
	stored := IdentityFingerprint(OccurrenceKey(ev.identityKey, ev.occurrence.Epoch))
	err = insert(stored)
	if errors.Is(err, ErrDuplicate) {
		// This occurrence is stored already. Its row says whether this is the same record.
		outcome = OutcomeReplay
		if row, readErr := readStoredEvent(ctx, pool, ev.table, ev.guildID, stored); readErr == nil &&
			row.offset != nil && ev.sourceFile != "" && *row.offset != ev.sourceOff {
			outcome = OutcomeRepeatRecord
		}
		noteIdentityOutcome(outcome, ev.table, ev.serverID)
		return "", ErrDuplicate
	}
	if err == nil {
		noteIdentityOutcome(OutcomeOccurrenceStored, ev.table, ev.serverID)
	}
	return stored, err
}
