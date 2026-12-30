package wayland

import (
	"fmt"
	"image"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/exec-architect0/wingtip/internal/render"
)

// ovBuf is one of the overlay's two wl_buffers. A buffer may only be
// rewritten after the compositor sent wl_buffer.release for its previous
// use, so the tooltip double-buffers: one buffer attached, the other
// waiting for release.
type ovBuf struct {
	id      uint32
	release chan struct{} // signaled by wl_buffer.release
	used    bool          // attached at least once
}

// overlayConfigureTimeout bounds every wait for a compositor configure
// — the initial one AND re-maps. The initial wait was once unbounded:
// a Plasma session that never sent the first configure hung wingtip at
// startup forever, silently, with the chat front end never reached
// (the real-world freeze report; the re-map path already had a bound).
var overlayConfigureTimeout = 3 * time.Second

// Overlay is the click-through cursor tooltip on wlr-layer-shell: a
// top-layer surface with an empty input region, positioned by margins
// (screen coordinates), updated through a wl_shm pool holding two
// wl_buffers.
type Overlay struct {
	client *Client

	surface uint32
	region  uint32
	layerS  uint32

	pool     *ShmPool
	bufs     [2]ovBuf
	cur      int // index of the buffer currently attached (start: none)
	w, h     int
	x, y     int
	visible  bool
	unmapped bool // Hide unmaps; the next Show must wait for configure
	closed   bool // the compositor closed the layer surface: terminal

	configure chan struct{} // one slot per configure event

	// Show/Hide run on the router goroutine while the agent's diff
	// loop reads Bounds; the wire reader also flips visible on the
	// closed event — every field access takes the lock
	mu sync.Mutex

	// snapshot mirrors the geometry for Bounds() WITHOUT taking mu: a
	// Show can legitimately sit in its bounded configure wait for
	// seconds (a slow compositor; kwin --virtual does exactly that on
	// re-map), and Bounds is on the AGENT's capture-diff path — the
	// agent must never queue behind a cosmetic tooltip update. The
	// snapshot may lag one operation behind; that is invisible to a
	// diff mask.
	snapX, snapY, snapW, snapH atomic.Int32
	snapVisible                atomic.Bool
}

// NewOverlay builds the layer-shell tooltip.
func NewOverlay(c *Client) (*Overlay, error) {
	if !c.HasLayerShell() {
		return nil, fmt.Errorf("wayland: wlr-layer-shell not available (tooltip unsupported here)")
	}
	o := &Overlay{client: c, cur: 1, configure: make(chan struct{}, 1)}
	o.surface = c.CreateSurface()
	o.region = c.CreateRegion()
	// click-through: empty input region
	if err := c.Conn().Request(o.surface, surfaceSetInputRegion, ObjectRef(o.region)); err != nil {
		return nil, err
	}
	o.layerS = c.Conn().NewID()
	c.Conn().Register(o.layerS, "zwlr_layer_surface_v1", func(opcode uint16, r *Reader, _ []*os.File) {
		switch opcode {
		case layerSurfaceEvConfigure:
			serial := r.Uint32()
			_ = r.Uint32() // width
			_ = r.Uint32() // height
			// ack + commit the current buffer state
			_ = c.Conn().Request(o.layerS, layerSurfaceAckConfigure, serial)
			_ = c.Conn().Request(o.surface, surfaceCommit)
			signal(o.configure)
		case layerSurfaceEvClosed:
			// "Further changes to the surface will be ignored. The
			// client should destroy the resource" — mark it terminal:
			// committing into a closed surface is a protocol error on
			// wlroots and kills the whole client
			o.mu.Lock()
			o.visible = false
			o.closed = true
			o.mu.Unlock()
			o.snapVisible.Store(false)
		}
	})
	// get_layer_surface: BOUND TO A REAL OUTPUT (the first bound one).
	// The spec allows a null output ("compositor decides"), but passing
	// null is the prime suspect for Plasma never sending the initial
	// configure — wingtip knows its output; use it.
	// get_layer_surface: BOUND TO A REAL OUTPUT (the first bound one).
	// PROVEN on real Plasma 6.3.6 (kwin --virtual, reproduced in this
	// repo's test environment): with a null output kwin NEVER sends
	// the initial configure — wingtip froze at startup exactly there
	// on a real desktop. With the output bound, the configure arrives
	// immediately.
	output := uint32(0)
	c.mu.Lock()
	if len(c.outputIDs) > 0 {
		output = c.outputIDs[0]
	}
	c.mu.Unlock()
	if err := c.Conn().Request(c.layerShellID, layerShellGetLayerSurface,
		ObjectRef(o.layerS), ObjectRef(o.surface), ObjectRef(output), uint32(LayerTop), "wingtip"); err != nil {
		return nil, err
	}
	// set an explicit size BEFORE the first commit: a 0x0 commit is
	// spec-legal ("client-driven size") but compositors differ on when
	// they configure a sizeless layer surface — 1x1 forces the answer
	_ = c.Conn().Request(o.layerS, layerSurfaceSetSize, uint32(1), uint32(1))
	// initial commit (no buffer) so the compositor sends configure —
	// and wait for it: committing a buffer before the first configure
	// is a protocol error on real compositors
	if err := c.Conn().Request(o.surface, surfaceCommit); err != nil {
		return nil, err
	}
	select {
	case <-o.configure:
		return o, nil
	case <-time.After(overlayConfigureTimeout):
		// the compositor never answered the initial commit. Destroy
		// what we created so later calls cannot touch dead objects.
		_ = c.Conn().Request(o.layerS, layerSurfaceDestroy)
		_ = c.Conn().Request(o.region, regionDestroy)
		_ = c.Conn().Request(o.surface, surfaceDestroy)
		return nil, fmt.Errorf("compositor sent no tooltip configure within %v (a compositor quirk) — tooltip disabled", overlayConfigureTimeout)
	case <-c.Conn().Dead():
		return nil, fmt.Errorf("wayland: layer surface never configured: %w", c.Conn().LastError())
	}
}

