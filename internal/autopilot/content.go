package autopilot

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// --- proposals ---------------------------------------------------------------------------------------------

// Proposal statuses.
const (
	ProposalOpen      = "PROPOSED"
	ProposalApproved  = "APPROVED"
	ProposalRejected  = "REJECTED"
	ProposalExpired   = "EXPIRED"
	ProposalCancelled = "CANCELLED"
	ProposalDone      = "DONE"
	ProposalFailed    = "FAILED"
)

// Fingerprint is the exact-version mark of a proposal: an approval names it, so approving
// what was on screen can never approve something that changed afterwards.
func Fingerprint(installationID int64, action Action, businessKey string, payload any) string {
	body, _ := json.Marshal(payload)
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d|%s|%s|", installationID, action, businessKey) + string(body)))
	return hex.EncodeToString(sum[:16])
}

// ApprovalInput is what an approval is checked against, read inside the approving transaction.
type ApprovalInput struct {
	Now time.Time
	// Stored proposal.
	Status        string
	Fingerprint   string
	ExpiresAt     time.Time
	PolicyVersion int64
	// What the approver sent and what is current.
	GivenFingerprint     string
	CurrentPolicyVersion int64
}

// Approval denial codes.
const (
	ApproveStale    = "STALE"
	ApproveExpired  = "EXPIRED"
	ApproveDecided  = "ALREADY_DECIDED"
	ApproveMismatch = "VERSION_MISMATCH"
)

// CheckApproval validates one approval attempt. A proposal is consumed once: any status other
// than PROPOSED is refused.
func CheckApproval(in ApprovalInput) Decision {
	if in.Status != ProposalOpen {
		return deny(ApproveDecided, "This was already decided.")
	}
	if !in.Now.Before(in.ExpiresAt) {
		return deny(ApproveExpired, "This proposal expired.")
	}
	if in.GivenFingerprint == "" || in.GivenFingerprint != in.Fingerprint {
		return deny(ApproveMismatch, "This proposal changed since it was shown. Review it again.")
	}
	if in.PolicyVersion != in.CurrentPolicyVersion {
		return deny(ApproveStale, "The Autopilot settings changed after this was proposed.")
	}
	return Decision{Allow: true}
}

// --- briefing ------------------------------------------------------------------------------------------------

// Metric is a number that may not have been measured. Known false is shown as "not measured".
type Metric struct {
	Known bool  `json:"known"`
	Value int64 `json:"value"`
}

// Measured wraps a number that was actually read.
func Measured(v int64) Metric { return Metric{Known: true, Value: v} }

// Standing is one row of a named ranking.
type Standing struct {
	Name  string `json:"name"`
	Value int64  `json:"value"`
}

// BriefingFacts is what happened in one local day on one server, from stored rows only.
type BriefingFacts struct {
	ServerName string
	Period     BriefingPeriod
	Timezone   string

	ActivePlayers Metric
	NewPlayers    Metric
	// PlayerDays says which days ActivePlayers and NewPlayers cover when that is not the
	// reported day ("" when it is). See PlayerDaysNote.
	PlayerDays   string
	PeakPlayers  Metric
	Kills        Metric
	LongestKillM Metric
	TopKiller    string // "" when none or not measured
	TopKillerN   int64

	// FactionMetric names what the standings are ranked by; empty when not available.
	FactionMetric string
	Factions      []Standing
	// FactionsAllTime is true when the standings are not limited to the reported day.
	FactionsAllTime bool

	CompletedEvents []string
	RewardsKnown    bool
	RewardCredits   int64 // points credited by existing reward rules in the period
	RewardCount     int64

	Problems []string
	Next     []string
}

// Section is one titled block of a private message.
type Section struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

func metric(m Metric, unit string) string {
	if !m.Known {
		return "not measured"
	}
	return fmt.Sprintf("%d %s", m.Value, unit)
}

