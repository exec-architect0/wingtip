//go:build gtk

package ui

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// GTKFrontend is the native chat window: a transcript, an input entry,
// pause/resume/stop, choice cards (/Q), command confirmations (/X) and
// a small status pill window. It speaks the same front-end contract as
// the terminal UI, so the agent cannot tell them apart.
//
// All GTK calls happen on the OS thread that runs Serve; the agent and
// the voice stack talk to it through mutex-guarded queues that the
// 50 ms poller drains.
type GTKFrontend struct {
	mu     sync.Mutex
	lines  []string // transcript lines waiting to be printed
	pill   string   // one-line status waiting for the pill
	staged *prompt  // a prompt waiting for its cards to be built
	shown  *prompt  // the prompt whose cards are on screen
	byID   map[uint64]*prompt
	nextID uint64

	// the running task's step checklist, rendered into the step panel
	taskObjective string
	taskSteps     []stepRow
	taskDone      string // "" while the task runs, else the outcome line
	taskFailed    bool
	stepsDirty    bool

	agent agentAPI // set by Serve

	// ctx cancellation must reach the GTK thread even when it fires
	// before g_main_loop_run (an early quit is then a no-op)
	canceled atomic.Bool

	// widget handles, only touched from the GTK thread
	win, pillWin, box, actionBox, entryBox,
	view, buffer, entry, status, pillLabel, loop uintptr
	stepBox, stepTitle, stepList uintptr
	cards                        []uintptr // widgets of the current card row
	stepRows                     []uintptr // widgets of the current step rows

	// single-registration C callbacks (NewCallback never frees)
	cbPoll, cbActivate, cbCard, cbPause,
	cbResume, cbStop, cbDestroy uintptr
}

// stepRow is one executed (or observed-only) step of the running task.
type stepRow struct {
	index    int
	action   string
	executed bool
}

// agentAPI is the slice of *agent.Agent the front end needs; it lives
// here (not as a direct dependency) so ui keeps building without the
// agent package.
type agentAPI interface {
	Submit(text string)
	Interrupt(text string)
	Pause()
	Resume()
	StopTask()
}

// NewGTKFrontend checks that the GTK4 stack is loadable on this
// machine. Serve still must run on the main thread.
func NewGTKFrontend() (*GTKFrontend, error) {
	if err := loadGTK(); err != nil {
		return nil, err
	}
	g := &GTKFrontend{byID: map[uint64]*prompt{}}
	g.registerCallbacks()
	return g, nil
}

// prompt is one pending confirmation or choice card.
type prompt struct {
	id       uint64
	confirm  bool // /X confirmation when true, /Q choice when false
	question string
	command  string
	risk     string
	options  []string
	boolCh   chan bool
	intCh    chan int
	resolved atomic.Bool
}

// registerCallbacks creates the C callbacks once. Their bodies must not
// block and must never panic (a panic inside a purego callback takes
// the process down).
func (g *GTKFrontend) registerCallbacks() {
	g.cbPoll = purego.NewCallback(func(data uintptr) uintptr {
		if g.agent != nil {
			g.poll()
		}
		return 1
	})
	g.cbActivate = purego.NewCallback(func(widget, data uintptr) {
		if g.agent == nil {
			return
		}
		g.entryActivated()
	})
	g.cbCard = purego.NewCallback(func(widget, data uintptr) {
		if g.agent == nil {
			return
		}
		g.cardClicked(uint64(data>>32), int(data&0xffffffff))
	})
	g.cbPause = purego.NewCallback(func(widget, data uintptr) { g.agent.Pause() })
	g.cbResume = purego.NewCallback(func(widget, data uintptr) { g.agent.Resume() })
	g.cbStop = purego.NewCallback(func(widget, data uintptr) { g.agent.StopTask() })
	g.cbDestroy = purego.NewCallback(func(widget, data uintptr) {
		if g.loop != 0 { // zero until Serve creates the loop
			call(fnGMainLoopQuit, g.loop)
		}
	})
}

