package autopilot

import (
	"strings"
	"testing"
	"time"
)

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Skipf("timezone data unavailable: %v", err)
	}
	return loc
}

func tpl(key string) (TemplateInfo, bool) {
	switch key {
	case "KILL_FRENZY", "LONG_RANGE_HUNT", "POWER_HOUR":
		return TemplateInfo{Key: key, DurationHours: 2}, true
	case "FACTION_SHOWDOWN":
		return TemplateInfo{Key: key, DurationHours: 24}, true
	case "WEAPON_CHALLENGE":
		return TemplateInfo{Key: key, DurationHours: 2, NeedsWeapons: true}, true
	}
	return TemplateInfo{}, false
}

// allowed is a gate input that passes; each test breaks one thing.
func allowed() GateInput {
	return GateInput{GlobalStop: No, FlagEnabled: true, ModeText: "AUTOPILOT", Action: ActionDailyBriefing, Enabled: true, Unattended: true,
		PolicyCurrent: true, Operational: true, ServerLinked: true, DestinationSet: true, DestinationPrivate: Yes, Maintenance: No}
}

func TestGateDeniesEverythingItDoesNotKnow(t *testing.T) {
	if d := Authorize(allowed()); !d.Allow {
		t.Fatalf("baseline should pass, got %+v", d)
	}
	// The zero value must deny: an input nobody filled in is never a yes.
	if d := Authorize(GateInput{}); d.Allow || d.Code != DenyStopUnknown {
		t.Fatalf("zero input must deny on the unknown stop, got %+v", d)
	}
	cases := []struct {
		name string
		edit func(*GateInput)
		code string
	}{
		{"global stop wins", func(g *GateInput) { g.GlobalStop = Yes; g.Approved = true }, DenyGlobalStop},
		{"stop unreadable", func(g *GateInput) { g.GlobalStop = Unknown }, DenyStopUnknown},
		{"flag off", func(g *GateInput) { g.FlagEnabled = false }, DenyFlagOff},
		{"unknown mode", func(g *GateInput) { g.ModeText = "TURBO" }, DenyModeUnknown},
		{"empty mode", func(g *GateInput) { g.ModeText = "" }, DenyModeUnknown},
		{"off", func(g *GateInput) { g.ModeText = "OFF" }, DenyModeOff},
		{"observe never acts, even approved", func(g *GateInput) { g.ModeText = "OBSERVE"; g.Approved = true }, DenyObserve},
		{"paused", func(g *GateInput) { g.Paused = true; g.Approved = true }, DenyPaused},
		{"unknown action", func(g *GateInput) { g.Action = "WIPE_SERVER" }, DenyUnknownAction},
		{"advisory action never runs", func(g *GateInput) { g.Action = ActionRaidSettings; g.Approved = true }, DenyAdvisory},
		{"restart never runs", func(g *GateInput) { g.Action = ActionRestartRecovery; g.Approved = true }, DenyAdvisory},
		{"action off", func(g *GateInput) { g.Enabled = false }, DenyActionOff},
		{"policy changed", func(g *GateInput) { g.PolicyCurrent = false }, DenyPolicyChanged},
		{"assisted needs approval", func(g *GateInput) { g.ModeText = "ASSISTED" }, DenyNeedsApproval},
		{"autopilot without the unattended switch", func(g *GateInput) { g.Unattended = false }, DenyNeedsApproval},
		{"not operational", func(g *GateInput) { g.Operational = false }, DenyNotOperational},
		{"no server", func(g *GateInput) { g.ServerLinked = false }, DenyNoServer},
		{"no destination", func(g *GateInput) { g.DestinationSet = false }, DenyNoDestination},
		{"privacy unknown", func(g *GateInput) { g.DestinationPrivate = Unknown }, DenyPrivacyUnknown},
		{"destination public", func(g *GateInput) { g.DestinationPrivate = No }, DenyNotPrivate},
		{"public action in maintenance", func(g *GateInput) { g.Action = ActionRaidReminder; g.Maintenance = Yes }, DenyMaintenance},
		{"public action, maintenance unknown", func(g *GateInput) { g.Action = ActionRaidReminder; g.Maintenance = Unknown }, DenyMaintenanceUnkn},
	}
	for _, c := range cases {
		g := allowed()
		c.edit(&g)
		if d := Authorize(g); d.Allow || d.Code != c.code {
			t.Errorf("%s: got %+v, want deny %s", c.name, d, c.code)
		}
	}
	// Assisted with an approval passes.
	g := allowed()
	g.ModeText, g.Unattended, g.Approved = "ASSISTED", false, true
	if d := Authorize(g); !d.Allow {
		t.Fatalf("assisted + approval should pass, got %+v", d)
	}
}

func TestModeChangeNeedsConfirmationAndRespectsStop(t *testing.T) {
	if _, d := ModeChange(ModeOff, "ASSISTED", "", true, No); d.Allow {
		t.Fatal("assisted without the confirmation word must be refused")
	}
	if m, d := ModeChange(ModeOff, "ASSISTED", "ASSISTED", true, No); !d.Allow || m != ModeAssisted {
		t.Fatalf("got %v %+v", m, d)
	}
	if m, d := ModeChange(ModeOff, "OBSERVE", "", true, No); !d.Allow || m != ModeObserve {
		t.Fatalf("observe needs no confirmation, got %v %+v", m, d)
	}
	if _, d := ModeChange(ModeOff, "AUTOPILOT", "AUTOPILOT", false, No); d.Allow {
		t.Fatal("flag off must refuse")
	}
	if _, d := ModeChange(ModeOff, "AUTOPILOT", "AUTOPILOT", true, Yes); d.Allow {
		t.Fatal("global stop must refuse enabling")
	}
	if _, d := ModeChange(ModeOff, "AUTOPILOT", "AUTOPILOT", true, Unknown); d.Allow {
		t.Fatal("unknown stop must refuse enabling")
	}
	// Switching off always works, even with the stop on and the flag off.
	if m, d := ModeChange(ModeAutopilot, "OFF", "", false, Yes); !d.Allow || m != ModeOff {
		t.Fatalf("off must always be allowed, got %v %+v", m, d)
	}
	if _, d := ModeChange(ModeOff, "whatever", "", true, No); d.Allow {
		t.Fatal("unknown mode must be refused")
	}
}

