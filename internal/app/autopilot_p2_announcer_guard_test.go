package app

import (
	"os"
	"strings"
	"testing"
)

// The event announcer posts the card of an event Autopilot created. It asks Autopilot first,
// for every card, inside its loop and before the post. This test reads the source, so that the
// question cannot be moved after the post or out of the loop without a failing test.
func TestAP2AnnouncerAsksAutopilotBeforeEveryPost(t *testing.T) {
	raw, err := os.ReadFile("event_builder.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	start := strings.Index(src, "func (a *App) publishEventAnnouncements(")
	if start < 0 {
		t.Fatal("publishEventAnnouncements not found")
	}
	body := src[start:]
	if end := strings.Index(body[1:], "\nfunc "); end > 0 {
		body = body[:end+1]
	}
	loop := strings.Index(body, "for _, p := range pending")
	ask := strings.Index(body, "a.autopilotAnnouncementAllowed(ctx, guildID, p.Event.ID, now)")
	post := strings.Index(body, ".AnnounceEvent(")
	if loop < 0 || ask < 0 || post < 0 {
		t.Fatalf("the loop, the question and the post must all be in publishEventAnnouncements: loop %d, question %d, post %d", loop, ask, post)
	}
	if !(loop < ask && ask < post) {
		t.Fatalf("the question must be asked inside the loop and before the post: loop %d, question %d, post %d", loop, ask, post)
	}
	if strings.Count(body, ".AnnounceEvent(") != 1 {
		t.Fatal("there must be one place that posts a card, and it is guarded")
	}
}
