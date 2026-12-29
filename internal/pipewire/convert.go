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
// packed formats the portal sources actually negotiate.
const (
	spaVideoUnknown = 0
	spaVideoRGBx    = 7
	spaVideoBGRx    = 8
	spaVideoRGBA    = 11
	spaVideoBGRA    = 12
	spaVideoRGB     = 15
	spaVideoBGR     = 16
)

// supportedFormat reports whether the negotiated video format is one
// this package can convert.
func supportedFormat(f uint32) bool {
	switch f {
	case spaVideoRGBx, spaVideoBGRx, spaVideoRGBA, spaVideoBGRA, spaVideoRGB, spaVideoBGR:
		return true
	}
	return false
}

// pack24ToRGBA converts a packed 24-bit RGB/BGR frame (3 bytes per
// pixel, stride-padded rows) into an RGBA image — the format X11-backed
// portals and SPA video sources negotiate.
func pack24ToRGBA(pix []byte, w, h, stride int, bgr bool) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for row := 0; row < h; row++ {
		src := row * stride
		dst := row * img.Stride
		if src+3*w > len(pix) {
			break
		}
		for col := 0; col < w; col++ {
			s := src + col*3
			r, g, b := pix[s], pix[s+1], pix[s+2]
			if bgr {
				r, g, b = pix[s+2], pix[s+1], pix[s]
			}
			img.Pix[dst], img.Pix[dst+1], img.Pix[dst+2], img.Pix[dst+3] = r, g, b, 0xff
			dst += 4
		}
	}
	return img
}

// pack32ToRGBA converts one packed 32-bit frame (any of RGBx/BGRx/
// RGBA/BGRA) into an RGBA image. bgr reports the byte order: BGRx/BGRA
// store blue first, RGBx/RGBA red first. alpha carries the source
// alpha when the format has one.
func pack32ToRGBA(pix []byte, w, h, stride int, bgr, alpha bool) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for row := 0; row < h; row++ {
		src := row * stride
		if src+4*w > len(pix) {
			break
		}
		dst := row * img.Stride
		for x := 0; x < w; x++ {
			p := src + 4*x
			if bgr {
				img.Pix[dst+4*x+0] = pix[p+2]
				img.Pix[dst+4*x+1] = pix[p+1]
				img.Pix[dst+4*x+2] = pix[p+0]
			} else {
				img.Pix[dst+4*x+0] = pix[p+0]
				img.Pix[dst+4*x+1] = pix[p+1]
				img.Pix[dst+4*x+2] = pix[p+2]
			}
			if alpha {
				img.Pix[dst+4*x+3] = pix[p+3]
			} else {
				img.Pix[dst+4*x+3] = 0xff
			}
		}
	}
	return img
}