// Serve wires the agent, builds the windows and runs the GTK main loop.
// It returns when the user closes the chat window or ctx ends.
func (g *GTKFrontend) Serve(ctx context.Context, ag agentAPI) error {
	// GTK requires every API call on the thread that ran gtk_init; a
	// purego goroutine migrates between FFI calls unless pinned.
	runtime.LockOSThread()
	g.agent = ag
	g.canceled.Store(false)
	// The thread that initializes GTK must be the one that runs the
	// main loop; every other method only queues.
	if !gtkInitCheck() {
		return fmt.Errorf("gtk cannot open the display")
	}
	g.loop = call(fnGMainLoopNew, 0, 0) // default context, not running yet
	threadOK := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			// a quit before the loop runs is a no-op, so also raise the
			// flag: the 50 ms poller (once the loop turns) quits it itself
			g.canceled.Store(true)
			call(fnGMainLoopQuit, g.loop) // thread-safe wake-up
		case <-threadOK:
		}
	}()
	defer close(threadOK)

	g.build()
	gTimeoutAdd(50, g.cbPoll, 0)
	call(gtkFn.gtkWindowPresent, g.win) // the chat takes focus
	// the pill is only mapped, never presented: it must not raise
	// itself over the user's work or steal the keyboard
	call(gtkFn.gtkWidgetSetVisible, g.pillWin, 1)
	call(fnGMainLoopRun, g.loop)
	return nil
}