func TestPresetsEnableNothing(t *testing.T) {
	for _, name := range []string{PresetCompetitive, PresetSurvival, PresetCustom} {
		p, ok := Preset(name)
		if !ok {
			t.Fatalf("preset %s missing", name)
		}
		if p.Briefing.Enabled || p.Panel.Enabled || p.DailyRoutine || p.Briefing.Unattended || p.Panel.Unattended {
			t.Errorf("%s enables something", name)
		}
		for _, e := range p.Events {
			if e.Enabled || e.Unattended {
				t.Errorf("%s: event rule %s is on", name, e.ID)
			}
		}
		for _, w := range p.RaidWindows {
			if w.Enabled || w.ReminderUnattended {
				t.Errorf("%s: raid window %s is on", name, w.ID)
			}
		}
		if _, err := p.Validate(tpl); err != nil {
			t.Errorf("%s does not validate: %v", name, err)
		}
	}
	if _, ok := Preset("SUPREMACY"); ok {
		t.Fatal("no customer-specific preset may exist")
	}
}

func TestPolicyValidation(t *testing.T) {
	ok := Policy{PrivateChannelID: "123456789012345678", Briefing: BriefingPolicy{Enabled: true, LocalTime: "09:00"},
		Events: []EventRule{{ID: "a", Enabled: true, TemplateKey: "KILL_FRENZY", Days: []int{6, 5}, StartLocal: "19:00"}}}
	p, err := ok.Validate(tpl)
	if err != nil {
		t.Fatal(err)
	}
	if p.Schema != PolicySchema || p.Events[0].WindowMinutes != 30 || p.Events[0].DurationMinutes != 120 || p.Events[0].Days[0] != 5 {
		t.Fatalf("not normalised: %+v", p.Events[0])
	}
	bad := []Policy{
		{Schema: 99},
		{Preset: "NOPE"},
		{Briefing: BriefingPolicy{Enabled: true, LocalTime: "09:00"}}, // no private channel
		{PrivateChannelID: "not-a-channel"},                           // not a snowflake
		{ReminderRoute: "KILLFEED"},                                   // not an approved public route
		{Briefing: BriefingPolicy{LocalTime: "25:00"}},                // bad clock
		{Events: []EventRule{{ID: "a", TemplateKey: "NOPE", Days: []int{1}, StartLocal: "10:00"}}},
		{Events: []EventRule{{ID: "a", TemplateKey: "WEAPON_CHALLENGE", Days: []int{1}, StartLocal: "10:00"}}},
		{Events: []EventRule{{ID: "a", TemplateKey: "KILL_FRENZY", Days: []int{}, StartLocal: "10:00"}}},
		{Events: []EventRule{{ID: "a", TemplateKey: "KILL_FRENZY", Days: []int{7}, StartLocal: "10:00"}}},
		{Events: []EventRule{{ID: "a", TemplateKey: "FACTION_SHOWDOWN", Days: []int{1}, StartLocal: "10:00", Unattended: true}}}, // not on the unattended list
		{Events: []EventRule{{ID: "a", TemplateKey: "KILL_FRENZY", Days: []int{1}, StartLocal: "10:00"}, {ID: "a", TemplateKey: "KILL_FRENZY", Days: []int{1}, StartLocal: "11:00"}}},
		{RaidWindows: []RaidWindow{{ID: "w", Days: []int{5}, StartLocal: "18:00", EndLocal: "18:00"}}},
		{RaidWindows: []RaidWindow{{ID: "w", Enabled: true, Days: []int{5}, StartLocal: "18:00", EndLocal: "23:00", ReminderMinutes: []int{60}}}}, // reminders but no route
		{RaidWindows: []RaidWindow{{ID: "w", Days: []int{5}, StartLocal: "18:00", EndLocal: "23:00", ReminderMinutes: []int{1}}}},
	}
	for i, b := range bad {
		if _, err := b.Validate(tpl); err == nil {
			t.Errorf("bad policy %d validated", i)
		}
	}
}

func TestActionEnabled(t *testing.T) {
	p := Policy{ReminderRoute: "EVENTS", Panel: PanelPolicy{Enabled: true}, Briefing: BriefingPolicy{Enabled: true, Unattended: true},
		Events:      []EventRule{{ID: "a", Enabled: true, TemplateKey: "FACTION_SHOWDOWN", Unattended: true}, {ID: "b", Enabled: true, TemplateKey: "KILL_FRENZY", Unattended: true}},
		RaidWindows: []RaidWindow{{ID: "w", Enabled: true, ReminderMinutes: []int{30}}}}
	if on, un := p.ActionEnabled(ActionDailyBriefing, ""); !on || !un {
		t.Fatal("briefing")
	}
	if on, _ := p.ActionEnabled(ActionPanelRepair, ""); on {
		t.Fatal("repair must need its own opt-in")
	}
	if on, un := p.ActionEnabled(ActionRecurringEvent, "a"); !on || un {
		t.Fatal("a template off the unattended list can never be unattended, whatever is stored")
	}
	if on, un := p.ActionEnabled(ActionRecurringEvent, "b"); !on || !un {
		t.Fatal("kill frenzy")
	}
	if on, _ := p.ActionEnabled(ActionRecurringEvent, "missing"); on {
		t.Fatal("unknown rule")
	}
	if on, _ := p.ActionEnabled(ActionRaidSettings, ""); on {
		t.Fatal("advisory actions have no switch")
	}
}

