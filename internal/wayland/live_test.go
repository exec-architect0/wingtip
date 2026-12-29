package wayland

import (
	"os"
	"testing"
	"time"
)

// waitOutputSize polls a live client for its first decoded output mode.
// The wire does not promise the mode event has arrived by the time
// ConnectClient returns: kwin's virtual output has been observed
// delivering geometry/mode a roundtrip AFTER the bind's sync callback
// on fresh connections, and an instantaneous check races that — the
// same suite passed and failed the same commit minutes apart. A
// roundtrip per iteration flushes anything the compositor queued.
func waitOutputSize(c *Client) (int, int, bool) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		if w, h, ok := c.OutputSize(); ok {
			return w, h, true
		}
		if time.Now().After(deadline) {
			return 0, 0, false
		}
		if err := c.roundTrip(); err != nil {
			return 0, 0, false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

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
	// at least one output with a real mode (polled: the mode event is
	// not guaranteed to have arrived the instant ConnectClient returns)
	w, h, ok := waitOutputSize(c)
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
	if _, _, ok := waitOutputSize(c2); !ok {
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

// TestLiveOverlay drives the REAL compositor's layer-shell path: the
// exact call that froze a real Plasma startup (NewOverlay waiting
// forever for the first configure). Against a live compositor every
// outcome is informative and none may hang: success within the bound,
// or the bounded "tooltip disabled" error — never silence.
func TestLiveOverlay(t *testing.T) {
	if os.Getenv("WINGTIP_TEST_LIVE_WAYLAND") == "" {
		t.Skip("set WINGTIP_TEST_LIVE_WAYLAND=1 with a live WAYLAND_DISPLAY to run")
	}
	c, err := ConnectClient("")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Close()
	if !c.HasLayerShell() {
		t.Skipf("compositor has no layer-shell (advertised: screencopy=%v ext=%v)", c.HasScreencopy(), c.HasExtCopy())
	}
	ov, err := NewOverlay(c)
	if err != nil {
		// a compositor that never configures must fail BOUNDED — the
		// unbounded version of this wait froze a real Plasma desktop
		t.Logf("overlay unavailable on this compositor (bounded): %v", err)
		return
	}
	defer ov.Close()
	if err := ov.Show("live test", 10, 10); err != nil {
		t.Fatalf("Show against the live compositor: %v", err)
	}
	if ov.Bounds().Empty() {
		t.Fatal("overlay bounds must be visible after Show")
	}
	if err := ov.Hide(); err != nil {
		t.Fatalf("Hide: %v", err)
	}
	t.Log("layer-shell overlay works against the real compositor")
}

// TestLiveGlobalsDump prints every global a REAL compositor advertises
// — the ground truth the capability decisions are made against.
func TestLiveGlobalsDump(t *testing.T) {
	if os.Getenv("WINGTIP_TEST_LIVE_WAYLAND") == "" {
		t.Skip("set WINGTIP_TEST_LIVE_WAYLAND=1 with a live WAYLAND_DISPLAY to run")
	}
	c, err := ConnectClient("")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Close()
	for _, g := range c.Globals() {
		t.Logf("global: %-50s v%d", g.Interface, g.Version)
	}
}
