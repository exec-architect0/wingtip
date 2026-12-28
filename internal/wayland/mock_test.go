package wayland

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type mockGlobal struct {
	name  uint32
	iface string
	ver   uint32
}

// mockCompositor is a minimal protocol-faithful Wayland compositor used
// to verify wingtip's client end-to-end: registry globals, binding,
// wl_shm pools (fd via SCM_RIGHTS), buffer creation, and the complete
// wlr-screencopy frame flow (buffer event → copy → ready, pixels
// delivered through shared memory). The ext-copy variant additionally
// serves ext-image-copy-capture (create_session → create_frame →
// attach/damage/capture → ready).
type mockCompositor struct {
	sockPath string
	listener *net.UnixListener
	globals  []mockGlobal

	mu      sync.Mutex
	binds   map[uint32]string // client object id -> interface
	log     []string          // "iface:opcode" of every request
	poolFDs []int             // fds received via create_pool
	conns   []*net.UnixConn   // live client connections (for Drop)
	closed  bool
}

var defaultMockGlobals = []mockGlobal{
	{1, "wl_shm", 1},
	{2, "wl_compositor", 4},
	{3, "wl_seat", 7},
	{4, "wl_output", 3},
	{5, "zwlr_screencopy_manager_v1", 3},
	{6, "zwlr_layer_shell_v1", 4},
}

var extCopyMockGlobals = []mockGlobal{
	{1, "wl_shm", 1},
	{2, "wl_compositor", 4},
	{3, "wl_seat", 7},
	{4, "wl_output", 3},
	{7, "ext_image_copy_capture_manager_v1", 1},
}

func startMockCompositor(t *testing.T) *mockCompositor {
	return startMockCompositorGlobals(t, defaultMockGlobals)
}

// startMockCompositorExt serves ext-image-copy-capture instead of
// wlr-screencopy (a compositor that only has the stable capture
// protocol, e.g. KDE Plasma 6.2+).
func startMockCompositorExt(t *testing.T) *mockCompositor {
	return startMockCompositorGlobals(t, extCopyMockGlobals)
}

func startMockCompositorGlobals(t *testing.T, globals []mockGlobal) *mockCompositor {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "wayland-0")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	m := &mockCompositor{sockPath: path, listener: l, binds: map[uint32]string{}, globals: globals}
	t.Cleanup(func() {
		m.mu.Lock()
		m.closed = true
		m.mu.Unlock()
		l.Close()
	})
	go m.accept()
	return m
}

// Path returns the compositor socket path.
func (m *mockCompositor) Path() string { return m.sockPath }

func (m *mockCompositor) accept() {
	for {
		c, err := m.listener.AcceptUnix()
		if err != nil {
			return
		}
		m.mu.Lock()
		m.conns = append(m.conns, c)
		m.mu.Unlock()
		go m.serveConn(c)
	}
}

// Drop hangs up on every client connection the way a crashed or
// restarted compositor would.
func (m *mockCompositor) Drop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.conns {
		_ = c.Close()
	}
	m.conns = nil
}

func (m *mockCompositor) record(iface string, opcode uint16) {
	m.mu.Lock()
	m.log = append(m.log, fmt.Sprintf("%s:%d", iface, opcode))
	m.mu.Unlock()
}

func (m *mockCompositor) Log() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.log...)
}

