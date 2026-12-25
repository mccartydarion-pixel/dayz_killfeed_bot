//go:build integration

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yourname/dayz-killfeed/internal/autopilot"
	"github.com/yourname/dayz-killfeed/internal/permissions"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// PH16 (production hardening, phase 8): Observe and stop behavior, exercised locally before any
// pilot. Same disposable database and the same fakes as autopilot_integration_test.go; nothing
// here can reach Discord or Nitrado. Fixture names, fixture channels and a fixture zone only.

// --- what was written, and what was called -----------------------------------------------------------------------

// ph16Writes reports which tables of the whole database were written between two moments: rows
// inserted or updated (their xmin is newer than the mark) and rows removed (the count fell).
type ph16Writes struct {
	t      *testing.T
	pool   *pgxpool.Pool
	tables []string
	mark   int64
	counts map[string]int64
}

func ph16TrackWrites(t *testing.T, pool *pgxpool.Pool) *ph16Writes {
	t.Helper()
	ctx := context.Background()
	p := &ph16Writes{t: t, pool: pool, counts: map[string]int64{}}
	rows, err := pool.Query(ctx, `SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relkind='r' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		p.tables = append(p.tables, name)
	}
	rows.Close()
	if len(p.tables) < 50 {
		t.Fatalf("only %d tables found; the tracker is not looking at the application schema", len(p.tables))
	}
	for _, tbl := range p.tables {
		var n int64
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM "`+tbl+`"`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		p.counts[tbl] = n
	}
	if err := pool.QueryRow(ctx, `SELECT pg_current_xact_id()::text::bigint`).Scan(&p.mark); err != nil {
		t.Fatal(err)
	}
	if p.mark >= 1<<31 {
		t.Fatalf("transaction id %d is too high for this comparison; recreate the disposable database", p.mark)
	}
	return p
}

