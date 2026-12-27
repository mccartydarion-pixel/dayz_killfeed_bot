package bankcard

import (
	"bytes"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/ranked"
)

func sample() Card {
	return Card{Bank: "Champions Bank", Player: "SurvivorOne", Account: 40213, Balance: 1284500, Wallet: 12750, Position: 3, Tier: ranked.Gold}
}

func TestRenderIsStableAndTheRightSize(t *testing.T) {
	a, err := Render(sample())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Render(sample())
	if !bytes.Equal(a, b) {
		t.Fatal("the same card gave different bytes")
	}
	img, err := png.Decode(bytes.NewReader(a))
	if err != nil || img.Bounds().Dx() != Width || img.Bounds().Dy() != Height {
		t.Fatalf("%v %v", img, err)
	}
	if len(a) > 700<<10 {
		t.Fatalf("%d KB is too much to send to a phone", len(a)>>10)
	}
	richer := sample()
	richer.Balance++
	if c, _ := Render(richer); bytes.Equal(a, c) {
		t.Fatal("the balance is not on the card")
	}
}

func TestRenderSurvivesAnyName(t *testing.T) {
	for _, c := range []Card{{}, {Player: strings.Repeat("W", 200), Bank: strings.Repeat("Bank ", 60), Balance: 999_999_999_999_999, Wallet: 999_999_999_999_999, Position: 1 << 40},
		{Player: "\u202e\x00😀プレイヤー", Bank: "@everyone", Tier: "NOPE"}} {
		if _, err := Render(c); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRenderTogether(t *testing.T) {
	var wg sync.WaitGroup
	for n := 0; n < 8; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := Render(sample()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}

// TestPreview writes cards to BANK_PREVIEW_DIR for looking at.
func TestPreview(t *testing.T) {
	dir := os.Getenv("BANK_PREVIEW_DIR")
	if dir == "" {
		t.Skip("BANK_PREVIEW_DIR is not set")
	}
	long := Card{Bank: "The Reserve of Chernarus", Player: "xX_VeryLongGamertagName_Xx", Account: 7, Balance: 987654321000, Wallet: 0}
	for name, c := range map[string]Card{"card.png": sample(), "card-long.png": long, "card-new.png": {Bank: "Champions Bank", Player: "New Player", Account: 12}} {
		start := time.Now()
		b, err := Render(c)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s %d KB in %s", name, len(b)>>10, time.Since(start))
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func BenchmarkRender(b *testing.B) {
	for n := 0; n < b.N; n++ {
		if _, err := Render(sample()); err != nil {
			b.Fatal(err)
		}
	}
}
