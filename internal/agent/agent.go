// Package agent implements wingtip's two independent loops. The outer loop
// (Run) listens for user input (chat/voice submissions, interrupts,
// pause/resume, stop) and never exits when a task finishes. The inner
// loop runs capture → screen-diff gate → stream LLM → action → settle
// while a task is active, under a context that hardware-takeover,
// barge-in, and stop all cancel instantly and race-free.
//
// Safety properties baked in:
//   - pre-click diff check (observation-bound actions): a click whose
//     target box changed since the model saw the frame is cancelled;
//   - anti-loop guard: 3 identical actions or 3 unchanged post-action
//     frames trigger an automatic @T reasoning pass;
//   - every executed action is appended to the transcript before any
//     replan, so interrupts never double-submit;
//   - one explicit compaction pass near 80% of the context window.
package agent

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	xdraw "golang.org/x/image/draw"

	"github.com/exec-architect0/wingtip/internal/bus"
	"github.com/exec-architect0/wingtip/internal/diff"
	"github.com/exec-architect0/wingtip/internal/llm"
	"github.com/exec-architect0/wingtip/internal/protocol"
)

// Deps are the agent's collaborator interfaces: backends, UI, voice and
// the model client implement them; tests swap in fakes.
type Deps struct {
	// ModelIface completes one turn (grammar-constrained when applicable).
	ModelIface Model
	// Lenient enables the lenient protocol fallback for servers that
	// do not enforce the GBNF grammar (api mode): a reply the strict
	// parser rejects is retried through protocol.ParseLenient before
	// the agent reports a protocol error. Never enabled for
	// grammar-enforced servers.
	Lenient   bool
	Capture   Capturer
	Actor     Actor
	Speaker   Speaker
	Asker     Asker
	Shell     Sheller
	SysPrompt func() string
	Bus       *bus.Bus
	// ContextWindow is the configured context (tokens) for compaction.
	ContextWindow int
	// OverlayRect returns the tooltip/overlay rectangle in FRAME pixel
	// coordinates for diff masking (nil disables masking).
	OverlayRect func() image.Rectangle
	// Settle is the post-action settle window: how long to wait for the
	// action's effect to appear on screen (default 900ms; the quiet
	// wait that follows is bounded separately).
	Settle time.Duration
	// WatchPoll is the @W screen-change poll interval (default 400ms).
	WatchPoll time.Duration
	Logger    Logger
}

// Logger is the agent's minimal logging interface (satisfied by
// *log.Logger).
type Logger interface {
	Printf(format string, v ...any)
	Println(v ...any)
}

// Model completes one chat turn.
type Model interface {
	Complete(ctx context.Context, req llm.Request) (llm.Response, error)
}

// Capturer captures a full screen frame.
type Capturer interface {
	Capture(ctx context.Context) (*Frame, error)
}

// Frame is a captured screen image.
type Frame struct {
	Image image.Image // full-resolution RGBA
	W, H  int
	When  time.Time
}

// Actor executes input in NORMALIZED coordinates (0..1000 over the
// captured frame). Backends map normalized → physical/logical pixels.
type Actor interface {
	Click(x, y int) error
	DoubleClick(x, y int) error
	RightClick(x, y int) error
	Move(x, y int) error
	Drag(x1, y1, x2, y2 int) error
	Scroll(dx, dy int) error // normalized deltas (±1000)
	Type(text string) error
	Key(combo string) error
}

// Speaker routes model speech through the tooltip/TTS router.
type Speaker interface {
	Say(line string)             // routine update: tooltip + TTS-if-free
	SayUrgent(line string)       // bypass coalescing (@T/@Q/@D/errors)
	InterruptAndSay(line string) // stop TTS, then speak
	StopSpeaking()
}

// Asker renders a /Q choice card.
type Asker interface {
	Ask(ctx context.Context, question string, options []string) (int, bool)
}

// Sheller runs a gated /X command.
type Sheller interface {
	Run(ctx context.Context, command string) (output string, ran bool)
}

// Agent is the outer loop.
type Agent struct {
	deps Deps

	mu   sync.Mutex
	task *taskState

	// outer-loop channels (created once)
	submitCh    chan submit
	pauseCh     chan struct{}
	resumeCh    chan struct{}
	interruptCh chan string
	stopCh      chan struct{}

	// holdMu guards holdCh, the soft-pause gate of stage-1 barge-in, and
	// holdGen. holdGen changes on every interrupt or stop, so a hold that
	// is released in the same instant as an interrupt can never let the
	// cancelled turn act.
	holdMu  sync.Mutex
	holdCh  chan struct{} // closed while no hold is active
	holdGen uint64
}

type submit struct {
	objective string
}

// taskState is one task's mutable state (owned by the task goroutine).
type taskState struct {
	objective  string
	transcript []llm.Message
	lastThumb  []byte
	lastImage  *Frame // frame whose image was last SENT to the model
	steps      int
	// explicit-vision policy state (screenshots are EARNED, not
	// defaulted — the field redesign): lastWasUI tracks whether the
	// previous turn was a UI action verb or /V (both push one screenshot
	// on the next turn); timerRun counts a CONSECUTIVE run of timer
	// turns, and timerRunStartWasUI records whether the turn before the
	// run started was UI//V — the run carries a fresh screenshot only if
	// it was.
	lastWasUI          bool
	timerRun           int
	timerRunStartWasUI bool
	// speechOnly counts speech-without-verb turns (they do NOT end the
	// task anymore — only /D does): a model that only ever talks is
	// steered to act twice, then the task fails honestly instead of
	// looping forever.
	speechOnly int
	turns      int // model turns completed
	sameAct    int
	sameActKey string
	unchanged  int // unchanged-after-action streak
	noAction   int // consecutive turns without an action
	log        []string
	// compTurn is the turn of the last compaction (0 = none).
	compTurn int
	// lastTurnExecuted: the previous turn executed an input action (for
	// the unchanged-after-action anti-loop streak).
	lastTurnExecuted bool
	// forceImage sends a screenshot on the next turn even when the screen
	// did not change (/V asked to look right now).
	forceImage bool
	// skipImage sends no screenshot on the next turn: a /X turn returned
	// its output as text, so re-sending the same frame would only burn
	// tokens and break the prompt cache.
	skipImage bool
}

