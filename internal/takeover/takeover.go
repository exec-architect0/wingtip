// Package takeover implements the hardware-takeover guard: real human
// mouse/keyboard activity on /dev/input/event* (evdev) instantly pauses
// the inner task loop so wingtip never fights the user for the cursor.
// The pure parser works on any reader (real device, FIFO, recorded file),
// which keeps it fully unit-testable.
package takeover

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	"unsafe"
)

// Event is one decoded kernel input_event.
type Event struct {
	Time  time.Time
	Type  uint16 // EV_KEY etc.
	Code  uint16 // key/button code
	Value int32  // 1 = down, 0 = up, 2 = repeat
}

// HumanInput reports whether the event is actual user activity (key or
// button press, not releases or repeats of nothing).
func (e Event) HumanInput() bool {
	return e.Type == 1 /*EV_KEY*/ && (e.Value == 1 || e.Value == 2)
}

// ParseStream decodes a raw evdev event stream (16 or 24 bytes per event
// depending on architecture/sizeof(timeval)=16 on 64-bit) from a reader.
// Linux 64-bit layout: sec int64, usec int64, type u16, code u16, value i32.
func ParseStream(data []byte) []Event {
	var out []Event
	for i := 0; i+24 <= len(data); i += 24 {
		sec := int64(binary.LittleEndian.Uint64(data[i : i+8]))
		usec := int64(binary.LittleEndian.Uint64(data[i+8 : i+16]))
		typ := binary.LittleEndian.Uint16(data[i+16 : i+18])
		code := binary.LittleEndian.Uint16(data[i+18 : i+20])
		val := int32(binary.LittleEndian.Uint32(data[i+20 : i+24]))
		out = append(out, Event{
			Time:  time.Unix(sec, usec*1000),
			Type:  typ,
			Code:  code,
			Value: val,
		})
	}
	return out
}

// EncodeEvent serializes an event (test helper / uinput setup mirror).
func EncodeEvent(e Event) []byte {
	buf := make([]byte, 24)
	binary.LittleEndian.PutUint64(buf[0:8], uint64(e.Time.Unix()))
	binary.LittleEndian.PutUint64(buf[8:16], uint64(e.Time.Nanosecond()/1000))
	binary.LittleEndian.PutUint16(buf[16:18], e.Type)
	binary.LittleEndian.PutUint16(buf[18:20], e.Code)
	binary.LittleEndian.PutUint32(buf[20:24], uint32(e.Value))
	return buf
}

// Monitor watches all /dev/input/event* devices for human input.
type Monitor struct {
	// devices to watch (resolved from pattern).
	devices []string
	events  chan struct{}
	mu      sync.Mutex
	closed  bool
}

// New resolves readable /dev/input/event* devices; empty devices means
// the monitor is unavailable (X11 uses its pointer-poll fallback).
func New(pattern string) *Monitor {
	if pattern == "" {
		pattern = "/dev/input/event*"
	}
	devs, _ := filepath.Glob(pattern)
	var readable []string
	for _, d := range devs {
		f, err := os.Open(d)
		if err != nil {
			continue
		}
		name := deviceName(f)
		f.Close()
		// the virtual device wingtip injects through is not the user:
		// watching it would pause the agent on its own actions
		if IsSelfDevice(name) {
			continue
		}
		readable = append(readable, d)
	}
	if len(readable) == 0 {
		return nil
	}
	return &Monitor{devices: readable, events: make(chan struct{}, 32)}
}

// Events yields a value on real human input.
func (m *Monitor) Events() <-chan struct{} { return m.events }

// Run reads all devices until ctx is done (or all devices vanish).
func (m *Monitor) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, d := range m.devices {
		wg.Add(1)
		go func(dev string) {
			defer wg.Done()
			m.watchDevice(ctx, dev)
		}(d)
	}
	go func() {
		wg.Wait()
		m.mu.Lock()
		closed := m.closed
		m.mu.Unlock()
		if !closed {
			close(m.events)
		}
	}()
	<-ctx.Done()
}

