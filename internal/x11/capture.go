package x11

import (
	"context"
	"fmt"
	"image"
	"sync"
	"time"

	"github.com/jezek/xgb/shm"
	"github.com/jezek/xgb/xproto"
	"golang.org/x/sys/unix"

	"github.com/exec-architect0/wingtip/internal/agent"
)

// Capturer implements agent.Capturer with MIT-SHM full-screen reads
// (falling back to socket GetImage when SHM is unavailable or broken).
type Capturer struct {
	conn *Conn

	mu          sync.Mutex
	shmID       int
	shmBuf      []byte
	shmLen      int
	shmseg      shm.Seg
	shmAttached bool
	shmBroken   bool
}

// NewCapturer wires capture to the connection.
func NewCapturer(conn *Conn) *Capturer { return &Capturer{conn: conn} }

// Capture reads the full root window. MIT-SHM is used when the extension
// is present AND attachable; environments that restrict SysV IPC (some
// CI containers) permanently fall back to socket GetImage.
func (cap *Capturer) Capture(ctx context.Context) (*agent.Frame, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()

	var data []byte
	var err error
	if cap.conn.hasSHM && !cap.shmBroken {
		data, err = cap.captureSHM()
		if err != nil {
			// broken-SHM environments (server cannot attach the segment):
			// degrade permanently to the portable socket path
			cap.shmBroken = true
			cap.detachLocked()
			data, err = cap.capturePlain()
		}
	} else {
		data, err = cap.capturePlain()
	}
	if err != nil {
		return nil, err
	}
	w, h := cap.conn.Size()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	// ZPixmap rows are padded to a 32-bit boundary (PixmapBytePad), so
	// a width that is not a multiple of 4 would skew every row after
	// the first when decoded flat. 32bpp is BGRx, a true 24-bit server
	// packs BGR triples; MSB-first servers need the pairs swapped.
	stride := (int(w)*cap.conn.BitsPerPixel()/8 + 3) &^ 3
	msb := cap.conn.imageByteOrderMSB()
	switch cap.conn.BitsPerPixel() {
	case 32:
		for row := 0; row < h; row++ {
			i := row * stride
			p := row * img.Stride
			for col := 0; col < w && i+4 <= len(data) && p+4 <= len(img.Pix); col, i, p = col+1, i+4, p+4 {
				r, g, b := data[i+2], data[i+1], data[i+0]
				if msb { // xBGR on MSBFirst servers
					r, g, b = data[i+3], data[i+2], data[i+1]
				}
				img.Pix[p+0] = r
				img.Pix[p+1] = g
				img.Pix[p+2] = b
				img.Pix[p+3] = 0xff
			}
		}
	case 24:
		for row := 0; row < h; row++ {
			i := row * stride
			p := row * img.Stride
			for col := 0; col < w && i+3 <= len(data) && p+4 <= len(img.Pix); col, i, p = col+1, i+3, p+4 {
				r, g, b := data[i+2], data[i+1], data[i+0]
				if msb { // BGR byte order flips on MSBFirst servers
					r, g, b = data[i+0], data[i+1], data[i+2]
				}
				img.Pix[p+0] = r
				img.Pix[p+1] = g
				img.Pix[p+2] = b
				img.Pix[p+3] = 0xff
			}
		}
	default:
		return nil, fmt.Errorf("x11: unsupported root pixmap format: depth %d at %d bits/pixel", cap.conn.Depth(), cap.conn.BitsPerPixel())
	}
	return &agent.Frame{Image: img, W: w, H: h, When: time.Now()}, nil
}

// Close detaches the SHM segment.
func (cap *Capturer) Close() {
	cap.mu.Lock()
	defer cap.mu.Unlock()
	cap.detachLocked()
}

func (cap *Capturer) detachLocked() {
	if cap.shmAttached {
		_ = shm.DetachChecked(cap.conn.c, cap.shmseg).Check()
		cap.shmAttached = false
	}
	if cap.shmID != 0 {
		if cap.shmBuf != nil {
			_ = unix.SysvShmDetach(cap.shmBuf)
			cap.shmBuf = nil
		}
		cap.shmID = 0
	}
}

// captureSHM attaches (or resizes) the shared segment and grabs the frame.
func (cap *Capturer) captureSHM() ([]byte, error) {
	w, h := cap.conn.Size()
	// the segment must hold PADDED rows — the server writes
	// PixmapBytePad(width) bytes per row, not width*bpp/8
	stride := (int(w)*cap.conn.BitsPerPixel()/8 + 3) &^ 3
	size := stride * int(h)
	if !cap.shmAttached || cap.shmLen < size {
		cap.detachLocked()
		seg, err := shm.NewSegId(cap.conn.c)
		if err != nil {
			return nil, err
		}
		id, err := unix.SysvShmGet(unix.IPC_PRIVATE, size, unix.IPC_CREAT|0666)
		if err != nil {
			return nil, fmt.Errorf("x11: shmget: %w", err)
		}
		buf, err := unix.SysvShmAttach(id, 0, 0)
		if err != nil {
			_, _ = unix.SysvShmCtl(id, unix.IPC_RMID, nil)
			return nil, fmt.Errorf("x11: shmat: %w", err)
		}
		if err := shm.AttachChecked(cap.conn.c, seg, uint32(id), false).Check(); err != nil {
			// never leak the client mapping on the attach-failure path
			_, _ = unix.SysvShmCtl(id, unix.IPC_RMID, nil)
			_ = unix.SysvShmDetach(buf)
			return nil, fmt.Errorf("x11: shm attach: %w", err)
		}
		cap.shmseg = seg
		cap.shmID = id
		cap.shmBuf = buf
		cap.shmLen = size
		cap.shmAttached = true
		// mark for removal now: the attachment keeps it alive
		_, _ = unix.SysvShmCtl(id, unix.IPC_RMID, nil)
	}
	reply, err := shm.GetImage(cap.conn.c, xproto.Drawable(cap.conn.root),
		0, 0, uint16(w), uint16(h), 0xffffffff, xproto.ImageFormatZPixmap,
		cap.shmseg, 0).Reply()
	if err != nil {
		return nil, fmt.Errorf("x11: shm getimage: %w", err)
	}
	if reply == nil || reply.Size == 0 {
		return nil, fmt.Errorf("x11: empty shm frame")
	}
	// wait for the completion event: the GetImage reply arrives AFTER the
	// completion event; with SHM the server writes into the segment before
	// replying, so the data is already valid here.
	return cap.shmBuf[:size], nil
}

// capturePlain uses the classic XGetImage over the socket (compat path).
func (cap *Capturer) capturePlain() ([]byte, error) {
	w, h := cap.conn.Size()
	reply, err := xproto.GetImage(cap.conn.c, xproto.ImageFormatZPixmap,
		xproto.Drawable(cap.conn.root), 0, 0, uint16(w), uint16(h), 0xffffffff).Reply()
	if err != nil {
		return nil, fmt.Errorf("x11: getimage: %w", err)
	}
	return reply.Data, nil
}
