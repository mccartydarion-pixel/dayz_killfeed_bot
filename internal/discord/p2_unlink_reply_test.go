package discord

import (
	"strings"
	"testing"
)

// The answer to /setup unlink-player on a name two linked players carry says that nothing
// changed, and a name cannot format or mention its way out of the reply.
func TestP2UnlinkSharedNameReplySaysNothingChanged(t *testing.T) {
	got := ReplyUnlinkSharedName("**Shared** @everyone")
	if !strings.Contains(got, "nothing was unlinked") {
		t.Fatalf("the reply does not say that nothing changed: %s", got)
	}
	if strings.Contains(got, "**Shared**") {
		t.Fatalf("the name's own markdown reached the reply: %s", got)
	}
}
