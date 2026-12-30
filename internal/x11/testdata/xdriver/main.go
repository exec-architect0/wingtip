// Command xdriver drives a real X server through wingtip's own XTEST
// actor: click, type, press keys, move windows. The GUI e2e uses it to
// type into the wingtip chat window exactly the way a user would.
//
//	xdriver click X Y
//	xdriver type "text"
//	xdriver key "Return"
//	xdriver focus <window-id>
//	xdriver move <window-id> X Y
package main

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/exec-architect0/wingtip/internal/x11"
	"github.com/jezek/xgb/xproto"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: xdriver click|type|key|focus|getfocus|move [args]")
		os.Exit(1)
	}
	conn, err := x11.Connect("")
	if err != nil {
		fmt.Fprintln(os.Stderr, "xdriver:", err)
		os.Exit(1)
	}
	defer conn.Close()
	actor, err := x11.NewActor(conn)
	if err != nil {
		fmt.Fprintln(os.Stderr, "xdriver:", err)
		os.Exit(1)
	}
	switch os.Args[1] {
	case "getfocus":
		cookie := xproto.GetInputFocus(conn.X())
		r, err := cookie.Reply()
		if err != nil {
			fmt.Fprintln(os.Stderr, "xdriver: getfocus:", err)
			os.Exit(1)
		}
		fmt.Printf("FOCUS=0x%x\n", r.Focus)
		return
	case "click":
		var x, y int
		if _, err := fmt.Sscanf(os.Args[2], "%d,%d", &x, &y); err != nil {
			fmt.Fprintln(os.Stderr, "xdriver: click wants X,Y")
			os.Exit(1)
		}
		// the actor speaks NORMALIZED 0..1000 coordinates — raw pixels
		// once landed a factor-of-1000 off (the click hit the middle of
		// the conversation area and the entry never took focus)
		sw, sh := conn.Geometry()
		if sw <= 0 || sh <= 0 {
			fmt.Fprintln(os.Stderr, "xdriver: no screen geometry")
			os.Exit(1)
		}
		if err := actor.Click(x*1000/sw, y*1000/sh); err != nil {
			fmt.Fprintln(os.Stderr, "xdriver:", err)
			os.Exit(1)
		}
	case "type":
		if err := actor.Type(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, "xdriver:", err)
			os.Exit(1)
		}
	case "focus":
		// without a window manager nothing ever assigns keyboard focus
		// (Xvfb has no WM): set it explicitly so XTEST keys land in the
		// window — the exact job a WM would do on a desktop
		id, err := strconv.ParseUint(os.Args[2], 0, 64)
		if err != nil {
			fmt.Fprintln(os.Stderr, "xdriver: focus wants a window id")
			os.Exit(1)
		}
		if err := xproto.SetInputFocusChecked(conn.X(),
			xproto.InputFocusPointerRoot, xproto.Window(id), xproto.TimeCurrentTime).Check(); err != nil {
			fmt.Fprintln(os.Stderr, "xdriver: focus:", err)
			os.Exit(1)
		}
	case "key":
		if err := actor.Key(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, "xdriver:", err)
			os.Exit(1)
		}
	case "move":
		// reposition a window (Xvfb runs no WM, so any client may
		// configure any window — on a real desktop the WM does this on
		// a title-bar drag). The daily-use suite moves the chat window
		// and asserts everything still works at the new position.
		if len(os.Args) < 5 {
			fmt.Fprintln(os.Stderr, "xdriver: move wants <win> X Y")
			os.Exit(1)
		}
		win, err := strconv.ParseUint(os.Args[2], 0, 64)
		if err != nil {
			fmt.Fprintln(os.Stderr, "xdriver: move wants a window id:", err)
			os.Exit(1)
		}
		x, err1 := strconv.Atoi(os.Args[3])
		y, err2 := strconv.Atoi(os.Args[4])
		if err1 != nil || err2 != nil {
			fmt.Fprintln(os.Stderr, "xdriver: move wants numeric X Y")
			os.Exit(1)
		}
		mask := uint16(xproto.ConfigWindowX | xproto.ConfigWindowY)
		if err := xproto.ConfigureWindowChecked(conn.X(), xproto.Window(win),
			mask, []uint32{uint32(x), uint32(y)}).Check(); err != nil {
			fmt.Fprintln(os.Stderr, "xdriver: move:", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, "xdriver: unknown verb", os.Args[1])
		os.Exit(1)
	}
	// XTEST is fire-and-forget; let the events land
	time.Sleep(150 * time.Millisecond)
}
