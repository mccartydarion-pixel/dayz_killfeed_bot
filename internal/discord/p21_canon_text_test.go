package discord

import "testing"

// Production, 2026-12-26 (build a9c9be3, read-only log): Discord's reply to a card was one
// character shorter than the text sent - a U+0336 (combining long stroke overlay) sent before a
// space was not in the reply. A card looked for by its text must still be recognised.
func TestP21CanonTextIgnoresACombiningMarkDiscordDropped(t *testing.T) {
	sent := "Killed by Alpha\u0336 with M4-A1"
	reply := "Killed by Alpha with M4-A1"
	if canonText(sent) != canonText(reply) {
		t.Fatalf("a dropped combining mark must not make the card unrecognisable:\n sent  %q\n reply %q", canonText(sent), canonText(reply))
	}
	if canonText("Killed by Alpha with M4-A1") == canonText("Killed by Alpho with M4-A1") {
		t.Fatal("cards that read differently must stay different")
	}
	if canonText("caf\u00e9") == canonText("cafe") {
		t.Fatal("a precomposed letter is a letter of its own and stays different")
	}
}
