package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yourname/dayz-killfeed/internal/config"
	"github.com/yourname/dayz-killfeed/internal/server"
)

// The installation-wide faction activity read is one additive GET. A bot that does not have it
// answers the router's plain 404 (never a 400 or an empty feed), which is what lets the website
// tell "this bot is older" from "there is no activity".
func TestInstallationFactionActivityRouteIsRegisteredAndAbsentOnAnOlderBot(t *testing.T) {
	const path = "/api/saas/organizations/1/installations/2/faction-activity"
	srv, err := server.New(&config.Config{Port: "0", WebsiteAPISecret: "test-secret"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	plain404 := func(what, p string) {
		t.Helper()
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, p, nil))
		if rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "{") {
			t.Fatalf("%s: %d %q, want a plain 404", what, rr.Code, rr.Body.String())
		}
	}
	plain404("a bot without the route", path)

	a := &App{Config: &config.Config{WebsiteAPISecret: "test-secret"}, HTTPServer: srv}
	a.registerFactionHubRoutes()
	// With every Faction Hub route registered, a sibling path nobody registered is still the
	// router's plain 404: no pattern at this level swallows an unknown name.
	plain404("an unregistered sibling path", path+"-unknown")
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
