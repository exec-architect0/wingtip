//go:build gtk

package ui

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// GTKFrontend is the native chat window: a conversation, a status
// header, an input row with a Send button, choice cards (/Q), command
// confirmations (/X). It speaks the same front-end contract as the
// terminal UI, so the agent cannot tell them apart.
//
// The layout was redesigned after a user audit: ONE window (the old
// floating status pill confused more than it helped), a conversation
// as the single source of truth (the old separate step panel
// duplicated transcript lines and ate vertical space), the model's
// replies IN the conversation (they once reached only a transient
// tooltip), and a live status line so a slow model turn shows
// "thinking…" instead of a dead-looking window.
//
// All GTK calls happen on the OS thread that runs Serve; the agent and
// the voice stack talk to it through mutex-guarded queues that the
// 50 ms poller drains.
type GTKFrontend struct {
	mu     sync.Mutex
	lines  []line  // transcript lines waiting to be printed
	status string  // status-bar text waiting to be rendered
	staged *prompt // a prompt waiting for its cards to be built
	shown  *prompt // the prompt whose cards are on screen
	byID   map[uint64]*prompt
	nextID uint64

	agent agentAPI // set by Serve

	// ctx cancellation must reach the GTK thread even when it fires
	// before g_main_loop_run (an early quit is then a no-op)
	canceled atomic.Bool

	// widget handles, only touched from the GTK thread
	win, box, header, actionBox, entryBox,
	view, buffer, entry, statusLbl, send, loop, toggle uintptr
	cards      []uintptr // widgets of the current card row
	lastToggle string    // the label the toggle button currently reads

	// the pause toggle's state: the bus events (Paused/Resumed) are the
	// single source of truth — the click, a typed :pause and a spoken
	// command all land there — and the poller reconciles the button
	// label with it every tick
	paused atomic.Bool

	// dead marks the window destroyed: the poller's timeout source
	// outlives the window (g_timeout_add has no removal wired anywhere),
	// and a poller that keeps building cards and flipping labels on
	// DESTROYED widgets corrupts GTK for every window created later in
	// the same process — the gtk test suite crashed with SIGSEGV at the
	// next gtk_window_new exactly this way. After destroy, the poller
	// must no-op forever.
	dead atomic.Bool

	// selfClick/selfKey timestamp the last click / key press that landed
	// on THIS window (via GTK controllers). The takeover guard correlates
	// its raw evdev events against them: input on wingtip's own UI is
	// interaction, not a desktop grab — clicking the chat window used to
	// pause the agent, which read as the agent fighting its own user.
	selfClick atomic.Int64 // unix nanos
	selfKey   atomic.Int64

	// transcriptLog, when set (WINGTIP_GTK_TRANSCRIPT_LOG), receives
	// every line the user sees, in plain text — the e2e harness asserts
	// the conversation from it
	transcriptLog *os.File

	// single-registration C callbacks (NewCallback never frees)
	cbPoll, cbActivate, cbCard, cbToggle,
	cbStop, cbDestroy, cbSend, cbSelfClick, cbSelfKey uintptr
}