func TestLocalTimeAcrossDaylightSaving(t *testing.T) {
	ny := mustLoc(t, "America/New_York")
	// Spring forward 2027-03-14: 02:30 does not exist; it runs at 03:00 EDT = 07:00 UTC.
	if got := AtLocal(2027, 3, 14, 2*60+30, ny); !got.Equal(time.Date(2027, 3, 14, 7, 0, 0, 0, time.UTC)) {
		t.Fatalf("spring gap: got %s", got)
	}
	// Fall back 2027-11-07: 01:30 happens twice; the first is 01:30 EDT = 05:30 UTC.
	if got := AtLocal(2027, 11, 7, 90, ny); !got.Equal(time.Date(2027, 11, 7, 5, 30, 0, 0, time.UTC)) {
		t.Fatalf("fall repeat: got %s", got)
	}
	// An ordinary time.
	if got := AtLocal(2027, 6, 1, 19*60, ny); !got.Equal(time.Date(2027, 6, 1, 23, 0, 0, 0, time.UTC)) {
		t.Fatalf("ordinary: got %s", got)
	}
	// Midnight.
	if got := AtLocal(2027, 6, 1, 0, ny); !got.Equal(time.Date(2027, 6, 1, 4, 0, 0, 0, time.UTC)) {
		t.Fatalf("midnight: got %s", got)
	}

	// The repeated hour: both 01:30s (05:30 and 06:30 UTC) fall in one occurrence with one key.
	days := []int{0} // Sunday
	first, ok1 := CurrentOccurrence(days, "01:30", 90*time.Minute, ny, time.Date(2027, 11, 7, 5, 35, 0, 0, time.UTC))
	second, ok2 := CurrentOccurrence(days, "01:30", 90*time.Minute, ny, time.Date(2027, 11, 7, 6, 35, 0, 0, time.UTC))
	if !ok1 || !ok2 || first.Date != second.Date || !first.At.Equal(second.At) {
		t.Fatalf("repeated hour must be one occurrence: %+v %+v", first, second)
	}
	if EventKey("r", first.Date) != EventKey("r", second.Date) {
		t.Fatal("keys differ across the repeated hour")
	}

	// The briefing's reported day on the fall-back date is 25 hours long.
	p, ok := BriefingDue("09:00", ny, time.Date(2027, 11, 8, 14, 5, 0, 0, time.UTC))
	if !ok || p.Key != "2027-11-07" || p.To.Sub(p.From) != 25*time.Hour {
		t.Fatalf("briefing period: %+v ok=%v len=%s", p, ok, p.To.Sub(p.From))
	}
	// ...and 23 hours on the spring-forward date.
	p, ok = BriefingDue("09:00", ny, time.Date(2027, 3, 15, 13, 5, 0, 0, time.UTC))
	if !ok || p.Key != "2027-03-14" || p.To.Sub(p.From) != 23*time.Hour {
		t.Fatalf("briefing period: %+v ok=%v len=%s", p, ok, p.To.Sub(p.From))
	}
}

func TestBriefingDueWindowAndNoBacklog(t *testing.T) {
	loc := time.UTC
	if _, ok := BriefingDue("09:00", loc, time.Date(2027, 1, 2, 8, 59, 0, 0, loc)); ok {
		t.Fatal("not due before its time")
	}
	p, ok := BriefingDue("09:00", loc, time.Date(2027, 1, 2, 9, 0, 0, 0, loc))
	if !ok || p.Key != "2027-01-01" {
		t.Fatalf("due at its time for yesterday: %+v", p)
	}
	// After an outage longer than the grace, the briefing is skipped, not delivered stale.
	if _, ok := BriefingDue("09:00", loc, time.Date(2027, 1, 2, 15, 1, 0, 0, loc)); ok {
		t.Fatal("past the grace it must be skipped")
	}
	// A changed schedule keeps the key: it names the reported day, not the send time.
	q, _ := BriefingDue("10:00", loc, time.Date(2027, 1, 2, 10, 0, 0, 0, loc))
	if BriefingKey(q.Key) != BriefingKey(p.Key) {
		t.Fatal("the key must survive a schedule change")
	}
	next, ok := NextBriefing("09:00", loc, time.Date(2027, 1, 2, 9, 30, 0, 0, loc))
	if !ok || !next.Equal(time.Date(2027, 1, 3, 9, 0, 0, 0, loc)) {
		t.Fatalf("next briefing: %s", next)
	}
}

func TestNextOccurrencesPreview(t *testing.T) {
	ny := mustLoc(t, "America/New_York")
	from := time.Date(2027, 6, 2, 12, 0, 0, 0, time.UTC) // a Wednesday
	occ := NextOccurrences([]int{5, 6}, "19:00", ny, from, 3)
	if len(occ) != 3 || occ[0].Date != "2027-06-04" || occ[1].Date != "2027-06-05" || occ[2].Date != "2027-06-11" {
		t.Fatalf("got %+v", occ)
	}
	if len(NextOccurrences([]int{5}, "nope", ny, from, 3)) != 0 {
		t.Fatal("a bad clock gives nothing")
	}
}

func TestQuietHours(t *testing.T) {
	q := QuietHours{Enabled: true, Start: "23:00", End: "08:00"}
	at := func(h int) time.Time { return time.Date(2027, 1, 2, h, 30, 0, 0, time.UTC) }
	if !InQuietHours(q, time.UTC, at(23)) || !InQuietHours(q, time.UTC, at(3)) || InQuietHours(q, time.UTC, at(12)) {
		t.Fatal("overnight span")
	}
	q.Enabled = false
	if InQuietHours(q, time.UTC, at(3)) {
		t.Fatal("disabled")
	}
}

func obsTime(t time.Time) *time.Time { return &t }

