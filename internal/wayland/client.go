package wayland

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"
)

// Core protocol opcodes. An opcode is the request's/event's position in
// its interface's definition in wayland.xml — cross-checked against the
// generated wayland-client-protocol.h (libwayland 1.23). wl_surface's
// first request is destroy (0), which shifts every later request up by
// one from the naive reading.
const (
	displaySync             = 0
	displayGetRegistry      = 1
	displayEvError          = 0
	displayEvDeleteID       = 1
	registryBind            = 0
	registryGlobal          = 0
	callbackDone            = 0
	shmCreatePool           = 0
	shmEvFormat             = 0
	poolCreateBuffer        = 0
	poolDestroy             = 1
	bufferDestroy           = 0
	bufferReleaseEv         = 0
	compositorCreateSurface = 0
	compositorCreateRegion  = 1
	surfaceDestroy          = 0
	surfaceAttach           = 1
	surfaceDamage           = 2
	surfaceFrame            = 3
	surfaceSetOpaqueRegion  = 4
	surfaceSetInputRegion   = 5
	surfaceCommit           = 6
	surfaceSetBufferScale   = 8
	regionDestroy           = 0
	regionAdd               = 1
)

// SHM formats.
const (
	shmFormatARGB8888 = 0
	shmFormatXRGB8888 = 1
)

// wlr-screencopy-unstable-v1.
const (
	screencopyCaptureOutput  = 0
	screencopyDestroyManager = 2
	frameCopy                = 0
	frameDestroy             = 1
	frameEvBuffer            = 0
	frameEvFlags             = 1
	frameEvReady             = 2
	frameEvFailed            = 3
	frameEvDamage            = 4
	frameEvBufferDone        = 6
)

// ext-image-copy-capture-v1. Session requests: create_frame(0),
// destroy(1). Frame requests: destroy(0), attach_buffer(1),
// damage_buffer(2), capture(3) — the buffer requests belong to the FRAME
// object (binding them on the session is a protocol error).
const (
	extCopyCreateSession  = 0
	extCopyDestroyManager = 2
	sessCreateFrame       = 0
	sessDestroy           = 1
	sessEvBufferSize      = 0
	sessEvShmFormat       = 1
	sessEvDone            = 4
	sessEvStopped         = 5
	frmDestroy            = 0
	frmAttachBuffer       = 1
	frmDamageBuffer       = 2
	frmCapture            = 3
	frmEvTransform        = 0
	frmEvReady            = 3
	frmEvFailed           = 4
)

// wlr-layer-shell-unstable-v1.
const (
	layerShellGetLayerSurface            = 0
	layerShellDestroy                    = 1
	layerSurfaceSetSize                  = 0
	layerSurfaceSetAnchor                = 1
	layerSurfaceSetExclusiveZone         = 2
	layerSurfaceSetMargin                = 3
	layerSurfaceSetKeyboardInteractivity = 4
	layerSurfaceAckConfigure             = 6
	layerSurfaceDestroy                  = 7
	layerSurfaceEvConfigure              = 0
	layerSurfaceEvClosed                 = 1
)

// Layer enum.
const (
	LayerBackground = 0
	LayerBottom     = 1
	LayerTop        = 2
	LayerOverlay    = 3
)

// Anchor bits.
const (
	AnchorTop    = 1
	AnchorBottom = 2
	AnchorLeft   = 4
	AnchorRight  = 8
)

// Keyboard interactivity.
const (
	KeyboardNone      = 0
	KeyboardExclusive = 1
	KeyboardOnDemand  = 2
)

// Global is one registry global.
type Global struct {
	Name      uint32
	Interface string
	Version   uint32
}

// wl_output events (geometry is not needed — only mode and scale are).
const (
	outputEvMode  = 1
	outputEvScale = 3
)

// WL_OUTPUT_MODE_CURRENT flag of the mode event.
const modeFlagCurrent = 1

// outputInfo tracks one output's advertised mode and scale.
type outputInfo struct {
	modeW, modeH int // current mode, in physical pixels
	scale        int // compositor scale factor (>= 1)
}

// Client is the high-level wingtip Wayland client.
type Client struct {
	conn *Conn

	mu      sync.Mutex
	globals []Global
	regID   uint32

	shmID        uint32
	compositorID uint32
	outputIDs    []uint32
	outputs      []outputInfo
	screencopyID uint32
	extCopyID    uint32
	layerShellID uint32

	// ext_image_capture_source_v1 for the primary output (created
	// lazily; the source outlives capture sessions)
	srcMgrID uint32
	srcID    uint32

	// screencopy manager version (for buffer_done semantics)
	screencopyVersion uint32
}