func (m *Monitor) watchDevice(ctx context.Context, dev string) {
	f, err := os.Open(dev)
	if err != nil {
		return
	}
	defer f.Close()
	go func() {
		<-ctx.Done()
		f.Close()
	}()
	buf := make([]byte, 24*16)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			for _, e := range ParseStream(buf[:n]) {
				if e.HumanInput() {
					select {
					case m.events <- struct{}{}:
					default:
					}
				}
			}
		}
		if err != nil {
			return
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// Close stops the monitor. The events channel is closed so a relay
// goroutine blocked on it unwinds instead of waiting forever.
func (m *Monitor) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	m.closed = true
	close(m.events)
}

// Uinput is the /dev/uinput fallback input injector (Wayland without a
// portal). It creates a virtual pointer+keyboard device and injects
// normalized events through it.
type Uinput struct {
	fd int
	mu sync.Mutex
}

// linux/input-event-codes.h + uinput.h constants.
const (
	evSyn        = 0x00
	evKey        = 0x01
	evRel        = 0x02
	evAbs        = 0x03
	keyEsc       = 1
	keyEnter     = 28
	keyTab       = 15
	keySpace     = 57
	keyLeftCtrl  = 29
	keyLeftShift = 42
	keyLeftAlt   = 56
	keyLeftMeta  = 125
	btnLeft      = 0x110
	btnRight     = 0x111
	btnMiddle    = 0x112
	btnTouch     = 0x14a
	relX         = 0x00
	relY         = 0x01
	relWheel     = 0x08
	absX         = 0x00
	absY         = 0x01

	// uinput ioctls (from linux/uinput.h)
	uiSetEvbit   = 0x40045564
	uiSetKeybit  = 0x40045565
	uiSetRelbit  = 0x40045566
	uiSetAbsbit  = 0x40045567
	uiAbsSetup   = 0x401c5504
	uiDevCreate  = 0x5501
	uiDevDestroy = 0x5502
)

func ioctl3(fd int, req uintptr, arg uintptr) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, arg)
	if errno != 0 {
		return errno
	}
	return nil
}

// absSetupBytes packs one struct uinput_abs_setup for UI_ABS_SETUP:
//
//	struct uinput_abs_setup {
//	    __u16 code;                  // offset 0
//	    /* 2 bytes padding */        // offsets 2-4 (alignof(input_absinfo) = 4)
//	    struct input_absinfo absinfo; // value@4 minimum@8 maximum@12
//	    ...                          // fuzz@16 flat@20 resolution@24
//	};                              // total 28 bytes (= 0x1c in uiAbsSetup)
func absSetupBytes(code uint16, minimum, maximum int32) []byte {
	b := make([]byte, 28)
	binary.LittleEndian.PutUint16(b[0:2], code)
	binary.LittleEndian.PutUint32(b[4:8], uint32(0))         // value
	binary.LittleEndian.PutUint32(b[8:12], uint32(minimum))  // minimum
	binary.LittleEndian.PutUint32(b[12:16], uint32(maximum)) // maximum
	// fuzz, flat, resolution stay 0
	return b
}

// OpenUinput creates the virtual device.
func OpenUinput() (*Uinput, error) {
	fd, err := unix.Open("/dev/uinput", unix.O_RDWR|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("uinput: open: %w", err)
	}
	// every error path below must give the descriptor back: a leaked
	// /dev/uinput fd pins the device node for the process lifetime
	ok := false
	defer func() {
		if !ok {
			_ = unix.Close(fd)
		}
	}()
	u := &Uinput{fd: fd}
	// capabilities
	if err := ioctl3(fd, uiSetEvbit, uintptr(evSyn)); err != nil {
		return nil, err
	}
	if err := ioctl3(fd, uiSetEvbit, uintptr(evKey)); err != nil {
		return nil, err
	}
	if err := ioctl3(fd, uiSetEvbit, uintptr(evRel)); err != nil {
		return nil, err
	}
	if err := ioctl3(fd, uiSetEvbit, uintptr(evAbs)); err != nil {
		return nil, err
	}
	for _, code := range []int{keyEsc, keyEnter, keyTab, keySpace, keyLeftCtrl, keyLeftShift, keyLeftAlt, keyLeftMeta,
		btnLeft, btnRight, btnMiddle} {
		if err := ioctl3(fd, uiSetKeybit, uintptr(code)); err != nil {
			return nil, err
		}
	}
	for _, code := range []int{relX, relY, relWheel} {
		if err := ioctl3(fd, uiSetRelbit, uintptr(code)); err != nil {
			return nil, err
		}
	}
	for _, code := range []int{absX, absY} {
		if err := ioctl3(fd, uiSetAbsbit, uintptr(code)); err != nil {
			return nil, err
		}
		setup := absSetupBytes(uint16(code), 0, 1000)
		if err := ioctl3(fd, uiAbsSetup, uintptr(unsafe.Pointer(&setup[0]))); err != nil {
			return nil, fmt.Errorf("uinput: abs setup: %w", err)
		}
	}
	// uinput_setup: id (bustype,vendor,product,version u16×4) + name[80] + ff_effects_max u32
	setup := make([]byte, 8+80+4)
	name := "wingtip virtual pointer"
	copy(setup[8:], name)
	if _, err := unix.Write(fd, setup); err != nil {
		return nil, fmt.Errorf("uinput: write setup: %w", err)
	}
	if err := ioctl3(fd, uiDevCreate, 0); err != nil {
		return nil, fmt.Errorf("uinput: UI_DEV_CREATE: %w", err)
	}
	ok = true
	return u, nil
}

