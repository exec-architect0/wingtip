// Package x11 implements wingtip's X11 backends on a pure-Go X stack
// (jezek/xgb, no cgo): MIT-SHM capture, XTest input, an override-redirect
// click-through tooltip (SHM pixmap background + empty XShape input
// region), and a hardware-takeover monitor (pointer-movement poll with
// injection-timestamp filtering; evdev is preferred where readable — see
// internal/takeover).
package x11

import (
	"fmt"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/shape"
	"github.com/jezek/xgb/shm"
	"github.com/jezek/xgb/xproto"
	"github.com/jezek/xgb/xtest"
)

// Conn wraps an X11 connection with the screen info wingtip needs.
type Conn struct {
	c     *xgb.Conn
	root  xproto.Window
	w, h  uint16
	depth byte
	bpp   byte // bits per pixel of the root depth's ZPixmap layout
	msb   bool // server image byte order is MSBFirst

	// extensions
	hasSHM   bool
	hasShape bool
}

// Connect opens the display ("" = $DISPLAY).
func Connect(display string) (*Conn, error) {
	c, err := xgb.NewConnDisplay(display)
	if err != nil {
		return nil, fmt.Errorf("x11: connect: %w", err)
	}
	setup := xproto.Setup(c)
	if len(setup.Roots) == 0 {
		c.Close()
		return nil, fmt.Errorf("x11: no screens")
	}
	root0 := setup.Roots[0]
	conn := &Conn{
		c:     c,
		root:  root0.Root,
		w:     root0.WidthInPixels,
		h:     root0.HeightInPixels,
		depth: root0.RootDepth,
		bpp:   32,
		msb:   setup.ImageByteOrder == 1, // 0 LSBFirst, 1 MSBFirst
	}
	// the ZPixmap scanline layout depends on the root depth's pixmap
	// format, not on the depth number itself: almost every depth-24
	// server still scans 32 bits per pixel, but true 24-bit servers
	// pack 3 bytes — decoding with the wrong stride silently garbles
	// every captured frame
	for _, f := range setup.PixmapFormats {
		if f.Depth == root0.RootDepth {
			conn.bpp = f.BitsPerPixel
			break
		}
	}
	if err := xtest.Init(c); err != nil {
		c.Close()
		return nil, fmt.Errorf("x11: XTEST unavailable: %w", err)
	}
	if err := shm.Init(c); err == nil {
		conn.hasSHM = true
	}
	if err := shape.Init(c); err == nil {
		conn.hasShape = true
	}
	return conn, nil
}

// Close releases the X connection.
func (x *Conn) Close() {
	if x.c != nil {
		x.c.Close()
	}
}

// Size returns the screen size in pixels.
func (x *Conn) Size() (int, int) { return int(x.w), int(x.h) }

// Flush syncs pending requests.
func (x *Conn) Flush() { x.c.Sync() }

// X exposes the underlying connection (tests, advanced wiring).
func (x *Conn) X() *xgb.Conn { return x.c }

// Root returns the root window id.
func (x *Conn) Root() xproto.Window { return x.root }

// Depth returns the root depth.
func (x *Conn) Depth() byte { return x.depth }

// BitsPerPixel returns the bits-per-pixel of the root depth's ZPixmap
// layout (what GetImage returns and what capture decodes).
func (x *Conn) BitsPerPixel() int { return int(x.bpp) }

// imageByteOrderMSB reports whether the server reads image bytes
// MSB-first (big-endian) — the capture decoder must swap the channel
// pairs there instead of assuming little-endian BGRx.
func (x *Conn) imageByteOrderMSB() bool { return x.msb }

// ScreenW returns the screen width in pixels.
func (x *Conn) ScreenW() int { return int(x.w) }

// ScreenH returns the screen height in pixels.
func (x *Conn) ScreenH() int { return int(x.h) }

// QueryPointer returns the real pointer position in screen pixels. The
// second result is false when the server could not answer.
func (x *Conn) QueryPointer() (int, int, bool) {
	reply, err := xproto.QueryPointer(x.c, x.root).Reply()
	if err != nil || reply == nil {
		return 0, 0, false
	}
	return int(reply.RootX), int(reply.RootY), true
}

// Geometry returns the real screen size in pixels and the configured
// scale hint (1.0 when the user did not override it). X11 reports pixels,
// which is also what the capture and the tooltip work in, so no
// normalized→logical conversion is needed here.
func (x *Conn) Geometry() (w, h int) {
	return int(x.w), int(x.h)
}
