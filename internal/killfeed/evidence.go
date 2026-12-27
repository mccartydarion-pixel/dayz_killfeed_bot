package killfeed

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// caseEvidenceParserVersion names the rules that decide which ADM lines are evidence and what is
// kept of them. Raise it when caseEvidenceCandidate, caseEvidenceInput or the parsing of those
// lines changes: coverage recorded under other rules is then not mistaken for coverage under these.
const caseEvidenceParserVersion = 1

// EvidenceStore records one source-addressed ADM line. Implementations must
// persist idempotently. The poller waits for acknowledgement before advancing
// its existing checkpoint, so a database outage cannot silently skip evidence.
type EvidenceStore interface {
	RecordCaseEvidence(context.Context, repository.CaseEvidenceInput) error
}

const caseEvidenceWriteTimeout = 5 * time.Second

// SetBuildEvidenceEnabled is independent of SetEvidenceStore. A new event
// family cannot silently expand an existing production collector allowlist.
func (e *Engine) SetBuildEvidenceEnabled(enabled bool) {
	if e != nil {
		e.buildEvidenceEnabled = enabled
	}
}

// SetEvidenceStore is opt-in. Production enables it explicitly only when its
// migration has run. No extra Nitrado polling or Discord publish path exists.
func (e *Engine) SetEvidenceStore(store EvidenceStore) {
	if e != nil {
		e.evidenceStore = store
	}
}

// EvidenceSink takes the evidence of one read part of a log without blocking (EvidenceQueue).
type EvidenceSink interface {
	HandOff(repository.CaseEvidenceBatch)
}

// SetEvidenceSink collects evidence in memory and hands it over once per download instead of
// writing each line before the next one is handled. It replaces the store set by SetEvidenceStore.
func (e *Engine) SetEvidenceSink(sink EvidenceSink) {
	if e != nil {
		e.evidenceSink = sink
	}
}

// evidencePart is the evidence of the download being processed.
type evidencePart struct {
	batch repository.CaseEvidenceBatch
	// lineStart and lineEnd are the bytes of the line being processed.
	lineStart, lineEnd int64
}

// beginEvidencePart starts collecting at offset from of a downloaded log. Every caller of
// processLineAt calls it before its first line.
func (e *Engine) beginEvidencePart(path string, from int64) {
	e.evidencePart = nil
	if e.evidenceSink == nil || e.guildID <= 0 || e.serverID <= 0 || path == "" || from < 0 {
		return
	}
	e.evidencePart = &evidencePart{lineStart: from, lineEnd: from, batch: repository.CaseEvidenceBatch{
		GuildID: e.guildID, ServerID: e.serverID, SourceID: canonicalADMID(path), FromOffset: from,
		BuildLines: e.buildEvidenceEnabled, ParserVersion: caseEvidenceParserVersion, ReadAt: e.batchReadAt}}
}

func (e *Engine) noteEvidenceLine(endOffset int64) {
	if p := e.evidencePart; p != nil {
		p.lineStart, p.lineEnd = p.lineEnd, endOffset
	}
}

// handOffEvidence hands over what was collected up to offset, the position the checkpoint is about
// to be saved at. It runs BEFORE the save: a crash between the two reads the lines again (replays
// are confirmed, not duplicated), and never skips them.
func (e *Engine) handOffEvidence(path string, offset int64) {
	p := e.evidencePart
	e.evidencePart = nil
	if p == nil || canonicalADMID(path) != p.batch.SourceID || offset <= p.batch.FromOffset || offset > p.lineEnd {
		return
	}
	// A line whose kill could not be stored is read again: its evidence goes with that read.
	n := len(p.batch.Items)
	for n > 0 && p.batch.Items[n-1].Input.SourceEndOffset > offset {
		n--
	}
	p.batch.Items, p.batch.ToOffset = p.batch.Items[:n], offset
	e.evidenceSink.HandOff(p.batch)
}

