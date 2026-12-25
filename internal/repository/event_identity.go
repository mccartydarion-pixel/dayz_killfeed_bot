package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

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

// storedEventIsAnother reports whether the row of table that holds (guildID, fingerprint) records
// a different event from the one being inserted. It is asked only after the insert under that
// fingerprint was refused, so the row exists and is committed.
//
// A row with a key is another event exactly when its key differs. A row without a key is another
// event only when it can be shown: it was read on a different game server, or from a different
// ADM boot file. A row that says neither (stored before sources were recorded) is taken to be the
// same event - the answer every binary gave before, and the one that can never reward twice.
func storedEventIsAnother(ctx context.Context, pool *pgxpool.Pool, table string, guildID int64, fingerprint, identityKey string, serverID int64, sourceFile string) (bool, error) {
	var storedServer *int64
	var storedFile, storedKey *string
	err := pool.QueryRow(ctx, `SELECT server_id, source_file, event_key_v2 FROM `+table+` WHERE guild_id=$1 AND event_fingerprint=$2`,
		guildID, fingerprint).Scan(&storedServer, &storedFile, &storedKey)
	if errors.Is(err, pgx.ErrNoRows) {
		// The row was removed between the refused insert and this read. Not an answer: the
		// caller fails this event and reads the line again on its next cycle.
		return false, errors.New("the row holding the event fingerprint is gone")
	}
	if err != nil {
		return false, fmt.Errorf("read the row holding the event fingerprint: %w", err)
	}
	if storedKey != nil && *storedKey != "" {
		return *storedKey != identityKey, nil
	}
	if storedServer != nil && serverID > 0 && *storedServer != serverID {
		return true, nil
	}
	if storedFile != nil && *storedFile != "" && sourceFile != "" && ADMBoot(*storedFile) != ADMBoot(sourceFile) {
		return true, nil
	}
	return false, nil
}