// line is one conversation line: Pango markup for the window plus the
// plain text for the transcript log.
type line struct {
	markup string
	plain  string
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
	Active() bool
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
		if g.dead.Load() {
			return 1 // the window is destroyed: never touch a widget again
		}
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
	// ONE toggle, not two buttons: the audit (rightly) asked why Pause
	// and Resume are both visible when only one of them can ever do
	// anything. The click flips the agent the way the label reads; the
	// label itself follows the agent's Paused/Resumed events.
	g.cbToggle = purego.NewCallback(func(widget, data uintptr) {
		if g.agent == nil {
			return
		}
		if g.paused.Load() {
			g.agent.Resume()
			return
		}
		// pausing with no task running is a no-op: the signal would be
		// dropped by the agent and the button would never flip — which
		// reads as a dead button. Say so instead.
		if !g.agent.Active() {
			g.NoticeLine("nothing to pause — no task is running")
			return
		}
		g.agent.Pause()
	})
	g.cbStop = purego.NewCallback(func(widget, data uintptr) { g.agent.StopTask() })
	g.cbSend = purego.NewCallback(func(widget, data uintptr) {
		if g.agent == nil {
			return
		}
		g.entryActivated()
	})
	g.cbDestroy = purego.NewCallback(func(widget, data uintptr) {
		g.dead.Store(true) // the poller must no-op from here on
		if g.loop != 0 {   // zero until Serve creates the loop
			call(fnGMainLoopQuit, g.loop)
		}
	})
	// self-input timestamps: GTK fires these the moment a click / key
	// lands anywhere on the chat window. The takeover guard compares
	// them against its raw evdev events (which arrive a few dozen
	// milliseconds EARLIER — the kernel read beats the compositor round
	// trip), so the correlation window looks backward from the guard's
	// side.
	g.cbSelfClick = purego.NewCallback(func(gesture, n, x, y uintptr) uintptr {
		g.selfClick.Store(time.Now().UnixNano())
		return 0 // gesture "pressed" has no return value; harmless
	})
	g.cbSelfKey = purego.NewCallback(func(ctrl, keyval, keycode, mods uintptr) uintptr {
		g.selfKey.Store(time.Now().UnixNano())
		// GTK4 key-pressed: TRUE = handled = STOP. The timestamp is all
		// we want — the key must still reach the child widgets (the
		// entry), so return FALSE (propagate) or capture phase would eat
		// every keystroke.
		return 0
	})
}

// Serve wires the agent, builds the window and runs the GTK main loop.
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
	g.openTranscriptLog()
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
	call(fnGMainLoopRun, g.loop)
	return nil
}

// openTranscriptLog attaches the plain-text mirror the e2e harness
// asserts on (WINGTIP_GTK_TRANSCRIPT_LOG).
func (g *GTKFrontend) openTranscriptLog() {
	if p := os.Getenv("WINGTIP_GTK_TRANSCRIPT_LOG"); p != "" {
		if f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			g.transcriptLog = f
		}
	}
}

// chatCSS is the window's stylesheet. Only typography, spacing and
// theme-RELATIVE tints are set — fixed colors would fight the user's
// system theme (the previous default-theme look was half of the
// "ugly" report).
const chatCSS = `
window { padding: 0px; }
.status-header { padding: 6px 10px; border-bottom: 1px solid alpha(currentColor, 0.12); }
.status-label { font-weight: bold; }
.conversation { border-radius: 10px; padding: 10px; background: alpha(currentColor, 0.04); }
.conversation text { font-size: 105%; }
cards button { padding: 6px 14px; }
entry { border-radius: 8px; }
entry text { padding: 8px 10px; }
.send-button { padding: 8px 18px; }
.header-button { padding: 4px 12px; }
`

