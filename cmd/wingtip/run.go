package main

import (
	"bufio"
	"context"
	"fmt"
	"image"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/exec-architect0/wingtip/internal/agent"
	"github.com/exec-architect0/wingtip/internal/bus"
	"github.com/exec-architect0/wingtip/internal/config"
	"github.com/exec-architect0/wingtip/internal/llm"
	"github.com/exec-architect0/wingtip/internal/memory"
	"github.com/exec-architect0/wingtip/internal/platform"
	"github.com/exec-architect0/wingtip/internal/shell"
	"github.com/exec-architect0/wingtip/internal/takeover"
	"github.com/exec-architect0/wingtip/internal/ui"
	"github.com/exec-architect0/wingtip/internal/voice"
	"github.com/exec-architect0/wingtip/internal/x11"
)

// startLog reports startup progress to stderr — unconditionally. A
// startup step that hangs must never be silent: with one line per
// stage, a frozen wingtip names the stage it froze at.
func startLog(format string, v ...any) {
	fmt.Fprintf(os.Stderr, "wingtip: "+format+"\n", v...)
}

// armExitWatchdog guarantees Ctrl+C ALWAYS terminates wingtip. SIGINT
// cancels the run context, but a backend wedged in a call that never
// selects on it (an unbounded D-Bus reply, a stuck cgo wait) used to
// leave the process unkillable short of SIGKILL. After the grace
// period the watchdog forces the exit and says why.
func armExitWatchdog(ctx context.Context, grace time.Duration, force func(string)) (disarm func()) {
	stopped := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			startLog("interrupt received — shutting down…")
			select {
			case <-stopped:
			case <-time.After(grace):
				force("shutdown is stuck (a backend is not responding) — forcing exit; please report this with the last startup line above")
			}
		case <-stopped:
		}
	}()
	return func() { close(stopped) }
}

// runAgent wires the full stack per the detected session and config.
func runAgent(ctx context.Context, args []string) error {
	// the one guarantee the user must never lose: Ctrl+C terminates
	disarm := armExitWatchdog(ctx, 3*time.Second, func(msg string) {
		startLog("%s", msg)
		os.Exit(130)
	})
	defer disarm()

	c, err := config.Load()
	if err != nil {
		return err
	}
	// 1. a desktop session comes first: nothing is downloaded or started
	// on a headless machine
	sess := platform.Detect(nil)
	switch sess.Type {
	case platform.SessionX11, platform.SessionWayland:
	default:
		return fmt.Errorf("wingtip needs a desktop session (DISPLAY or WAYLAND_DISPLAY); `wingtip doctor` explains")
	}

	// 2. inference engine (GBNF enforcement is verified before any task)
	client, server, err := engineFor(ctx, c)
	if err != nil {
		return err
	}
	if server != nil {
		defer server.Stop()
	}

	// 3. backends by session
	startLog("startup: config loaded, session %s, model %s", sess.Type, c.Inference.BaseURL)
	runErr := error(nil)
	switch sess.Type {
	case platform.SessionX11:
		runErr = runX11(ctx, c, client)
	default:
		runErr = runWayland(ctx, c, client)
	}
	// a managed llama-server that died mid-run shows up as a pile of
	// connection errors — say what actually happened (its stderr was
	// already streamed to the terminal at startup)
	if runErr != nil && server != nil {
		if exited, xerr := server.Exited(); exited {
			return fmt.Errorf("%w\n(the managed llama-server exited: %v — its stderr was printed at startup)", runErr, xerr)
		}
	}
	return runErr
}

func runX11(ctx context.Context, c config.Config, client *llm.Client) error {
	conn, err := x11.Connect("")
	if err != nil {
		return err
	}
	defer conn.Close()

	capturer := x11.NewCapturer(conn)
	actor, err := x11.NewActor(conn)
	if err != nil {
		return err
	}
	overlay, err := x11.NewOverlay(conn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "wingtip: tooltip unavailable on this display (continuing without it): %v\n", err)
		overlay = nil // tooltip unavailable: degrade gracefully — but say so
	}

	ag, _, fe := buildAgent(ctx, c, client, capturer, actor, overlay, x11CursorOf(conn))
	if ag == nil {
		return fmt.Errorf("agent wiring failed")
	}

	// hardware takeover guard: evdev preferred, X11 pointer-poll fallback
	if !c.Agent.NoTakeover {
		if events := startTakeover(ctx, conn, actor); events != nil {
			go relayTakeover(events, ag, selfInputOf(fe))
		}
	}
	return serveLoop(ctx, ag, fe)
}

