//go:build integration

package app

import (
	"context"
	"encoding/csv"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/autopilot"
)

// Phase 2 of PH16: what happens between the claim and the outside effect, two workers on one
// database, and the decision log. Everything outside is a fake, as in the PH16 files.

// --- the decision log ---------------------------------------------------------------------------------------------

// ap2Columns are the columns of the decision log. A row is only ever written by a test, from
// what the database and the fakes hold at that moment.
var ap2Columns = []string{"simulated installation", "time", "mode", "gate state", "claim", "expected decision", "actual decision",
	"allowed writes", "observed effects", "denial reason", "uncertainty"}

var ap2CSVMu sync.Mutex

// ap2WriteRow appends one row to the file AP_DECISIONS_CSV names. With the variable unset
// nothing is written; the tests assert the same either way.
func ap2WriteRow(t *testing.T, row []string) {
	t.Helper()
	path := os.Getenv("AP_DECISIONS_CSV")
	if path == "" {
		return
	}
	ap2CSVMu.Lock()
	defer ap2CSVMu.Unlock()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("decision log: %v", err)
	}
	defer f.Close()
	wr := csv.NewWriter(f)
	if st, err := f.Stat(); err == nil && st.Size() == 0 {
		_ = wr.Write(ap2Columns)
	}
	_ = wr.Write(row)
	wr.Flush()
	if err := wr.Error(); err != nil {
		t.Fatalf("decision log: %v", err)
	}
}

// ap2Evidence writes a file into the folder AP_EVIDENCE_DIR names, when it names one.
func ap2Evidence(t *testing.T, name, body string) {
	t.Helper()
	dir := os.Getenv("AP_EVIDENCE_DIR")
	if dir == "" {
		return
	}
	if err := os.WriteFile(dir+string(os.PathSeparator)+name, []byte(body), 0o644); err != nil {
		t.Fatalf("evidence %s: %v", name, err)
	}
}

// ap2Tables are the tables an acting Autopilot may write for its own installation, and the one
// table it writes through the event service.
var ap2Tables = []string{"autopilot_policies", "autopilot_proposals", "autopilot_effects", "autopilot_activity", "autopilot_panels"}

// ap2Case is one scenario of the decision log: a mark taken before it, and rows written after.
type ap2Case struct {
	t     *testing.T
	w     *ph16World
	label string
	rows  map[string]int
	sends int
	edits int
}

func (w *ph16World) ap2Counts() map[string]int {
	out := map[string]int{}
	for _, tbl := range ap2Tables {
		out[tbl] = w.rowsFor(tbl)
	}
	out["competitive_events"] = w.count(`SELECT COUNT(*) FROM competitive_events WHERE guild_id=$1`, w.guildID)
	return out
}

func ap2Begin(t *testing.T, w *ph16World, label string) *ap2Case {
	t.Helper()
	c := &ap2Case{t: t, w: w, label: label, rows: w.ap2Counts()}
	c.sends, c.edits = w.fake.counts()
	return c
}

// row records one decision and reports a difference between the expected and the actual one.
// actual is the status of the effect claimed for the key, or NO_CLAIM.
func (c *ap2Case) row(key, gate, expected, uncertainty string) string {
	c.t.Helper()
	w := c.w
	inst := w.f.InstallationID
	actual, claim, reason := "NO_CLAIM", "none", ""
	if status := w.effect(key); status != "" {
		actual = status
		claim = "claimed " + w.str(`SELECT origin||' attempts='||attempts::text FROM autopilot_effects WHERE installation_id=$1 AND business_key=$2`, inst, key)
		if status != "DONE" {
			reason = w.str(`SELECT detail FROM autopilot_effects WHERE installation_id=$1 AND business_key=$2`, inst, key)
		}
	} else {
		reason = w.str(`SELECT outcome||': '||detail FROM autopilot_activity WHERE installation_id=$1 AND business_key=$2
 AND outcome IN ('BLOCKED','WAITING','CANCELLED','SKIPPED','EXPIRED','REJECTED') ORDER BY id DESC LIMIT 1`, inst, key)
	}
	st := w.target().State
	mode := st.Mode
	if st.Paused {
		mode += " (paused)"
	}
	var writes []string
	now := w.ap2Counts()
	for tbl, n := range now {
		if d := n - c.rows[tbl]; d != 0 {
			writes = append(writes, fmt.Sprintf("%s %+d", tbl, d))
		}
	}
	sort.Strings(writes)
	sends, edits := w.fake.counts()
	effects := fmt.Sprintf("discord sends %+d, edits %+d, events %+d", sends-c.sends, edits-c.edits, now["competitive_events"]-c.rows["competitive_events"])
	ap2WriteRow(c.t, []string{fmt.Sprintf("sim-%d %s", inst, c.label), w.clock().In(w.loc).Format("2006-01-02 15:04 MST"), mode, gate, claim, expected, actual,
		strings.Join(writes, "; "), effects, reason, uncertainty})
	if actual != expected {
		c.t.Errorf("%s / %s / %s: expected %s, got %s (%s)", c.label, key, gate, expected, actual, reason)
	}
	return actual
}