// New creates the agent.
func New(deps Deps) *Agent {
	if deps.Bus == nil {
		deps.Bus = bus.New()
	}
	if deps.Logger == nil {
		deps.Logger = log.Default()
	}
	if deps.Settle == 0 {
		deps.Settle = 900 * time.Millisecond
	}
	if deps.WatchPoll == 0 {
		deps.WatchPoll = 400 * time.Millisecond
	}
	a := &Agent{
		deps:        deps,
		submitCh:    make(chan submit, 8),
		pauseCh:     make(chan struct{}, 8),
		resumeCh:    make(chan struct{}, 8),
		interruptCh: make(chan string, 8),
		stopCh:      make(chan struct{}, 1),
		holdCh:      make(chan struct{}),
	}
	close(a.holdCh)
	return a
}

// Active reports whether a task is running.
func (a *Agent) Active() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.task != nil
}

// Submit starts a new task, or steers the running one (interrupt + inject).
func (a *Agent) Submit(objective string) {
	select {
	case a.submitCh <- submit{objective: objective}:
	default:
	}
}

// Pause requests a hardware-takeover pause.
func (a *Agent) Pause() {
	select {
	case a.pauseCh <- struct{}{}:
	default:
	}
}

// Resume lifts a takeover pause.
func (a *Agent) Resume() {
	select {
	case a.resumeCh <- struct{}{}:
	default:
	}
}

// Interrupt injects a user message into the running task and cancels its
// active turn (barge-in). With no task running the message becomes a new
// task instead, so a spoken correction that lands just after a task
// finished is never dropped.
func (a *Agent) Interrupt(message string) {
	a.bumpHoldGen()
	select {
	case a.interruptCh <- message:
	default:
	}
}

// Hold soft-pauses the agent: no further action is dispatched until
// ReleaseHold. It is stage 1 of barge-in — fast and cheap, and it does
// not cancel the running model stream, so a false alarm (a cough, a door)
// costs nothing.
func (a *Agent) Hold() {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	select {
	case <-a.holdCh:
		a.holdCh = make(chan struct{})
	default:
	}
}

// ReleaseHold lifts a Hold.
func (a *Agent) ReleaseHold() {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	select {
	case <-a.holdCh:
	default:
		close(a.holdCh)
	}
}

// holdGeneration reads the counter that changes on every interrupt or
// stop.
func (a *Agent) holdGeneration() uint64 {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	return a.holdGen
}

// waitIfHeld blocks while a Hold is active — but never forever. Stage 1
// of barge-in is a SOFT pause meant to bridge the ~1-2 s until STT
// confirms or rejects the speech; if the mic stream stalls (a device
// hiccup, a playback-loop teardown) the hold would otherwise never
// release and the agent would sit doing nothing while the UI says
// "thinking" — the exact "stuck thinking" field report. After holdMax
// the turn proceeds; a real confirmation still interrupts it.
func (a *Agent) waitIfHeld(ctx context.Context) bool {
	a.holdMu.Lock()
	ch := a.holdCh
	a.holdMu.Unlock()
	select {
	case <-ch:
		// a release and a cancellation can land together; the
		// cancelled turn must never act on the strength of the
		// release alone
		return ctx.Err() == nil
	case <-time.After(holdMax):
		return ctx.Err() == nil // bounded: a hung hold must not hang the agent
	case <-ctx.Done():
		return false
	}
}

// holdMax bounds a stage-1 barge-in hold: an utterance close (720 ms
// hangover) plus an STT roundtrip fits comfortably; anything longer is
// a stall, not speech.
const holdMax = 3 * time.Second

// StopTask ends the running task (the agent keeps listening).
func (a *Agent) StopTask() {
	a.bumpHoldGen()
	select {
	case a.stopCh <- struct{}{}:
	default:
	}
}

// bumpHoldGen invalidates every dispatch that is waiting for a hold: the
// release that follows an interrupt must not let the cancelled turn act.
func (a *Agent) bumpHoldGen() {
	a.holdMu.Lock()
	a.holdGen++
	a.holdMu.Unlock()
}

// Run is the outer loop: it listens forever (never exits when a task
// finishes) and blocks until ctx is done. While no task is running, a
// message that arrives through Interrupt starts a task just like Submit.
func (a *Agent) Run(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case s := <-a.submitCh:
			a.startTask(ctx, s.objective)
		case m := <-a.interruptCh:
			a.startTask(ctx, m)
		}
	}
}

func (a *Agent) startTask(ctx context.Context, objective string) {
	a.drainSignals()
	t := &taskState{objective: objective}
	if a.deps.SysPrompt != nil {
		t.transcript = append(t.transcript, llm.Sys(a.deps.SysPrompt()))
	}
	// The first turn is text-only under the explicit-vision policy, so
	// the objective appends immediately: [sys, TASK OBJECTIVE, marker].
	// The startup warm-up request [sys] is a true prompt-cache prefix.
	t.transcript = append(t.transcript, llm.UserText("TASK OBJECTIVE: "+objective))
	a.mu.Lock()
	a.task = t
	a.mu.Unlock()
	a.deps.Bus.Publish(bus.TaskStarted{Objective: objective})
	a.runTask(ctx, t)
}

// Warmup fires the system prompt at the model server immediately at
// startup — BEFORE any user task exists — with max_tokens 1. The cold
// costs (weight loading, graph build, system-prompt prefill) are paid
// here, in the background and visibly (the status shows "processing"),
// instead of silently inside the user's first task. The first turn's
// request is [sys, TASK OBJECTIVE, marker] (text-only under the
// explicit-vision policy), so [sys] is a true prompt-cache prefix of
// it. No screenshot is sent: the model earns eyes only by asking (/V)
// or acting — "why are we passing the image into the model at a
// simple text in the first place?"
func (a *Agent) Warmup(ctx context.Context) {
	if a.deps.SysPrompt == nil {
		return
	}
	start := time.Now()
	msgs := []llm.Message{llm.Sys(a.deps.SysPrompt())}
	a.deps.Bus.Publish(bus.ModelPhase{Phase: "processing"})
	defer a.deps.Bus.Publish(bus.ModelPhase{Phase: "ready"})
	if _, err := a.deps.ModelIface.Complete(ctx, llm.Request{Messages: msgs, MaxTokens: 1}); err != nil {
		a.deps.Logger.Printf("warmup: model request failed (%v) — the first task pays the full cost", err)
		return
	}
	a.deps.Logger.Printf("warmup: server primed in %.1fs (the system prompt is cached; screenshots arrive only when the model asks)",
		time.Since(start).Seconds())
}

// ModelThinking flips the live model phase to thinking. Wired to the
// client's first-byte callback so the switch happens the instant the
// server emits its first generated token — not when the stream ends.
func (a *Agent) ModelThinking() {
	a.deps.Bus.Publish(bus.ModelPhase{Phase: "thinking"})
}

