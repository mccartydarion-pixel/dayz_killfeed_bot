//go:build integration

package app

import (
	"strings"
	"testing"

	"github.com/yourname/dayz-killfeed/internal/autopilot"
)

// PH16 defect D2. When the owner chooses another private channel, the control panel that was
// posted in the old channel is left where it is. That is intended: Autopilot does not edit or
// delete a message in a channel it is no longer pointed at. But nothing said so: the old panel
// went on showing its last state, the overview did not mention it, and once a new panel was
// posted the old one was no longer recorded anywhere. A stale panel is surfaced, not edited.
func TestPH16StalePanelAfterAChannelChangeIsSurfacedNotEdited(t *testing.T) {
	w := newPH16World(t)
	old := w.posted()
	w.mode("OBSERVE")
	moved := ph16PanelPolicy()
	moved.PrivateChannelID = ph16OtherStaff
	mark := w.calls.len()
	w.savePolicy(moved)
	w.churn(20)
	calls := w.calls.since(mark)
	if ph16Count(calls, "edit ") != 0 || ph16Count(calls, "send ") != 0 || ph16Count(calls, "read ") != 0 {
		t.Fatalf("the panel in the old channel must not be edited, and Observe posts no new one: %v", calls)
	}
	stale := func() *autopilotNeedDTO {
		for _, n := range w.view(w.f.OwnerDiscordID).NeedsYou {
			if n.Kind == "PANEL_STALE" {
				n := n
				return &n
			}
		}
		return nil
	}
	if n := stale(); n == nil || !strings.Contains(n.Detail, "<#"+old.ChannelID+">") {
		t.Errorf("the overview must say that a panel was left in the old channel <#%s>: %+v", old.ChannelID, w.view(w.f.OwnerDiscordID).NeedsYou)
	}

	// In an acting mode one new panel is posted in the new channel. The old message is still not
	// touched, and the timeline records where it was left.
	w.mode("AUTOPILOT")
	mark = w.calls.len()
	w.churn(5)
	calls = w.calls.since(mark)
	if ph16Count(calls, "send "+ph16OtherStaff) != 1 || ph16Count(calls, "send ") != 1 {
		t.Fatalf("one new panel is posted in the new channel: %v", calls)
	}
	for _, l := range calls {
		if strings.HasPrefix(l, "edit "+old.ChannelID) || strings.HasSuffix(l, " "+old.MessageID) {
			t.Fatalf("the old panel must never be edited: %v", calls)
		}
	}
	if n := w.count(`SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1 AND action=$2 AND outcome='LEFT_IN_PLACE' AND detail LIKE '%' || $3 || '%'`,
		w.f.InstallationID, string(autopilot.ActionControlPanel), "<#"+old.ChannelID+">"); n != 1 {
		t.Errorf("the timeline must record once that the earlier panel was left in <#%s>, got %d line(s)", old.ChannelID, n)
	}
	if stale() != nil {
		t.Errorf("once the new panel is posted the overview no longer lists a stale panel")
	}
}