// build lays out the chat window. Only called from the GTK thread
// inside Serve.
func (g *GTKFrontend) build() {
	// gtk_window_new takes no arguments in GTK4
	g.win = call(gtkFn.gtkWindowNew)
	withCStr("wingtip", func(s uintptr) { call(gtkFn.gtkWindowSetTitle, g.win, s) })
	call(gtkFn.gtkWindowSetDefaultSize, g.win, 760, 640)
	g.applyCSS()

	g.box = call(gtkFn.gtkBoxNew, gtkOrientVertical, 8)
	call(gtkFn.gtkWidgetSetMarginStart, g.box, 10)
	call(gtkFn.gtkWidgetSetMarginEnd, g.box, 10)
	call(gtkFn.gtkWidgetSetMarginTop, g.box, 8)
	call(gtkFn.gtkWidgetSetMarginBottom, g.box, 8)

	// header: live status on the left, task controls on the right.
	// The status is the anti-silence heartbeat: "listening" →
	// "thinking…" → the step → "listening".
	g.header = call(gtkFn.gtkBoxNew, 0, 8)
	withCStr("status-header", func(s uintptr) {
		call(gtkFn.gtkWidgetAddCssClass, g.header, s)
	})
	g.statusLbl = call(gtkFn.gtkLabelNew, 0)
	// left-justify: halign is the widget-level, integer-argument twin
	// of gtk_label_set_xalign — the label setter takes a C float, which
	// cannot be passed through the integer-only purego calling helper
	call(gtkFn.gtkWidgetSetHalign, g.statusLbl, gtkAlignStart)
	call(gtkFn.gtkWidgetSetHexpand, g.statusLbl, 1)
	withCStr("status-label", func(s uintptr) {
		call(gtkFn.gtkWidgetAddCssClass, g.statusLbl, s)
	})
	call(gtkFn.gtkBoxAppend, g.header, g.statusLbl)
	g.toggle = g.addControl(g.header, "Pause", g.cbToggle, "header-button")
	g.lastToggle = "Pause"
	stop := g.addControl(g.header, "Stop", g.cbStop, "header-button")
	// fixed 100x36 header buttons: same size whether the label reads
	// Pause or Resume, and a click target big enough to actually hit
	// (the daily-use suite drives these buttons through real XTEST
	// clicks — naturally-sized buttons put them a few pixels off)
	call(gtkFn.gtkWidgetSetSizeRequest, g.toggle, 100, 36)
	call(gtkFn.gtkWidgetSetSizeRequest, stop, 100, 36)
	withCStr("destructive-action", func(s uintptr) {
		call(gtkFn.gtkWidgetAddCssClass, stop, s)
	})
	call(gtkFn.gtkBoxAppend, g.box, g.header)

	// the conversation — the single source of truth for the task
	g.view = call(gtkFn.gtkTextViewNew)
	call(gtkFn.gtkTextViewSetEditable, g.view, 0)
	call(gtkFn.gtkTextViewSetCursorVisible, g.view, 0)
	call(gtkFn.gtkTextViewSetWrapMode, g.view, gtkWrapWord)
	g.buffer = call(gtkFn.gtkTextViewGetBuffer, g.view)
	scroll := call(gtkFn.gtkScrolledWindowNew)
	call(gtkFn.gtkWidgetSetVexpand, scroll, 1)
	withCStr("conversation", func(s uintptr) {
		call(gtkFn.gtkWidgetAddCssClass, scroll, s)
	})
	call(gtkFn.gtkScrolledWindowSetChild, scroll, g.view)
	call(gtkFn.gtkBoxAppend, g.box, scroll)

	// choice cards / confirmations land here
	g.actionBox = call(gtkFn.gtkBoxNew, gtkOrientVertical, 4)
	call(gtkFn.gtkBoxAppend, g.box, g.actionBox)

	// input row: entry + a visible Send button (Enter also sends)
	g.entryBox = call(gtkFn.gtkBoxNew, 0, 8)
	g.entry = call(gtkFn.gtkEntryNew)
	call(gtkFn.gtkWidgetSetHexpand, g.entry, 1)
	withCStr("Ask or give a task…", func(s uintptr) {
		call(gtkFn.gtkEntrySetPlaceholder, g.entry, s)
	})
	signalConnect(g.entry, "activate", g.cbActivate, 0)
	call(gtkFn.gtkBoxAppend, g.entryBox, g.entry)
	withCStr("Send", func(s uintptr) {
		g.send = call(gtkFn.gtkButtonNewWithLabel, s)
	})
	withCStr("send-button", func(s uintptr) {
		call(gtkFn.gtkWidgetAddCssClass, g.send, s)
	})
	withCStr("suggested-action", func(s uintptr) {
		call(gtkFn.gtkWidgetAddCssClass, g.send, s)
	})
	signalConnect(g.send, "clicked", g.cbSend, 0)
	call(gtkFn.gtkBoxAppend, g.entryBox, g.send)
	call(gtkFn.gtkBoxAppend, g.box, g.entryBox)

	call(gtkFn.gtkWindowSetChild, g.win, g.box)
	signalConnect(g.win, "destroy", g.cbDestroy, 0)
	// self-input controllers (when the GTK stack has them): every click
	// and key on THIS window is timestamped for the takeover guard's
	// correlation filter. Without the symbols the guard keeps its old
	// raw behavior.
	//
	// CAPTURE PHASE is the difference between working and dead: in the
	// default BUBBLE phase the child widgets see events first — the
	// conversation text view claims every click and the entry claims
	// every key — so the window-level controllers NEVER fire and the
	// guard reads a click on wingtip's own window as a desktop grab
	// ("clicking the window pauses the agent. why?"). Capture runs
	// top-down: the window records the input first, then the children
	// handle it as before.
	if gtkFn.gtkGestureClickNew != 0 && gtkFn.gtkEventControllerKeyNew != 0 &&
		gtkFn.gtkWidgetAddController != 0 && fnGSignalConnect != 0 {
		const gtkPhaseCapture = 1
		gesture := call(gtkFn.gtkGestureClickNew)
		if gtkFn.gtkSetPropPhase != 0 {
			call(gtkFn.gtkSetPropPhase, gesture, gtkPhaseCapture)
		}
		call(gtkFn.gtkWidgetAddController, g.win, gesture)
		withCStr("pressed", func(s uintptr) {
			call(fnGSignalConnect, gesture, s, g.cbSelfClick, 0, 0, 0)
		})
		keys := call(gtkFn.gtkEventControllerKeyNew)
		if gtkFn.gtkSetPropPhase != 0 {
			call(gtkFn.gtkSetPropPhase, keys, gtkPhaseCapture)
		}
		call(gtkFn.gtkWidgetAddController, g.win, keys)
		withCStr("key-pressed", func(s uintptr) {
			call(fnGSignalConnect, keys, s, g.cbSelfKey, 0, 0, 0)
		})
	}
	// the header starts LIVE: an empty status area at boot read as a
	// window that might be dead. "ready" (waiting for a command) is the
	// truth the moment the window exists.
	g.SetStatus("ready")
}