// drainSignals drops the pause, resume and stop requests that were made
// while no task was running. Messages are never drained: one that no
// task consumed starts or steers the next one.
func (a *Agent) drainSignals() {
	for {
		select {
		case <-a.pauseCh:
		case <-a.resumeCh:
		case <-a.stopCh:
		default:
			return
		}
	}
}

// takeMessages returns every user message that is waiting, in order.
func (a *Agent) takeMessages() []string {
	var msgs []string
	for {
		select {
		case m := <-a.interruptCh:
			msgs = append(msgs, m)
		case s := <-a.submitCh:
			msgs = append(msgs, s.objective)
		default:
			return msgs
		}
	}
}

func (a *Agent) endTask() {
	a.mu.Lock()
	a.task = nil
	a.mu.Unlock()
}

func (a *Agent) runTask(ctx context.Context, t *taskState) {
	for {
		res := a.innerLoop(ctx, t)
		switch res.kind {
		case rDone:
			a.endTask()
			return
		case rStopped:
			a.deps.Speaker.StopSpeaking()
			a.deps.Bus.Publish(bus.Stopped{})
			a.endTask()
			// words that arrived as the task was being stopped were not
			// meant for it: they start the next task
			for _, m := range res.pending {
				a.Submit(m)
			}
			return
		case rFailed:
			a.deps.Bus.Publish(bus.TaskFailed{Reason: res.err})
			a.deps.Speaker.SayUrgent("I hit an error and stopped: " + res.err)
			a.endTask()
			return
		case rPaused:
			a.deps.Bus.Publish(bus.Paused{})
			a.deps.Speaker.SayUrgent("[paused — you have control]")
			if len(res.pending) == 0 {
				select {
				case <-a.resumeCh:
				case m := <-a.interruptCh:
					res.pending = append(res.pending, m)
				case s := <-a.submitCh:
					res.pending = append(res.pending, s.objective)
				case <-a.stopCh:
					a.endTask()
					return
				case <-ctx.Done():
					return
				}
			}
			// a message resumes the task and belongs to it, and so does
			// everything else said meanwhile
			for _, m := range append(res.pending, a.takeMessages()...) {
				t.appendUser(llm.UserText(m))
				// steering words are the USER's words: without this
				// publish they fell into the transcript invisibly (the
				// "cli shows mic> but the ui shows nothing" report)
				a.deps.Bus.Publish(bus.UserSteered{Text: m})
			}
			a.deps.Bus.Publish(bus.Resumed{})
			a.drainSignals()
		case rInterrupted:
			for _, m := range res.pending {
				t.appendUser(llm.UserText(m))
				a.deps.Bus.Publish(bus.UserSteered{Text: m})
			}
			// loop restarts with a fresh capture; already-executed actions
			// are already in the transcript, so nothing double-submits
		}
	}
}

type resultKind int

const (
	rDone resultKind = iota
	rPaused
	rInterrupted
	rStopped
	rFailed
)

type result struct {
	kind    resultKind
	pending []string // user messages from interrupts
	err     string
}

// compactEvery is the minimum number of turns between two compaction
// passes: a summary that fails to shrink the transcript cannot loop.
const compactEvery = 8

// watcher turns the outer-loop signals into the cancellation of the
// running turn. The first signal decides how the turn ends. A message
// that arrives before the turn has ended is kept with that decision, and
// one that arrives after it is handed back, so that it starts or steers
// the next task instead of being lost.
type watcher struct {
	a        *Agent
	cancel   context.CancelFunc
	done     chan struct{}
	mu       sync.Mutex
	res      *result
	finished bool
}

func (w *watcher) run(taskCtx context.Context) {
	for {
		select {
		case <-w.a.pauseCh:
			w.end(rPaused)
		case m := <-w.a.interruptCh:
			w.end(rInterrupted, m)
		case s := <-w.a.submitCh:
			w.end(rInterrupted, s.objective)
		case <-w.a.stopCh:
			w.end(rStopped)
		case <-taskCtx.Done():
			w.end(rStopped)
		case <-w.done:
			return
		}
	}
}

func (w *watcher) end(kind resultKind, msgs ...string) {
	w.mu.Lock()
	if w.finished {
		w.mu.Unlock()
		for _, m := range msgs {
			w.a.Submit(m)
		}
		return
	}
	if w.res == nil {
		w.res = &result{kind: kind}
	}
	w.res.pending = append(w.res.pending, msgs...)
	w.mu.Unlock()
	w.cancel()
}

// finish records how the turn ended and stops the watcher. A turn that
// was cut short ends the way the watcher saw it. A turn that ended its
// own way keeps that result, and the messages collected for the other
// ending are handed back.
func (w *watcher) finish(out *result) {
	var leftover []string
	w.mu.Lock()
	w.finished = true
	if w.res != nil {
		if out.kind == rStopped {
			*out = *w.res
		} else {
			leftover = w.res.pending
		}
	}
	w.mu.Unlock()
	close(w.done)
	for _, m := range leftover {
		w.a.Submit(m)
	}
}

