package killfeed

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// caseEvidenceParserVersion names the rules that decide which ADM lines are evidence and what is
// kept of them. Raise it when caseEvidenceCandidate, caseEvidenceInput or the parsing of those
// lines changes: coverage recorded under other rules is then not mistaken for coverage under these.
const caseEvidenceParserVersion = 1

// SetBuildEvidenceEnabled is independent of SetEvidenceSink. A new event
// family cannot silently expand an existing production collector allowlist.
func (e *Engine) SetBuildEvidenceEnabled(enabled bool) {
	if e != nil {
		e.buildEvidenceEnabled = enabled
	}
}

// EvidenceSink takes the evidence of one read part of a log without blocking (EvidenceQueue).
type EvidenceSink interface {
	HandOff(repository.CaseEvidenceBatch)
}

// SetEvidenceSink turns evidence collection on. Evidence is collected in memory and handed over once
// per download, so the killfeed never waits for it. Opt-in per server; it adds no Nitrado polling
// and no Discord publishing.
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
//
// It cannot fail and never holds the line: a line outside a part is simply not covered.
func (e *Engine) observeEvidence(ev *Event, sourcePath string, endOffset int64) {
	p := e.evidencePart
	if p == nil || ev == nil || !caseEvidenceCandidate(ev.Type) || (ev.Type == EventBuildAction && !e.buildEvidenceEnabled) ||
		p.lineEnd != endOffset || p.batch.SourceID != canonicalADMID(sourcePath) {
		return
	}
	p.batch.Items = append(p.batch.Items, repository.CaseEvidenceBatchItem{LineStart: p.lineStart,
		Input: caseEvidenceInput(ev, e.guildID, e.serverID, sourcePath, endOffset)})
}