// LastSelfInput reports the most recent click or key press that landed
// on this window. The takeover guard uses it to tell interaction with
// wingtip's own UI apart from a desktop grab.
func (g *GTKFrontend) LastSelfInput() (time.Time, bool) {
	c, k := g.selfClick.Load(), g.selfKey.Load()
	if k > c {
		c = k
	}
	if c == 0 {
		return time.Time{}, false
	}
	return time.Unix(0, c), true
}

// applyCSS installs the stylesheet when the CSS symbols exist
// (GTK ≥ 4.12; older stacks keep the default theme).
func (g *GTKFrontend) applyCSS() {
	if gtkFn.gtkCssProviderNew == 0 || gtkFn.gtkStyleContextAddProviderForDisplay == 0 ||
		gtkFn.gdkDisplayGetDefault == 0 ||
		(gtkFn.gtkCssProviderLoadFromString == 0) {
		return
	}
	provider := call(gtkFn.gtkCssProviderNew)
	withCStr(chatCSS, func(s uintptr) {
		call(gtkFn.gtkCssProviderLoadFromString, provider, s)
	})
	display := call(gtkFn.gdkDisplayGetDefault)
	if display != 0 {
		call(gtkFn.gtkStyleContextAddProviderForDisplay, display, provider,
			600) // GTK_STYLE_PROVIDER_PRIORITY_APPLICATION
	}
}

func (g *GTKFrontend) addControl(box uintptr, label string, cb uintptr, cssClass string) uintptr {
	var w uintptr
	withCStr(label, func(s uintptr) {
		w = call(gtkFn.gtkButtonNewWithLabel, s)
		withCStr(cssClass, func(c uintptr) {
			call(gtkFn.gtkWidgetAddCssClass, w, c)
		})
		call(gtkFn.gtkBoxAppend, box, w)
		signalConnect(w, "clicked", cb, 0)
	})
	return w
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
	kind := "ask"
	if p.confirm {
		kind = "confirm"
	}
	g.narrateLocked("staged %s", kind)
}

