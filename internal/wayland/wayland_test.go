package wayland

import (
	"image"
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
		case "wl_surface:5": // commit
			sawCommit = true
		case "zwlr_layer_surface_v1:3": // set_margin
			sawMargin = true
		case "wl_surface:4": // set_input_region (click-through)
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