// selfInputSource is a front end that can timestamp input landing on
// its own window (the GTK chat). The takeover guard uses it to tell
// interaction with wingtip's UI apart from a desktop grab.
type selfInputSource interface {
	LastSelfInput() (time.Time, bool)
}

// selfInputOf adapts any front end to the guard's correlation hook.
func selfInputOf(fe frontEnd) func() (time.Time, bool) {
	if s, ok := fe.(selfInputSource); ok {
		return s.LastSelfInput
	}
	return nil
}

// frontEnd is the human interface: command confirmations, choice
// questions and the interactive loop. The terminal chat and the GTK
// chat implement it; the agent cannot tell them apart.
type frontEnd interface {
	Confirm(ctx context.Context, command string, risk shell.Risk) bool
	Ask(ctx context.Context, question string, options []string) (int, bool)
	Serve(ctx context.Context, ag *agent.Agent) error
	// Label names the front end in the startup log: with chat="auto"
	// the conversation can land in a GTK window or the terminal, and a
	// user staring at an empty terminal needs to be told WHERE it went
	// before they conclude wingtip hung.
	Label() string
}

// buildAgent assembles the engine deps, the speech router and the
// selected front end (GTK chat or terminal chat).
func buildAgent(ctx context.Context, c config.Config, client *llm.Client,
	capturer agent.Capturer, actor agent.Actor, overlay ui.Overlay, cursor ui.CursorSource) (*agent.Agent, *ui.Router, frontEnd) {

	dirs := memory.DefaultDirs()
	skills, notes, personality := memory.Load(dirs)
	memories := memory.ListMemories(dirs)
	sys := memory.SystemPrompt(skills, notes, memories, personality)

	// TTS engine (voice mode)
	var tts ui.TTS
	if c.Voice.Enabled {
		if p, err := newTTSEngine(c); err == nil {
			tts = p
		}
	}
	var ov ui.Overlay
	if overlay != nil {
		ov = overlay
	}
	router := ui.NewRouter(ctx, tts, ov, cursor)
	router.DX = c.UI.TooltipDX
	router.DY = c.UI.TooltipDY
	// a failed TTS engine used to be pure silence with zero diagnostics;
	// now every failure is at least on stderr
	router.Logger = func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "wingtip: voice: "+format+"\n", args...)
	}

	fe := newFrontend(c)
	runner := shell.Runner{
		Classifier: shell.NewClassifier(),
		Confirm:    fe.Confirm,
	}

	ag := agent.New(agent.Deps{
		ModelIface:    client,
		Lenient:       !c.Grammared(), // api mode: recover slips, never execute garbage
		Capture:       capturer,
		Actor:         actor,
		Speaker:       router,
		Asker:         fe,
		Shell:         shell.Sheller{Runner: &runner},
		SysPrompt:     func() string { return sys },
		Bus:           bus.New(),
		ContextWindow: c.EffectiveContext(),
		OverlayRect: func() image.Rectangle {
			if overlay == nil {
				return image.Rectangle{}
			}
			return overlay.Bounds()
		},
		Logger: slogLogger{},
	})
	registerOutcomeRecorder(ag, dirs)
	wireSessionStart(ctx, client, ag)
	startVoiceIfEnabled(ctx, c, ag, tts, router)
	return ag, router, fe
}

// wireSessionStart hooks the client's observability and fires the
// startup warm-up. ONE function, called by BOTH session assemblies
// (X11 and Wayland) — the Wayland path once missed this whole block
// because the two assemblies drifted apart, and the user's real laptop
// is Wayland: no warm-up, no phase boundary, no timing lines, exactly
// the "waits for the user to say something" bug shipped anyway.
func wireSessionStart(ctx context.Context, client *llm.Client, ag *agent.Agent) {
	// the phase boundary: the client fires OnFirstByte the instant the
	// server emits its first generated token — that moment is exactly
	// "processing → thinking". Per-stream timing (prefill vs
	// generation) goes to the startup log: the two numbers that tell a
	// user WHICH side is slow.
	client.OnFirstByte = ag.ModelThinking
	client.Log = func(format string, args ...any) {
		startLog(format, args...)
	}
	// THE startup fix: fire the system prompt at the server NOW, before
	// any user task exists — the cold costs (weight load, prompt
	// prefill) are paid in the background while the status honestly
	// shows "processing", instead of silently inside the user's first
	// task. The field report named it: wingtip "waits for the user to
	// say something" before sending anything. No screenshot goes out:
	// under the explicit-vision policy the model earns eyes by asking
	// (/V) or acting.
	startLog("model: warming the server (system prompt)…")
	go ag.Warmup(ctx)
}

