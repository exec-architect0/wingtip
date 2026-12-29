//go:build desktop

// Package e2ewayland runs wingtip's ENTIRE production Wayland path
// against real KDE Plasma software, in one process tree:
//
//	kwin_wayland --virtual   (real Plasma 6 compositor: outputs, layer-shell)
//	pipewire                 (real daemon: a real SPA video source node)
//	xdg-desktop-portal       (real core: consent, permissions, fd handover)
//	stub-backend             (instant consent; the stream targets the REAL
//	                          pipewire node so capture receives REAL frames)
//
// Everything wingtip's code does on a Plasma desktop is exercised for
// real here — including the cgo PipeWire capture client, which no other
// test in this repository has ever executed. The frame CONTENT is an SPA
// test source instead of kwin's private screencast plugin (that plugin
// is reachable only through xdg-desktop-portal-kde's human-facing
// consent dialog); every piece of software in the path is the real one.
//
// Gated: WINGTIP_TEST_FULL_E2E=1 with the harness from
// scripts/run-full-stack-e2e.sh running (kwin + portal + stub + daemon).
package e2ewayland

import (
	"context"
	"image"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/exec-architect0/wingtip/internal/pipewire"
	"github.com/exec-architect0/wingtip/internal/portal"
	"github.com/exec-architect0/wingtip/internal/wayland"
)

func stubLog(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(os.Getenv("WINGTIP_STUB_LOG"))
	if err != nil {
		t.Fatalf("stub log unreadable: %v", err)
	}
	return string(b)
}

func waitStubLog(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(stubLog(t), want) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("stub never received %q; log:\n%s", want, stubLog(t))
}

// TestFullStackCaptureAndInput is Phase A of the full-stack run:
// REAL frames through the REAL portal→PipeWire handover, the REAL
// layer-shell overlay on real kwin, and the REAL input wire with exact
// coordinates.
func TestFullStackCaptureAndInput(t *testing.T) {
	if os.Getenv("WINGTIP_TEST_FULL_E2E") == "" {
		t.Skip("set WINGTIP_TEST_FULL_E2E=1 with scripts/run-full-stack-e2e.sh")
	}
	node, errNode := strconv.Atoi(strings.TrimSpace(os.Getenv("WINGTIP_STUB_NODE_ID")))
	if errNode != nil || node <= 0 {
		t.Fatalf("bad WINGTIP_STUB_NODE_ID %q", os.Getenv("WINGTIP_STUB_NODE_ID"))
	}
	ctx := context.Background()

	// 1. the wayland session on REAL kwin
	wl, err := wayland.ConnectClient("")
	if err != nil {
		t.Fatalf("connect to real kwin: %v", err)
	}
	defer wl.Close()
	w, h, ok := wl.OutputSize()
	if !ok || w == 0 || h == 0 {
		t.Fatalf("no output geometry from real kwin: %dx%d ok=%v", w, h, ok)
	}

	// 2. consent through the REAL portal core (stub backend, instant)
	p, err := portal.Connect()
	if err != nil {
		t.Fatalf("portal connect: %v", err)
	}
	defer p.Close()
	devices, err := p.StartSession()
	if err != nil {
		t.Fatalf("consent through the real portal: %v", err)
	}
	if devices&portal.DevicePointer == 0 {
		t.Fatalf("no pointer device granted: %d", devices)
	}
	streams := p.Streams()
	if len(streams) != 1 {
		t.Fatalf("want 1 stream, got %d", len(streams))
	}
	if int(streams[0].NodeID) != node {
		t.Fatalf("stream node %d, want the harness pipewire node %d", streams[0].NodeID, node)
	}

	// 3. the REAL fd handover → REAL cgo PipeWire capture → REAL frames
	f, err := p.OpenPipeWireRemoteCtx(ctx)
	if err != nil {
		t.Fatalf("OpenPipeWireRemote against the real core: %v", err)
	}
	defer f.Close()
	cap, err := pipewire.New(f.Fd(), streams[0].Serial, streams[0].NodeID)
	if err != nil {
		t.Fatalf("pipewire capture client: %v", err)
	}
	defer cap.Close()
	frame, err := cap.Capture(ctx)
	if err != nil {
		t.Fatalf("capture REAL frames: %v", err)
	}
	if frame.W == 0 || frame.H == 0 {
		t.Fatalf("empty frame %dx%d", frame.W, frame.H)
	}
	if !nonUniform(frame.Image) {
		t.Fatal("frame is uniform — no real video data arrived")
	}
	// SMPTE ground truth: the test source renders the SMPTE color bars;
	// the 7 top-strip bars have KNOWN colors, so this check catches
	// channel swaps that a mere non-uniform check can never see (a
	// blue/red swap is plenty "non-uniform"). 75% bars: white, yellow,
	// cyan, green, magenta, red, blue.
	smpteProbe(t, frame.Image)
	// a second capture proves the stream stays live
	if _, err := cap.Capture(ctx); err != nil {
		t.Fatalf("second capture: %v", err)
	}
	t.Logf("REAL capture: %dx%d, live video data confirmed", frame.W, frame.H)

	// 4. the layer-shell overlay on REAL kwin
	ov, err := wayland.NewOverlay(wl)
	if err != nil {
		t.Fatalf("overlay on real kwin: %v", err)
	}
	defer ov.Close()
	if err := ov.Show("full-stack e2e", 20, 20); err != nil {
		t.Fatalf("overlay Show on real kwin: %v", err)
	}
	if ov.Bounds().Empty() {
		t.Fatal("overlay invisible on real kwin")
	}

	// 5. the input wire: exact coordinates through the real portal
	if err := p.Click(250, 250); err != nil {
		t.Fatalf("Click through the real portal: %v", err)
	}
	// stream logical size is 640x480 → 250/1000*640=160, 250/1000*480=120
	waitStubLog(t, `"x":160`)

	if err := p.Type("hi"); err != nil {
		t.Fatalf("Type through the real portal: %v", err)
	}
	waitStubLog(t, `"event":"notify_keycode"`)
}

