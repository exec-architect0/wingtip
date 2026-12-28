package wayland

import (
	"context"
	"fmt"
	"image"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/exec-architect0/wingtip/internal/agent"
)

// ScreencopyCapturer implements agent.Capturer via wlr-screencopy.
type ScreencopyCapturer struct {
	client *Client

	mu    sync.Mutex
	pool  *ShmPool
	poolW int
	poolH int
}

// NewScreencopyCapturer wires the capturer.
func NewScreencopyCapturer(c *Client) *ScreencopyCapturer {
	return &ScreencopyCapturer{client: c}
}

// Capture grabs the next frame of the primary output.
func (s *ScreencopyCapturer) Capture(ctx context.Context) (*agent.Frame, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.client.outputIDs) == 0 {
		return nil, fmt.Errorf("wayland: no wl_output to capture")
	}
	conn := s.client.conn

	type frameInfo struct {
		format, width, height, stride uint32
	}
	var (
		info     frameInfo
		haveInfo bool
		failed   bool
		ready    bool
		yInvert  bool
	)
	cond := make(chan struct{}, 1)
	frameID := conn.NewID()
	conn.Register(frameID, "zwlr_screencopy_frame_v1", func(opcode uint16, r *Reader, _ []*os.File) {
		switch opcode {
		case frameEvBuffer:
			info = frameInfo{format: r.Uint32(), width: r.Uint32(), height: r.Uint32(), stride: r.Uint32()}
			haveInfo = true
			if s.client.screencopyVersion < 3 {
				// v1/v2: the buffer event itself allows copy
				signal(cond)
			}
		case frameEvFlags:
			if r.Uint32()&1 != 0 { // y_invert
				yInvert = true
			}
		case frameEvReady:
			ready = true
			signal(cond)
		case frameEvFailed:
			failed = true
			signal(cond)
		case frameEvBufferDone:
			// buffer_done follows the buffer event — or, on a
			// compositor that offers no shm formats, nothing at
			// all. Signal either way: haveInfo decides below.
			signal(cond)
		}
	})
	defer conn.Unregister(frameID)

	// manager.capture_output(frame, overlay_cursor=0, output)
	if err := conn.Request(s.client.screencopyID, screencopyCaptureOutput,
		ObjectRef(frameID), int32(0), ObjectRef(s.client.outputIDs[0])); err != nil {
		return nil, err
	}

	// wait for buffer info (or failure) — interruptible via ctx
	if err := s.client.waitSignal(ctx, cond); err != nil {
		_ = conn.Request(frameID, frameDestroy)
		return nil, err
	}
	if failed || !haveInfo {
		_ = conn.Request(frameID, frameDestroy)
		if !failed && !haveInfo {
			return nil, fmt.Errorf("wayland: compositor offers no shm buffer format for screencopy")
		}
		return nil, fmt.Errorf("wayland: screencopy failed")
	}
	if err := checkBufferGeometry(info.format, info.width, info.height, info.stride); err != nil {
		_ = conn.Request(frameID, frameDestroy)
		return nil, err
	}

	// (re)allocate the pool to fit
	size := int(info.stride) * int(info.height)
	if s.pool == nil || s.poolW != int(info.width) || s.poolH != int(info.height) || len(s.pool.Data()) < size {
		if s.pool != nil {
			s.pool.Destroy()
		}
		pool, err := s.client.CreateShmPool(size)
		if err != nil {
			_ = conn.Request(frameID, frameDestroy)
			return nil, err
		}
		s.pool = pool
		s.poolW, s.poolH = int(info.width), int(info.height)
	}
	bufID, err := s.pool.CreateBuffer(0, info.width, info.height, info.stride, info.format)
	if err != nil {
		_ = conn.Request(frameID, frameDestroy)
		return nil, err
	}
	conn.Unregister(bufID)

	// frame.copy(buffer) → wait ready
	if err := conn.Request(frameID, frameCopy, ObjectRef(bufID)); err != nil {
		_ = conn.Request(frameID, frameDestroy)
		_ = conn.Request(bufID, bufferDestroy) // do not pin the pool server-side
		return nil, err
	}
	if err := s.client.waitSignal(ctx, cond); err != nil {
		_ = conn.Request(frameID, frameDestroy)
		_ = conn.Request(bufID, bufferDestroy)
		return nil, err
	}
	_ = conn.Request(frameID, frameDestroy)
	if failed {
		return nil, fmt.Errorf("wayland: screencopy copy failed")
	}
	if !ready {
		return nil, fmt.Errorf("wayland: screencopy not ready")
	}
	// the frame is consumed; destroy the buffer too, or the
	// compositor keeps one wl_buffer object (and its pool reference)
	// alive per captured frame
	_ = conn.Request(bufID, bufferDestroy)

	img := argbToRGBA(s.pool.Data(), int(info.width), int(info.height), int(info.stride), yInvert)
	return &agent.Frame{Image: img, W: int(info.width), H: int(info.height), When: time.Now()}, nil
}

