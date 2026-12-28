package x11

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jezek/xgb/xproto"
	"github.com/jezek/xgb/xtest"
)

// Actor implements agent.Actor via XTEST synthetic events, in normalized
// coordinates (0..1000 mapped onto the screen).
type Actor struct {
	conn *Conn

	// injectionTS is the last injection timestamp (ms) — the takeover
	// monitor filters pointer changes around it.
	injectionTS atomic.Int64

	mu sync.Mutex // serialize FakeInput sequences

	// keycode table (from GetKeyboardMapping): keysym -> (keycode, needsShift)
	keymap map[uint32]keyEntry

	// first XTEST failure, sticky: injected input silently failing is
	// worse than failing loudly — a click that never landed looks like
	// a broken agent. Guarded by mu (all injection is serialized).
	injErr error
}

// NewActor builds the input backend.
func NewActor(conn *Conn) (*Actor, error) {
	a := &Actor{conn: conn, keymap: map[uint32]keyEntry{}}
	if err := a.loadKeymap(); err != nil {
		return nil, err
	}
	return a, nil
}

// LastInjection returns the ms timestamp of the last injected event.
func (a *Actor) LastInjection() int64 { return a.injectionTS.Load() }

func (a *Actor) markInjection() { a.injectionTS.Store(time.Now().UnixMilli()) }

// loadKeymap reads the server keyboard mapping (keycode → keysyms).
func (a *Actor) loadKeymap() error {
	setup := xproto.Setup(a.conn.c)
	minCode := setup.MinKeycode
	maxCode := setup.MaxKeycode
	if maxCode < minCode {
		return fmt.Errorf("x11: bad keycodes")
	}
	count := int(maxCode - minCode + 1)
	if count > 255 {
		count = 255
	}
	reply, err := xproto.GetKeyboardMapping(a.conn.c, minCode, byte(count)).Reply()
	if err != nil {
		return fmt.Errorf("x11: GetKeyboardMapping: %w", err)
	}
	perCode := int(reply.KeysymsPerKeycode)
	if perCode < 1 {
		return nil
	}
	for i, sym := range reply.Keysyms {
		if sym == 0 {
			continue
		}
		keycode := minCode + xproto.Keycode(i/perCode)
		level := i % perCode
		if e, ok := a.keymap[uint32(sym)]; ok {
			// prefer the LOWEST level: level 0 needs no shift, level 1
			// needs shift. Levels 2+ sit behind Mode_switch/AltGr, not
			// behind Shift — treating them as Shift-reachable once
			// typed the wrong glyph on international layouts.
			if e.level <= level {
				continue
			}
		}
		a.keymap[uint32(sym)] = keyEntry{keycode: keycode, level: level}
	}
	return nil
}

type keyEntry struct {
	keycode xproto.Keycode
	level   int // keyboard shift level: 0 = plain, 1 = Shift, 2+ = behind Mode_switch/AltGr
}

// reachable reports whether the shift level can be produced by wingtip:
// level 0 (plain) and level 1 (Shift) only. Level 2+ requires
// Mode_switch/AltGr state wingtip never sets — using such an entry
// types the wrong glyph, so the caller must refuse instead.
func (e keyEntry) reachable() bool { return e.level <= 1 }

// needsShift reports whether level 1 requires the Shift modifier.
func (e keyEntry) needsShift() bool { return e.level == 1 }

// --- low-level injection ------------------------------------------------

func (a *Actor) fake(typ byte, detail byte, x, y int16) {
	if err := xtest.FakeInputChecked(a.conn.c, typ, detail, 0, 0, x, y, 0).Check(); err != nil {
		if a.injErr == nil {
			a.injErr = err
		}
		return // do not arm the takeover grace window for a phantom event
	}
	a.markInjection()
}

// finish flushes and surfaces the first injection failure: every
// public input method ends with it, so an XTEST error (server gone,
// extension missing) reaches the agent loop instead of vanishing.
func (a *Actor) finish() error {
	a.conn.Flush()
	if err := a.injErr; err != nil {
		return fmt.Errorf("x11: XTEST injection failed: %w", err)
	}
	return nil
}

func (a *Actor) motion(x, y int) {
	a.fake(xproto.MotionNotify, 0, int16(x), int16(y))
}

func (a *Actor) buttonPress(b byte)   { a.fake(xproto.ButtonPress, b, 0, 0) }
func (a *Actor) buttonRelease(b byte) { a.fake(xproto.ButtonRelease, b, 0, 0) }
func (a *Actor) keyPress(code xproto.Keycode) {
	a.fake(xproto.KeyPress, byte(code), 0, 0)
}
func (a *Actor) keyRelease(code xproto.Keycode) {
	a.fake(xproto.KeyRelease, byte(code), 0, 0)
}

