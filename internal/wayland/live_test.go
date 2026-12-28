package wayland

import (
	"os"
	"testing"
	"time"
)

// TestLiveCompositor connects to a REAL Wayland compositor (whatever
// WAYLAND_DISPLAY points at) and verifies the core protocol path end to
// end: registry globals parsed from real wire bytes, core objects bound,
// wl_output mode/scale events decoded, and clean teardown. Opt-in so CI
// can run it against a headless compositor:
//
//	WINGTIP_TEST_LIVE_WAYLAND=1 WAYLAND_DISPLAY=wayland-test go test ./internal/wayland/
//
// This is the test that would have caught the swapped opcode/size
// header decode: against a real compositor the old code panicked in
// makeslice on the very first event.
func TestLiveCompositor(t *testing.T) {
	if os.Getenv("WINGTIP_TEST_LIVE_WAYLAND") == "" {
		t.Skip("set WINGTIP_TEST_LIVE_WAYLAND=1 with a live WAYLAND_DISPLAY to run")
	}
	c, err := ConnectClient("")
	if err != nil {
		t.Fatalf("connect to live compositor: %v", err)
	}
	defer c.Close()

	// core globals must exist on any compositor (wl_seat is NOT
	// required: wingtip injects input through the portal or uinput,
	// and compositors like weston-headless have no seat at all)
	for _, iface := range []string{"wl_shm", "wl_compositor"} {
		if !c.HasInterface(iface) {
			t.Errorf("live compositor does not advertise %s", iface)
		}
	}
	// at least one output with a real mode
	w, h, ok := c.OutputSize()
	if !ok {
		t.Errorf("no wl_output mode event decoded from the live compositor")
	} else if w <= 0 || h <= 0 {
		t.Errorf("impossible output size %dx%d", w, h)
	}
	t.Logf("live output: %dx%d, screencopy=%v ext-copy=%v layer-shell=%v",
		w, h, c.HasScreencopy(), c.HasExtCopy(), c.HasLayerShell())

	// several roundtrips exercise sync callbacks + delete_id recycling
	for i := 0; i < 5; i++ {
		if err := c.roundTrip(); err != nil {
			t.Fatalf("roundtrip %d: %v", i, err)
		}
	}
	// the object table must not grow without bound: after N roundtrips
	// the callback ids must have been recycled by delete_id
	c.conn.objectsMu.Lock()
	n := len(c.conn.objects)
	c.conn.objectsMu.Unlock()
	if n > 64 {
		t.Errorf("object table grew to %d entries — delete_id not being handled?", n)
	}

	// and a second client connection on the same compositor proves the
	// first teardown did not wedge anything
	c2, err := ConnectClient("")
	if err != nil {
		t.Fatalf("second connect: %v", err)
	}
	if _, _, ok := c2.OutputSize(); !ok {
		t.Errorf("second connection saw no output mode")
	}
	c2.Close()
	time.Sleep(50 * time.Millisecond)
}

// TestLiveCompositorHangup is the live-compositor variant of the
// hangup unwedge: a compositor that dies between events must not wedge
// the client. The deterministic version (silent socket) lives in
// wayland_test.go; against a live compositor this checks that a
// capture-less connect + close leaves nothing spinning behind.
func TestLiveCompositorHangup(t *testing.T) {
	if os.Getenv("WINGTIP_TEST_LIVE_WAYLAND") == "" {
		t.Skip("set WINGTIP_TEST_LIVE_WAYLAND=1 with a live WAYLAND_DISPLAY to run")
	}
	c, err := ConnectClient("")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	c.Close()
	select {
	case <-c.Conn().Dead():
	case <-time.After(2 * time.Second):
		t.Fatal("Dead() never fired after Close")
	}
	// a second client still connects — the teardown is clean
	c2, err := ConnectClient("")
	if err != nil {
		t.Fatalf("reconnect after close: %v", err)
	}
	c2.Close()
}
