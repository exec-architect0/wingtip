package wayland

import (
	"bytes"
	"image"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/exec-architect0/wingtip/internal/agent"
)

func TestClientConnectsAndGlobals(t *testing.T) {
	m := startMockCompositor(t)
	c, err := ConnectClient(m.Path())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Close()
	if !c.HasScreencopy() {
		t.Fatal("mock advertises wlr-screencopy; client must see it")
	}
	if !c.HasLayerShell() {
		t.Fatal("mock advertises layer-shell; client must see it")
	}
	if c.HasExtCopy() {
		t.Fatal("mock does NOT advertise ext-copy")
	}
}

func TestScreencopyCaptureEndToEnd(t *testing.T) {
	m := startMockCompositor(t)
	c, err := ConnectClient(m.Path())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Close()

	s := NewScreencopyCapturer(c)
	defer s.Close()

	frame, err := s.Capture(t.Context())
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	if frame.W != 8 || frame.H != 6 {
		t.Fatalf("frame %dx%d want 8x6", frame.W, frame.H)
	}
	// pixels: R=30, G=200-row*10, B=0 — row 0: R=30 G=200
	px0 := imgAt(frame, 0, 0)
	if px0[0] != 30 || px0[1] < 190 || px0[2] != 0 {
		t.Fatalf("pixel (0,0): %v", px0)
	}
	px5 := imgAt(frame, 0, 5)
	if px5[1] != 150 { // 200 - 50
		t.Fatalf("pixel row 5: %v", px5)
	}
	// the request log must show the full protocol dance (mock processes
	// asynchronously; wait for the destroy requests to land first)
	time.Sleep(350 * time.Millisecond)
	log := m.Log()
	want := map[string]bool{
		"wl_shm:0":                     false, // create_pool (fd)
		"zwlr_screencopy_manager_v1:0": false, // capture_output
		"zwlr_screencopy_frame_v1:0":   false, // copy
		"zwlr_screencopy_frame_v1:1":   false, // destroy frame
	}
	for _, e := range log {
		if _, ok := want[e]; ok {
			want[e] = true
		}
	}
	for e, seen := range want {
		if !seen {
			t.Errorf("missing request %q in protocol log", e)
		}
	}
}

func TestLayerShellOverlayShow(t *testing.T) {
	m := startMockCompositor(t)
	c, err := ConnectClient(m.Path())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Close()

	ov, err := NewOverlay(c)
	if err != nil {
		t.Fatalf("overlay: %v", err)
	}
	defer ov.Close()
	if err := ov.Show("hello tooltip", 20, 30); err != nil {
		t.Fatalf("show: %v", err)
	}
	if ov.Bounds().Empty() {
		t.Fatal("bounds must be visible after Show")
	}
	if err := ov.Hide(); err != nil {
		t.Fatalf("hide: %v", err)
	}
	if !ov.Bounds().Empty() {
		t.Fatal("bounds must be empty after Hide")
	}
	time.Sleep(350 * time.Millisecond) // let the mock process the requests
	log := m.Log()
	sawCommit := false
	sawMargin := false
	sawInputRegion := false
	for _, e := range log {
		switch e {
		case "wl_surface:6": // commit (opcode 6: destroy is 0)
			sawCommit = true
		case "zwlr_layer_surface_v1:3": // set_margin
			sawMargin = true
		case "wl_surface:5": // set_input_region (click-through)
			sawInputRegion = true
		}
	}
	if !sawCommit || !sawMargin || !sawInputRegion {
		t.Fatalf("overlay protocol incomplete: commit=%v margin=%v input-region=%v log=%v",
			sawCommit, sawMargin, sawInputRegion, log)
	}
}