// ---- conversation API (called from the agent goroutines) -------------

// escape keeps model/user text from being read as Pango markup.
func escape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}

// narrate writes a lifecycle line ONLY to the transcript log — the
// e2e harness asserts the card flow from it (staged -> shown ->
// answered), and it is the fastest way to see a misrouted answer.
// The caller must NOT hold g.mu: stage() once called this while
// holding the mutex and every Confirm/Ask deadlocked right there —
// the agent hung mid-dispatch with the confirm card never appearing
// (the phase-D freeze, reproduced twice with SIGQUIT dumps).
func (g *GTKFrontend) narrate(format string, args ...any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.transcriptLog != nil {
		fmt.Fprintf(g.transcriptLog, "[prompt] "+format+"\n", args...)
	}
}

// narrateLocked is narrate for callers already holding g.mu.
func (g *GTKFrontend) narrateLocked(format string, args ...any) {
	if g.transcriptLog != nil {
		fmt.Fprintf(g.transcriptLog, "[prompt] "+format+"\n", args...)
	}
}

func (g *GTKFrontend) say(markup, plain string) {
	g.mu.Lock()
	g.lines = append(g.lines, line{markup: markup, plain: plain})
	// spacing lines (plain == "") shape the window only; the transcript
	// mirror stays a clean copy of what the user read
	if g.transcriptLog != nil && plain != "" {
		fmt.Fprintln(g.transcriptLog, plain)
	}
	g.mu.Unlock()
}

// UserSaid shows the user's message in the conversation (typed input
// and spoken transcripts both land here).
func (g *GTKFrontend) UserSaid(text string) {
	g.say(`<b><span foreground="#3584e4">You</span></b>  `+escape(text), "You: "+text)
}

// Say shows one line of model speech — the agent's REPLY, in the
// conversation, where every other chat puts it.
func (g *GTKFrontend) Say(text string) {
	g.say(`<b><span foreground="#26a269">wingtip</span></b>  `+escape(text), "wingtip: "+text)
}

// Action shows one executed (or observed-only) step as a dim line.
func (g *GTKFrontend) Action(text string, executed bool) {
	mark := "·"
	if !executed {
		mark = "–"
	}
	g.say(`<span foreground="#9a9996">`+mark+" "+escape(text)+`</span>`, mark+" "+text)
}

// NoticeLine shows a status the user must see but that is not speech:
// retries, protocol errors, loop guards, compaction.
func (g *GTKFrontend) NoticeLine(text string) {
	g.say(`<i><span foreground="#77767b">· `+escape(text)+`</span></i>`, "· "+text)
}

// Outcome shows the task's end: a green check or a red cross, bold so
// the verdict reads at a glance, set off by a breath of space so it
// doesn't read as one more line of the last message (the redesign
// audit's "✓ done hugs the previous reply" + "faint checkmark").
func (g *GTKFrontend) Outcome(ok bool, text string) {
	g.say("\n", "")
	if ok {
		g.say(`<b><span foreground="#26a269">✓ `+escape(text)+`</span></b>`, "✓ "+text)
		return
	}
	g.say(`<b><span foreground="#e01b24">✗ `+escape(text)+`</span></b>`, "✗ "+text)
}

// SetStatus replaces the status-bar text ("listening", "thinking…",
// the current step, …) from any goroutine.
func (g *GTKFrontend) SetStatus(text string) {
	g.mu.Lock()
	g.status = text
	if g.transcriptLog != nil {
		fmt.Fprintln(g.transcriptLog, "[status] "+text)
	}
	g.mu.Unlock()
}