func healthy(now time.Time) Evidence {
	slots := 18
	return Evidence{Now: now, Observed: true, InstallationStatus: "READY", ServerLinked: true, WorkerRunning: true, SourceState: "HEALTHY",
		GameState: "ONLINE", FeedState: "RUNNING", LastLogCheckAt: obsTime(now.Add(-30 * time.Second)), LastLogLineAt: obsTime(now.Add(-40 * time.Second)),
		LastKillPostedAt: obsTime(now.Add(-5 * time.Minute)), PlayersKnown: true, PlayersOnline: 12, PlayersAt: obsTime(now.Add(-time.Minute)),
		PlayerSlots: &slots, NitradoReachable: Yes, DiscordConnected: true, Maintenance: No}
}

func TestAssessDistinguishesTheStates(t *testing.T) {
	now := time.Date(2027, 1, 2, 18, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		edit func(*Evidence)
		want string
	}{
		{"healthy", func(e *Evidence) {}, CondHealthy},
		{"empty server", func(e *Evidence) { e.PlayersOnline = 0; e.SourceState = "QUIET" }, CondEmptyServer},
		{"quiet feed", func(e *Evidence) { e.SourceState = "QUIET"; e.FeedState = "QUIET" }, CondQuietFeed},
		{"stale ADM", func(e *Evidence) { e.SourceState = "SOURCE_LAGGING"; e.FeedState = "DEGRADED" }, CondStaleData},
		{"old log check", func(e *Evidence) { e.LastLogCheckAt = obsTime(now.Add(-20 * time.Minute)) }, CondStaleData},
		{"delayed Nitrado", func(e *Evidence) { e.SourceState = "TRANSPORT_ERROR"; e.NitradoReachable = No }, CondProviderFailure},
		{"bot worker stopped", func(e *Evidence) { e.WorkerRunning = false }, CondWorkerIssue},
		{"bot worker stalled", func(e *Evidence) { e.SourceState = "WORKER_STALLED" }, CondWorkerIssue},
		{"scheduled restart", func(e *Evidence) { e.GameState = "RESTARTING" }, CondRestarting},
		{"failed restart", func(e *Evidence) { e.GameState = "DOWN"; e.GameSilentFor = 22 * time.Minute }, CondOutage},
		{"not observed by this process", func(e *Evidence) { e.Observed = false }, CondUnknown},
		{"suspended", func(e *Evidence) { e.InstallationStatus = "SUSPENDED" }, CondNotActive},
	}
	seen := map[string]string{}
	for _, c := range cases {
		e := healthy(now)
		c.edit(&e)
		a := Assess(e)
		if a.Condition != c.want {
			t.Errorf("%s: got %s, want %s", c.name, a.Condition, c.want)
		}
		if a.Headline == "" || a.Advice == "" {
			t.Errorf("%s: no words", c.name)
		}
		seen[a.Condition] = a.Advice
	}
	// The provider and worker cases must never advise a game restart.
	for _, cond := range []string{CondProviderFailure, CondWorkerIssue} {
		if !strings.Contains(seen[cond], "do not restart the game") {
			t.Errorf("%s advice should say not to restart: %q", cond, seen[cond])
		}
	}
}

func TestMissingEvidenceStaysUnknown(t *testing.T) {
	now := time.Date(2027, 1, 2, 18, 0, 0, 0, time.UTC)
	// No reading at all.
	a := Assess(Evidence{Now: now, InstallationStatus: "READY", ServerLinked: true})
	if a.Condition != CondUnknown || a.Players.State != "UNKNOWN" || a.Game.State != "UNKNOWN" || a.Feed.State != "UNKNOWN" {
		t.Fatalf("missing evidence must read unknown: %+v", a)
	}
	if strings.Contains(a.Players.Label, "0") {
		t.Fatalf("an unknown count must not show a zero: %q", a.Players.Label)
	}
	// An old count is labelled old and is not fresh enough to act on.
	e := healthy(now)
	e.PlayersAt = obsTime(now.Add(-30 * time.Minute))
	a = Assess(e)
	if a.PlayersFresh || a.Players.State != "STALE" || a.Players.AsOf == nil {
		t.Fatalf("stale count: %+v", a.Players)
	}
	// A counter with a number but no timestamp is not known.
	e = healthy(now)
	e.PlayersAt = nil
	if a = Assess(e); a.Players.State != "UNKNOWN" || a.PlayersFresh {
		t.Fatalf("count without a time: %+v", a.Players)
	}
	// Game state unknown while the feed works stays unknown, not "online".
	e = healthy(now)
	e.GameState = "UNKNOWN"
	if a = Assess(e); a.Game.State != "UNKNOWN" {
		t.Fatalf("game: %+v", a.Game)
	}
}

func TestRestartAdviceNeverClaimsRecoveryWithoutEvidence(t *testing.T) {
	now := time.Date(2027, 1, 2, 18, 0, 0, 0, time.UTC)
	e := healthy(now)
	e.GameState, e.GameSilentFor = "DOWN", 25*time.Minute
	e.Pending = []PendingOperation{{Kind: "MAP_SWITCH_AWAITING_RESTART", Owner: "map rotation", Detail: "A map switch is waiting for a restart."}}
	r := AssessRestart(e, Assess(e))
	if !r.Applies || r.Recovered || len(r.Blockers) != 1 || r.ManualFlow != "server-restart" {
		t.Fatalf("%+v", r)
	}
	// Unknown is not recovered.
	u := Evidence{Now: now, InstallationStatus: "READY", ServerLinked: true}
	if r := AssessRestart(u, Assess(u)); r.Recovered || r.Applies {
		t.Fatalf("unknown must not read as recovered: %+v", r)
	}
	// Fresh healthy evidence is.
	h := healthy(now)
	if r := AssessRestart(h, Assess(h)); !r.Recovered {
		t.Fatal("fresh healthy evidence is a recovery")
	}
}

