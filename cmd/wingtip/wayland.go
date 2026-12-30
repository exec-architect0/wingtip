package main

import (
	"context"
	"fmt"
	"image"
	"os"
	"sync"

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

// portalStreamCapturer is a portal capturer that owns a PipeWire
// connection and must be torn down.
type portalStreamCapturer interface {
	agent.Capturer
	Close()
}

// runWayland wires the Wayland session: capture via screencopy /
// ext-image-copy-capture (and the portal ScreenCast + PipeWire client in
// the desktop build), input via the RemoteDesktop portal (uinput
// fallback), tooltip via layer-shell, takeover via evdev.
func runWayland(ctx context.Context, c config.Config, client *llm.Client) error {
	wl, err := wayland.ConnectClient("")
	if err != nil {
		return fmt.Errorf("wayland: %w (see `wingtip doctor`)", err)
	}
	defer wl.Close()

	// input first: the portal session serves capture too (a combined
	// RemoteDesktop+ScreenCast session grants input and one consent).
	// On compositors without capture protocols the portal is ALSO the
	// only capture source — an input-only session is useless there.
	needsPortalCapture := !wl.HasScreencopy() && !wl.HasExtCopy()
	actor, streamSize, err := waylandInput(wl, needsPortalCapture)
	if err != nil {
		return err
	}
	startLog("consent: input granted (stream size %dx%d)", streamSize[0], streamSize[1])

	// capture: compositor protocols first, portal ScreenCast (GNOME and
	// friends) as the fallback — riding the input session's stream
	var capturer agent.Capturer
	switch {
	case wl.HasScreencopy():
		startLog("capture: wlr-screencopy (compositor protocol)")
		capturer = wayland.NewScreencopyCapturer(wl)
	case wl.HasExtCopy():
		startLog("capture: ext-image-copy-capture (compositor protocol)")
		capturer = wayland.NewExtCopyCapturer(wl)
	default:
		p, ok := actor.(*portal.Actor)
		if !ok {
			return fmt.Errorf("no capture protocol on this compositor (need wlr-screencopy, ext-image-copy-capture, or a portal ScreenCast session)")
		}
		startLog("capture: connecting to the portal's PipeWire stream…")
		pc, err := portalCapture(ctx, p)
		if err != nil {
			return fmt.Errorf("portal capture: %w", err)
		}
		defer pc.Close()
		capturer = pc
		startLog("capture: portal stream connected")
	}

	// overlay: layer-shell tooltip where supported
	var overlay ui.Overlay
	ov, err := wayland.NewOverlay(wl)
	if err != nil {
		startLog("tooltip: unavailable on this compositor (continuing without it): %v", err)
		overlay = nil // graceful: no tooltip on this compositor — but say so
	} else {
		startLog("tooltip: ready")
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

	// a Wayland client cannot ask for the global pointer position, so the
	// tooltip follows the last position wingtip injected (and the real
	// stream size, never a hardcoded 1920x1080)
	track := newPointerTracker(streamSize[0], streamSize[1])
	actor = &trackingActor{Actor: actor, tracker: track}
	router := ui.NewRouter(ctx, tts, overlay, track.cursor())

	// the same front-end selection as X11: the GTK4 chat and pill when
	// the desktop stack is loadable, the terminal chat otherwise
	// (chat = "tui" forces the terminal)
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

	// the SAME session-start wiring as the X11 path: phase boundary,
	// stream timing, the startup warm-up. This block once drifted (the
	// Wayland assembly had none of it), and the user's real machine is
	// Wayland — the bugs only appeared there.
	wireSessionStart(ctx, client, ag)
	startVoiceIfEnabled(ctx, c, ag, tts, router)

	// hardware takeover: evdev is the only source on Wayland (there is no
	// global pointer to poll), and it is ignored for wingtip's own device
	if !c.Agent.NoTakeover {
		if m := takeover.New(takeoverPattern()); m != nil {
			go m.Run(ctx)
			go relayTakeover(m.Events(), ag, selfInputOf(fe))
		}
	}
	return serveLoop(ctx, ag, fe)
}

// waylandInput prefers the portal RemoteDesktop session; uinput is the
// fallback where permitted.
func waylandInput(wl *wayland.Client, captureNeedsPortal bool) (agent.Actor, [2]int, error) {
	var portalErr error
	if p, err := portal.Connect(); err == nil {
		devices, err := p.StartSession()
		if err != nil && portal.IsRetryableFailure(err) && !captureNeedsPortal {
			// a full combined session can die mid-flow on real desktops
			// (the backend crashing at Start shows up as "Remote peer
			// disconnected" or "interaction ended unexpectedly"). The
			// portal is bus-activated: a fresh connection gets a fresh
			// instance, and the minimal input-only flow is the shape
			// every backend supports — with capture coming from the
			// compositor protocols, input-only is fully functional.
			portalErr = err
			p.Close()
			if p2, err2 := portal.Connect(); err2 == nil {
				if devices2, serr := p2.StartSessionInputOnly(); serr == nil && devices2&(portal.DevicePointer) != 0 {
					return portalActor(p2, wl)
				} else if serr != nil {
					portalErr = fmt.Errorf("full session: %v; input-only retry: %v", err, serr)
				} else {
					portalErr = fmt.Errorf("full session: %v; input-only retry granted no pointer device (devices=%d)", err, devices2)
				}
				p2.Close()
			} else {
				portalErr = fmt.Errorf("full session: %v; reconnect: %v", err, err2)
			}
		} else if err != nil && portal.IsRetryableFailure(err) && captureNeedsPortal {
			// capture on this compositor can ONLY come from the portal
			// (no screencopy, no ext-image-copy): an input-only session
			// would leave wingtip without eyes, so do not settle for it
			p.Close()
			return nil, [2]int{}, fmt.Errorf("portal session failed and this compositor needs the portal for capture: %v (re-run wingtip for a fresh consent attempt)", err)
		} else if err != nil {
			// a denial or a non-retryable failure: report it, do not
			// spam another consent dialog
			if portal.IsUserDenial(err) {
				fmt.Fprintf(os.Stderr, "wingtip: the portal consent dialog was denied — falling back to uinput if available\n")
			}
			portalErr = err
			p.Close()
		} else if devices&(portal.DevicePointer) != 0 && captureNeedsPortal && len(p.Streams()) == 0 {
			// input was granted but NO SCREEN was shared — on this
			// compositor the portal is also the ONLY capture source,
			// so the session is useless. Name the real cause (the
			// combined dialog's screen part was skipped, or source
			// selection itself failed) and clear the partial grant so
			// the next run shows the full dialog again.
			p.Close()
			if serr := p.SourcesFailure(); serr != nil {
				return nil, [2]int{}, fmt.Errorf(
					"the portal consent granted input, but selecting a screen to share failed: %v\n"+
						"the partial grant was cleared — re-run wingtip and select a screen in the dialog", serr)
			}
			return nil, [2]int{}, fmt.Errorf(
				"the portal consent granted input, but no screen was shared\n" +
					"re-run wingtip and SELECT A SCREEN (check the screen-sharing option) in the consent dialog\n" +
					"the partial input-only grant was cleared, so the dialog will re-appear")
		} else if devices&(portal.DevicePointer) != 0 {
			// the stream's logical size — what the portal maps absolute
			// pointer motion onto — from the session's ScreenCast stream
			// when it agreed to one, else the compositor's own output
			// geometry (never a hardcoded 1920x1080)
			w, h, ok := 0, 0, false
			if ss := p.Streams(); len(ss) > 0 && ss[0].W > 0 && ss[0].H > 0 {
				w, h, ok = ss[0].W, ss[0].H, true
			} else if ow, oh, oOK := wl.OutputSize(); oOK {
				w, h, ok = ow, oh, true
			}
			if !ok {
				// RemoteDesktop-only session on a compositor that
				// reports no output mode: the one canvas every
				// desktop has
				w, h = 1920, 1080
			}
			p.SetStreamSize(w, h)
			return p, [2]int{w, h}, nil
		} else {
			portalErr = fmt.Errorf("portal granted no pointer device (devices=%d)", devices)
			p.Close()
		}
	} else {
		portalErr = err
	}
	if u, err := takeover.OpenUinput(); err == nil {
		// uinput injects in a 0..1000 normalized space; the tooltip
		// tracker still needs real screen pixels, so it is seeded from
		// the compositor's output geometry (the old 1000x1000 made the
		// tooltip drift on every screen that is not square)
		w, h := 1920, 1080
		if ow, oh, ok := wl.OutputSize(); ok {
			w, h = ow, oh
		}
		return uinputActor{u}, [2]int{w, h}, nil
	}
	if portalErr != nil {
		// the REAL reason, not "unavailable": a denied consent dialog,
		// a stale restore token, a missing backend — each needs a
		// different fix, and "see wingtip doctor" alone hides all of
		// them
		return nil, [2]int{}, fmt.Errorf("no Wayland input backend: portal RemoteDesktop failed: %v; and /dev/uinput is not writable (see `wingtip doctor`)", portalErr)
	}
	return nil, [2]int{}, fmt.Errorf("no Wayland input backend: portal RemoteDesktop unavailable and /dev/uinput not writable (see `wingtip doctor`)")
}

// portalActor wires a started portal session as the input actor: the
// coordinate space is the session's stream when it has one, else the
// compositor's output geometry, else the one canvas every desktop has.
func portalActor(p *portal.Actor, wl *wayland.Client) (agent.Actor, [2]int, error) {
	w, h, ok := 0, 0, false
	if ss := p.Streams(); len(ss) > 0 && ss[0].W > 0 && ss[0].H > 0 {
		w, h, ok = ss[0].W, ss[0].H, true
	} else if ow, oh, oOK := wl.OutputSize(); oOK {
		w, h, ok = ow, oh, true
	}
	if !ok {
		w, h = 1920, 1080
	}
	p.SetStreamSize(w, h)
	return p, [2]int{w, h}, nil
}

// uinputActor adapts the uinput device to agent.Actor (normalized coords).
// Every method injects the real event sequence: a double click is two
// clicks, a right click uses BTN_RIGHT, a drag presses, moves and
// releases, and a key combo presses the whole chord.
type uinputActor struct{ u *takeover.Uinput }

func (a uinputActor) Click(x, y int) error          { return a.u.Click(x, y) }
func (a uinputActor) DoubleClick(x, y int) error    { return a.u.DoubleClick(x, y) }
func (a uinputActor) RightClick(x, y int) error     { return a.u.RightClick(x, y) }
func (a uinputActor) Move(x, y int) error           { return a.u.MoveAbs(x, y) }
func (a uinputActor) Drag(x1, y1, x2, y2 int) error { return a.u.Drag(x1, y1, x2, y2) }
func (a uinputActor) Scroll(dx, dy int) error       { return a.u.Scroll(dx, dy) }
func (a uinputActor) Type(text string) error        { return a.u.Type(text) }
func (a uinputActor) Key(combo string) error        { return a.u.KeyCombo(combo) }

// pointerTracker remembers where wingtip last injected the pointer in
// normalized coordinates, and the real stream size to map them onto.
type pointerTracker struct {
	mu   sync.Mutex
	x, y int
	w, h int
	seen bool
}

func newPointerTracker(w, h int) *pointerTracker {
	if w <= 0 || h <= 0 {
		w, h = 1, 1
	}
	return &pointerTracker{w: w, h: h}
}

func (p *pointerTracker) note(x, y int) {
	p.mu.Lock()
	p.x, p.y, p.seen = x, y, true
	p.mu.Unlock()
}

// cursor returns the tooltip cursor source: the last injected position
// in stream pixels, with the screen center as the fallback.
func (p *pointerTracker) cursor() ui.CursorSource {
	return func() (int, int, int, int) {
		p.mu.Lock()
		defer p.mu.Unlock()
		w, h := p.w, p.h
		if !p.seen {
			return w / 2, h / 2, w, h
		}
		return p.x * w / 1000, p.y * h / 1000, w, h
	}
}

// trackingActor records every injected pointer position before handing it
// to the real backend.
type trackingActor struct {
	agent.Actor
	tracker *pointerTracker
}

func (a *trackingActor) Click(x, y int) error {
	a.tracker.note(x, y)
	return a.Actor.Click(x, y)
}

func (a *trackingActor) DoubleClick(x, y int) error {
	a.tracker.note(x, y)
	return a.Actor.DoubleClick(x, y)
}

func (a *trackingActor) RightClick(x, y int) error {
	a.tracker.note(x, y)
	return a.Actor.RightClick(x, y)
}

func (a *trackingActor) Move(x, y int) error {
	a.tracker.note(x, y)
	return a.Actor.Move(x, y)
}

func (a *trackingActor) Drag(x1, y1, x2, y2 int) error {
	a.tracker.note(x2, y2)
	return a.Actor.Drag(x1, y1, x2, y2)
}