func (m *mockCompositor) serveConn(c *net.UnixConn) {
	defer c.Close()
	var pending []byte
	var fds []int
	for {
		// parse complete messages
		for len(pending) >= 8 {
			obj := binary.LittleEndian.Uint32(pending[0:4])
			v := binary.LittleEndian.Uint32(pending[4:8])
			opcode := uint16(v >> 16)
			size := int(v & 0xffff)
			if len(pending) < size {
				break
			}
			msg := pending[:size]
			pending = pending[size:]
			usedFDs := m.handle(c, obj, opcode, msg[8:], fds)
			if usedFDs > len(fds) {
				usedFDs = len(fds)
			}
			fds = fds[usedFDs:]
		}
		buf := make([]byte, 4096)
		oob := make([]byte, 256)
		c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, oobn, _, _, err := c.ReadMsgUnix(buf, oob)
		c.SetReadDeadline(time.Time{})
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				m.mu.Lock()
				closed := m.closed
				m.mu.Unlock()
				if closed {
					return
				}
				continue
			}
			return
		}
		pending = append(pending, buf[:n]...)
		if oobn > 0 {
			fds = append(fds, parseSCMRights(oob[:oobn])...)
		}
	}
}

// parseSCMRights walks cmsg entries: cmsghdr{len u64, level i32, type i32}.
func parseSCMRights(oob []byte) []int {
	var out []int
	for len(oob) >= 16 {
		length := int(binary.LittleEndian.Uint64(oob[0:8]))
		level := int(int32(binary.LittleEndian.Uint32(oob[8:12])))
		typ := int(int32(binary.LittleEndian.Uint32(oob[12:16])))
		if length < 16 || length > len(oob) {
			break
		}
		if level == 1 && typ == 1 { // SOL_SOCKET / SCM_RIGHTS
			for off := 16; off+4 <= length; off += 4 {
				out = append(out, int(int32(binary.LittleEndian.Uint32(oob[off:off+4]))))
			}
		}
		oob = oob[length:]
	}
	return out
}

func (m *mockCompositor) iface(obj uint32) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.binds[obj]
}