// Connect opens the compositor and gathers globals. A compositor that
// accepts the socket but never answers cannot wedge startup: the
// registry round trips run under a short deadline.
func ConnectClient(path string) (*Client, error) {
	conn, err := Connect(path)
	if err != nil {
		return nil, err
	}
	c := &Client{}
	c.conn = conn
	go func() { _ = conn.RunLoop() }()
	if err := c.init(); err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

// Conn exposes the wire connection.
func (c *Client) Conn() *Conn { return c.conn }

// Close closes the connection.
func (c *Client) Close() { c.conn.Close() }

func (c *Client) init() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	regID := c.conn.NewID()
	c.regID = regID
	c.conn.Register(regID, "wl_registry", func(opcode uint16, r *Reader, _ []*os.File) {
		if opcode == registryGlobal {
			g := Global{Name: r.Uint32(), Interface: r.String(), Version: r.Uint32()}
			c.mu.Lock()
			c.globals = append(c.globals, g)
			c.mu.Unlock()
		}
	})
	if err := c.conn.Request(1, displayGetRegistry, ObjectRef(regID)); err != nil {
		return err
	}
	if err := c.roundTripCtx(ctx); err != nil {
		return err
	}
	return c.bindCoreCtx(ctx)
}

// roundTrip syncs with the compositor and waits for the callback, so all
// events triggered by previously issued requests have been delivered
// when it returns. A compositor that dies before answering must unwind
// the wait, not wedge it forever — hence the Dead() select.
func (c *Client) roundTrip() error { return c.roundTripCtx(context.Background()) }

// roundTripCtx is roundTrip under a caller-supplied context (init uses
// a deadline so a live-but-silent compositor fails startup cleanly).
func (c *Client) roundTripCtx(ctx context.Context) error {
	cbID := c.conn.NewID()
	done := make(chan struct{})
	c.conn.Register(cbID, "wl_callback", func(opcode uint16, _ *Reader, _ []*os.File) {
		if opcode == callbackDone {
			select {
			case <-done:
			default:
				close(done)
			}
		}
	})
	if err := c.conn.Request(1, displaySync, ObjectRef(cbID)); err != nil {
		return err
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wayland: compositor did not answer sync: %w", ctx.Err())
	case <-c.conn.Dead():
		if err := c.conn.LastError(); err != nil {
			return fmt.Errorf("wayland: %w", err)
		}
		return fmt.Errorf("wayland: %w", ErrCompositorGone)
	}
}

// waitSignal blocks until ch fires, the context dies, or the compositor
// connection is lost — a compositor that hangs up mid-capture must
// return an error, not wedge the agent loop until the context expires.
func (c *Client) waitSignal(ctx context.Context, ch chan struct{}) error {
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-c.conn.Dead():
		if err := c.conn.LastError(); err != nil {
			return fmt.Errorf("wayland: %w", err)
		}
		return fmt.Errorf("wayland: %w", ErrCompositorGone)
	}
}

// bind binds one interface and returns the new object id.
func (c *Client) bind(g Global, want uint32) (uint32, error) {
	ver := g.Version
	if ver > want {
		ver = want
	}
	id := c.conn.NewID()
	if err := c.conn.Request(c.regID, registryBind, g.Name, g.Interface, int32(ver), ObjectRef(id)); err != nil {
		return 0, err
	}
	return id, nil
}

// bindAt binds global g as the ALREADY-CREATED object id with its event
// handler ALREADY REGISTERED. Compositors may emit events spontaneously
// the instant an object is bound — wl_output sends geometry/mode/scale
// on bind — and a handler installed after the bind request is on the
// wire races the compositor's first event: the RunLoop dispatches it
// before Register runs and silently drops it (events for unregistered
// ids are ignored). On fast machines that race fired sporadically and
// a client connected without ever learning its output size — the
// "second connection saw no output mode" flake that hit two
// consecutive release tag runs.
func (c *Client) bindAt(g Global, want uint32, id uint32, iface string, h ObjectHandler) error {
	ver := g.Version
	if ver > want {
		ver = want
	}
	c.conn.Register(id, iface, h)
	return c.conn.Request(c.regID, registryBind, g.Name, g.Interface, int32(ver), ObjectRef(id))
}

func (c *Client) find(iface string) (Global, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, g := range c.globals {
		if g.Interface == iface {
			return g, true
		}
	}
	return Global{}, false
}

// HasInterface reports whether a global exists.
func (c *Client) HasInterface(iface string) bool {
	_, ok := c.find(iface)
	return ok
}

// bindCore binds the objects wingtip uses; optional ones are remembered,
// absent ones are skipped (the doctor explains).
// bindCoreCtx is bindCore under the init deadline: a compositor that
// answers the registry sync and then goes silent while still holding
// the socket must not wedge startup at the bind round trip either.
func (c *Client) bindCoreCtx(ctx context.Context) error {
	if err := c.bindCore(); err != nil {
		return err
	}
	return c.roundTripCtx(ctx)
}

