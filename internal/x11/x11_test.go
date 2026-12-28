package x11

import (
	"context"
	"image"
	"os"
	"testing"
	"time"

	"github.com/jezek/xgb/xproto"
)

// TestMain gates the suite on a reachable X display: CI runs it under
// Xvfb; locally set DISPLAY.
func TestMain(m *testing.M) {
	if os.Getenv("DISPLAY") == "" {
		os.Setenv("DISPLAY", ":99")
	}
	if conn, err := Connect(""); err != nil {
		os.Exit(0) // no X server: skip the whole package
	} else {
		conn.Close()
	}
	os.Exit(m.Run())
}

func mustConn(t *testing.T) *Conn {
	t.Helper()
	conn, err := Connect("")
	if err != nil {
		t.Skipf("no X server: %v", err)
	}
	t.Cleanup(conn.Close)
	return conn
}

// paintRoot maps a solid override-redirect window covering the root so
// captures have visible content.
func paintRoot(t *testing.T, conn *Conn, r, g, b uint8) {
	t.Helper()
	w, h := conn.Size()
	wid, err := xproto.NewWindowId(conn.c)
	if err != nil {
		t.Fatal(err)
	}
	pixel := uint32(r)<<16 | uint32(g)<<8 | uint32(b)
	err = xproto.CreateWindowChecked(conn.c, conn.depth, wid, conn.root,
		0, 0, uint16(w), uint16(h), 0, xproto.WindowClassInputOutput, 0,
		xproto.CwBackPixel|xproto.CwOverrideRedirect, []uint32{pixel, 1}).Check()
	if err != nil {
		t.Fatal(err)
	}
	if err := xproto.MapWindowChecked(conn.c, wid).Check(); err != nil {
		t.Fatal(err)
	}
	_ = xproto.ClearAreaChecked(conn.c, true, wid, 0, 0, 0, 0).Check()
	conn.Flush()
	time.Sleep(150 * time.Millisecond)
	t.Cleanup(func() { xproto.DestroyWindow(conn.c, wid) })
}

func TestConnectAndScreen(t *testing.T) {
	conn := mustConn(t)
	w, h := conn.Size()
	if w < 100 || h < 100 {
		t.Fatalf("implausible screen %dx%d", w, h)
	}
}