// Show renders text at (x, y) — top-left in screen coordinates (the
// caller computes placement with render.EdgeFlip).
func (o *Overlay) Show(text string, x, y int) error {
	img, w, h := render.DrawTooltip(text, render.DefaultStyle())
	size := w * h * 4

	o.mu.Lock()
	defer o.mu.Unlock()

	if o.closed {
		return fmt.Errorf("wayland: the compositor closed the tooltip surface (output reconfigured?) — tooltip disabled")
	}
	if o.unmapped {
		// the remap procedure the XML prescribes: commit WITHOUT a
		// buffer, then wait for the fresh configure. Compositors send
		// configure in response to commits — waiting without one
		// deadlocks with o.mu held, taking the whole agent with it.
		// A stale configure from before the unmap is drained first.
		_ = o.client.Conn().Request(o.surface, surfaceAttach, ObjectRef(0), int32(0), int32(0))
		_ = o.client.Conn().Request(o.surface, surfaceCommit)
		select {
		case <-o.configure:
		case <-time.After(3 * time.Second):
			return fmt.Errorf("wayland: layer surface never reconfigured")
		case <-o.client.Conn().Dead():
			return fmt.Errorf("wayland: layer surface never reconfigured: %w", o.client.Conn().LastError())
		}
		o.unmapped = false
	}

	// (re)allocate pool + both buffers on size changes; every failure
	// path leaves the overlay in the pristine all-zero state so the
	// next Show rebuilds cleanly instead of touching dead objects
	if o.pool == nil || o.w != w || o.h != h {
		o.destroyBuffers()
		o.w, o.h = 0, 0
		pool, err := o.client.CreateShmPool(2 * size)
		if err != nil {
			return err
		}
		o.pool = pool
		for i := 0; i < 2; i++ {
			bufID, err := pool.CreateBuffer(uint32(i*size), uint32(w), uint32(h), uint32(4*w), shmFormatARGB8888)
			if err != nil {
				o.destroyBuffers()
				o.pool.Destroy()
				o.pool = nil
				return err
			}
			rel := make(chan struct{}, 1)
			o.bufs[i] = ovBuf{id: bufID, release: rel}
			o.client.Conn().Register(bufID, "wl_buffer", func(opcode uint16, _ *Reader, _ []*os.File) {
				if opcode == bufferReleaseEv {
					signal(rel)
				}
			})
		}
		o.w, o.h = w, h
	}

	// pick the buffer that is NOT attached and wait for its release
	// before rewriting it (bounded: a slow compositor costs a possible
	// tear, never a hang)
	next := 1 - o.cur
	b := &o.bufs[next]
	if b.used {
		select {
		case <-b.release:
		case <-time.After(150 * time.Millisecond):
		case <-o.client.Conn().Dead():
			return fmt.Errorf("wayland: %w", ErrCompositorGone)
		}
	}

	// write RGBA→BGRA (premultiplied for ARGB8888) into this buffer's
	// pool region
	off := next * size
	data := o.pool.Data()[off : off+size]
	for i := 0; i+4 <= len(data) && i+4 <= len(img.Pix); i += 4 {
		a := img.Pix[i+3]
		data[i+0] = premul(img.Pix[i+2], a)
		data[i+1] = premul(img.Pix[i+1], a)
		data[i+2] = premul(img.Pix[i+0], a)
		data[i+3] = a
	}

	// resize + position via margins; anchor top-left
	_ = o.client.Conn().Request(o.layerS, layerSurfaceSetSize, uint32(w), uint32(h))
	_ = o.client.Conn().Request(o.layerS, layerSurfaceSetAnchor, uint32(AnchorTop|AnchorLeft))
	_ = o.client.Conn().Request(o.layerS, layerSurfaceSetExclusiveZone, int32(-1))
	_ = o.client.Conn().Request(o.layerS, layerSurfaceSetMargin, int32(y), int32(0), int32(0), int32(x))
	_ = o.client.Conn().Request(o.layerS, layerSurfaceSetKeyboardInteractivity, uint32(KeyboardNone))
	_ = o.client.Conn().Request(o.surface, surfaceSetBufferScale, int32(1))

	// attach + damage + commit
	if err := o.client.Conn().Request(o.surface, surfaceAttach, ObjectRef(b.id), int32(0), int32(0)); err != nil {
		return err
	}
	_ = o.client.Conn().Request(o.surface, surfaceDamage, int32(0), int32(0), int32(w), int32(h))
	if err := o.client.Conn().Request(o.surface, surfaceCommit); err != nil {
		return err
	}
	o.cur = next
	b.used = true
	o.x, o.y = x, y
	o.visible = true
	o.snapX.Store(int32(x))
	o.snapY.Store(int32(y))
	o.snapW.Store(int32(w))
	o.snapH.Store(int32(h))
	o.snapVisible.Store(true)
	return nil
}

