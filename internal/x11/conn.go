// Package x11 implements wingtip's X11 backends on a pure-Go X stack
// (jezek/xgb, no cgo): MIT-SHM capture, XTest input, an override-redirect
// click-through tooltip (SHM pixmap background + empty XShape input
// region), and a hardware-takeover monitor (pointer-movement poll with
// injection-timestamp filtering; evdev is preferred where readable — see
// internal/takeover).
package x11

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/shape"
	"github.com/jezek/xgb/shm"
	"github.com/jezek/xgb/xproto"
	"github.com/jezek/xgb/xtest"
)

// Conn wraps an X11 connection with the screen info wingtip needs.
type Conn struct {
	c     *xgb.Conn
	root  xproto.Window
	w, h  uint16
	depth byte
	bpp   byte // bits per pixel of the root depth's ZPixmap layout
	msb   bool // server image byte order is MSBFirst

	// extensions
	hasSHM   bool
	hasShape bool

	// sizeMu guards w/h: RandR can resize the root at any moment, and
	// Size() is read from the actor/overlay goroutines while capture
	// refreshes it
	sizeMu sync.Mutex
}

// refreshSize re-reads the root geometry: a RandR mode change after
// connect would otherwise leave every GetImage a BadMatch and every
// click mapped into stale coordinates, forever.
func (x *Conn) refreshSize() {
	geo, err := xproto.GetGeometry(x.c, xproto.Drawable(x.root)).Reply()
	if err != nil || geo == nil {
		return
	}
	x.sizeMu.Lock()
	x.w, x.h = geo.Width, geo.Height
	x.sizeMu.Unlock()
}

// Connect opens the display ("" = $DISPLAY) under a hard timeout.
//
// xgb dials and handshakes with NO deadline, so a cold or wedged X
// server — one that accepts the socket but never answers — hung
// wingtip at startup forever (and hung whole CI test runs; the same
// environment fault first showed up as a "broken pipe" flake, then as
// a silent multi-minute stall). The dial and the setup read are both
// bounded here.
func Connect(display string) (*Conn, error) {
	envDisplay := os.Getenv("DISPLAY")
	if display == "" {
		display = envDisplay
	}
	nc, host, num, screen, err := dialDisplay(display, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("x11: connect: %w", err)
	}
	// bound the setup handshake: accepted-but-silent servers must fail
	// fast, not wedge
	_ = nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	defer func() { _ = nc.SetReadDeadline(time.Time{}) }()
	// xgb's NewConnNet never parses DISPLAY, so it cannot find the auth
	// cookie (its readAuthority gets empty host/display) — any
	// cookie-protected session (ssh -X, startx, Xwayland -auth) was
	// refused. Look the cookie up ourselves, exactly like xgb's dial()
	// path does, and hand it over as hex.
	var c *xgb.Conn
	if cookie := readXauthCookieHex(host, strconv.Itoa(num)); cookie != "" {
		c, err = xgb.NewConnNetWithCookieHex(nc, cookie)
	} else {
		c, err = xgb.NewConnNet(nc)
	}
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("x11: connect: %w", err)
	}
	if screen > 0 && int(screen) < len(xproto.Setup(c).Roots) {
		c.DefaultScreen = int(screen)
	}
	setup := xproto.Setup(c)
	if len(setup.Roots) == 0 {
		c.Close()
		return nil, fmt.Errorf("x11: no screens")
	}
	root0 := setup.Roots[0]
	conn := &Conn{
		c:     c,
		root:  root0.Root,
		w:     root0.WidthInPixels,
		h:     root0.HeightInPixels,
		depth: root0.RootDepth,
		bpp:   32,
		msb:   setup.ImageByteOrder == 1, // 0 LSBFirst, 1 MSBFirst
	}
	// the ZPixmap scanline layout depends on the root depth's pixmap
	// format, not on the depth number itself: almost every depth-24
	// server still scans 32 bits per pixel, but true 24-bit servers
	// pack 3 bytes — decoding with the wrong stride silently garbles
	// every captured frame
	for _, f := range setup.PixmapFormats {
		if f.Depth == root0.RootDepth {
			conn.bpp = f.BitsPerPixel
			break
		}
	}
	if err := xtest.Init(c); err != nil {
		c.Close()
		return nil, fmt.Errorf("x11: XTEST unavailable: %w", err)
	}
	if err := shm.Init(c); err == nil {
		conn.hasSHM = true
	}
	if err := shape.Init(c); err == nil {
		conn.hasShape = true
	}
	return conn, nil
}