// Close removes the virtual device.
func (u *Uinput) Close() error {
	if u.fd >= 0 {
		_ = ioctl3(u.fd, uiDevDestroy, 0)
		return unix.Close(u.fd)
	}
	return nil
}

// emit writes one input event and syncs.
func (u *Uinput) emit(typ, code uint16, value int32) error {
	ev := make([]byte, 24)
	binary.LittleEndian.PutUint16(ev[16:18], typ)
	binary.LittleEndian.PutUint16(ev[18:20], code)
	binary.LittleEndian.PutUint32(ev[20:24], uint32(value))
	if _, err := unix.Write(u.fd, ev); err != nil {
		return err
	}
	return nil
}

// MoveAbs moves the virtual pointer to normalized (x, y).
func (u *Uinput) MoveAbs(x, y int) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.emit(evAbs, absX, int32(clamp1000(x))); err != nil {
		return err
	}
	if err := u.emit(evAbs, absY, int32(clamp1000(y))); err != nil {
		return err
	}
	return u.emit(evSyn, 0, 0)
}

// Button presses or releases one button without moving the pointer.
func (u *Uinput) Button(btn uint16, down bool) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	v := int32(0)
	if down {
		v = 1
	}
	_ = u.emit(evKey, btn, v)
	return u.emit(evSyn, 0, 0)
}

// ClickAt moves to (x, y) and clicks with the given button.
func (u *Uinput) ClickAt(x, y int, btn uint16) error {
	u.mu.Lock()
	_ = u.emit(evAbs, absX, int32(clamp1000(x)))
	_ = u.emit(evAbs, absY, int32(clamp1000(y)))
	_ = u.emit(evSyn, 0, 0)
	_ = u.emit(evKey, btn, 1)
	_ = u.emit(evSyn, 0, 0)
	_ = u.emit(evKey, btn, 0)
	u.mu.Unlock()
	return u.emit(evSyn, 0, 0)
}

// DoubleClick clicks twice with a short gap, the way a toolkit expects.
func (u *Uinput) DoubleClick(x, y int) error {
	if err := u.ClickAt(x, y, btnLeft); err != nil {
		return err
	}
	time.Sleep(40 * time.Millisecond)
	return u.ClickAt(x, y, btnLeft)
}

// RightClick presses the right button at (x, y).
func (u *Uinput) RightClick(x, y int) error { return u.ClickAt(x, y, btnRight) }

// Drag presses at (x1, y1), moves in steps and releases at (x2, y2).
func (u *Uinput) Drag(x1, y1, x2, y2 int) error {
	u.mu.Lock()
	_ = u.emit(evAbs, absX, int32(clamp1000(x1)))
	_ = u.emit(evAbs, absY, int32(clamp1000(y1)))
	_ = u.emit(evSyn, 0, 0)
	_ = u.emit(evKey, btnLeft, 1)
	_ = u.emit(evSyn, 0, 0)
	u.mu.Unlock()
	const steps = 8
	for i := 1; i <= steps; i++ {
		x := x1 + (x2-x1)*i/steps
		y := y1 + (y2-y1)*i/steps
		u.mu.Lock()
		_ = u.emit(evAbs, absX, int32(clamp1000(x)))
		_ = u.emit(evAbs, absY, int32(clamp1000(y)))
		_ = u.emit(evSyn, 0, 0)
		u.mu.Unlock()
		time.Sleep(12 * time.Millisecond)
	}
	u.mu.Lock()
	_ = u.emit(evKey, btnLeft, 0)
	u.mu.Unlock()
	return u.emit(evSyn, 0, 0)
}