// build lays out the chat window and the pill. Only called from the
// GTK thread inside Serve.
func (g *GTKFrontend) build() {
	// gtk_window_new takes no arguments in GTK4
	g.win = call(gtkFn.gtkWindowNew)
	withCStr("wingtip", func(s uintptr) { call(gtkFn.gtkWindowSetTitle, g.win, s) })
	call(gtkFn.gtkWindowSetDefaultSize, g.win, 640, 520)

	g.box = call(gtkFn.gtkBoxNew, gtkOrientVertical, 8)
	call(gtkFn.gtkWidgetSetMarginStart, g.box, 10)
	call(gtkFn.gtkWidgetSetMarginEnd, g.box, 10)
	call(gtkFn.gtkWidgetSetMarginTop, g.box, 10)
	call(gtkFn.gtkWidgetSetMarginBottom, g.box, 10)

	// status row + controls
	controls := call(gtkFn.gtkBoxNew, 0, 8) // horizontal
	g.status = call(gtkFn.gtkLabelNew, 0)
	// left-justify: halign is the widget-level, integer-argument twin
	// of gtk_label_set_xalign — the label setter takes a C float, which
	// cannot be passed through the integer-only purego calling helper
	call(gtkFn.gtkWidgetSetHalign, g.status, gtkAlignStart)
	call(gtkFn.gtkWidgetSetHexpand, g.status, 1)
	call(gtkFn.gtkBoxAppend, controls, g.status)
	g.addControl(controls, "Pause", g.cbPause)
	g.addControl(controls, "Resume", g.cbResume)
	g.addControl(controls, "Stop", g.cbStop)
	call(gtkFn.gtkBoxAppend, g.box, controls)

	// transcript
	g.view = call(gtkFn.gtkTextViewNew)
	call(gtkFn.gtkTextViewSetEditable, g.view, 0)
	call(gtkFn.gtkTextViewSetCursorVisible, g.view, 0)
	call(gtkFn.gtkTextViewSetWrapMode, g.view, gtkWrapWord)
	g.buffer = call(gtkFn.gtkTextViewGetBuffer, g.view)
	scroll := call(gtkFn.gtkScrolledWindowNew)
	call(gtkFn.gtkWidgetSetVexpand, scroll, 1)
	call(gtkFn.gtkScrolledWindowSetChild, scroll, g.view)
	call(gtkFn.gtkBoxAppend, g.box, scroll)

	// the step checklist: a dedicated panel (not transcript lines) that
	// accumulates the current task's steps with their state, capped at a
	// few rows and hidden until a task starts
	g.stepBox = call(gtkFn.gtkBoxNew, gtkOrientVertical, 4)
	call(gtkFn.gtkWidgetSetMarginTop, g.stepBox, 2)
	g.stepTitle = call(gtkFn.gtkLabelNew, 0)
	call(gtkFn.gtkWidgetSetHalign, g.stepTitle, gtkAlignStart)
	withCStr("heading", func(s uintptr) { call(gtkFn.gtkWidgetAddCssClass, g.stepTitle, s) })
	call(gtkFn.gtkBoxAppend, g.stepBox, g.stepTitle)
	stepScroll := call(gtkFn.gtkScrolledWindowNew)
	call(gtkFn.gtkScrolledWindowSetMaxContentHeight, stepScroll, 144)
	call(gtkFn.gtkScrolledWindowSetPropagateNaturalHeight, stepScroll, 1)
	call(gtkFn.gtkWidgetSetVexpand, stepScroll, 0)
	g.stepList = call(gtkFn.gtkListBoxNew)
	call(gtkFn.gtkScrolledWindowSetChild, stepScroll, g.stepList)
	call(gtkFn.gtkBoxAppend, g.stepBox, stepScroll)
	call(gtkFn.gtkBoxAppend, g.box, g.stepBox)
	call(gtkFn.gtkWidgetSetVisible, g.stepBox, 0) // until a task starts

	// choice cards / confirmations land here
	g.actionBox = call(gtkFn.gtkBoxNew, gtkOrientVertical, 4)
	call(gtkFn.gtkBoxAppend, g.box, g.actionBox)

	// input row
	g.entryBox = call(gtkFn.gtkBoxNew, 0, 8)
	g.entry = call(gtkFn.gtkEntryNew)
	call(gtkFn.gtkWidgetSetHexpand, g.entry, 1)
	withCStr("Type a task…", func(s uintptr) {
		call(gtkFn.gtkEntrySetPlaceholder, g.entry, s)
	})
	signalConnect(g.entry, "activate", g.cbActivate, 0)
	call(gtkFn.gtkBoxAppend, g.entryBox, g.entry)
	call(gtkFn.gtkBoxAppend, g.box, g.entryBox)

	call(gtkFn.gtkWindowSetChild, g.win, g.box)
	signalConnect(g.win, "destroy", g.cbDestroy, 0)

	// the pill: a tiny undecorated status window, kept in the chat's
	// layer and out of the keyboard's way. On Wayland (xdg-shell has
	// no keep-above) making it transient to the chat window is what
	// keeps compositors like KDE Plasma 6 from burying an unrelated
	// top-level under everything; GTK ≥ 4.14 additionally lets it map
	// without being focusable, so it never takes the keyboard.
	g.pillWin = call(gtkFn.gtkWindowNew)
	withCStr("wingtip pill", func(s uintptr) { call(gtkFn.gtkWindowSetTitle, g.pillWin, s) })
	call(gtkFn.gtkWindowSetDefaultSize, g.pillWin, 220, 44)
	call(gtkFn.gtkWindowSetDecorated, g.pillWin, 0)
	call(gtkFn.gtkWindowSetResizable, g.pillWin, 0)
	call(gtkFn.gtkWindowSetTransientFor, g.pillWin, g.win)
	if gtkFn.gtkWindowSetFocusable != 0 {
		call(gtkFn.gtkWindowSetFocusable, g.pillWin, 0)
	}
	g.pillLabel = call(gtkFn.gtkLabelNew, 0)
	call(gtkFn.gtkWidgetSetHalign, g.pillLabel, gtkAlignStart)
	call(gtkFn.gtkWidgetSetMarginStart, g.pillLabel, 10)
	call(gtkFn.gtkWidgetSetMarginEnd, g.pillLabel, 10)
	call(gtkFn.gtkWidgetSetMarginTop, g.pillLabel, 10)
	call(gtkFn.gtkWidgetSetMarginBottom, g.pillLabel, 10)
	call(gtkFn.gtkWindowSetChild, g.pillWin, g.pillLabel)
}