func (c *Client) bindCore() error {
	type binding struct {
		iface string
		want  uint32
		dst   *uint32
	}
	// wl_seat is deliberately not bound: wingtip injects input through
	// the RemoteDesktop portal or uinput, never through wl_seat, and
	// compositors without a seat (weston headless) still support
	// screencopy capture.
	for _, b := range []binding{
		{"wl_shm", 1, &c.shmID},
		{"wl_compositor", 4, &c.compositorID},
	} {
		g, ok := c.find(b.iface)
		if !ok {
			return fmt.Errorf("wayland: %s not advertised", b.iface)
		}
		id, err := c.bind(g, b.want)
		if err != nil {
			return err
		}
		*b.dst = id
	}
	// outputs (any): bound at v2 so the scale event arrives (v1
	// compositors simply never send it and the scale stays 1)
	c.mu.Lock()
	var outputs []Global
	for _, g := range c.globals {
		if g.Interface == "wl_output" {
			outputs = append(outputs, g)
		}
	}
	c.mu.Unlock()
	for _, g := range outputs {
		id := c.conn.NewID()
		c.outputIDs = append(c.outputIDs, id)
		c.outputs = append(c.outputs, outputInfo{scale: 1})
		idx := len(c.outputs) - 1
		// the handler is registered BEFORE the bind request is sent:
		// wl_output emits geometry/mode/scale spontaneously on bind,
		// and an event dispatched ahead of Register would be silently
		// dropped — the client would never learn its output size
		if err := c.bindAt(g, 2, id, "wl_output", func(opcode uint16, r *Reader, _ []*os.File) {
			switch opcode {
			case outputEvMode:
				flags := r.Uint32()
				w, h := int(r.Int32()), int(r.Int32())
				_ = r.Uint32() // refresh
				if flags&modeFlagCurrent != 0 {
					c.mu.Lock()
					c.outputs[idx].modeW, c.outputs[idx].modeH = w, h
					c.mu.Unlock()
				}
			case outputEvScale:
				s := int(r.Int32())
				c.mu.Lock()
				if s < 1 {
					s = 1
				}
				c.outputs[idx].scale = s
				c.mu.Unlock()
			}
		}); err != nil {
			return err
		}
	}
	// optional protocols
	if g, ok := c.find("zwlr_screencopy_manager_v1"); ok {
		id, err := c.bind(g, 3)
		if err != nil {
			return err
		}
		c.screencopyID = id
		// buffer_done semantics exist from v3; the bound version is
		// min(advertised, 3)
		if g.Version > 3 {
			c.screencopyVersion = 3
		} else {
			c.screencopyVersion = g.Version
		}
	}
	if g, ok := c.find("ext_image_copy_capture_manager_v1"); ok {
		id, err := c.bind(g, 1)
		if err != nil {
			return err
		}
		c.extCopyID = id
	}
	// ext-image-copy-capture captures THROUGH a source object created
	// by ext_output_image_capture_source_manager_v1 — passing a wl_seat
	// as the source (as this code once did) is a type error every real
	// compositor disconnects for
	if g, ok := c.find("ext_output_image_capture_source_manager_v1"); ok {
		id, err := c.bind(g, 1)
		if err != nil {
			return err
		}
		c.srcMgrID = id
	}
	if g, ok := c.find("zwlr_layer_shell_v1"); ok {
		id, err := c.bind(g, 4)
		if err != nil {
			return err
		}
		c.layerShellID = id
	}
	// a compositor with no capture protocol (e.g. weston headless) is
	// NOT a connect error: the caller decides what to do — runWayland
	// falls back to the portal, doctor reports what is missing
	// the output binds above trigger geometry/mode/scale events; one
	// more round trip makes OutputSize reliable as soon as
	// ConnectClient returns (bindCoreCtx runs it under the deadline)
	return nil
}

