package diff

import (
	"image"
	"image/color"
	"testing"
)

func solid(w, h int, c color.Color) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	return img
}

// fillBox draws a filled rect of c on img (frame coordinates).
func fillBox(img *image.RGBA, r image.Rectangle, c color.Color) {
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			if image.Pt(x, y).In(img.Bounds()) {
				img.Set(x, y, c)
			}
		}
	}
}

func TestThumbnailUnchanged(t *testing.T) {
	a := Thumbnail(solid(1920, 1080, color.Gray{100}))
	b := Thumbnail(solid(1920, 1080, color.Gray{100}))
	if Gate(a, b, image.Rectangle{}) {
		t.Fatal("identical frames must be unchanged")
	}
}

func TestThumbnailBigChange(t *testing.T) {
	f1 := solid(1920, 1080, color.Gray{100})
	f2 := solid(1920, 1080, color.Gray{100})
	fillBox(f2, image.Rect(100, 100, 1200, 900), color.Gray{220}) // ~27% of screen
	if !Gate(Thumbnail(f1), Thumbnail(f2), image.Rectangle{}) {
		t.Fatal("large region change must be detected")
	}
}

func TestBlinkingCursorIgnored(t *testing.T) {
	// a single 2x2 pixel blinking text cursor must NOT count as change
	f1 := solid(640, 400, color.Gray{100})
	f2 := solid(640, 400, color.Gray{100})
	fillBox(f2, image.Rect(300, 200, 302, 202), color.Gray{240})
	if Gate(Thumbnail(f1), Thumbnail(f2), image.Rectangle{}) {
		t.Fatal("a 2x2 blink must be below threshold")
	}
}

func TestOverlayMasked(t *testing.T) {
	f1 := solid(1280, 720, color.Gray{100})
	f2 := solid(1280, 720, color.Gray{100})
	// tooltip region: bottom-right 300x60 frame pixels
	fillBox(f2, image.Rect(980, 660, 1280, 720), color.Gray{250})
	mask := MaskRectInThumb(image.Rect(980, 660, 1280, 720), 1280, 720)
	if Gate(Thumbnail(f1), Thumbnail(f2), mask) {
		t.Fatal("changes inside the masked overlay region must be ignored")
	}
	if !Gate(Thumbnail(f1), Thumbnail(f2), image.Rectangle{}) {
		t.Fatal("without mask, the same change must be detected")
	}
}

func TestBoxChanged(t *testing.T) {
	f1 := solid(800, 600, color.Gray{100})
	f2 := solid(800, 600, color.Gray{100})
	box := BoxAt(400, 300, 800, 600, 40)
	if BoxChanged(f1, f2, box) {
		t.Fatal("identical frames: box unchanged")
	}
	// change INSIDE the box
	fillBox(f2, image.Rect(380, 290, 420, 310), color.Gray{180})
	if !BoxChanged(f1, f2, box) {
		t.Fatal("change inside target box must be detected")
	}
	// change OUTSIDE the box
	f3 := solid(800, 600, color.Gray{100})
	fillBox(f3, image.Rect(700, 550, 760, 590), color.Gray{180})
	if BoxChanged(f1, f3, box) {
		t.Fatal("change outside target box must not fail the check")
	}
	// geometry change
	if !BoxChanged(f1, solid(1024, 768, color.Gray{100}), box) {
		t.Fatal("different geometry must count as changed")
	}
}

func TestThumbnailSize(t *testing.T) {
	th := Thumbnail(solid(100, 100, color.Black))
	if len(th) != ThumbW*ThumbH {
		t.Fatalf("thumbnail size %d, want %d", len(th), ThumbW*ThumbH)
	}
	if th[0] != 0 {
		t.Fatalf("black thumbnail should be zero, got %d", th[0])
	}
}