func (g *GTKFrontend) addControl(box uintptr, label string, cb uintptr) {
	withCStr(label, func(s uintptr) {
		b := call(gtkFn.gtkButtonNewWithLabel, s)
		call(gtkFn.gtkBoxAppend, box, b)
		signalConnect(b, "clicked", cb, 0)
	})
}

// ---- front-end contract (called from the agent goroutines) ----------

// Confirm shows the command and its risk with Run / Cancel cards; a
// closed context or a two minute timeout denies it.
func (g *GTKFrontend) Confirm(ctx context.Context, command string, risk string) bool {
	p := &prompt{confirm: true, command: command, risk: risk, boolCh: make(chan bool, 1)}
	g.stage(p)
	defer p.resolved.Store(true)
	select {
	case v := <-p.boolCh:
		return v
	case <-ctx.Done():
		return false
	case <-time.After(2 * time.Minute):
		return false
	}
}

// Ask shows the question with one card per option; the answer is an
// option or its number. Timeout / cancellation return no answer.
func (g *GTKFrontend) Ask(ctx context.Context, question string, options []string) (int, bool) {
	p := &prompt{question: question, options: options, intCh: make(chan int, 1)}
	g.stage(p)
	defer p.resolved.Store(true)
	select {
	case v := <-p.intCh:
		return v, true
	case <-ctx.Done():
		return -1, false
	case <-time.After(5 * time.Minute):
		return -1, false
	}
}

func (g *GTKFrontend) stage(p *prompt) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.staged != nil {
		// the superseded prompt's Confirm would hang to its 2-minute
		// timeout and its byID entry never got deleted: unblock it
		// (nil channels never select — the default covers them) and
		// drop it now
		select {
		case g.staged.boolCh <- false:
		default:
		}
		select {
		case g.staged.intCh <- -1:
		default:
		}
		delete(g.byID, g.staged.id)
	}
	g.nextID++
	p.id = g.nextID
	g.byID[p.id] = p
	g.staged = p
}

// Print appends a transcript line from any goroutine.
func (g *GTKFrontend) Print(line string) {
	g.mu.Lock()
	g.lines = append(g.lines, line)
	g.mu.Unlock()
}

// SetPill replaces the pill text from any goroutine.
func (g *GTKFrontend) SetPill(text string) {
	g.mu.Lock()
	g.pill = text
	g.mu.Unlock()
}

// BeginTask resets the step checklist for a new objective and shows the
// step panel. Called from the bus feed goroutine.
func (g *GTKFrontend) BeginTask(objective string) {
	g.mu.Lock()
	g.taskObjective = objective
	g.taskSteps = nil
	g.taskDone = ""
	g.taskFailed = false
	g.stepsDirty = true
	g.mu.Unlock()
}

// AddStep appends one step of the running task: executed steps carry a
// check, observed-only ones a dash.
func (g *GTKFrontend) AddStep(index int, action string, executed bool) {
	g.mu.Lock()
	g.taskSteps = append(g.taskSteps, stepRow{index: index, action: action, executed: executed})
	g.stepsDirty = true
	g.mu.Unlock()
}

// EndTask stamps the outcome onto the checklist; the list stays up for
// review until the next task begins.
func (g *GTKFrontend) EndTask(summary string, failed bool) {
	g.mu.Lock()
	g.taskDone = summary
	g.taskFailed = failed
	g.stepsDirty = true
	g.mu.Unlock()
}

// ---- GTK thread ----------------------------------------------------

