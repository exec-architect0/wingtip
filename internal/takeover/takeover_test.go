package takeover

import (
	"context"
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
