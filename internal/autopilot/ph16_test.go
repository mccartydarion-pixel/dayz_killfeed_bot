package autopilot

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// PH16 (production hardening, phase 8): the rules that must hold before any Observe pilot.
// Everything here is pure: fixture names and fixture zones only.

// The catalog is the whole list of things Autopilot can do. Anything else - and in particular
// every consequential game or economy action - is not an Autopilot action in any mode.
func TestPH16ForbiddenActionsAreNotAutopilotActions(t *testing.T) {
	want := map[Action]Risk{
		ActionDailyBriefing: RiskLow, ActionControlPanel: RiskLow, ActionPanelRepair: RiskLow,
		ActionRecurringEvent: RiskLow, ActionRaidReminder: RiskLow,
		ActionRaidSettings: RiskAdvisory, ActionRestartRecovery: RiskAdvisory,
	}
	if len(Catalog) != len(want) {
		t.Fatalf("the catalog changed: %d actions, expected %d. A new action needs a new review.", len(Catalog), len(want))
	}
	for _, info := range Catalog {
		if risk, ok := want[info.Action]; !ok || risk != info.Risk {
			t.Fatalf("unexpected catalog entry %+v", info)
		}
	}

	// Every input is as permissive as it can be: approved, unattended, healthy, private.
	open := func(mode Mode, action Action) GateInput {
		return GateInput{GlobalStop: No, FlagEnabled: true, ModeText: string(mode), Action: action, Enabled: true, Unattended: true, Approved: true,
			PolicyCurrent: true, Operational: true, ServerLinked: true, DestinationSet: true, DestinationPrivate: Yes, Maintenance: No}
	}
	forbidden := []Action{"RESTART", "SERVER_RESTART", "STOP_SERVER", "GAME_FILE_WRITE", "CONFIG_WRITE", "RAID_DAMAGE_TOGGLE", "SET_GAME_SETTING",
		"BAN", "BAN_PLAYER", "KICK", "WIPE", "WIPE_DATA", "SPEND", "PURCHASE", "REFUND", "AWARD_POINTS", "CREDIT", "DEBIT", "PUNISH", "CASE_ENFORCE", ""}
	for _, mode := range []Mode{ModeOff, ModeObserve, ModeAssisted, ModeAutopilot} {
		for _, action := range forbidden {
			d := Authorize(open(mode, action))
			if d.Allow {
				t.Fatalf("%s must never be authorized (mode %s)", action, mode)
			}
			if (mode == ModeAssisted || mode == ModeAutopilot) && d.Code != DenyUnknownAction {
				t.Fatalf("%s in %s: denied with %s, want %s", action, mode, d.Code, DenyUnknownAction)
			}
		}
		// The two advisory actions (raid damage settings, restart recovery) are explained, never run.
		for _, action := range []Action{ActionRaidSettings, ActionRestartRecovery} {
			d := Authorize(open(mode, action))
			if d.Allow {
				t.Fatalf("advisory action %s must never be authorized (mode %s)", action, mode)
			}
			if (mode == ModeAssisted || mode == ModeAutopilot) && d.Code != DenyAdvisory {
				t.Fatalf("%s in %s: denied with %s, want %s", action, mode, d.Code, DenyAdvisory)
			}
		}
	}
	// No policy switch can enable an advisory or unknown action.
	p, _ := Preset(PresetCompetitive)
	for _, action := range append(forbidden, ActionRaidSettings, ActionRestartRecovery) {
		if enabled, unattended := p.ActionEnabled(action, "weekend-raids"); enabled || unattended {
			t.Fatalf("the policy must have no switch for %s", action)
		}
	}
	// Advisory entries name the staff flow and send nothing.
	for _, a := range []Action{ActionRaidSettings, ActionRestartRecovery} {
		info, _ := Info(a)
		if info.ManualFlow == "" || info.Visibility != VisibilityNone || !strings.HasPrefix(info.Owner, "staff") {
			t.Fatalf("advisory action must be owned by staff with a manual flow: %+v", info)
		}
	}
}