func eventInput(now time.Time) EventInput {
	e := healthy(now)
	return EventInput{Now: now, Rule: EventRule{ID: "frenzy", Enabled: true, TemplateKey: "KILL_FRENZY", Days: []int{6}, StartLocal: "19:00",
		WindowMinutes: 60, DurationMinutes: 120, MinPlayers: 8, CooldownHours: 20, Unattended: true},
		Location: time.UTC, TimezoneValid: true, Assessment: Assess(e), Players: 12, Maintenance: No, EventsKnown: true, GuildServers: 1}
}

func TestDecideEvent(t *testing.T) {
	now := time.Date(2027, 1, 2, 19, 10, 0, 0, time.UTC) // a Saturday
	d := DecideEvent(eventInput(now))
	if !d.Create || !d.UnattendedOK || d.Key != "event:frenzy:2027-01-02" || d.Plan.Prizes != [3]int{0, 0, 0} || !d.Plan.GuildWide {
		t.Fatalf("%+v", d)
	}
	if d.Plan.EndsAt.Sub(d.Plan.StartsAt) != 2*time.Hour {
		t.Fatalf("length %s", d.Plan.EndsAt.Sub(d.Plan.StartsAt))
	}
	cases := []struct {
		name string
		edit func(*EventInput)
		skip string
	}{
		{"timezone invalid", func(in *EventInput) { in.TimezoneValid = false }, SkipTimezone},
		{"not due", func(in *EventInput) { in.Now = now.Add(-2 * time.Hour) }, SkipNotDue},
		{"window missed", func(in *EventInput) { in.Now = now.Add(2 * time.Hour) }, SkipNotDue},
		{"first enabled after the start", func(in *EventInput) { in.EnabledAt = now.Add(-5 * time.Minute) }, SkipBeforeEnabled},
		{"maintenance on", func(in *EventInput) { in.Maintenance = Yes }, SkipMaintenance},
		{"maintenance unknown", func(in *EventInput) { in.Maintenance = Unknown }, SkipMaintenanceUnkn},
		{"players low", func(in *EventInput) { in.Players = 3 }, SkipPlayersLow},
		{"players stale", func(in *EventInput) { in.Assessment.PlayersFresh = false }, SkipPlayersStale},
		{"players unknown", func(in *EventInput) { in.Assessment.Players.State = "UNKNOWN" }, SkipPlayersUnknown},
		{"server not healthy", func(in *EventInput) { in.Assessment.Condition = CondProviderFailure }, SkipNotHealthy},
		{"events unreadable", func(in *EventInput) { in.EventsKnown = false }, SkipEventsUnknown},
		{"conflict", func(in *EventInput) {
			in.Events = []ExistingEvent{{ID: 9, Name: "Sniper Weekend", Status: "ACTIVE", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)}}
		}, SkipEventConflict},
		{"cooldown", func(in *EventInput) { in.LastRunAt = now.Add(-3 * time.Hour) }, SkipCooldown},
		{"max runs", func(in *EventInput) { in.Rule.MaxRuns = 2; in.Runs = 2 }, SkipMaxRuns},
		{"server count unknown", func(in *EventInput) { in.GuildServers = 0 }, SkipScopeAmbiguous},
	}
	for _, c := range cases {
		in := eventInput(now)
		c.edit(&in)
		got := DecideEvent(in)
		if got.Create || got.Skip != c.skip || got.Reason == "" {
			t.Errorf("%s: got create=%v skip=%s reason=%q, want %s", c.name, got.Create, got.Skip, got.Reason, c.skip)
		}
	}
	// Several servers in one Discord server: it can be proposed, never unattended.
	in := eventInput(now)
	in.GuildServers = 2
	if got := DecideEvent(in); !got.Create || got.UnattendedOK || !strings.Contains(got.Reason, "2 servers") {
		t.Fatalf("shared guild: %+v", got)
	}
	// A scheduled event that does not overlap is not a conflict.
	in = eventInput(now)
	in.Events = []ExistingEvent{{ID: 9, Name: "Later", Status: "SCHEDULED", StartsAt: now.Add(3 * time.Hour), EndsAt: now.Add(5 * time.Hour)}}
	if got := DecideEvent(in); !got.Create {
		t.Fatalf("non-overlapping event blocked: %+v", got)
	}
}

func TestVerifyEventPlan(t *testing.T) {
	now := time.Date(2027, 1, 2, 19, 10, 0, 0, time.UTC)
	plan := DecideEvent(eventInput(now)).Plan
	if err := VerifyEventPlan(plan, "KILL_FRENZY", [3]int{0, 0, 0}, plan.StartsAt, plan.EndsAt); err != nil {
		t.Fatal(err)
	}
	// Template-derived points must be caught.
	if err := VerifyEventPlan(plan, "KILL_FRENZY", [3]int{1000, 500, 250}, plan.StartsAt, plan.EndsAt); err == nil {
		t.Fatal("inherited template prizes must fail verification")
	}
	if err := VerifyEventPlan(plan, "SNIPER_WEEKEND", [3]int{0, 0, 0}, plan.StartsAt, plan.EndsAt); err == nil {
		t.Fatal("wrong template")
	}
	if err := VerifyEventPlan(plan, "KILL_FRENZY", [3]int{0, 0, 0}, plan.StartsAt, plan.EndsAt.Add(time.Hour)); err == nil {
		t.Fatal("wrong end")
	}
}

