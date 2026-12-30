// Package render draws wingtip's tooltip surface (text on a translucent
// rounded panel) into an RGBA buffer with a pure-Go font stack — no
// pango, no cairo, no cgo. Used by the X11 and Wayland overlay backends.
package render

import (
	"image"
	"image/color"
	"math"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// Tooltip metrics.
const (
	FontSize  = 15
	Padding   = 10
	MinWidth  = 24
	MinHeight = 20
	MaxWidth  = 640 // wrap beyond this
)

var face font.Face
var faceErr error

// faceMu serializes every use of the shared font face: x/image's sfnt
// faces are NOT safe for concurrent use, and since the tooltip render
// moved to the router's presenter lane, one goroutine measures a
// tooltip on the agent's path while another draws one — the unsynced
// race panics inside sfnt glyph loading (slice bounds out of range,
// observed as a hard crash killing the whole wingtip process).
var faceMu sync.Mutex

func init() {
	var f *opentype.Font
	f, faceErr = opentype.Parse(goregular.TTF)
	if faceErr == nil {
		face, _ = opentype.NewFace(f, &opentype.FaceOptions{
			Size:    FontSize,
			DPI:     96,
			Hinting: font.HintingFull,
		})
	}
}

// TooltipStyle carries the colors.
type TooltipStyle struct {
	Bg     color.RGBA // panel background
	Fg     color.RGBA // text
	Radius int
}

// DefaultStyle is a dark tooltip with white text.
func DefaultStyle() TooltipStyle {
	return TooltipStyle{
		Bg:     color.RGBA{10, 10, 12, 235},
		Fg:     color.RGBA{245, 245, 245, 255},
		Radius: 9,
	}
}

// MeasureText returns the pixel size of one line of text.
func MeasureText(s string) (int, int) {
	faceMu.Lock()
	defer faceMu.Unlock()
	return measureLocked(s)
}

// measureLocked is MeasureText with faceMu already held (re-entrant
// callers like DrawTooltip must not take the mutex twice).
func measureLocked(s string) (int, int) {
	if faceErr != nil || face == nil {
		return len(s) * 8, FontSize // fallback estimate
	}
	b, _ := font.BoundString(face, s)
	w := (b.Max.X - b.Min.X).Ceil()
	h := (b.Max.Y - b.Min.Y).Ceil()
	if w < 0 {
		w = 0
	}
	return w, h
}

// WrapText splits text into display lines that fit maxW.
func WrapText(s string, maxW int) []string {
	faceMu.Lock()
	defer faceMu.Unlock()
	return wrapTextLocked(s, maxW)
}

// wrapTextLocked is WrapText with faceMu already held — measuring with
// the shared face from inside a locked section must not re-take the
// mutex (the narrate deadlock class, in a different package).
func wrapTextLocked(s string, maxW int) []string {
	if maxW < 32 {
		maxW = 32
	}
	var lines []string
	for _, para := range splitLines(s) {
		words := splitWords(para)
		cur := ""
		for _, w := range words {
			try := cur
			if try != "" {
				try += " "
			}
			try += w
			if tw, _ := measureLocked(try); tw <= maxW || cur == "" {
				cur = try
			} else {
				lines = append(lines, cur)
				cur = w
			}
		}
		if cur != "" {
			lines = append(lines, cur)
		}
	}
	if len(lines) == 0 {
		lines = []string{""}
	}
	return lines
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	out = append(out, s[start:])
	if len(out) > 1 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}

func splitWords(s string) []string {
	var words []string
	cur := ""
	for _, r := range s {
		if r == ' ' || r == '\t' {
			if cur != "" {
				words = append(words, cur)
				cur = ""
			}
		} else {
			cur += string(r)
		}
	}
	if cur != "" {
		words = append(words, cur)
	}
	return words
}

// DrawTooltip renders text into a new RGBA image and returns it with its size.
func DrawTooltip(text string, style TooltipStyle) (*image.RGBA, int, int) {
	faceMu.Lock()
	defer faceMu.Unlock()
	innerW := MaxWidth - 2*Padding
	lines := wrapTextLocked(text, innerW)
	var totalW, lineH int
	for _, l := range lines {
		w, h := measureLocked(l)
		if w > totalW {
			totalW = w
		}
		if h > lineH {
			lineH = h
		}
	}
	if lineH == 0 {
		lineH = FontSize
	}
	w := totalW + 2*Padding
	h := len(lines)*lineH + 2*Padding
	if w < MinWidth {
		w = MinWidth
	}
	if h < MinHeight {
		h = MinHeight
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	drawRounded(img, style)
	if face != nil && faceErr == nil {
		d := &font.Drawer{
			Dst:  img,
			Src:  image.NewUniform(style.Fg),
			Face: face,
		}
		y := Padding + lineH - 3 // baseline of the first line
		for _, l := range lines {
			d.Dot = fixed.P(Padding, y)
			d.DrawString(l)
			y += lineH
		}
	}
	return img, w, h
}

// drawRounded fills a rounded rectangle.
func drawRounded(img *image.RGBA, style TooltipStyle) {
	b := img.Bounds()
	r := style.Radius
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if inRounded(x-b.Min.X, y-b.Min.Y, b.Dx(), b.Dy(), r) {
				img.SetRGBA(x, y, style.Bg)
			}
		}
	}
}

func inRounded(x, y, w, h, r int) bool {
	if r <= 0 {
		return true
	}
	// distance from the nearest corner center
	cx := x
	if x > w-1-r {
		cx = w - 1 - r
	} else if x < r {
		cx = r
	}
	cy := y
	if y > h-1-r {
		cy = h - 1 - r
	} else if y < r {
		cy = r
	}
	dx := float64(x - cx)
	dy := float64(y - cy)
	return math.Hypot(dx, dy) <= float64(r)
}