// Observe and Off deny every action, whatever else is true.
func TestPH16ObserveAndOffDenyEveryAction(t *testing.T) {
	for _, info := range Catalog {
		for mode, code := range map[Mode]string{ModeObserve: DenyObserve, ModeOff: DenyModeOff} {
			d := Authorize(GateInput{GlobalStop: No, FlagEnabled: true, ModeText: string(mode), Action: info.Action, Enabled: true, Unattended: true, Approved: true,
				PolicyCurrent: true, Operational: true, ServerLinked: true, DestinationSet: true, DestinationPrivate: Yes, Maintenance: No})
			if d.Allow || d.Code != code {
				t.Fatalf("%s in %s: %+v, want %s", info.Action, mode, d, code)
			}
		}
	}
}

// An event Autopilot plans never carries prizes, and a stored event that does is not accepted.
func TestPH16EventPlanNeverCarriesPrizes(t *testing.T) {
	loc := mustLoc(t, "America/Chicago")
	now := time.Date(2026, 3, 13, 19, 5, 0, 0, loc)
	at := now
	d := DecideEvent(EventInput{Now: now, Rule: EventRule{ID: "r", Enabled: true, TemplateKey: "KILL_FRENZY", Days: []int{5}, StartLocal: "19:00", WindowMinutes: 30, DurationMinutes: 60, Unattended: true},
		Location: loc, TimezoneValid: true, Maintenance: No, EventsKnown: true, GuildServers: 1, Players: 12,
		Assessment: Assessment{Condition: CondHealthy, PlayersFresh: true, Players: Fact{State: "KNOWN", AsOf: &at}}})
	if !d.Create || d.Plan.Prizes != [3]int{0, 0, 0} {
		t.Fatalf("the plan must be created with explicit zero prizes: %+v", d)
	}
	for _, prizes := range [][3]int{{1, 0, 0}, {0, 1, 0}, {0, 0, 1}, {1000, 500, 250}} {
		if err := VerifyEventPlan(d.Plan, "KILL_FRENZY", prizes, d.Plan.StartsAt, d.Plan.EndsAt); err == nil {
			t.Fatalf("a stored event with prizes %v must not verify", prizes)
		}
	}
	for _, key := range UnattendedEventTemplates {
		if !UnattendedTemplate(key) {
			t.Fatalf("%s is on the unattended list", key)
		}
	}
	for _, key := range []string{"", "BOUNTY", "WEAPON_CHALLENGE", "HOT_ZONE", "kill_frenzy"} {
		if UnattendedTemplate(key) {
			t.Fatalf("%q must never run unattended", key)
		}
	}
}