// handle serves one request; returns the number of fds consumed.
func (m *mockCompositor) handle(c *net.UnixConn, obj uint32, opcode uint16, body []byte, fds []int) int {
	r := &Reader{buf: body}
	switch obj {
	case 1: // wl_display
		switch opcode {
		case displayGetRegistry:
			regID := r.Uint32()
			m.mu.Lock()
			m.binds[regID] = "wl_registry"
			m.mu.Unlock()
			m.sendGlobals(c, regID)
			return 0
		case displaySync:
			cbID := r.Uint32()
			m.sendEvent(c, cbID, callbackDone, []uint32{0})
			return 0
		}
	}
	iface := m.iface(obj)
	if iface == "" {
		// frame objects are tracked separately (they are client ids)
		if name, ok := m.frameIface(obj); ok {
			iface = name
		} else {
			return 0
		}
	}
	switch iface {
	case "wl_registry":
		if opcode == registryBind {
			_ = r.Uint32() // name
			name := r.String()
			_ = r.Uint32() // version
			id := r.Uint32()
			m.mu.Lock()
			m.binds[id] = name
			m.mu.Unlock()
			switch name {
			case "wl_shm":
				m.sendEvent(c, id, shmEvFormat, []uint32{shmFormatARGB8888})
				m.sendEvent(c, id, shmEvFormat, []uint32{shmFormatXRGB8888})
			case "wl_output":
				// a real compositor announces its current
				// mode and scale right after the bind
				m.sendEvent(c, id, outputEvMode, []uint32{modeFlagCurrent, 3840, 2160, 60000})
				m.sendEvent(c, id, outputEvScale, []uint32{2})
			}
			return 0
		}
	case "wl_shm":
		if opcode == shmCreatePool {
			poolID := r.Uint32()
			_ = r.Int32() // fd placeholder
			_ = r.Int32() // size
			m.mu.Lock()
			m.binds[poolID] = "wl_shm_pool"
			if len(fds) > 0 {
				m.poolFDs = append(m.poolFDs, fds[0])
			}
			m.mu.Unlock()
			m.record("wl_shm", shmCreatePool)
			return 1 // create_pool consumes one fd
		}
	case "wl_shm_pool":
		m.record(iface, opcode)
		if opcode == poolCreateBuffer {
			bufID := r.Uint32()
			m.mu.Lock()
			m.binds[bufID] = "wl_buffer"
			m.mu.Unlock()
			return 0
		}
		if opcode == poolDestroy {
			return 0
		}
	case "zwlr_screencopy_manager_v1":
		m.record(iface, opcode)
		if opcode == screencopyCaptureOutput {
			frameID := r.Uint32()
			m.mu.Lock()
			m.binds[frameID] = "zwlr_screencopy_frame_v1"
			m.mu.Unlock()
			m.serveScreencopyFrame(c, frameID)
			return 0
		}
	case "ext_image_copy_capture_manager_v1":
		m.record(iface, opcode)
		if opcode == extCopyCreateSession {
			sessID := r.Uint32()
			_ = r.Uint32() // source (the bound wl_seat)
			_ = r.Uint32() // options
			m.mu.Lock()
			m.binds[sessID] = "ext_image_copy_capture_session_v1"
			m.mu.Unlock()
			// session constraints: 8x6 XRGB8888, then done
			m.sendEvent(c, sessID, sessEvBufferSize, []uint32{8, 6})
			m.sendEvent(c, sessID, sessEvShmFormat, []uint32{shmFormatXRGB8888})
			m.sendEvent(c, sessID, sessEvDone, nil)
			return 0
		}
	case "ext_image_copy_capture_session_v1":
		m.record(iface, opcode)
		if opcode == sessCreateFrame {
			frameID := r.Uint32()
			m.mu.Lock()
			m.binds[frameID] = "ext_image_copy_capture_frame_v1"
			m.mu.Unlock()
			return 0
		}
		if opcode == sessDestroy {
			m.mu.Lock()
			delete(m.binds, obj)
			m.mu.Unlock()
			return 0
		}
	case "ext_image_copy_capture_frame_v1":
		m.record(iface, opcode)
		switch opcode {
		case frmDestroy:
			m.mu.Lock()
			delete(m.binds, obj)
			m.mu.Unlock()
		case frmCapture:
			m.serveExtCopyFrame(c, obj)
		}
		return 0
	case "zwlr_screencopy_frame_v1":
		m.record(iface, opcode)
		if opcode == frameCopy {
			m.serveCopyDone(c, obj)
			return 0
		}
	case "wl_buffer":
		// destroy (opcode 0) — recorded so tests can prove the
		// buffer is released after each frame
		m.record(iface, opcode)
		if opcode == bufferDestroy {
			m.mu.Lock()
			delete(m.binds, obj)
			m.mu.Unlock()
			return 0
		}
	case "wl_compositor":
		m.record(iface, opcode)
		if opcode == compositorCreateSurface {
			id := r.Uint32()
			m.mu.Lock()
			m.binds[id] = "wl_surface"
			m.mu.Unlock()
			return 0
		}
		if opcode == compositorCreateRegion {
			id := r.Uint32()
			m.mu.Lock()
			m.binds[id] = "wl_region"
			m.mu.Unlock()
			return 0
		}
	case "zwlr_layer_shell_v1":
		m.record(iface, opcode)
		if opcode == layerShellGetLayerSurface {
			layerID := r.Uint32()
			m.mu.Lock()
			m.binds[layerID] = "zwlr_layer_surface_v1"
			m.mu.Unlock()
			// configure: serial=1, w=0,h=0 (client-driven size)
			m.sendEvent(c, layerID, layerSurfaceEvConfigure, []uint32{1, 0, 0})
			return 0
		}
	default:
		m.record(iface, opcode)
	}
	return 0
}

func (m *mockCompositor) frameIface(obj uint32) (string, bool) {
	return "", false
}

func (m *mockCompositor) serveScreencopyFrame(c *net.UnixConn, frameID uint32) {
	const w, h = 8, 6
	stride := 4 * w
	m.sendEvent(c, frameID, frameEvBuffer, []uint32{shmFormatXRGB8888, w, h, uint32(stride)})
	m.sendEvent(c, frameID, frameEvBufferDone, nil)
}