// changed returns, per written table, how many rows were inserted or updated and how the row
// count moved.
func (p *ph16Writes) changed() map[string]string {
	p.t.Helper()
	ctx := context.Background()
	out := map[string]string{}
	for _, tbl := range p.tables {
		var total, touched int64
		if err := p.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE xmin::text::bigint > $1) FROM "`+tbl+`"`, p.mark).Scan(&total, &touched); err != nil {
			p.t.Fatal(err)
		}
		if touched > 0 || total != p.counts[tbl] {
			out[tbl] = fmt.Sprintf("%d written, rows %d->%d", touched, p.counts[tbl], total)
		}
	}
	return out
}

func ph16Tables(changed map[string]string) []string {
	out := make([]string, 0, len(changed))
	for k := range changed {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ph16Calls records every call Autopilot makes to the outside, in order.
type ph16Calls struct {
	mu    sync.Mutex
	lines []string
}

func (c *ph16Calls) add(s string) { c.mu.Lock(); c.lines = append(c.lines, s); c.mu.Unlock() }

func (c *ph16Calls) len() int { c.mu.Lock(); defer c.mu.Unlock(); return len(c.lines) }

func (c *ph16Calls) since(n int) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.lines[n:]...)
}

// ph16Discord is the fake Discord with its calls written to the shared order log.
type ph16Discord struct {
	inner *fakeAutopilotDiscord
	calls *ph16Calls
}

func (d *ph16Discord) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, o ...discordgo.RequestOption) (*discordgo.Message, error) {
	d.calls.add("send " + channelID)
	return d.inner.ChannelMessageSendComplex(channelID, data, o...)
}

func (d *ph16Discord) ChannelMessageEditComplex(m *discordgo.MessageEdit, o ...discordgo.RequestOption) (*discordgo.Message, error) {
	d.calls.add("edit " + m.Channel + " " + m.ID)
	return d.inner.ChannelMessageEditComplex(m, o...)
}

func (d *ph16Discord) ChannelMessages(channelID string, limit int, before, after, around string, o ...discordgo.RequestOption) ([]*discordgo.Message, error) {
	d.calls.add("read " + channelID)
	return d.inner.ChannelMessages(channelID, limit, before, after, around, o...)
}

type ph16World struct {
	*autopilotWorld
	calls *ph16Calls
	// lastEdit is the last edit Autopilot sent, whole.
	lastEdit *discordgo.MessageEdit
}

func newPH16World(t *testing.T) *ph16World {
	t.Helper()
	w := &ph16World{autopilotWorld: newAutopilotWorld(t), calls: &ph16Calls{}}
	// These tests press the mode and pause buttons more often than a person would.
	w.a.saasAdminActionLimiter = newSaaSRateLimiter(time.Hour, 100000)
	w.a.saasAdminReadLimiter = newSaaSRateLimiter(time.Hour, 100000)
	d := &ph16Discord{inner: w.fake, calls: w.calls}
	w.a.autopilotHooks.messenger = func() autopilotMessenger { return ph16EditSpy{ph16Discord: d, w: w} }
	w.a.autopilotHooks.private = func(_ context.Context, guild, channel string) (autopilot.Tri, string) {
		w.mu.Lock()
		state := w.private
		w.mu.Unlock()
		w.calls.add("private " + guild + " " + channel)
		return state, "test"
	}
	w.a.autopilotHooks.gameSettings = nil // no test here may read Nitrado; a call would fail on the missing client
	return w
}

type ph16EditSpy struct {
	*ph16Discord
	w *ph16World
}

func (s ph16EditSpy) ChannelMessageEditComplex(m *discordgo.MessageEdit, o ...discordgo.RequestOption) (*discordgo.Message, error) {
	s.w.mu.Lock()
	s.w.lastEdit = m
	s.w.mu.Unlock()
	return s.ph16Discord.ChannelMessageEditComplex(m, o...)
}

// worker is a bot process started now: a new App value with nothing in memory, over the same
// database, the same fake Discord and the same clock.
func (w *ph16World) worker() *App {
	a := w.a
	return &App{Config: a.Config, DB: a.DB, Autopilot: a.Autopilot, Events: a.Events, Upgrades: a.Upgrades, AdminAudit: a.AdminAudit, autopilotHooks: a.autopilotHooks}
}

func (w *ph16World) setPrivate(state autopilot.Tri) { w.mu.Lock(); w.private = state; w.mu.Unlock() }

func (w *ph16World) setEvidence(fn func(time.Time) autopilot.Evidence) {
	w.mu.Lock()
	w.evidence[w.f.InstallationID] = fn
	w.mu.Unlock()
}

func (w *ph16World) policyRow() map[string]any {
	w.t.Helper()
	var raw []byte
	if err := w.a.DB.Pool.QueryRow(context.Background(), `SELECT to_jsonb(p) FROM autopilot_policies p WHERE installation_id=$1`, w.f.InstallationID).Scan(&raw); err != nil {
		w.t.Fatal(err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		w.t.Fatal(err)
	}
	return out
}

func ph16ChangedColumns(before, after map[string]any) []string {
	var out []string
	for k, v := range after {
		if fmt.Sprint(before[k]) != fmt.Sprint(v) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func (w *ph16World) rowsFor(table string) int {
	return w.count(`SELECT COUNT(*) FROM `+table+` WHERE installation_id=$1`, w.f.InstallationID)
}

// ph16Evidence writes a file into the evidence folder when PH16_EVIDENCE_DIR names one.
func ph16Evidence(t *testing.T, name, body string) {
	t.Helper()
	dir := os.Getenv("PH16_EVIDENCE_DIR")
	if dir == "" {
		return
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatalf("evidence %s: %v", name, err)
	}
}

// --- the fixture week ---------------------------------------------------------------------------------------------

// The week runs from Thursday 5 March 2026 00:00 to Thursday 12 March 00:00 in the fixture
// zone, which moves its clocks forward on Sunday 8 March (02:00 becomes 03:00).
const ph16WeekStart = "2026-03-05 00:00"

const ph16Step = 5 * time.Minute

func ph16WeekPolicy() autopilot.Policy {
	p, _ := autopilot.Preset(autopilot.PresetCustom)
	p.PrivateChannelID = apStaffChannel
	p.ReminderRoute = "EVENTS"
	p.Briefing = autopilot.BriefingPolicy{Enabled: true, LocalTime: "09:00", Unattended: true}
	p.Panel = autopilot.PanelPolicy{Enabled: true, Repair: true, Unattended: true}
	p.Events = []autopilot.EventRule{
		// 02:30 does not exist on 8 March: that day the rule starts at 03:00.
		{ID: "nightly", Enabled: true, TemplateKey: "KILL_FRENZY", Days: []int{0, 1, 2, 3, 4, 5, 6}, StartLocal: "02:30", WindowMinutes: 30, DurationMinutes: 60, MinPlayers: 4, Unattended: true},
		{ID: "friday-frenzy", Enabled: true, TemplateKey: "KILL_FRENZY", Days: []int{5}, StartLocal: "19:00", WindowMinutes: 30, DurationMinutes: 60, MinPlayers: 8, Announce: true, Unattended: true},
	}
	p.RaidWindows = []autopilot.RaidWindow{{ID: "weekend-raids", Enabled: true, Label: "Weekend raids", Days: []int{5, 6}, StartLocal: "18:00", EndLocal: "23:00",
		ReminderMinutes: []int{60, 15}, ReminderUnattended: true}}
	return p
}

// ph16WeekEvidence is the same game for every run of the week: healthy with 12 players, except
//
//	Sat 7 Mar 02:00-04:00  the player count is an old reading (stale evidence)
//	Sat 7 Mar 16:30-17:20  maintenance mode is on
//	Mon 9 Mar 02:00-04:00  this process has no reading of the server at all
//	Wed 11 Mar 02:25-02:40 the game is restarting on schedule
func ph16WeekEvidence(loc *time.Location) func(time.Time) autopilot.Evidence {
	between := func(l time.Time, day int, from, to string) bool {
		hm := l.Format("15:04")
		return l.Day() == day && hm >= from && hm < to
	}
	return func(now time.Time) autopilot.Evidence {
		l := now.In(loc)
		e := apHealthy(12)(now)
		switch {
		case between(l, 7, "02:00", "04:00"):
			old := now.Add(-20 * time.Minute)
			e.PlayersAt = &old
		case between(l, 7, "16:30", "17:20"):
			e.Maintenance = autopilot.Yes
		case between(l, 9, "02:00", "04:00"):
			return autopilot.Evidence{Now: now, InstallationStatus: repository.InstallationReady, ServerLinked: true, Maintenance: autopilot.No}
		case between(l, 11, "02:25", "02:40"):
			e.GameState = "RESTARTING"
		}
		return e
	}
}

// ph16BotDown is the bot's own restart: no evaluation from Tuesday 10 March 08:50 to 09:10, and
// a new process afterwards. The daily briefing falls due at 09:00, inside it.
func ph16BotDown(l time.Time) bool {
	hm := l.Format("15:04")
	return l.Day() == 10 && hm >= "08:50" && hm < "09:10"
}

// runWeek evaluates the installation every five minutes for the seven days. each is called
// after every evaluation.
func (w *ph16World) runWeek(each func(now time.Time, restarted bool)) {
	w.t.Helper()
	start := w.at(ph16WeekStart)
	app, wasDown, restarted := w.a, false, false
	for now := start; now.Before(start.Add(7 * 24 * time.Hour)); now = now.Add(ph16Step) {
		if ph16BotDown(now.In(w.loc)) {
			wasDown = true
			continue
		}
		if wasDown && !restarted {
			app, restarted = w.worker(), true
		}
		w.setNow(now)
		app.autopilotEvaluate(context.Background(), w.target(), now)
		if each != nil {
			each(now, restarted)
		}
	}
}

var ph16Minutes = regexp.MustCompile(` in (\d+) minutes$`)

// ph16Key is the business key of the logical effect one "Next" line announces.
func ph16Key(u autopilotUpcomingDTO, loc *time.Location) (action, key string) {
	switch autopilot.Action(u.Action) {
	case autopilot.ActionDailyBriefing:
		l := u.At.In(loc)
		day := time.Date(l.Year(), l.Month(), l.Day()-1, 12, 0, 0, 0, loc)
		return u.Action, autopilot.BriefingKey(day.Format("2006-01-02"))
	case autopilot.ActionRecurringEvent:
		return u.Action, autopilot.EventKey(u.Ref, autopilot.LocalDate(u.At, loc))
	case autopilot.ActionRaidReminder:
		m := ph16Minutes.FindStringSubmatch(u.Title)
		if m == nil {
			return u.Action, "unparsed:" + u.Title
		}
		minutes, _ := strconv.Atoi(m[1])
		return u.Action, autopilot.ReminderKey(u.Ref, autopilot.LocalDate(u.At.Add(time.Duration(minutes)*time.Minute), loc), minutes)
	}
	return u.Action, ""
}

type ph16Outcome struct {
	status string // DONE, SKIPPED or NONE (no effect row)
	at     string // local "Mon 15:04" of the effect; "" for NONE
	reason string // must appear in the recorded reason, for anything but an on-time DONE
}

// ph16WeekOracle is what must happen in the fixture week with everything allowed to run by
// itself, written down before the run. "Next" announces every line; the three that do not run
// and the two that run late are the differences the pilot must expect and explain.
var ph16WeekOracle = map[string]ph16Outcome{
	"briefing:2026-03-04":                       {"DONE", "Thu 09:00", ""},
	"briefing:2026-03-05":                       {"DONE", "Fri 09:00", ""},
	"briefing:2026-03-06":                       {"DONE", "Sat 09:00", ""},
	"briefing:2026-03-07":                       {"DONE", "Sun 09:00", ""},
	"briefing:2026-03-08":                       {"DONE", "Mon 09:00", ""},
	"briefing:2026-03-09":                       {"DONE", "Tue 09:10", ""}, // the bot was down at 09:00; sent once after its restart
	"briefing:2026-03-10":                       {"DONE", "Wed 09:00", ""},
	"event:nightly:2026-03-05":                  {"DONE", "Thu 02:30", ""},
	"event:nightly:2026-03-06":                  {"DONE", "Fri 02:30", ""},
	"event:nightly:2026-03-07":                  {"NONE", "", "player count is too old"},
	"event:nightly:2026-03-08":                  {"DONE", "Sun 03:00", ""}, // 02:30 does not exist that day
	"event:nightly:2026-03-09":                  {"NONE", "", "not confirmed healthy"},
	"event:nightly:2026-03-10":                  {"DONE", "Tue 02:30", ""},
	"event:nightly:2026-03-11":                  {"DONE", "Wed 02:40", ""}, // held while the game restarted
	"event:friday-frenzy:2026-03-06":            {"DONE", "Fri 19:00", ""},
	"raid-reminder:weekend-raids:2026-03-06:60": {"DONE", "Fri 17:00", ""},
	"raid-reminder:weekend-raids:2026-03-06:15": {"DONE", "Fri 17:45", ""},
	"raid-reminder:weekend-raids:2026-03-07:60": {"SKIPPED", "Sat 17:15", "old reminders are not sent late"}, // maintenance until past its grace
	"raid-reminder:weekend-raids:2026-03-07:15": {"DONE", "Sat 17:45", ""},
}

// --- a fresh installation: Off, then Observe, with no panel -------------------------------------------------------

func TestPH16FreshInstallationOffThenObserveForSevenDays(t *testing.T) {
	w := newPH16World(t)
	ctx := context.Background()
	inst := w.f.InstallationID
	w.setEvidence(ph16WeekEvidence(w.loc))
	start := w.at(ph16WeekStart)
	// Off: a fresh installation has no Autopilot row, and a tick does not make one.
	track := ph16TrackWrites(t, w.a.DB.Pool)
	if v := w.view(w.f.OwnerDiscordID); v.Mode != "OFF" || v.State != "OFF" || v.Version != 0 || len(v.Next) != 0 || v.LastEvaluatedAt != nil {
		t.Fatalf("a fresh installation is Off with nothing scheduled: %+v", v)
	}
	w.a.autopilotTick(ctx, start)
	w.a.autopilotEvaluate(ctx, w.target(), start) // even asked directly, Off evaluates to nothing
	offWrites := track.changed()
	delete(offWrites, "app_users")     // the signed-in member's own session row, written by the request layer
	delete(offWrites, "user_sessions") // (same)
	if w.rowsFor("autopilot_policies") != 0 || w.rowsFor("autopilot_effects") != 0 || w.rowsFor("autopilot_activity") != 0 {
		t.Fatal("Off must leave no Autopilot row for the installation")
	}
	if n := len(w.calls.since(0)); n != 0 {
		t.Fatalf("Off must make no outside call, made %v", w.calls.since(0))
	}
	// Saving the settings and switching to Observe are the owner's two writes.
	track = ph16TrackWrites(t, w.a.DB.Pool)
	w.savePolicy(ph16WeekPolicy())
	saveWrites := track.changed()
	track = ph16TrackWrites(t, w.a.DB.Pool)
	callsBefore := w.calls.len()
	w.mode("OBSERVE")
	modeWrites := track.changed()
	for _, line := range w.calls.since(callsBefore) {
		if !strings.HasPrefix(line, "private ") { // the overview shows whether the chosen channel is private
			t.Fatalf("switching to Observe with no panel must not send, edit or read a message: %v", w.calls.since(callsBefore))
		}
	}
	if st := w.target().State; st.EnabledAt != nil || st.Mode != "OBSERVE" {
		t.Fatalf("Observe is not an acting mode: enabled_at must stay empty, got %+v", st.EnabledAt)
	}
	// Seven days of Observe.
	before := w.policyRow()
	track = ph16TrackWrites(t, w.a.DB.Pool)
	type announced struct {
		u     autopilotUpcomingDTO
		first time.Time
	}
	seen := map[string]announced{}
	var beforeRestart, afterRestart []autopilotUpcomingDTO
	sample := func(now time.Time) []autopilotUpcomingDTO {
		next := w.a.autopilotBuildView(ctx, w.target(), permissions.LevelOwner, now).Next
		for _, u := range next {
			if u.How != "SHOWS" && u.How != "ADVISORY" {
				t.Fatalf("in Observe every line is shown only (or is staff advice), got %q for %s at %s", u.How, u.Title, now)
			}
			if u.At.Before(now) {
				t.Fatalf("Next must only list the future: %s at %s, asked at %s", u.Title, u.At, now)
			}
			if _, key := ph16Key(u, w.loc); key != "" {
				if _, ok := seen[u.Action+"|"+key]; !ok {
					seen[u.Action+"|"+key] = announced{u, now}
				}
			}
		}
		return next
	}
	sample(start)
	var staleView, unknownView, maintenanceView autopilotView
	w.runWeek(func(now time.Time, restarted bool) {
		l := now.In(w.loc)
		if l.Minute() == 0 {
			sample(now)
		}
		switch l.Format("02 15:04") {
		case "07 03:00":
			staleView = w.a.autopilotBuildView(ctx, w.target(), permissions.LevelOwner, now)
		case "09 03:00":
			unknownView = w.a.autopilotBuildView(ctx, w.target(), permissions.LevelOwner, now)
		case "07 17:00":
			maintenanceView = w.a.autopilotBuildView(ctx, w.target(), permissions.LevelOwner, now)
		case "10 08:45":
			beforeRestart = sample(now)
		case "10 09:10":
			if !restarted {
				t.Fatal("fixture: the bot must have restarted by 09:10 on the 10th")
			}
			afterRestart = sample(now)
		}
	})
	weekWrites := track.changed()
	delete(weekWrites, "app_users")
	delete(weekWrites, "user_sessions")
	// 1. Nothing external, and nothing that could become external.
	if attempts, edits := w.fake.counts(); attempts != 0 || edits != 0 || w.fake.reads != 0 {
		t.Fatalf("Observe must not send, edit or read a Discord message: %d sends, %d edits, %d reads", attempts, edits, w.fake.reads)
	}
	for _, line := range w.calls.since(0) {
		if !strings.HasPrefix(line, "private ") {
			t.Fatalf("unexpected outside call in Observe: %s", line)
		}
	}
	if w.rowsFor("autopilot_effects") != 0 || w.rowsFor("autopilot_proposals") != 0 || w.rowsFor("autopilot_panels") != 0 || w.events() != 0 {
		t.Fatalf("Observe must claim, propose, post and create nothing: %d effects, %d proposals, %d panels, %d events",
			w.rowsFor("autopilot_effects"), w.rowsFor("autopilot_proposals"), w.rowsFor("autopilot_panels"), w.events())
	}
	if n := w.count(`SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1 AND kind<>'CONTROL'`, inst); n != 0 {
		t.Fatalf("Observe records no decision and no outcome, got %d activity rows", n)
	}
	// 2. The permitted writes, enumerated: seven days of Observe write one table, two columns of one row.
	if got := ph16Tables(weekWrites); len(got) != 1 || got[0] != "autopilot_policies" {
		t.Fatalf("seven days of Observe may write autopilot_policies only, wrote %v", weekWrites)
	}
	after := w.policyRow()
	if cols := ph16ChangedColumns(before, after); len(cols) != 1 || cols[0] != "last_evaluated_at" {
		t.Fatalf("Observe may change last_evaluated_at (and last_error when there is one) only, changed %v", cols)
	}
	for name, writes := range map[string]map[string]string{"saving the settings": saveWrites, "switching to Observe": modeWrites} {
		delete(writes, "app_users")
		delete(writes, "user_sessions")
		if got := strings.Join(ph16Tables(writes), ","); got != "admin_audit_log,autopilot_activity,autopilot_policies" {
			t.Fatalf("%s must write the settings row, one timeline line and one audit line, wrote %v", name, writes)
		}
	}
	if len(offWrites) != 0 {
		t.Fatalf("Off must write nothing, wrote %v", offWrites)
	}
	// 3. Stale and missing evidence is shown as such, and the schedule still lists what is planned.
	if a := staleView.Now.Assessment; a.Players.State != "STALE" || a.PlayersFresh {
		t.Fatalf("an old player count must be shown as old: %+v", a.Players)
	}
	if a := unknownView.Now.Assessment; a.Condition != autopilot.CondUnknown || a.Players.State != "UNKNOWN" || a.Game.State != "UNKNOWN" || unknownView.Now.NextRestartAt != nil {
		t.Fatalf("no reading must stay unknown: %+v", a)
	}
	if maintenanceView.Now.Maintenance != "YES" {
		t.Fatalf("maintenance must be shown: %s", maintenanceView.Now.Maintenance)
	}
	// 4. A restart of the bot changes nothing that is shown.
	future := func(list []autopilotUpcomingDTO, from time.Time) []string {
		var out []string
		for _, u := range list {
			// (Only the one next briefing is ever listed, so it is compared by itself below.)
			if u.At.After(from) && u.Action != string(autopilot.ActionDailyBriefing) {
				out = append(out, u.Action+"|"+u.Ref+"|"+u.At.UTC().Format(time.RFC3339)+"|"+u.How)
			}
		}
		return out
	}
	cut := time.Date(2026, 3, 10, 9, 10, 0, 0, w.loc)
	if a, b := future(beforeRestart, cut), future(afterRestart, cut); len(a) == 0 || strings.Join(a, ";") != strings.Join(b, ";") {
		t.Fatalf("Next differs across a restart:\nbefore %v\nafter  %v", a, b)
	}
	// The briefing fell due while the bot was down. Before, Next showed it for 09:00 that day;
	// after, it shows tomorrow's: Observe does not carry a missed line forward.
	briefing := func(list []autopilotUpcomingDTO) string {
		for _, u := range list {
			if u.Action == string(autopilot.ActionDailyBriefing) {
				return u.At.In(w.loc).Format("Mon 15:04")
			}
		}
		return ""
	}
	if a, b := briefing(beforeRestart), briefing(afterRestart); a != "Tue 09:00" || b != "Wed 09:00" {
		t.Fatalf("the next briefing before and after the restart: %q then %q", a, b)
	}
	// 5. What Observe announced is exactly the oracle's list: nothing missing, nothing extra.
	var missing, extra []string
	for key := range ph16WeekOracle {
		found := false
		for id := range seen {
			found = found || strings.HasSuffix(id, "|"+key)
		}
		if !found {
			missing = append(missing, key)
		}
	}
	end := start.Add(7 * 24 * time.Hour)
	for id, a := range seen {
		_, key := ph16Key(a.u, w.loc)
		if _, ok := ph16WeekOracle[key]; !ok && a.u.At.Before(end) && a.u.Action != string(autopilot.ActionRaidSettings) {
			extra = append(extra, id)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) != 0 || len(extra) != 0 {
		t.Fatalf("Next and the expected week differ: never announced %v, announced but not expected %v", missing, extra)
	}
	// The clock change: on 8 March the 02:30 rule is announced for 03:00 local, an hour after 01:59.
	gap := seen[string(autopilot.ActionRecurringEvent)+"|event:nightly:2026-03-08"].u.At
	if gap.In(w.loc).Format("15:04 MST") != "03:00 CDT" || !gap.Equal(time.Date(2026, 3, 8, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("the skipped local time must be announced at the first instant after the gap, got %s", gap.In(w.loc))
	}
	// 6. The same week with everything allowed to run by itself, on a second fresh installation:
	// what Observe announced against what then happens.
	announcedAt := map[string]time.Time{}
	for id, a := range seen {
		announcedAt[id] = a.u.At
	}
	ph16CompareWithActingWeek(t, announcedAt)
}

// ph16CompareWithActingWeek runs the fixture week in Autopilot mode with every action marked
// "run by itself" and checks each announced line against what happened.
func ph16CompareWithActingWeek(t *testing.T, announcedAt map[string]time.Time) {
	t.Helper()
	w := newPH16World(t)
	ctx := context.Background()
	inst := w.f.InstallationID
	w.fake.now = w.clock
	w.setEvidence(ph16WeekEvidence(w.loc))
	w.at(ph16WeekStart)
	w.savePolicy(ph16WeekPolicy())
	w.mode("AUTOPILOT")
	track := ph16TrackWrites(t, w.a.DB.Pool)
	// The sum is taken modulo a prime so it fits an int when other tests in the same database have
	// left very large balances; any movement of a balance still changes it.
	balances := w.count(`SELECT (COALESCE(SUM(balance),0) % 1000000007)::int FROM player_points`)
	w.runWeek(nil)
	writes := track.changed()
	type effect struct {
		status, detail string
		at             time.Time
	}
	actual := map[string]effect{}
	rows, err := w.a.DB.Pool.Query(ctx, `SELECT action,business_key,status,detail,claimed_at FROM autopilot_effects WHERE installation_id=$1`, inst)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var action, key string
		var e effect
		if err := rows.Scan(&action, &key, &e.status, &e.detail, &e.at); err != nil {
			t.Fatal(err)
		}
		actual[action+"|"+key] = e
	}
	rows.Close()
	reasons := map[string][]string{}
	rows, err = w.a.DB.Pool.Query(ctx, `SELECT action,business_key,outcome,detail FROM autopilot_activity WHERE installation_id=$1 AND outcome IN ('WAITING','SKIPPED','BLOCKED') ORDER BY at,id`, inst)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var action, key, outcome, detail string
		if err := rows.Scan(&action, &key, &outcome, &detail); err != nil {
			t.Fatal(err)
		}
		reasons[action+"|"+key] = append(reasons[action+"|"+key], outcome+": "+detail)
	}
	rows.Close()
	actionOf := func(key string) string {
		switch {
		case strings.HasPrefix(key, "briefing:"):
			return string(autopilot.ActionDailyBriefing)
		case strings.HasPrefix(key, "event:"):
			return string(autopilot.ActionRecurringEvent)
		}
		return string(autopilot.ActionRaidReminder)
	}
	keys := make([]string, 0, len(ph16WeekOracle))
	for key := range ph16WeekOracle {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		return announcedAt[actionOf(keys[i])+"|"+keys[i]].Before(announcedAt[actionOf(keys[j])+"|"+keys[j]])
	})
	var log strings.Builder
	log.WriteString("| Announced by Observe (\"Next\", server-local) | Logical effect | Expected | Actual in Autopilot mode | When | Reason recorded |\n|---|---|---|---|---|---|\n")
	for _, key := range keys {
		want := ph16WeekOracle[key]
		id := actionOf(key) + "|" + key
		shown, ok := announcedAt[id]
		if !ok {
			t.Errorf("%s was never announced by Observe", key)
			continue
		}
		got, has := actual[id]
		status, when := "NONE", ""
		if has {
			status, when = got.status, got.at.In(w.loc).Format("Mon 15:04")
		}
		why := strings.Join(reasons[id], " / ")
		if has && got.status != repository.EffectDone {
			why = strings.TrimSpace(got.detail + " " + why)
		}
		fmt.Fprintf(&log, "| %s | `%s` | %s %s | %s | %s | %s |\n", shown.In(w.loc).Format("Mon 2 Jan 15:04 MST"), key, want.status, want.at, status, when, why)
		if status != want.status || when != want.at {
			t.Errorf("%s: expected %s at %q, got %s at %q (%s)", key, want.status, want.at, status, when, why)
		}
		if want.reason != "" && !strings.Contains(why, want.reason) {
			t.Errorf("%s: the reason %q must be recorded, got %q", key, want.reason, why)
		}
		if has && got.status == repository.EffectDone && got.at.Before(shown) {
			t.Errorf("%s ran at %s, before the announced time %s", key, got.at, shown)
		}
	}
	// Nothing ran that Observe had not announced (the control panel is not a scheduled line).
	for id, e := range actual {
		if strings.HasPrefix(id, string(autopilot.ActionControlPanel)+"|") || strings.HasPrefix(id, string(autopilot.ActionPanelRepair)+"|") {
			continue
		}
		if _, ok := announcedAt[id]; !ok {
			t.Errorf("%s happened (%s) without having been announced", id, e.status)
		}
	}
	ph16Evidence(t, "PH16-week-decision-table.md", "<!-- written by TestPH16FreshInstallationOffThenObserveForSevenDays -->\n"+log.String())
	t.Logf("fixture week, Observe announcement against Autopilot outcome:\n%s", log.String())
	// What the acting week sent and created, exactly.
	attempts, edits := w.fake.counts()
	if private, public := w.fake.delivered(apStaffChannel), w.fake.delivered(apEventsChannel); private != 8 || public != 3 || attempts != 11 {
		t.Fatalf("the week sends one panel and seven briefings privately and three reminders publicly: %d private, %d public, %d attempts, titles %v",
			private, public, attempts, w.fake.titles(apEventsChannel))
	}
	if n := w.events(); n != 6 {
		t.Fatalf("six events are created in the week (five nightly, one Friday), got %d", n)
	}
	if n := w.count(`SELECT COUNT(*) FROM competitive_events WHERE guild_id=$1 AND (winner_points<>0 OR second_place_points<>0 OR third_place_points<>0)`, w.guildID); n != 0 {
		t.Fatalf("no event may carry a prize, %d do", n)
	}
	// The briefing sent on Monday reports Sunday 8 March, the 23-hour local day, and says which
	// UTC days its player counts cover.
	labelled := false
	w.fake.mu.Lock()
	for _, m := range w.fake.msgs[apStaffChannel] {
		for _, e := range m.Embeds {
			if e.Title == "Daily briefing · SUPREMACY® · 2026-03-08" {
				for _, f := range e.Fields {
					labelled = labelled || (f.Name == "Activity" && strings.Contains(f.Value, "(whole UTC days 2026-03-08 to 2026-03-09)"))
				}
			}
		}
	}
	w.fake.mu.Unlock()
	if !labelled {
		t.Fatalf("the briefing for the local day 2026-03-08 must name the UTC days its player counts cover: %v", w.fake.titles(apStaffChannel))
	}
	// The permitted writes of a whole acting week, enumerated. No points, no bans, no shop, no
	// game-server table.
	allowed := map[string]bool{"autopilot_policies": true, "autopilot_effects": true, "autopilot_activity": true, "autopilot_panels": true,
		"admin_audit_log": true, "competitive_events": true}
	for tbl, what := range writes {
		if !allowed[tbl] {
			t.Errorf("an acting week wrote to %s (%s); Autopilot may write only %v", tbl, what, ph16Tables(map[string]string{"autopilot_policies": "", "autopilot_effects": "", "autopilot_activity": "", "autopilot_panels": "", "admin_audit_log": "", "competitive_events": ""}))
		}
	}
	for tbl := range allowed {
		if _, ok := writes[tbl]; !ok {
			t.Errorf("the acting week was expected to write %s; the write tracker may not be seeing writes", tbl)
		}
	}
	if after := w.count(`SELECT (COALESCE(SUM(balance),0) % 1000000007)::int FROM player_points`); after != balances {
		t.Fatalf("no point balance may move: %d before, %d after", balances, after)
	}
	t.Logf("acting week: %d sends, %d panel edits, tables written %v", attempts, edits, ph16Tables(writes))
}

// --- clock changes ------------------------------------------------------------------------------------------------

// A clock that jumps (a correction, a host migration) must neither repeat an effect nor
// deliver a backlog; in Observe it only moves what is shown.
func TestPH16ClockJumpsNeitherRepeatNorBackfill(t *testing.T) {
	w := newPH16World(t)
	w.savePolicy(briefingPolicy(true))
	w.mode("AUTOPILOT")
	w.at("2026-03-13 09:05")
	w.eval()
	if w.fake.delivered(apStaffChannel) != 1 {
		t.Fatal("the briefing is sent once")
	}
	// Backwards by an hour, then forwards over 09:00 again.
	for _, at := range []string{"2026-03-13 08:10", "2026-03-13 08:59", "2026-03-13 09:00", "2026-03-13 09:05", "2026-03-13 09:40"} {
		w.at(at)
		w.eval()
	}
	if n := w.fake.delivered(apStaffChannel); n != 1 {
		t.Fatalf("a clock that runs over 09:00 twice must not send the briefing twice, got %d", n)
	}
	// Forwards by three days, to a time past the briefing's grace: nothing is caught up.
	w.at("2026-03-16 16:00")
	w.eval()
	w.eval()
	if n := w.fake.delivered(apStaffChannel); n != 1 {
		t.Fatalf("days that were jumped over are not backfilled, got %d briefings", n)
	}
	// Backwards by a whole day: the days in between were never sent and still are not... the one
	// that is due again in its own window is the 14th's, which was never sent, so it goes once.
	w.at("2026-03-15 09:05")
	w.eval()
	w.eval()
	if n, done := w.fake.delivered(apStaffChannel), w.effects(repository.EffectDone); n != 2 || done != 2 {
		t.Fatalf("after a backwards jump a briefing that was never sent goes out once: %d sent, %d done", n, done)
	}
	keys := w.count(`SELECT COUNT(DISTINCT business_key) FROM autopilot_effects WHERE installation_id=$1`, w.f.InstallationID)
	if keys != w.count(`SELECT COUNT(*) FROM autopilot_effects WHERE installation_id=$1`, w.f.InstallationID) {
		t.Fatal("one row per logical effect")
	}
	// Observe: the schedule is recomputed from the clock, and still nothing is sent or stored.
	o := newPH16World(t)
	o.savePolicy(briefingPolicy(true))
	o.mode("OBSERVE")
	o.at("2026-03-13 09:05")
	o.eval()
	first := o.view(o.f.OwnerDiscordID)
	o.at("2026-03-13 08:10")
	o.eval()
	back := o.view(o.f.OwnerDiscordID)
	if len(first.Next) != 1 || len(back.Next) != 1 || !back.Next[0].At.Before(first.Next[0].At) {
		t.Fatalf("after the clock went back the next briefing is today's again: %+v then %+v", first.Next, back.Next)
	}
	// Ambiguity, recorded: last_evaluated_at follows the clock, so it can move backwards.
	if !back.LastEvaluatedAt.Before(*first.LastEvaluatedAt) {
		t.Fatalf("characterization: last_evaluated_at is the evaluation's own clock reading (%s then %s)", first.LastEvaluatedAt, back.LastEvaluatedAt)
	}
	if attempts, edits := o.fake.counts(); attempts != 0 || edits != 0 || o.rowsFor("autopilot_effects") != 0 {
		t.Fatal("Observe sends and claims nothing, whatever the clock does")
	}
}

// --- an existing private panel: the one edit after a switch to Observe or a pause ---------------------------------

func ph16PanelPolicy() autopilot.Policy {
	p, _ := autopilot.Preset(autopilot.PresetCustom)
	p.PrivateChannelID = apStaffChannel
	p.Panel = autopilot.PanelPolicy{Enabled: true, Repair: true, Unattended: true}
	return p
}

// posted brings the world to "Autopilot mode with its control panel posted" and returns the
// panel row.
func (w *ph16World) posted() repository.AutopilotPanel {
	w.t.Helper()
	w.savePolicy(ph16PanelPolicy())
	w.mode("AUTOPILOT")
	w.setNow(time.Date(2026, 3, 13, 14, 0, 0, 0, time.UTC))
	w.eval()
	panel, err := w.a.Autopilot.Panel(context.Background(), w.f.InstallationID)
	if err != nil || panel.Status != repository.PanelPosted || panel.MessageID == "" || w.fake.delivered(apStaffChannel) != 1 {
		w.t.Fatalf("the panel must be posted once: %+v %v", panel, err)
	}
	w.setNow(w.clock().Add(time.Minute)) // the owner's change comes after the post, not in the same instant
	return panel
}

// churn changes what the panel would show and evaluates, n times, a minute apart.
func (w *ph16World) churn(n int) {
	w.t.Helper()
	for i := 0; i < n; i++ {
		w.setEvidence(apHealthy(3 + (i*7)%40))
		w.setNow(w.clock().Add(time.Minute))
		w.eval()
	}
}

func ph16Count(lines []string, prefix string) int {
	n := 0
	for _, l := range lines {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

func TestPH16ExistingPanelIsEditedOnceAfterObserveOrPause(t *testing.T) {
	type change struct {
		name, title string
		do          func(w *ph16World)
		button      string
	}
	changes := []change{
		{"switch to Observe", "Observe", func(w *ph16World) { w.mode("OBSERVE") }, "pause"},
		{"pause", "Paused", func(w *ph16World) { w.pause(false) }, "resume"},
	}
	for _, c := range changes {
		t.Run(c.name, func(t *testing.T) {
			w := newPH16World(t)
			panel := w.posted()
			guild := w.target().DiscordGuildID
			wantPrivate := "private " + guild + " " + panel.ChannelID
			wantEdit := "edit " + panel.ChannelID + " " + panel.MessageID
			track := ph16TrackWrites(t, w.a.DB.Pool)
			mark := w.calls.len()
			c.do(w)
			calls := w.calls.since(mark)
			// Ownership and privacy immediately before the edit: the privacy check names this
			// installation's Discord server and the stored panel's channel, the edit names the stored
			// panel message, and nothing is called between them.
			editAt := -1
			for i, l := range calls {
				if l == wantEdit {
					editAt = i
				}
			}
			if editAt < 1 || calls[editAt-1] != wantPrivate {
				t.Fatalf("the edit must come directly after a privacy check of the panel's own channel: %v", calls)
			}
			if ph16Count(calls, "edit ") != 1 || ph16Count(calls, "send ") != 0 || ph16Count(calls, "read ") != 0 {
				t.Fatalf("the change is one edit of the existing message and nothing else: %v", calls)
			}
			edit := w.lastEdit
			if edit.AllowedMentions == nil || len(edit.AllowedMentions.Parse) != 0 || edit.Content != nil {
				t.Fatal("the edit must not be able to mention anyone")
			}
			if title := (*edit.Embeds)[0].Title; !strings.Contains(title, c.title) || !strings.Contains(title, "SUPREMACY®") {
				t.Fatalf("the panel must show the new state: %q", title)
			}
			id := strconv.FormatInt(w.f.InstallationID, 10)
			var buttons []string
			for _, row := range *edit.Components {
				for _, b := range row.(discordgo.ActionsRow).Components {
					custom := b.(discordgo.Button).CustomID
					if !strings.HasPrefix(custom, autopilotPrefix) || !strings.HasSuffix(custom, ":"+id) {
						t.Fatalf("a panel button must carry this installation's id only: %q", custom)
					}
					buttons = append(buttons, strings.TrimSuffix(strings.TrimPrefix(custom, autopilotPrefix), ":"+id))
				}
			}
			if got := strings.Join(buttons, ","); got != "review,schedule,history,"+c.button {
				t.Fatalf("buttons after %s: %s", c.name, got)
			}
			writes := track.changed()
			delete(writes, "app_users")
			delete(writes, "user_sessions")
			if got := strings.Join(ph16Tables(writes), ","); got != "admin_audit_log,autopilot_activity,autopilot_panels,autopilot_policies" {
				t.Fatalf("%s with an existing panel writes the settings row, the timeline, the audit log and the panel row, wrote %v", c.name, writes)
			}
			// Then nothing: whatever changes, the panel is left alone and Discord is not asked again.
			mark = w.calls.len()
			w.churn(30)
			if after := w.calls.since(mark); len(after) != 0 {
				t.Fatalf("after its one edit the panel must be left alone, got %v", after)
			}
			if attempts, _ := w.fake.counts(); attempts != 1 {
				t.Fatalf("no message is ever posted for this, got %d sends", attempts)
			}
			// A restart of the bot does not edit it again either.
			fresh := w.worker()
			for i := 0; i < 5; i++ {
				w.setNow(w.clock().Add(time.Minute))
				fresh.autopilotEvaluate(context.Background(), w.target(), w.clock())
			}
			if after := w.calls.since(mark); len(after) != 0 {
				t.Fatalf("a restarted bot must not edit the panel again, got %v", after)
			}
		})
	}
}

// The one edit is refused when the channel is no longer private or cannot be checked, and it
// is made later, once, when the check passes again.
func TestPH16PanelEditWaitsForAPrivateChannel(t *testing.T) {
	for _, state := range []autopilot.Tri{autopilot.No, autopilot.Unknown} {
		w := newPH16World(t)
		w.posted()
		w.setPrivate(state)
		mark := w.calls.len()
		w.mode("OBSERVE")
		w.churn(25)
		calls := w.calls.since(mark)
		if ph16Count(calls, "edit ") != 0 || ph16Count(calls, "send ") != 0 {
			t.Fatalf("privacy %d: a panel in a channel that is not confirmed private must not be edited: %v", state, calls)
		}
		// The check itself is repeated at most every ten minutes by the worker (the overview asks too).
		v := w.view(w.f.OwnerDiscordID)
		wantStatus := map[autopilot.Tri]string{autopilot.No: repository.PanelBlocked, autopilot.Unknown: repository.PanelUnknown}[state]
		if v.Panel.Status != wantStatus {
			t.Fatalf("privacy %d: panel status %s, want %s", state, v.Panel.Status, wantStatus)
		}
		kinds := map[string]bool{}
		for _, n := range v.NeedsYou {
			kinds[n.Kind] = true
		}
		if state == autopilot.No && (!kinds["PANEL_BLOCKED"] || !kinds["CHANNEL_NOT_PRIVATE"]) {
			t.Fatalf("a blocked panel must be shown under Needs you: %+v", v.NeedsYou)
		}
		if state == autopilot.Unknown && !kinds["CHANNEL_UNKNOWN"] {
			t.Fatalf("an unreadable channel must be shown under Needs you: %+v", v.NeedsYou)
		}
		// Private again: the pending edit is made once, by the worker, and then the panel is left alone.
		w.setPrivate(autopilot.Yes)
		mark = w.calls.len()
		w.churn(40)
		calls = w.calls.since(mark)
		if ph16Count(calls, "edit ") != 1 || ph16Count(calls, "send ") != 0 {
			t.Fatalf("privacy %d: once the channel is private the deferred edit is made exactly once: %v", state, calls)
		}
		if title := w.fake.titles(apStaffChannel)[0]; !strings.Contains(title, "Observe") {
			t.Fatalf("the panel must show Observe: %q", title)
		}
	}
}

// Every owner change is followed by at most one edit: Off and Resume edit once too, and in
// Observe a saved settings change allows one more.
func TestPH16EveryModeTransitionEditsAnExistingPanelAtMostOnce(t *testing.T) {
	w := newPH16World(t)
	w.posted()
	step := func(name string, want int, do func()) {
		t.Helper()
		mark := w.calls.len()
		do()
		w.churn(12)
		calls := w.calls.since(mark)
		if got := ph16Count(calls, "edit "); got != want || ph16Count(calls, "send ") != 0 {
			t.Fatalf("%s: %d edits and %d sends, want %d edits and none sent: %v", name, got, ph16Count(calls, "send "), want, calls)
		}
	}
	step("Autopilot to Observe", 1, func() { w.mode("OBSERVE") })
	step("Observe, nothing changed by the owner", 0, func() {})
	// Saving the settings is an owner change: the next evaluation may edit once more.
	step("Observe, settings saved", 1, func() {
		p := ph16PanelPolicy()
		p.Briefing = autopilot.BriefingPolicy{Enabled: true, LocalTime: "09:00"}
		w.savePolicy(p)
	})
	step("Observe to Off", 1, func() { w.mode("OFF") })
	if title := w.fake.titles(apStaffChannel)[0]; !strings.Contains(title, "· Off") {
		t.Fatalf("the panel must show Off: %q", title)
	}
	step("Off, nothing changed", 0, func() {})
	step("Off to Observe", 1, func() { w.mode("OBSERVE") })
	step("pause in Observe", 1, func() { w.pause(false) })
	step("resume in Observe", 1, func() { w.pause(true) })
	if attempts, _ := w.fake.counts(); attempts != 1 {
		t.Fatalf("no transition posts a new message, got %d sends", attempts)
	}
	// The emergency stop holds even the one edit.
	if _, err := w.a.Autopilot.SetGlobalStop(context.Background(), true, "fixture stop", "tester", w.clock()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = w.a.Autopilot.SetGlobalStop(context.Background(), false, "", "tester", time.Now()) })
	mark := w.calls.len()
	w.mode("OFF")
	w.churn(5)
	if calls := w.calls.since(mark); ph16Count(calls, "edit ") != 0 || ph16Count(calls, "send ") != 0 {
		t.Fatalf("under the emergency stop not even the state edit is made: %v", calls)
	}
}

// A panel deleted in Discord is not re-posted in Observe, even with the restore switch on.
func TestPH16ObserveNeverRepostsADeletedPanel(t *testing.T) {
	w := newPH16World(t)
	panel := w.posted()
	w.fake.mu.Lock()
	w.fake.deleted[panel.MessageID] = true
	w.fake.mu.Unlock()
	w.mode("OBSERVE")
	w.churn(20)
	if attempts, _ := w.fake.counts(); attempts != 1 {
		t.Fatalf("Observe must not restore a deleted panel, got %d sends", attempts)
	}
	if v := w.view(w.f.OwnerDiscordID); v.Panel.Status != repository.PanelMissing {
		t.Fatalf("the panel must be recorded as missing: %+v", v.Panel)
	}
	if w.rowsFor("autopilot_effects") != 1 {
		t.Fatal("no new effect may be claimed in Observe")
	}
}

// --- unknown stays unknown with the real evidence reader ----------------------------------------------------------

// With the bot's real health reader (no test evidence) and no live worker reading, the overview
// says "unknown" for the game, the next restart and the economy, in every mode.
func TestPH16RealEvidenceReaderKeepsRestartAndEconomyUnknown(t *testing.T) {
	w := newPH16World(t)
	w.a.autopilotHooks.evidence = nil
	p := raidPolicy(false)
	p.Suggestions = autopilot.SuggestionPolicy{Economy: true, LowPopulation: true}
	w.savePolicy(p)
	w.mode("OBSERVE")
	w.at("2026-03-13 12:00")
	w.eval()
	v := w.view(w.f.OwnerDiscordID)
	a := v.Now.Assessment
	if a.Condition != autopilot.CondUnknown || a.Game.State != "UNKNOWN" || a.Players.State != "UNKNOWN" || a.Feed.State != "UNKNOWN" {
		t.Fatalf("with no reading everything stays unknown: %+v", a)
	}
	if v.Now.NextRestartAt != nil || v.Now.Restart.Applies || v.Now.Restart.Recovered {
		t.Fatalf("the next restart is not known and nothing is claimed about one: %+v %+v", v.Now.NextRestartAt, v.Now.Restart)
	}
	if v.Now.Maintenance != "UNKNOWN" {
		t.Fatalf("maintenance that cannot be read here is unknown, not assumed off: %s", v.Now.Maintenance)
	}
	for _, u := range v.Next {
		if u.Action == "RESTART" {
			t.Fatalf("an unknown restart must not be listed as coming: %+v", u)
		}
	}
	var economy, population *autopilot.Suggestion
	for i := range v.Suggestions {
		switch v.Suggestions[i].Kind {
		case "ECONOMY":
			economy = &v.Suggestions[i]
		case "LOW_POPULATION":
			population = &v.Suggestions[i]
		}
	}
	if economy == nil || economy.Available || !strings.Contains(economy.Detail, "Not available") {
		t.Fatalf("the economy insight must say it is not available: %+v", economy)
	}
	if population == nil || population.Available {
		t.Fatalf("with no recorded history the population insight is not available either: %+v", population)
	}
	rr := w.call(w.a.handleAutopilotChecklist, http.MethodGet, w.path("/autopilot/checklist?window=weekend-raids"), w.f.OwnerDiscordID, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("checklist: %d %s", rr.Code, rr.Body.String())
	}
	state := map[string]string{}
	for _, i := range decodeBody[autopilotChecklistResponse](t, rr).Items {
		state[i.Key] = i.State
	}
	if state["restart"] != autopilot.CheckUnknown || state["switches"] != autopilot.CheckUnknown {
		t.Fatalf("restart timing and unread game settings are unknown: %+v", state)
	}
	if attempts, edits := w.fake.counts(); attempts != 0 || edits != 0 {
		t.Fatal("reading must not call Discord")
	}
}
