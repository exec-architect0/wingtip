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
	"github.com/jezek/xgb/shm"
	"github.com/jezek/xgb/shape"
	"github.com/jezek/xgb/xproto"
	"github.com/jezek/xgb/xtest"
)

// Conn wraps an X11 connection with the screen info wingtip needs.
type Conn struct {
	c     *xgb.Conn
	root  xproto.Window
	w, h  uint16
	depth byte

	// extensions
	hasSHM   bool
	hasShape bool

	// shared ids
	pixmap     xproto.Pixmap
	gc         xproto.Gcontext
	shmseg     shm.Seg
	shmAttached bool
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
		if x.shmAttached {
			_ = shm.DetachChecked(x.c, x.shmseg).Check()
		}
		if x.pixmap != xproto.PixmapNone {
			xproto.FreePixmap(x.c, x.pixmap)
		}
		if x.gc != 0 {
			xproto.FreeGC(x.c, x.gc)
		}
		x.c.Close()
	}
}

// Size returns the screen size in pixels.
func (x *Conn) Size() (int, int) { return int(x.w), int(x.h) }

// Flush syncs pending requests.
func (x *Conn) Flush() { x.c.Sync() }

// ensureGC creates the drawing GC once.
func (x *Conn) ensureGC() error {
	if x.gc != 0 {
		return nil
	}
	gc, err := xproto.NewGcontextId(x.c)
	if err != nil {
		return err
	}
	if err := xproto.CreateGCChecked(x.c, gc, xproto.Drawable(x.root), 0, nil).Check(); err != nil {
		return fmt.Errorf("x11: create GC: %w", err)
	}
	x.gc = gc
	return nil
}

// X exposes the underlying connection (tests, advanced wiring).
func (x *Conn) X() *xgb.Conn { return x.c }

// Root returns the root window id.
func (x *Conn) Root() xproto.Window { return x.root }

// Depth returns the root depth.
func (x *Conn) Depth() byte { return x.depth }

// ScreenW returns the screen width in pixels.
func (x *Conn) ScreenW() int { return int(x.w) }

// ScreenH returns the screen height in pixels.
func (x *Conn) ScreenH() int { return int(x.h) }
