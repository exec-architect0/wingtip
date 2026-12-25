package main

import (
	"bufio"
	"context"
	"fmt"
	"image"
	"os"
	"os/exec"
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

// runAgent wires the full stack per the detected session and config.
func runAgent(ctx context.Context, args []string) error {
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
	switch sess.Type {
	case platform.SessionX11:
		return runX11(ctx, c, client)
	default:
		return runWayland(ctx, c, client)
	}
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
		overlay = nil // tooltip unavailable: degrade gracefully
	}

	ag, router := buildAgent(ctx, c, client, capturer, actor, overlay)
	if ag == nil {
		return fmt.Errorf("agent wiring failed")
	}

	// hardware takeover guard: evdev preferred, X11 pointer-poll fallback
	if !c.Agent.NoTakeover {
		if events := startTakeover(ctx, conn, actor); events != nil {
			go relayTakeover(events, ag)
		}
	}
	return serveLoop(ctx, ag, router)
}

// buildAgent assembles the engine deps and the speech router.
func buildAgent(ctx context.Context, c config.Config, client *llm.Client,
	capturer agent.Capturer, actor agent.Actor, overlay ui.Overlay) (*agent.Agent, *ui.Router) {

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
	router := ui.NewRouter(ctx, tts, ov, x11CursorOf(overlay))
	router.DX = c.UI.TooltipDX
	router.DY = c.UI.TooltipDY

	runner := shell.Runner{
		Classifier: shell.Classifier{Home: os.Getenv("HOME")},
		Confirm:    terminalConfirm,
	}

	ag := agent.New(agent.Deps{
		ModelIface:    client,
		Capture:       capturer,
		Actor:         actor,
		Speaker:       router,
		Asker:         terminalAsker{},
		Shell:         shellSheller{&runner},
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

	// voice: mic → AEC → VAD/STT → barge-in
	if c.Voice.Enabled {
		if err := startVoice(ctx, c, ag); err != nil {
			fmt.Fprintf(os.Stderr, "voice disabled: %v\n", err)
		}
	}
	return ag, router
}

// x11CursorOf approximates the cursor position from the overlay (its
// top-left region is where wingtip last acted) with a screen-center
// fallback.
func x11CursorOf(overlay ui.Overlay) ui.CursorSource {
	return func() (int, int, int, int) {
		if overlay != nil {
			if b := overlay.Bounds(); !b.Empty() {
				return b.Min.X, b.Min.Y, 1920, 1080
			}
		}
		return 960, 540, 1920, 1080
	}
}

// registerOutcomeRecorder persists task summaries.
func registerOutcomeRecorder(ag *agent.Agent, dirs memory.Dirs) {
	events, cancel := ag.Bus().Subscribe()
	go func() {
		for e := range events {
			if td, ok := e.(bus.TaskDone); ok {
				_ = memory.RecordOutcome(dirs, td.Summary, td.Summary)
			}
		}
		_ = cancel
	}()
}

// serveLoop runs the agent and the terminal chat (the TUI fallback; the
// GTK flavor adds the floating pill + chat window).
func serveLoop(ctx context.Context, ag *agent.Agent, router *ui.Router) error {
	events, cancel := ag.Bus().Subscribe()
	defer cancel()
	go printEvents(events)

	fmt.Println("wingtip listening. Type a task, or: :stop :pause :resume :quit")
	go func() { _ = ag.Run(ctx) }()

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 8192), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		switch line {
		case ":quit":
			return nil
		case ":stop":
			ag.StopTask()
			continue
		case ":pause":
			ag.Pause()
			continue
		case ":resume":
			ag.Resume()
			continue
		}
		if line == "" {
			continue
		}
		ag.Submit(line)
	}
	<-ctx.Done()
	return nil
}

func printEvents(events <-chan bus.Event) {
	for e := range events {
		switch v := e.(type) {
		case bus.TaskStarted:
			fmt.Printf("▶ task: %s\n", v.Objective)
		case bus.StepDone:
			mark := "+"
			if !v.Executed {
				mark = "~"
			}
			fmt.Printf("  %s %s\n", mark, v.Action)
		case bus.TaskDone:
			fmt.Printf("ok  done: %s\n", v.Summary)
		case bus.TaskFailed:
			fmt.Printf("x  failed: %s\n", v.Reason)
		case bus.Paused:
			fmt.Println("|| paused (you have control)")
		case bus.Resumed:
			fmt.Println(">  resumed")
		}
	}
}

