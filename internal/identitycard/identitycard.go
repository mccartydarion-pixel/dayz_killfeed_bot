// Package identitycard draws the CHAMPIONS® identity card and the link channel's sign: obsidian,
// crimson and gold PNGs (docs/ACCOUNT_LINK.md). Like internal/bankcard it uses the Champion Card's
// fonts and shapes, reads nothing and keeps nothing: the same Card always gives the same bytes.
package identitycard

import (
	"image/color"
	"math"
	"strings"
	"sync"

	"github.com/yourname/dayz-killfeed/internal/playercard"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/ranked"
)

const (
	Width      = 960
	Height     = 540
	SignHeight = 300
)

// Card is what a card shows. An empty field is left off the card, never filled with a guess.
type Card struct {
	Gamertag  string
	Platform  string // "PlayStation", "Xbox"
	Server    string
	Reference string // CHM-000981
	Faction   string
	Tier      ranked.Tier
	RP        int64
	Proven    bool // ownership proven, rather than linked by name in the past
}

var (
	obsidian = playercard.RGB(0x09090B)
	slate    = playercard.RGB(0x191519)
	crimson  = playercard.RGB(0xD60F1D)
	ember    = playercard.RGB(0x5C0A12)
	gold     = playercard.RGB(0xE0B955)
	goldPale = playercard.RGB(0xF7E3A1)
	white    = playercard.RGB(0xF6F2EA)
	muted    = playercard.RGB(0xA49CA0)
)

var (
	baseOnce sync.Once
	basePix  []uint8
	baseErr  error
)

// blank is a surface with the part every card shares, painted once per process.
func blank() (*playercard.Surface, error) {
	baseOnce.Do(func() {
		s, err := playercard.NewSurface(Width, Height)
		if err != nil {
			baseErr = err
			return
		}
		paint(s, Width, Height)
		s.FillRect(64, 118, 72, 4, crimson, 1)
		s.FillRect(64, 398, Width-128, 1, gold, 0.35)
		basePix, baseErr = s.Image().Pix, s.Err()
	})
	if baseErr != nil {
		return nil, baseErr
	}
	s, err := playercard.NewSurface(Width, Height)
	if err == nil {
		copy(s.Image().Pix, basePix)
	}
	return s, err
}

// paint is the obsidian ground: near-black, a crimson ember low on the right, faint facets, and a
// double gold edge.
func paint(s *playercard.Surface, w, h int) {
	img := s.Image()
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			fx, fy := float64(x)/float64(w), float64(y)/float64(h)
			col := playercard.Lerp(obsidian, slate, 0.7*(fx+fy)/2)
			dx, dy := (fx-1.02)/0.55, (fy-0.9)/0.8
			col = playercard.Lerp(col, ember, 0.75*math.Exp(-(dx*dx+dy*dy)*1.6))
			if m := math.Mod(float64(x)+0.6*float64(y), 96); m < 1.2 && fx > 0.45 {
				col = playercard.Lerp(col, gold, 0.07*(fx-0.45)*2)
			}
			img.SetRGBA(x, y, col)
		}
	}
	s.RoundRectBorder(14, 14, float64(w-28), float64(h-28), 30, 3, playercard.Alpha(gold, 0.95))
	s.RoundRectBorder(22, 22, float64(w-44), float64(h-44), 24, 1, playercard.Alpha(goldPale, 0.25))
}

