//go:build gtk

package ui

import (
	"os"
	"testing"
)

// TestGTKSmoke builds the real chat window and the pill under a real
// GTK4 stack and pumps the main context a few times. It needs a display
// (Xvfb counts); without one it skips, because there is nothing this
// test can say about a machine that cannot open one at all.
func TestGTKSmoke(t *testing.T) {
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		t.Skip("no display: the GTK smoke test needs a real (or virtual) display")
	}
	g, err := NewGTKFrontend()
	if err != nil {
		t.Skipf("gtk stack unavailable: %v", err)
	}
	if !gtkInitCheck() {
		t.Skip("gtk cannot open the display")
	}
	g.build()
	gTimeoutAdd(50, g.cbPoll, 0)

	// transcript, pill, cards, and a resolved prompt must all survive a
	// few main-loop iterations without a crash (a panic inside a purego
	// callback kills the process, so this is the real test)
	g.Print("hello transcript")
	g.SetPill("listening")
	p := &prompt{
		question: "pick one",
		options:  []string{"red", "green", "blue"},
		intCh:    make(chan int, 1),
	}
	g.stage(p)
	for i := 0; i < 8; i++ {
		gMainIteration()
	}
	if got := goString(call(gtkFn.gtkEditableGetText, g.entry)); got != "" {
		t.Errorf("entry should be empty, has %q", got)
	}
	p.resolved.Store(true)
	for i := 0; i < 8; i++ {
		gMainIteration()
	}

	// the answer path: cardClicked delivers the option into the channel
	p2 := &prompt{
		question: "pick again",
		options:  []string{"one", "two"},
		intCh:    make(chan int, 1),
	}
	g.stage(p2)
	for i := 0; i < 4; i++ {
		gMainIteration()
	}
	g.cardClicked(p2.id, 1)
	select {
	case v := <-p2.intCh:
		if v != 1 {
			t.Fatalf("cardClicked delivered %d, want 1", v)
		}
	default:
		t.Fatal("cardClicked did not deliver the answer")
	}

	call(gtkFn.gtkWindowDestroy, g.pillWin)
	call(gtkFn.gtkWindowDestroy, g.win)
	for i := 0; i < 4; i++ {
		gMainIteration()
	}
}