// Close frees the pool.
func (s *ScreencopyCapturer) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pool != nil {
		s.pool.Destroy()
		s.pool = nil
	}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// checkBufferGeometry rejects impossible buffer parameters from a
// broken compositor before they can drive a negative or gigantic
// allocation: wingtip only understands the two 4-byte 8888 formats, the
// stride must hold a row, and 512 MiB is far beyond any real screen.
func checkBufferGeometry(format, w, h, stride uint32) error {
	if format != shmFormatARGB8888 && format != shmFormatXRGB8888 {
		return fmt.Errorf("wayland: unsupported frame format %d", format)
	}
	if w == 0 || h == 0 || w > 65535 || h > 65535 {
		return fmt.Errorf("wayland: impossible frame size %dx%d", w, h)
	}
	if stride < w*4 || stride > w*4+4096 {
		return fmt.Errorf("wayland: bad stride %d for width %d", stride, w)
	}
	if size := uint64(stride) * uint64(h); size > 512<<20 {
		return fmt.Errorf("wayland: frame buffer too large (%d bytes)", size)
	}
	return nil
}

// argbToRGBA converts a wl_shm ARGB/XRGB8888 row-strided buffer into an
// RGBA image (optionally flipping vertically for y_invert).
func argbToRGBA(data []byte, w, h, stride int, yInvert bool) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for row := 0; row < h; row++ {
		src := row * stride
		if src+4*w > len(data) {
			break
		}
		dstRow := row
		if yInvert {
			dstRow = h - 1 - row
		}
		dst := dstRow * img.Stride
		for x := 0; x < w; x++ {
			b0, b1, b2 := data[src+x*4+2], data[src+x*4+1], data[src+x*4+0]
			img.Pix[dst+x*4+0] = b0 // R
			img.Pix[dst+x*4+1] = b1 // G
			img.Pix[dst+x*4+2] = b2 // B
			img.Pix[dst+x*4+3] = 0xff
		}
	}
	return img
}

// ExtCopyCapturer implements agent.Capturer via ext-image-copy-capture.
type ExtCopyCapturer struct {
	client *Client

	mu   sync.Mutex
	pool *ShmPool
	sess uint32

	// live buffer constraints, updated by the session handler on the
	// wire reader goroutine (the compositor re-sends buffer_size +
	// done whenever they change — e.g. an output resize)
	liveW, liveH atomic.Uint32

	// stopped is set from the wire reader goroutine by the session
	// .stopped event; it must not need e.mu (Capture holds it while
	// waiting on the session's condition channel).
	stopped atomic.Bool
}

// NewExtCopyCapturer wires the capturer.
func NewExtCopyCapturer(c *Client) *ExtCopyCapturer {
	return &ExtCopyCapturer{client: c}
}

