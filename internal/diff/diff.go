// Package diff implements screen-diff gating: tiny grayscale thumbnails,
// overlay-rectangle masking, per-pixel thresholds (to ignore blinking
// cursors/clocks), and pre-click target-box comparison (observation-bound
// actions).
package diff

import (
        "image"
        "image/color"
)

const (
        // ThumbW x ThumbH is the thumbnail size used for change gating.
        ThumbW = 160
        // ThumbH is the thumbnail height.
        ThumbH = 100

        // PixelTolerance ignores single-channel grayscale differences at or
        // below this level (0..255): blinking text cursors, clocks, antialiasing.
        PixelTolerance = 8

        // ChangedRatio is the fraction of thumbnail pixels that must exceed
        // the per-pixel tolerance for the screen to count as changed.
        ChangedRatio = 0.002 // 0.2% of 16k pixels = ~32 pixels

        // UnchangedMarker is the transcript marker sent instead of an image.
        UnchangedMarker = "[screen unchanged]"
)

// Thumbnail computes a 160x100 grayscale box-average of an RGBA frame.
// One frame in, 16 KB out — the only representation kept between turns.
func Thumbnail(src image.Image) []byte {
        if src == nil {
                return nil
        }
        b := src.Bounds()
        w, h := b.Dx(), b.Dy()
        if w == 0 || h == 0 {
                return nil
        }
        out := make([]byte, ThumbW*ThumbH)
        for ty := 0; ty < ThumbH; ty++ {
                y0 := b.Min.Y + ty*h/ThumbH
                y1 := b.Min.Y + (ty+1)*h/ThumbH
                if y1 <= y0 {
                        y1 = y0 + 1
                }
                for tx := 0; tx < ThumbW; tx++ {
                        x0 := b.Min.X + tx*w/ThumbW
                        x1 := b.Min.X + (tx+1)*w/ThumbW
                        if x1 <= x0 {
                                x1 = x0 + 1
                        }
                        var sum, n uint64
                        for y := y0; y < y1 && y < b.Max.Y; y++ {
                                for x := x0; x < x1 && x < b.Max.X; x++ {
                                        r, g, bb, _ := src.At(x, y).RGBA()
                                        // ITU-R BT.601 luma on 8-bit channels
                                        l := (2990*(r>>8) + 5870*(g>>8) + 1140*(bb>>8)) / 10000
                                        sum += uint64(l)
                                        n++
                                }
                        }
                        if n == 0 {
                                n = 1
                        }
                        out[ty*ThumbW+tx] = uint8(sum / n)
                }
        }
        return out
}

// Gate performs screen-diff gating between two thumbnails.
// rect (optional) masks out wingtip's own overlay region in *thumbnail*
// coordinates so status text updates never trigger false diffs.
// Both thumbnails must come from the same screen geometry; if sizes
// differ, the screen is always considered changed.
func Gate(a, b []byte, rect image.Rectangle) bool {
        if len(a) == 0 || len(b) == 0 || len(a) != len(b) {
                return true // unknown or geometry change => treat as changed
        }
        if rect == (image.Rectangle{}) {
                rect = image.Rect(-1, -1, -1, -1) // no-op mask
        }
        changed := 0
        for y := 0; y < ThumbH; y++ {
                for x := 0; x < ThumbW; x++ {
                        if x >= rect.Min.X && x < rect.Max.X && y >= rect.Min.Y && y < rect.Max.Y {
                                continue // masked: wingtip's own tooltip region
                        }
                        i := y*ThumbW + x
                        d := int(a[i]) - int(b[i])
                        if d < 0 {
                                d = -d
                        }
                        if d > PixelTolerance {
                                changed++
                        }
                }
        }
        return changed >= threshold(ThumbW*ThumbH)
}

func threshold(pixels int) int {
        t := int(float64(pixels) * ChangedRatio)
        if t < 1 {
                t = 1
        }
        return t
}

// BoxChanged compares the same target box between two full-resolution
// frames (pre-click diff check). The box is given in frame pixel
// coordinates; the call returns whether the region visibly changed.
// It is the "observation-bound action" guard: if the spot the model
// decided to click changed while it was generating, the click is stale.
func BoxChanged(a, b image.Image, box image.Rectangle) bool {
        if a == nil || b == nil {
                return true
        }
        ba, bb := a.Bounds(), b.Bounds()
        if ba.Dx() != bb.Dx() || ba.Dy() != bb.Dy() {
                return true
        }
        // clip box to frame
        box = box.Intersect(ba)
        if box.Empty() {
                return false
        }
        if box.Dx()*box.Dy() > 64*64 {
                // for large boxes sample a sparse grid to stay cheap
                step := 4
                changed := 0
                samples := 0
                for y := box.Min.Y; y < box.Max.Y; y += step {
                        for x := box.Min.X; x < box.Max.X; x += step {
                                if lumaDiff(a.At(x, y), b.At(x, y)) > PixelTolerance {
                                        changed++
                                }
                                samples++
                        }
                }
                return changed*100 >= samples*3 // >3% of sampled pixels differ
        }
        for y := box.Min.Y; y < box.Max.Y; y++ {
                for x := box.Min.X; x < box.Max.X; x++ {
                        if lumaDiff(a.At(x, y), b.At(x, y)) > PixelTolerance {
                                return true
                        }
                }
        }
        return false
}

func lumaDiff(c1, c2 color.Color) int {
        r1, g1, b1, _ := c1.RGBA()
        r2, g2, b2, _ := c2.RGBA()
        l1 := (2990*(r1>>8) + 5870*(g1>>8) + 1140*(b1>>8)) / 10000
        l2 := (2990*(r2>>8) + 5870*(g2>>8) + 1140*(b2>>8)) / 10000
        d := int(l1) - int(l2)
        if d < 0 {
                d = -d
        }
        return d
}

// BoxAt builds the target box around a normalized coordinate on a frame
// of the given width/height, with radius r (in frame pixels).
func BoxAt(x, y, w, h, r int) image.Rectangle {
        return image.Rect(x-r, y-r, x+r, r+y).Intersect(image.Rect(0, 0, w, h))
}

// MaskRectInThumb converts an overlay rectangle from frame pixel
// coordinates into thumbnail coordinates (for Gate's mask).
func MaskRectInThumb(rect image.Rectangle, frameW, frameH int) image.Rectangle {
        if rect.Empty() || frameW == 0 || frameH == 0 {
                return image.Rectangle{}
        }
        x0 := rect.Min.X * ThumbW / frameW
        y0 := rect.Min.Y * ThumbH / frameH
        x1 := (rect.Max.X*ThumbW + frameW - 1) / frameW
        y1 := (rect.Max.Y*ThumbH + frameH - 1) / frameH
        m := image.Rect(x0-1, y0-1, x1+1, y1+1) // grow 1px against rounding
        if m.Intersect(image.Rect(0, 0, ThumbW, ThumbH)).Empty() {
                return image.Rectangle{}
        }
        return m
}
