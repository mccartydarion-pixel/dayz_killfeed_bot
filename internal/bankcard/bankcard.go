// Package bankcard draws a player's bank card: a black-and-gold PNG with their name and what they
// have in the bank (docs/BANKING.md). It uses the Champion Card's own fonts and shapes, reads
// nothing and keeps nothing: the same Card always gives the same bytes.
package bankcard

import (
	"fmt"
	"image/color"
	"math"
	"strings"
	"sync"

	"github.com/yourname/dayz-killfeed/internal/playercard"
	"github.com/yourname/dayz-killfeed/internal/presentation"
	"github.com/yourname/dayz-killfeed/internal/ranked"
)

// Width and Height are a bank card's own proportions, at a size that stays readable on a phone.
const (
	Width  = 960
	Height = 540
)

// Card is what a card shows.
type Card struct {
	Bank   string // the bank's name
	Player string
	// Account is the last digits on the card, for telling two cards apart. It is decoration: no
	// command or form takes it.
	Account  int64
	Balance  int64 // in the bank
	Wallet   int64
	Position int64       // place on the rich list; 0 = not shown
	Tier     ranked.Tier // Ranked tier this season; "" = not shown
}

var (
	black    = playercard.RGB(0x08080A)
	coal     = playercard.RGB(0x1B1812)
	goldDeep = playercard.RGB(0x8A6A1F)
	gold     = playercard.RGB(0xD9B24A)
	goldPale = playercard.RGB(0xF7E3A1)
	white    = playercard.RGB(0xF7F4EA)
	muted    = playercard.RGB(0xA59C86)
)

var (
	plasticOnce sync.Once
	plastic     []uint8
	plasticErr  error
)

// blank is a surface with the part every card shares already on it, painted once per process.
func blank() (*playercard.Surface, error) {
	plasticOnce.Do(func() {
		s, err := playercard.NewSurface(Width, Height)
		if err != nil {
			plasticErr = err
			return
		}
		paintPlastic(s)
		plastic, plasticErr = s.Image().Pix, s.Err()
	})
	if plasticErr != nil {
		return nil, plasticErr
	}
	s, err := playercard.NewSurface(Width, Height)
	if err == nil {
		copy(s.Image().Pix, plastic)
	}
	return s, err
}

func paintPlastic(s *playercard.Surface) {
	// Near-black, warming towards the lower right, with one soft diagonal sheen.
	img := s.Image()
	for y := 0; y < Height; y++ {
		for x := 0; x < Width; x++ {
			t := (float64(x)/Width + float64(y)/Height) / 2
			col := playercard.Lerp(black, coal, t*t*1.2)
			d := (float64(x) - 0.55*float64(y) - 520) / 150
			col = playercard.Lerp(col, goldDeep, 0.16*math.Exp(-d*d))
			img.SetRGBA(x, y, col)
		}
	}
	// Fine engraved rings in the lower right corner.
	for y := 0; y < Height; y++ {
		for x := Width / 2; x < Width; x++ {
			r := math.Hypot(float64(x-Width-40), float64(y-Height-60))
			if m := math.Mod(r, 34); r > 150 && r < 560 && m < 1.6 {
				img.SetRGBA(x, y, playercard.Lerp(img.RGBAAt(x, y), gold, 0.20*(1-r/600)))
			}
		}
	}
	s.RoundRectBorder(14, 14, Width-28, Height-28, 34, 3, playercard.Alpha(gold, 0.95))
	s.RoundRectBorder(22, 22, Width-44, Height-44, 28, 1, playercard.Alpha(goldPale, 0.28))
	chip(s, 64, 132)
}

