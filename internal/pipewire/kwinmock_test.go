//go:build desktop

package pipewire

import (
	"context"
	"net"
	"os"
	"strconv"
	"testing"
	"time"
)

// TestKwinMockCapture runs the production capture client against a
// source that replicates kwin 6.3.6's screencast negotiation exactly
// (internal/pipewire/testdata/kwinmock-src, built from kwin's own
// source). This is the test that would have caught the v0.2.11 bug
// where wingtip answered every producer with a fixed buffers=8 and a
// fixed dataType mask: two plain Int pods intersect only on EXACT
// equality, so the link died with "error alloc buffers: Invalid
// argument" on every kwin desktop — GPU (DmaBuf-only) or not (2..4
// buffers).
//
// Tier 1 (deterministic, THE contract): New() must negotiate cleanly
// against kwin's exact EnumFormat/Buffers offering in BOTH branches —
// with the pre-v0.2.12 consumer this fails with the server's real
// error inside 3 seconds.
//
// Tier 2 (best effort, where the local graph cycles): if frames flow,
// they must be the SMPTE bars with the correct byte order — covering
// kwin's fd-carried buffers (data==NULL, fd set) and the dmabuf
// branch's mmap read path. A pw_stream DRIVER does not self-cycle on
// every pipewire/wireplumber build (kwin's real node does, in the
// compositor process), so a stall here logs and skips the content
// assertions — the contract above is already pinned.
//
// Gated: run scripts/run-kwinmock-test.sh (daemon + wireplumber + the
// mock in both modes, then this test per mode).
func TestKwinMockCapture(t *testing.T) {
	nodeStr := os.Getenv("WINGTIP_KWINMOCK_NODE")
	if nodeStr == "" {
		t.Skip("set WINGTIP_KWINMOCK_NODE=<id> with the kwinmock-src source running (scripts/run-kwinmock-test.sh)")
	}
	node, err := strconv.Atoi(nodeStr)
	if err != nil || node <= 0 {
		t.Fatalf("bad node id %q", nodeStr)
	}
	sock := os.Getenv("WINGTIP_KWINMOCK_SOCKET")
	if sock == "" {
		sock = os.Getenv("XDG_RUNTIME_DIR") + "/pipewire-0"
	}
	// the capture client takes a socket fd — the daemon's own socket is
	// the "portal fd" for this test (same wire path as the portal's
	// private remote)
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial %s: %v", sock, err)
	}
	defer conn.Close()
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		t.Fatalf("not a unix connection")
	}
	rc, err := uc.SyscallConn()
	if err != nil {
		t.Fatalf("syscall conn: %v", err)
	}
	var fd uintptr
	if err := rc.Control(func(f uintptr) { fd = f }); err != nil {
		t.Fatalf("control: %v", err)
	}

	mode := os.Getenv("WINGTIP_KWINMOCK_MODE")
	if mode == "" {
		mode = "memfd"
	}

	// TIER 1: the negotiation contract. Before v0.2.12 the consumer
	// answered kwin's CHOICE pods with fixed Ints and this died with
	// "stream: error alloc buffers: Invalid argument".
	cap, err := New(fd, 0, uint32(node))
	if err != nil {
		t.Fatalf("negotiate against the kwin-style source (%s branch): %v", mode, err)
	}
	defer cap.Close()

	// TIER 2: frames, where the graph cycles.
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	frame, err := cap.Capture(ctx)
	if err != nil {
		t.Logf("negotiated cleanly with kwin's %s branch; this environment's pw_stream-driver graph does not self-cycle (%v) — content assertions skipped; the negotiation contract is pinned above", mode, err)
		return
	}
	if frame.W == 0 || frame.H == 0 {
		t.Fatalf("empty frame %dx%d", frame.W, frame.H)
	}
	// the mock renders the SMPTE bars: verify byte order, not just
	// that some pixels arrived — a channel-swap bug cannot pass this
	b := frame.Image.Bounds()
	const hi = 100
	want := []struct {
		name          string
		rHi, gHi, bHi bool
	}{{"white", true, true, true},
		{"yellow", true, true, false},
		{"cyan", false, true, true},
		{"green", false, true, false},
		{"magenta", true, false, true},
		{"red", true, false, false},
		{"blue", false, false, true}}
	for i, w := range want {
		x := b.Min.X + int((float64(i)+0.5)*float64(b.Dx())/7.0)
		y := b.Min.Y + b.Dy()/4
		r, g, bl, _ := frame.Image.At(x, y).RGBA()
		r8, g8, b8 := uint8(r>>8), uint8(g>>8), uint8(bl>>8)
		t.Logf("smpte bar %d (%s): RGB=(%d,%d,%d)", i, w.name, r8, g8, b8)
		if (r8 >= hi) != w.rHi || (g8 >= hi) != w.gHi || (b8 >= hi) != w.bHi {
			t.Errorf("bar %d (%s): got RGB=(%d,%d,%d), want hi pattern (%v,%v,%v)",
				i, w.name, r8, g8, b8, w.rHi, w.gHi, w.bHi)
		}
	}
	// a second capture proves the stream stays live
	if _, err := cap.Capture(ctx); err != nil {
		t.Fatalf("second capture: %v", err)
	}
	t.Logf("kwin-mock capture PASSED (%s branch): %dx%d SMPTE-verified frames through fd-carried buffers",
		mode, frame.W, frame.H)
}
