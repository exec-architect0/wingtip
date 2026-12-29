package pipewire

import (
	"image/color"
	"testing"
)

func TestPack32ToRGBA(t *testing.T) {
	// 2x1 frame of two BGRx pixels: cyan-ish (B=10,G=200,R=30) and white
	pix := []byte{
		10, 200, 30, 255,
		255, 255, 255, 255,
	}
	img := pack32ToRGBA(pix, 2, 1, 8, true, false)
	if got := img.At(0, 0).(color.RGBA); got.R != 30 || got.G != 200 || got.B != 10 || got.A != 255 {
		t.Fatalf("bgrx pixel = %v", got)
	}
	if got := img.At(1, 0).(color.RGBA); got.R != 255 || got.G != 255 || got.B != 255 || got.A != 255 {
		t.Fatalf("white pixel = %v", got)
	}

	// RGBx order keeps channels where they are
	img = pack32ToRGBA(pix, 1, 1, 8, false, false)
	if got := img.At(0, 0).(color.RGBA); got.R != 10 || got.G != 200 || got.B != 30 {
		t.Fatalf("rgbx pixel = %v", got)
	}

	// BGRA keeps the source alpha
	img = pack32ToRGBA(pix, 1, 1, 8, true, true)
	if got := img.At(0, 0).(color.RGBA); got.A != 255 {
		t.Fatalf("alpha = %d", got.A)
	}
}

func TestPack32ToRGBAStride(t *testing.T) {
	// a stride larger than the packed row: only the picture rows may be
	// read, never the padding
	w, h, stride := 2, 2, 12
	pix := make([]byte, stride*h)
	for i := range pix {
		pix[i] = 0xee // padding marker
	}
	// paint only the real pixels
	for row := 0; row < h; row++ {
		for x := 0; x < w; x++ {
			p := row*stride + 4*x
			pix[p+0], pix[p+1], pix[p+2] = byte(row*10), 0x40, byte(x*10)
		}
	}
	img := pack32ToRGBA(pix, w, h, stride, true, false)
	for row := 0; row < h; row++ {
		for x := 0; x < w; x++ {
			c := img.At(x, row).(color.RGBA)
			if c.B != byte(row*10) || c.G != 0x40 || c.R != byte(x*10) {
				t.Fatalf("pixel (%d,%d) = %v", x, row, c)
			}
		}
	}
}

func TestSupportedFormats(t *testing.T) {
	for _, f := range []uint32{spaVideoRGBx, spaVideoBGRx, spaVideoRGBA, spaVideoBGRA} {
		if !supportedFormat(f) {
			t.Fatalf("format %d must be supported", f)
		}
	}
	// 24-bit RGB (15) and BGR (16) ARE supported since the full-stack
	// run proved X11-backed portals offer them; YUV and unknown are not
	for _, f := range []uint32{spaVideoUnknown, 1, 2, 3, 4, 5} {
		if supportedFormat(f) {
			t.Fatalf("format %d must not be supported", f)
		}
	}
	for _, f := range []uint32{spaVideoRGB, spaVideoBGR} {
		if !supportedFormat(f) {
			t.Fatalf("24-bit format %d must be supported", f)
		}
	}

}