// Hide unmaps the surface (detach a null buffer).
func (o *Overlay) Hide() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.visible {
		return nil
	}
	_ = o.client.Conn().Request(o.surface, surfaceAttach, ObjectRef(0), int32(0), int32(0))
	if err := o.client.Conn().Request(o.surface, surfaceCommit); err != nil {
		return err
	}
	// drain a configure that raced in before the unmap: Show's remap
	// wait must see a FRESH one
	select {
	case <-o.configure:
	default:
	}
	o.visible = false
	o.unmapped = true
	o.snapVisible.Store(false)
	return nil
}

// Bounds returns the overlay rectangle for diff masking.
func (o *Overlay) Bounds() image.Rectangle {
	// the SNAPSHOT, never mu: the agent's diff loop calls this on every
	// capture, and a Show sitting out its bounded configure wait holds
	// mu for seconds — Bounds must not queue the agent behind a
	// cosmetic tooltip update (the r12 daily-use stall)
	if !o.snapVisible.Load() {
		return image.Rectangle{}
	}
	x, y := int(o.snapX.Load()), int(o.snapY.Load())
	w, h := int(o.snapW.Load()), int(o.snapH.Load())
	return image.Rect(x, y, x+w, y+h)
}

// Close destroys the overlay: buffers, pool, layer surface, region and
// surface — the full object tree, in an order the protocol accepts
// (buffer before pool, layer surface before surface).
func (o *Overlay) Close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.destroyBuffers()
	if o.pool != nil {
		o.pool.Destroy()
		o.pool = nil
	}
	if o.layerS != 0 {
		_ = o.client.Conn().Request(o.layerS, layerSurfaceDestroy)
		o.client.Conn().Unregister(o.layerS)
		o.layerS = 0
	}
	if o.region != 0 {
		_ = o.client.Conn().Request(o.region, regionDestroy)
		o.region = 0
	}
	if o.surface != 0 {
		_ = o.client.Conn().Request(o.surface, surfaceDestroy)
		o.surface = 0
	}
}

// destroyBuffers releases both wl_buffers and their handlers; safe to
// call repeatedly (Close, resize, failure rollback).
func (o *Overlay) destroyBuffers() {
	for i := range o.bufs {
		if o.bufs[i].id != 0 {
			_ = o.client.Conn().Request(o.bufs[i].id, bufferDestroy)
			o.client.Conn().Unregister(o.bufs[i].id)
			o.bufs[i] = ovBuf{}
		}
	}
}

func premul(c uint8, a uint8) uint8 {
	return uint8(int(c) * int(a) / 255)
}