// KeyCombo presses a real key combination ("ctrl+alt+t"): every key goes
// down in order and comes up in reverse, so the toolkit sees one chord.
func (u *Uinput) KeyCombo(combo string) error {
	codes, err := comboCodes(combo)
	if err != nil {
		return err
	}
	u.mu.Lock()
	for _, c := range codes {
		_ = u.emit(evKey, c, 1)
	}
	_ = u.emit(evSyn, 0, 0)
	for i := len(codes) - 1; i >= 0; i-- {
		_ = u.emit(evKey, codes[i], 0)
	}
	u.mu.Unlock()
	return u.emit(evSyn, 0, 0)
}

// comboCodes parses "ctrl+alt+t" into evdev key codes.
func comboCodes(combo string) ([]uint16, error) {
	parts := strings.Split(strings.ToLower(combo), "+")
	var out []uint16
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		code, ok := keyName(p)
		if !ok {
			return nil, fmt.Errorf("uinput: unknown key %q in %q", p, combo)
		}
		out = append(out, code)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("uinput: empty key combo %q", combo)
	}
	return out, nil
}

// letterCode maps one ASCII letter to its Linux event code. The
// keyboard is QWERTY-numbered, NOT alphabetical: KEY_A is 30, but
// KEY_B is 48 and KEY_M is 50 — so 30+(r-'a') typed an entirely
// different key ("b" typed "s", "hi" typed "hl").
var letterCodes = map[rune]uint16{
	'q': 16, 'w': 17, 'e': 18, 'r': 19, 't': 20, 'y': 21, 'u': 22, 'i': 23, 'o': 24, 'p': 25,
	'a': 30, 's': 31, 'd': 32, 'f': 33, 'g': 34, 'h': 35, 'j': 36, 'k': 37, 'l': 38,
	'z': 44, 'x': 45, 'c': 46, 'v': 47, 'b': 48, 'n': 49, 'm': 50,
}

// keyName maps a key name to its evdev code.
func keyName(name string) (uint16, bool) {
	if len(name) == 1 {
		if r := rune(name[0]); r >= 'a' && r <= 'z' {
			return letterCodes[r], true
		}
		if r := rune(name[0]); r >= '0' && r <= '9' {
			if r == '0' {
				return 11, true
			}
			return uint16(1 + int(r-'0')), true
		}
	}
	named := map[string]uint16{
		"enter": 28, "return": 28, "tab": 15, "space": 57, "esc": 1, "escape": 1,
		"backspace": 14, "delete": 111, "insert": 110, "home": 102, "end": 107,
		"pageup": 104, "pagedown": 109, "up": 103, "down": 108, "left": 105, "right": 106,
		"ctrl": 29, "control": 29, "alt": 56, "shift": 42, "meta": 125, "super": 125, "win": 125,
		"minus": 12, "equal": 13, "comma": 51, "period": 52, "slash": 53, "backslash": 43,
		"grave": 41, "apostrophe": 40, "semicolon": 39, "leftbrace": 26, "rightbrace": 27,
	}
	if c, ok := named[name]; ok {
		return c, true
	}
	if strings.HasPrefix(name, "f") && len(name) <= 3 {
		n, err := strconv.Atoi(name[1:])
		if err == nil && n >= 1 && n <= 12 {
			return uint16(58 + n), true // KEY_F1 = 59
		}
	}
	return 0, false
}

// Click presses and releases the left button at (x, y).
func (u *Uinput) Click(x, y int) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	_ = u.emit(evAbs, absX, int32(clamp1000(x)))
	_ = u.emit(evAbs, absY, int32(clamp1000(y)))
	_ = u.emit(evSyn, 0, 0)
	_ = u.emit(evKey, btnLeft, 1)
	_ = u.emit(evSyn, 0, 0)
	_ = u.emit(evKey, btnLeft, 0)
	return u.emit(evSyn, 0, 0)
}

