package identitycard

import (
	"bytes"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yourname/dayz-killfeed/internal/ranked"
)

func sample() Card {
	return Card{Gamertag: "Sample_Raven", Platform: "PlayStation", Server: "VENDETTA® Chernarus", Reference: "CHM-000981", Faction: "Night Watch", Tier: ranked.Diamond, RP: 21450, Proven: true}
}

func TestRender(t *testing.T) {
	a, err := Render(sample())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Render(sample())
	img, err := png.Decode(bytes.NewReader(a))
	if err != nil || !bytes.Equal(a, b) || img.Bounds().Dx() != Width || img.Bounds().Dy() != Height || len(a) > 900<<10 {
		t.Fatalf("%v stable=%v %d KB", err, bytes.Equal(a, b), len(a)>>10)
	}
	other := sample()
	other.Proven = false
	if c, _ := Render(other); bytes.Equal(a, c) {
		t.Fatal("a link that was never proven looks proven")
	}
	for _, c := range []Card{{}, {Gamertag: strings.Repeat("W", 200), Server: strings.Repeat("x", 300), Faction: strings.Repeat("F", 99), Tier: "NOPE"}} {
		if _, err := Render(c); err != nil {
			t.Fatal(err)
		}
	}
	if s, err := Sign(); err != nil || len(s) == 0 {
		t.Fatal(err)
	}
}

// TestPreview writes the pictures to IDENTITY_PREVIEW_DIR for looking at.
func TestPreview(t *testing.T) {
	dir := os.Getenv("IDENTITY_PREVIEW_DIR")
	if dir == "" {
		t.Skip("IDENTITY_PREVIEW_DIR is not set")
	}
	old := Card{Gamertag: "Old Link", Platform: "Xbox", Server: "VENDETTA®", Reference: "CHM-000012"}
	for name, c := range map[string]Card{"identity-card.png": sample(), "identity-card-unproven.png": old} {
		b, err := Render(c)
		if err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(dir, name), b, 0o644)
	}
	s, _ := Sign()
	_ = os.WriteFile(filepath.Join(dir, "identity-sign.png"), s, 0o644)
}

func BenchmarkRender(b *testing.B) {
	for n := 0; n < b.N; n++ {
		if _, err := Render(sample()); err != nil {
			b.Fatal(err)
		}
	}
}
