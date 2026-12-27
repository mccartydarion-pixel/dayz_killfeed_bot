//go:build integration

package app

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// A statement on stored credentials that really is slow is listed by the admin health view
// without its text (Phase 2.3; it named the credential columns before).
func TestP23SlowCredentialStatementIsListedWithoutItsText(t *testing.T) {
	w := newAdminWorld(t)
	if _, err := w.a.DB.Pool.Exec(context.Background(), `SELECT credential_ciphertext, credential_nonce, credential_key_version, pg_sleep(0.4) FROM (SELECT 1) one LEFT JOIN nitrado_connections n ON n.id=-1`); err != nil {
		t.Fatal(err)
	}
	rr := w.allRoutes()["health"](adminFounderID)
	if rr.Code != http.StatusOK {
		t.Fatalf("health: %d", rr.Code)
	}
	body := rr.Body.String()
	for _, bad := range []string{"credential_ciphertext", "credential_nonce", "key_version"} {
		if strings.Contains(body, bad) {
			t.Errorf("the admin health view names %q", bad)
		}
	}
	if !strings.Contains(body, "queryGroups") {
		t.Fatal("the slow statement was not listed at all: this test proved nothing")
	}
}