// startVoiceIfEnabled wires the mic → AEC → VAD/STT → barge-in chain —
// shared by both session assemblies for the same no-drift reason.
func startVoiceIfEnabled(ctx context.Context, c config.Config, ag *agent.Agent, tts ui.TTS, router *ui.Router) {
	if c.Voice.Enabled {
		if err := startVoice(ctx, c, ag, tts, router); err != nil {
			fmt.Fprintf(os.Stderr, "voice disabled: %v\n", err)
		}
	}
}

// x11CursorOf reports the real pointer position and the real screen size
// (X11 pixels, which is what the capture and the tooltip use). The center
// of the screen is only the fallback for the instant before the server
// answers its first QueryPointer.
func x11CursorOf(conn *x11.Conn) ui.CursorSource {
	return func() (int, int, int, int) {
		w, h := conn.Geometry()
		x, y, ok := conn.QueryPointer()
		if !ok {
			return w / 2, h / 2, w, h
		}
		return x, y, w, h
	}
}

// registerOutcomeRecorder persists task summaries with the objective
// they belong to (the memory's GOAL line used to duplicate the summary).
func registerOutcomeRecorder(ag *agent.Agent, dirs memory.Dirs) {
	events, cancel := ag.Bus().Subscribe()
	go func() {
		for e := range events {
			if td, ok := e.(bus.TaskDone); ok {
				objective := td.Objective
				if objective == "" {
					objective = td.Summary // older publishers carry no objective
				}
				if merr := memory.RecordOutcome(dirs, objective, td.Summary); merr != nil {
					fmt.Fprintf(os.Stderr, "wingtip: could not record task memory: %v\n", merr)
				}
			}
		}
		_ = cancel
	}()
}

// serveLoop runs the agent behind the selected front end. With the
// GUI the terminal stays free for stderr; the terminal chat owns stdin.
func serveLoop(ctx context.Context, ag *agent.Agent, fe frontEnd) error {
	startLog("chat: opening the front end (%s)…", fe.Label())
	go func() {
		if err := ag.Run(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "wingtip: agent loop: %v\n", err)
		}
	}()
	return fe.Serve(ctx, ag)
}

func printEvents(events <-chan bus.Event) {
	for e := range events {
		switch v := e.(type) {
		case bus.TaskStarted:
			fmt.Printf("You: %s\n", v.Objective)
		case bus.Said:
			fmt.Printf("wingtip: %s\n", v.Text)
		case bus.Notice:
			fmt.Printf("  · %s\n", v.Text)
		case bus.StepDone:
			mark := "·"
			if !v.Executed {
				mark = "–"
			}
			fmt.Printf("  %s %s\n", mark, v.Action)
		case bus.TaskDone:
			fmt.Println("  ✓ done")
		case bus.TaskFailed:
			fmt.Printf("  ✗ failed: %s\n", v.Reason)
		case bus.Paused:
			fmt.Println("  · paused (you have control)")
		case bus.Resumed:
		case bus.UserSteered:
			// words that steer the running task are the user's words;
			// print them exactly like a fresh task's objective
			fmt.Printf("You: %s\n", v.Text)
		case bus.Stopped:
			fmt.Println("  ✓ stopped")
		}
	}
}

// --- terminal front end ---------------------------------------------------

// termUI owns stdin. A typed line goes to the confirmation or the question
// that is waiting for it, and to the task loop only when none is. With
// one reader, an answer can neither be taken by a prompt that already
// timed out nor be submitted as a task.
type termUI struct {
	mu      sync.Mutex
	waiting chan string // receives the next typed line while a prompt waits
}

// answer delivers line to the waiting prompt, if there is one.
func (t *termUI) answer(line string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	select {
	case t.waiting <- line:
		return true
	default:
	}
	return false
}