// Scroll injects wheel deltas: positive dy scrolls down.
func (u *Uinput) Scroll(dx, dy int) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if dy != 0 {
		_ = u.emit(evRel, relWheel, int32(clampStep(dy)))
		_ = u.emit(evSyn, 0, 0)
	}
	if dx != 0 {
		_ = u.emit(evRel, 0x06 /* REL_HWHEEL */, int32(clampStep(dx)))
		_ = u.emit(evSyn, 0, 0)
	}
	return nil
}

// Type types text through the virtual keyboard (ASCII via key codes).
func (u *Uinput) Type(text string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, r := range text {
		code, shift, ok := runeToKeyCode(r)
		if !ok {
			return fmt.Errorf("uinput: no key for %q", r)
		}
		if shift {
			_ = u.emit(evKey, keyLeftShift, 1)
		}
		_ = u.emit(evKey, code, 1)
		_ = u.emit(evSyn, 0, 0)
		_ = u.emit(evKey, code, 0)
		_ = u.emit(evSyn, 0, 0)
		if shift {
			_ = u.emit(evKey, keyLeftShift, 0)
			_ = u.emit(evSyn, 0, 0)
		}
	}
	return nil
}

func clampStep(d int) int {
	if d > 20 {
		return 20
	}
	if d < -20 {
		return -20
	}
	return d
}

func clamp1000(v int) int {
	if v < 0 {
		return 0
	}
	if v > 1000 {
		return 1000
	}
	return v
}

// runeToKeyCode maps ASCII to evdev key codes (plus the shift level).
func runeToKeyCode(r rune) (uint16, bool, bool) {
	if r >= 'a' && r <= 'z' {
		return letterCodes[r], false, true // KEY_A..KEY_Z (QWERTY-numbered)
	}
	if r >= 'A' && r <= 'Z' {
		return letterCodes[r+('a'-'A')], true, true
	}
	if r >= '1' && r <= '9' {
		return uint16(2 + int(r-'1')), false, true // KEY_1..KEY_9
	}
	if r == '0' {
		return 11, false, true // KEY_0
	}
	if r == ' ' {
		return keySpace, false, true
	}
	if r == 10 {
		return keyEnter, false, true
	}
	if r == 9 {
		return keyTab, false, true
	}
	specials := map[rune]struct {
		code  uint16
		shift bool
	}{
		'!': {2, true}, '@': {3, true}, '#': {4, true}, '$': {5, true},
		'%': {6, true}, '^': {7, true}, '&': {8, true}, '*': {9, true},
		'(': {10, true}, ')': {11, true}, '-': {12, false}, '_': {12, true},
		'=': {13, false}, '+': {13, true}, '[': {26, false}, ']': {27, false},
		';': {39, false}, ':': {39, true}, 0x27: {40, false}, '"': {40, true},
		'`': {41, false}, '~': {41, true}, ',': {51, false}, '<': {51, true},
		'.': {52, false}, '>': {52, true}, '/': {53, false}, '?': {53, true},
		0x5c: {43, false}, '|': {43, true},
	}
	if sp, ok := specials[r]; ok {
		return sp.code, sp.shift, true
	}
	return 0, false, false
}

// SelfDeviceName is the name wingtip gives the virtual uinput device it
// injects input through.
const SelfDeviceName = "wingtip virtual pointer"

// IsSelfDevice reports whether an input device name belongs to wingtip
// itself (the uinput device, or anything that names it).
func IsSelfDevice(name string) bool {
	return name == SelfDeviceName || strings.Contains(strings.ToLower(name), "wingtip virtual")
}

// deviceName reads a device's name with EVIOCGNAME, so the monitor can
// skip the virtual device wingtip creates itself.
func deviceName(f *os.File) string {
	buf := make([]byte, 256)
	// _IOC(_IOC_READ, 'E', 0x06, len) = 0x80000000 | len<<16 | 0x45<<8 | 0x06
	const eviocgname = 0x80000000 | 256<<16 | 0x45<<8 | 0x06
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), eviocgname, uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return ""
	}
	if i := bytes.IndexByte(buf, 0); i >= 0 {
		buf = buf[:i]
	}
	return string(buf)
}
