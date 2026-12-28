// Package wayland is a minimal pure-Go Wayland client (no cgo, no
// libwayland) implementing exactly what wingtip needs: wl_shm buffers,
// wl_compositor/regions, wlr-screencopy and ext-image-copy-capture
// (screen capture), and wlr-layer-shell (click-through tooltip overlay).
//
// Wire format: every message is [object-id u32][size:opcode u32][args].
// The second header word packs the message size — including the 8-byte
// header itself — in the HIGH 16 bits and the opcode in the LOW 16
// bits: libwayland writes buffer[1] = size<<16 | opcode (connection.c)
// and decodes opcode = p[1] & 0xffff, size = p[1] >> 16. File
// descriptors travel as SCM_RIGHTS ancillary data.
package wayland

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// Display resolves the compositor socket path from the environment.
func Display() (string, error) {
	wd := os.Getenv("WAYLAND_DISPLAY")
	if wd == "" {
		return "", fmt.Errorf("wayland: WAYLAND_DISPLAY not set")
	}
	if filepath.IsAbs(wd) {
		return wd, nil
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		return "", fmt.Errorf("wayland: XDG_RUNTIME_DIR not set")
	}
	return filepath.Join(runtimeDir, wd), nil
}

// ObjectHandler decodes one event for its object.
type ObjectHandler func(opcode uint16, r *Reader, fds []*os.File)

// Object is a server-visible object with a handler.
type Object struct {
	ID        uint32
	Interface string
	handler   ObjectHandler
}

// Conn is the wire-level connection.
type Conn struct {
	sock    *net.UnixConn
	writeMu sync.Mutex

	objectsMu sync.Mutex
	objects   map[uint32]*Object

	nextID    uint32
	closeOnce sync.Once
	dead      chan struct{} // closed exactly once when the socket is gone

	errMu   sync.Mutex
	lastErr error // terminal error: read failure or wl_display.error
}

// Reader decodes event arguments. Every accessor is bounds-checked:
// wire data comes from a compositor the code has never met, and a
// truncated or malformed message must decode as zero values, never
// panic the process (the same class of crash as the makeslice panic a
// negative size once produced).
type Reader struct {
	buf []byte
	off int
}

func (r *Reader) avail() int { return len(r.buf) - r.off }

// Uint32 reads a u32 argument (0 if the message ended early).
func (r *Reader) Uint32() uint32 {
	if r.avail() < 4 {
		r.off = len(r.buf)
		return 0
	}
	v := binary.LittleEndian.Uint32(r.buf[r.off : r.off+4])
	r.off += 4
	return v
}

// Int32 reads an i32 argument.
func (r *Reader) Int32() int32 { return int32(r.Uint32()) }

// String reads a string argument (u32 length including NUL, bytes,
// terminator, padding to 4). Malformed lengths yield "".
func (r *Reader) String() string {
	n := int(r.Uint32()) // includes NUL
	if n < 1 || r.avail() < n-1 {
		r.off = len(r.buf)
		return ""
	}
	b := r.buf[r.off : r.off+n-1]
	r.off += n
	r.off = (r.off + 3) &^ 3
	if r.off > len(r.buf) {
		r.off = len(r.buf)
	}
	return string(b)
}

// Fixed reads a fixed-point argument.
func (r *Reader) Fixed() float64 { return float64(int32(r.Uint32())) / 256.0 }

// NewID allocates a client object id.
func (c *Conn) NewID() uint32 {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.nextID == 0 {
		c.nextID = 2 // 0 = null, 1 = wl_display
	}
	id := c.nextID
	c.nextID++
	return id
}

// Register associates a handler with an object id.
func (c *Conn) Register(id uint32, iface string, h ObjectHandler) {
	c.objectsMu.Lock()
	defer c.objectsMu.Unlock()
	c.objects[id] = &Object{ID: id, Interface: iface, handler: h}
}

