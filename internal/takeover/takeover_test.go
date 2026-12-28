package takeover

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestParseStreamRoundTrip(t *testing.T) {
	evs := []Event{
		{Time: time.Unix(1700000000, 1234*1000), Type: 1, Code: btnLeft, Value: 1},
		{Time: time.Unix(1700000000, 1300*1000), Type: 1, Code: btnLeft, Value: 0},
		{Time: time.Unix(1700000000, 2000*1000), Type: 1, Code: 30, Value: 2},
		{Time: time.Unix(1700000000, 3000*1000), Type: 2, Code: 0, Value: 5},
	}
	var raw []byte
	for _, e := range evs {
		raw = append(raw, EncodeEvent(e)...)
	}
	got := ParseStream(raw)
	if len(got) != len(evs) {
		t.Fatalf("decoded %d events, want %d", len(got), len(evs))
	}
	for i := range evs {
		if got[i].Type != evs[i].Type || got[i].Code != evs[i].Code || got[i].Value != evs[i].Value {
			t.Fatalf("event %d: %+v want %+v", i, got[i], evs[i])
		}
	}
	// human-input classification: key-down and key-repeat are human;
	// key-up and EV_REL are not.
	if !got[0].HumanInput() {
		t.Fatal("press should count as human input")
	}
	if got[1].HumanInput() {
		t.Fatal("release should not count")
	}
	if !got[2].HumanInput() {
		t.Fatal("repeat should count")
	}
	if got[3].HumanInput() {
		t.Fatal("relative axis event should not count")
	}
}

func TestParseStreamPartial(t *testing.T) {
	// a truncated tail must be ignored, not misparsed
	ev := Event{Time: time.Unix(1, 0), Type: 1, Code: 1, Value: 1}
	raw := append(EncodeEvent(ev), 0x01, 0x02, 0x03)
	got := ParseStream(raw)
	if len(got) != 1 {
		t.Fatalf("got %d events, want 1", len(got))
	}
}

func TestMonitorSeesHumanInput(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "event42")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	m := &Monitor{devices: []string{fifo}, events: make(chan struct{}, 8)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)

	// open the writer end (monitor opens the reader end inside Run)
	time.Sleep(150 * time.Millisecond)
	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open fifo writer: %v", err)
	}
	defer w.Close()

	press := Event{Time: time.Now(), Type: 1, Code: btnLeft, Value: 1}
	release := Event{Time: time.Now(), Type: 1, Code: btnLeft, Value: 0}
	_, err = w.Write(append(EncodeEvent(press), EncodeEvent(release)...))
	if err != nil {
		t.Fatal(err)
	}

	select {
	case <-m.events:
		// exactly one event expected (press only)
		select {
		case extra := <-m.events:
			t.Fatalf("release must not emit a takeover event (got %+v)", extra)
		case <-time.After(300 * time.Millisecond):
		}
	case <-time.After(3 * time.Second):
		t.Fatal("press not detected")
	}
}

func TestNewPatternNone(t *testing.T) {
	if m := New("/nonexistent/event*"); m != nil {
		t.Fatal("no devices must yield a nil monitor")
	}
}

// TestAbsSetupBytes pins the exact wire layout the kernel expects for
// UI_ABS_SETUP: 28 bytes (0x1c is baked into the ioctl number uiAbsSetup),
// code at 0, absinfo fields at their aligned offsets — minimum at 8,
// maximum at 12 (a packed layout would put them at 6/10 and the kernel
// would read an inverted 65-million-max range).
func TestAbsSetupBytes(t *testing.T) {
	b := absSetupBytes(absX, 0, 1000)
	if len(b) != 28 {
		t.Fatalf("len = %d, want 28 (the size encoded in uiAbsSetup)", len(b))
	}
	if got := binary.LittleEndian.Uint16(b[0:2]); got != absX {
		t.Fatalf("code = %d, want %d", got, absX)
	}
	if got := int32(binary.LittleEndian.Uint32(b[8:12])); got != 0 {
		t.Fatalf("minimum = %d, want 0", got)
	}
	if got := int32(binary.LittleEndian.Uint32(b[12:16])); got != 1000 {
		t.Fatalf("maximum = %d, want 1000", got)
	}
	// value and the trailing absinfo fields stay zeroed
	for i, v := range [][2]int{{4, 8}, {16, 20}, {20, 24}, {24, 28}} {
		for off := v[0]; off < v[1]; off++ {
			if b[off] != 0 {
				t.Fatalf("byte %d (absinfo field %d) = %d, want 0", off, i, b[off])
			}
		}
	}
	// the padding between code and absinfo may be anything, but the size
	// must match the kernel struct exactly or copy_from_user overruns
}

// TestLetterCodesMatchLinuxKernel pins the letter keycodes to the actual
// values from linux/input-event-codes.h: the keyboard is QWERTY-numbered,
// not alphabetical (KEY_B is 48, not 31) — a regression here makes the
// uinput and portal backends type the wrong letter for nearly every word.
func TestLetterCodesMatchLinuxKernel(t *testing.T) {
	want := map[rune]uint16{
		'q': 16, 'w': 17, 'p': 25,
		'a': 30, 'l': 38,
		'z': 44, 'b': 48, 'n': 49, 'm': 50,
		// spot-check the rest of the alphabet against the kernel header
		'e': 18, 'r': 19, 't': 20, 'y': 21, 'u': 22, 'i': 23, 'o': 24,
		's': 31, 'd': 32, 'f': 33, 'g': 34, 'h': 35, 'j': 36, 'k': 37,
		'x': 45, 'c': 46, 'v': 47,
	}
	for r, code := range want {
		got, shift, ok := runeToKeyCode(r)
		if !ok || shift || got != code {
			t.Errorf("runeToKeyCode(%q) = %d, want KEY code %d", r, got, code)
		}
		upper, needShift, okUp := runeToKeyCode(r - 32) // toUpper for ASCII
		if !okUp || !needShift || upper != code {
			t.Errorf("runeToKeyCode(%q) = %d, want shift + %d", r-32, upper, code)
		}
	}
	// keyName (combos) uses the same table
	if got, ok := keyName("b"); !ok || got != 48 {
		t.Errorf("keyName(\"b\") = %d, want 48 (KEY_B)", got)
	}
}