// Render draws the card.
func Render(c Card) ([]byte, error) {
	s, err := blank()
	if err != nil {
		return nil, err
	}
	const left, right = 64, Width - 64
	label := playercard.Style{Face: playercard.FaceLabel, Size: 19, Track: 0.16}
	brand := playercard.Style{Face: playercard.FaceDisplay, Size: 34, Track: 0.06}
	s.Text(left, 90, brand, gold, -1, "CHAMPIONS®")
	bank, name := s.Fit(playercard.Style{Face: playercard.FaceLabel, Track: 0.06}, []float64{24, 21, 18}, 440, strings.ToUpper(presentation.CleanName(c.Bank, 48)))
	s.Text(right, 88, bank, white, 1, name)

	s.Text(left, 262, label, muted, -1, "BANK BALANCE")
	amount := presentation.FormatThousands(c.Balance)
	st, text := s.Fit(playercard.Style{Face: playercard.FaceDisplay}, []float64{84, 72, 60, 48, 38}, right-left-90, amount)
	w := s.Text(left, 340, st, goldPale, -1, text)
	s.Text(left+w+18, 340, playercard.Style{Face: playercard.FaceLabel, Size: 28}, gold, -1, "pts")

	number := playercard.Style{Face: playercard.FaceBody, Size: 25, Track: 0.14}
	s.Text(left, 396, number, muted, -1, fmt.Sprintf("••••  ••••  %04d", c.Account%10000))
	s.Text(right, 396, playercard.Style{Face: playercard.FaceBody, Size: 23}, muted, 1, "Wallet  "+presentation.FormatThousands(c.Wallet)+" pts")

	s.FillRect(left, 420, right-left, 1, gold, 0.35)
	edge := right
	if c.Position > 0 {
		place := "#" + presentation.FormatThousands(c.Position)
		ps := playercard.Style{Face: playercard.FaceDisplay, Size: 34}
		s.Text(right, 482, ps, gold, 1, place)
		s.Text(right, 446, playercard.Style{Face: playercard.FaceLabel, Size: 15, Track: 0.14}, muted, 1, "RICH LIST")
		edge = right - max(s.Measure(ps, place), 120) - 30
	}
	if c.Tier != "" {
		if emblem, err := playercard.TierEmblem(c.Tier, 58); err == nil {
			s.DrawImage(emblem, edge-58, 434, 1)
			edge -= 58 + 26
		}
	}
	ns, player := s.Fit(playercard.Style{Face: playercard.FaceDisplay}, []float64{36, 31, 27, 23}, edge-left-20, presentation.CleanName(c.Player, 48))
	s.Text(left, 446, playercard.Style{Face: playercard.FaceLabel, Size: 15, Track: 0.14}, muted, -1, "ACCOUNT HOLDER")
	s.Text(left, 484, ns, white, -1, player)
	return s.PNG()
}

// chip draws the contact plate and the contactless waves beside it.
func chip(s *playercard.Surface, x, y int) {
	const w, h = 84, 64
	img := s.Image()
	s.RoundRect(float64(x), float64(y), w, h, 12, playercard.Alpha(gold, 1))
	for i := 0; i < h; i++ { // brushed metal
		for j := 0; j < w; j++ {
			if img.RGBAAt(x+j, y+i) == gold {
				img.SetRGBA(x+j, y+i, playercard.Lerp(goldPale, goldDeep, float64(i+j)/float64(w+h)))
			}
		}
	}
	line := func(lx, ly, lw, lh int) { s.FillRect(x+lx, y+ly, lw, lh, color.RGBA{0x3A, 0x2C, 0x0C, 0xFF}, 0.75) }
	line(0, 21, 28, 2)
	line(0, 41, 28, 2)
	line(56, 21, 28, 2)
	line(56, 41, 28, 2)
	line(28, 0, 2, h)
	line(54, 0, 2, h)
	cx, cy := float64(x+w+18), float64(y+h/2)
	for py := y; py < y+h; py++ {
		for px := x + w + 18; px < x+w+70; px++ {
			dx, dy := float64(px)-cx, float64(py)-cy
			if math.Abs(dy) > dx*0.95 {
				continue
			}
			r := math.Hypot(dx, dy)
			for _, ring := range []float64{16, 27, 38} {
				if a := 1.9 - math.Abs(r-ring); a > 0 {
					img.SetRGBA(px, py, playercard.Lerp(img.RGBAAt(px, py), gold, math.Min(a, 1)*0.9))
				}
			}
		}
	}
}

// SignHeight is the height of the sign; it is as wide as a card.
const SignHeight = 300

// RenderSign draws the bank's sign for the public terminal: its name, and nobody's figures.
func RenderSign(bank string) ([]byte, error) {
	s, err := playercard.NewSurface(Width, SignHeight)
	if err != nil {
		return nil, err
	}
	img := s.Image()
	for y := 0; y < SignHeight; y++ {
		for x := 0; x < Width; x++ {
			d := (float64(x) - Width/2) / 330
			e := (float64(y) - SignHeight/2) / 150
			img.SetRGBA(x, y, playercard.Lerp(black, goldDeep, 0.17*math.Exp(-d*d-e*e)))
		}
	}
	s.RoundRectBorder(12, 12, Width-24, SignHeight-24, 26, 3, playercard.Alpha(gold, 0.95))
	s.RoundRectBorder(20, 20, Width-40, SignHeight-40, 20, 1, playercard.Alpha(goldPale, 0.28))
	const mid = Width / 2
	s.Text(mid, 92, playercard.Style{Face: playercard.FaceLabel, Size: 22, Track: 0.3}, gold, 0, "CHAMPIONS®")
	st, name := s.Fit(playercard.Style{Face: playercard.FaceDisplay}, []float64{72, 62, 52, 44, 36, 30}, Width-140, presentation.CleanName(bank, 48))
	s.Text(mid, 176, st, goldPale, 0, name)
	s.FillRect(mid-70, 206, 140, 2, gold, 0.8)
	s.Text(mid, 246, playercard.Style{Face: playercard.FaceBody, Size: 22, Track: 0.1}, muted, 0, "Private banking for every survivor")
	return s.PNG()
}