// SetPaused flips the header toggle. The bus events Paused/Resumed drive
// it, so the button label mirrors the agent no matter who paused — the
// button click, a typed :pause, a spoken command.
func (g *GTKFrontend) SetPaused(paused bool) {
	g.paused.Store(paused)
}

// statusDot picks the header dot's state color: green while listening,
// blue while thinking, amber for every transitional state (steps,
// retries, paused) — the audit's "plain gray text floating alone" made
// the window look dead exactly when it was working hardest.
func statusDot(text string) string {
	switch {
	case strings.HasPrefix(text, "ready"), strings.HasPrefix(text, "done"):
		return "#26a269" // green: idle, waiting for a command
	case strings.HasPrefix(text, "processing"):
		return "#e5a50a" // amber: the server is digesting the prompt + screenshot
	case strings.HasPrefix(text, "thinking"):
		return "#3584e4" // blue: the model is actually generating
	case strings.HasPrefix(text, "waiting"):
		return "#f5c211" // light amber: a timer, nothing to do but wait
	case strings.HasPrefix(text, "stopped"), strings.HasPrefix(text, "failed"):
		return "#e01b24" // red: terminal, not idle
	default:
		return "#9a9996" // gray
	}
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
	status := g.status
	g.status = ""
	staged := g.staged
	g.staged = nil
	g.mu.Unlock()

	for _, l := range lines {
		g.appendLine(l)
	}
	if status != "" {
		markup := fmt.Sprintf(`<span foreground="%s">●</span>  %s`, statusDot(status), escape(status))
		withCStr(markup, func(s uintptr) {
			call(gtkFn.gtkLabelSetMarkup, g.statusLbl, s)
		})
	}
	// the toggle follows the agent's real pause state, whatever set it
	want := "Pause"
	if g.paused.Load() {
		want = "Resume"
	}
	if want != g.lastToggle {
		withCStr(want, func(s uintptr) {
			call(gtkFn.gtkButtonSetLabel, g.toggle, s)
		})
		g.lastToggle = want
	}
	if staged != nil {
		g.clearCards()
		g.buildCards(staged)
		g.mu.Lock()
		g.shown = staged
		g.mu.Unlock()
		g.narrate("shown %s", func() string {
			if staged.confirm {
				return "confirm"
			}
			return "ask"
		}())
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

// appendLine writes one conversation line into the buffer and scrolls
// down. Pango markup colors the line when the GTK stack supports it;
// plain text otherwise.
func (g *GTKFrontend) appendLine(l line) {
	var iter [24]uint64 // GtkTextIter by value; 24 words is ample headroom
	iterAddr := uintptr(unsafe.Pointer(&iter[0]))
	call(gtkFn.gtkTextBufferGetEndIter, g.buffer, iterAddr)
	text := l.markup + "\n"
	if gtkFn.gtkTextBufferInsertMarkup != 0 {
		withCStr(text, func(s uintptr) {
			// len+1: the NUL-terminated string carries the newline —
			// cutting it turned the whole transcript into one run-on line
			call(gtkFn.gtkTextBufferInsertMarkup, g.buffer, iterAddr, s, uintptr(len(text)+1))
		})
	} else {
		plain := l.plain + "\n"
		withCStr(plain, func(s uintptr) {
			call(gtkFn.gtkTextBufferInsert, g.buffer, iterAddr, s, uintptr(len(plain)+1))
		})
	}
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
		g.narrate("answered by entry: %s", clamp(text, 40))
		g.answerPrompt(p, text)
		return
	}
	g.narrate("no card visible — submitted as task")
	switch text {
	case ":stop":
		g.agent.StopTask()
	case ":pause":
		g.agent.Pause()
	case ":resume":
		g.agent.Resume()
	default:
		// the conversation's "You" line is printed on TaskStarted so a
		// spoken task (which never passes through the entry) is echoed
		// exactly like a typed one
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
	g.NoticeLine(fmt.Sprintf("not an option: %q — click a card, or type its text/number", text))
}

// clamp trims a string for one-line narration.
func clamp(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
