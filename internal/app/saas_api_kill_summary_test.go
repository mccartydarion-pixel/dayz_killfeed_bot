package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/config"
	"github.com/yourname/dayz-killfeed/internal/server"
)

// fakeKillSummaryStore answers KillsPerHour from memory and records what it was asked.
type fakeKillSummaryStore struct {
	counts []int64
	err    error
	calls  int
	guild  int64
	server int64
	end    time.Time
	hours  int
}

func (f *fakeKillSummaryStore) KillsPerHour(_ context.Context, guildID, serverID int64, end time.Time, hours int) ([]int64, error) {
	f.calls++
	f.guild, f.server, f.end, f.hours = guildID, serverID, end, hours
	return f.counts, f.err
}

var killSummaryAt = time.Date(2026, 12, 24, 18, 30, 15, 0, time.UTC)

func writeKillSummaryFor(store killSummaryStore) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	(&App{}).writeKillSummary(context.Background(), rr, store, 7, 9, killSummaryAt)
	return rr
}

func TestKillSummaryAnswersOneObservationWithTwelveBuckets(t *testing.T) {
	store := &fakeKillSummaryStore{counts: []int64{0, 1, 0, 0, 2, 0, 0, 0, 5, 0, 3, 4}}
	rr := writeKillSummaryFor(store)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	if store.calls != 1 || store.guild != 7 || store.server != 9 || !store.end.Equal(killSummaryAt) || store.hours != 12 {
		t.Fatalf("one read for guild 7, server 9, 12 hours ending at the observation; got %+v", store)
	}
	var out killSummaryResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.ServerID != 9 || out.ObservedAt != "2026-12-24T18:30:15Z" || out.WindowStart != "2026-12-24T06:30:15Z" || out.WindowHours != 12 {
		t.Fatalf("window: %+v", out)
	}
	if out.Total != 15 || len(out.Buckets) != 12 {
		t.Fatalf("total 15 in 12 buckets, got %+v", out)
	}
	var sum int64
	for i, n := range out.Buckets {
		if n != store.counts[i] {
			t.Fatalf("bucket %d: %d, want %d (oldest first, unchanged)", i, n, store.counts[i])
		}
		sum += n
	}
	if sum != out.Total {
		t.Fatalf("buckets sum to %d, total says %d", sum, out.Total)
	}
}

func TestKillSummaryRealZeroIsTwelveZeroBuckets(t *testing.T) {
	rr := writeKillSummaryFor(&fakeKillSummaryStore{counts: make([]int64, 12)})
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), `"total":0`) || !strings.Contains(rr.Body.String(), `"buckets":[0,0,0,0,0,0,0,0,0,0,0,0]`) {
		t.Fatalf("a verified zero is total 0 with twelve explicit zero buckets: %s", rr.Body.String())
	}
}

func TestKillSummaryFailedReadIsAnErrorNeverZeros(t *testing.T) {
	for name, store := range map[string]*fakeKillSummaryStore{
		"query failed":     {err: errors.New("connection refused")},
		"too few buckets":  {counts: make([]int64, 11)},
		"too many buckets": {counts: make([]int64, 13)},
		"no buckets":       {},
		"negative count":   {counts: []int64{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, -1}},
	} {
		rr := writeKillSummaryFor(store)
		if rr.Code != http.StatusInternalServerError {
			t.Fatalf("%s: status %d, want 500: %s", name, rr.Code, rr.Body.String())
		}
		body := rr.Body.String()
		if strings.Contains(body, "buckets") || strings.Contains(body, "total") || !strings.Contains(body, `"code":"INTERNAL_ERROR"`) {
			t.Fatalf("%s: an error must carry no summary fields: %s", name, body)
		}
		if strings.Contains(body, "connection refused") {
			t.Fatalf("%s: the raw error must not reach the client: %s", name, body)
		}
	}
}

func TestKillSummaryObservationIsTheWholeSecondServerClock(t *testing.T) {
	a := &App{killSummaryClock: func() time.Time {
		return time.Date(2026, 12, 24, 20, 0, 0, 987654321, time.FixedZone("x", 3600))
	}}
	if got := a.killSummaryNow(); !got.Equal(time.Date(2026, 12, 24, 19, 0, 0, 0, time.UTC)) || got.Location() != time.UTC {
		t.Fatalf("observation %v, want 2026-12-24T19:00:00Z", got)
	}
}

func TestKillSummaryWithoutADatabaseIsUnavailable(t *testing.T) {
	if (&App{}).killSummaryReader() != nil {
		t.Fatal("no database and no seam: there is no store")
	}
	store := &fakeKillSummaryStore{}
	if (&App{killSummary: store}).killSummaryReader() != store {
		t.Fatal("the seam must be used when set")
	}
}

// The field names are the contract with the website (docs/KILL_SUMMARY.md).
func TestKillSummaryContractShape(t *testing.T) {
	rr := writeKillSummaryFor(&fakeKillSummaryStore{counts: []int64{0, 1, 0, 0, 2, 0, 0, 0, 5, 0, 3, 4}})
	const want = `{"serverId":9,"observedAt":"2026-12-24T18:30:15Z","windowStart":"2026-12-24T06:30:15Z","windowHours":12,"total":15,"buckets":[0,1,0,0,2,0,0,0,5,0,3,4]}`
	if got := strings.TrimSpace(rr.Body.String()); got != want {
		t.Fatalf("contract changed:\n got %s\nwant %s", got, want)
	}
}

// The route is registered with the admin routes and refuses a caller with no service secret; a
// bot that does not have the route answers 404, which is what the website reads as "unavailable".
func TestKillSummaryRouteIsRegisteredAndAbsentOnAnOlderBot(t *testing.T) {
	const path = "/api/saas/organizations/1/installations/2/admin/kill-summary"
	srv, err := server.New(&config.Config{Port: "0", WebsiteAPISecret: "test-secret"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	older := httptest.NewRecorder()
	srv.Handler().ServeHTTP(older, httptest.NewRequest(http.MethodGet, path, nil))
	if older.Code != http.StatusNotFound || strings.Contains(older.Body.String(), "{") {
		t.Fatalf("a bot without the route: %d %q, want a plain 404", older.Code, older.Body.String())
	}

	a := &App{Config: &config.Config{WebsiteAPISecret: "test-secret"}, HTTPServer: srv}
	a.registerClientAdminRoutes()
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
	if rr.Code != http.StatusUnauthorized || !strings.Contains(rr.Body.String(), `"code":"UNAUTHORIZED"`) {
		t.Fatalf("registered route without the service secret: %d %s, want 401", rr.Code, rr.Body.String())
	}
	post := httptest.NewRecorder()
	srv.Handler().ServeHTTP(post, httptest.NewRequest(http.MethodPost, path, nil))
	if post.Code != http.StatusMethodNotAllowed {
		t.Fatalf("the route is read-only: POST answered %d", post.Code)
	}
}
