package tray

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"strconv"
	"sync"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// A tray icon has no badge API: fyne/systray hands the shell a raster icon and
// that is all. To show "3 unread" the number has to be painted into the icon
// itself, so the unread state is rendered on demand and cached per count —
// counts change rarely, and re-encoding a PNG on every refresh would be waste.

const (
	// badgeScale multiplies the embedded 32px artwork before the badge is
	// painted. A 32px canvas leaves roughly ten pixels for a glyph, which is
	// illegible once the panel scales the icon down to its slot; rendering at
	// 2x gives the number real pixels and keeps the circle edge smooth.
	badgeScale = 2

	// badgeFraction is the badge diameter as a fraction of the canvas
	// (numerator/denominator). At 3/4 the count is the dominant element of the
	// icon, which is what makes it readable at panel size.
	badgeFractionNum = 3
	badgeFractionDen = 4

	// maxBadgeText is the largest count drawn verbatim; above it the badge
	// shows "99+".
	maxBadgeText = 99
)

var (
	badgeFaceMu    sync.Mutex
	badgeFaceCache = map[float64]font.Face{}

	badgeFontOnce sync.Once
	badgeFont     *opentype.Font
	badgeFontErr  error

	badgeCacheMu sync.Mutex
	badgeCache   = make(map[badgeKey][]byte)
)

type badgeKey struct {
	state byte // 0 = read, 1 = unread
	dark  bool
	count int
}

// badgeLabel is the text painted in the badge. Anything above 99 is clamped to
// "99+": three glyphs are already the most the badge can carry legibly.
func badgeLabel(n int) string {
	if n <= 0 {
		return ""
	}
	if n > maxBadgeText {
		return "99+"
	}
	return strconv.Itoa(n)
}

// parsedFont parses the bundled font once. Rendering falls back to the plain
// icon when the font cannot be used, so a font change can never take the tray
// down.
func parsedFont() (*opentype.Font, error) {
	badgeFontOnce.Do(func() {
		badgeFont, badgeFontErr = opentype.Parse(goregular.TTF)
	})
	return badgeFont, badgeFontErr
}

// badgeFace returns a face at the given pixel size, cached: only a handful of
// sizes are ever requested (one per digit count), and creating a face is the
// expensive half of rendering.
func badgeFace(size float64) (font.Face, error) {
	badgeFaceMu.Lock()
	defer badgeFaceMu.Unlock()

	if face, ok := badgeFaceCache[size]; ok {
		return face, nil
	}
	fnt, err := parsedFont()
	if err != nil {
		return nil, err
	}
	face, err := opentype.NewFace(fnt, &opentype.FaceOptions{
		Size:    size,
		DPI:     72,
		Hinting: font.HintingFull,
	})
	if err != nil {
		return nil, err
	}
	badgeFaceCache[size] = face
	return face, nil
}

// badgeIcon returns the icon bytes for a count and colour scheme, with the
// count painted into a red dot when it is non-zero. Results are cached; the
// returned slice must be treated as read-only.
func badgeIcon(base []byte, count int, dark bool) []byte {
	if count <= 0 {
		return base
	}
	key := badgeKey{state: 1, dark: dark, count: count}
	if count > maxBadgeText {
		key.count = maxBadgeText + 1
	}

	badgeCacheMu.Lock()
	if cached, ok := badgeCache[key]; ok {
		badgeCacheMu.Unlock()
		return cached
	}
	badgeCacheMu.Unlock()

	rendered := renderBadge(base, count)
	if rendered == nil {
		return base
	}

	badgeCacheMu.Lock()
	// Bound the cache: counts beyond 99 all share one key, so this can only
	// grow to ~2*101 entries — no eviction needed.
	badgeCache[key] = rendered
	badgeCacheMu.Unlock()
	return rendered
}

// renderBadge paints the count into a red circle in the icon's top-right
// corner. It returns nil when the source cannot be decoded, letting the caller
// keep the plain icon.
func renderBadge(base []byte, count int) []byte {
	img, err := png.Decode(bytes.NewReader(base))
	if err != nil {
		return nil
	}
	src := img.Bounds()
	if src.Dx() < 16 || src.Dy() < 16 {
		return nil
	}

	// Upscale before painting so the glyph has enough pixels to survive the
	// panel shrinking the icon into its slot. The result is scaled back down to
	// the original icon size below: shells expect the tray pixmap at the same
	// size as the plain artwork, so the badge grows within the icon rather than
	// the icon growing on the panel.
	side := src.Dx() * badgeScale
	canvas := image.NewRGBA(image.Rect(0, 0, side, side))
	xdraw.CatmullRom.Scale(canvas, canvas.Bounds(), img, src, draw.Src, nil)

	diameter := side * badgeFractionNum / badgeFractionDen
	radius := diameter / 2
	margin := side / 32
	cx := side - radius - margin
	cy := radius + margin

	fillCircle(canvas, cx, cy, radius, color.RGBA{R: 220, G: 38, B: 38, A: 255})
	fillCircle(canvas, cx, cy, radius-1, color.RGBA{R: 239, G: 68, B: 68, A: 255})

	label := badgeLabel(count)
	fontSize := float64(diameter) * 0.58
	if len(label) >= 3 {
		fontSize = float64(diameter) * 0.42
	}
	if face, ferr := badgeFace(fontSize); ferr == nil {
		d := &font.Drawer{
			Dst:  canvas,
			Src:  image.NewUniform(color.White),
			Face: face,
		}
		w := d.MeasureString(label).Ceil()
		m := face.Metrics()
		baseline := cy + (m.Ascent-m.Descent).Round()/2
		d.Dot = fixed.P(cx-w/2, baseline)
		d.DrawString(label)
	}

	// Downsample back to the embedded artwork's size, which is what the shell
	// expects from every other tray icon.
	dst := image.NewRGBA(image.Rect(0, 0, src.Dx(), src.Dy()))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), canvas, canvas.Bounds(), draw.Src, nil)

	var buf bytes.Buffer
	if err := png.Encode(&buf, dst); err != nil {
		return nil
	}
	return buf.Bytes()
}

// fillCircle draws an anti-aliased filled circle with a one-pixel soft edge.
// Anti-aliasing matters here: a large circle drawn with hard pixels reads as a
// jagged blob on every shell that scales the tray icon.
func fillCircle(dst *image.RGBA, cx, cy, r int, c color.RGBA) {
	if r <= 0 {
		return
	}
	rr := float64(r)
	bounds := dst.Bounds()
	for y := cy - r - 1; y <= cy+r+1; y++ {
		if y < bounds.Min.Y || y >= bounds.Max.Y {
			continue
		}
		for x := cx - r - 1; x <= cx+r+1; x++ {
			if x < bounds.Min.X || x >= bounds.Max.X {
				continue
			}
			dx := float64(x - cx)
			dy := float64(y - cy)
			coverage := rr + 0.5 - math.Sqrt(dx*dx+dy*dy)
			if coverage <= 0 {
				continue
			}
			if coverage > 1 {
				coverage = 1
			}
			i := dst.PixOffset(x, y)
			inv := 1 - coverage
			dst.Pix[i+0] = uint8(float64(c.R)*coverage + float64(dst.Pix[i+0])*inv)
			dst.Pix[i+1] = uint8(float64(c.G)*coverage + float64(dst.Pix[i+1])*inv)
			dst.Pix[i+2] = uint8(float64(c.B)*coverage + float64(dst.Pix[i+2])*inv)
			dst.Pix[i+3] = 255
		}
	}
}