// innerLoop is the task loop: capture → diff gate → stream → act → settle.
func (a *Agent) innerLoop(taskCtx context.Context, t *taskState) (out result) {
	loopCtx, cancel := context.WithCancel(taskCtx)
	defer cancel()

	w := &watcher{a: a, cancel: cancel, done: make(chan struct{})}
	go w.run(taskCtx)
	defer w.finish(&out)

	retries := 0
	for {
		if loopCtx.Err() != nil {
			return result{kind: rStopped}
		}

		// 1. capture
		frame, err := a.deps.Capture.Capture(loopCtx)
		if err != nil {
			if loopCtx.Err() != nil {
				return result{kind: rStopped}
			}
			if a.retryOrFail(&retries, "capture", err.Error(), t) {
				return result{kind: rFailed, err: "capture failed 3 times: " + err.Error()}
			}
			continue
		}
		thumb := diff.Thumbnail(frame.Image)

		// 2. screen-diff gate (used only when a screenshot is earned)
		changed := diff.Gate(thumb, t.lastThumb, a.maskRect(frame))
		if t.lastTurnExecuted {
			if !changed {
				t.unchanged++
			} else {
				t.unchanged = 0
			}
		}
		// 2b. EXPLICIT-VISION POLICY — the field redesign: a screenshot
		// is sent ONLY when the model earned eyes on the screen —
		//   - /V (ask to look): always fresh, even unchanged;
		//   - a UI action verb on the previous turn: the effect check;
		//   - a timer run whose preceding turn was UI//V.
		// Every other turn is text-only with the NoScreenshotMarker, so
		// the model always knows how to get a frame. Passing the image
		// into what is effectively a text turn was the report's own
		// words: "why are we passing the image into the model at a
		// simple text in the first place?"
		wantImage := t.forceImage || t.lastWasUI || (t.timerRun > 0 && t.timerRunStartWasUI)
		var parts []llm.Part
		switch {
		case t.skipImage:
			// the previous /X turn already put its output in the
			// transcript: no frame is sent for this turn
			parts = append(parts, llm.Part{Text: diff.TextOnlyMarker})
			t.skipImage = false
		case !wantImage:
			parts = append(parts, llm.Part{Text: diff.NoScreenshotMarker})
		case changed || t.lastImage == nil || t.forceImage:
			parts = append(parts, llm.Part{Image: &llm.ImageRef{Data: encodeFrame(frame.Image), Mime: "image/jpeg"}})
			t.lastImage = frame
			t.forceImage = false
		default:
			parts = append(parts, llm.Part{Text: diff.UnchangedMarker})
		}
		t.lastThumb = thumb

		// 3. stream the model. The first turn is TEXT-ONLY (the model
		// has not asked to look yet), so [sys, TASK OBJECTIVE, marker]
		// — and the startup warm-up request [sys] is a true prompt-cache
		// prefix of it.
		msgs := append(append([]llm.Message(nil), t.transcript...), llm.User(parts...))
		a.deps.Bus.Publish(bus.TurnStarted{})
		// processing, not thinking: the request is in flight and no
		// byte has come back — the server is digesting the prompt and
		// the screenshot. The client's first-byte callback flips the
		// phase to thinking the instant generation actually starts.
		a.deps.Bus.Publish(bus.ModelPhase{Phase: "processing"})
		resp, err := a.deps.ModelIface.Complete(loopCtx, llm.Request{Messages: msgs})
		if err != nil {
			if loopCtx.Err() != nil {
				return result{kind: rStopped}
			}
			if a.retryOrFail(&retries, "model", err.Error(), t) {
				return result{kind: rFailed, err: "model failed 3 times: " + err.Error()}
			}
			continue
		}
		retries = 0
		t.turns++
		before := len(t.transcript)
		t.appendUser(llm.User(parts...))

		// 4. parse — strict first. Grammar-enforced servers can only
		// produce the wire form, so anything else is a broken turn.
		// With a non-grammar server (api mode) the lenient recovery
		// parser gets one shot at the common formatting slips before
		// the turn is reported as a protocol error.
		m, perr := protocol.Parse(resp.Text)
		if perr != nil && a.deps.Lenient {
			strict := perr
			var lerr error
			m, lerr = protocol.ParseLenient(resp.Text)
			if lerr != nil {
				perr = lerr
			} else {
				perr = nil
				a.deps.Logger.Printf("protocol: recovered a malformed reply (strict parse failed: %v)", strict)
			}
		}
		if perr != nil {
			a.deps.Logger.Printf("protocol: unparseable response: %v", perr)
			// this path was once fully invisible in the chat: a small
			// model whose replies failed to parse retried silently and
			// the chat showed nothing at all between the task line and
			// the failure
			a.deps.Bus.Publish(bus.Notice{Text: "reply was not a valid turn (" + perr.Error() + ") — asking again"})
			t.appendAssistant(llm.Assistant(resp.Text))
			t.appendUser(llm.UserText("[protocol error: your reply was not one valid /-verb turn. Reply with optional quoted speech lines, then exactly ONE verb like /C 512 384, /I \"text\", /X \"command\", /Q \"q\" \"a\" \"b\", /V, /T or /D — no markdown fences, no invented verbs, no unquoted arguments]"))
			t.noAction++
			if t.noAction >= 3 {
				t.noAction = 0
				a.autoThink(loopCtx, t, "your last 3 replies were not valid actions")
			}
			continue
		}
		t.appendAssistant(llm.Assistant(resp.Text))

		// 4b. the reply is live in the chat the moment it parses — this
		// is the agent's answer channel: a speech-only reply IS the
		// answer, and it once reached the user only as a transient
		// tooltip near the cursor
		for _, s := range m.Speech {
			a.deps.Bus.Publish(bus.Said{Text: s})
		}

		// 5. speech - /D turns defer their speech to the interrupting
		// completion speak inside dispatch
		if m.Action == nil || m.Action.Kind != protocol.KDone {
			for _, s := range m.Speech {
				a.deps.Speaker.Say(s)
			}
		}

		// 6. dispatch the action
		if m.Action == nil {
			// Speech with no verb JUST SPEAKS — the field redesign is
			// explicit: bare speech is NOT an implicit /D. The loop
			// continues; only /D ends the task. A model that only ever
			// talks gets steered to act, then the task fails honestly
			// instead of looping forever on a chatty small model.
			t.speechOnly++
			t.noAction++
			if t.noAction >= 3 {
				t.noAction = 0
				a.autoThink(loopCtx, t, "your last 3 replies were speech only; speech does not end the task — act with a verb, or put your final answer in quotes together with /D")
			}
			if t.speechOnly >= 6 {
				return result{kind: rFailed, err: "the model only ever spoke; speech without /D does not end a task"}
			}
			continue
		}
		t.speechOnly = 0
		t.noAction = 0
		if a.dispatch(loopCtx, t, m.Action, m.Speech) {
			return result{kind: rDone}
		}
		if loopCtx.Err() != nil {
			return result{kind: rStopped}
		}

		// 7. settle before the next capture (actions need time to land)
		a.settle(loopCtx, t, frame)

		// 7b. classify the turn for the NEXT turn's image policy — the
		// explicit-vision rules:
		//   UI verbs and /V earn a screenshot;
		//   a RUN of timers (/W /P) carries a screenshot only when the
		//   turn before the run started was UI//V (the run's row is
		//   what matters, not the total);
		//   /X, /Q, /T and everything else do not.
		// Classification is by the verb the model sent, not by whether
		// the action succeeded: a cancelled click already promised "a
		// fresh frame follows", and a failed action is exactly what the
		// model needs to LOOK at next.
		switch m.Action.Kind {
		case protocol.KClick, protocol.KDblClick, protocol.KRightClick,
			protocol.KMove, protocol.KDrag, protocol.KScroll,
			protocol.KType, protocol.KKey, protocol.KPeek:
			t.lastWasUI = true
			t.timerRun = 0
		case protocol.KWatch, protocol.KPause:
			if t.timerRun == 0 {
				t.timerRunStartWasUI = t.lastWasUI // the turn before the run
			}
			t.timerRun++
			t.lastWasUI = false
		default: // /X, /Q, /T, /D and anything else
			t.lastWasUI = false
			t.timerRun = 0
		}

		// 8. anti-loop accounting
		key := m.Action.Wire()
		if key == t.sameActKey {
			t.sameAct++
		} else {
			t.sameAct = 1
			t.sameActKey = key
		}
		if t.sameAct >= 3 || t.unchanged >= 3 {
			t.sameAct = 0
			t.unchanged = 0
			a.autoThink(loopCtx, t, "the last actions repeated or did not change the screen")
		}

		// 9. compaction near 80% of the window, measured with the server's
		// exact token count when it reports one
		if a.deps.ContextWindow > 0 && (t.compTurn == 0 || t.turns-t.compTurn >= compactEvery) {
			if est := promptTokens(t, before, resp.Usage.PromptTokens); est >= a.deps.ContextWindow*80/100 {
				t.compTurn = t.turns
				a.compactNow(loopCtx, t)
			}
		}
	}
}

