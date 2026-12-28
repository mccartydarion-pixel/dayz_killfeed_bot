package rankroles

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"slices"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/ranked"
)

func TestPlanTouchesOnlyManagedRoles(t *testing.T) {
	managed := []string{"bronze", "silver", "gold"}
	for name, c := range map[string]struct {
		want   string
		held   []string
		add    string
		remove []string
	}{
		"first rank":        {"bronze", []string{"staff", "booster"}, "bronze", nil},
		"already right":     {"silver", []string{"silver", "faction"}, "", nil},
		"promotion":         {"gold", []string{"silver", "staff"}, "gold", []string{"silver"}},
		"duplicates":        {"gold", []string{"bronze", "gold", "silver"}, "", []string{"bronze", "silver"}},
		"back to unranked":  {"", []string{"gold", "staff"}, "", []string{"gold"}},
		"unranked, nothing": {"", []string{"staff"}, "", nil},
	} {
		if got := Plan(c.want, c.held, managed); got.Add != c.add || !slices.Equal(got.Remove, c.remove) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestDue(t *testing.T) {
	now := time.Now()
	past, future, old := now.Add(-time.Minute), now.Add(time.Minute), now.Add(-25*time.Hour)
	s := Settings{Roles: map[ranked.Tier]TierRole{ranked.Gold: {RoleID: "gold"}, ranked.Silver: {RoleID: "silver"}}}
	for name, c := range map[string]struct {
		m       Member
		recheck time.Duration
		due     bool
	}{
		"new and ranked":            {Member{Linked: true, Tier: ranked.Gold}, 0, true},
		"new and unranked":          {Member{Linked: true, Tier: ranked.Unranked}, 0, false},
		"settled":                   {Member{Linked: true, Tier: ranked.Gold, Known: true, GivenRoleID: "gold", CheckedAt: &old}, 0, false},
		"settled, list unreadable":  {Member{Linked: true, Tier: ranked.Gold, Known: true, GivenRoleID: "gold", CheckedAt: &old}, 24 * time.Hour, true},
		"promoted":                  {Member{Linked: true, Tier: ranked.Gold, Known: true, GivenRoleID: "silver", CheckedAt: &past}, 0, true},
		"unlinked":                  {Member{Tier: ranked.Unranked, Known: true, GivenRoleID: "silver", CheckedAt: &past}, 0, true},
		"asked for":                 {Member{Linked: true, Tier: ranked.Gold, Known: true, GivenRoleID: "gold"}, 0, true},
		"failed, wait not over":     {Member{Linked: true, Tier: ranked.Gold, Known: true, GivenRoleID: "silver", CheckedAt: &past, RetryAt: &future}, 0, false},
		"failed, wait over":         {Member{Linked: true, Tier: ranked.Gold, Known: true, GivenRoleID: "gold", CheckedAt: &past, RetryAt: &past}, 0, true},
		"role changed in dashboard": {Member{Linked: true, Tier: ranked.Gold, Known: true, GivenRoleID: "oldgold", CheckedAt: &past}, 0, true},
	} {
		if got := c.m.Due(s, now, c.recheck); got != c.due {
			t.Errorf("%s: due=%v", name, got)
		}
	}
}

func TestDefaultIconsFitDiscord(t *testing.T) {
	for _, tier := range Tiers {
		data, err := DefaultIcon(tier)
		if err != nil {
			t.Fatal(tier, err)
		}
		cfg, kind, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || kind != "png" || cfg.Width != IconSize || cfg.Height != IconSize || len(data) > MaxIconBytes {
			t.Errorf("%s: %v %s %dx%d, %d bytes", tier, err, kind, cfg.Width, cfg.Height, len(data))
		}
		// No glow is left as a square around the shield: the corners are empty.
		img, _ := png.Decode(bytes.NewReader(data))
		for _, at := range [][2]int{{0, 0}, {IconSize - 1, 0}, {0, IconSize - 1}, {IconSize - 1, IconSize - 1}, {18, 118}, {109, 118}} {
			if _, _, _, a := img.At(at[0], at[1]).RGBA(); a != 0 {
				t.Errorf("%s: something is left at %v", tier, at)
			}
		}
		t.Logf("%s %d bytes", tier, len(data))
	}
}

func TestUploadedIcon(t *testing.T) {
	pic := func(w, h int, jpg bool) []byte {
		img := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := range h {
			for x := range w {
				img.Set(x, y, color.NRGBA{uint8(x), uint8(y), 90, 255})
			}
		}
		var b bytes.Buffer
		if jpg {
			_ = jpeg.Encode(&b, img, nil)
		} else {
			_ = png.Encode(&b, img)
		}
		return b.Bytes()
	}
	for name, data := range map[string][]byte{"wide png": pic(400, 100, false), "jpeg": pic(256, 256, true), "smallest": pic(64, 64, false)} {
		out, err := UploadedIcon(data)
		if err != nil {
			t.Fatal(name, err)
		}
		if cfg, _, _ := image.DecodeConfig(bytes.NewReader(out)); cfg.Width != IconSize || cfg.Height != IconSize {
			t.Errorf("%s: %dx%d", name, cfg.Width, cfg.Height)
		}
	}
	for name, data := range map[string][]byte{"empty": nil, "text": []byte("<svg/>"), "too small": pic(32, 32, false), "too large": pic(2049, 64, false), "cut off": pic(256, 256, false)[:400]} {
		if _, err := UploadedIcon(data); !errors.Is(err, ErrIcon) {
			t.Errorf("%s was accepted: %v", name, err)
		}
	}
}