// dialDisplay opens the X socket for a DISPLAY string with a timeout,
// replicating xgb's dial() semantics exactly (leading-slash socket
// paths, "unix" host, tcp host:6000+N, /tmp/.X11-unix/X<N> fallback).
func dialDisplay(display string, timeout time.Duration) (net.Conn, string, int, int, error) {
	if display == "" {
		display = os.Getenv("DISPLAY")
	}
	display0 := display
	colonIdx := strings.LastIndex(display, ":")
	if colonIdx < 0 {
		return nil, "", 0, 0, fmt.Errorf("bad display string %q", display0)
	}
	var protocol, socket, host string
	if display[0] == '/' {
		socket = display[:colonIdx]
	} else if slashIdx := strings.LastIndex(display, "/"); slashIdx >= 0 {
		protocol = display[:slashIdx]
		host = display[slashIdx+1 : colonIdx]
	} else {
		host = display[:colonIdx]
	}
	rest := display[colonIdx+1:]
	numPart, screen := rest, 0
	if dotIdx := strings.LastIndex(rest, "."); dotIdx >= 0 {
		numPart = rest[:dotIdx]
		// xgb rejects malformed screen suffixes ("host:0.abc"); keep
		// that behavior instead of silently dialing display 0
		s, err := strconv.Atoi(rest[dotIdx+1:])
		if err != nil || s < 0 {
			return nil, "", 0, 0, fmt.Errorf("bad display string %q", display0)
		}
		screen = s
	}
	num, err := strconv.Atoi(numPart)
	if err != nil || num < 0 {
		return nil, "", 0, 0, fmt.Errorf("bad display string %q", display0)
	}
	dial := func(network, addr string) (net.Conn, error) {
		return net.DialTimeout(network, addr, timeout)
	}
	if socket != "" {
		nc, derr := dial("unix", socket+":"+numPart)
		return nc, host, num, screen, derr
	}
	if host != "" && host != "unix" {
		if protocol == "" {
			protocol = "tcp"
		}
		nc, derr := dial(protocol, host+":"+strconv.Itoa(6000+num))
		return nc, host, num, screen, derr
	}
	nc, derr := dial("unix", "/tmp/.X11-unix/X"+numPart)
	return nc, "", num, screen, derr
}

// readXauthCookieHex replicates xgb's readAuthority: walk $XAUTHORITY
// (or ~/.Xauthority), match family/address/display like Xau, and return
// the MIT-MAGIC-COOKIE-1 data as hex (NewConnNetWithCookieHex's format).
// "" when no usable cookie exists — connect without auth, as before.
func readXauthCookieHex(host, display string) string {
	const (
		familyLocal = 256
		familyWild  = 65535
	)
	if host == "" || host == "localhost" {
		if h, err := os.Hostname(); err == nil {
			host = h
		}
	}
	fname := os.Getenv("XAUTHORITY")
	if fname == "" {
		home := os.Getenv("HOME")
		if home == "" {
			return ""
		}
		fname = home + "/.Xauthority"
	}
	f, err := os.Open(fname)
	if err != nil {
		return ""
	}
	defer f.Close()
	r := bufio.NewReader(f)
	getStr := func() (string, error) {
		var n uint16
		if err := binary.Read(r, binary.BigEndian, &n); err != nil {
			return "", err
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return "", err
		}
		return string(b), nil
	}
	for {
		var family uint16
		if err := binary.Read(r, binary.BigEndian, &family); err != nil {
			return "" // end of file: no matching entry
		}
		addr, err := getStr()
		if err != nil {
			return ""
		}
		disp, err := getStr()
		if err != nil {
			return ""
		}
		name, err := getStr()
		if err != nil {
			return ""
		}
		var n uint16
		if err := binary.Read(r, binary.BigEndian, &n); err != nil {
			return ""
		}
		data := make([]byte, n)
		if _, err := io.ReadFull(r, data); err != nil {
			return ""
		}
		addrMatch := family == familyWild || (family == familyLocal && addr == host)
		dispMatch := disp == "" || disp == display
		if addrMatch && dispMatch && name == "MIT-MAGIC-COOKIE-1" && len(data) == 16 {
			return hex.EncodeToString(data)
		}
	}
}

// Close releases the X connection.
func (x *Conn) Close() {
	if x.c != nil {
		x.c.Close()
	}
}

// Size returns the screen size in pixels.
func (x *Conn) Size() (int, int) {
	x.sizeMu.Lock()
	defer x.sizeMu.Unlock()
	return int(x.w), int(x.h)
}

// Flush syncs pending requests.
func (x *Conn) Flush() { x.c.Sync() }

// X exposes the underlying connection (tests, advanced wiring).
func (x *Conn) X() *xgb.Conn { return x.c }

// Root returns the root window id.
func (x *Conn) Root() xproto.Window { return x.root }

// Depth returns the root depth.
func (x *Conn) Depth() byte { return x.depth }

// BitsPerPixel returns the bits-per-pixel of the root depth's ZPixmap
// layout (what GetImage returns and what capture decodes).
func (x *Conn) BitsPerPixel() int { return int(x.bpp) }

// imageByteOrderMSB reports whether the server reads image bytes
// MSB-first (big-endian) — the capture decoder must swap the channel
// pairs there instead of assuming little-endian BGRx.
func (x *Conn) imageByteOrderMSB() bool { return x.msb }

// ScreenW returns the screen width in pixels.
func (x *Conn) ScreenW() int { return int(x.w) }

// ScreenH returns the screen height in pixels.
func (x *Conn) ScreenH() int { return int(x.h) }

// QueryPointer returns the real pointer position in screen pixels. The
// second result is false when the server could not answer.
func (x *Conn) QueryPointer() (int, int, bool) {
	reply, err := xproto.QueryPointer(x.c, x.root).Reply()
	if err != nil || reply == nil {
		return 0, 0, false
	}
	return int(reply.RootX), int(reply.RootY), true
}

// Geometry returns the real screen size in pixels and the configured
// scale hint (1.0 when the user did not override it). X11 reports pixels,
// which is also what the capture and the tooltip work in, so no
// normalized→logical conversion is needed here.
func (x *Conn) Geometry() (w, h int) {
	return int(x.w), int(x.h)
}
