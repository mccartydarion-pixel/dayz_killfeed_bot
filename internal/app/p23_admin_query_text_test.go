package app

import (
	"strings"
	"testing"
)

// Phase 2.3: the admin health view lists the slow statements' text (Phase 2.2). A slow write of a
// Nitrado connection then put the credential column names into the response, which
// TestAdminResponsesNeverContainSecrets forbids; it showed only when that statement was slow.
func TestP23AdminQueryTextWithholdsCredentialStatements(t *testing.T) {
	for _, sql := range []string{
		"INSERT INTO nitrado_connections(guild_id, credential_ciphertext, credential_nonce, credential_key_version) VALUES(?)",
		"SELECT CREDENTIAL_CIPHERTEXT FROM nitrado_connections WHERE id=?",
	} {
		got := strings.ToLower(adminQueryText(sql))
		for _, bad := range []string{"credential_", "ciphertext", "nonce", "key_version"} {
			if strings.Contains(got, bad) {
				t.Errorf("adminQueryText(%q) = %q, still names %q", sql, got, bad)
			}
		}
	}
	if sql := "UPDATE players SET last_seen=? WHERE id=?"; adminQueryText(sql) != sql {
		t.Errorf("an ordinary statement was changed: %q", adminQueryText(sql))
	}
}
