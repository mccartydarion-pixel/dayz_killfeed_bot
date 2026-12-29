package killfeed

import (
	"time"

	"github.com/yourname/dayz-killfeed/internal/deathstats"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// EventType describes the normalized event kind.
type EventType string

const (
	EventPlayerConnecting  EventType = "PLAYER_CONNECTING"
	EventPlayerConnect     EventType = "PLAYER_CONNECT"
	EventPlayerDisconnect  EventType = "PLAYER_DISCONNECT"
	EventPlayerHit         EventType = "PLAYER_HIT"
	EventPlayerKill        EventType = "PLAYER_KILL"
	EventPlayerDeath       EventType = "PLAYER_DEATH"
	EventSuicideAction     EventType = "SUICIDE_ACTION"
	EventPlayerUnconscious EventType = "PLAYER_UNCONSCIOUS"
	EventPlayerConscious   EventType = "PLAYER_CONSCIOUS"
	EventPlayerRespawn     EventType = "PLAYER_RESPAWN"
	// EventBuildAction is a base-building/placement line, written to the ADM
	// only when the server enables adminLogPlacement / adminLogBuildActions.
	EventBuildAction EventType = "BUILD_ACTION"
)

// BuildAction is what a build/placement ADM line says - only the parts the
// line actually contains. Object is always set; Target and Tool only for
// built/dismantled lines that name them.
type BuildAction struct {
	Action string // "Placed", "Built" or "Dismantled"
	Object string // the placed item or the built/dismantled part
	Target string // the structure a part was built on / dismantled from
	Tool   string
}

// DeathCause is a non-player cause of death that the ADM parser PROVED from the
// log line itself. The empty value means "not proven" and is the default: a
// cause is never inferred from a weapon string, a name or the surrounding lines.
//
// Only DeathCauseSuicide is populated today (the "performed EmoteSuicide" line).
// The ADM sample lines this project has contain no infected, animal or
// environment source at all - the parser does not even read "killed by
// <non-player>" lines - so DeathCauseInfected/Animal/Environment are never set
// yet. They exist so that a parser extension backed by real log evidence can set
// them without touching the classification or the feed. Fall, drowning,
// bleeding, starvation, cold, fire, explosion and gas are deliberately absent:
// nothing here can tell them apart.
type DeathCause string

const (
	DeathCauseSuicide     DeathCause = "SUICIDE"
	DeathCauseInfected    DeathCause = "INFECTED"
	DeathCauseAnimal      DeathCause = "ANIMAL"
	DeathCauseEnvironment DeathCause = "ENVIRONMENT"
)

// Position is a 3D coordinate from the ADM log, stored in the order ADM prints it: X, Y, Z are
// the first, second and third values of "pos=<a, b, c>". Z can be negative.
//
// ADM does NOT print the engine vector in engine order. DayZ's PluginAdminLog.GetPlayerPrefix
// (scripts/4_world/plugins/pluginbase/pluginadminlog.c) builds the string from
// { m_Position[0], m_Position[2], m_Position[1] } - engine x (east), engine z (north), engine y
// (altitude). So the second ADM value is the map's north coordinate and the third is altitude.
// Anything keyed on map coordinates (location history, heatmaps, zone distance) must use
// MapX/MapZ/Altitude rather than reading the fields directly.
type Position struct {
	X float64
	Y float64
	Z float64
}

// MapX is the horizontal east/west map coordinate (engine x, first ADM value).
func (p Position) MapX() float64 { return p.X }

// MapZ is the horizontal north/south map coordinate (engine z, second ADM value).
func (p Position) MapZ() float64 { return p.Y }

// Altitude is the height above sea level (engine y, third ADM value).
func (p Position) Altitude() float64 { return p.Z }

// PlayerRef is normalized player information. ID is the stable ADM identity and
// is never shown in Discord. Position is optional.
type PlayerRef struct {
	Name     string
	ID       string
	Position *Position
}

// Event is the normalized DayZ killfeed event model. Fields are pointers or
// zero-omitted so events never carry fabricated values.
type Event struct {
	GuildID   int64
	ServerID  int64
	SessionID string
	Type      EventType
	// Timestamp is when the event happened, in UTC. For an ADM line it is derived by the engine
	// (event_time.go): the file's boot date plus the line's clock, converted with the server's UTC
	// offset. Zero when that cannot be done - never guessed.
	Timestamp time.Time
	// TimestampDerived marks a Timestamp the engine derived from TimeOfDay (see Timestamp) rather
	// than one read from a full date on the line. The durable fingerprint (dedupe.go) ignores a
	// derived Timestamp, so a line's identity is exactly what it was before the derivation existed.
	TimestampDerived bool
	// TimeOfDay preserves the raw HH:MM:SS clock from the ADM line when a full
	// session date is not available (the date comes from the log filename).
	TimeOfDay string
	// DetectedAt is when Champion read and parsed this line (UTC wall clock).
	// It is observability only (latency measurement), never persisted as the
	// event's time: the in-game time is TimeOfDay, in the server's local zone.
	DetectedAt time.Time `json:"-"`
	// ReadAt is when Champion finished downloading the bytes that hold this line, and LoggedAt is
	// the line's own time converted to UTC with the server's learned UTC offset (zero when the
	// offset is unknown - never guessed). Both are latency measurement only (feed_latency.go):
	// never persisted, never part of a fingerprint, never used for ordering.
	ReadAt   time.Time `json:"-"`
	LoggedAt time.Time `json:"-"`

	// Player is the subject for connect/disconnect/death/suicide/unconscious/etc.
	Player *PlayerRef

	// Combat fields (hit / explicit kill).
	Victim   *PlayerRef
	Killer   *PlayerRef
	Attacker *PlayerRef

	Weapon   string
	Ammo     string
	Distance *float64

	Damage    *float64
	HP        *float64
	HitZone   string
	HitZoneID string

	Dead bool // the (DEAD) marker was present

	// Cause is the non-player cause of a death/suicide when the parser proved
	// one (see DeathCause); empty otherwise. Never inferred.
	Cause DeathCause

	// Build is set only on EventBuildAction.
	Build *BuildAction

	// PlayerListCount is the declared player count of a player-list header ("PlayerList log: N
	// players"); set only on EventPlayerListHeader.
	PlayerListCount *int
	// AdminLogStart is the server-local "YYYY-MM-DD HH:MM:SS" of an "AdminLog started" header.
	AdminLogStart string

	// Source identity of the ADM line (Live Sync phase 2): the canonical ADM file, the byte offset
	// at the end of the line and its server-local time. Set by the engine for lines read from a
	// real file; empty in tests and legacy callers. Kills and deaths persist it so heatmaps can join
	// the location row written from the same line.
	SourceFile      string
	SourceOffset    int64
	SourceLocalTime *time.Time
	// Occurrence of the line within its ADM file (occurrence.go): the clock epoch, whether this
	// reader knows it, and whether a differing epoch makes a stored event another event. Set
	// only for lines of a real file whose bytes were followed without a gap.
	OccurrenceEpoch    int
	OccurrenceKnown    bool
	OccurrenceEnforced bool
	// FinalHit is the lethal hit reliably correlated with a kill (final_hit.go); nil when the
	// evidence does not agree. Presentation only: never used for statistics or fingerprints.
	FinalHit *FinalHit

	Raw string
	// Competitive context is populated only after durable persistence and is
	// rendered into the same kill embed; it never creates another message.
	BountyTarget      bool
	BountyClaimed     bool
	BountyPoints      int64
	ActiveEventBadges []string
	WarBadge          string
	// SupporterBadge is the killer's supporter / VIP tier badge ("" = none).
	SupporterBadge string
	// RankedTag is the RP this kill earned with its bonus icons ("+250 RP ⚡💀"), "" when the
	// server does not show it or the kill earned no RP.
	RankedTag  string
	SeasonName string

	// Stat fields below are populated post-persistence (see
	// persistenceStoreAdapter.ProcessPersistedKill/ProcessPersistedDeath in
	// internal/app/persistence_store_adapter.go), same as the competitive context above - best-effort, never
	// blocking publish, and rendered into the same embed rather than a
	// separate message. Pointers distinguish "not available" from a real
	// zero value; a guild without the stats/analytics repositories wired
	// still gets a working embed, just without these sections.
	KillerStats  *CombatRecord // kills/deaths for the killer, all-time
	VictimStats  *CombatRecord // kills/deaths for the victim, all-time
	PlayerStats  *CombatRecord // kills/deaths for ev.Player, all-time (death/suicide only)
	KillerStreak *int          // killer's current kill streak after this kill
	Encounters   *HeadToHead   // killer vs. victim all-time record

	// Streak event context, copied from the durably persisted KillRecord (see
	// persistenceStoreAdapter.ProcessPersistedKill) - never recomputed from
	// current player_combat_stats, so it stays accurate even after the streak
	// has since moved on.
	KillingSpree     bool
	StreakEnded      bool
	EndedStreakCount *int

	// The card owed to this event (card_recovery.go). CardOwed is set by the persistence queue
	// once the event's row and its owed row are stored together, and names that owed row;
	// CardOwedAt is when it was stored, set only on an event rebuilt from an owed row
	// (CardRecovered). CardHandoff is the answer of whoever took the card: the publisher sets
	// it, the queue reads it after the publish hook. Never persisted, never part of a fingerprint.
	CardOwed      *repository.OwedCardKey `json:"-"`
	CardOwedAt    time.Time               `json:"-"`
	CardRecovered bool                    `json:"-"`
	CardHandoff   CardHandoff             `json:"-"`
	// Emote is the logged gesture of an EventEmote ("EmoteSalute").
	Emote string `json:"-"`
}

// DisplayTime is the time a card or variable should show for ev: the event's own time when it is
// known, otherwise when Champion read the line. Zero when neither is known, so a card built from
// such an event carries no timestamp (as before this feature) rather than a made-up "now".
func (ev *Event) DisplayTime() time.Time {
	if ev == nil {
		return time.Time{}
	}
	for _, t := range []time.Time{ev.Timestamp, ev.ReadAt, ev.DetectedAt} {
		if !t.IsZero() {
			return t.UTC()
		}
	}
	return time.Time{}
}

// DisplayTimeOrNow is DisplayTime, or now when no time is known - for relative-time variables and
// custom templates, where a zero time would render nonsense.
func (ev *Event) DisplayTimeOrNow() time.Time {
	if at := ev.DisplayTime(); !at.IsZero() {
		return at
	}
	return time.Now().UTC()
}

// CombatRecord is a lightweight kills/deaths snapshot for the stat-rich kill
// and death embeds.
type CombatRecord struct {
	Kills  int64
	Deaths int64 // every death
	// PvPDeaths are the deaths caused by another player (internal/deathstats). It is only
	// meaningful when DeathSplitKnown is set: a record built without the split (an older caller, a
	// fixture) says nothing about it, and the cards and template variables then leave it out
	// rather than report "0 PvP deaths".
	PvPDeaths       int64
	DeathSplitKnown bool
}

// PvEDeaths are the deaths not caused by another player.
func (c CombatRecord) PvEDeaths() int64 { return deathstats.PvE(c.Deaths, c.PvPDeaths) }

// PvPKD is Kills per PvP death, by the same zero rule as KD.
func (c CombatRecord) PvPKD() float64 { return deathstats.KD(c.Kills, c.PvPDeaths) }

// KD returns Kills/Deaths, or Kills if Deaths is zero (matches
// repository.PlayerProfile.KD's convention).
func (c CombatRecord) KD() float64 {
	if c.Deaths == 0 {
		return float64(c.Kills)
	}
	return float64(c.Kills) / float64(c.Deaths)
}

// HeadToHead is two players' all-time kill record against each other.
type HeadToHead struct {
	KillerWins int64
	VictimWins int64
}