func (a *Actor) normToPx(n int, max int) int {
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

// --- agent.Actor implementation -----------------------------------------

func (a *Actor) Click(x, y int) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	w, h := a.conn.Size()
	a.motion(a.normToPx(x, w), a.normToPx(y, h))
	a.buttonPress(1)
	time.Sleep(30 * time.Millisecond)
	a.buttonRelease(1)
	return a.finish()
}

func (a *Actor) DoubleClick(x, y int) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	w, h := a.conn.Size()
	a.motion(a.normToPx(x, w), a.normToPx(y, h))
	for i := 0; i < 2; i++ {
		a.buttonPress(1)
		time.Sleep(30 * time.Millisecond)
		a.buttonRelease(1)
		time.Sleep(60 * time.Millisecond)
	}
	return a.finish()
}

func (a *Actor) RightClick(x, y int) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	w, h := a.conn.Size()
	a.motion(a.normToPx(x, w), a.normToPx(y, h))
	a.buttonPress(3)
	time.Sleep(30 * time.Millisecond)
	a.buttonRelease(3)
	return a.finish()
}

func (a *Actor) Move(x, y int) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	w, h := a.conn.Size()
	a.motion(a.normToPx(x, w), a.normToPx(y, h))
	return a.finish()
}

func (a *Actor) Drag(x1, y1, x2, y2 int) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	w, h := a.conn.Size()
	sx, sy := a.normToPx(x1, w), a.normToPx(y1, h)
	tx, ty := a.normToPx(x2, w), a.normToPx(y2, h)
	a.motion(sx, sy)
	a.buttonPress(1)
	steps := 10
	for i := 1; i <= steps; i++ {
		mx := sx + (tx-sx)*i/steps
		my := sy + (ty-sy)*i/steps
		a.motion(mx, my)
		time.Sleep(12 * time.Millisecond)
	}
	a.buttonRelease(1)
	return a.finish()
}

// Scroll injects wheel clicks. Normalized ±1000 → steps of 100 units,
// capped at 20 clicks per axis. Positive dy scrolls down.
func (a *Actor) Scroll(dx, dy int) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	vSteps := stepsFor(dy)
	hSteps := stepsFor(dx)
	for i := 0; i < vSteps; i++ {
		btn := byte(5) // wheel down
		if dy < 0 {
			btn = 4 // wheel up
		}
		a.buttonPress(btn)
		time.Sleep(8 * time.Millisecond)
		a.buttonRelease(btn)
		time.Sleep(8 * time.Millisecond)
	}
	for i := 0; i < hSteps; i++ {
		btn := byte(7) // wheel right
		if dx < 0 {
			btn = 6 // wheel left
		}
		a.buttonPress(btn)
		time.Sleep(8 * time.Millisecond)
		a.buttonRelease(btn)
		time.Sleep(8 * time.Millisecond)
	}
	return a.finish()
}

func stepsFor(delta int) int {
	n := 0
	if delta < 0 {
		n = -delta
	} else {
		n = delta
	}
	n = n / 100
	if n > 20 {
		n = 20
	}
	return n
}

// Type types literal text via the keycode table.
func (a *Actor) Type(text string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, r := range text {
		if err := a.typeRune(r); err != nil {
			return err
		}
		time.Sleep(4 * time.Millisecond)
	}
	return a.finish()
}

func (a *Actor) typeRune(r rune) error {
	if r == '\n' {
		// U+000A is XK_Clear, not Return: multi-line /T text means
		// Enter here, or the whole Type fails with "no keycode for 10"
		return a.Key("enter")
	}
	sym := runeToKeysym(r)
	if sym == 0 {
		return fmt.Errorf("x11: no keysym for %q", r)
	}
	e, ok := a.keymap[sym]
	if !ok {
		return fmt.Errorf("x11: no keycode for keysym %d (%q)", sym, r)
	}
	if !e.reachable() {
		return fmt.Errorf("x11: %q sits on shift level %d (needs AltGr/Mode_switch); wingtip cannot type it", r, e.level)
	}
	// resolve everything BEFORE pressing anything: an error after the
	// modifiers go down would leave them physically stuck
	if e.needsShift() {
		pressModifier(a, keysymShift)
	}
	a.keyPress(e.keycode)
	a.keyRelease(e.keycode)
	if e.needsShift() {
		releaseModifier(a, keysymShift)
	}
	return nil
}

