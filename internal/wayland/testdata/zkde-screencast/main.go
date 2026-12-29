// Command zkde-screencast drives KDE kwin's private screencast protocol
// (zkde_screencast_unstable_v1 — the same protocol xdg-desktop-portal-kde
// binds) to make the REAL kwin create a real screencast pipewire node,
// with kwin's own negotiation, buffers and frame content. Prints the
// node id so a test can capture from the one true source wingtip meets
// on a Plasma desktop.
//
// Prints ZKDE_NODE=<id> on success, or ZKDE_FAILED=<reason> when kwin
// refuses (e.g. "OpenGL compositing is required for screencasting").
package main

import (
	"fmt"
	"os"
	"time"

	"github.com/exec-architect0/wingtip/internal/wayland"
)

// registry opcodes (protocol XML: zkde-screencast-unstable-v1.xml, v5)
const (
	zkdeStreamOutput = 0 // (new_id stream, wl_output, uint pointer_mode)
)

// stream events
const (
	zkdeEvClosed  = 0
	zkdeEvCreated = 1
	zkdeEvFailed  = 2
)

func main() {
	wl, err := wayland.ConnectClient("")
	if err != nil {
		fmt.Fprintln(os.Stderr, "zkde:", err)
		os.Exit(1)
	}
	defer wl.Close()

	// the manager global (kwin's screencast plugin is EnabledByDefault
	// in Wayland mode; --virtual still registers it)
	var mgr wayland.Global
	var output wayland.Global
	for _, g := range wl.Globals() {
		switch g.Interface {
		case "zkde_screencast_unstable_v1":
			mgr = g
		case "wl_output":
			output = g
		}
	}
	if mgr.Interface == "" {
		fmt.Fprintln(os.Stderr, "ZKDE_FAILED=kwin does not advertise zkde_screencast_unstable_v1")
		os.Exit(1)
	}
	if output.Interface == "" {
		fmt.Fprintln(os.Stderr, "ZKDE_FAILED=no wl_output on the compositor")
		os.Exit(1)
	}

	// bind the manager, then request an output stream: new_id + output
	// + pointer mode (embedded cursor: the pixels include the pointer)
	mgrID, err := wl.BindGlobal(mgr, 1)
	if err != nil {
		fmt.Fprintln(os.Stderr, "zkde: bind manager:", err)
		os.Exit(1)
	}
	_, node, err := wl.ZkdeRequestOutputStream(mgrID, output, 2)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ZKDE_FAILED="+err.Error())
		os.Exit(1)
	}
	if node == 0 {
		fmt.Fprintln(os.Stderr, "ZKDE_FAILED=kwin never created the stream (no answer)")
		os.Exit(1)
	}
	fmt.Printf("ZKDE_NODE=%d\n", node)
	// keep the connection (and the stream) alive for the harness
	for {
		time.Sleep(time.Minute)
	}
}

// silence unused-import style complaints from tooling if refactored
var _ = zkdeEvClosed
var _ = zkdeEvFailed
