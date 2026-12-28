package x11

import (
	"fmt"
	"image"
	"sync"

	"github.com/jezek/xgb/shape"
	"github.com/jezek/xgb/shm"
	"github.com/jezek/xgb/xproto"
	"golang.org/x/sys/unix"

	"github.com/exec-architect0/wingtip/internal/render"
)

// Overlay is the click-through cursor tooltip: an override-redirect window
// with an empty XShape input region, a SHM-pixmap background, and pure-Go
// rendered text. It never takes focus and never intercepts clicks.
type Overlay struct {
	conn   *Conn
	win    xproto.Window
	pix    xproto.Pixmap
	pixW   int
	pixH   int
	seg    shm.Seg
	shmID  int
	buf    []byte
	bufLen int

	x, y, w, h int
	visible    bool

	// Show/Hide run on the router goroutine while the agent's diff loop
	// reads Bounds concurrently — every field access takes the lock
	mu sync.Mutex
}

// NewOverlay creates the tooltip window (initially unmapped).
func NewOverlay(conn *Conn) (*Overlay, error) {
	if !conn.hasSHM {
		return nil, fmt.Errorf("x11: overlay needs MIT-SHM")
	}
	if !conn.hasShape {
		return nil, fmt.Errorf("x11: overlay needs SHAPE (click-through)")
	}
	// the tooltip is drawn as BGRx — only 24/32-bit roots (which X11
	// always scans at 32 bits per pixel) have that layout; anything
	// else (16-bit truecolor and friends) would garble the render
	if d := conn.Depth(); d != 24 && d != 32 {
		return nil, fmt.Errorf("x11: tooltip unsupported on root depth %d", d)
	}
	// the tooltip is written as 4 bytes/pixel: a depth-24 server that
	// scans 24bpp (3 bytes) would shear every row — capture handles
	// that layout, the overlay does not
	if conn.BitsPerPixel() != 32 {
		return nil, fmt.Errorf("x11: tooltip unsupported at %d bits/pixel scanlines", conn.BitsPerPixel())
	}
	wid, err := xproto.NewWindowId(conn.c)
	if err != nil {
		return nil, err
	}
	seg, err := shm.NewSegId(conn.c)
	if err != nil {
		return nil, err
	}
	o := &Overlay{conn: conn, win: wid, seg: seg, w: 1, h: 1}

	// initial 1x1 SHM pixmap backing the window background
	if err := o.allocPixmap(1, 1); err != nil {
		return nil, err
	}
	// override-redirect window with the pixmap as background. Depth 0
	// (CopyFromParent) and visual 0 inherit the root's depth AND visual
	// — a hardcoded depth 24 with the parent's visual is a BadMatch on
	// any root that is not exactly depth 24.
	cw := uint32(xproto.CwBackPixmap | xproto.CwOverrideRedirect | xproto.CwSaveUnder)
	vals := []uint32{uint32(o.pix), 1, 1} // bit-ascending order
	if err := xproto.CreateWindowChecked(conn.c, 0 /* CopyFromParent */, wid, conn.root,
		0, 0, 1, 1, 0, xproto.WindowClassInputOutput, 0, cw, vals).Check(); err != nil {
		return nil, fmt.Errorf("x11: create overlay window: %w", err)
	}
	// click-through: empty input region
	if err := shape.RectanglesChecked(conn.c, shape.Op(0), shape.Kind(2), 0, wid, 0, 0, nil).Check(); err != nil {
		return nil, fmt.Errorf("x11: shape input region: %w", err)
	}
	return o, nil
}

func (o *Overlay) allocPixmap(w, h int) error {
	// realloc the SHM segment only when growing…
	size := w * h * 4
	if size > o.bufLen {
		if o.shmID != 0 {
			_, _ = unix.SysvShmCtl(o.shmID, unix.IPC_RMID, nil)
		}
		if o.buf != nil {
			_ = unix.SysvShmDetach(o.buf)
		}
		id, err := unix.SysvShmGet(unix.IPC_PRIVATE, size, unix.IPC_CREAT|0666)
		if err != nil {
			o.buf, o.bufLen, o.pixW, o.pixH = nil, 0, 0, 0
			return fmt.Errorf("x11: overlay shmget: %w", err)
		}
		buf, err := unix.SysvShmAttach(id, 0, 0)
		if err != nil {
			_, _ = unix.SysvShmCtl(id, unix.IPC_RMID, nil)
			o.buf, o.bufLen, o.pixW, o.pixH = nil, 0, 0, 0
			return fmt.Errorf("x11: overlay shmat: %w", err)
		}
		if o.shmID != 0 { // detach old segment from X
			_ = shm.DetachChecked(o.conn.c, o.seg).Check()
		}
		if err := shm.AttachChecked(o.conn.c, o.seg, uint32(id), false).Check(); err != nil {
			_, _ = unix.SysvShmCtl(id, unix.IPC_RMID, nil)
			return fmt.Errorf("x11: overlay attach: %w", err)
		}
		_, _ = unix.SysvShmCtl(id, unix.IPC_RMID, nil)
		o.shmID = id
		o.buf = buf
		o.bufLen = size
	}
	// …but the server-side pixmap must be recreated at EVERY size change:
	// its scanline pitch is fixed at creation, and reusing a pixmap whose
	// pitch matches an older, wider tooltip shears every row after the
	// first (the pool is large enough — the layout is what changed)
	if o.pix != 0 && o.pix != xproto.PixmapNone {
		xproto.FreePixmap(o.conn.c, o.pix)
		o.pix = xproto.PixmapNone
	}
	pid, err := xproto.NewPixmapId(o.conn.c)
	if err != nil {
		return err
	}
	// the pixmap depth must match the window's (root) depth — a
	// mismatched background pixmap is a BadMatch
	if err := shm.CreatePixmapChecked(o.conn.c, pid, xproto.Drawable(o.conn.root),
		uint16(w), uint16(h), o.conn.Depth(), o.seg, 0).Check(); err != nil {
		return fmt.Errorf("x11: overlay pixmap: %w", err)
	}
	o.pix = pid
	o.pixW, o.pixH = w, h
	return nil
}