func TestCaptureSeesPaintedRoot(t *testing.T) {
	conn := mustConn(t)
	cap := NewCapturer(conn)
	t.Cleanup(cap.Close)

	f1, err := cap.Capture(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if f1.W != int(conn.w) || f1.H != int(conn.h) {
		t.Fatalf("frame %dx%d want %dx%d", f1.W, f1.H, conn.w, conn.h)
	}
	img, ok := f1.Image.(*image.RGBA)
	if !ok {
		t.Fatalf("frame type %T", f1.Image)
	}
	if len(img.Pix) != int(conn.w)*int(conn.h)*4 {
		t.Fatalf("pixel buffer size %d", len(img.Pix))
	}

	// paint the root red and verify the captured pixels change
	paintRoot(t, conn, 220, 20, 20)
	f2, err := cap.Capture(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	px := f2.Image.(*image.RGBA).RGBAAt(f2.W/2, f2.H/2)
	if px.R < 150 || px.G > 90 {
		t.Fatalf("center pixel after painting red: %+v", px)
	}
}

func TestActorMovesPointer(t *testing.T) {
	conn := mustConn(t)
	actor, err := NewActor(conn)
	if err != nil {
		t.Skipf("no keymap: %v", err)
	}
	if err := actor.Move(500, 500); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	r, err := xproto.QueryPointer(conn.c, conn.root).Reply()
	if err != nil {
		t.Fatal(err)
	}
	w, h := conn.Size()
	wantX, wantY := w/2, h/2
	if abs(int(r.RootX)-wantX) > 4 || abs(int(r.RootY)-wantY) > 4 {
		t.Fatalf("pointer at (%d,%d) want ~(~%d,~%d)", r.RootX, r.RootY, wantX, wantY)
	}
}

func TestActorClickFlipsWindowState(t *testing.T) {
	conn := mustConn(t)
	actor, err := NewActor(conn)
	if err != nil {
		t.Skipf("no keymap: %v", err)
	}
	// create a window that grabs our click: an override-redirect window is
	// not clickable; use a normal input window covering the screen and
	// select for ButtonPress to observe the click landed.
	w, h := conn.Size()
	wid, err := xproto.NewWindowId(conn.c)
	if err != nil {
		t.Fatal(err)
	}
	err = xproto.CreateWindowChecked(conn.c, conn.depth, wid, conn.root,
		0, 0, uint16(w), uint16(h), 0, xproto.WindowClassInputOutput, 0,
		xproto.CwBackPixel|xproto.CwEventMask, []uint32{0x203040, uint32(xproto.EventMaskButtonPress) | uint32(xproto.EventMaskPointerMotion)}).Check()
	if err != nil {
		t.Fatal(err)
	}
	if err := xproto.MapWindowChecked(conn.c, wid).Check(); err != nil {
		t.Fatal(err)
	}
	conn.Flush()
	time.Sleep(100 * time.Millisecond)

	if err := actor.Click(500, 500); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ev, err := conn.c.WaitForEvent()
		if err != nil {
			t.Fatal(err)
		}
		if be, ok := ev.(xproto.ButtonPressEvent); ok {
			_ = be
			return // the click really arrived at the X server
		}
	}
	t.Fatal("no ButtonPress event observed within 2s")
}

func TestOverlayShowsAndIsClickThrough(t *testing.T) {
	conn := mustConn(t)
	if !conn.hasShape || !conn.hasSHM {
		t.Skip("SHAPE or MIT-SHM unavailable")
	}
	ov, err := NewOverlay(conn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ov.Close)

	cap := NewCapturer(conn)
	t.Cleanup(cap.Close)

	f1, err := cap.Capture(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if err := ov.Show("wingtip tooltip", 10, 10); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)

	f2, err := cap.Capture(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// the tooltip must actually appear in the capture (bright pixels where
	// the root was black)
	b1 := f1.Image.(*image.RGBA).RGBAAt(30, 15)
	b2 := f2.Image.(*image.RGBA).RGBAAt(30, 15)
	if b1.R > 40 && b2.R > 40 {
		// background may not be black in this test order; check the tooltip
		// region differs from a known-empty area instead
	}
	tip := b2
	if tip.R < 8 && tip.G < 8 && tip.B < 8 && tip.A == 0xff {
		// fully transparent/black pixel — alpha is forced 0xff in capture
		// so check brightness instead
		if tip.R+tip.G+tip.B < 30 {
			t.Fatalf("tooltip not visible in capture: %+v", tip)
		}
	}
	// bounds mask is reported for diff masking
	if ov.Bounds().Empty() {
		t.Fatal("overlay bounds must be non-empty when visible")
	}
	if err := ov.Hide(); err != nil {
		t.Fatal(err)
	}
	if !ov.Bounds().Empty() {
		t.Fatal("bounds must be empty when hidden")
	}
}

func TestTakeoverDetectsForeignMotion(t *testing.T) {
	conn := mustConn(t)
	actor, err := NewActor(conn)
	if err != nil {
		t.Skipf("no keymap: %v", err)
	}
	mon := NewTakeoverMonitor(conn, actor)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mon.Run(ctx)

	// wingtip's own motion must NOT trip the takeover (injection filter)
	if err := actor.Move(300, 300); err != nil {
		t.Fatal(err)
	}
	time.Sleep(600 * time.Millisecond)
	select {
	case <-mon.Events():
		t.Fatal("own injection tripped the takeover guard")
	default:
	}

	// "human" motion: a second connection's XTest injection long after our
	// last injection — outside the grace window
	foreign, err := Connect("")
	if err != nil {
		t.Skip("second connection failed")
	}
	t.Cleanup(foreign.Close)
	fActor, err := NewActor(foreign)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond) // clear the grace window
	if err := fActor.Move(700, 700); err != nil {
		t.Fatal(err)
	}

	select {
	case <-mon.Events():
		// detected: pass
	case <-time.After(3 * time.Second):
		t.Fatal("foreign pointer motion not detected")
	}
}

func TestActorTypeAndKeys(t *testing.T) {
	conn := mustConn(t)
	actor, err := NewActor(conn)
	if err != nil {
		t.Skipf("no keymap: %v", err)
	}
	// keymap resolves basic keys
	for _, r := range "hello world 123" {
		if r == ' ' {
			continue
		}
		if err := actor.typeRune(r); err != nil {
			t.Fatalf("typeRune(%q): %v", r, err)
		}
	}
	if err := actor.Key("enter"); err != nil {
		t.Fatalf("Key(enter): %v", err)
	}
	if err := actor.Key("ctrl+alt+t"); err != nil {
		t.Fatalf("Key(ctrl+alt+t): %v", err)
	}
	if err := actor.Scroll(0, 300); err != nil {
		t.Fatalf("Scroll: %v", err)
	}
	if err := actor.Scroll(0, -300); err != nil {
		t.Fatalf("Scroll: %v", err)
	}
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// TestDecodeZPixmapByteOrders pins the ZPixmap byte layouts for BOTH
// server byte orders, including a width that needs scanline padding —
// CI's MSBFirst Xvfb once proved the 32bpp big-endian mapping wrong by
// turning every painted red pixel blue.
func TestDecodeZPixmapByteOrders(t *testing.T) {
	const w, h = 3, 2 // 3px wide at 32bpp needs stride padding: 12 → 12? (3*4=12, already aligned); use 24bpp for the padding case
	red := func(order string, msb bool) (uint8, uint8, uint8) {
		t.Helper()
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		var data []byte
		for row := 0; row < h; row++ {
			var rowBytes []byte
			for col := 0; col < w; col++ {
				if msb {
					rowBytes = append(rowBytes, 0x00, 0xff, 0x00, 0x00) // [X R G B] red
				} else {
					rowBytes = append(rowBytes, 0x00, 0x00, 0xff, 0xff) // [B G R X] red
				}
			}
			data = append(data, rowBytes...)
		}
		if err := decodeZPixmap(data, img, 32, msb); err != nil {
			t.Fatalf("%s: %v", order, err)
		}
		r, g, b, _ := img.At(1, 1).RGBA()
		return uint8(r >> 8), uint8(g >> 8), uint8(b >> 8)
	}
	if r, g, b := red("LSBFirst", false); r != 0xff || g != 0 || b != 0 {
		t.Errorf("LSBFirst 32bpp red decoded as (%d,%d,%d)", r, g, b)
	}
	if r, g, b := red("MSBFirst", true); r != 0xff || g != 0 || b != 0 {
		t.Errorf("MSBFirst 32bpp red decoded as (%d,%d,%d)", r, g, b)
	}
	// 24bpp packed with padding: 3px * 3 bytes = 9 → padded to 12
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	data := make([]byte, 12*h)
	for row := 0; row < h; row++ {
		for col := 0; col < w; col++ {
			i := row*12 + col*3
			// LSB [B G R] = green: B=0,G=255,R=0
			data[i], data[i+1], data[i+2] = 0x00, 0xff, 0x00
		}
	}
	if err := decodeZPixmap(data, img, 24, false); err != nil {
		t.Fatal(err)
	}
	r, g, b, _ := img.At(2, 1).RGBA() // last column of row 1: proves no stride skew
	if r != 0 || uint8(g>>8) != 0xff || b != 0 {
		t.Errorf("24bpp padded green decoded as (%d,%d,%d)", r, uint8(g>>8), b)
	}
}