// BriefingSections lays the briefing out. Anything not measured says so; nothing is a guess.
func BriefingSections(f BriefingFacts) []Section {
	var out []Section
	activity := []string{
		"Active players" + f.PlayerDays + ": " + metric(f.ActivePlayers, ""),
		"New players" + f.PlayerDays + ": " + metric(f.NewPlayers, ""),
		"Peak online: " + metric(f.PeakPlayers, ""),
	}
	out = append(out, Section{Title: "Activity", Body: strings.TrimSpace(strings.ReplaceAll(strings.Join(activity, "\n"), " \n", "\n"))})

	pvp := []string{"Kills: " + metric(f.Kills, "")}
	if f.LongestKillM.Known && f.LongestKillM.Value > 0 {
		pvp = append(pvp, fmt.Sprintf("Longest kill: %d m", f.LongestKillM.Value))
	}
	if f.TopKiller != "" {
		pvp = append(pvp, fmt.Sprintf("Most kills: %s (%d)", f.TopKiller, f.TopKillerN))
	}
	out = append(out, Section{Title: "PvP", Body: strings.TrimSpace(strings.ReplaceAll(strings.Join(pvp, "\n"), " \n", "\n"))})

	if f.FactionMetric != "" && len(f.Factions) > 0 {
		var rows []string
		for i, s := range f.Factions {
			if i == 5 {
				break
			}
			rows = append(rows, fmt.Sprintf("%d. %s — %d", i+1, s.Name, s.Value))
		}
		title := "Factions by " + f.FactionMetric
		if f.FactionsAllTime {
			title += " (all time)"
		}
		out = append(out, Section{Title: title, Body: strings.Join(rows, "\n")})
	} else {
		out = append(out, Section{Title: "Factions", Body: "No faction standings available."})
	}

	if len(f.CompletedEvents) > 0 {
		out = append(out, Section{Title: "Events completed", Body: "• " + strings.Join(f.CompletedEvents, "\n• ")})
	}
	if f.RewardsKnown {
		out = append(out, Section{Title: "Rewards confirmed", Body: fmt.Sprintf("%d credits across %d ledger entries, paid by the existing reward rules.", f.RewardCredits, f.RewardCount)})
	} else {
		out = append(out, Section{Title: "Rewards confirmed", Body: "Not measured."})
	}
	if len(f.Problems) > 0 {
		out = append(out, Section{Title: "Unresolved", Body: "• " + strings.Join(f.Problems, "\n• ")})
	} else {
		out = append(out, Section{Title: "Unresolved", Body: "Nothing open."})
	}
	if len(f.Next) > 0 {
		out = append(out, Section{Title: "Next", Body: "• " + strings.Join(f.Next, "\n• ")})
	}
	for i := range out {
		if r := []rune(out[i].Body); len(r) > 1000 {
			out[i].Body = string(r[:997]) + "…"
		}
	}
	return out
}

// BriefingTitle is the briefing's heading.
func BriefingTitle(f BriefingFacts) string {
	return fmt.Sprintf("Daily briefing · %s · %s", f.ServerName, f.Period.Key)
}

// --- control panel -------------------------------------------------------------------------------------------

// PanelView is the content of the private control panel, in reading order.
type PanelView struct {
	ServerName string
	State      string // OFF, OBSERVE, ASSISTED, AUTOPILOT, PAUSED
	Game       string
	Players    string
	Feed       string
	Next       string
	NeedsYou   string
	Completed  string
	// GlobalStop adds the notice that CHAMPIONS stopped Autopilot everywhere.
	GlobalStop bool
}

// StateLabel is the word shown for a state.
func StateLabel(state string) string {
	switch state {
	case string(ModeOff):
		return "Off"
	case string(ModeObserve):
		return "Observe"
	case string(ModeAssisted):
		return "Assisted"
	case string(ModeAutopilot):
		return "Autopilot"
	case StatePaused:
		return "Paused"
	}
	return "Unknown"
}

// PanelLines renders the panel body. The check time is added by the caller as a Discord
// timestamp so the text (and its hash) only changes when something real changes.
func PanelLines(v PanelView) []string {
	lines := []string{strings.Join(nonEmpty(v.Game, v.Players, v.Feed), " · ")}
	if v.GlobalStop {
		lines = append(lines, "Stopped by CHAMPIONS for every server. Your existing automations are not affected.")
	}
	lines = append(lines, "Next · "+orNone(v.Next, "Nothing scheduled"))
	lines = append(lines, "Needs you · "+orNone(v.NeedsYou, "Nothing"))
	lines = append(lines, "Completed · "+orNone(v.Completed, "Nothing yet"))
	return lines
}

// PanelHash identifies the panel's content.
func PanelHash(v PanelView) string {
	sum := sha256.Sum256([]byte(v.ServerName + "|" + v.State + "|" + strings.Join(PanelLines(v), "|")))
	return hex.EncodeToString(sum[:12])
}

