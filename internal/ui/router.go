// Package ui implements wingtip's speech/tooltip routing. Every model
// speech line appears in the click-through cursor tooltip immediately.
// When speech is enabled and free, the line is also spoken aloud and held
// for the exact audio duration; while the voice is busy, routine updates
// replace each other silently with ~700 ms latest-wins coalescing and are
// never replayed afterwards (stale routine speech is dropped). Urgent
// lines (@T, /Q, /D, errors) bypass coalescing immediately. Without a TTS
// engine every line still hides itself after a readable hold, so the
// tooltip can never get stuck.
package ui

import (
	"context"
	"image"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/exec-architect0/wingtip/internal/render"
)

// TTS speaks one line; the call must block for the full audio duration
// (so the tooltip lifetime is audio-synced) and return early on ctx
// cancellation (interrupts).
type TTS interface {
	Speak(ctx context.Context, text string) error
}

// Overlay is the tooltip backend (X11 override-redirect / Wayland layer-shell).
type Overlay interface {
	Show(text string, x, y int) error
	Hide() error
	Bounds() image.Rectangle
}

// CursorSource returns the current pointer position and screen size in
// frame pixel coordinates (X11: QueryPointer; Wayland: last injected
// position).
type CursorSource func() (x, y, screenW, screenH int)

// Router routes speech → tooltip + TTS with the availability rules above.
type Router struct {
	TTS     TTS // nil disables speech (tooltip-only mode)
	Overlay Overlay
	Cursor  CursorSource
	DX, DY  int // tooltip offset from cursor (default +16,+16)

	Coalesce time.Duration // silent-update coalescing (default 700ms)

	// HoldFor scales the tooltip lifetime without speech: the default is
	// 1.5 s + 40 ms per rune, capped at 2.5 s.
	HoldFor func(line string) time.Duration

	// Logger, when set, receives voice failures: a TTS engine that
	// cannot speak was once completely silent — every Speak error was
	// discarded and the user simply heard nothing (and learned nothing)
	Logger func(format string, args ...any)

	mu          sync.Mutex
	ctx         context.Context
	speakCancel func()

	busy    bool        // TTS active
	line    string      // currently displayed line
	pending string      // coalesced pending line
	guard   *time.Timer // coalescing guard
	hold    *time.Timer // tooltip lifetime without speech
	t       *ttsDone    // completion signal for the active utterance
	hidden  bool
	ducked  bool // stage-1 barge-in: routine speech is suspended

	// present is the compositor lane: every Overlay Show/Hide posts
	// here and runs on one dedicated goroutine. The r12 daily-use stall
	// was exactly this running on the AGENT's goroutine — a layer-shell
	// re-map sits out its bounded configure wait for seconds (kwin
	// --virtual services it at its leisure; a busy real compositor can
	// too), and every speech line in a /D or /X dispatch stalled the
	// agent for the whole wait. The tooltip is cosmetics: the agent
	// must never block on it. Posts are serialized (order preserved)
	// and dropped when the lane is backed up — a missed tooltip move
	// is nothing next to a stalled agent.
	present chan func()
}

type ttsDone chan struct{}

// NewRouter wires the router.
func NewRouter(ctx context.Context, tts TTS, overlay Overlay, cursor CursorSource) *Router {
	r := &Router{
		TTS:      tts,
		Overlay:  overlay,
		Cursor:   cursor,
		DX:       16,
		DY:       16,
		Coalesce: 700 * time.Millisecond,
		ctx:      ctx,
		hidden:   true,
		present:  make(chan func(), 64),
	}
	go r.presenter()
	r.HoldFor = func(line string) time.Duration {
		d := 1500*time.Millisecond + time.Duration(utf8.RuneCountInString(line))*40*time.Millisecond
		if d > 2500*time.Millisecond {
			d = 2500 * time.Millisecond
		}
		return d
	}
	return r
}

// presenter drains the compositor lane until the router's context ends.
func (r *Router) presenter() {
	for {
		select {
		case <-r.ctx.Done():
			return
		case f := <-r.present:
			f()
		}
	}
}

// post hands one compositor operation to the lane; a full lane drops the
// operation (cosmetics, never correctness).
func (r *Router) post(f func()) {
	select {
	case r.present <- f:
	default:
	}
}

// Say routes one routine model speech line.
func (r *Router) Say(line string) { r.route(line, false) }

// SayUrgent routes an urgent line (bypasses coalescing: /T, /Q, /D,
// errors) — shown immediately.
func (r *Router) SayUrgent(line string) { r.route(line, true) }

// InterruptAndSay stops any active TTS, then speaks this line and holds
// the tooltip for its audio duration (/D completion, barge-in replies).
func (r *Router) InterruptAndSay(line string) {
	r.mu.Lock()
	r.stopSpeakingLocked()
	r.ducked = false
	r.routeLocked(line, true)
	r.mu.Unlock()
}

// StopSpeaking cancels TTS and hides the tooltip.
func (r *Router) StopSpeaking() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopSpeakingLocked()
}

// Duck suspends routine speech for stage 1 of barge-in: the active
// utterance is cut and new routine lines are shown silently until Unduck.
func (r *Router) Duck() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ducked {
		return
	}
	r.ducked = true
	r.stopSpeechOnlyLocked()
}

// Unduck resumes routine speech.
func (r *Router) Unduck() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ducked = false
}

func (r *Router) stopSpeakingLocked() {
	r.stopSpeechOnlyLocked()
	r.pending = ""
	if r.guard != nil {
		r.guard.Stop()
		r.guard = nil
	}
	if r.hold != nil {
		r.hold.Stop()
		r.hold = nil
	}
	if !r.hidden {
		r.hideOverlayLocked()
	}
}