func TestCaptureRepeatFrame(t *testing.T) {
	m := startMockCompositor(t)
	c, err := ConnectClient(m.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s := NewScreencopyCapturer(c)
	defer s.Close()
	f1, err := s.Capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	f2, err := s.Capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if f1.W != f2.W || f1.H != f2.H {
		t.Fatalf("frames differ: %dx%d vs %dx%d", f1.W, f1.H, f2.W, f2.H)
	}
	if f2.When.Before(f1.When) {
		t.Fatal("time must advance")
	}
	// fresh pixels every frame: the mock's green channel varies per
	// capture, so identical pixels would mean the compositor's writes
	// landed in the wrong place (or the pool was never refilled)
	p1, p2 := imgAt(f1, 0, 0), imgAt(f2, 0, 0)
	if p1 == p2 {
		t.Fatalf("second frame delivered stale pixels: %v twice", p1)
	}
	// and the first frame must still be the classic gradient
	if p1[0] != 30 || p1[1] < 190 || p1[2] != 0 {
		t.Fatalf("first frame pixel (0,0): %v", p1)
	}
}

// TestWireFormatMatchesLibwayland pins the header layout to the REAL
// wire format (libwayland connection.c: buffer[1] = size<<16 | opcode;
// decode: opcode = p[1] & 0xffff, size = p[1] >> 16). The swapped
// encoding this package once shipped parsed a live compositor's opcode
// as the size and panicked makeslice on the very first event.
func TestWireFormatMatchesLibwayland(t *testing.T) {
	msg, _, err := marshal(1, displayGetRegistry, []any{ObjectRef(2)})
	if err != nil {
		t.Fatal(err)
	}
	// object 1; word = 12<<16 | 1 = 0x000c0001; body = new_id 2
	want := []byte{0x01, 0x00, 0x00, 0x00, 0x01, 0x00, 0x0c, 0x00, 0x02, 0x00, 0x00, 0x00}
	if !bytes.Equal(msg, want) {
		t.Fatalf("get_registry marshal:\n got %x\nwant %x", msg, want)
	}
	msg, _, err = marshal(7, surfaceCommit, []any{"hi"})
	if err != nil {
		t.Fatal(err)
	}
	// string "hi": len 3 ("hi\0"), padded to 4 → size = 8+4+4 = 16;
	// word = 16<<16 | 6 = 0x00100006
	want = []byte{0x07, 0x00, 0x00, 0x00, 0x06, 0x00, 0x10, 0x00,
		0x03, 0x00, 0x00, 0x00, 'h', 'i', 0x00, 0x00}
	if !bytes.Equal(msg, want) {
		t.Fatalf("string marshal:\n got %x\nwant %x", msg, want)
	}

	// fd args take ZERO body bytes (libwayland serialize_closure
	// `continue`s over WL_ARG_FD): create_pool(new_id, fd, size) is
	// [header 8][new_id 4][size 4] with the fd in SCM_RIGHTS only. A
	// 4-byte placeholder here would shift size down against a real
	// compositor and post "invalid size (0)".
	msg, fds, err := marshal(3, shmCreatePool, []any{ObjectRef(5), FD(7), int32(4096)})
	if err != nil {
		t.Fatal(err)
	}
	want = []byte{0x03, 0x00, 0x00, 0x00, 0x00, 0x00, 0x10, 0x00, 0x05, 0x00, 0x00, 0x00, 0x00, 0x10, 0x00, 0x00}
	if !bytes.Equal(msg, want) {
		t.Fatalf("create_pool marshal:\n got %x\nwant %x", msg, want)
	}
	if len(fds) != 1 || fds[0] != 7 {
		t.Fatalf("create_pool fds: got %v want [7]", fds)
	}
}

// TestScreencopyV1Capture drives a version-1 screencopy manager: no
// buffer_done event exists there, so the buffer event alone must allow
// the copy (the version gate in Capture).
func TestScreencopyV1Capture(t *testing.T) {
	m := startMockCompositorV1(t)
	c, err := ConnectClient(m.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s := NewScreencopyCapturer(c)
	defer s.Close()
	f, err := s.Capture(t.Context())
	if err != nil {
		t.Fatalf("v1 capture: %v", err)
	}
	if f.W != 8 || f.H != 6 {
		t.Fatalf("frame %dx%d want 8x6", f.W, f.H)
	}
	px := imgAt(f, 0, 0)
	if px[0] != 30 || px[1] < 190 || px[2] != 0 {
		t.Fatalf("v1 frame pixel: %v", px)
	}
}

// TestExtCopyConstraintsChange pins the live-constraints path: when the
// compositor re-sends buffer_size + done (an output resize), the next
// capture must use the new geometry instead of failing forever with
// stale buffers.
func TestExtCopyConstraintsChange(t *testing.T) {
	m := startMockCompositorExt(t)
	c, err := ConnectClient(m.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	e := NewExtCopyCapturer(c)
	defer e.Close()

	f1, err := e.Capture(t.Context())
	if err != nil {
		t.Fatalf("capture 1: %v", err)
	}
	if f1.W != 8 || f1.H != 6 {
		t.Fatalf("frame 1 %dx%d want 8x6", f1.W, f1.H)
	}

	m.ChangeExtConstraints(16, 12)
	// a sync roundtrip guarantees the client has processed the
	// re-sent buffer_size event before the next capture reads it
	if err := c.roundTrip(); err != nil {
		t.Fatal(err)
	}

	f2, err := e.Capture(t.Context())
	if err != nil {
		t.Fatalf("capture 2 after constraints change: %v", err)
	}
	if f2.W != 16 || f2.H != 12 {
		t.Fatalf("frame 2 %dx%d want 16x12 — live constraints ignored", f2.W, f2.H)
	}
	// fresh pixels must have arrived in the new, larger pool
	px := imgAt(f2, 0, 0)
	if px[0] != 30 || px[1] < 190 {
		t.Fatalf("frame 2 pixel: %v", px)
	}
}

// TestReadEventRejectsCorruptSize feeds a header whose size field is
// below the 8-byte header itself: that is a corrupt stream, and
// ReadEvent must return an error — never make() a negative slice.
func TestReadEventRejectsCorruptSize(t *testing.T) {
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(t.TempDir(), "w"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	done := make(chan *net.UnixConn, 1)
	go func() {
		c, err := l.AcceptUnix()
		if err != nil {
			return
		}
		done <- c
	}()
	conn, err := net.DialUnix("unix", nil, l.Addr().(*net.UnixAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	server := <-done
	// word = 4<<16 | 0: "size 4", opcode 0
	if _, err := server.Write([]byte{0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x04, 0x00}); err != nil {
		t.Fatal(err)
	}
	client := &Conn{sock: conn, objects: map[uint32]*Object{}, dead: make(chan struct{})}
	err = client.ReadEvent()
	if err == nil {
		t.Fatal("corrupt size must be an error, not a panic")
	}
	if !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestReaderBoundsSafety proves event-argument decoding never panics on
// truncated or malformed wire data.
func TestReaderBoundsSafety(t *testing.T) {
	r := &Reader{buf: []byte{}}
	if r.Uint32() != 0 {
		t.Fatal("empty message must decode as 0")
	}
	r = &Reader{buf: []byte{0x02, 0x00, 0x00, 0x00}} // string len 2, no bytes
	if s := r.String(); s != "" {
		t.Fatalf("truncated string must be empty, got %q", s)
	}
	r = &Reader{buf: []byte{0x00, 0x00, 0x00, 0x00}} // string len 0
	if s := r.String(); s != "" {
		t.Fatalf("zero-length string must be empty, got %q", s)
	}
	r = &Reader{buf: []byte{0x03, 0x00, 0x00, 0x00, 'o', 'k', 0x00}}
	if s := r.String(); s != "ok" {
		t.Fatalf("string: got %q want %q", s, "ok")
	}
}

// TestRoundTripUnwedgesOnHangup is the deterministic hangup test: a
// "compositor" that accepts the socket, swallows one request and dies
// must unwind the pending round trip through Dead() — never hang.
func TestRoundTripUnwedgesOnHangup(t *testing.T) {
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(t.TempDir(), "w"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, err := l.AcceptUnix()
		if err != nil {
			return
		}
		buf := make([]byte, 64)
		_, _ = c.Read(buf) // swallow the sync request…
		_ = c.Close()      // …then die without answering
	}()
	conn, err := Connect(l.Addr().(*net.UnixAddr).Name)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{conn: conn}
	go func() { _ = conn.RunLoop() }()
	defer conn.Close()

	errCh := make(chan error, 1)
	go func() { errCh <- c.roundTrip() }()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("roundtrip against a dead compositor must fail, not return nil")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("roundtrip never returned after the compositor died — Dead() plumbing broken")
	}
}

// TestExtCopyCaptureEndToEnd drives the stable ext-image-copy-capture
// protocol against a mock that only serves it (no wlr-screencopy): the
// client must create the session, create a frame, attach + damage +
// capture on the FRAME object, receive pixels, destroy the frame and
// the buffer, and tear the session down on Close.
func TestExtCopyCaptureEndToEnd(t *testing.T) {
	m := startMockCompositorExt(t)
	c, err := ConnectClient(m.Path())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Close()
	if !c.HasExtCopy() || c.HasScreencopy() {
		t.Fatal("ext mock must advertise exactly ext-image-copy-capture")
	}

	e := NewExtCopyCapturer(c)
	frame, err := e.Capture(t.Context())
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	if frame.W != 8 || frame.H != 6 {
		t.Fatalf("frame %dx%d want 8x6", frame.W, frame.H)
	}
	px0 := imgAt(frame, 0, 0)
	if px0[0] != 30 || px0[1] < 190 || px0[2] != 0 {
		t.Fatalf("pixel (0,0): %v", px0)
	}

	e.Close()
	time.Sleep(350 * time.Millisecond)
	want := map[string]bool{
		"ext_image_copy_capture_manager_v1:0": false, // create_session
		"ext_image_copy_capture_session_v1:0": false, // create_frame
		"ext_image_copy_capture_frame_v1:1":   false, // attach_buffer
		"ext_image_copy_capture_frame_v1:2":   false, // damage_buffer
		"ext_image_copy_capture_frame_v1:3":   false, // capture
		"ext_image_copy_capture_frame_v1:0":   false, // destroy frame
		"wl_buffer:0":                         false, // buffer destroy (pool release)
		"ext_image_copy_capture_session_v1:1": false, // destroy session (Close)
	}
	for _, entry := range m.Log() {
		if _, ok := want[entry]; ok {
			want[entry] = true
		}
	}
	for entry, seen := range want {
		if !seen {
			t.Errorf("missing request %q in protocol log", entry)
		}
	}
}

// TestOutputSize proves the compositor's mode + scale events yield the
// logical screen size (3840x2160 at 2x → 1920x1080) without any capture
// session, which is what the uinput fallback seeds the tooltip tracker
// with.
func TestOutputSize(t *testing.T) {
	m := startMockCompositor(t)
	c, err := ConnectClient(m.Path())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Close()
	w, h, ok := c.OutputSize()
	if !ok {
		t.Fatal("OutputSize must be known after connect")
	}
	if w != 1920 || h != 1080 {
		t.Fatalf("OutputSize = %dx%d, want 1920x1080", w, h)
	}
}

// TestRunLoopStopsOnCompositorHangup pins the EOF fix: when the
// compositor drops the connection, RunLoop must return (nil) instead of
// busy-spinning on read-EOF forever.
func TestRunLoopStopsOnCompositorHangup(t *testing.T) {
	m := startMockCompositor(t)
	conn, err := Connect(m.Path())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	// the mock must have accepted (and remember) the connection before
	// Drop can hang up on it
	for i := 0; i < 200; i++ {
		m.mu.Lock()
		n := len(m.conns)
		m.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	done := make(chan error, 1)
	go func() { done <- conn.RunLoop() }()
	m.Drop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunLoop returned %v, want nil after compositor hangup", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunLoop never returned after the compositor hung up (busy-spin on EOF)")
	}
	conn.Close()
}

// TestScreencopyReleasesBuffer verifies the wl_buffer destroy follows
// every screencopy frame, so pool resizes are not pinned compositor-side.
func TestScreencopyReleasesBuffer(t *testing.T) {
	m := startMockCompositor(t)
	c, err := ConnectClient(m.Path())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Close()
	s := NewScreencopyCapturer(c)
	defer s.Close()
	if _, err := s.Capture(t.Context()); err != nil {
		t.Fatalf("capture: %v", err)
	}
	time.Sleep(350 * time.Millisecond)
	for _, entry := range m.Log() {
		if entry == "wl_buffer:0" {
			return
		}
	}
	t.Fatalf("no wl_buffer destroy in protocol log: %v", m.Log())
}

func imgAt(f *agent.Frame, x, y int) [4]byte {
	img := f.Image.(*image.RGBA)
	i := y*img.Stride + x*4
	return [4]byte{img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3]}
}