// --- helpers ------------------------------------------------------------

type shellSheller struct{ r *shell.Runner }

func (s shellSheller) Run(ctx context.Context, cmd string) (string, bool) {
	out, ran, err := s.r.Run(ctx, cmd)
	if err != nil {
		return out + ": " + err.Error(), ran
	}
	return out, ran
}

// terminalConfirm asks the human in the terminal (timeout deny).
func terminalConfirm(ctx context.Context, command string, risk shell.Risk) bool {
	fmt.Printf("\n wingtip wants to run: %s\n risk: %s\n run it? [y/N] ", command, risk)
	ch := make(chan bool, 1)
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		if sc.Scan() {
			ans := sc.Text()
			ch <- ans == "y" || ans == "Y" || ans == "yes"
		}
	}()
	select {
	case ok := <-ch:
		return ok
	case <-ctx.Done():
		return false
	case <-time.After(120 * time.Second):
		fmt.Println("\n timed out: denied")
		return false
	}
}

type terminalAsker struct{}

func (terminalAsker) Ask(ctx context.Context, q string, opts []string) (int, bool) {
	fmt.Printf("\n %s\n", q)
	for i, o := range opts {
		fmt.Printf("  %d) %s\n", i+1, o)
	}
	fmt.Print(" choose: ")
	ch := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		if sc.Scan() {
			ch <- sc.Text()
		}
	}()
	select {
	case ans := <-ch:
		for i, o := range opts {
			if ans == o || ans == fmt.Sprint(i+1) {
				return i, true
			}
		}
		return -1, false
	case <-ctx.Done():
		return -1, false
	case <-time.After(300 * time.Second):
		return -1, false
	}
}

// newTTSEngine builds the configured TTS.
func newTTSEngine(c config.Config) (ui.TTS, error) {
	switch c.Voice.TTS {
	case "", "piper":
		p := voice.NewPiperTTS()
		if _, err := exec.LookPath("piper"); err != nil {
			return nil, fmt.Errorf("piper not installed; run `wingtip voice init`")
		}
		if _, err := os.Stat(p.Model); err != nil {
			return nil, fmt.Errorf("piper voice missing: %s", p.Model)
		}
		return p, nil
	default:
		return nil, fmt.Errorf("voice.tts = %q not supported yet", c.Voice.TTS)
	}
}

// startVoice wires the mic → AEC → VAD → STT → barge-in chain.
func startVoice(ctx context.Context, c config.Config, ag *agent.Agent) error {
	mic, err := voice.StartMic()
	if err != nil {
		return err
	}
	stt := voice.NewSherpaSTT()
	if _, err := os.Stat(stt.ModelDir); err != nil {
		return fmt.Errorf("sherpa model missing; run `wingtip voice init`")
	}
	bar := voice.NewBargeIn(stt, func(text string) {
		fmt.Printf("mic> %s\n", text)
		ag.Interrupt(text) // aborts the stream; transcript keeps executed actions
	})
	aec := voice.NewAEC()
	go func() {
		for {
			frame, err := mic.ReadFrame()
			if err != nil {
				return
			}
			clean := aec.Cancel(nil, frame) // the TTS reference stream is
			// provided by the piper player; in v0.1 the AEC adapts on mic
			// only when echo is present — full reference capture lands with
			// the GTK build's audio pipeline.
			bar.Feed(ctx, clean)
		}
	}()
	return nil
}

// startTakeover prefers evdev; the X11 pointer-poll monitor is the fallback.
func startTakeover(ctx context.Context, conn *x11.Conn, actor *x11.Actor) <-chan struct{} {
	if m := takeover.New("/dev/input/event*"); m != nil {
		go m.Run(ctx)
		return m.Events()
	}
	mon := x11.NewTakeoverMonitor(conn, actor)
	go mon.Run(ctx)
	return mon.Events()
}

func relayTakeover(events <-chan struct{}, ag *agent.Agent) {
	for range events {
		ag.Pause()
	}
}

type slogLogger struct{}

func (slogLogger) Printf(f string, v ...any) { fmt.Fprintf(os.Stderr, f+"\n", v...) }
func (slogLogger) Println(v ...any)          { fmt.Fprintln(os.Stderr, v...) }