func nonEmpty(in ...string) []string {
	var out []string
	for _, s := range in {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

func orNone(s, none string) string {
	if strings.TrimSpace(s) == "" {
		return none
	}
	return s
}

// --- suggestions ---------------------------------------------------------------------------------------------

// Suggestion is advice only. It changes nothing and messages nobody.
type Suggestion struct {
	Kind      string `json:"kind"`
	Title     string `json:"title"`
	Detail    string `json:"detail"`
	Threshold string `json:"threshold"`
	Sample    string `json:"sample"`
	Cooldown  string `json:"cooldown"`
	Link      string `json:"link,omitempty"`
	// Available false carries the reason there is not enough reliable history.
	Available bool `json:"available"`
}

// HourSample is the measured peak of one local hour on one day.
type HourSample struct {
	Day  string // local date
	Hour int    // 0-23 local
	Peak int
}

// Minimum history before a suggestion is made.
const (
	SuggestMinDays  = 7
	SuggestMinHours = 72
)

// SuggestInput is the history suggestions are computed from.
type SuggestInput struct {
	Policy SuggestionPolicy
	Hours  []HourSample
	// FactionKills are kills per faction over the measured days; FactionDays is how many days.
	FactionKills []Standing
	FactionDays  int
}

// Suggest returns the opted-in suggestions, each with its threshold, sample size and cooldown.
func Suggest(in SuggestInput) []Suggestion {
	var out []Suggestion
	days := map[string]bool{}
	for _, h := range in.Hours {
		days[h.Day] = true
	}
	sample := fmt.Sprintf("%d measured hours over %d days", len(in.Hours), len(days))
	enough := len(days) >= SuggestMinDays && len(in.Hours) >= SuggestMinHours
	insufficient := fmt.Sprintf("Needs at least %d days and %d measured hours; hours that were not observed are not counted as empty.", SuggestMinDays, SuggestMinHours)

	if in.Policy.LowPopulation {
		s := Suggestion{Kind: "LOW_POPULATION", Title: "Low population", Threshold: "Daily peak under 5 players on at least half of the measured days", Sample: sample, Cooldown: "Shown at most once a week", Link: "community-events"}
		if !enough {
			s.Detail = insufficient
		} else {
			peaks := map[string]int{}
			for _, h := range in.Hours {
				if h.Peak > peaks[h.Day] {
					peaks[h.Day] = h.Peak
				}
			}
			low := 0
			for _, p := range peaks {
				if p < 5 {
					low++
				}
			}
			s.Available = true
			if low*2 >= len(peaks) {
				s.Detail = fmt.Sprintf("The daily peak stayed under 5 players on %d of %d days. A scheduled event at your busiest hour may help.", low, len(peaks))
			} else {
				s.Detail = fmt.Sprintf("Population is above the threshold (%d of %d days were low).", low, len(peaks))
			}
		}
		out = append(out, s)
	}
	if in.Policy.PeakHourEvents {
		s := Suggestion{Kind: "PEAK_HOUR_EVENT", Title: "Best hour for an event", Threshold: "The local hour with the highest average peak", Sample: sample, Cooldown: "Recomputed daily", Link: "community-events"}
		if !enough {
			s.Detail = insufficient
		} else {
			sum, n := map[int]int{}, map[int]int{}
			for _, h := range in.Hours {
				sum[h.Hour] += h.Peak
				n[h.Hour]++
			}
			best, bestAvg := -1, -1.0
			hours := make([]int, 0, len(sum))
			for h := range sum {
				hours = append(hours, h)
			}
			sort.Ints(hours)
			for _, h := range hours {
				if n[h] < 3 {
					continue
				}
				if avg := float64(sum[h]) / float64(n[h]); avg > bestAvg {
					best, bestAvg = h, avg
				}
			}
			if best >= 0 {
				s.Available = true
				s.Detail = fmt.Sprintf("%02d:00 local is your busiest hour (average peak %.1f over %d days).", best, bestAvg, n[best])
			} else {
				s.Detail = "No hour has three or more measured days yet."
			}
		}
		out = append(out, s)
	}
	if in.Policy.DominantFaction {
		s := Suggestion{Kind: "DOMINANT_FACTION", Title: "Dominant faction", Threshold: "One faction with 60% or more of faction kills", Sample: fmt.Sprintf("%d factions over %d days", len(in.FactionKills), in.FactionDays), Cooldown: "Shown at most once a week", Link: "community-factions"}
		var total int64
		for _, f := range in.FactionKills {
			total += f.Value
		}
		switch {
		case in.FactionDays < SuggestMinDays || len(in.FactionKills) < 2 || total < 50:
			s.Detail = fmt.Sprintf("Needs at least %d days, two factions and 50 faction kills.", SuggestMinDays)
		default:
			s.Available = true
			top := in.FactionKills[0]
			for _, f := range in.FactionKills {
				if f.Value > top.Value {
					top = f
				}
			}
			share := float64(top.Value) * 100 / float64(total)
			if share >= 60 {
				s.Detail = fmt.Sprintf("%s has %.0f%% of faction kills. Nothing is changed for you; recruitment or a faction event are options.", top.Name, share)
			} else {
				s.Detail = fmt.Sprintf("No faction dominates (largest share %.0f%%).", share)
			}
		}
		out = append(out, s)
	}
	if in.Policy.Economy {
		out = append(out, Suggestion{Kind: "ECONOMY", Title: "Unusual economy activity", Threshold: "Not defined yet", Sample: "none",
			Cooldown: "—", Detail: "Not available: CHAMPIONS has no reliable per-server baseline for the points economy, so no suggestion is made."})
	}
	return out
}

// PlayerDaysNote names the days a player count covers when it cannot cover exactly the period
// [from, to). Active and new players are stored per UTC day, so a local day that is not a UTC
// day is counted over every UTC day it touches. It returns "" when the period is one UTC day.
func PlayerDaysNote(from, to time.Time) string {
	first, last := from.UTC(), to.UTC().Add(-time.Second)
	a, b := first.Format("2006-01-02"), last.Format("2006-01-02")
	midnight := first.Hour() == 0 && first.Minute() == 0 && first.Second() == 0
	if a == b && midnight && to.Sub(from) == 24*time.Hour {
		return ""
	}
	if a == b {
		return " (whole UTC day " + a + ")"
	}
	return " (whole UTC days " + a + " to " + b + ")"
}