// nonUniform reports whether the frame carries real, varying video data
// (a uniform image would mean the stream delivered nothing).
func nonUniform(img image.Image) bool {
	b := img.Bounds()
	var first [4]uint8
	seen := false
	for y := b.Min.Y; y < b.Max.Y; y += 7 {
		for x := b.Min.X; x < b.Max.X; x += 7 {
			r, g, bb, _ := img.At(x, y).RGBA()
			c := [4]uint8{uint8(r >> 8), uint8(g >> 8), uint8(bb >> 8)}
			if !seen {
				first, seen = c, true
				continue
			}
			if c != first {
				return true
			}
		}
	}
	return false
}

// smpteExpected is the SMPTE top-strip bar order with their channel
// relationships (75% amplitude): a channel swap or a wrong byte order
// in the converter cannot produce this sequence.
var smpteExpected = []struct {
	name          string
	rHi, gHi, bHi bool
}{
	{"white", true, true, true},
	{"yellow", true, true, false},
	{"cyan", false, true, true},
	{"green", false, true, false},
	{"magenta", true, false, true},
	{"red", true, false, false},
	{"blue", false, false, true},
}

// smpteProbe samples the 7 bar centers of the SMPTE top strip and
// checks the channel pattern of each. It also LOGS the exact sampled
// RGB triplets — when it fails, the printed values are the ground
// truth from which the converter's byte order can be corrected.
func smpteProbe(t *testing.T, img image.Image) {
	t.Helper()
	b := img.Bounds()
	const hi = 100 // 75%-bar channels are ~191, pad/error ~0
	for i, want := range smpteExpected {
		x := b.Min.X + int((float64(i)+0.5)*float64(b.Dx())/7.0)
		y := b.Min.Y + b.Dy()/4
		r, g, bl, _ := img.At(x, y).RGBA()
		r8, g8, b8 := uint8(r>>8), uint8(g>>8), uint8(bl>>8)
		t.Logf("smpte bar %d (%s): sampled RGB=(%d,%d,%d)", i, want.name, r8, g8, b8)
		rHi, gHi, bHi := r8 >= hi, g8 >= hi, b8 >= hi
		if rHi != want.rHi || gHi != want.gHi || bHi != want.bHi {
			t.Errorf("smpte bar %d (%s): got RGB=(%d,%d,%d), want channels hi/hi/hi=(%v,%v,%v)",
				i, want.name, r8, g8, b8, want.rHi, want.gHi, want.bHi)
		}
	}
}
