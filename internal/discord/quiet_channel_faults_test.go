package discord

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// captureLogs routes slog to a buffer for the test and returns a reader of the lines that
// contain needle.
func captureLogs(t *testing.T) func(needle string) []string {
	t.Helper()
	var mu sync.Mutex
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{mu: &mu, w: &buf}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return func(needle string) []string {
		mu.Lock()
		defer mu.Unlock()
		var out []string
		for _, line := range strings.Split(buf.String(), "\n") {
			if strings.Contains(line, needle) {
				out = append(out, line)
			}
		}
		return out
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// countingAlertSender counts every send attempt per channel and fails the channels in fail.
type countingAlertSender struct {
	attempts map[string]int
	fail     map[string]error
}

func (s *countingAlertSender) ChannelMessageSendComplex(channelID string, _ *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	s.attempts[channelID]++
	if err := s.fail[channelID]; err != nil {
		return nil, err
	}
	return &discordgo.Message{ID: "m"}, nil
}

// TestAdminAlertsAreNotSentIntoADeadChannel: the production case. A server's admin alerts
// channel was deleted, and seven alerts about its other deleted channels arrive at once, then
// one more every ten minutes. Before, every one was posted into the dead channel and logged as
// a failure. Now the channel is tried once, reported once, probed once per retry time without a
// second report, and used again (with one line) as soon as it works.
func TestAdminAlertsAreNotSentIntoADeadChannel(t *testing.T) {
	lines := captureLogs(t)
	sender := &countingAlertSender{attempts: map[string]int{}, fail: map[string]error{"chan-dead": restErr(404, 10003, "")}}
	resolver := newKeyedResolver()
	resolver.set(7, 1, routeKeyAdminAlerts, "chan-dead")
	resolver.set(8, 2, routeKeyAdminAlerts, "chan-ok")
	clock := time.Date(2026, 12, 24, 17, 8, 0, 0, time.UTC)
	p := NewAdminAlertPublisher(sender, resolver)
	p.now = func() time.Time { return clock }
	alert := func(guild, server int64) {
		p.Publish(AdminAlert{GuildRowID: guild, ServerID: server, Kind: AlertKindChannelAccess, Severity: AlertCritical, Headline: "Channel missing"})
		drain(p)
	}

	for i := 0; i < 7; i++ {
		alert(7, 1)
	}
	if sender.attempts["chan-dead"] != 1 {
		t.Fatalf("a dead channel is tried once, not once per alert: %d attempts", sender.attempts["chan-dead"])
	}
	if n := len(lines("admin_alert_channel_unavailable")); n != 1 {
		t.Fatalf("the dead channel is reported once, got %d lines", n)
	}
	if n := len(lines("admin_alert_send_failed")); n != 0 {
		t.Fatalf("a permanent fault is not a per-alert send failure, got %d lines", n)
	}

	// Another server's working channel is untouched by the first one's fault.
	alert(8, 2)
	if sender.attempts["chan-ok"] != 1 {
		t.Fatalf("a healthy server's alert must still be sent, got %d", sender.attempts["chan-ok"])
	}

	// Inside the retry time nothing is sent; after it, one probe - still dead, still one report.
	clock = clock.Add(adminAlertChannelRetry - time.Second)
	alert(7, 1)
	if sender.attempts["chan-dead"] != 1 {
		t.Fatalf("no attempt inside the retry time, got %d", sender.attempts["chan-dead"])
	}
	clock = clock.Add(2 * time.Second)
	alert(7, 1)
	alert(7, 1)
	if sender.attempts["chan-dead"] != 2 {
		t.Fatalf("one probe per retry time, got %d attempts", sender.attempts["chan-dead"])
	}
	if n := len(lines("admin_alert_channel_unavailable")); n != 1 {
		t.Fatalf("a probe that fails the same way is not reported again, got %d lines", n)
	}

	// Repaired: the next probe goes through, is logged once, and alerts flow normally again.
	delete(sender.fail, "chan-dead")
	clock = clock.Add(adminAlertChannelRetry)
	alert(7, 1)
	alert(7, 1)
	if sender.attempts["chan-dead"] != 4 {
		t.Fatalf("a repaired channel carries every alert again, got %d attempts", sender.attempts["chan-dead"])
	}
	restored := lines("admin_alert_channel_restored")
	if len(restored) != 1 || !strings.Contains(restored[0], "alerts_not_sent=8") {
		t.Fatalf("want one restored line counting the 8 alerts not sent, got %v", restored)
	}
}

// TestTransientAlertFailureIsStillLoggedAndRetried: only a permanent fault silences a channel. A
// failure Discord may recover from is logged each time and the next alert is sent as before.
func TestTransientAlertFailureIsStillLoggedAndRetried(t *testing.T) {
	lines := captureLogs(t)
	sender := &countingAlertSender{attempts: map[string]int{}, fail: map[string]error{"chan-admin": errors.New("connection reset")}}
	resolver := newKeyedResolver()
	resolver.set(7, 1, routeKeyAdminAlerts, "chan-admin")
	p := NewAdminAlertPublisher(sender, resolver)
	for i := 0; i < 3; i++ {
		p.Publish(AdminAlert{GuildRowID: 7, ServerID: 1, Kind: AlertKindChannelAccess, Headline: "x"})
		drain(p)
	}
	sender.fail["chan-admin"] = restErr(503, 0, "")
	p.Publish(AdminAlert{GuildRowID: 7, ServerID: 1, Kind: AlertKindChannelAccess, Headline: "x"})
	drain(p)
	if sender.attempts["chan-admin"] != 4 || len(lines("admin_alert_send_failed")) != 4 || len(lines("admin_alert_channel_unavailable")) != 0 {
		t.Fatalf("transient failures: %d attempts, %d failed lines, %d unavailable lines", sender.attempts["chan-admin"], len(lines("admin_alert_send_failed")), len(lines("admin_alert_channel_unavailable")))
	}
}

// TestPanelFaultsOfOneGuildAreLoggedInOneLine: a guild whose channels were all deleted is
// reported once, naming every paused route and channel, where each panel used to log its own
// error. Another guild gets its own line, each admin is still told per channel, and a fault
// found after the line was written starts a new one.
func TestPanelFaultsOfOneGuildAreLoggedInOneLine(t *testing.T) {
	lines := captureLogs(t)
	p := NewRoutePanels(nil, nil)
	var scheduled []func()
	p.after = func(d time.Duration, f func()) {
		if d != routePanelFaultSummaryDelay {
			t.Errorf("summary scheduled after %s", d)
		}
		scheduled = append(scheduled, f)
	}
	var told sync.WaitGroup
	p.SetFaultHandler(func(int64, string, string, string) { told.Done() })
	gone := restErr(404, 10003, "")
	fault := func(guild int64, route, channel string, err error) {
		told.Add(1)
		p.mu.Lock()
		defer p.mu.Unlock()
		if !p.noteFault(fmt.Sprintf("%d|%s|%s", guild, route, channel), guild, route, channel, err) {
			t.Fatalf("%s must be a permanent fault", route)
		}
	}
	routes := []struct{ route, channel string }{
		{"SERVER_STATUS", "c1"}, {"HEATMAPS", "c2"}, {"BOUNTY", "c3"}, {"SERVER_RANKS:30", "c4"},
		{"LINK_GAMERTAG", "c5"}, {"AUTO_LEADERBOARD", "c6"}, {"STATS_LEADERBOARDS", "c6"},
	}
	for _, r := range routes {
		fault(3216, r.route, r.channel, gone)
	}
	fault(3215, "BOUNTY", "other", restErr(403, 50013, ""))
	told.Wait() // every fault still reaches the fault handler, one call per channel

	if n := len(lines("route_panel_channel_fault")); n != 0 {
		t.Fatalf("nothing is logged per panel, got %d lines", n)
	}
	if len(scheduled) != 2 {
		t.Fatalf("one summary per guild, got %d scheduled", len(scheduled))
	}
	for _, f := range scheduled {
		f()
	}
	got := lines("route_panel_channel_fault")
	if len(got) != 2 {
		t.Fatalf("want one line per guild, got %d: %v", len(got), got)
	}
	first := got[0]
	for _, want := range []string{"guild_id=3216", "panels=7", "SERVER_STATUS,HEATMAPS,BOUNTY,SERVER_RANKS:30,LINK_GAMERTAG,AUTO_LEADERBOARD,STATS_LEADERBOARDS", "channel_ids=c1,c2,c3,c4,c5,c6", CounterFaultUnknownChannel, "level=ERROR"} {
		if !strings.Contains(first, want) {
			t.Fatalf("the summary must carry %q: %s", want, first)
		}
	}
	if !strings.Contains(got[1], "guild_id=3215") || !strings.Contains(got[1], "panels=1") || !strings.Contains(got[1], CounterFaultMissingPermissions) {
		t.Fatalf("the other guild's line: %s", got[1])
	}

	// The same standing fault tried again is not news; a new one later gets its own line.
	scheduled = nil
	p.mu.Lock()
	p.noteFault("3216|SERVER_STATUS|c1", 3216, "SERVER_STATUS", "c1", gone)
	p.mu.Unlock()
	if len(scheduled) != 0 {
		t.Fatal("a standing fault must not schedule another line")
	}
	fault(3216, "KILL_MAP", "c9", gone)
	told.Wait()
	if len(scheduled) != 1 {
		t.Fatalf("a new fault after the summary starts a new one, got %d", len(scheduled))
	}
	scheduled[0]()
	if got := lines("route_panel_channel_fault"); len(got) != 3 || !strings.Contains(got[2], "panels=1") || !strings.Contains(got[2], "KILL_MAP") {
		t.Fatalf("want a third line for the new fault only: %v", got)
	}
	if len(p.Faults()) != 9 {
		t.Fatalf("every standing fault is still listed for status, got %d", len(p.Faults()))
	}
}