func TestRemindersNoBackfillQuietHoursAndMaintenance(t *testing.T) {
	w := RaidWindow{ID: "wk", Enabled: true, Label: "Weekend raids", Days: []int{6}, StartLocal: "18:00", EndLocal: "23:00", ReminderMinutes: []int{60, 15}}
	start := time.Date(2027, 1, 2, 18, 0, 0, 0, time.UTC)
	find := func(ds []ReminderDecision, m int) ReminderDecision {
		for _, d := range ds {
			if d.MinutesBefore == m {
				return d
			}
		}
		t.Fatalf("no decision for %d in %+v", m, ds)
		return ReminderDecision{}
	}
	// On time.
	ds := DecideReminders(w, QuietHours{}, time.UTC, true, No, time.Time{}, start.Add(-60*time.Minute))
	if d := find(ds, 60); !d.Send || d.Key != "raid-reminder:wk:2027-01-02:60" {
		t.Fatalf("%+v", d)
	}
	if d := find(ds, 15); d.Send || d.Skip != RemindNotDue {
		t.Fatalf("%+v", d)
	}
	// After downtime both are overdue: the old one is dropped, at most one goes out.
	ds = DecideReminders(w, QuietHours{}, time.UTC, true, No, time.Time{}, start.Add(-10*time.Minute))
	if d := find(ds, 60); d.Send || d.Skip != RemindMissed || !d.Final {
		t.Fatalf("old reminder must be dropped: %+v", d)
	}
	if d := find(ds, 15); !d.Send {
		t.Fatalf("the current reminder still goes: %+v", d)
	}
	sent := 0
	for _, d := range ds {
		if d.Send {
			sent++
		}
	}
	if sent != 1 {
		t.Fatalf("sent %d", sent)
	}
	// Maintenance holds it; when maintenance ends past the grace, it is dropped, not dumped.
	ds = DecideReminders(w, QuietHours{}, time.UTC, true, Yes, time.Time{}, start.Add(-60*time.Minute))
	if d := find(ds, 60); d.Send || d.Skip != RemindMaintenance || d.Final {
		t.Fatalf("%+v", d)
	}
	ds = DecideReminders(w, QuietHours{}, time.UTC, true, No, time.Time{}, start.Add(-40*time.Minute))
	if d := find(ds, 60); d.Send || d.Skip != RemindMissed {
		t.Fatalf("after maintenance: %+v", d)
	}
	ds = DecideReminders(w, QuietHours{}, time.UTC, true, Unknown, time.Time{}, start.Add(-60*time.Minute))
	if d := find(ds, 60); d.Send || d.Skip != RemindMaintUnkn {
		t.Fatalf("%+v", d)
	}
	// Quiet hours.
	ds = DecideReminders(w, QuietHours{Enabled: true, Start: "16:00", End: "17:30"}, time.UTC, true, No, time.Time{}, start.Add(-60*time.Minute))
	if d := find(ds, 60); d.Send || d.Skip != RemindQuiet {
		t.Fatalf("%+v", d)
	}
	// First enabled after the reminder was due: never replayed.
	ds = DecideReminders(w, QuietHours{}, time.UTC, true, No, start.Add(-58*time.Minute), start.Add(-57*time.Minute))
	if d := find(ds, 60); d.Send || d.Skip != RemindBeforeOn {
		t.Fatalf("%+v", d)
	}
	// Bad timezone.
	if ds = DecideReminders(w, QuietHours{}, nil, false, No, time.Time{}, start); len(ds) != 1 || ds[0].Skip != RemindTimezone {
		t.Fatalf("%+v", ds)
	}
	// The approved text never claims raiding is on.
	title, body := ReminderText("SUPREMACY®", find(DecideReminders(w, QuietHours{}, time.UTC, true, No, time.Time{}, start.Add(-60*time.Minute)), 60).Window)
	for _, s := range []string{title, body} {
		l := strings.ToLower(s)
		if strings.Contains(l, "enabled") || strings.Contains(l, "raiding is on") || strings.Contains(s, "@") {
			t.Fatalf("reminder text claims too much or mentions: %q", s)
		}
	}
}

func TestWindowAcrossMidnight(t *testing.T) {
	w := RaidWindow{ID: "late", Days: []int{5}, StartLocal: "22:00", EndLocal: "02:00"}
	now := time.Date(2027, 1, 2, 0, 30, 0, 0, time.UTC) // Saturday 00:30, inside Friday's window
	occ := NextWindows(w, time.UTC, now, 1)
	if len(occ) != 1 || occ[0].Date != "2027-01-01" || !occ[0].EndsAt.Equal(time.Date(2027, 1, 2, 2, 0, 0, 0, time.UTC)) {
		t.Fatalf("%+v", occ)
	}
}

func TestRaidChecklist(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	w := RaidWindow{ID: "wk", Enabled: true, Label: "Weekend raids", Days: []int{6}, StartLocal: "18:00", EndLocal: "23:00", ReminderMinutes: []int{60}}
	occ := NextWindows(w, time.UTC, now, 1)[0]
	restart := occ.StartsAt.Add(time.Hour)
	state := func(items []CheckItem, key string) string {
		for _, i := range items {
			if i.Key == key {
				return i.State
			}
		}
		return "MISSING"
	}
	items := RaidChecklist(ChecklistInput{Now: now, Window: w, Occurrence: &occ, TimezoneName: "UTC", TimezoneValid: true, ReminderRoute: "EVENTS",
		RouteChannelSet: true, Maintenance: No, NextRestartAt: &restart, SwitchesChecked: true,
		Switches: []GameSwitch{{ID: "disable_base_damage", Label: "Base damage", Supported: true, Known: true, Enabled: true},
			{ID: "disable_container_damage", Label: "Container damage", Supported: false}},
		Pending: []PendingOperation{{Kind: "MAP_SWITCH", Owner: "map rotation", Detail: "A map switch is pending."}}})
	want := map[string]string{"timezone": CheckOK, "notices": CheckOK, "maintenance": CheckOK, "restart": CheckWarn, "pending:MAP_SWITCH": CheckBlocked,
		"switch:disable_base_damage": CheckWarn, "switch:disable_container_damage": CheckBlocked, "verify": CheckManual, "restore": CheckManual}
	for k, v := range want {
		if got := state(items, k); got != v {
			t.Errorf("%s: got %s, want %s", k, got, v)
		}
	}
	// Nothing read: everything unknown stays unknown, and manual verification is always there.
	items = RaidChecklist(ChecklistInput{Now: now, Window: w, Occurrence: &occ, TimezoneValid: false})
	if state(items, "timezone") != CheckBlocked || state(items, "switches") != CheckUnknown || state(items, "maintenance") != CheckUnknown ||
		state(items, "restart") != CheckUnknown || state(items, "verify") != CheckManual {
		t.Fatalf("%+v", items)
	}
	for _, i := range items {
		if strings.Contains(strings.ToLower(i.Detail), "raiding enabled") {
			t.Fatalf("the checklist must not claim raiding is enabled: %q", i.Detail)
		}
	}
}

