package app

import (
	"os"
	"strings"
	"testing"
)

// The results card of an ended event is posted by the completion publisher, on the scheduler's
// direct path and on its recovery path. Both go through PublishPendingEventCompletion, which
// asks its gate directly before the one send; the bot attaches Autopilot's question to that gate
// where it builds the publisher. This test reads the source, so that neither the question nor
// its wiring can be dropped, or the question moved after the send, without a failing test.
func TestS9ResultsCardAsksAutopilotBeforeItIsSent(t *testing.T) {
	read := func(path string) string {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(raw), "\r\n", "\n")
	}
	pub := read("../discord/live_completion_publishers.go")
	start := strings.Index(pub, "func (p *LiveCompletionPublisher) PublishPendingEventCompletion(")
	if start < 0 {
		t.Fatal("PublishPendingEventCompletion not found")
	}
	body := pub[start:]
	if end := strings.Index(body[1:], "\nfunc "); end > 0 {
		body = body[:end+1]
	}
	ask, send := strings.Index(body, "!p.eventGate(ctx, guildID, eventID)"), strings.Index(body, "p.sendEvent(")
	if ask < 0 || send < 0 || ask > send {
		t.Fatalf("the gate must be asked before the send: question %d, send %d", ask, send)
	}
	if strings.Count(body, "p.sendEvent(") != 1 {
		t.Fatal("there must be one place that sends a results card, and it is guarded")
	}
	// Nothing else in the publisher sends an event's results.
	if n := strings.Count(pub, "p.buildEventCompletion("); n != 1 {
		t.Fatalf("an event's results card is built in one place, found %d", n)
	}
	run := read("app_run.go")
	made := strings.Index(run, "a.CompletionPublisher = discord.NewLiveCompletionPublisher(")
	wired := strings.Index(run, "a.CompletionPublisher.SetEventGate(a.autopilotResultsCardAllowed)")
	if made < 0 || wired < made || strings.Count(run, "discord.NewLiveCompletionPublisher(") != 1 {
		t.Fatalf("the publisher is built once and Autopilot's question is attached right after: built %d, attached %d", made, wired)
	}
	if between := run[made:wired]; strings.Count(between, "\n") > 2 {
		t.Fatalf("the question is attached directly after the publisher is built, not %d lines later", strings.Count(between, "\n"))
	}
	worker := read("autopilot_worker.go")
	if !strings.Contains(worker, "func (a *App) autopilotResultsCardAllowed(ctx context.Context, guildID, eventID int64) bool {\n\treturn a.autopilotAnnouncementAllowed(ctx, guildID, eventID, a.autopilotNow())\n}") {
		t.Fatal("the results card asks the same question as the start card")
	}
}