// poll drains the queues and refreshes the widgets; it runs on the GTK
// thread every 50 ms.
func (g *GTKFrontend) poll() {
	if g.canceled.Load() {
		// ctx ended before or while the loop runs: end it from inside
		call(fnGMainLoopQuit, g.loop)
		return
	}
	g.mu.Lock()
	lines := g.lines
	g.lines = nil
	pill := g.pill
	g.pill = ""
	staged := g.staged
	g.staged = nil
	stepsDirty := g.stepsDirty
	g.stepsDirty = false
	objective, steps, done, failed := g.taskObjective, g.taskSteps, g.taskDone, g.taskFailed
	g.mu.Unlock()

	for _, l := range lines {
		g.appendLine(l)
	}
	if stepsDirty {
		g.renderSteps(objective, steps, done, failed)
	}
	if pill != "" {
		withCStr(pill, func(s uintptr) {
			call(gtkFn.gtkLabelSetText, g.pillLabel, s)
			call(gtkFn.gtkLabelSetText, g.status, s)
		})
	}
	if staged != nil {
		g.clearCards()
		g.buildCards(staged)
		g.mu.Lock()
		g.shown = staged
		g.mu.Unlock()
	} else {
		g.mu.Lock()
		shown := g.shown
		g.mu.Unlock()
		if shown != nil && shown.resolved.Load() {
			g.clearCards()
			g.mu.Lock()
			g.shown = nil
			delete(g.byID, shown.id)
			g.mu.Unlock()
		}
	}
}

// renderSteps rebuilds the step panel contents (only on the GTK thread,
// only when the model changed).
func (g *GTKFrontend) renderSteps(objective string, steps []stepRow, done string, failed bool) {
	if objective == "" {
		call(gtkFn.gtkWidgetSetVisible, g.stepBox, 0)
		return
	}
	title := "Steps — " + objective
	if done != "" {
		mark := "✓"
		if failed {
			mark = "✗"
		}
		title = title + "  " + mark + " " + done
	}
	withCStr(title, func(s uintptr) { call(gtkFn.gtkLabelSetText, g.stepTitle, s) })

	// rows are rebuilt (tasks have few steps; correctness beats diffing)
	for _, w := range g.stepRows {
		call(gtkFn.gtkListBoxRemove, g.stepList, w)
	}
	g.stepRows = nil
	for _, st := range steps {
		mark := "✓"
		if !st.executed {
			mark = "–"
		}
		text := fmt.Sprintf("  %s  %d. %s", mark, st.index, st.action)
		withCStr(text, func(s uintptr) {
			row := call(gtkFn.gtkLabelNew, s)
			call(gtkFn.gtkWidgetSetHalign, row, gtkAlignStart)
			call(gtkFn.gtkListBoxAppend, g.stepList, row)
			g.stepRows = append(g.stepRows, row)
		})
	}
	call(gtkFn.gtkWidgetSetVisible, g.stepBox, 1)
}

// appendLine writes one line into the transcript and scrolls down.
func (g *GTKFrontend) appendLine(line string) {
	var iter [24]uint64 // GtkTextIter by value; 24 words is ample headroom
	iterAddr := uintptr(unsafe.Pointer(&iter[0]))
	call(gtkFn.gtkTextBufferGetEndIter, g.buffer, iterAddr)
	withCStr(line+"\n", func(s uintptr) {
		// len+1: the NUL-terminated string carries the newline — cutting
		// it turned the whole transcript into one run-on line
		call(gtkFn.gtkTextBufferInsert, g.buffer, iterAddr, s, uintptr(len(line)+1))
	})
	mark := call(gtkFn.gtkTextBufferGetInsert, g.buffer)
	call(gtkFn.gtkTextViewScrollMarkOnscreen, g.view, mark)
}