// Lookup returns the registered object.
func (c *Conn) Lookup(id uint32) *Object {
	c.objectsMu.Lock()
	defer c.objectsMu.Unlock()
	return c.objects[id]
}

// Unregister removes an object.
func (c *Conn) Unregister(id uint32) {
	c.objectsMu.Lock()
	defer c.objectsMu.Unlock()
	delete(c.objects, id)
}

// Connect opens the compositor socket.
func Connect(path string) (*Conn, error) {
	if path == "" {
		var err error
		path, err = Display()
		if err != nil {
			return nil, err
		}
	}
	sock, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("wayland: connect: %w", err)
	}
	c := &Conn{
		sock:    sock,
		objects: map[uint32]*Object{},
		dead:    make(chan struct{}),
	}
	c.Register(1, "wl_display", c.onDisplayEvent)
	return c, nil
}

// Close shuts the connection. It is idempotent and safe for concurrent
// use; the same one-shot also fires when the compositor hangs up, so
// waiters blocked on Dead() never hang.
func (c *Conn) Close() {
	c.closeOnce.Do(func() {
		close(c.dead)
		_ = c.sock.Close()
	})
}

// Dead returns a channel that is closed exactly once when the
// connection is gone — Close was called, the compositor hung up, or the
// socket errored. Round trips and captures select on it so a compositor
// that dies mid-flight unwedges them instead of blocking forever.
func (c *Conn) Dead() <-chan struct{} { return c.dead }

// LastError returns the terminal error if the connection died
// abnormally (read failure or a wl_display.error event); nil otherwise.
func (c *Conn) LastError() error {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	return c.lastErr
}

func (c *Conn) setError(err error) {
	if err == nil {
		return
	}
	c.errMu.Lock()
	if c.lastErr == nil {
		c.lastErr = err
	}
	c.errMu.Unlock()
}

// ErrCompositorGone is returned by waits that ended because the
// compositor connection disappeared without reporting an error.
var ErrCompositorGone = errors.New("compositor connection lost")

// ObjectRef wraps an object id argument.
type ObjectRef uint32

// FD wraps a file descriptor argument.
type FD int

// Request sends a request without descriptors. Args: uint32, int32, int,
// string, ObjectRef, FD (FDs require RequestFD).
func (c *Conn) Request(obj uint32, opcode uint16, args ...any) error {
	msg, _, err := marshal(obj, opcode, args)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	// a partial write would corrupt the stream — libwayland queues and
	// retries; so does writeAll
	return writeAll(c.sock, msg)
}