// Show renders text and moves the panel to (x, y) (top-left). The caller
// computes placement with render.EdgeFlip.
func (o *Overlay) Show(text string, x, y int) error {
	img, w, h := render.DrawTooltip(text, render.DefaultStyle())
	o.mu.Lock()
	defer o.mu.Unlock()
	// any size change — including a smaller tooltip after a bigger one —
	// must recreate the pixmap, or the pitch of the old one shears rows
	if w*h*4 > o.bufLen || o.pixW != w || o.pixH != h {
		if err := o.allocPixmap(w, h); err != nil {
			return err
		}
	}
	// copy RGBA into the SHM segment in the SERVER's byte order:
	// LSBFirst servers read BGRx, MSBFirst servers read XRGB — writing
	// LSB bytes onto an MSB server once scrambled every channel.
	msb := o.conn.imageByteOrderMSB()
	for i := 0; i+4 <= len(img.Pix) && i+4 <= o.bufLen; i += 4 {
		if img.Pix[i+3] == 0 {
			// transparent pixels (outside the rounded corners) become
			// deterministic zeros — 0xff-alpha black here once made the
			// corners solid squares
			o.buf[i+0], o.buf[i+1], o.buf[i+2], o.buf[i+3] = 0, 0, 0, 0
			continue
		}
		if msb { // [X R G B]
			o.buf[i+0] = 0xff
			o.buf[i+1] = img.Pix[i+0]
			o.buf[i+2] = img.Pix[i+1]
			o.buf[i+3] = img.Pix[i+2]
		} else { // [B G R X]
			o.buf[i+0] = img.Pix[i+2]
			o.buf[i+1] = img.Pix[i+1]
			o.buf[i+2] = img.Pix[i+0]
			o.buf[i+3] = 0xff
		}
	}
	o.w, o.h = w, h
	o.x, o.y = x, y

	// window background = new pixmap; resize + move; restack above
	// whatever was created since the last Show (a plain MapWindow never
	// raises, so any window born after wingtip would cover the tooltip
	// forever); (re)map
	mask := uint16(xproto.ConfigWindowX | xproto.ConfigWindowY |
		xproto.ConfigWindowWidth | xproto.ConfigWindowHeight |
		xproto.ConfigWindowStackMode)
	vals := []uint32{uint32(int16(x)), uint32(int16(y)), uint32(w), uint32(h),
		uint32(xproto.StackModeAbove)}
	if err := xproto.ConfigureWindowChecked(o.conn.c, o.win, mask, vals).Check(); err != nil {
		return fmt.Errorf("x11: configure overlay: %w", err)
	}
	if err := xproto.ChangeWindowAttributesChecked(o.conn.c, o.win,
		uint32(xproto.CwBackPixmap|xproto.CwOverrideRedirect|xproto.CwSaveUnder),
		[]uint32{uint32(o.pix), 1, 1}).Check(); err != nil {
		return fmt.Errorf("x11: overlay background: %w", err)
	}
	if err := xproto.MapWindowChecked(o.conn.c, o.win).Check(); err != nil {
		return fmt.Errorf("x11: map overlay: %w", err)
	}
	// force a repaint from the (updated) background pixmap
	if err := xproto.ClearAreaChecked(o.conn.c, true, o.win, 0, 0, 0, 0).Check(); err != nil {
		return err
	}
	o.visible = true
	o.conn.Flush()
	return nil
}

// Hide unmaps the tooltip.
func (o *Overlay) Hide() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.visible {
		return nil
	}
	if err := xproto.UnmapWindowChecked(o.conn.c, o.win).Check(); err != nil {
		return err
	}
	o.visible = false
	o.conn.Flush()
	return nil
}

// Bounds returns the overlay rectangle in frame pixel coordinates (for the
// screen-diff mask). Hidden ⇒ zero rect.
func (o *Overlay) Bounds() image.Rectangle {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.visible {
		return image.Rectangle{}
	}
	return image.Rect(o.x, o.y, o.x+o.w, o.y+o.h)
}

// Close destroys the overlay.
func (o *Overlay) Close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	_ = xproto.UnmapWindowChecked(o.conn.c, o.win).Check()
	xproto.DestroyWindow(o.conn.c, o.win)
	if o.pix != xproto.PixmapNone {
		xproto.FreePixmap(o.conn.c, o.pix)
	}
	_ = shm.DetachChecked(o.conn.c, o.seg).Check()
	if o.buf != nil {
		_ = unix.SysvShmDetach(o.buf)
	}
	if o.shmID != 0 {
		_, _ = unix.SysvShmCtl(o.shmID, unix.IPC_RMID, nil)
	}
}
