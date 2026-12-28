package rankroles

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"

	xdraw "golang.org/x/image/draw"

	"github.com/yourname/dayz-killfeed/internal/playercard"
	"github.com/yourname/dayz-killfeed/internal/ranked"
)

// Discord shows a role icon at about 20 px and refuses files over 256 KB.
const (
	IconSize     = 128
	MaxIconBytes = 256 << 10
	minUpload    = 64
	maxUpload    = 2048
)

// ErrIcon is an uploaded picture that can't be a role icon; the text is for the owner.
var ErrIcon = errors.New("the icon must be a PNG or JPEG picture of 64 to 2048 pixels")

// DefaultIcon is a tier's own emblem as a role icon. The soft glow around the shield is taken away, so
// the shield itself fills the few pixels Discord gives it; the drawing is not changed.
func DefaultIcon(t ranked.Tier) ([]byte, error) {
	raw, err := playercard.EmblemPNG(t)
	if err != nil {
		return nil, err
	}
	src, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("decode %s emblem: %w", t, err)
	}
	return encodeIcon(withoutGlow(src), solidBounds(src))
}

// withoutGlow clears what is mostly see-through and keeps the shield's smooth edge.
func withoutGlow(src image.Image) image.Image {
	const from, to = 0x90, 0xF0 // opacity: nothing below, unchanged above
	b := src.Bounds()
	dst := image.NewNRGBA(b)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c := color.NRGBAModel.Convert(src.At(x, y)).(color.NRGBA)
			if a := int(c.A); a < to {
				c.A = uint8(max(0, a-from) * to / (to - from))
			}
			dst.SetNRGBA(x, y, c)
		}
	}
	return dst
}

// UploadedIcon checks an owner's picture and fits it, whole and centred, into a role icon.
func UploadedIcon(data []byte) ([]byte, error) {
	cfg, kind, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (kind != "png" && kind != "jpeg") || min(cfg.Width, cfg.Height) < minUpload || max(cfg.Width, cfg.Height) > maxUpload {
		return nil, ErrIcon // the size is checked before any pixel is decoded
	}
	decode := png.Decode
	if kind == "jpeg" {
		decode = jpeg.Decode
	}
	src, err := decode(bytes.NewReader(data))
	if err != nil {
		return nil, ErrIcon
	}
	return encodeIcon(src, src.Bounds())
}

// solidBounds is the part of an emblem that is not just its glow or shadow.
func solidBounds(img image.Image) image.Rectangle {
	b := img.Bounds()
	out := image.Rectangle{}
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if _, _, _, a := img.At(x, y).RGBA(); a >= 0xC000 {
				out = out.Union(image.Rect(x, y, x+1, y+1))
			}
		}
	}
	if out.Empty() {
		return b
	}
	return out.Inset(-2).Intersect(b)
}

func encodeIcon(src image.Image, from image.Rectangle) ([]byte, error) {
	side := max(from.Dx(), from.Dy())
	w, h := max(1, from.Dx()*IconSize/side), max(1, from.Dy()*IconSize/side)
	x, y := (IconSize-w)/2, (IconSize-h)/2
	dst := image.NewNRGBA(image.Rect(0, 0, IconSize, IconSize))
	xdraw.CatmullRom.Scale(dst, image.Rect(x, y, x+w, y+h), src, from, draw.Src, nil)
	var out bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestCompression}).Encode(&out, dst); err != nil {
		return nil, err
	}
	if out.Len() > MaxIconBytes {
		return nil, ErrIcon
	}
	return out.Bytes(), nil
}