// The rules package reads no clock, database, network, file or process: it can only decide.
func TestPH16RulesPackageHasNoSideEffectImports(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"crypto/sha256": true, "encoding/hex": true, "encoding/json": true, "fmt": true, "regexp": true, "sort": true, "strings": true, "time": true}
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f, src, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range parsed.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			if !allowed[path] {
				t.Errorf("%s imports %q: the rules package may only use %v", f, path, keys(allowed))
			}
		}
		// time.Now would make a decision depend on the machine's clock.
		if strings.Contains(string(src), "time.Now(") || strings.Contains(string(src), "time.Since(") {
			t.Errorf("%s reads the wall clock; every instant must be passed in", f)
		}
		checked++
	}
	if checked < 6 {
		t.Fatalf("only %d source files were checked; the test is looking in the wrong place", checked)
	}
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Restart and economy insights that CHAMPIONS does not have stay explicitly unknown: never a
// guess, never "fine", never zero.
func TestPH16UnavailableRestartAndEconomyInsightsStayUnknown(t *testing.T) {
	loc := mustLoc(t, "America/Chicago")
	now := time.Date(2026, 3, 13, 12, 0, 0, 0, loc)
	w := RaidWindow{ID: "w", Enabled: true, Days: []int{5}, StartLocal: "18:00", EndLocal: "23:00", ReminderMinutes: []int{60}}
	occ := NextWindows(w, loc, now, 1)
	if len(occ) != 1 {
		t.Fatalf("one occurrence expected: %+v", occ)
	}
	items := RaidChecklist(ChecklistInput{Now: now, Window: w, Occurrence: &occ[0], TimezoneName: "America/Chicago", TimezoneValid: true,
		ReminderRoute: "EVENTS", RouteChannelSet: true, Maintenance: Unknown})
	state := map[string]CheckItem{}
	for _, i := range items {
		state[i.Key] = i
	}
	if state["restart"].State != CheckUnknown || !strings.Contains(state["restart"].Detail, "not known") {
		t.Fatalf("an unknown next restart must be shown as unknown: %+v", state["restart"])
	}
	if state["maintenance"].State != CheckUnknown || state["switches"].State != CheckUnknown {
		t.Fatalf("unread maintenance and unread game switches stay unknown: %+v %+v", state["maintenance"], state["switches"])
	}
	if state["verify"].State != CheckManual || state["restore"].State != CheckManual {
		t.Fatal("confirming and restoring raid settings are staff steps")
	}
	// A switch whose value could not be read is unknown, not "off".
	items = RaidChecklist(ChecklistInput{Now: now, Window: w, Occurrence: &occ[0], TimezoneValid: true, SwitchesChecked: true,
		Switches: []GameSwitch{{ID: "disable_base_damage", Label: "Base damage", Supported: true, Known: false}}})
	for _, i := range items {
		if i.Key == "switch:disable_base_damage" && i.State != CheckUnknown {
			t.Fatalf("an unreadable switch must be unknown: %+v", i)
		}
	}

	// Economy: opted in, still "not available", with no threshold invented.
	got := Suggest(SuggestInput{Policy: SuggestionPolicy{Economy: true}})
	if len(got) != 1 || got[0].Kind != "ECONOMY" || got[0].Available || !strings.Contains(got[0].Detail, "Not available") || got[0].Sample != "none" {
		t.Fatalf("the economy suggestion must say it is not available: %+v", got)
	}
	// Rewards that were not read are "Not measured.", not zero credits.
	for _, s := range BriefingSections(BriefingFacts{ServerName: "Fixture"}) {
		if s.Title == "Rewards confirmed" && s.Body != "Not measured." {
			t.Fatalf("unread rewards must say not measured: %q", s.Body)
		}
		if s.Title == "Activity" && strings.Count(s.Body, "not measured") != 3 {
			t.Fatalf("unread activity numbers must each say not measured: %q", s.Body)
		}
	}
	// No reading of the server: every fact unknown, no recovery claimed, no restart advice.
	e := Evidence{Now: now, InstallationStatus: "READY", ServerLinked: true}
	a := Assess(e)
	if a.Condition != CondUnknown || a.Game.State != "UNKNOWN" || a.Players.State != "UNKNOWN" || a.Feed.State != "UNKNOWN" || a.Delivery.State != "UNKNOWN" || a.PlayersFresh {
		t.Fatalf("no reading must stay unknown: %+v", a)
	}
	if r := AssessRestart(e, a); r.Applies || r.Recovered || r.ManualFlow != "server-restart" {
		t.Fatalf("with no reading neither an outage nor a recovery is claimed: %+v", r)
	}
	// A confirmed outage is advice for staff; the text says Autopilot does not restart.
	e = healthy(now)
	e.GameState, e.GameSilentFor = "DOWN", 40*time.Minute
	a = Assess(e)
	r := AssessRestart(e, a)
	if a.Condition != CondOutage || !r.Applies || r.Recovered || !strings.Contains(a.Advice, "Autopilot does not restart") || !strings.Contains(r.NextStep, "staff member") {
		t.Fatalf("an outage is staff advice only: %+v %+v", a, r)
	}
}

