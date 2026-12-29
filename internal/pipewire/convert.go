// Package pipewire captures the xdg-desktop-portal ScreenCast streams
// through the portal's private PipeWire remote (GNOME, and any desktop
// whose portal hands out streams).
//
// The implementation links libpipewire — the client-node protocol is
// far too large to reimplement — and therefore lives behind the
// `desktop` build tag; the pure-Go build returns ErrUnavailable. The
// conversion helpers in this file are shared by both builds.
package pipewire

import (
	"errors"
	"image"
)

// ErrUnavailable is the pure-Go build's answer.
var ErrUnavailable = errors.New("pipewire: portal capture is not in this build; use the desktop build (make build-desktop)")

// SPA enum spa_video_format values (spa/param/video/raw.h), the raw
// packed formats the portal sources actually negotiate. The NAMES are
// the memory byte order (GStreamer convention — proven against real
// videotestsrc SMPTE bars in internal/e2ewayland): BGRx is B,G,R,X in
// memory, xRGB is X,R,G,B, and so on.
const (
	spaVideoUnknown = 0
	spaVideoRGBx    = 7
	spaVideoBGRx    = 8
	spaVideoXRGB    = 9
	spaVideoXBGR    = 10
	spaVideoRGBA    = 11
	spaVideoBGRA    = 12
	spaVideoARGB    = 13
	spaVideoABGR    = 14
	spaVideoRGB     = 15
	spaVideoBGR     = 16
)

// supportedFormat reports whether the negotiated video format is one
// this package can convert.
func supportedFormat(f uint32) bool {
	switch f {
	case spaVideoRGBx, spaVideoBGRx, spaVideoRGBA, spaVideoBGRA,
		spaVideoXRGB, spaVideoXBGR, spaVideoARGB, spaVideoABGR,
		spaVideoRGB, spaVideoBGR:
		return true
	}
	return false
}

// chanOffsets returns the byte offsets of R, G, B and A inside one
// 32-bit pixel for every supported packed format (see the constants
// above for the memory-order convention), plus the 24-bit packings.
func chanOffsets(f uint32) (ro, goff, bo, ao int, ok bool) {
	switch f {
	case spaVideoBGRx: // B G R X
		return 2, 1, 0, -1, true
	case spaVideoBGRA: // B G R A
		return 2, 1, 0, 3, true
	case spaVideoRGBx: // R G B X
		return 0, 1, 2, -1, true
	case spaVideoRGBA: // R G B A
		return 0, 1, 2, 3, true
	case spaVideoXRGB: // X R G B
		return 1, 2, 3, -1, true
	case spaVideoARGB: // A R G B
		return 1, 2, 3, 0, true
	case spaVideoXBGR: // X B G R
		return 3, 2, 1, -1, true
	case spaVideoABGR: // A B G R
		return 3, 2, 1, 0, true
	}
	return 0, 0, 0, 0, false
}

// pack32ToRGBA converts one packed 32-bit frame into an RGBA image,
// addressing each channel by its format-specific byte offset so all
// eight 32-bit packings share one exact code path.
func pack32ToRGBA(pix []byte, w, h, stride int, f uint32) *image.RGBA {
	ro, goff, bo, ao, ok := chanOffsets(f)
	if !ok {
		return image.NewRGBA(image.Rect(0, 0, w, h))
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for row := 0; row < h; row++ {
		src := row * stride
		if src+4*w > len(pix) {
			break
		}
		dst := row * img.Stride
		for x := 0; x < w; x++ {
			p := src + 4*x
			img.Pix[dst+4*x+0] = pix[p+ro]
			img.Pix[dst+4*x+1] = pix[p+goff]
			img.Pix[dst+4*x+2] = pix[p+bo]
			if ao >= 0 {
				img.Pix[dst+4*x+3] = pix[p+ao]
			} else {
				img.Pix[dst+4*x+3] = 0xff
			}
		}
	}
	return img
}