// hideOverlayLocked posts the compositor Hide to the present lane and
// records the intent. The compositor call must never run on the agent's
// goroutine (see the present lane notes).
func (r *Router) hideOverlayLocked() {
	r.hidden = true
	if r.Overlay == nil {
		return
	}
	ov := r.Overlay
	logger := r.Logger
	r.post(func() {
		if err := ov.Hide(); err != nil && logger != nil {
			logger("tooltip hide failed: %v", err)
		}
	})
}

// stopSpeechOnlyLocked cancels the active utterance without touching the
// tooltip (a duck keeps the current line on screen).
func (r *Router) stopSpeechOnlyLocked() {
	if r.speakCancel != nil {
		r.speakCancel()
		r.speakCancel = nil
	}
	if r.t != nil {
		select {
		case <-*r.t:
		default:
		}
		r.t = nil
	}
	r.busy = false
}

func (r *Router) route(line string, urgent bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routeLocked(line, urgent)
}

func (r *Router) routeLocked(line string, urgent bool) {
	r.cancelHoldLocked()
	if urgent || r.Coalesce == 0 {
		r.showLocked(line)
		if r.ducked || r.busy || r.TTS == nil {
			r.armHoldLocked(line)
			return
		}
		r.speakLocked(line)
		return
	}

	if r.busy || r.ducked {
		// the voice is busy (or suspended for barge-in): show the new line
		// silently and coalesce rapid updates; routine speech is never
		// replayed afterwards, so the stale lines are simply dropped
		if r.guard != nil {
			r.pending = line
			return
		}
		r.showLocked(line)
		r.armHoldLocked(line)
		r.armGuardLocked()
		return
	}

	r.showLocked(line)
	if r.TTS == nil {
		// tooltip-only mode: the line reads itself out, then hides
		r.armHoldLocked(line)
		return
	}
	r.speakLocked(line)
}

// showLocked renders the tooltip near the cursor with edge-flipping.
// The compositor call goes to the present lane — it must never run on
// the agent's goroutine.
func (r *Router) showLocked(line string) {
	r.line = line
	if r.Cursor == nil || r.Overlay == nil {
		return
	}
	cx, cy, sw, sh := r.Cursor()
	// approximate the panel size for edge flipping
	_, pw, ph := render.DrawTooltip(line, render.DefaultStyle())
	x, y := render.EdgeFlip(cx, cy, pw, ph, sw, sh, r.DX, r.DY)
	r.hidden = false // the intent; the lane owns the actual surface
	ov, lineCopy := r.Overlay, line
	logger := r.Logger
	r.post(func() {
		if err := ov.Show(lineCopy, x, y); err != nil && logger != nil {
			logger("tooltip show failed: %v", err)
		}
	})
}

// speakLocked starts an utterance; the tooltip hides when the audio ends.
func (r *Router) speakLocked(line string) {
	if r.TTS == nil || r.ctx == nil || r.ducked {
		return
	}
	r.busy = true
	ctx, cancel := context.WithCancel(r.ctx)
	r.speakCancel = cancel
	done := ttsDone(make(chan struct{}))
	token := &done
	r.t = token
	lineCopy := line
	go func() {
		defer close(done)
		if err := r.TTS.Speak(ctx, lineCopy); err != nil && r.Logger != nil {
			// a piper/player failure is never worth breaking the task
			// over — but it must at least be VISIBLE
			r.Logger("tts failed: %v", err)
		}
		r.finishUtterance(token)
	}()
}

// finishUtterance cleans up after one utterance ended — but only when it
// is still the active one. A cancelled utterance's Speak returns
// asynchronously; letting its old cleanup run anyway would hide the
// successor's tooltip, clear busy, drop the successor's cancel handle
// and discard its pending line while it is still talking (the
// InterruptAndSay / barge-in path hits exactly this ordering).
func (r *Router) finishUtterance(token *ttsDone) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.t != token {
		return // a newer utterance, a stop or a duck owns the state now
	}
	if !r.hidden {
		r.hideOverlayLocked()
	}
	r.busy = false
	r.speakCancel = nil
	r.t = nil
	r.pending = ""
	r.cancelHoldLocked()
	if r.guard != nil {
		r.guard.Stop()
		r.guard = nil
	}
}

// armGuardLocked starts the coalescing window: pending updates during the
// window render once, at its end.
func (r *Router) armGuardLocked() {
	r.guard = time.AfterFunc(r.Coalesce, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.guard = nil
		if r.pending != "" && r.pending != r.line {
			line := r.pending
			r.pending = ""
			r.showLocked(line)
			r.armHoldLocked(line)
			r.armGuardLocked()
		} else {
			r.pending = ""
		}
	})
}

// armHoldLocked hides the tooltip after the readable hold, unless a newer
// line replaced it or speech took over meanwhile.
func (r *Router) armHoldLocked(line string) {
	r.cancelHoldLocked()
	if r.Overlay == nil {
		return
	}
	d := 1500 * time.Millisecond
	if r.HoldFor != nil {
		d = r.HoldFor(line)
	}
	if d <= 0 {
		return
	}
	r.hold = time.AfterFunc(d, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.hold = nil
		if r.busy || r.line != line || r.hidden {
			return
		}
		r.hideOverlayLocked()
	})
}

func (r *Router) cancelHoldLocked() {
	if r.hold != nil {
		r.hold.Stop()
		r.hold = nil
	}
}

// Displayed returns the currently displayed line (tests, doctor).
func (r *Router) Displayed() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.line
}

// Busy reports whether TTS is active.
func (r *Router) Busy() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.busy
}

// Hidden reports whether the tooltip is currently off screen.
func (r *Router) Hidden() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hidden
}