// Key injects a combo like "ctrl+alt+t" or a single key like "enter".
func (a *Actor) Key(combo string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	parts := strings.Split(strings.TrimSpace(strings.ToLower(combo)), "+")
	var mods []uint32
	var main uint32
	for i, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if isModifier(p) && i == len(parts)-1 && main == 0 {
			// a bare modifier named alone: press and release it as
			// main — but never overwrite a real key ("a+ctrl" once
			// typed a bare Ctrl tap and dropped the 'a')
			main = modifierKeysym(p)
			continue
		}
		if sym, ok := modifierKeysyms[p]; ok && i < len(parts)-1 {
			mods = append(mods, sym)
			continue
		}
		sym, ok := keyNameToKeysym(p)
		if !ok {
			return fmt.Errorf("x11: unknown key %q", p)
		}
		main = sym
	}
	if main == 0 {
		return fmt.Errorf("x11: empty combo %q", combo)
	}
	// the whole combo must resolve before ANY key goes down — pressing
	// Ctrl first and then failing the lookup once left Ctrl stuck
	e, ok := a.keymap[main]
	if !ok {
		return fmt.Errorf("x11: no keycode for keysym %d (%q)", main, combo)
	}
	if !e.reachable() {
		return fmt.Errorf("x11: %q sits on shift level %d (needs AltGr/Mode_switch); wingtip cannot type it", combo, e.level)
	}
	for _, m := range mods {
		if _, ok := a.keymap[m]; !ok {
			return fmt.Errorf("x11: no keycode for modifier %q", combo)
		}
	}
	for _, m := range mods {
		pressModifier(a, m)
	}
	if e.needsShift() {
		pressModifier(a, keysymShift)
	}
	a.keyPress(e.keycode)
	a.keyRelease(e.keycode)
	if e.needsShift() {
		releaseModifier(a, keysymShift)
	}
	for i := len(mods) - 1; i >= 0; i-- {
		releaseModifier(a, mods[i])
	}
	return a.finish()
}

func isModifier(s string) bool {
	switch s {
	case "ctrl", "control", "alt", "shift", "super", "meta", "win", "windows":
		return true
	}
	return false
}

var modifierKeysyms = map[string]uint32{
	"ctrl": keysymControlL, "control": keysymControlL,
	"alt":   keysymAltL,
	"shift": keysymShift,
	"super": keysymSuperL, "win": keysymSuperL, "windows": keysymSuperL,
	"meta": keysymMetaL,
}

func modifierKeysym(name string) uint32 { return modifierKeysyms[name] }

func pressModifier(a *Actor, sym uint32) {
	if e, ok := a.keymap[sym]; ok {
		a.keyPress(e.keycode)
	}
}

func releaseModifier(a *Actor, sym uint32) {
	if e, ok := a.keymap[sym]; ok {
		a.keyRelease(e.keycode)
	}
}

// --- keysym tables -------------------------------------------------------

const (
	keysymShift    = 0xffe1 // Shift_L
	keysymControlL = 0xffe3
	keysymAltL     = 0xffe9
	keysymMetaL    = 0xffe7
	keysymSuperL   = 0xffeb
)

// namedKeysyms maps special key names to keysyms.
var namedKeysyms = map[string]uint32{
	"enter": 0xff0d, "return": 0xff0d,
	"esc": 0xff1b, "escape": 0xff1b,
	"tab": 0xff09, "space": 0x0020,
	"backspace": 0xff08, "delete": 0xffff, "del": 0xffff,
	"insert": 0xff63, "home": 0xff50, "end": 0xff57,
	"pageup": 0xff55, "pagedown": 0xff56, "pgup": 0xff55, "pgdn": 0xff56,
	"up": 0xff52, "down": 0xff54, "left": 0xff51, "right": 0xff53,
	"print": 0xff61, "printscreen": 0xff61, "sysrq": 0xff15,
	"menu": 0xff67, "pause": 0xff13, "break": 0xff6b,
	"capslock": 0xffe5, "numlock": 0xff7f, "scrolllock": 0xff14,
}

// fKeys: f1..f35.
func init() {
	for i := 1; i <= 35; i++ {
		namedKeysyms[fmt.Sprintf("f%d", i)] = 0xffbd + uint32(i)
	}
}

func keyNameToKeysym(name string) (uint32, bool) {
	if len(name) == 1 {
		r := rune(name[0])
		return runeToKeysym(r), true
	}
	if v, ok := namedKeysyms[name]; ok {
		return v, true
	}
	return 0, false
}

// runeToKeysym maps runes to keysyms. Latin-1 keysyms equal their
// code points; every other script uses the keysym-Encoding form
// 0x01000000 | codepoint (per the X11 protocol's KEYSYM encoding —
// looking up e.g. Cyrillic under the raw codepoint once matched a
// random legacy keysym or nothing).
func runeToKeysym(r rune) uint32 {
	if r < 0x100 {
		return uint32(r)
	}
	return 0x01000000 | uint32(r)
}
