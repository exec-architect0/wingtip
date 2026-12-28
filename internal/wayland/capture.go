package wayland

import (
	"context"
	"fmt"
	"image"
	"os"
	"sync"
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
			if haveInfo {
				signal(cond)
			}
		}
	})
	defer conn.Unregister(frameID)

	// manager.capture_output(frame, overlay_cursor=0, output)
	if err := conn.Request(s.client.screencopyID, screencopyCaptureOutput,
		ObjectRef(frameID), int32(0), ObjectRef(s.client.outputIDs[0])); err != nil {
		return nil, err
	}

	// wait for buffer info (or failure) — interruptible via ctx
	if err := waitSignal(ctx, cond); err != nil {
		_ = conn.Request(frameID, frameDestroy)
		return nil, err
	}
	if failed || !haveInfo {
		_ = conn.Request(frameID, frameDestroy)
		return nil, fmt.Errorf("wayland: screencopy failed")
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
		return nil, err
	}
	if err := waitSignal(ctx, cond); err != nil {
		_ = conn.Request(frameID, frameDestroy)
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

// waitSignal blocks until ch fires or ctx dies.
func waitSignal(ctx context.Context, ch chan struct{}) error {
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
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

	mu           sync.Mutex
	pool         *ShmPool
	sess         uint32
	sessW, sessH uint32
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

	if e.sess == 0 {
		sessID := conn.NewID()
		var (
			w, h uint32
			fmts []uint32
			done bool
		)
		cond := make(chan struct{}, 2)
		conn.Register(sessID, "ext_image_copy_capture_session_v1", func(opcode uint16, r *Reader, _ []*os.File) {
			switch opcode {
			case sessEvBufferSize:
				w, h = r.Uint32(), r.Uint32()
			case sessEvShmFormat:
				fmts = append(fmts, r.Uint32())
			case sessEvDone:
				done = true
				signal(cond)
			case sessEvStopped:
				signal(cond)
			}
		})
		// create_session(source=wl_seat, options=0)
		if err := conn.Request(e.client.extCopyID, extCopyCreateSession, ObjectRef(sessID), ObjectRef(e.client.seatID), uint32(0)); err != nil {
			return nil, err
		}
		if err := waitSignal(ctx, cond); err != nil {
			return nil, err
		}
		if !done || w == 0 {
			return nil, fmt.Errorf("wayland: ext-copy session did not provide buffer constraints")
		}
		e.sess = sessID
		e.sessW, e.sessH = w, h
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
	defer conn.Unregister(frameID)

	w, h := e.sessW, e.sessH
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
	conn.Unregister(bufID)

	// create_frame → attach_buffer → damage_buffer(full) → capture
	if err := conn.Request(e.sess, sessCreateFrame, ObjectRef(frameID)); err != nil {
		return nil, err
	}
	if err := conn.Request(frameID, frmAttachBuffer, ObjectRef(bufID)); err != nil {
		return nil, err
	}
	_ = conn.Request(frameID, frmDamageBuffer, int32(0), int32(0), int32(w), int32(h))
	if err := conn.Request(frameID, frmCapture); err != nil {
		return nil, err
	}
	if err := waitSignal(ctx, cond); err != nil {
		return nil, err
	}
	_ = conn.Request(frameID, frmDestroy)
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
	img := argbToRGBA(e.pool.Data(), int(w), int(h), stride, false)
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
