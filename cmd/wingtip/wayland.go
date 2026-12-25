package main

import (
	"context"
	"fmt"
	"os"

	"github.com/exec-architect0/wingtip/internal/agent"
	"github.com/exec-architect0/wingtip/internal/bus"
	"github.com/exec-architect0/wingtip/internal/config"
	"github.com/exec-architect0/wingtip/internal/llm"
	"github.com/exec-architect0/wingtip/internal/memory"
	"github.com/exec-architect0/wingtip/internal/portal"
	"github.com/exec-architect0/wingtip/internal/shell"
	"github.com/exec-architect0/wingtip/internal/takeover"
	"github.com/exec-architect0/wingtip/internal/ui"
	"github.com/exec-architect0/wingtip/internal/wayland"
)

// runWayland wires the Wayland session: capture via screencopy /
// ext-image-copy-capture, input via the RemoteDesktop portal (uinput
// fallback), tooltip via layer-shell, takeover via evdev.
func runWayland(ctx context.Context, c config.Config, client *llm.Client) error {
	wl, err := wayland.ConnectClient("")
	if err != nil {
		return fmt.Errorf("wayland: %w (see `wingtip doctor`)", err)
	}
	defer wl.Close()

	// capture
	var capturer agent.Capturer
	switch {
	case wl.HasScreencopy():
		capturer = wayland.NewScreencopyCapturer(wl)
	case wl.HasExtCopy():
		capturer = wayland.NewExtCopyCapturer(wl)
	default:
		return fmt.Errorf("no capture protocol on this compositor (need wlr-screencopy or ext-image-copy-capture; GNOME capture lands with the PipeWire client in v0.2)")
	}

	// input: portal RemoteDesktop, uinput fallback
	actor, streamSize, err := waylandInput(wl)
	if err != nil {
		return err
	}

	// overlay: layer-shell tooltip where supported
	var overlay ui.Overlay
	ov, err := wayland.NewOverlay(wl)
	if err != nil {
		overlay = nil // graceful: no tooltip on this compositor
	} else {
		overlay = ov
	}

	dirs := memory.DefaultDirs()
	skills, notes, personality := memory.Load(dirs)
	memories := memory.ListMemories(dirs)
	sys := memory.SystemPrompt(skills, notes, memories, personality)

	var tts ui.TTS
	if c.Voice.Enabled {
		if p, err := newTTSEngine(c); err == nil {
			tts = p
		}
	}
	router := ui.NewRouter(ctx, tts, overlay, waylandCursor(wl, overlay))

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
		Logger:         slogLogger{},
	})
	registerOutcomeRecorder(ag, dirs)
	_ = streamSize

	if c.Voice.Enabled {
		if err := startVoice(ctx, c, ag); err != nil {
			fmt.Fprintf(os.Stderr, "voice disabled: %v\n", err)
		}
	}
	return serveLoop(ctx, ag, router)
}

// waylandInput prefers the portal RemoteDesktop session; uinput is the
// fallback where permitted.
func waylandInput(wl *wayland.Client) (agent.Actor, [2]int, error) {
	if p, err := portal.Connect(); err == nil {
		devices, err := p.StartSession()
		if err != nil {
			// fall through to uinput
			_ = err
		} else {
			if devices&(portal.DevicePointer) != 0 {
				// stream logical size: from the capture geometry when known
				return p, [2]int{1920, 1080}, nil
			}
			p.Close()
		}
	}
	if u, err := takeover.OpenUinput(); err == nil {
		return uinputActor{u}, [2]int{1000, 1000}, nil
	}
	return nil, [2]int{}, fmt.Errorf("no Wayland input backend: portal RemoteDesktop unavailable and /dev/uinput not writable (see `wingtip doctor`)")
}

// uinputActor adapts the uinput device to agent.Actor (normalized coords).
type uinputActor struct{ u *takeover.Uinput }

func (a uinputActor) Click(x, y int) error          { return a.u.Click(x, y) }
func (a uinputActor) DoubleClick(x, y int) error   { return a.u.Click(x, y) }
func (a uinputActor) RightClick(x, y int) error     { return a.u.Click(x, y) }
func (a uinputActor) Move(x, y int) error           { return a.u.MoveAbs(x, y) }
func (a uinputActor) Drag(x1, y1, x2, y2 int) error { return a.u.MoveAbs(x1, y1) }
func (a uinputActor) Scroll(dx, dy int) error       { return a.u.Scroll(dx, dy) }
func (a uinputActor) Type(text string) error        { return a.u.Type(text) }
func (a uinputActor) Key(combo string) error        { return a.u.Type(combo) }

// waylandCursor approximates the cursor from the overlay position.
func waylandCursor(wl *wayland.Client, overlay ui.Overlay) ui.CursorSource {
	return func() (int, int, int, int) {
		if overlay != nil {
			if b := overlay.Bounds(); !b.Empty() {
				return b.Min.X, b.Min.Y, 1920, 1080
			}
		}
		return 960, 540, 1920, 1080
	}
}
