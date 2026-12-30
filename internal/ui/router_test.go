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

// firstRect polls for the first tooltip rectangle the PRESENT LANE
// draws. The lane made Show asynchronous, so the rects are written from
// another goroutine — reading them raw is a data race (the CI race
// detector caught exactly that), and every read goes through the lock.
func (f *fakeOverlay) firstRect() (image.Rectangle, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.rects) == 0 {
		return image.Rectangle{}, false
	}
	return f.rects[0], true
}

// waitShown polls until the present lane drained and the fake overlay
// recorded the line (or the deadline hits). The compositor lane made
// Show/Hide asynchronous BY DESIGN — the agent must never block on a
// tooltip — so tests that assert the overlay state wait for the lane.
func waitShown(t *testing.T, ov *fakeOverlay, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && ov.last() != want {
		time.Sleep(10 * time.Millisecond)
	}
	if ov.last() != want {
		t.Fatalf("tooltip %q, want %q", ov.last(), want)
	}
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
	waitShown(t, ov, "opening chrome")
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
	waitShown(t, ov, "second line")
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
	waitShown(t, ov, "[thinking]")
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
	waitShown(t, ov, "Done. everything finished")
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
	deadline := time.Now().Add(2 * time.Second)
	rect, ok := image.Rectangle{}, false
	for time.Now().Before(deadline) && !ok {
		rect, ok = ov.firstRect()
		if !ok {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !ok {
		t.Fatal("no tooltip shown")
	}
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

// Without a TTS engine the tooltip must hide itself: a routine line is
// held for a readable moment scaled to its length, not forever.
func TestTooltipOnly_HidesAfterReadableHold(t *testing.T) {
	r, ov := newTestRouter(nil)
	r.Say("opening firefox and searching")
	waitShown(t, ov, "opening firefox and searching")
	if r.Busy() {
		t.Fatal("no TTS engine means the router is never busy")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && ov.hiddenCount() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if ov.hiddenCount() != 1 {
		t.Fatalf("tooltip hid %d times, want exactly one readable hold", ov.hiddenCount())
	}
}

// The hold is scaled to the line: a long line stays longer than a short
// one, and it never exceeds the 2.5 s ceiling.
func TestHoldForScalesWithLength(t *testing.T) {
	r, _ := newTestRouter(nil)
	short := r.HoldFor("ok")
	long := r.HoldFor(strings.Repeat("word ", 40))
	if short >= long {
		t.Fatalf("a longer line must be held longer: %v vs %v", short, long)
	}
	if long > 2500*time.Millisecond {
		t.Fatalf("hold %v exceeds the 2.5s ceiling", long)
	}
	if short < 1500*time.Millisecond {
		t.Fatalf("hold %v is shorter than the 1.5s floor", short)
	}
}

// Routine updates that arrive while the voice is busy are shown silently
// and are never spoken afterwards.
func TestBusyRoutineUpdate_IsNeverReplayed(t *testing.T) {
	tts := &fakeTTS{blockFor: 250 * time.Millisecond}
	r, ov := newTestRouter(tts)
	r.Say("first")
	time.Sleep(40 * time.Millisecond)
	r.Say("second")
	time.Sleep(40 * time.Millisecond)
	r.Say("third")
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && tts.cancelCount() == 0 && r.Busy() {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond) // long after the first utterance ended
	spoken := tts.spoken()
	if len(spoken) != 1 || spoken[0] != "first" {
		t.Fatalf("only the first line may be spoken, got %v", spoken)
	}
	_ = ov
}

// Urgent lines bypass coalescing even when a routine update is already
// pending in the guard window.
func TestUrgentBypassesPendingRoutineLine(t *testing.T) {
	tts := &fakeTTS{blockFor: 200 * time.Millisecond}
	r, ov := newTestRouter(tts)
	r.Say("routine one")
	r.Say("routine two") // inside the guard window: coalesced
	r.SayUrgent("[thinking]")
	waitShown(t, ov, "[thinking]")
}

// Duck suspends routine speech for stage 1 of barge-in and cuts the
// active utterance; Unduck restores it.
func TestDuckCutsSpeechAndHoldsRoutineLines(t *testing.T) {
	tts := &fakeTTS{blockFor: 400 * time.Millisecond}
	r, _ := newTestRouter(tts)
	r.Say("a long sentence")
	time.Sleep(40 * time.Millisecond)
	r.Duck()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && tts.cancelCount() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if tts.cancelCount() == 0 {
		t.Fatal("duck must cancel the active utterance")
	}
	r.Say("routine while ducked")
	if len(tts.spoken()) != 1 {
		t.Fatalf("routine speech must stay silent while ducked, got %v", tts.spoken())
	}
	r.Unduck()
	r.Say("after undock")
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(tts.spoken()) < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	if len(tts.spoken()) != 2 {
		t.Fatalf("speech must resume after undock, got %v", tts.spoken())
	}
}

// slowCancelTTS is the real-world TTS shape: Speak keeps hanging for a
// moment AFTER its context is cancelled (a piper subprocess must die and
// drain), so the stale utterance's cleanup races the successor's speech.
type slowCancelTTS struct {
	mu       sync.Mutex
	said     []string
	rel      []chan struct{}
	released []bool
}

func (f *slowCancelTTS) Speak(ctx context.Context, text string) error {
	f.mu.Lock()
	f.said = append(f.said, text)
	c := make(chan struct{})
	f.rel = append(f.rel, c)
	f.released = append(f.released, false)
	f.mu.Unlock()
	<-ctx.Done() // the utterance is cut…
	<-c          // …but the teardown lingers a moment (subprocess drain)
	return ctx.Err()
}

func (f *slowCancelTTS) release(i int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i < len(f.rel) && !f.released[i] {
		f.released[i] = true
		close(f.rel[i])
	}
}

// TestStaleUtteranceFinishKeepsSuccessorState pins the /D and barge-in
// ordering: the cancelled utterance's Speak returns asynchronously, and
// its cleanup must not hide the new line's tooltip, clear busy, or eat
// the successor's cancel handle while it is still talking.
func TestStaleUtteranceFinishKeepsSuccessorState(t *testing.T) {
	tts := &slowCancelTTS{}
	r, ov := newTestRouter(tts)

	r.Say("first")
	time.Sleep(50 * time.Millisecond) // let it become the active utterance
	r.InterruptAndSay("second")
	waitShown(t, ov, "second")

	// the FIRST utterance's Speak returns now, mid-second-speech
	tts.release(0)
	time.Sleep(150 * time.Millisecond)

	if !r.Busy() {
		t.Fatal("busy cleared by the stale utterance's cleanup")
	}
	if r.Hidden() {
		t.Fatal("tooltip hidden by the stale utterance's cleanup")
	}
	if got := r.Displayed(); got != "second" {
		t.Fatalf("displayed %q, want the successor's line", got)
	}

	// the successor must still be cancellable
	r.StopSpeaking()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && r.Busy() {
		time.Sleep(10 * time.Millisecond)
	}
	if r.Busy() {
		t.Fatal("the successor lost its cancel handle")
	}
	tts.release(1)
}