// Capture grabs the next frame via the session's first frame flow.
func (e *ExtCopyCapturer) Capture(ctx context.Context) (*agent.Frame, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	conn := e.client.conn

	if e.sess != 0 && e.stopped.Load() {
		// the compositor stopped the old session (output change,
		// lock screen): destroy the inert object and rebuild below
		_ = conn.Request(e.sess, sessDestroy)
		e.sess = 0
		e.stopped.Store(false)
	}
	if e.sess == 0 {
		sessID := conn.NewID()
		var (
			fmts []uint32
			done bool
		)
		cond := make(chan struct{}, 2)
		conn.Register(sessID, "ext_image_copy_capture_session_v1", func(opcode uint16, r *Reader, _ []*os.File) {
			switch opcode {
			case sessEvBufferSize:
				w, h := r.Uint32(), r.Uint32()
				e.liveW.Store(w)
				e.liveH.Store(h)
			case sessEvShmFormat:
				fmts = append(fmts, r.Uint32())
			case sessEvDone:
				done = true
				signal(cond)
			case sessEvStopped:
				e.stopped.Store(true)
				signal(cond)
			}
		})
		// the session's source is an ext_image_capture_source_v1 for
		// the primary output — NOT a wl_seat (a type error every real
		// compositor rejects)
		srcID, err := e.client.EnsureCaptureSource()
		if err != nil {
			conn.Unregister(sessID)
			return nil, err
		}
		if err := conn.Request(e.client.extCopyID, extCopyCreateSession, ObjectRef(sessID), ObjectRef(srcID), uint32(0)); err != nil {
			conn.Unregister(sessID)
			return nil, err
		}
		if err := e.client.waitSignal(ctx, cond); err != nil {
			// never leak the server-side session (and its handler)
			_ = conn.Request(sessID, sessDestroy)
			conn.Unregister(sessID)
			return nil, err
		}
		if !done {
			_ = conn.Request(sessID, sessDestroy)
			conn.Unregister(sessID)
			return nil, fmt.Errorf("wayland: ext-copy session did not provide buffer constraints")
		}
		hasXRGB := false
		for _, f := range fmts {
			if f == shmFormatXRGB8888 {
				hasXRGB = true
			}
		}
		if !hasXRGB {
			_ = conn.Request(sessID, sessDestroy)
			conn.Unregister(sessID)
			return nil, fmt.Errorf("wayland: ext-copy session offers no XRGB8888 shm format")
		}
		w, h := e.liveW.Load(), e.liveH.Load()
		if err := checkBufferGeometry(shmFormatXRGB8888, w, h, w*4); err != nil {
			_ = conn.Request(sessID, sessDestroy)
			conn.Unregister(sessID)
			return nil, err
		}
		e.sess = sessID
	}

	// live constraints: the compositor re-sends buffer_size when the
	// output changes, so read them fresh on every frame attempt
	w, h := e.liveW.Load(), e.liveH.Load()
	if w == 0 || h == 0 {
		return nil, fmt.Errorf("wayland: ext-copy session has no buffer size")
	}
	if err := checkBufferGeometry(shmFormatXRGB8888, w, h, w*4); err != nil {
		return nil, err
	}

	var (
		ready  bool
		failed bool
	)
	cond := make(chan struct{}, 2)
	frameID := conn.NewID()
	conn.Register(frameID, "ext_image_copy_capture_frame_v1", func(opcode uint16, r *Reader, _ []*os.File) {
		switch opcode {
		case frmEvTransform:
			r.Int32()
		case frmEvReady:
			ready = true
			signal(cond)
		case frmEvFailed:
			failed = true
			signal(cond)
		}
	})

	// the protocol allows at most ONE live frame per session: after
	// create_frame is SENT, every exit path must destroy it, or the
	// next create_frame raises duplicate_frame and kills the
	// connection. Before that request the compositor has never seen
	// the object — destroying it then is itself a protocol error (a
	// failed pool allocation once killed the whole connection this
	// way), so the defer is armed only once create_frame is on the wire.
	frameAlive := false
	defer func() {
		if frameAlive {
			_ = conn.Request(frameID, frmDestroy)
		}
		conn.Unregister(frameID)
	}()

	stride := 4 * int(w)
	size := stride * int(h)
	if e.pool == nil || len(e.pool.Data()) < size {
		if e.pool != nil {
			e.pool.Destroy()
		}
		pool, err := e.client.CreateShmPool(size)
		if err != nil {
			return nil, err
		}
		e.pool = pool
	}
	bufID, err := e.pool.CreateBuffer(0, w, h, uint32(stride), shmFormatXRGB8888)
	if err != nil {
		return nil, err
	}
	bufAlive := true
	defer func() {
		if bufAlive {
			_ = conn.Request(bufID, bufferDestroy) // never pin the pool server-side
		}
		conn.Unregister(bufID)
	}()

	// create_frame → attach_buffer → damage_buffer(full) → capture
	if err := conn.Request(e.sess, sessCreateFrame, ObjectRef(frameID)); err != nil {
		return nil, err
	}
	frameAlive = true
	if err := conn.Request(frameID, frmAttachBuffer, ObjectRef(bufID)); err != nil {
		return nil, err
	}
	_ = conn.Request(frameID, frmDamageBuffer, int32(0), int32(0), int32(w), int32(h))
	if err := conn.Request(frameID, frmCapture); err != nil {
		return nil, err
	}
	if err := e.client.waitSignal(ctx, cond); err != nil {
		return nil, err
	}
	_ = conn.Request(frameID, frmDestroy)
	frameAlive = false
	if failed {
		return nil, fmt.Errorf("wayland: ext-copy frame failed")
	}
	if !ready {
		return nil, fmt.Errorf("wayland: ext-copy frame not ready")
	}
	// the frame is consumed; destroy the buffer too, or the
	// compositor keeps one wl_buffer object (and its pool reference)
	// alive per captured frame
	_ = conn.Request(bufID, bufferDestroy)
	bufAlive = false
	img := argbToRGBA(e.pool.Data(), int(w), int(h), stride, false)
	// destroy the session too: from its SECOND frame on, the protocol
	// lets a compositor wait indefinitely for source content to change
	// (damage-driven delivery) — a static screen would wedge every
	// /W, settle and pre-click capture. A fresh session restores the
	// "first frame must be delivered" contract per capture.
	_ = conn.Request(e.sess, sessDestroy)
	conn.Unregister(e.sess)
	e.sess = 0
	return &agent.Frame{Image: img, W: int(w), H: int(h), When: time.Now()}, nil
}

// Close tears the session and pool down.
func (e *ExtCopyCapturer) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pool != nil {
		e.pool.Destroy()
		e.pool = nil
	}
	if e.sess != 0 {
		_ = e.client.conn.Request(e.sess, sessDestroy)
		e.sess = 0
	}
}