// prompt prints a question and waits for one line, the end of the task or
// the timeout, whichever comes first.
func (t *termUI) prompt(ctx context.Context, text string, timeout time.Duration) (string, bool) {
	// unbuffered: a typed line only counts as delivered when the prompt
	// actually receives it. With a buffer, a line landing in the channel
	// at the same instant the prompt picks its timeout branch was
	// swallowed — and the caller was told it had been consumed.
	ch := make(chan string)
	t.mu.Lock()
	t.waiting = ch
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		if t.waiting == ch {
			t.waiting = nil
		}
		t.mu.Unlock()
	}()
	fmt.Print(text)
	select {
	case line := <-ch:
		return line, true
	case <-ctx.Done():
		return "", false
	case <-time.After(timeout):
		fmt.Println("\n timed out")
		return "", false
	}
}

// Confirm asks whether a command may run; no answer denies it.
func (t *termUI) Confirm(ctx context.Context, command string, risk shell.Risk) bool {
	line, ok := t.prompt(ctx, fmt.Sprintf("\n wingtip wants to run: %s\n risk: %s\n run it? [y/N] ", command, risk), 2*time.Minute)
	return ok && (line == "y" || line == "Y" || line == "yes")
}

// Ask shows a multiple-choice question; the answer is an option or its
// number.
func (t *termUI) Ask(ctx context.Context, q string, opts []string) (int, bool) {
	var b strings.Builder
	fmt.Fprintf(&b, "\n %s\n", q)
	for i, o := range opts {
		fmt.Fprintf(&b, "  %d) %s\n", i+1, o)
	}
	b.WriteString(" choose: ")
	line, ok := t.prompt(ctx, b.String(), 5*time.Minute)
	if !ok {
		return -1, false
	}
	for i, o := range opts {
		if line == o || line == strconv.Itoa(i+1) {
			return i, true
		}
	}
	return -1, false
}

// Serve reads stdin until :quit, the end of the input, or ctx ends.
// Without input the session goes on: the native GUI can still answer
// prompts. The scan runs in its own goroutine because a Read on a
// never-EOF stdin (a pipe, an idle terminal) cannot be cancelled —
// Serve itself must still return the moment the run context ends, or
// every shutdown trips the exit watchdog's "backend not responding"
// force-exit (observed live in the voice e2e run: clean exit took the
// full 3 s grace and blamed a stuck backend that was only stdin).
func (t *termUI) Serve(ctx context.Context, ag *agent.Agent) error {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 8192), 1<<20)
	events, cancel := ag.Bus().Subscribe()
	defer cancel()
	go printEvents(events)
	fmt.Println("wingtip listening. Type a task, or: :stop :pause :resume :quit")
	lines := make(chan string)
	go func() {
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case line, ok := <-lines:
			if !ok {
				return nil
			}
			if t.answer(line) {
				continue
			}
			switch line {
			case ":quit":
				return nil
			case ":stop":
				ag.StopTask()
			case ":pause":
				ag.Pause()
			case ":resume":
				ag.Resume()
			case "":
			default:
				ag.Submit(line)
			}
		}
	}
}

// newTTSEngine builds the configured TTS.
func newTTSEngine(c config.Config) (ui.TTS, error) {
	switch c.Voice.TTS {
	case "", "piper":
		p := voice.NewPiperTTS() // resolves PATH first, then the init download
		if p.Binary == "" {
			return nil, fmt.Errorf("piper not found; run `wingtip voice init`")
		}
		if _, err := os.Stat(p.Model); err != nil {
			return nil, fmt.Errorf("piper voice missing: %s", p.Model)
		}
		return p, nil
	default:
		return nil, fmt.Errorf("voice.tts = %q not supported yet", c.Voice.TTS)
	}
}

