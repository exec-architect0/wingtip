//go:build gtk

package ui

import (
	"os"
	"strings"
	"testing"
	"time"
)

// TestGTKSmoke builds the real chat window under a real GTK4 stack and
// pumps the main context. It needs a display (Xvfb counts); without one
// it skips, because there is nothing this test can say about a machine
// that cannot open one at all. fakeAgent lets the smoke test run the
// poller (which normally needs Serve to have wired the agent).
type fakeAgent struct{}

func (fakeAgent) Submit(string)    {}
func (fakeAgent) Interrupt(string) {}
func (fakeAgent) Pause()           {}
func (fakeAgent) Resume()          {}
func (fakeAgent) StopTask()        {}
func (fakeAgent) Active() bool     { return false }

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
	// the e2e-style plain-text mirror: assert the conversation content
	logPath := t.TempDir() + "/transcript.log"
	if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err != nil {
		t.Fatal(err)
	} else {
		g.transcriptLog = f
	}
	g.build()
	gTimeoutAdd(50, g.cbPoll, 0)

	// THE conversation: user message, model reply, action, notice,
	// outcome — the exact lines the silence bug made invisible
	g.UserSaid("can you see my screen?")
	g.Say("yes — I can see your screen")
	g.Action("/C 250 250", true)
	g.NoticeLine("model failed (timeout) — retrying 1/3")
	g.Outcome(true, "done")
	g.SetStatus("listening")
	// give the 50 ms poller wall-clock time to fire, then pump
	time.Sleep(150 * time.Millisecond)
	for i := 0; i < 6; i++ {
		gMainIteration()
	}

	got, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"You: can you see my screen?",
		"wingtip: yes — I can see your screen",
		"· /C 250 250",
		"· model failed (timeout) — retrying 1/3",
		"✓ done",
		"[status] listening",
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("conversation missing %q; got:\n%s", want, got)
		}
	}

	// the pause toggle: ONE button flipping with the agent's state — the
	// audit caught Pause and Resume shown side by side, which reads as
	// two buttons where at most one can ever do anything
	if got := goString(call(gtkFn.gtkButtonGetLabel, g.toggle)); got != "Pause" {
		t.Errorf("toggle label = %q, want Pause", got)
	}
	g.SetPaused(true)
	time.Sleep(60 * time.Millisecond)
	for i := 0; i < 4; i++ {
		gMainIteration()
	}
	if got := goString(call(gtkFn.gtkButtonGetLabel, g.toggle)); got != "Resume" {
		t.Errorf("paused label = %q, want Resume", got)
	}
	g.SetPaused(false)
	time.Sleep(60 * time.Millisecond)
	for i := 0; i < 4; i++ {
		gMainIteration()
	}
	if got := goString(call(gtkFn.gtkButtonGetLabel, g.toggle)); got != "Pause" {
		t.Errorf("resumed label = %q, want Pause", got)
	}

	// the status header renders its state dot as Pango markup; get_text
	// strips the markup, so assert on the visible words
	if got := goString(call(gtkFn.gtkLabelGetText, g.statusLbl)); !strings.Contains(got, "listening") {
		t.Errorf("status label = %q, want it to read listening", got)
	}

	// prompts: cards build, resolve, and deliver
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

	call(gtkFn.gtkWindowDestroy, g.win)
	for i := 0; i < 4; i++ {
		gMainIteration()
	}
}