// writeAll writes every byte or fails.
func writeAll(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

// RequestFD sends a request carrying file descriptors (SCM_RIGHTS).
func (c *Conn) RequestFD(obj uint32, opcode uint16, args ...any) error {
	msg, fds, err := marshal(obj, opcode, args)
	if err != nil {
		return err
	}
	var oob []byte
	if len(fds) > 0 {
		oob = syscall.UnixRights(fds...)
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	for len(msg) > 0 {
		n, oobn, err := c.sock.WriteMsgUnix(msg, oob, nil)
		if err != nil {
			return err
		}
		msg = msg[n:]
		if oobn > 0 {
			oob = nil // descriptors are sent with the first byte
		}
	}
	return nil
}

func marshal(obj uint32, opcode uint16, args []any) (msg []byte, fds []int, err error) {
	var body []byte
	for _, a := range args {
		switch v := a.(type) {
		case uint32:
			body = binary.LittleEndian.AppendUint32(body, v)
		case int32:
			body = binary.LittleEndian.AppendUint32(body, uint32(v))
		case int:
			body = binary.LittleEndian.AppendUint32(body, uint32(int32(v)))
		case string:
			b := append([]byte(v), 0)
			body = binary.LittleEndian.AppendUint32(body, uint32(len(b)))
			body = append(body, b...)
			for len(body)%4 != 0 {
				body = append(body, 0)
			}
		case ObjectRef:
			body = binary.LittleEndian.AppendUint32(body, uint32(v))
		case FD:
			// fds travel ONLY as SCM_RIGHTS, in signature order:
			// libwayland's serialize_closure skips fd args with
			// `continue` — they occupy zero bytes in the body. A
			// placeholder here would shift every later argument
			// against a real compositor (wl_shm.create_pool would
			// read size=0 from it and post a protocol error).
			fds = append(fds, int(v))
		default:
			return nil, nil, fmt.Errorf("wayland: bad arg type %T", a)
		}
	}
	// size counts the 8-byte header and must fit the high 16 bits
	if len(body) > 0xffff-8 {
		return nil, nil, fmt.Errorf("wayland: request too large (%d bytes)", len(body)+8)
	}
	msg = binary.LittleEndian.AppendUint32(msg, obj)
	msg = binary.LittleEndian.AppendUint32(msg, uint32(8+len(body))<<16|uint32(opcode))
	return append(msg, body...), fds, nil
}

// onDisplayEvent handles wl_display events: error (opcode 0) records
// why the compositor is about to hang up; delete_id (opcode 1) frees
// the client-side object the compositor destroyed server-side.
func (c *Conn) onDisplayEvent(opcode uint16, r *Reader, _ []*os.File) {
	switch opcode {
	case displayEvError:
		obj := r.Uint32()
		code := r.Uint32()
		msg := r.String()
		c.setError(fmt.Errorf("compositor error on object %d (code %d): %s", obj, code, msg))
		// the compositor hangs up after posting an error; close our
		// side too so waiters see Dead() immediately
		c.Close()
	case displayEvDeleteID:
		c.Unregister(r.Uint32())
	}
}

// ReadEvent reads and dispatches one event (blocking; Close unblocks).
func (c *Conn) ReadEvent() error {
	hdr := make([]byte, 8)
	if _, err := io.ReadFull(c.sock, hdr); err != nil {
		return err // io.EOF when the compositor hangs up
	}
	objID := binary.LittleEndian.Uint32(hdr[0:4])
	v := binary.LittleEndian.Uint32(hdr[4:8])
	opcode := uint16(v & 0xffff)
	size := int(v >> 16)
	// size counts the 8-byte header and is always a multiple of 4 ≥ 8;
	// anything else means the stream is corrupt. Once, the swapped
	// decode read a real opcode as the size and crashed makeslice here.
	if size < 8 || size%4 != 0 {
		// sizes are always header-aligned multiples of 4; anything
		// else means the stream is corrupt NOW, not a few messages later
		return fmt.Errorf("wayland: corrupt message header: size %d, object %d, opcode %d", size, objID, opcode)
	}
	body := make([]byte, size-8)
	if size > 8 {
		if _, err := io.ReadFull(c.sock, body); err != nil {
			return err
		}
	}
	obj := c.Lookup(objID)
	if obj == nil {
		return nil // unknown object: ignore (e.g. wl_shm formats)
	}
	if obj.handler != nil {
		obj.handler(opcode, &Reader{buf: body}, nil)
	}
	return nil
}

// RunLoop reads events until the connection dies or Close is called.
// Deadlines are never used mid-frame (a timeout between header and body
// would corrupt the stream); Close closes the socket, which unblocks
// the reader. Any exit path — io.EOF, read error, Close — marks the
// connection dead exactly once, so waiters blocked on a round trip or a
// capture wake up instead of hanging on a compositor that is gone.
func (c *Conn) RunLoop() error {
	defer c.Close()
	for {
		if isClosed(c) {
			return nil
		}
		if err := c.ReadEvent(); err != nil {
			if isClosed(c) || err == io.EOF {
				return nil
			}
			c.setError(err)
			return err
		}
	}
}

func isClosed(c *Conn) bool {
	select {
	case <-c.dead:
		return true
	default:
		return false
	}
}