// buildCards lays out the current prompt: a heading plus one button
// per choice, or the command + Run/Cancel for a confirmation.
func (g *GTKFrontend) buildCards(p *prompt) {
	heading := call(gtkFn.gtkLabelNew, 0)
	call(gtkFn.gtkWidgetSetHalign, heading, gtkAlignStart)
	text := p.question
	if p.confirm {
		text = fmt.Sprintf("Run command? %s  (risk: %s)", p.command, p.risk)
	}
	withCStr(text, func(s uintptr) { call(gtkFn.gtkLabelSetText, heading, s) })
	call(gtkFn.gtkBoxAppend, g.actionBox, heading)
	g.cards = append(g.cards, heading)

	if p.confirm {
		g.addCard(p, 0, "Run")
		g.addCard(p, 1, "Cancel")
		return
	}
	for i, opt := range p.options {
		g.addCard(p, i, opt)
	}
}

// addCard creates one choice button. The prompt id and the option index
// travel through the signal's user data.
func (g *GTKFrontend) addCard(p *prompt, index int, label string) {
	withCStr(label, func(s uintptr) {
		b := call(gtkFn.gtkButtonNewWithLabel, s)
		call(gtkFn.gtkWidgetSetHexpand, b, 1)
		call(gtkFn.gtkBoxAppend, g.actionBox, b)
		signalConnect(b, "clicked", g.cbCard, uintptr(p.id)<<32|uintptr(uint32(index)))
		g.cards = append(g.cards, b)
	})
}

// clearCards removes the previous card row (GtkBox children are
// unparented one at a time; gtk_box_remove is gtk_box_append's pair).
func (g *GTKFrontend) clearCards() {
	for _, w := range g.cards {
		call(gtkFn.gtkBoxRemove, g.actionBox, w)
	}
	g.cards = nil
}

// cardClicked answers a prompt from its card; user data packs the
// prompt id and the option index.
func (g *GTKFrontend) cardClicked(id uint64, index int) {
	g.mu.Lock()
	p := g.byID[id]
	g.mu.Unlock()
	if p == nil || p.resolved.Load() {
		return
	}
	p.resolved.Store(true)
	if p.confirm {
		select {
		case p.boolCh <- index == 0: // 0 = Run, 1 = Cancel
		default:
		}
	} else {
		select {
		case p.intCh <- index:
		default:
		}
	}
	g.clearCards()
	g.mu.Lock()
	if g.shown == p {
		g.shown = nil
	}
	delete(g.byID, id)
	g.mu.Unlock()
}

// entryActivated handles Enter in the input row: while a prompt waits
// the text answers it, otherwise it is a task (or a control command).
func (g *GTKFrontend) entryActivated() {
	text := goString(call(gtkFn.gtkEditableGetText, g.entry))
	// clear with an empty string, never NULL: gtk_editable_set_text is
	// g_return_if_fail(text != NULL) and a NULL leaves the typed text
	// in the entry (double submit) plus a Gtk-CRITICAL on stderr
	withCStr("", func(s uintptr) { call(gtkFn.gtkEditableSetText, g.entry, s) })
	if text == "" {
		return
	}
	g.mu.Lock()
	p := g.shown
	g.mu.Unlock()
	if p != nil && !p.resolved.Load() {
		g.answerPrompt(p, text)
		return
	}
	switch text {
	case ":stop":
		g.agent.StopTask()
	case ":pause":
		g.agent.Pause()
	case ":resume":
		g.agent.Resume()
	default:
		g.Print("you> " + text)
		g.agent.Submit(text)
	}
}

// answerPrompt routes typed text into a waiting prompt, mirroring the
// terminal front end's matching rules.
func (g *GTKFrontend) answerPrompt(p *prompt, text string) {
	if p.confirm {
		p.resolved.Store(true)
		select {
		case p.boolCh <- text == "y" || text == "Y" || text == "yes":
		default:
		}
		g.clearCards()
		return
	}
	if idx, ok := MatchOption(text, p.options); ok {
		p.resolved.Store(true)
		select {
		case p.intCh <- idx:
		default:
		}
		g.clearCards()
		return
	}
	// not a valid choice: keep the cards, tell the user
	g.Print(fmt.Sprintf("  (not an option: %q — click a card, or type its text/number)", text))
}
