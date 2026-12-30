//go:build gtk

package ui

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/exec-architect0/wingtip/internal/x11"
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
	g.SetStatus("ready")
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
		"[status] ready",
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
	if got := goString(call(gtkFn.gtkLabelGetText, g.statusLbl)); !strings.Contains(got, "ready") {
		t.Errorf("status label = %q, want it to read ready", got)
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

// TestGTKConfirmAnsweredByEntry pins the phase-D path: a CONFIRM card
// is staged (a /X shell gate), the user types "y" into the entry and
// presses Return, and the confirmation must resolve APPROVE — the typed
// answer must never fall through to Submit and steer the task instead.
func TestGTKConfirmAnsweredByEntry(t *testing.T) {
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		t.Skip("no display")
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

	p := &prompt{
		confirm: true,
		command: "touch /tmp/x",
		risk:    "write",
		boolCh:  make(chan bool, 1),
	}
	g.stage(p)
	// the poller fires on the 50 ms tick: give it wall-clock time,
	// then pump (the card is built on the GTK thread by the poller)
	time.Sleep(200 * time.Millisecond)
	for i := 0; i < 8; i++ {
		gMainIteration()
	}
	g.mu.Lock()
	shown := g.shown
	g.mu.Unlock()
	if shown != p {
		t.Fatal("the staged confirm prompt never became the shown prompt — the poller never picked it up")
	}
	if got := goString(call(gtkFn.gtkEditableGetText, g.entry)); got != "" {
		t.Fatalf("entry = %q, want empty", got)
	}
	// the card is on screen; type the answer the way a user does
	withCStr("y", func(s uintptr) { call(gtkFn.gtkEditableSetText, g.entry, s) })
	g.entryActivated()
	select {
	case v := <-p.boolCh:
		if !v {
			t.Fatal("the typed y DENIED the confirmation — the answer was misrouted")
		}
	default:
		t.Fatal("the typed y never reached the confirm prompt")
	}
	call(gtkFn.gtkWindowDestroy, g.win)
	for i := 0; i < 4; i++ {
		gMainIteration()
	}
}

// TestSelfInputRecordsWindowClick pins the takeover correlation's GTK
// side: a REAL click delivered by XTEST through the X server onto the
// conversation area must timestamp LastSelfInput. This is the unit form
// of the daily-use phase-I pin — a click on wingtip's own window is
// interaction, not a desktop grab ("clicking the window pauses the
// agent. why?"). The first version of the correlation wired window-level
// controllers in the default BUBBLE phase, where the text view claims
// every click before the window ever sees it — the guard then paused on
// its own window, exactly the report. Capture phase fixed it; this test
// is why it can never come back.
func TestSelfInputRecordsWindowClick(t *testing.T) {
	if os.Getenv("DISPLAY") == "" {
		t.Skip("no X display: the self-input test clicks through XTEST")
	}
	g, err := NewGTKFrontend()
	if err != nil {
		t.Skipf("gtk stack unavailable: %v", err)
	}
	if !gtkInitCheck() {
		t.Skip("gtk cannot open the display")
	}
	conn, err := x11.Connect("")
	if err != nil {
		t.Skipf("no X server for XTEST: %v", err)
	}
	defer conn.Close()
	actor, err := x11.NewActor(conn)
	if err != nil {
		t.Skipf("no XTEST extension: %v", err)
	}

	g.agent = fakeAgent{}
	g.build()
	gTimeoutAdd(50, g.cbPoll, 0)
	// map the window exactly like Serve does — an unpresented window
	// receives no events at all, and a click into nothing records
	// nothing
	call(gtkFn.gtkWindowPresent, g.win)
	sw, sh := 0, 0
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for i := 0; i < 4; i++ {
			gMainIteration()
		}
		if w, h := actorScreen(conn); w > 0 {
			sw, sh = w, h
			// a couple of poller ticks for layout to settle
			time.Sleep(150 * time.Millisecond)
			for i := 0; i < 4; i++ {
				gMainIteration()
			}
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if sw == 0 {
		t.Fatal("the X server never reported a screen size")
	}

	// click the conversation area: the window sits at the head of the
	// root's stack at 0,0, 760x640 — its center in normalized 0..1000
	if err := actor.Click(380*1000/sw, 300*1000/sh); err != nil {
		t.Fatalf("XTEST click: %v", err)
	}
	// the click must round-trip through the X server into GTK
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for i := 0; i < 4; i++ {
			gMainIteration()
		}
		if _, ok := g.LastSelfInput(); ok {
			call(gtkFn.gtkWindowDestroy, g.win)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	call(gtkFn.gtkWindowDestroy, g.win)
	t.Fatal("a real click on the window never reached LastSelfInput — the takeover guard would pause on wingtip's own window")
}

// actorScreen returns the X screen size (0,0 when unreachable).
func actorScreen(conn *x11.Conn) (int, int) {
	w, h := conn.Size()
	if w <= 0 || h <= 0 {
		return 0, 0
	}
	return w, h
}