// Day labels: an occurrence and a briefing are named by the SERVER-LOCAL date, whatever the UTC
// date is at that instant, and a count that is stored per UTC day says so.
func TestPH16DayLabelsUseServerLocalDatesAndNameUTCDays(t *testing.T) {
	type tc struct {
		zone, briefAt string
		now           time.Time // UTC
		wantKey       string
		wantHours     float64
		wantNote      string
	}
	cases := []tc{
		// West of UTC: 09:05 local on the 14th is 14:05 UTC the same day; the reported local day
		// (the 13th) runs 13th 05:00 UTC to 14th 05:00 UTC and so touches two UTC days.
		{"America/Chicago", "09:00", time.Date(2026, 3, 14, 14, 5, 0, 0, time.UTC), "2026-03-13", 24, " (whole UTC days 2026-03-13 to 2026-03-14)"},
		// East of UTC: 09:05 local on the 14th is still the 13th in UTC. The key is the local 13th.
		{"Pacific/Auckland", "09:00", time.Date(2026, 3, 13, 20, 5, 0, 0, time.UTC), "2026-03-13", 24, " (whole UTC days 2026-03-12 to 2026-03-13)"},
		// A UTC server: the local day is the UTC day and no note is needed.
		{"UTC", "09:00", time.Date(2026, 3, 14, 9, 5, 0, 0, time.UTC), "2026-03-13", 24, ""},
		// Spring forward in Chicago: the reported local day (8 March) is 23 hours long.
		{"America/Chicago", "09:00", time.Date(2026, 3, 9, 14, 5, 0, 0, time.UTC), "2026-03-08", 23, " (whole UTC days 2026-03-08 to 2026-03-09)"},
		// Fall back in Chicago: the reported local day (1 November) is 25 hours long.
		{"America/Chicago", "09:00", time.Date(2026, 11, 2, 15, 5, 0, 0, time.UTC), "2026-11-01", 25, " (whole UTC days 2026-11-01 to 2026-11-02)"},
	}
	for _, c := range cases {
		loc := mustLoc(t, c.zone)
		p, ok := BriefingDue(c.briefAt, loc, c.now)
		if !ok {
			t.Fatalf("%s: a briefing must be due at %s", c.zone, c.now)
		}
		if p.Key != c.wantKey {
			t.Fatalf("%s: key %s, want the server-local date %s", c.zone, p.Key, c.wantKey)
		}
		if got := p.To.Sub(p.From).Hours(); got != c.wantHours {
			t.Fatalf("%s %s: the reported day is %v hours, want %v", c.zone, c.wantKey, got, c.wantHours)
		}
		if LocalDate(p.From, loc) != c.wantKey || LocalDate(p.To.Add(-time.Second), loc) != c.wantKey {
			t.Fatalf("%s: the period %s..%s is not the local day %s", c.zone, p.From, p.To, c.wantKey)
		}
		if got := PlayerDaysNote(p.From, p.To); got != c.wantNote {
			t.Fatalf("%s %s: player-count label %q, want %q", c.zone, c.wantKey, got, c.wantNote)
		}
		if BriefingTitle(BriefingFacts{ServerName: "Fixture", Period: p}) != "Daily briefing · Fixture · "+c.wantKey {
			t.Fatalf("%s: the title must carry the local date", c.zone)
		}
	}

	// An evening event west of UTC starts on the next UTC date; its key is still the local date.
	chicago := mustLoc(t, "America/Chicago")
	now := time.Date(2026, 3, 14, 1, 5, 0, 0, time.UTC) // Friday 13 March, 19:05 local (CST until 8 March... CDT from 8 March)
	if LocalDate(now, chicago) != "2026-03-13" || now.Format("2006-01-02") != "2026-03-14" {
		t.Fatalf("fixture: the instant must be the 13th locally and the 14th in UTC, got %s", LocalDate(now, chicago))
	}
	occ, ok := CurrentOccurrence([]int{5}, "20:00", 30*time.Minute, chicago, now)
	if !ok || occ.Date != "2026-03-13" || EventKey("friday", occ.Date) != "event:friday:2026-03-13" {
		t.Fatalf("the occurrence is named by the local Friday: %+v %v", occ, ok)
	}
	// A morning window east of UTC starts on the previous UTC date; the reminder key is the local date.
	auckland := mustLoc(t, "Pacific/Auckland")
	w := RaidWindow{ID: "w", Enabled: true, Days: []int{6}, StartLocal: "08:00", EndLocal: "12:00", ReminderMinutes: []int{30}}
	at := time.Date(2026, 3, 13, 18, 31, 0, 0, time.UTC) // Saturday 14 March 07:31 local
	var sent []ReminderDecision
	for _, d := range DecideReminders(w, QuietHours{}, auckland, true, No, time.Time{}, at) {
		if d.Send {
			sent = append(sent, d)
		}
	}
	if len(sent) != 1 || sent[0].Key != "raid-reminder:w:2026-03-14:30" {
		t.Fatalf("the reminder is named by the local Saturday, not the UTC Friday: %+v", sent)
	}
}

