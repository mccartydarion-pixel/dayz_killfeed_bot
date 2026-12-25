//go:build integration

package app

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/yourname/dayz-killfeed/internal/autopilot"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// PH16 defect D3. Retries of a proven-unsent effect are bounded. When the last allowed attempt
// was also refused, the effect was closed as FAILED, but the timeline's last line still said
// "it will be tried again", no failure was audited, and an approval behind it stayed open as
// "approved" until it expired. The last attempt is reported as what it is.
func TestPH16ExhaustedRetriesAreReportedAsFailed(t *testing.T) {
	for _, viaApproval := range []bool{false, true} {
		w := newPH16World(t)
		w.savePolicy(briefingPolicy(!viaApproval))
		w.fake.sendErr = func(int) (error, bool) { return apRESTError(http.StatusTooManyRequests, 0), false }
		if viaApproval {
			w.mode("ASSISTED")
			w.evalAt("2026-03-13 09:05")
			w.approve(ph16BriefingKey)
		} else {
			w.mode("AUTOPILOT")
		}
		for m := 5; m < 30; m++ {
			w.evalAt(fmt.Sprintf("2026-03-13 09:%02d", m))
		}
		if w.sends() != repository.AutopilotMaxAttempts || w.effect(ph16BriefingKey) != repository.EffectFailed {
			t.Fatalf("approved=%v: %d attempts then FAILED expected, got %d and %s", viaApproval, repository.AutopilotMaxAttempts, w.sends(), w.effect(ph16BriefingKey))
		}
		last := w.str(`SELECT outcome || ': ' || detail FROM autopilot_activity WHERE installation_id=$1 AND business_key=$2 ORDER BY id DESC LIMIT 1`, w.f.InstallationID, ph16BriefingKey)
		if !strings.HasPrefix(last, "FAILED: ") || strings.Contains(last, "will be tried again") {
			t.Errorf("approved=%v: the timeline's last word on a failed effect must be that it failed, got %q", viaApproval, last)
		}
		if n := w.count(`SELECT COUNT(*) FROM autopilot_activity WHERE installation_id=$1 AND business_key=$2 AND outcome='RETRY'`, w.f.InstallationID, ph16BriefingKey); n != repository.AutopilotMaxAttempts-1 {
			t.Errorf("approved=%v: only attempts that will be followed by another say so: %d lines, want %d", viaApproval, n, repository.AutopilotMaxAttempts-1)
		}
		if n := w.count(`SELECT COUNT(*) FROM admin_audit_log WHERE installation_id=$1 AND action='AUTOPILOT_DAILY_BRIEFING' AND result='failure'`, w.f.InstallationID); n != 1 {
			t.Errorf("approved=%v: the failure is audited once, got %d", viaApproval, n)
		}
		if viaApproval && w.proposal(ph16BriefingKey) != autopilot.ProposalFailed {
			t.Errorf("approved=%v: the approval behind a failed effect is closed as failed, is %s", viaApproval, w.proposal(ph16BriefingKey))
		}
	}
}