// startVoice wires the mic → AEC → VAD → STT → barge-in chain. The TTS
// engine's output tap is the AEC reference: what the speakers just
// played is cancelled from what the mic hears, so wingtip never listens
// to itself (the piper tap streams at the voice's own sample rate and
// AddRef resamples it onto the 16 kHz mic clock).
//
// Stage 1 of barge-in holds the agent AND ducks the speech router: the
// active utterance is cut and routine lines stay silent while the user
// talks. Stage 2 unducks on either outcome — a confirmed utterance
// interrupts (the reply speaks normally), a false alarm carries on.
//
// The mic subprocess is owned by ctx: when it is cancelled the watchdog
// closes the source, which kills the recorder and ends the read loop —
// the recorder never outlives the session.
func startVoice(ctx context.Context, c config.Config, ag *agent.Agent, tts ui.TTS, router *ui.Router) error {
	mic, err := voice.StartMic()
	if err != nil {
		return err
	}
	stt := voice.NewSherpaSTT()
	for _, f := range stt.Files() {
		if _, err := os.Stat(f); err != nil {
			mic.Close() // never started: the recorder must not linger
			return fmt.Errorf("sherpa model missing (%s); run `wingtip voice init`", f)
		}
	}
	// Warm the STT engine BEFORE the first word. The recognizer used to
	// load lazily on the first utterance, so the FIRST spoken line paid
	// the whole model load — the "insane latency between saying
	// something and it showing up" report. This also names the active
	// engine in the startup log: a machine without the shared library
	// silently fell back to the CLI (a cold ~3 s spawn per line) with
	// nothing in the log to say so.
	startLog("stt: warming the speech engine…")
	go func() {
		if engine, err := stt.Warm(); err == nil {
			startLog("stt: %s ready", engine)
		} else {
			startLog("stt: CLI fallback (%v) — every line cold-spawns; `wingtip voice init` installs the in-process engine", err)
		}
	}()
	bar := voice.NewBargeIn(stt, func(text string) {
		router.Unduck() // the reply must be audible again
		fmt.Printf("mic> %s\n", text)
		ag.Interrupt(text) // aborts the stream; transcript keeps executed actions
		ag.ReleaseHold()   // the utterance is over; the next task runs free
	})
	// stage 1 holds at speech onset and silences routine speech;
	// stage 2 either interrupts (above) or releases on a false alarm
	bar.OnSpeechStart = func() {
		ag.Hold()
		router.Duck()
	}
	bar.OnRejected = func() {
		ag.ReleaseHold()
		router.Unduck()
	}
	aec := voice.NewAEC()
	if p, ok := tts.(*voice.PiperTTS); ok {
		p.Tap = func(pcm []int16, rate int) { aec.AddRef(pcm, rate) }
	}
	go func() {
		<-ctx.Done()
		mic.Close()
	}()
	go func() {
		defer mic.Close() // reap the recorder subprocess when its stream dies
		for {
			frame, err := mic.ReadFrame()
			if err != nil {
				// a dead mic (device unplugged, PipeWire restart) used
				// to end voice SILENTLY for the rest of the session
				fmt.Fprintf(os.Stderr, "wingtip: voice input ended: %v\n", err)
				return
			}
			bar.Feed(ctx, aec.Cancel(nil, frame))
		}
	}()
	return nil
}

// startTakeover prefers evdev; the X11 pointer-poll monitor is the fallback.
func startTakeover(ctx context.Context, conn *x11.Conn, actor *x11.Actor) <-chan struct{} {
	if m := takeover.New(takeoverPattern()); m != nil {
		go m.Run(ctx)
		return m.Events()
	}
	mon := x11.NewTakeoverMonitor(conn, actor)
	go mon.Run(ctx)
	return mon.Events()
}

// takeoverPattern resolves the devices the guard watches. The default
// is every real input device; WINGTIP_TAKEOVER_DEVICES points the e2e
// suite at a FIFO that plays recorded kernel events, so the guard's
// whole path (evdev read → correlation → pause) is testable without
// needing actual hardware.
func takeoverPattern() string {
	if p := os.Getenv("WINGTIP_TAKEOVER_DEVICES"); p != "" {
		return p
	}
	return "/dev/input/event*"
}

// pauser is anything that can pause (the agent implements it; tests
// use a spy).
type pauser interface{ Pause() }

// relayTakeover pauses the agent on real human input. self, when the
// front end provides it, is the correlation filter: a click or key
// that landed on wingtip's OWN window is UI interaction, not a desktop
// grab — pausing on it was the "clicking the window pauses the agent.
// why?" report. The raw evdev event arrives a few dozen milliseconds
// BEFORE the GUI sees the same input (the kernel read beats the
// compositor round trip), so the check waits briefly, then looks back.
func relayTakeover(events <-chan struct{}, ag pauser, self func() (time.Time, bool)) {
	const settle = 150 * time.Millisecond
	for range events {
		if self != nil {
			time.Sleep(settle)
			if t, ok := self(); ok && time.Since(t) < 300*time.Millisecond {
				continue // wingtip's own window: interaction, not a grab
			}
		}
		ag.Pause()
	}
}

type slogLogger struct{}

func (slogLogger) Printf(f string, v ...any) { fmt.Fprintf(os.Stderr, f+"\n", v...) }
func (slogLogger) Println(v ...any)          { fmt.Fprintln(os.Stderr, v...) }

// Label names the terminal front end in the startup log.
func (t *termUI) Label() string { return "terminal chat" }