// serveExtCopyFrame delivers the captured pixels through the pool the
// client attached, then reports the frame ready (the stable capture
// protocol's frame flow: pixels → transform → ready).
func (m *mockCompositor) serveExtCopyFrame(c *net.UnixConn, frameID uint32) {
	const w, h = 8, 6
	stride := 4 * w
	go func() {
		time.Sleep(40 * time.Millisecond)
		m.mu.Lock()
		var poolFD int
		if len(m.poolFDs) > 0 {
			poolFD = m.poolFDs[len(m.poolFDs)-1]
		}
		m.mu.Unlock()
		if poolFD >= 0 {
			buf := make([]byte, stride*h)
			for row := 0; row < h; row++ {
				for x := 0; x < w; x++ {
					buf[row*stride+x*4+0] = 0                  // B
					buf[row*stride+x*4+1] = byte(200 - row*10) // G
					buf[row*stride+x*4+2] = 30                 // R
					buf[row*stride+x*4+3] = 90                 // X unused
				}
			}
			f := os.NewFile(uintptr(poolFD), "pool")
			_, _ = f.Write(buf)
			_ = f.Close()
		}
		m.sendEvent(c, frameID, frmEvTransform, []uint32{0})
		m.sendEvent(c, frameID, frmEvReady, nil)
	}()
}

func (m *mockCompositor) serveCopyDone(c *net.UnixConn, frameID uint32) {
	const w, h = 8, 6
	stride := 4 * w
	go func() {
		time.Sleep(40 * time.Millisecond)
		m.mu.Lock()
		var poolFD int
		if len(m.poolFDs) > 0 {
			poolFD = m.poolFDs[len(m.poolFDs)-1]
		}
		m.mu.Unlock()
		if poolFD >= 0 {
			// XRGB8888 little-endian: bytes B,G,R,X
			buf := make([]byte, stride*h)
			for row := 0; row < h; row++ {
				for x := 0; x < w; x++ {
					buf[row*stride+x*4+0] = 0                  // B
					buf[row*stride+x*4+1] = byte(200 - row*10) // G
					buf[row*stride+x*4+2] = 30                 // R
					buf[row*stride+x*4+3] = 90                 // X unused
				}
			}
			f := os.NewFile(uintptr(poolFD), "pool")
			_, _ = f.Write(buf)
			_ = f.Close()
		}
		m.sendEvent(c, frameID, frameEvFlags, []uint32{0})
		m.sendEvent(c, frameID, frameEvReady, []uint32{0, 1, 0})
	}()
}

func (m *mockCompositor) sendGlobals(c net.Conn, regID uint32) {
	for _, gg := range m.globals {
		var body bytes.Buffer
		binary.Write(&body, binary.LittleEndian, gg.name)
		bn := append([]byte(gg.iface), 0)
		binary.Write(&body, binary.LittleEndian, uint32(len(bn)))
		body.Write(bn)
		for i := len(bn); i%4 != 0; i++ {
			body.WriteByte(0)
		}
		binary.Write(&body, binary.LittleEndian, gg.ver)
		hdr := make([]byte, 8)
		binary.LittleEndian.PutUint32(hdr[0:4], regID)
		size := uint32(8 + body.Len())
		binary.LittleEndian.PutUint32(hdr[4:8], uint32(registryGlobal)<<16|size)
		_, _ = c.Write(append(hdr, body.Bytes()...))
	}
}

func (m *mockCompositor) sendEvent(c net.Conn, obj uint32, opcode uint16, args []uint32) {
	var body bytes.Buffer
	for _, a := range args {
		binary.Write(&body, binary.LittleEndian, a)
	}
	hdr := make([]byte, 8)
	binary.LittleEndian.PutUint32(hdr[0:4], obj)
	size := uint32(8 + body.Len())
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(opcode)<<16|size)
	_, _ = c.Write(append(hdr, body.Bytes()...))
}