// EnsureCaptureSource lazily creates the ext_image_capture_source_v1
// object for the primary output (used by ext-image-copy-capture; the
// source outlives capture sessions).
func (c *Client) EnsureCaptureSource() (uint32, error) {
	c.mu.Lock()
	srcID, mgrID := c.srcID, c.srcMgrID
	outputs := append([]uint32(nil), c.outputIDs...)
	c.mu.Unlock()
	if srcID != 0 {
		return srcID, nil
	}
	if mgrID == 0 {
		return 0, fmt.Errorf("wayland: ext_output_image_capture_source_manager_v1 not advertised")
	}
	if len(outputs) == 0 {
		return 0, fmt.Errorf("wayland: no wl_output to capture")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.srcID != 0 {
		return c.srcID, nil
	}
	if mgrID == 0 {
		return 0, fmt.Errorf("wayland: ext_output_image_capture_source_manager_v1 not advertised")
	}
	if len(c.outputIDs) == 0 {
		return 0, fmt.Errorf("wayland: no wl_output to capture")
	}
	id := c.conn.NewID()
	if err := c.conn.Request(mgrID, 0 /* create_source */, ObjectRef(id), ObjectRef(c.outputIDs[0])); err != nil {
		return 0, err
	}
	c.srcID = id
	return id, nil
}

// OutputSize returns the logical size of the first output with a known
// mode — the current mode divided by the compositor scale factor (so a
// 3840x2160 panel at 200% reports 1920x1080). Callers that have no
// capture session use it instead of inventing a screen size.
// Fractional scaling (150%+) is approximated by the integer scale; the
// xdg-output protocol would be needed for the exact logical size.
func (c *Client) OutputSize() (int, int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, o := range c.outputs {
		if o.modeW > 0 && o.modeH > 0 {
			s := o.scale
			if s < 1 {
				s = 1
			}
			w := (o.modeW + s - 1) / s
			h := (o.modeH + s - 1) / s
			return w, h, true
		}
	}
	return 0, 0, false
}

// HasScreencopy reports wlr-screencopy availability.
func (c *Client) HasScreencopy() bool { return c.screencopyID != 0 }

// HasExtCopy reports ext-image-copy-capture availability.
func (c *Client) HasExtCopy() bool { return c.extCopyID != 0 }

// HasLayerShell reports wlr-layer-shell availability.
func (c *Client) HasLayerShell() bool { return c.layerShellID != 0 }

// Globals returns every interface the compositor advertised, with its
// advertised version — the full capability picture (diagnostics and
// the live-compositor tests use it to see exactly what a real
// compositor offers, not what we assume it does).
func (c *Client) Globals() []Global {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Global(nil), c.globals...)
}

// --- SHM helpers ---------------------------------------------------------

// ShmPool is a wl_shm pool backed by a memfd + mmap.
type ShmPool struct {
	client *Client
	id     uint32
	fd     int
	data   []byte
}

// CreateShmPool creates a pool of the given byte size.
func (c *Client) CreateShmPool(size int) (*ShmPool, error) {
	fd, err := memfdCreate()
	if err != nil {
		return nil, err
	}
	if err := ftruncate(fd, int64(size)); err != nil {
		unixClose(fd)
		return nil, err
	}
	data, err := mmapAnonymous(fd, size)
	if err != nil {
		unixClose(fd)
		return nil, err
	}
	poolID := c.conn.NewID()
	c.conn.Register(poolID, "wl_shm_pool", nil)
	if err := c.conn.RequestFD(c.shmID, shmCreatePool, ObjectRef(poolID), FD(fd), int32(size)); err != nil {
		unixClose(fd)
		munmap(data) // never leak the mapping when the request fails
		return nil, err
	}
	return &ShmPool{client: c, id: poolID, fd: fd, data: data}, nil
}

// CreateBuffer creates a wl_buffer in the pool.
func (p *ShmPool) CreateBuffer(offset, w, h, stride, format uint32) (uint32, error) {
	bufID := p.client.conn.NewID()
	p.client.conn.Register(bufID, "wl_buffer", nil)
	if err := p.client.conn.Request(p.id, poolCreateBuffer, ObjectRef(bufID), int32(offset), int32(w), int32(h), int32(stride), format); err != nil {
		return 0, err
	}
	return bufID, nil
}

// Data exposes the mapped bytes.
func (p *ShmPool) Data() []byte { return p.data }

// Destroy cleans the pool up.
func (p *ShmPool) Destroy() {
	if p.id != 0 {
		_ = p.client.conn.Request(p.id, poolDestroy)
		p.id = 0
	}
	if p.data != nil {
		munmap(p.data)
		p.data = nil
	}
	if p.fd >= 0 {
		unixClose(p.fd)
		p.fd = -1
	}
}

// --- compositing surface helpers ----------------------------------------

// CreateSurface creates a wl_surface.
func (c *Client) CreateSurface() uint32 {
	id := c.conn.NewID()
	c.conn.Register(id, "wl_surface", nil)
	_ = c.conn.Request(c.compositorID, compositorCreateSurface, ObjectRef(id))
	return id
}

// CreateRegion creates a wl_region.
func (c *Client) CreateRegion() uint32 {
	id := c.conn.NewID()
	c.conn.Register(id, "wl_region", nil)
	_ = c.conn.Request(c.compositorID, compositorCreateRegion, ObjectRef(id))
	return id
}