// The seven-day preview: what "Next" lists at the start of a week is what the decision
// functions then do, minute by minute, across a clock change. A difference in either direction
// (announced but not decided, decided but not announced) fails.
func TestPH16SevenDayPreviewMatchesMinuteByMinuteDecisions(t *testing.T) {
	for _, week := range []struct {
		name, zone string
		start      time.Time
		nightlyAt  string // local start of the daily rule, chosen inside the clock change
		wantShift  string // the local time the daily rule starts on the day of the change
	}{
		{"spring forward", "America/Chicago", time.Date(2026, 3, 5, 6, 0, 0, 0, time.UTC), "02:30", "03:00"},
		{"fall back", "America/Chicago", time.Date(2026, 10, 29, 5, 0, 0, 0, time.UTC), "01:30", "01:30"},
		{"no clock change", "UTC", time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC), "02:30", "02:30"},
	} {
		t.Run(week.name, func(t *testing.T) {
			loc := mustLoc(t, week.zone)
			start, end := week.start, week.start.Add(7*24*time.Hour)
			if week.name != "no clock change" {
				_, a := start.In(loc).Zone()
				_, b := end.In(loc).Zone()
				if a == b {
					t.Fatalf("fixture: the week must contain a clock change")
				}
			}
			nightly := EventRule{ID: "nightly", Enabled: true, TemplateKey: "KILL_FRENZY", Days: []int{0, 1, 2, 3, 4, 5, 6}, StartLocal: week.nightlyAt, WindowMinutes: 30, DurationMinutes: 45, Unattended: true}
			window := RaidWindow{ID: "raids", Enabled: true, Days: []int{5, 6}, StartLocal: "18:00", EndLocal: "23:00", ReminderMinutes: []int{60, 15}, ReminderUnattended: true}
			const briefAt = "09:00"

			// What the preview says, asked once at the start of the week.
			type item struct{ what, key string }
			preview := map[time.Time]item{}
			for _, occ := range NextOccurrences(nightly.Days, nightly.StartLocal, loc, start, 20) {
				if occ.At.Before(end) {
					preview[occ.At] = item{"event", EventKey(nightly.ID, occ.Date)}
				}
			}
			for _, occ := range NextWindows(window, loc, start, 4) {
				for _, m := range window.ReminderMinutes {
					if at := occ.StartsAt.Add(-time.Duration(m) * time.Minute); !at.Before(start) && at.Before(end) {
						preview[at] = item{"reminder", ReminderKey(window.ID, occ.Date, m)}
					}
				}
			}
			for at, ok := NextBriefing(briefAt, loc, start.Add(-time.Second)); ok && at.Before(end); at, ok = NextBriefing(briefAt, loc, at) {
				local := at.In(loc)
				y := time.Date(local.Year(), local.Month(), local.Day()-1, 12, 0, 0, 0, loc)
				preview[at] = item{"briefing", BriefingKey(y.Format("2006-01-02"))}
			}

			// What the decisions do, one evaluation a minute, each logical effect once.
			at := start
			known := Assessment{Condition: CondHealthy, PlayersFresh: true, Players: Fact{State: "KNOWN", AsOf: &at}}
			actual := map[time.Time]item{}
			done := map[string]bool{}
			for now := start; now.Before(end); now = now.Add(time.Minute) {
				if d := DecideEvent(EventInput{Now: now, Rule: nightly, Location: loc, TimezoneValid: true, EnabledAt: start, Assessment: known, Players: 9,
					Maintenance: No, EventsKnown: true, GuildServers: 1}); d.Create && !done[d.Key] {
					done[d.Key] = true
					actual[now] = item{"event", d.Key}
				}
				for _, d := range DecideReminders(window, QuietHours{}, loc, true, No, start, now) {
					if d.Send && !done[d.Key] {
						done[d.Key] = true
						actual[now] = item{"reminder", d.Key}
					}
				}
				if p, ok := BriefingDue(briefAt, loc, now); ok && !p.DueAt.Before(start) && !done[BriefingKey(p.Key)] {
					done[BriefingKey(p.Key)] = true
					actual[now] = item{"briefing", BriefingKey(p.Key)}
				}
			}

			if len(preview) != 7+7+4 {
				t.Fatalf("the preview must list 7 events, 7 briefings and 4 reminders, got %d: %v", len(preview), preview)
			}
			for at, want := range preview {
				if got, ok := actual[at]; !ok || got != want {
					t.Errorf("announced %s at %s (%s local) but the decision at that minute was %+v", want.key, at.Format(time.RFC3339), at.In(loc).Format("Mon 15:04"), got)
				}
			}
			for at, got := range actual {
				if _, ok := preview[at]; !ok {
					t.Errorf("decided %s at %s (%s local) without it being announced", got.key, at.Format(time.RFC3339), at.In(loc).Format("Mon 15:04"))
				}
			}
			// On the day of the change the daily rule starts where the documented rule says.
			changeDay := map[string]string{"spring forward": "2026-03-08", "fall back": "2026-11-01", "no clock change": "2026-03-08"}[week.name]
			found := false
			for at, it := range actual {
				if it.key == EventKey(nightly.ID, changeDay) {
					found = true
					if got := at.In(loc).Format("15:04"); got != week.wantShift {
						t.Errorf("on %s the daily rule ran at %s local, want %s", changeDay, got, week.wantShift)
					}
					if week.name == "fall back" {
						if _, off := at.In(loc).Zone(); off != -5*3600 {
							t.Errorf("a repeated local time must use the first one (CDT), got offset %d", off)
						}
					}
				}
			}
			if !found {
				t.Errorf("the daily rule must run once on %s", changeDay)
			}
		})
	}
}