func casePerson(ref *PlayerRef) repository.CaseEvidencePerson {
	if ref == nil {
		return repository.CaseEvidencePerson{}
	}
	out := repository.CaseEvidencePerson{DayZID: ref.ID, Name: ref.Name}
	if ref.Position != nil {
		x, z, y := ref.Position.MapX(), ref.Position.MapZ(), ref.Position.Altitude()
		out.X, out.Z, out.Altitude = &x, &z, &y
	}
	return out
}

func caseBoundary(ev *Event) string {
	if ev == nil {
		return ""
	}
	switch ev.Type {
	case EventPlayerConnect:
		return "CONNECT"
	case EventPlayerDisconnect:
		return "DISCONNECT"
	case EventPlayerRespawn:
		return "RESPAWN"
	case EventPlayerDeath, EventPlayerKill:
		return "DEATH"
	case EventSuicideAction:
		return "SUICIDE"
	default:
		return ""
	}
}

func caseEvidenceCandidate(t EventType) bool {
	switch t {
	case EventPlayerConnect, EventPlayerDisconnect, EventPlayerRespawn,
		EventPlayerDeath, EventPlayerKill, EventPlayerHit, EventPlayerUnconscious,
		EventPlayerConscious, EventSuicideAction, EventBuildAction:
		return true
	default:
		return false
	}
}

func caseEvidenceInput(ev *Event, guildID, serverID int64, sourcePath string, endOffset int64) repository.CaseEvidenceInput {
	sum := sha256.Sum256([]byte(ev.Raw))
	actor := ev.Attacker
	if actor == nil {
		actor = ev.Killer
	}
	out := repository.CaseEvidenceInput{
		GuildID: guildID, ServerID: serverID, SourceID: canonicalADMID(sourcePath),
		SourceEndOffset: endOffset, LineSHA256: hex.EncodeToString(sum[:]),
		EventType: string(ev.Type), ADMClock: ev.TimeOfDay,
		Subject: casePerson(ev.Player), Actor: casePerson(actor), Target: casePerson(ev.Victim),
		Weapon: ev.Weapon, Ammo: ev.Ammo, HitZone: ev.HitZone, HitZoneID: ev.HitZoneID,
		Damage: ev.Damage, HP: ev.HP, DistanceMeters: ev.Distance, BoundaryKind: caseBoundary(ev),
	}
	if ev.Type == EventBuildAction && ev.Build != nil {
		out.Build = &repository.CaseBuildEvidence{Action: ev.Build.Action, Object: ev.Build.Object, Target: ev.Build.Target, Tool: ev.Build.Tool}
	}
	return out
}

// observeEvidence runs BEFORE legacy semantic dedupe. Two physically distinct
// hits can have identical second/damage/zone/weapon: different byte offsets
// preserve both in evidence while the existing hitfeed behavior stays as-is.
func (e *Engine) observeEvidence(ev *Event, sourcePath string, endOffset int64) error {
	if e == nil || (e.evidenceStore == nil && e.evidenceSink == nil) || ev == nil || !caseEvidenceCandidate(ev.Type) {
		return nil
	}
	if ev.Type == EventBuildAction && !e.buildEvidenceEnabled {
		return nil
	}
	if e.guildID <= 0 || e.serverID <= 0 || sourcePath == "" || endOffset < 0 {
		return errors.New("C.A.S.E. evidence missing scoped source address")
	}
	if e.evidenceSink != nil {
		if p := e.evidencePart; p != nil && p.batch.SourceID == canonicalADMID(sourcePath) && p.lineEnd == endOffset {
			p.batch.Items = append(p.batch.Items, repository.CaseEvidenceBatchItem{LineStart: p.lineStart,
				Input: caseEvidenceInput(ev, e.guildID, e.serverID, sourcePath, endOffset)})
		}
		return nil // never holds the line: a line outside a part is simply not covered
	}
	ctx, cancel := context.WithTimeout(context.Background(), caseEvidenceWriteTimeout)
	defer cancel()
	return e.evidenceStore.RecordCaseEvidence(ctx, caseEvidenceInput(ev, e.guildID, e.serverID, sourcePath, endOffset))
}