func TestApprovalIsBoundAndSingleUse(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	fp := Fingerprint(7, ActionDailyBriefing, "briefing:2027-01-01", map[string]any{"channel": "1"})
	if fp == Fingerprint(8, ActionDailyBriefing, "briefing:2027-01-01", map[string]any{"channel": "1"}) {
		t.Fatal("the fingerprint must bind the installation")
	}
	if fp == Fingerprint(7, ActionDailyBriefing, "briefing:2027-01-01", map[string]any{"channel": "2"}) {
		t.Fatal("the fingerprint must bind the payload")
	}
	ok := ApprovalInput{Now: now, Status: ProposalOpen, Fingerprint: fp, ExpiresAt: now.Add(time.Hour), PolicyVersion: 3, GivenFingerprint: fp, CurrentPolicyVersion: 3}
	if d := CheckApproval(ok); !d.Allow {
		t.Fatalf("%+v", d)
	}
	cases := []struct {
		name string
		edit func(*ApprovalInput)
		code string
	}{
		{"second approval", func(a *ApprovalInput) { a.Status = ProposalApproved }, ApproveDecided},
		{"replay after done", func(a *ApprovalInput) { a.Status = ProposalDone }, ApproveDecided},
		{"rejected", func(a *ApprovalInput) { a.Status = ProposalRejected }, ApproveDecided},
		{"expired", func(a *ApprovalInput) { a.ExpiresAt = now }, ApproveExpired},
		{"stale button", func(a *ApprovalInput) { a.GivenFingerprint = "old" }, ApproveMismatch},
		{"no fingerprint", func(a *ApprovalInput) { a.GivenFingerprint = "" }, ApproveMismatch},
		{"policy edited", func(a *ApprovalInput) { a.CurrentPolicyVersion = 4 }, ApproveStale},
	}
	for _, c := range cases {
		a := ok
		c.edit(&a)
		if d := CheckApproval(a); d.Allow || d.Code != c.code {
			t.Errorf("%s: got %+v", c.name, d)
		}
	}
}

func TestBriefingOmitsOrLabelsWhatWasNotMeasured(t *testing.T) {
	f := BriefingFacts{ServerName: "SUPREMACY®", Period: BriefingPeriod{Key: "2027-01-01"}, Kills: Measured(41), ActivePlayers: Measured(23)}
	text := ""
	for _, s := range BriefingSections(f) {
		text += s.Title + "\n" + s.Body + "\n"
	}
	for _, want := range []string{"Peak online: not measured", "New players: not measured", "Kills: 41", "No faction standings available.", "Rewards confirmed\nNot measured.", "Nothing open."} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Peak online: 0") {
		t.Fatal("an unmeasured peak must not print as zero")
	}
	f.FactionMetric, f.FactionsAllTime, f.Factions = "kills", true, []Standing{{"Wolves", 30}, {"Ravens", 11}}
	found := false
	for _, s := range BriefingSections(f) {
		found = found || s.Title == "Factions by kills (all time)"
	}
	if !found {
		t.Fatal("standings must name their metric and their window")
	}
	if BriefingTitle(f) != "Daily briefing · SUPREMACY® · 2027-01-01" {
		t.Fatal(BriefingTitle(f))
	}
}

func TestPanelHashOnlyChangesWithContent(t *testing.T) {
	v := PanelView{ServerName: "SUPREMACY®", State: "ASSISTED", Game: "Game online", Players: "12/18 players", Feed: "Feed current",
		Next: "Raid reminder at 6:30 PM", NeedsYou: "Review weekend settings before restart", Completed: "Daily report delivered"}
	if PanelHash(v) != PanelHash(v) {
		t.Fatal("unstable")
	}
	lines := PanelLines(v)
	if lines[0] != "Game online · 12/18 players · Feed current" || !strings.HasPrefix(lines[1], "Next · ") || !strings.HasPrefix(lines[2], "Needs you · ") {
		t.Fatalf("reading order: %q", lines)
	}
	w := v
	w.Players = "13/18 players"
	if PanelHash(v) == PanelHash(w) {
		t.Fatal("content change must change the hash")
	}
	if StateLabel("PAUSED") != "Paused" || StateLabel("???") != "Unknown" {
		t.Fatal("labels")
	}
}

