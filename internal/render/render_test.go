package render

import (
	"sync"
	"testing"
)

func TestMeasureText(t *testing.T) {
	w, h := MeasureText("hello world")
	if w < 20 || h < 8 {
		t.Fatalf("measure %d,%d", w, h)
	}
	w2, _ := MeasureText("hello world with much more text in this line")
	if w2 <= w {
		t.Fatalf("longer text must measure wider: %d vs %d", w2, w)
	}
}

func TestDrawTooltip(t *testing.T) {
	img, w, h := DrawTooltip("opening chrome", DefaultStyle())
	if img == nil || w < MinWidth || h < MinHeight {
		t.Fatalf("img %v %d %d", img, w, h)
	}
	// center pixel should be panel background-ish (alpha > 0)
	c := img.RGBAAt(w/2, h/2)
	if c.A < 200 {
		t.Fatalf("center pixel %+v", c)
	}
	// text must leave visible pixels: some pixel near the left padding
	// should differ from the pure background color
	bg := DefaultStyle().Bg
	found := false
	for x := 0; x < w; x++ {
		for y := 0; y < h; y++ {
			px := img.RGBAAt(x, y)
			if px.R > bg.R+20 && px.G > bg.G+20 && px.B > bg.B+20 {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("no text pixels rendered")
	}
}

func TestWrap(t *testing.T) {
	lines := WrapText("a b c d e f g h i j k l m n o p q r s t u v w x y z", 100)
	if len(lines) < 2 {
		t.Fatalf("expected wrapping, got %v", lines)
	}
}

func TestEdgeFlip(t *testing.T) {
	// default: bottom-right of cursor
	x, y := EdgeFlip(100, 100, 80, 30, 1000, 800, 16, 16)
	if x != 116 || y != 116 {
		t.Fatalf("%d,%d", x, y)
	}
	// near right edge: flip left
	x, y = EdgeFlip(980, 100, 80, 30, 1000, 800, 16, 16)
	if x != 980-80-16 || y != 116 {
		t.Fatalf("%d,%d", x, y)
	}
	// near bottom edge: flip up
	x, y = EdgeFlip(100, 780, 80, 30, 1000, 800, 16, 16)
	if x != 116 || y != 780-30-16 {
		t.Fatalf("%d,%d", x, y)
	}
	// bottom-right corner: both
	x, y = EdgeFlip(990, 790, 80, 30, 1000, 800, 16, 16)
	if x != 990-80-16 || y != 790-30-16 {
		t.Fatalf("%d,%d", x, y)
	}
	// clamped at 0
	x, y = EdgeFlip(0, 0, 80, 30, 1000, 800, 16, 16)
	if x < 0 || y < 0 {
		t.Fatalf("%d,%d", x, y)
	}
}

// TestConcurrentTooltips pins the crash the presenter lane exposed: the
// agent's goroutine measures a tooltip (edge-flipping sizes it before
// posting) while the presenter goroutine draws one — x/image sfnt faces
// are not safe for concurrent use, and the unsynced race panicked inside
// glyph loading (slice bounds out of range) and killed the whole
// process. Every entry point now serializes on faceMu.
func TestConcurrentTooltips(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); DrawTooltip("concurrent tooltip line", DefaultStyle()) }()
		go func() { defer wg.Done(); MeasureText("concurrent tooltip line") }()
	}
	wg.Wait()
}
