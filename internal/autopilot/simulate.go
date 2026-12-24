package autopilot

import (
	"fmt"
	"sort"
	"time"
)

// The simulation answers "what would these settings have done?" from recorded or synthetic
// observations. It is pure: it calls nothing and changes nothing.

// Observation is one recorded or synthetic moment.
type Observation struct {
	At time.Time `json:"at"`
	// PlayersKnown false means the count was not measured then; it is never read as zero.
	PlayersKnown bool `json:"playersKnown"`
	Players      int  `json:"players"`
	Maintenance  bool `json:"maintenance"`
	// Condition is the health condition then; "" means healthy when players are known.
	Condition string `json:"condition"`
}

// SimInput is one simulation run.
type SimInput struct {
	Policy        Policy
	Mode          Mode
	Location      *time.Location
	TimezoneValid bool
	GuildServers  int
	Observations  []Observation
	// Synthetic is true when the observations were typed in rather than recorded.
	Synthetic bool
}

// SimEntry is one thing the settings would have done or skipped.
type SimEntry struct {
	At      time.Time `json:"at"`
	Action  Action    `json:"action"`
	Ref     string    `json:"ref"`
	Outcome string    `json:"outcome"` // WOULD_RUN, WOULD_PROPOSE, WOULD_SKIP, ADVISORY
	Detail  string    `json:"detail"`
}

// SimResult is the simulation's answer.
type SimResult struct {
	Entries []SimEntry `json:"entries"`
	// Sufficient is false when there is too little history to say anything reliable.
	Sufficient bool   `json:"sufficient"`
	Note       string `json:"note"`
	From       string `json:"from,omitempty"`
	To         string `json:"to,omitempty"`
	Observed   int    `json:"observed"`
}

// SimMinObservations is the least history a recorded simulation needs.
const SimMinObservations = 24

func simOutcome(mode Mode, unattended bool) string {
	switch {
	case mode == ModeAutopilot && unattended:
		return "WOULD_RUN"
	case mode == ModeAssisted || mode == ModeAutopilot:
		return "WOULD_PROPOSE"
	}
	return "ADVISORY"
}

// Simulate replays the observations against the policy.
func Simulate(in SimInput) SimResult {
	res := SimResult{Entries: []SimEntry{}, Observed: len(in.Observations)}
	if !in.TimezoneValid || in.Location == nil {
		res.Note = "The server's timezone is not set to a real zone, so no schedule can be simulated."
		return res
	}
	obs := append([]Observation(nil), in.Observations...)
	sort.Slice(obs, func(i, j int) bool { return obs[i].At.Before(obs[j].At) })
	if len(obs) == 0 {
		res.Note = "No history has been recorded for this server yet."
		return res
	}
	res.From, res.To = obs[0].At.UTC().Format(time.RFC3339), obs[len(obs)-1].At.UTC().Format(time.RFC3339)
	res.Sufficient = in.Synthetic || len(obs) >= SimMinObservations
	if !res.Sufficient {
		res.Note = fmt.Sprintf("Only %d recorded hours exist; at least %d are needed before this says much. Hours with no recording are not treated as empty.", len(obs), SimMinObservations)
	} else if in.Synthetic {
		res.Note = "Simulated on the inputs you entered, not on recorded history."
	} else {
		res.Note = "Simulated on recorded hourly peaks. A recorded hour is one reading, so short dips inside it are not visible."
	}

	done := map[string]bool{}
	lastRun := map[string]time.Time{}
	runs := map[string]int{}
	briefed := map[string]bool{}

	for _, o := range obs {
		maint := TriOf(o.Maintenance)
		cond := o.Condition
		if cond == "" {
			cond = CondHealthy
			if !o.PlayersKnown {
				cond = CondUnknown
			}
		}
		at := o.At
		assess := Assessment{Condition: cond, Headline: "recorded condition " + cond, PlayersFresh: o.PlayersKnown,
			Players: Fact{State: map[bool]string{true: "KNOWN", false: "UNKNOWN"}[o.PlayersKnown]}}

		for _, rule := range in.Policy.Events {
			if !rule.Enabled {
				continue
			}
			d := DecideEvent(EventInput{Now: at, Rule: rule, Location: in.Location, TimezoneValid: true, Assessment: assess,
				Players: o.Players, Maintenance: maint, EventsKnown: true, GuildServers: in.GuildServers,
				LastRunAt: lastRun[rule.ID], Runs: runs[rule.ID]})
			if !d.Due || done[d.Key] {
				continue
			}
			if d.Create {
				done[d.Key] = true
				lastRun[rule.ID] = at
				runs[rule.ID]++
				outcome := simOutcome(in.Mode, rule.Unattended && d.UnattendedOK)
				res.Entries = append(res.Entries, SimEntry{At: at, Action: ActionRecurringEvent, Ref: rule.ID, Outcome: outcome,
					Detail: fmt.Sprintf("%s for %d minutes, no prizes, %d players online.", rule.TemplateKey, rule.DurationMinutes, o.Players)})
				continue
			}
			// A skip is reported once per occurrence, with the reason at the last look.
			key := d.Key + ":skip"
			if !done[key] {
				done[key] = true
				res.Entries = append(res.Entries, SimEntry{At: at, Action: ActionRecurringEvent, Ref: rule.ID, Outcome: "WOULD_SKIP", Detail: d.Reason})
			} else {
				for i := len(res.Entries) - 1; i >= 0; i-- {
					if res.Entries[i].Ref == rule.ID && res.Entries[i].Outcome == "WOULD_SKIP" {
						res.Entries[i].Detail = d.Reason
						break
					}
				}
			}
		}

		for _, w := range in.Policy.RaidWindows {
			if !w.Enabled || len(w.ReminderMinutes) == 0 {
				continue
			}
			for _, d := range DecideReminders(w, in.Policy.QuietHours, in.Location, true, maint, time.Time{}, at) {
				if d.Key == "" || done[d.Key] || d.Skip == RemindNotDue {
					continue
				}
				done[d.Key] = true
				outcome, detail := "WOULD_SKIP", d.Reason
				if d.Send {
					outcome = simOutcome(in.Mode, w.ReminderUnattended)
					detail = fmt.Sprintf("Public reminder %d minutes before “%s”.", d.MinutesBefore, orNone(w.Label, "Raid window"))
				}
				res.Entries = append(res.Entries, SimEntry{At: at, Action: ActionRaidReminder, Ref: w.ID, Outcome: outcome, Detail: detail})
			}
		}

		if in.Policy.Briefing.Enabled {
			if p, ok := BriefingDue(in.Policy.Briefing.LocalTime, in.Location, at); ok && !briefed[p.Key] {
				briefed[p.Key] = true
				res.Entries = append(res.Entries, SimEntry{At: at, Action: ActionDailyBriefing, Ref: p.Key,
					Outcome: simOutcome(in.Mode, in.Policy.Briefing.Unattended), Detail: "Private briefing for " + p.Key + "."})
			}
		}
	}
	sort.SliceStable(res.Entries, func(i, j int) bool { return res.Entries[i].At.Before(res.Entries[j].At) })
	return res
}