func TestSuggestionsNeedReliableHistory(t *testing.T) {
	pol := SuggestionPolicy{LowPopulation: true, PeakHourEvents: true, DominantFaction: true, Economy: true}
	out := Suggest(SuggestInput{Policy: pol, Hours: []HourSample{{Day: "2027-01-01", Hour: 20, Peak: 3}}})
	if len(out) != 4 {
		t.Fatalf("%d", len(out))
	}
	for _, s := range out {
		if s.Available {
			t.Errorf("%s available on one hour of history", s.Kind)
		}
		if s.Threshold == "" || s.Sample == "" || s.Cooldown == "" || s.Detail == "" {
			t.Errorf("%s must explain threshold, sample and cooldown: %+v", s.Kind, s)
		}
	}
	var hours []HourSample
	for d := 1; d <= 8; d++ {
		for h := 12; h < 24; h++ {
			peak := 2
			if h == 20 {
				peak = 14
			}
			hours = append(hours, HourSample{Day: time.Date(2027, 1, d, 0, 0, 0, 0, time.UTC).Format("2006-01-02"), Hour: h, Peak: peak})
		}
	}
	out = Suggest(SuggestInput{Policy: pol, Hours: hours, FactionDays: 8, FactionKills: []Standing{{"Wolves", 80}, {"Ravens", 20}}})
	byKind := map[string]Suggestion{}
	for _, s := range out {
		byKind[s.Kind] = s
	}
	if s := byKind["PEAK_HOUR_EVENT"]; !s.Available || !strings.Contains(s.Detail, "20:00") {
		t.Fatalf("%+v", s)
	}
	if s := byKind["DOMINANT_FACTION"]; !s.Available || !strings.Contains(s.Detail, "Wolves has 80%") {
		t.Fatalf("%+v", s)
	}
	if s := byKind["LOW_POPULATION"]; !s.Available {
		t.Fatalf("%+v", s)
	}
	if s := byKind["ECONOMY"]; s.Available {
		t.Fatal("economy has no baseline and must say so")
	}
	if len(Suggest(SuggestInput{Hours: hours})) != 0 {
		t.Fatal("nothing is suggested unless opted in")
	}
}

func TestSimulate(t *testing.T) {
	pol := Policy{Briefing: BriefingPolicy{Enabled: true, LocalTime: "09:00", Unattended: true}, ReminderRoute: "EVENTS",
		Events: []EventRule{{ID: "frenzy", Enabled: true, TemplateKey: "KILL_FRENZY", Days: []int{6}, StartLocal: "19:00", WindowMinutes: 60,
			DurationMinutes: 120, MinPlayers: 8, Unattended: true}},
		RaidWindows: []RaidWindow{{ID: "wk", Enabled: true, Days: []int{6}, StartLocal: "21:00", EndLocal: "23:00", ReminderMinutes: []int{60}}}}
	var obs []Observation
	day := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC) // Saturday
	for m := 0; m < 24*60; m += 10 {
		at := day.Add(time.Duration(m) * time.Minute)
		players := 3
		if at.Hour() == 19 && at.Minute() >= 30 {
			players = 11
		}
		obs = append(obs, Observation{At: at, PlayersKnown: true, Players: players})
	}
	count := func(r SimResult, a Action, outcome string) int {
		n := 0
		for _, e := range r.Entries {
			if e.Action == a && e.Outcome == outcome {
				n++
			}
		}
		return n
	}
	r := Simulate(SimInput{Policy: pol, Mode: ModeAutopilot, Location: time.UTC, TimezoneValid: true, GuildServers: 1, Observations: obs})
	if !r.Sufficient || count(r, ActionRecurringEvent, "WOULD_RUN") != 1 || count(r, ActionDailyBriefing, "WOULD_RUN") != 1 {
		t.Fatalf("autopilot: %+v", r.Entries)
	}
	// The reminder has no unattended switch, so Autopilot mode would propose it.
	if count(r, ActionRaidReminder, "WOULD_PROPOSE") != 1 {
		t.Fatalf("reminder: %+v", r.Entries)
	}
	// Observe would only advise; Assisted would propose.
	r = Simulate(SimInput{Policy: pol, Mode: ModeObserve, Location: time.UTC, TimezoneValid: true, GuildServers: 1, Observations: obs})
	if count(r, ActionRecurringEvent, "ADVISORY") != 1 || count(r, ActionRecurringEvent, "WOULD_RUN") != 0 {
		t.Fatalf("observe: %+v", r.Entries)
	}
	// Two servers in the guild: never unattended.
	r = Simulate(SimInput{Policy: pol, Mode: ModeAutopilot, Location: time.UTC, TimezoneValid: true, GuildServers: 2, Observations: obs})
	if count(r, ActionRecurringEvent, "WOULD_RUN") != 0 || count(r, ActionRecurringEvent, "WOULD_PROPOSE") != 1 {
		t.Fatalf("shared guild: %+v", r.Entries)
	}
	// Unknown player counts are not zero and not enough: the occurrence is skipped with the reason.
	var unknown []Observation
	for _, o := range obs {
		o.PlayersKnown = false
		unknown = append(unknown, o)
	}
	r = Simulate(SimInput{Policy: pol, Mode: ModeAutopilot, Location: time.UTC, TimezoneValid: true, GuildServers: 1, Observations: unknown})
	if count(r, ActionRecurringEvent, "WOULD_RUN") != 0 || count(r, ActionRecurringEvent, "WOULD_SKIP") != 1 {
		t.Fatalf("unknown players: %+v", r.Entries)
	}
	// Insufficient history is said, not hidden.
	r = Simulate(SimInput{Policy: pol, Mode: ModeAutopilot, Location: time.UTC, TimezoneValid: true, GuildServers: 1, Observations: obs[:5]})
	if r.Sufficient || !strings.Contains(r.Note, "Only 5 recorded hours") {
		t.Fatalf("%+v", r)
	}
	r = Simulate(SimInput{Policy: pol, Mode: ModeAutopilot, Location: time.UTC, TimezoneValid: true})
	if r.Sufficient || len(r.Entries) != 0 || r.Note == "" {
		t.Fatalf("%+v", r)
	}
	if r = Simulate(SimInput{Policy: pol, Mode: ModeAutopilot}); r.Note == "" || len(r.Entries) != 0 {
		t.Fatal("no timezone, no schedule")
	}
}

func TestBusinessKeysAreStable(t *testing.T) {
	if BriefingKey("2027-01-01") != "briefing:2027-01-01" || EventKey("a", "2027-01-01") != "event:a:2027-01-01" ||
		ReminderKey("w", "2027-01-01", 15) != "raid-reminder:w:2027-01-01:15" || PanelPostKey(0) != "panel:post:0" {
		t.Fatal("business keys are a stored contract and must not change")
	}
}
