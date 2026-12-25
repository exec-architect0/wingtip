package ui

import (
	"context"
	"image"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeTTS struct {
	mu       sync.Mutex
	said     []string
	blockFor time.Duration
	failFast chan struct{} // closed → Speak returns immediately (canceled)
	canceled int
	onFinish func()
}

func (f *fakeTTS) Speak(ctx context.Context, text string) error {
	f.mu.Lock()
	f.said = append(f.said, text)
	f.mu.Unlock()
	t := time.NewTimer(f.blockFor)
	defer t.Stop()
	select {
	case <-t.C:
		if f.onFinish != nil {
			f.onFinish()
		}
		return nil
	case <-ctx.Done():
		f.mu.Lock()
		f.canceled++
		f.mu.Unlock()
		return ctx.Err()
	}
}

func (f *fakeTTS) spoken() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.said...)
}
func (f *fakeTTS) cancelCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.canceled
}

type fakeOverlay struct {
	mu     sync.Mutex
	shown  []string
	hidden int
	rects  []image.Rectangle
}

func (f *fakeOverlay) Show(text string, x, y int) error {
	f.mu.Lock()
	f.shown = append(f.shown, text)
	f.rects = append(f.rects, image.Rect(x, y, x+100, y+30))
	f.mu.Unlock()
	return nil
}
func (f *fakeOverlay) Hide() error {
	f.mu.Lock()
	f.hidden++
	f.mu.Unlock()
	return nil
}
func (f *fakeOverlay) Bounds() image.Rectangle { return image.Rectangle{} }
func (f *fakeOverlay) hiddenCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hidden
}
func (f *fakeOverlay) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.shown) == 0 {
		return ""
	}
	return f.shown[len(f.shown)-1]
}
func (f *fakeOverlay) shownTexts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.shown...)
}

func newTestRouter(tts TTS) (*Router, *fakeOverlay) {
	ov := &fakeOverlay{}
	r := NewRouter(context.Background(), tts, ov, func() (int, int, int, int) {
		return 100, 100, 1920, 1080
	})
	r.Coalesce = 120 * time.Millisecond
	return r, ov
}

func TestFreeTTS_ShowsAndSpeaks_ThenHides(t *testing.T) {
	tts := &fakeTTS{blockFor: 60 * time.Millisecond}
	r, ov := newTestRouter(tts)

	r.Say("opening chrome")
	if ov.last() != "opening chrome" {
		t.Fatalf("tooltip %q", ov.last())
	}
	if !r.Busy() {
		t.Fatal("TTS should be busy while speaking")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && ov.hiddenCount() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if ov.hiddenCount() != 1 {
		t.Fatalf("tooltip hidden %d times after audio", ov.hiddenCount())
	}
	if len(tts.spoken()) != 1 {
		t.Fatalf("spoken %v", tts.spoken())
	}
}

func TestBusyTTS_ShowsSilently_DoesNotCutSentence(t *testing.T) {
	tts := &fakeTTS{blockFor: 300 * time.Millisecond}
	r, ov := newTestRouter(tts)

	r.Say("first line") // spoken, busy for 300ms
	time.Sleep(50 * time.Millisecond)
	r.Say("second line") // TTS busy → silent update
	if ov.last() != "second line" {
		t.Fatalf("silent line must be shown immediately: %q", ov.last())
	}
	if len(tts.spoken()) != 1 {
		t.Fatalf("second line must NOT start a new utterance while busy: %v", tts.spoken())
	}
	// per spec: a line shown silently while TTS is busy is NOT spoken
	// later — the active sentence finishes, then the tooltip hides.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && ov.hiddenCount() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if ov.hidden == 0 {
		t.Fatal("tooltip must hide after the active sentence ends")
	}
	if len(tts.spoken()) != 1 {
		t.Fatalf("the silent line must not be spoken: %v", tts.spoken())
	}
}

func TestCoalescing_LatestWinsWithinWindow(t *testing.T) {
	tts := &fakeTTS{blockFor: 400 * time.Millisecond}
	r, ov := newTestRouter(tts)

	r.Say("line A") // spoken (busy)
	time.Sleep(30 * time.Millisecond)
	r.Say("line B") // silent, immediate
	r.Say("line C") // within guard window → coalesced (pending)
	r.Say("line D") // still coalesced → latest wins

	// within the guard window only B was rendered after A
	time.Sleep(50 * time.Millisecond)
	if got := strings.Join(ov.shownTexts(), "|"); got != "line A|line B" {
		t.Fatalf("guard window renders: %q", got)
	}
	// after the guard expires, the latest coalesced line renders
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !contains(ov.shownTexts(), "line D") {
		time.Sleep(20 * time.Millisecond)
	}
	if !contains(ov.shownTexts(), "line D") {
		t.Fatalf("latest-wins coalescing failed: %v", ov.shownTexts())
	}
	if contains(ov.shownTexts(), "line C") {
		t.Fatalf("superseded line must be dropped: %v", ov.shownTexts())
	}
}

func TestUrgentBypassesCoalescing(t *testing.T) {
	tts := &fakeTTS{blockFor: 400 * time.Millisecond}
	r, ov := newTestRouter(tts)
	r.Say("spoken line")
	time.Sleep(30 * time.Millisecond)
	r.SayUrgent("[thinking]")
	if ov.last() != "[thinking]" {
		t.Fatalf("urgent must render immediately: %q", ov.last())
	}
	// urgent must not have queued a second utterance while busy
	if len(tts.spoken()) != 1 {
		t.Fatalf("spoken %v", tts.spoken())
	}
}

func TestInterruptAndSayCutsTTS(t *testing.T) {
	tts := &fakeTTS{blockFor: 5 * time.Second}
	r, ov := newTestRouter(tts)
	r.Say("long sentence")
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	r.InterruptAndSay("Done. everything finished")
	if ov.last() != "Done. everything finished" {
		t.Fatalf("tooltip %q", ov.last())
	}
	// the long utterance must be canceled quickly
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && tts.cancelCount() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if tts.cancelCount() == 0 {
		t.Fatal("active utterance was not interrupted")
	}
	_ = start
	// the completion line itself gets spoken
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(tts.spoken()) < 2 {
		time.Sleep(20 * time.Millisecond)
	}
	if len(tts.spoken()) != 2 || tts.spoken()[1] != "Done. everything finished" {
		t.Fatalf("completion must be spoken: %v", tts.spoken())
	}
}

func TestStopSpeakingHides(t *testing.T) {
	tts := &fakeTTS{blockFor: 5 * time.Second}
	r, ov := newTestRouter(tts)
	r.Say("x")
	time.Sleep(30 * time.Millisecond)
	r.StopSpeaking()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && ov.hiddenCount() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if ov.hidden == 0 {
		t.Fatal("StopSpeaking must hide the tooltip")
	}
	deadline2 := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline2) && tts.cancelCount() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if tts.cancelCount() == 0 {
		t.Fatal("StopSpeaking must cancel TTS")
	}
}

func TestEdgeFlipApplied(t *testing.T) {
	// cursor near bottom-right → tooltip flips left/up
	ov := &fakeOverlay{}
	r := NewRouter(context.Background(), nil, ov, func() (int, int, int, int) {
		return 1900, 1050, 1920, 1080
	})
	r.Say("tooltip near corner")
	if len(ov.rects) == 0 {
		t.Fatal("no tooltip shown")
	}
	rect := ov.rects[0]
	if rect.Max.X > 1900 || rect.Max.Y > 1050 {
		t.Fatalf("tooltip %v overlaps the cursor/corner", rect)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