// The simulation shown before anyone switches a mode treats a missing or stale reading as a
// reason not to start, and reports the reason instead of dropping the line.
func TestPH16SimulationKeepsUnknownReadingsAsSkips(t *testing.T) {
	loc := mustLoc(t, "America/Chicago")
	p, _ := Preset(PresetCustom)
	p.Events = []EventRule{{ID: "r", Enabled: true, TemplateKey: "KILL_FRENZY", Days: []int{5}, StartLocal: "19:00", WindowMinutes: 30, DurationMinutes: 60, MinPlayers: 8, Unattended: true}}
	base := time.Date(2026, 3, 13, 19, 0, 0, 0, loc)
	obs := func(known bool, players int, maintenance bool) []Observation {
		var out []Observation
		for i := 0; i < 4; i++ {
			out = append(out, Observation{At: base.Add(time.Duration(i) * 10 * time.Minute), PlayersKnown: known, Players: players, Maintenance: maintenance})
		}
		return out
	}
	for name, c := range map[string]struct {
		obs  []Observation
		mode Mode
		want string
	}{
		"healthy in Autopilot":      {obs(true, 12, false), ModeAutopilot, "WOULD_RUN"},
		"healthy in Assisted":       {obs(true, 12, false), ModeAssisted, "WOULD_PROPOSE"},
		"healthy in Observe":        {obs(true, 12, false), ModeObserve, "ADVISORY"},
		"count never measured":      {obs(false, 0, false), ModeAutopilot, "WOULD_SKIP"},
		"too few players":           {obs(true, 3, false), ModeAutopilot, "WOULD_SKIP"},
		"maintenance for the hour":  {obs(true, 12, true), ModeAutopilot, "WOULD_SKIP"},
		"healthy, two guild server": {obs(true, 12, false), ModeAutopilot, "WOULD_PROPOSE"},
	} {
		servers := 1
		if strings.Contains(name, "two guild") {
			servers = 2
		}
		res := Simulate(SimInput{Policy: p, Mode: c.mode, Location: loc, TimezoneValid: true, GuildServers: servers, Observations: c.obs, Synthetic: true})
		if len(res.Entries) != 1 || res.Entries[0].Outcome != c.want {
			t.Errorf("%s: %+v, want one %s entry", name, res.Entries, c.want)
		}
		if c.want == "WOULD_SKIP" && res.Entries[0].Detail == "" {
			t.Errorf("%s: a skip must say why", name)
		}
	}
	// Recorded history that is too short says so.
	res := Simulate(SimInput{Policy: p, Mode: ModeAutopilot, Location: loc, TimezoneValid: true, GuildServers: 1, Observations: obs(true, 12, false)})
	if res.Sufficient || !strings.Contains(res.Note, fmt.Sprint(SimMinObservations)) {
		t.Fatalf("four recorded readings are not enough to say much: %+v", res)
	}
	// An invalid timezone simulates nothing.
	if res := Simulate(SimInput{Policy: p, Mode: ModeAutopilot, Location: loc, TimezoneValid: false, Observations: obs(true, 12, false), Synthetic: true}); len(res.Entries) != 0 || res.Note == "" {
		t.Fatalf("an invalid timezone must simulate nothing: %+v", res)
	}
}