// promptTokens measures the transcript in tokens. The server's count for
// the request it just answered is exact; the turns appended since it are
// estimated on top. Without a reported count the whole transcript is
// estimated.
func promptTokens(t *taskState, since, reported int) int {
	if reported <= 0 {
		return llm.EstimateTokens(t.transcript)
	}
	if since > len(t.transcript) {
		since = len(t.transcript)
	}
	return reported + llm.EstimateTokens(t.transcript[since:])
}

// retryOrFail backs off on transient errors (3 strikes). Returns true when
// the task should fail. The transcript keeps a truthful diagnostic note.
func (a *Agent) retryOrFail(retries *int, what, msg string, t *taskState) bool {
	*retries++
	if *retries >= 3 {
		// the final strike belongs in the transcript too — it was only
		// ever spoken, leaving the model's history without the cause
		t.appendUser(llm.UserText(fmt.Sprintf("[system: %s failed 3 times (%s); stopping]", what, msg)))
		return true
	}
	// retries were once invisible in the chat (only spoken/spoken-
	// tooltip): a failing model looked like a hung agent
	a.deps.Bus.Publish(bus.Notice{Text: fmt.Sprintf("%s failed (%s) — retrying %d/3", what, msg, *retries)})
	a.deps.Speaker.SayUrgent(fmt.Sprintf("[retrying: %s error]", what))
	t.appendUser(llm.UserText(fmt.Sprintf("[system: %s failed (%s); retrying]", what, msg)))
	time.Sleep(time.Duration(*retries) * 300 * time.Millisecond)
	return false
}

// dispatch executes one action; returns true when the task is done.
func (a *Agent) dispatch(ctx context.Context, t *taskState, act *protocol.Action, speech []string) bool {
	// stage-1 barge-in gate: nothing reaches the desktop while the voice
	// front-end is checking whether a human started talking. The hold
	// ends either because speech ended (the turn proceeds) or because
	// the turn itself was interrupted (the action must not run).
	//
	// PROMPT verbs (/X confirmations, /Q choice cards) are exempt: the
	// hold exists to stop DESKTOP actions during user speech, but a
	// confirmation card IS user interaction — it must appear the moment
	// the reply parses, or the user's typed answer races a card that is
	// still queued behind a barge-in hold (the daily-use phase-D bug:
	// the typed "y" landed before the card existed and steered the task
	// instead of answering it).
	gen := a.holdGeneration()
	if act.Kind != protocol.KShell && act.Kind != protocol.KAsk {
		if !a.waitIfHeld(ctx) || ctx.Err() != nil || a.holdGeneration() != gen {
			return false
		}
	}
	t.lastTurnExecuted = false
	step := t.steps
	t.steps++
	broadcast := func(executed bool) {
		a.deps.Bus.Publish(bus.StepDone{Index: step, Action: act.Wire(), Executed: executed})
	}

	// pre-click diff (observation-bound action): the target box in the
	// CURRENT screen compared against the frame the model saw. The
	// check requires the change to PERSIST across re-samples: a slow
	// local VLM spends seconds per turn, and one flicker in the box
	// (blinking caret, hover highlight, spinner, video thumbnail) once
	// aborted perfectly valid clicks as "target moved" — re-sampling
	// costs ~300 ms and only a change that is still there on the
	// second look cancels the click.
	if preClickAction(act) && t.lastImage != nil {
		stale, err := a.targetGoneStale(ctx, t, act)
		if err != nil {
			// the staleness check could not run: never click blind —
			// proceeding here once executed an unverifiable click with
			// no transcript trace
			t.appendUser(llm.UserText(fmt.Sprintf("[wingtip: pre-click check failed (%s); the click was cancelled; a fresh frame follows]", err)))
			broadcast(false)
			return false
		}
		if stale {
			a.deps.Speaker.SayUrgent("[target moved — re-looking]")
			t.appendUser(llm.UserText("[wingtip: the target area changed while you were generating; the click was cancelled; a fresh frame follows]"))
			broadcast(false)
			return false
		}
		// a barge-in or stop that landed during the captures must still
		// cancel the click — the dispatch gate above ran before them
		if ctx.Err() != nil || a.holdGeneration() != gen {
			broadcast(false)
			return false
		}
	}

	var err error
	switch act.Kind {
	case protocol.KClick:
		err = a.deps.Actor.Click(act.X, act.Y)
	case protocol.KDblClick:
		err = a.deps.Actor.DoubleClick(act.X, act.Y)
	case protocol.KRightClick:
		err = a.deps.Actor.RightClick(act.X, act.Y)
	case protocol.KMove:
		err = a.deps.Actor.Move(act.X, act.Y)
	case protocol.KDrag:
		err = a.deps.Actor.Drag(act.X, act.Y, act.X2, act.Y2)
	case protocol.KScroll:
		err = a.deps.Actor.Scroll(act.DX, act.DY)
	case protocol.KType:
		err = a.deps.Actor.Type(act.Text)
	case protocol.KKey:
		err = a.deps.Actor.Key(act.Text)
	case protocol.KWatch:
		a.watch(ctx, t, act)
		return false
	case protocol.KPause:
		a.plainPause(ctx, act)
		return false
	case protocol.KAsk:
		a.ask(ctx, t, act)
		return false
	case protocol.KShell:
		a.shell(ctx, t, act)
		return false
	case protocol.KPeek:
		// one-shot look: the next turn carries a fresh screenshot
		// even when the screen did not change
		t.forceImage = true
		t.appendUser(llm.UserText("[one-shot look: a fresh screenshot follows]"))
		broadcast(true)
		return false
	case protocol.KThink:
		a.think(ctx, t, "explicit reasoning request")
		return false
	case protocol.KDone:
		completion := strings.Join(speech, " ")
		if completion == "" {
			if len(t.log) > 0 {
				completion = fmt.Sprintf("Done. %d steps: %s", len(t.log), strings.Join(t.log, "; "))
			} else {
				completion = "Done."
			}
		}
		a.deps.Speaker.InterruptAndSay(completion)
		t.appendUser(llm.UserText("[task complete]"))
		a.deps.Bus.Publish(bus.TaskDone{Objective: t.objective, Summary: completion})
		broadcast(true)
		return true
	}
	if err != nil {
		t.appendUser(llm.UserText("[action failed: " + err.Error() + "]"))
		broadcast(false)
		return false
	}
	t.log = append(t.log, act.Wire())
	t.lastTurnExecuted = true
	broadcast(true)
	return false
}

