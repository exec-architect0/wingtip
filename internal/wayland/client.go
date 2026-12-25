package wayland

import (
	"fmt"
	"os"
	"sync"
)

// Core protocol opcodes (constants used by the client).
const (
	displaySync             = 0
	displayGetRegistry      = 1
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
	surfaceAttach           = 0
	surfaceDamage           = 1
	surfaceFrame            = 2
	surfaceSetOpaqueRegion  = 3
	surfaceSetInputRegion   = 4
	surfaceCommit           = 5
	surfaceSetBufferScale   = 7
	regionAdd               = 0
)

// SHM formats.
const (
	shmFormatARGB8888 = 0
	shmFormatXRGB8888 = 1
)

// wlr-screencopy-unstable-v1.
const (
	screencopyCaptureOutput  = 0
	screencopyDestroyManager = 1
	frameCopy                = 0
	frameDestroy             = 1
	frameEvBuffer            = 0
	frameEvFlags             = 1
	frameEvReady             = 2
	frameEvFailed            = 3
	frameEvDamage            = 4
	frameEvBufferDone        = 6
)

// ext-image-copy-capture-v1.
const (
	extCopyCreateSession  = 0
	extCopyDestroyManager = 2
	sessCreateFrame       = 0
	sessDestroy           = 1
	sessAttachBuffer      = 2
	sessDamageBuffer      = 3
	sessCapture           = 4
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

// Client is the high-level wingtip Wayland client.
type Client struct {
	conn *Conn

	mu      sync.Mutex
	globals []Global
	regID   uint32

	shmID        uint32
	compositorID uint32
	seatID       uint32
	outputIDs    []uint32
	screencopyID uint32
	extCopyID    uint32
	layerShellID uint32

	// screencopy manager version (for buffer_done semantics)
	screencopyVersion uint32
}

// Connect opens the compositor and gathers globals.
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
	<-done
	return c.bindCore()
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
func (c *Client) bindCore() error {
	type binding struct {
		iface string
		want  uint32
		dst   *uint32
	}
	for _, b := range []binding{
		{"wl_shm", 1, &c.shmID},
		{"wl_compositor", 4, &c.compositorID},
		{"wl_seat", 1, &c.seatID},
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
	// outputs (any)
	c.mu.Lock()
	var outputs []Global
	for _, g := range c.globals {
		if g.Interface == "wl_output" {
			outputs = append(outputs, g)
		}
	}
	c.mu.Unlock()
	for _, g := range outputs {
		id, err := c.bind(g, 1)
		if err != nil {
			return err
		}
		c.outputIDs = append(c.outputIDs, id)
	}
	// optional protocols
	if g, ok := c.find("zwlr_screencopy_manager_v1"); ok {
		id, err := c.bind(g, 3)
		if err != nil {
			return err
		}
		c.screencopyID = id
		c.screencopyVersion = g.Version
	}
	if g, ok := c.find("ext_image_copy_capture_manager_v1"); ok {
		id, err := c.bind(g, 1)
		if err != nil {
			return err
		}
		c.extCopyID = id
	}
	if g, ok := c.find("zwlr_layer_shell_v1"); ok {
		id, err := c.bind(g, 4)
		if err != nil {
			return err
		}
		c.layerShellID = id
	}
	if c.screencopyID == 0 && c.extCopyID == 0 {
		return fmt.Errorf("wayland: no capture protocol (need wlr-screencopy or ext-image-copy-capture)")
	}
	return nil
}

// HasScreencopy reports wlr-screencopy availability.
func (c *Client) HasScreencopy() bool { return c.screencopyID != 0 }

// HasExtCopy reports ext-image-copy-capture availability.
func (c *Client) HasExtCopy() bool { return c.extCopyID != 0 }

// HasLayerShell reports wlr-layer-shell availability.
func (c *Client) HasLayerShell() bool { return c.layerShellID != 0 }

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
