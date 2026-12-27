package app

import "testing"

// The admin snapshot lists statements by the time they took, so any statement can be listed.
func TestP23AdminSnapshotKeepsCredentialColumnsOut(t *testing.T) {
	if got := adminStatementText("INSERT INTO nitrado_connections(guild_id, Credential_nonce) VALUES(?)"); got != "(statement on stored credentials)" {
		t.Fatal(got)
	}
	const other = "SELECT ? FROM players"
	if got := adminStatementText(other); got != other {
		t.Fatal(got)
	}
}