// targetGoneStale reports whether the target box PERSISTENTLY changed
// since the frame the model saw. One changed sample triggers a
// confirmation re-sample ~300 ms later (flicker-tolerant); only a box
// that is still changed on the second look counts as moved.
func (a *Agent) targetGoneStale(ctx context.Context, t *taskState, act *protocol.Action) (bool, error) {
	fresh, err := a.deps.Capture.Capture(ctx)
	if err != nil {
		return false, err
	}
	if !a.staleTarget(t, act, fresh) {
		return false, nil
	}
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-time.After(300 * time.Millisecond):
	}
	fresh2, err := a.deps.Capture.Capture(ctx)
	if err != nil {
		// the first sample said changed and the check cannot confirm:
		// fall back to the conservative verdict
		return true, nil
	}
	return a.staleTarget(t, act, fresh2), nil
}

// staleTarget reports whether the target box changed since the frame the
// model saw (t.lastImage).
func (a *Agent) staleTarget(t *taskState, act *protocol.Action, fresh *Frame) bool {
	x, y := normalizedToPixel(act.X, fresh.W), normalizedToPixel(act.Y, fresh.H)
	r := fresh.W / 50
	if r > fresh.H/50 {
		r = fresh.H / 50
	}
	if r < 4 {
		r = 4
	}
	return diff.BoxChanged(t.lastImage.Image, fresh.Image, diff.BoxAt(x, y, fresh.W, fresh.H, r))
}

func preClickAction(act *protocol.Action) bool {
	switch act.Kind {
	case protocol.KClick, protocol.KDblClick, protocol.KRightClick, protocol.KDrag:
		return true
	}
	return false
}

// settle waits for the action to land and the screen to go quiet.
// Phase 1 waits for the frame to LEAVE the pre-action state — slow apps
// (browsers, Electron, heavy menus) can take the better part of a second
// to react, and the old code declared "settled" on the first quick
// frame that still matched the pre-action screen, capturing before the
// click landed and burning a whole model turn on an "unchanged" frame.
// Phase 2 then waits for two consecutive quick frames to match (fade-
// and animation-safe quiet), as before.
func (a *Agent) settle(ctx context.Context, t *taskState, before *Frame) {
	changeDeadline := time.Now().Add(a.deps.Settle)
	time.Sleep(60 * time.Millisecond) // let the action land first
	beforeThumb := diff.Thumbnail(before.Image)
	var changedThumb []byte
	// phase 1: the action must land (or the window says it never will)
	for time.Now().Before(changeDeadline) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(90 * time.Millisecond):
		}
		f, err := a.deps.Capture.Capture(ctx)
		if err != nil {
			return
		}
		th := diff.Thumbnail(f.Image)
		if diff.Gate(th, beforeThumb, a.maskRect(f)) {
			continue // still the pre-action screen: not landed yet
		}
		changedThumb = th
		break
	}
	if changedThumb == nil {
		return // nothing ever changed: a no-op action; nothing to wait out
	}
	// phase 2: quiet — two consecutive quick frames that match each other
	quietDeadline := time.Now().Add(600 * time.Millisecond)
	prev := changedThumb
	for time.Now().Before(quietDeadline) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(90 * time.Millisecond):
		}
		f, err := a.deps.Capture.Capture(ctx)
		if err != nil {
			return
		}
		th := diff.Thumbnail(f.Image)
		if !diff.Gate(th, prev, a.maskRect(f)) {
			return // two consecutive quick frames match: settled
		}
		prev = th
	}
}

// watch implements /W: wait until the screen changes or the timeout;
// wakes immediately on interrupt (loopCtx cancellation).
func (a *Agent) maskRect(f *Frame) image.Rectangle {
	if a.deps.OverlayRect == nil {
		return image.Rectangle{}
	}
	return diff.MaskRectInThumb(a.deps.OverlayRect(), f.W, f.H)
}

func (a *Agent) watch(ctx context.Context, t *taskState, act *protocol.Action) {
	// waiting is its own visible state: a timer running is not the
	// model thinking, and the field report demanded the difference
	a.deps.Bus.Publish(bus.Waiting{Label: fmt.Sprintf("waiting for the screen to change (%ds)", act.Seconds)})
	// a bare time.After would pin the timer (up to an hour, MaxSeconds)
	// long after the watch ended early
	deadline := time.NewTimer(time.Duration(act.Seconds) * time.Second)
	defer deadline.Stop()
	base := t.lastThumb
	tick := time.NewTicker(a.deps.WatchPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			t.appendUser(llm.UserText("[watch interrupted by user]"))
			return
		case <-deadline.C:
			t.appendUser(llm.UserText(fmt.Sprintf("[watch: %ds timeout, screen still unchanged]", act.Seconds)))
			return
		case <-tick.C:
			f, err := a.deps.Capture.Capture(ctx)
			if err != nil {
				continue
			}
			th := diff.Thumbnail(f.Image)
			if diff.Gate(th, base, a.maskRect(f)) {
				t.lastThumb = th
				t.appendUser(llm.UserText("[watch: screen changed]"))
				return
			}
		}
	}
}

