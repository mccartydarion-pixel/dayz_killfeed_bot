// Package rankroles decides which Discord role shows a player's Ranked tier (docs/RANK_ROLES.md).
// The tier itself comes from the ranked engine (internal/ranked); nothing here calculates one. It
// talks to neither Discord nor the database.
package rankroles

import (
	"slices"
	"time"

	"github.com/yourname/dayz-killfeed/internal/ranked"
)

// Tiers that have a role, lowest first. Unranked has none.
var Tiers = []ranked.Tier{ranked.Rookie, ranked.Bronze, ranked.Silver, ranked.Gold, ranked.Platinum, ranked.Diamond, ranked.Master}

// Where a role's icon comes from.
const (
	IconDefault = "DEFAULT" // the tier's own emblem
	IconCustom  = "CUSTOM"  // uploaded by the owner
	IconNone    = "NONE"    // Champion leaves the icon alone
)

// TierRole is the Discord role of one tier.
type TierRole struct {
	Tier   ranked.Tier
	RoleID string
	Color  *int // nil: the tier's own colour
	Icon   string
	// HasCustomIcon: an uploaded picture is stored, in use or not.
	HasCustomIcon bool
}

// Settings of one Discord server. A member holds one rank role there, so one game server supplies
// the ranks.
type Settings struct {
	GuildRowID     int64
	DiscordGuildID string
	ServerID       int64
	Enabled        bool
	Roles          map[ranked.Tier]TierRole
	// Strays are members without a linked account who hold a rank role somebody gave them by hand.
	// Champion leaves them alone and only counts them.
	Strays  int
	SweptAt *time.Time
}

// RoleFor is the role of a tier, "" for Unranked and for a tier without a role.
func (s Settings) RoleFor(t ranked.Tier) string { return s.Roles[t].RoleID }

// Complete reports whether every tier has a role.
func (s Settings) Complete() bool {
	for _, t := range Tiers {
		if s.RoleFor(t) == "" {
			return false
		}
	}
	return true
}

// RoleIDs are the rank roles in use.
func (s Settings) RoleIDs() []string {
	var out []string
	for _, t := range Tiers {
		if id := s.RoleFor(t); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// Member is where one person stands: their tier now, and what was last put right in Discord.
type Member struct {
	DiscordUserID string
	Name          string
	Linked        bool
	RP            int64
	Tier          ranked.Tier

	Known       bool // a record of an earlier sync exists
	GivenTier   ranked.Tier
	GivenRoleID string
	CheckedAt   *time.Time
	RetryAt     *time.Time
	Attempts    int
	LastError   string
	Waiting     bool // linked, but the community has not let them in yet
}

// Want is the role the member should hold, "" for none.
func (m Member) Want(s Settings) string {
	if !m.Linked {
		return ""
	}
	return s.RoleFor(m.Tier)
}

// Due reports whether Discord has to be asked about the member now. recheck > 0 also returns members
// not looked at for that long; it is used only while the member list cannot be read.
func (m Member) Due(s Settings, now time.Time, recheck time.Duration) bool {
	if m.RetryAt != nil && m.RetryAt.After(now) {
		return false
	}
	want := m.Want(s)
	switch {
	case !m.Known:
		return want != ""
	case m.CheckedAt == nil || m.RetryAt != nil:
		return true
	case !m.Linked, m.GivenRoleID != want:
		return true
	}
	return recheck > 0 && m.CheckedAt.Before(now.Add(-recheck))
}

// Change is what has to happen to one member's roles.
type Change struct {
	Add    string
	Remove []string
}

func (c Change) Empty() bool { return c.Add == "" && len(c.Remove) == 0 }

// Plan compares the roles a member holds with the one they should. Only roles in managed are ever
// removed; every other role is left out of the answer.
func Plan(want string, held, managed []string) Change {
	var c Change
	if want != "" && !slices.Contains(held, want) {
		c.Add = want
	}
	for _, id := range held {
		if id != want && slices.Contains(managed, id) && !slices.Contains(c.Remove, id) {
			c.Remove = append(c.Remove, id)
		}
	}
	return c
}

// Backoff is the wait after the attempts-th failure in a row.
func Backoff(attempts int) time.Duration {
	switch {
	case attempts <= 1:
		return time.Minute
	case attempts == 2:
		return 3 * time.Minute
	}
	return 10 * time.Minute
}
