package wayland

import (
	"fmt"
	"image"
	"os"
	"sync"

	"github.com/exec-architect0/wingtip/internal/render"
)

// Overlay is the click-through cursor tooltip on wlr-layer-shell: a
// top-layer surface with an empty input region, positioned by margins
// (screen coordinates), updated through a wl_shm buffer.
type Overlay struct {
	client *Client

	surface uint32
	region  uint32
	layerS  uint32

	pool    *ShmPool
	bufID   uint32
	w, h    int
	x, y    int
	visible bool

	// Show/Hide run on the router goroutine while the agent's diff
	// loop reads Bounds; the wire reader also flips visible on the
	// closed event — every field access takes the lock
	mu sync.Mutex
}

// NewOverlay builds the layer-shell tooltip.
func NewOverlay(c *Client) (*Overlay, error) {
	if !c.HasLayerShell() {
		return nil, fmt.Errorf("wayland: wlr-layer-shell not available (tooltip unsupported here)")
	}
	o := &Overlay{client: c}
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
			// ack + commit the current buffer state (initial commit)
			_ = c.Conn().Request(o.layerS, layerSurfaceAckConfigure, serial)
			_ = c.Conn().Request(o.surface, surfaceCommit)
		case layerSurfaceEvClosed:
			o.mu.Lock()
			o.visible = false
			o.mu.Unlock()
		}
	})
	// get_layer_surface(surface, output=nil, layer=Top, "wingtip")
	if err := c.Conn().Request(c.layerShellID, layerShellGetLayerSurface,
		ObjectRef(o.layerS), ObjectRef(o.surface), ObjectRef(0), uint32(LayerTop), "wingtip"); err != nil {
		return nil, err
	}
	// initial commit so the compositor sends configure
	if err := c.Conn().Request(o.surface, surfaceCommit); err != nil {
		return nil, err
	}
	return o, nil
}

// Show renders text at (x, y) — top-left in screen coordinates (the
// caller computes placement with render.EdgeFlip).
func (o *Overlay) Show(text string, x, y int) error {
	img, w, h := render.DrawTooltip(text, render.DefaultStyle())
	size := w * h * 4

	o.mu.Lock()
	defer o.mu.Unlock()

	// (re)allocate pool on size changes
	if o.pool == nil || o.w != w || o.h != h {
		if o.pool != nil {
			// the old buffer still pins the old pool
			// compositor-side; destroy both in order
			_ = o.client.Conn().Request(o.bufID, bufferDestroy)
			o.pool.Destroy()
		}
		pool, err := o.client.CreateShmPool(size)
		if err != nil {
			return err
		}
		o.pool = pool
		o.w, o.h = w, h
		o.bufID, err = pool.CreateBuffer(0, uint32(w), uint32(h), uint32(4*w), shmFormatARGB8888)
		if err != nil {
			return err
		}
	}
	// write RGBA→BGRA into the pool
	data := o.pool.Data()
	for i := 0; i+4 <= len(data) && i+4 <= 4*size; i += 4 {
		a := img.Pix[i+3]
		// premultiply for ARGB8888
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
	if err := o.client.Conn().Request(o.surface, surfaceAttach, ObjectRef(o.bufID), int32(0), int32(0)); err != nil {
		return err
	}
	_ = o.client.Conn().Request(o.surface, surfaceDamage, int32(0), int32(0), int32(w), int32(h))
	if err := o.client.Conn().Request(o.surface, surfaceCommit); err != nil {
		return err
	}
	o.x, o.y = x, y
	o.visible = true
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
	o.visible = false
	return nil
}

// Bounds returns the overlay rectangle for diff masking.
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
	if o.pool != nil {
		if o.bufID != 0 {
			_ = o.client.Conn().Request(o.bufID, bufferDestroy)
		}
		o.pool.Destroy()
		o.pool = nil
	}
	if o.layerS != 0 {
		_ = o.client.Conn().Request(o.layerS, layerSurfaceDestroy)
	}
	_ = o.client.Conn().Request(o.surface, surfaceCommit)
}

func premul(c uint8, a uint8) uint8 {
	return uint8(int(c) * int(a) / 255)
}