// plainPause implements /P: plain interruptible sleep.
func (a *Agent) plainPause(ctx context.Context, act *protocol.Action) {
	a.deps.Bus.Publish(bus.Waiting{Label: fmt.Sprintf("waiting %ds (plain pause)", act.Seconds)})
	timer := time.NewTimer(time.Duration(act.Seconds) * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// ask implements the /Q choice card.
func (a *Agent) ask(ctx context.Context, t *taskState, act *protocol.Action) {
	idx, ok := a.deps.Asker.Ask(ctx, act.Question, act.Options)
	if !ok || idx < 0 || idx >= len(act.Options) {
		t.appendUser(llm.UserText("[user did not answer the question]"))
		return
	}
	t.appendUser(llm.UserText(fmt.Sprintf("[user chose option %d: %s]", idx+1, act.Options[idx])))
}

// shell implements the /X gated command.
func (a *Agent) shell(ctx context.Context, t *taskState, act *protocol.Action) {
	a.deps.Speaker.SayUrgent("[shell] " + act.Text)
	out, ran := a.deps.Shell.Run(ctx, act.Text)
	var note string
	if ran {
		note = fmt.Sprintf("[shell output: %s]\n%s", act.Text, out)
	} else {
		note = fmt.Sprintf("[shell not run: %s]\n%s", act.Text, out)
	}
	t.appendUser(llm.UserText(note))
	// the command answered in text: the next turn is text-only
	t.skipImage = true
}

// think implements /T: a separate reasoning-on request whose content is
// retained in context even if the screen shifted meanwhile (the pre-click
// diff still protects stale clicks).
func (a *Agent) think(ctx context.Context, t *taskState, why string) {
	// the loop guard's reasoning pass was once invisible: the agent
	// stalled mid-task for a model roundtrip and the chat said nothing
	a.deps.Bus.Publish(bus.Notice{Text: why})
	a.deps.Speaker.SayUrgent("[thinking]")
	prompt := buildReasoningPrompt(t, why)
	a.deps.Bus.Publish(bus.ModelPhase{Phase: "processing"})
	resp, err := a.deps.ModelIface.Complete(ctx, llm.Request{Messages: prompt, Reasoning: true, MaxTokens: 600})
	if err != nil {
		t.appendUser(llm.UserText("[reasoning request failed: " + err.Error() + "]"))
		return
	}
	t.appendUser(llm.UserText("[retained reasoning]: " + strings.TrimSpace(resp.Text)))
}

// autoThink triggers the /T reasoning pass after anti-loop detection.
func (a *Agent) autoThink(ctx context.Context, t *taskState, why string) {
	a.think(ctx, t, "loop guard: "+why)
}

func buildReasoningPrompt(t *taskState, why string) []llm.Message {
	var msgs []llm.Message
	msgs = append(msgs, llm.Sys(
		"You are the reasoning channel of a desktop agent. Analyze the situation and output a SHORT plan (under 120 words): what to try differently, which exact /verb action to take next, and what to verify. Plain text only, no /verbs."))
	recent := t.transcript
	if len(recent) > 6 {
		recent = recent[len(recent)-6:]
	}
	for _, m := range recent {
		if m.Text() == "" {
			continue
		}
		msgs = append(msgs, llm.UserText(m.Role+": "+m.Text()))
	}
	msgs = append(msgs, llm.UserText("Reason now. Context: "+why+". Objective: "+t.objective))
	return msgs
}

// imageContextShare is the fraction of the context window screenshots
// must be able to claim before summarizing them frees meaningful
// space. Below it the context is text-dominated and image summaries
// would free almost nothing — the full compaction is needed instead.
const imageContextShare = 30 // percent of the window

// imageCutoff is the number of in-context screenshots at which the
// type-1 (image-summarizing) compaction becomes worth it: their
// combined estimated cost must reach imageContextShare of the window.
// The cutoff is derived from the same per-image cost the estimator
// uses, so the trigger and the type decision agree with each other.
func imageCutoff(window int) int {
	if window <= 0 {
		return 1 << 30 // no window info: the full pass is the only safe choice
	}
	budget := window * imageContextShare / 100
	c := (budget + llm.ImageTokenCost - 1) / llm.ImageTokenCost // ceil
	if c < 1 {
		c = 1
	}
	return c
}

// compactNow picks the compaction type by what is actually eating the
// window — the field redesign:
//
//	MANY screenshots (>= imageCutoff): the images ARE the context.
//	Type 1 asks the model for one short summary per screenshot, swaps
//	each image part for its summary — every word of text stays verbatim
//	— and re-prefills the whole smaller history so the next turn is
//	fast.
//
//	FEW screenshots (< imageCutoff): text dominates, image summaries
//	would free almost nothing. Type 2 is the full GOAL/DONE/STATE/OPEN
//	pass that rebuilds the task from a summary.
//
// Type 1 failing (model error, unusable reply) falls through to type 2;
// so does a type 1 that leaves the window still over the threshold.
func (a *Agent) compactNow(ctx context.Context, t *taskState) {
	n := 0
	for _, m := range t.transcript {
		if hasImage(m) {
			n++
		}
	}
	if n >= imageCutoff(a.deps.ContextWindow) {
		if a.compactBySummarizingImages(ctx, t) {
			// the swap freed the image bulk; text can still fill the
			// window on a long task — same check, same turn
			if est := llm.EstimateTokens(t.transcript); est < a.deps.ContextWindow*80/100 {
				return
			}
		}
	}
	a.compact(ctx, t)
}

// compactBySummarizingImages is the type-1 compaction: summarize every
// screenshot in the transcript, swap each for its one-line summary,
// then re-prime the server's prompt cache with the new prefix (the old
// one broke at the first swapped image).
func (a *Agent) compactBySummarizingImages(ctx context.Context, t *taskState) bool {
	n := 0
	for _, m := range t.transcript {
		if hasImage(m) {
			n++
		}
	}
	if n == 0 {
		return false
	}
	a.deps.Bus.Publish(bus.Notice{Text: fmt.Sprintf("context is nearly full — summarizing %d screenshots…", n)})
	var parts []llm.Part
	parts = append(parts, llm.Part{Text: "Below are numbered screenshots from an ongoing desktop task. For EACH one write exactly one short line:\nN: what the screen showed at that point\nNumber every line 1.." + strconv.Itoa(n) + ", no other text."})
	k := 0
	for _, m := range t.transcript {
		for _, p := range m.Parts {
			if p.Image != nil {
				k++
				parts = append(parts, llm.Part{Text: fmt.Sprintf("\nSCREENSHOT %d:", k)}, p)
			}
		}
	}
	// free text (Reasoning), like the other compaction channel — a
	// grammar-constrained request could not produce the numbered list
	resp, err := a.deps.ModelIface.Complete(ctx, llm.Request{
		Messages: []llm.Message{
			llm.Sys("You are the screenshot-compression channel of a desktop agent. You compress screenshots into one-line factual descriptions a later reasoning pass can rely on. No preamble, no commentary, only the numbered lines."),
			llm.User(parts...),
		},
		Reasoning: true,
		MaxTokens: 120*n + 120,
	})
	if err != nil {
		a.deps.Logger.Printf("image compaction failed: %v", err)
		return false
	}
	summaries := parseNumberedLines(resp.Text, n)
	if summaries == nil {
		a.deps.Logger.Printf("image compaction reply unusable (%d chars); falling back to the full pass", len(resp.Text))
		return false
	}
	// the swap: image parts become their summaries, every other part
	// stays exactly as it was — the whole point of type 1 is that NO
	// text is ever rewritten
	k = 0
	for i := range t.transcript {
		swapped := make([]llm.Part, 0, len(t.transcript[i].Parts))
		for _, p := range t.transcript[i].Parts {
			if p.Image != nil {
				k++
				swapped = append(swapped, llm.Part{Text: fmt.Sprintf("[screenshot %d summarized: %s]", k, summaries[k-1])})
			} else {
				swapped = append(swapped, p)
			}
		}
		t.transcript[i].Parts = swapped
	}
	// re-prefill: the prompt cache broke at the first swap, so the next
	// turn would pay the whole prefill. Pay it NOW, inside the visible
	// compaction pause — the next turn then starts fast. One token is
	// enough (the warm-up request uses the same shape).
	if _, err := a.deps.ModelIface.Complete(ctx, llm.Request{Messages: append([]llm.Message(nil), t.transcript...), MaxTokens: 1}); err != nil {
		a.deps.Logger.Printf("image compaction re-prefill failed: %v", err)
	}
	a.deps.Logger.Printf("image compaction: %d screenshots swapped for summaries, context re-prefilled", n)
	return true
}

// parseNumberedLines extracts "N: text" lines from a free-text reply.
// Every number 1..n must appear; anything missing or duplicated past
// coverage returns nil so the caller can fall back to full compaction.
var numberedLine = regexp.MustCompile(`(?im)^\s*(?:screenshot\s*)?(\d+)\s*[:.)\-]\s*(\S.*)$`)

func parseNumberedLines(s string, n int) []string {
	out := make([]string, n)
	seen := make([]bool, n)
	for _, m := range numberedLine.FindAllStringSubmatch(s, -1) {
		k, err := strconv.Atoi(m[1])
		if err != nil || k < 1 || k > n || seen[k-1] {
			continue
		}
		seen[k-1] = true
		out[k-1] = strings.TrimSpace(m[2])
	}
	for _, ok := range seen {
		if !ok {
			return nil
		}
	}
	return out
}

// compact performs the type-2 (full) compaction pass: GOAL/DONE/STATE/OPEN.
func (a *Agent) compact(ctx context.Context, t *taskState) {
	// compaction is a visible model roundtrip in the middle of a task:
	// say so, or the chat looks stuck for no reason the user can see
	a.deps.Bus.Publish(bus.Notice{Text: "context is nearly full — summarizing the task so far…"})
	prompt := append([]llm.Message(nil), t.transcript...)
	prompt = append(prompt, llm.Sys(
		"Compress the task history above into exactly four lines, each starting with the exact label, no extra formatting:\n"+
			"GOAL: <the user's objective>\n"+
			"DONE: <executed actions and shell outputs, so nothing is ever re-run>\n"+
			"STATE: <what is currently visible/open on screen>\n"+
			"OPEN: <remaining steps or pending questions>"))
	resp, err := a.deps.ModelIface.Complete(ctx, llm.Request{Messages: prompt, Reasoning: true, MaxTokens: 300})
	if err != nil {
		a.deps.Logger.Printf("compaction failed: %v", err)
		return
	}
	if !validCompaction(resp.Text) {
		a.deps.Logger.Printf("compaction response invalid; deferring")
		return
	}
	// rebuild: system + compacted block + newest live image turn
	kept := []llm.Message{t.transcript[0]} // system prompt
	kept = append(kept, llm.UserText("[CONTEXT SUMMARY]\n"+strings.TrimSpace(resp.Text)))
	for i := len(t.transcript) - 1; i > 0; i-- {
		if hasImage(t.transcript[i]) {
			kept = append(kept, stripToImage(t.transcript[i]))
			break
		}
	}
	t.transcript = kept
	a.deps.Logger.Printf("compacted transcript to %d messages", len(kept))
}

func hasImage(m llm.Message) bool {
	for _, p := range m.Parts {
		if p.Image != nil {
			return true
		}
	}
	return false
}

func stripToImage(m llm.Message) llm.Message {
	var parts []llm.Part
	for _, p := range m.Parts {
		if p.Image != nil {
			parts = append(parts, p)
		}
	}
	return llm.Message{Role: m.Role, Parts: parts}
}

func validCompaction(s string) bool {
	for _, k := range []string{"GOAL:", "DONE:", "STATE:", "OPEN:"} {
		if !strings.Contains(s, k) {
			return false
		}
	}
	return true
}

// --- helpers -----------------------------------------------------------

// normalizedToPixel maps a 0..1000 normalized coordinate onto frame pixels.
func normalizedToPixel(n, max int) int {
	if max <= 0 {
		return 0
	}
	v := n * max / 1000
	if v > max-1 {
		v = max - 1
	}
	if v < 0 {
		v = 0
	}
	return v
}

// encodeFrame downscales to at most 1600px wide and JPEG-encodes.
func encodeFrame(img image.Image) []byte {
	if img == nil {
		return nil
	}
	b := img.Bounds()
	dst := img
	if b.Dx() > 1600 {
		w := 1600
		h := int(float64(b.Dy()) * 1600.0 / float64(b.Dx()))
		if h < 1 {
			h = 1
		}
		out := image.NewRGBA(image.Rect(0, 0, w, h))
		xdraw.CatmullRom.Scale(out, out.Bounds(), img, b, xdraw.Over, nil)
		dst = out
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 80}); err != nil {
		return nil
	}
	return buf.Bytes()
}

// --- transcript appends with live-image budget -------------------------

func (t *taskState) appendUser(m llm.Message)      { t.append(m) }
func (t *taskState) appendAssistant(m llm.Message) { t.append(m) }

func (t *taskState) append(m llm.Message) {
	t.transcript = append(t.transcript, m)
	// Keep only the LAST live screenshot; older ones become text
	// markers. The model only ever acts on the newest frame, and every
	// extra live image in the history both re-prefills ~1200 tokens and
	// invalidates the server's prompt cache from that turn onward — on
	// a small local VLM two live images roughly tripled the per-turn
	// prefill for nothing.
	seen := 0
	for i := len(t.transcript) - 1; i >= 0; i-- {
		msg := &t.transcript[i]
		if !hasImage(*msg) {
			continue
		}
		seen++
		if seen > 1 {
			for j := range msg.Parts {
				if msg.Parts[j].Image != nil {
					msg.Parts[j] = llm.Part{Text: "[older screenshot omitted]"}
				}
			}
		}
	}
}

// Bus exposes the event bus for UI wiring and tests.
func (a *Agent) Bus() *bus.Bus { return a.deps.Bus }
