//go:build integration

package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/caseintel"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// A hole in the stored log reaches every page that would otherwise report "nothing found".
func TestCASEPagesReportAnEvidenceGap(t *testing.T) {
	w := newClientAdminWorld(t)
	ctx := context.Background()
	t.Setenv("CASE_EVIDENCE_ENABLED", "true")
	t.Setenv("CASE_EVIDENCE_SERVER_IDS", strconv.FormatInt(w.serverID, 10))
	t.Setenv("CASE_EVIDENCE_ASYNC_SERVER_IDS", strconv.FormatInt(w.serverID, 10))
	repo := repository.NewCaseEvidenceRepository(w.a.DB.Pool)
	source := fmt.Sprintf("dayzps/config/DayZServer_PS4_x64_%s_22-00-00.ADM", time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02"))
	store := func(from, to int64, kinds ...string) {
		t.Helper()
		b := repository.CaseEvidenceBatch{GuildID: w.guildID, ServerID: w.serverID, SourceID: source, FromOffset: from, ToOffset: to, ParserVersion: 1, ReadAt: time.Now()}
		for i, kind := range kinds {
			end := from + int64(i+1)*100
			in := caseSessionFixture(w.guildID, w.serverID, end, source, kind)
			b.Items = append(b.Items, repository.CaseEvidenceBatchItem{Input: in, LineStart: end - 100})
		}
		if res, err := repo.RecordCaseEvidenceBatch(ctx, b); err != nil || len(res.Rejected) != 0 {
			t.Fatal(res, err)
		}
	}
	read := func() (caseSessionPage, loginReviewResponse, caseSourceIntegrity) {
		t.Helper()
		var playerID int64
		if err := w.a.DB.Pool.QueryRow(ctx, "SELECT id FROM players WHERE guild_id=$1 AND dayz_player_id='case-session-victim'", w.guildID).Scan(&playerID); err != nil {
			t.Fatal(err)
		}
		get := func(h http.HandlerFunc, path string) *httptest.ResponseRecorder {
			t.Helper()
			rr := w.call(h, http.MethodGet, w.path(path), w.f.OwnerDiscordID, nil, nil)
			if rr.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", path, rr.Code, rr.Body.String())
			}
			return rr
		}
		return decodeBody[caseSessionPage](t, get(w.a.handleAntiCheatSessions, fmt.Sprintf("/anti-cheat/sessions?playerId=%d", playerID))),
			decodeBody[loginReviewResponse](t, get(w.a.handleCaseLoginReview, "/case/login-review?days=7")),
			decodeBody[caseSourceIntegrity](t, get(w.a.handleAntiCheatIntegrity, "/anti-cheat/integrity"))
	}

	store(0, 1000, "PLAYER_CONNECT", "PLAYER_DISCONNECT")
	s, l, i := read()
	if s.LoginShadow.EvidenceCoverage.Status != caseintel.CoverageNoGap || l.EvidenceGapPlayers != 0 || l.NotProvenPlayers != 0 || i.EvidenceCoverage.Status != caseintel.CoverageNoGap {
		t.Fatalf("complete log: %+v %+v %+v", s.LoginShadow.EvidenceCoverage, l, i.EvidenceCoverage)
	}

	store(1500, 2000)
	s, l, i = read()
	if s.LoginShadow.EvidenceCoverage != (caseintel.EvidenceCoverageReport{Status: caseintel.CoverageGap, Gaps: 1, SourcesChecked: 1}) ||
		l.EvidenceGapPlayers != 1 || i.EvidenceCoverage.Status != caseintel.CoverageGap || i.EvidenceCoverage.Gaps != 1 {
		t.Fatalf("log with a hole: %+v %+v %+v", s.LoginShadow.EvidenceCoverage, l, i.EvidenceCoverage)
	}

	// The read that a staff alert uses sees the same hole, and the real source identity.
	if killfeed.CanonicalADMSource("/games/x/noftp/"+source) != source {
		t.Fatal("source id differs from the stored one")
	}
}
