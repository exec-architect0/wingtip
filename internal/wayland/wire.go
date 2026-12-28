// Package wayland is a minimal pure-Go Wayland client (no cgo, no
// libwayland) implementing exactly what wingtip needs: wl_shm buffers,
// wl_compositor/regions, wlr-screencopy and ext-image-copy-capture
// (screen capture), and wlr-layer-shell (click-through tooltip overlay).
//
// Wire format: every message is [object-id u32][size:opcode u32][args];
// size includes the 8-byte header; opcode is the high 16 bits. File
// descriptors travel as SCM_RIGHTS ancillary data.
package wayland

import (
	"bytes"
	"encoding/binary"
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

	nextID uint32
	closed chan struct{}
}

// Reader decodes event arguments.
type Reader struct {
	buf []byte
	off int
}

// Uint32 reads a u32 argument.
func (r *Reader) Uint32() uint32 {
	v := binary.LittleEndian.Uint32(r.buf[r.off : r.off+4])
	r.off += 4
	return v
}

// Int32 reads an i32 argument.
func (r *Reader) Int32() int32 { return int32(r.Uint32()) }

// String reads a string argument.
func (r *Reader) String() string {
	n := int(r.Uint32()) // includes NUL
	b := r.buf[r.off : r.off+n-1]
	r.off += n
	r.off = (r.off + 3) &^ 3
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
		closed:  make(chan struct{}),
	}
	c.Register(1, "wl_display", c.onDisplayEvent)
	return c, nil
}

// Close shuts the connection.
func (c *Conn) Close() {
	select {
	case <-c.closed:
		return
	default:
	}
	close(c.closed)
	_ = c.sock.Close()
}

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
	_, err = c.sock.Write(msg)
	return err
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
	_, _, err = c.sock.WriteMsgUnix(msg, oob, nil)
	return err
}

func marshal(obj uint32, opcode uint16, args []any) (msg []byte, fds []int, err error) {
	var body bytes.Buffer
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("wayland: %v", p)
		}
	}()
	for _, a := range args {
		switch v := a.(type) {
		case uint32:
			binary.Write(&body, binary.LittleEndian, v)
		case int32:
			binary.Write(&body, binary.LittleEndian, v)
		case int:
			binary.Write(&body, binary.LittleEndian, int32(v))
		case string:
			b := append([]byte(v), 0)
			binary.Write(&body, binary.LittleEndian, uint32(len(b)))
			body.Write(b)
			for i := len(b); i%4 != 0; i++ {
				body.WriteByte(0)
			}
		case ObjectRef:
			binary.Write(&body, binary.LittleEndian, uint32(v))
		case FD:
			fds = append(fds, int(v))
			binary.Write(&body, binary.LittleEndian, uint32(0))
		default:
			panic(fmt.Sprintf("bad arg type %T", a))
		}
	}
	hdr := make([]byte, 8)
	binary.LittleEndian.PutUint32(hdr[0:4], obj)
	size := uint32(8 + body.Len())
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(opcode)<<16|size)
	return append(hdr, body.Bytes()...), fds, nil
}

// onDisplayEvent handles wl_display events.
func (c *Conn) onDisplayEvent(opcode uint16, r *Reader, fds []*os.File) {
	if opcode == 0 { // delete_id
		c.Unregister(r.Uint32())
	}
}

// ReadEvent reads and dispatches one event (blocking; Close unblocks).
// io.EOF is returned to the caller when the compositor closes the
// socket — mapping it to nil would make RunLoop spin at full CPU.
func (c *Conn) ReadEvent() error {
	hdr := make([]byte, 8)
	if _, err := io.ReadFull(c.sock, hdr); err != nil {
		if err == io.EOF {
			return io.EOF
		}
		return err
	}
	objID := binary.LittleEndian.Uint32(hdr[0:4])
	v := binary.LittleEndian.Uint32(hdr[4:8])
	opcode := uint16(v >> 16)
	size := int(v & 0xffff)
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

// RunLoop reads events until closed. Deadlines are never used mid-frame
// (a timeout between header and body would corrupt the stream); Close()
// closes the socket, which unblocks the reader. A compositor disconnect
// (io.EOF) ends the loop cleanly instead of busy-spinning on it.
func (c *Conn) RunLoop() error {
	for {
		if isClosed(c) {
			return nil
		}
		if err := c.ReadEvent(); err != nil {
			if isClosed(c) || err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func isClosed(c *Conn) bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}