// observed records a decision that is not about one effect row (a panel edit, a held card): the
// test states what it expected and what it counted, and a difference fails it.
func (c *ap2Case) observed(subject, gate, expected, actual, uncertainty string) {
	c.t.Helper()
	w := c.w
	st := w.target().State
	mode := st.Mode
	if st.Paused {
		mode += " (paused)"
	}
	var writes []string
	now := w.ap2Counts()
	for tbl, n := range now {
		if d := n - c.rows[tbl]; d != 0 {
			writes = append(writes, fmt.Sprintf("%s %+d", tbl, d))
		}
	}
	sort.Strings(writes)
	sends, edits := w.fake.counts()
	effects := fmt.Sprintf("discord sends %+d, edits %+d, events %+d", sends-c.sends, edits-c.edits, now["competitive_events"]-c.rows["competitive_events"])
	ap2WriteRow(c.t, []string{fmt.Sprintf("sim-%d %s", w.f.InstallationID, c.label), w.clock().In(w.loc).Format("2006-01-02 15:04 MST"), mode, gate, "not an effect claim: " + subject,
		expected, actual, strings.Join(writes, "; "), effects, "", uncertainty})
	if actual != expected {
		c.t.Errorf("%s / %s / %s: expected %s, got %s", c.label, subject, gate, expected, actual)
	}
}

// outside is how many outside effects the scenario produced so far: messages sent and events created.
func (c *ap2Case) outside() int {
	sends, _ := c.w.fake.counts()
	return sends - c.sends + c.w.count(`SELECT COUNT(*) FROM competitive_events WHERE guild_id=$1`, c.w.guildID) - c.rows["competitive_events"]
}

// --- a Discord that can be held mid-request -------------------------------------------------------------------------

// ap2RequestContext is the context a caller attached to one Discord request, if it attached one.
func ap2RequestContext(opts []discordgo.RequestOption) (context.Context, bool) {
	req, _ := http.NewRequest(http.MethodPost, "http://discord.invalid/", nil)
	base := req.Context()
	cfg := &discordgo.RequestConfig{Request: req}
	for _, o := range opts {
		o(cfg)
	}
	return cfg.Request.Context(), cfg.Request.Context() != base
}

// ap2Discord wraps the fake Discord. onSend runs inside every send, before the message exists:
// it may block (a request in flight), and it decides whether the message lands and what the
// caller is told.
type ap2Discord struct {
	autopilotMessenger
	mu sync.Mutex
	// requests counts the sends Autopilot started, whether or not a message came of them.
	requests atomic.Int64
	onSend   func(ctx context.Context, bound bool, channelID string) (lands bool, err error)
	onCall   func(what string)
}

func (d *ap2Discord) hook() (func(context.Context, bool, string) (bool, error), func(string)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.onSend, d.onCall
}

func (d *ap2Discord) setOnSend(fn func(ctx context.Context, bound bool, channelID string) (bool, error)) {
	d.mu.Lock()
	d.onSend = fn
	d.mu.Unlock()
}

func (d *ap2Discord) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, o ...discordgo.RequestOption) (*discordgo.Message, error) {
	onSend, onCall := d.hook()
	d.requests.Add(1)
	if onCall != nil {
		onCall("send " + channelID)
	}
	if onSend != nil {
		ctx, bound := ap2RequestContext(o)
		lands, err := onSend(ctx, bound, channelID)
		if !lands {
			return nil, err
		}
		msg, sendErr := d.autopilotMessenger.ChannelMessageSendComplex(channelID, data, o...)
		if err != nil {
			return nil, err // it landed; the caller never hears
		}
		return msg, sendErr
	}
	return d.autopilotMessenger.ChannelMessageSendComplex(channelID, data, o...)
}

func (d *ap2Discord) ChannelMessageEditComplex(m *discordgo.MessageEdit, o ...discordgo.RequestOption) (*discordgo.Message, error) {
	if _, onCall := d.hook(); onCall != nil {
		onCall("edit " + m.Channel)
	}
	return d.autopilotMessenger.ChannelMessageEditComplex(m, o...)
}

func (d *ap2Discord) ChannelMessages(channelID string, limit int, before, after, around string, o ...discordgo.RequestOption) ([]*discordgo.Message, error) {
	if _, onCall := d.hook(); onCall != nil {
		onCall("read " + channelID)
	}
	return d.autopilotMessenger.ChannelMessages(channelID, limit, before, after, around, o...)
}

// ap2Hold puts the holdable Discord in front of the world's fake, for every worker made afterwards.
func (w *ph16World) ap2Hold() *ap2Discord {
	d := &ap2Discord{autopilotMessenger: w.a.autopilotHooks.messenger()}
	w.a.autopilotHooks.messenger = func() autopilotMessenger { return d }
	return d
}

// ap2Approver sets what the approver check answers from now on.
func (w *ph16World) ap2Approver(state autopilot.Tri) {
	w.mu.Lock()
	w.approver = state
	w.mu.Unlock()
}

// ap2Wait fails the test when fn has not returned true within the limit.
func ap2Wait(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
