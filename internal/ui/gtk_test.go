//go:build gtk

package ui

import (
	"os"
	"testing"
	"time"
)

// TestGTKSmoke builds the real chat window and the pill under a real
// GTK4 stack and pumps the main context a few times. It needs a display
// (Xvfb counts); without one it skips, because there is nothing this
// test can say about a machine that cannot open one at all.
// fakeAgent lets the smoke test run the poller (which normally needs
// Serve to have wired the agent).
type fakeAgent struct{}

func (fakeAgent) Submit(string)    {}
func (fakeAgent) Interrupt(string) {}
func (fakeAgent) Pause()           {}
func (fakeAgent) Resume()          {}
func (fakeAgent) StopTask()        {}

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
	g.agent = fakeAgent{}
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

	// the step checklist: a task with two executed steps and one
	// observed-only one renders rows and stays hidden until then
	if call(gtkFn.gtkWidgetGetVisible, g.stepBox) != 0 {
		t.Fatal("step panel must be hidden before a task starts")
	}
	g.BeginTask("open the project notes")
	g.AddStep(1, "/C 500 400", true)
	g.AddStep(2, "/S notes.txt", true)
	g.AddStep(3, "/M 100 200", false)
	// rendering happens in the 50 ms poller: give the timeout source
	// wall-clock time to fire, then pump
	time.Sleep(150 * time.Millisecond)
	for i := 0; i < 4; i++ {
		gMainIteration()
	}
	if call(gtkFn.gtkWidgetGetVisible, g.stepBox) == 0 {
		t.Fatal("step panel must be visible once a task runs")
	}
	if len(g.stepRows) != 3 {
		t.Fatalf("step rows = %d, want 3", len(g.stepRows))
	}
	g.EndTask("done: 3 steps", false)
	time.Sleep(150 * time.Millisecond)
	for i := 0; i < 4; i++ {
		gMainIteration()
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
