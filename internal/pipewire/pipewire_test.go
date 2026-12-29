package pipewire

import (
	"image/color"
	"testing"
)

// TestPack32AllFormats drives EVERY negotiated 32-bit packing through
// one known pixel: the memory bytes spell the channel order, so a
// mistake in any offset fails loudly. The layout convention (names =
// memory byte order) is proven against real videotestsrc SMPTE bars in
// internal/e2ewayland — not assumed from naming.
func TestPack32AllFormats(t *testing.T) {
	cases := []struct {
		name string
		pix  []byte // one pixel
		want color.RGBA
	}{
		{"BGRx", []byte{10, 200, 30, 0xff}, color.RGBA{30, 200, 10, 255}},
		{"BGRA", []byte{10, 200, 30, 128}, color.RGBA{30, 200, 10, 128}},
		{"RGBx", []byte{30, 200, 10, 0xff}, color.RGBA{30, 200, 10, 255}},
		{"RGBA", []byte{30, 200, 10, 128}, color.RGBA{30, 200, 10, 128}},
		{"xRGB", []byte{0xff, 30, 200, 10}, color.RGBA{30, 200, 10, 255}},
		{"ARGB", []byte{128, 30, 200, 10}, color.RGBA{30, 200, 10, 128}},
		{"xBGR", []byte{0xff, 10, 200, 30}, color.RGBA{30, 200, 10, 255}},
		{"ABGR", []byte{128, 10, 200, 30}, color.RGBA{30, 200, 10, 128}},
	}
	for _, c := range cases {
		var f uint32
		switch c.name {
		case "BGRx":
			f = spaVideoBGRx
		case "BGRA":
			f = spaVideoBGRA
		case "RGBx":
			f = spaVideoRGBx
		case "RGBA":
			f = spaVideoRGBA
		case "xRGB":
			f = spaVideoXRGB
		case "ARGB":
			f = spaVideoARGB
		case "xBGR":
			f = spaVideoXBGR
		case "ABGR":
			f = spaVideoABGR
		}
		img := pack32ToRGBA(c.pix, 1, 1, 4, f)
		if got := img.At(0, 0).(color.RGBA); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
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
	// paint only the real pixels in BGRx memory order (B G R X)
	for row := 0; row < h; row++ {
		for x := 0; x < w; x++ {
			p := row*stride + 4*x
			pix[p+0], pix[p+1], pix[p+2] = byte(row*10), 0x40, byte(x*10)
		}
	}
	img := pack32ToRGBA(pix, w, h, stride, spaVideoBGRx)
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
	// all ten raw packings a real portal source has been observed to
	// negotiate: the four classic 32-bit ones, kwin's four additional
	// channel orders (xRGB/xBGR/ARGB/ABGR — kwin picks by GPU format),
	// and the 24-bit RGB/BGR from X11-backed portals and SPA sources
	for _, f := range []uint32{spaVideoRGBx, spaVideoBGRx, spaVideoRGBA,
		spaVideoBGRA, spaVideoXRGB, spaVideoXBGR, spaVideoARGB,
		spaVideoABGR} {
		if !supportedFormat(f) {
			t.Fatalf("32-bit format %d must be supported", f)
		}
	}
	for _, f := range []uint32{spaVideoRGB, spaVideoBGR} {
		if !supportedFormat(f) {
			t.Fatalf("24-bit format %d must be supported", f)
		}
	}
	// YUV, planar and unknown are not convertable by this package
	for _, f := range []uint32{spaVideoUnknown, 1, 2, 3, 4, 5} {
		if supportedFormat(f) {
			t.Fatalf("format %d must not be supported", f)
		}
	}
}