// Render draws the card.
func Render(c Card) ([]byte, error) {
	s, err := blank()
	if err != nil {
		return nil, err
	}
	const left, right = 64, Width - 64
	label := playercard.Style{Face: playercard.FaceLabel, Size: 17, Track: 0.16}
	s.Text(left, 90, playercard.Style{Face: playercard.FaceDisplay, Size: 34, Track: 0.06}, gold, -1, "CHAMPIONS®")
	s.Text(right, 86, playercard.Style{Face: playercard.FaceLabel, Size: 19, Track: 0.2}, white, 1, "IDENTITY PASSPORT")

	s.Text(left, 188, label, muted, -1, strings.ToUpper(strings.TrimSpace(c.Platform+" identity")))
	st, name := s.Fit(playercard.Style{Face: playercard.FaceDisplay}, []float64{80, 68, 56, 46, 38, 30}, right-left-190, presentation.CleanName(c.Gamertag, 40))
	s.Text(left, 262, st, white, -1, name)
	if c.Server != "" {
		sv, text := s.Fit(playercard.Style{Face: playercard.FaceBody}, []float64{26, 23, 20}, right-left-190, presentation.CleanName(c.Server, 60))
		s.Text(left, 306, sv, muted, -1, text)
	}
	badge(s, left, 330, c.Proven)
	if c.Tier != "" {
		if emblem, err := playercard.TierEmblem(c.Tier, 150); err == nil {
			s.DrawImage(emblem, right-160, 176, 1)
		}
	}

	x := left
	column := func(title, value string, col color.Color, width int) {
		if value == "" {
			return
		}
		s.Text(x, 432, playercard.Style{Face: playercard.FaceLabel, Size: 15, Track: 0.14}, muted, -1, title)
		vs, v := s.Fit(playercard.Style{Face: playercard.FaceDisplay}, []float64{32, 28, 24, 20}, width-24, value)
		s.Text(x, 474, vs, col, -1, v)
		x += width
	}
	if c.Tier != "" {
		column("RANKED", strings.ToUpper(string(c.Tier))+"  "+presentation.FormatThousands(c.RP)+" RP", goldPale, 340)
	}
	if strings.TrimSpace(c.Faction) != "" { // CleanName says "Unknown" for nothing
		column("FACTION", presentation.CleanName(c.Faction, 40), white, 290)
	}
	s.Text(right, 432, playercard.Style{Face: playercard.FaceLabel, Size: 15, Track: 0.14}, muted, 1, "REFERENCE")
	s.Text(right, 474, playercard.Style{Face: playercard.FaceBody, Size: 25, Track: 0.1}, gold, 1, c.Reference)
	return s.PNG()
}

func badge(s *playercard.Surface, x, y int, proven bool) {
	text, col := "LINKED", playercard.RGB(0xA49CA0)
	if proven {
		text, col = "VERIFIED", gold
	}
	st := playercard.Style{Face: playercard.FaceLabel, Size: 19, Track: 0.18}
	w := s.Measure(st, text) + 58
	s.RoundRect(float64(x), float64(y), float64(w), 40, 20, playercard.Alpha(obsidian, 0.85))
	s.RoundRectBorder(float64(x), float64(y), float64(w), 40, 20, 2, playercard.Alpha(col, 0.95))
	s.RoundRect(float64(x+17), float64(y+14), 12, 12, 6, playercard.Alpha(col, 1))
	s.Text(x+38, y+27, st, col, -1, text)
}

var (
	signOnce sync.Once
	signPNG  []byte
	signErr  error
)

// Sign is the picture of the public link channel. It shows nobody's data, so there is one.
func Sign() ([]byte, error) {
	signOnce.Do(func() {
		s, err := playercard.NewSurface(Width, SignHeight)
		if err != nil {
			signErr = err
			return
		}
		paint(s, Width, SignHeight)
		const mid = Width / 2
		s.Text(mid, 82, playercard.Style{Face: playercard.FaceLabel, Size: 21, Track: 0.3}, gold, 0, "CHAMPIONS® IDENTITY NETWORK")
		s.FillRect(mid-40, 100, 80, 3, crimson, 1)
		s.Text(mid, 166, playercard.Style{Face: playercard.FaceDisplay, Size: 58}, white, 0, "YOUR IDENTITY.")
		s.Text(mid, 222, playercard.Style{Face: playercard.FaceDisplay, Size: 58}, goldPale, 0, "YOUR LEGACY.")
		s.Text(mid, 260, playercard.Style{Face: playercard.FaceLabel, Size: 19, Track: 0.22}, muted, 0, "CONNECT.  COMPETE.  CONQUER.")
		signPNG, signErr = s.PNG()
	})
	return signPNG, signErr
}
