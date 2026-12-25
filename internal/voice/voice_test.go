package voice

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"
)

func toneAmp(i int, amp float64) float64 {
	return amp * math.Sin(2*math.Pi*float64(i)*440/16000)
}

func mkFrame(amp float64) []int16 {
	f := make([]int16, FrameLen)
	for i := range f {
		f[i] = int16(toneAmp(i, amp))
	}
	return f
}

func silence() []int16 { return make([]int16, FrameLen) }

func TestVADDetectsSpeech(t *testing.T) {
	v := NewVAD()
	// silence first
	for i := 0; i < 10; i++ {
		if v.Frame(silence()) {
			t.Fatal("silence must not be voiced")
		}
	}
	// loud tone = voiced
	if !v.Frame(mkFrame(6000)) {
		t.Fatal("loud tone must be voiced")
	}
	if v.VoicedRatio() == 0 {
		t.Fatal("ratio must accumulate")
	}
}

func TestVADIgnoresLowLevelNoise(t *testing.T) {
	v := NewVAD()
	for i := 0; i < 20; i++ {
		if v.Frame(mkFrame(50)) {
			t.Fatal("low-level noise must not count as speech")
		}
	}
}

func TestAECCancelsEcho(t *testing.T) {
	a := NewAEC()
	ref := mkFrame(4000)
	// mic captures a scaled, delayed echo of the reference
	mic := make([]int16, FrameLen)
	for i := range mic {
		mic[i] = int16(0.8 * float64(ref[i]))
	}
	// adapt over many frames
	for iter := 0; iter < 300; iter++ {
		_ = a.Cancel(ref, mic)
	}
	out := a.Cancel(ref, mic)
	eIn, eOut := energy(mic), energy(out)
	if eOut >= eIn {
		t.Fatalf("AEC did not reduce echo: in=%d out=%d", eIn, eOut)
	}
}

func energy(p []int16) int {
	var s int64
	for _, v := range p {
		s += int64(v) * int64(v)
	}
	return int(math.Sqrt(float64(s) / float64(len(p))))
}

type fakeSTT struct {
	got  [][]int16
	text string
}

func (f *fakeSTT) Transcribe(ctx context.Context, pcm []int16) (string, error) {
	f.got = append(f.got, pcm)
	return f.text, nil
}

func TestBargeInTwoStage(t *testing.T) {
	stt := &fakeSTT{text: "stop doing that"}
	confirms := make(chan string, 4)
	b := NewBargeIn(stt, func(text string) {
		confirms <- text
	})
	b.MinSpeechFrames = 5

	ctx := context.Background()
	// stage 1: VAD sees speech in progress
	for i := 0; i < 8; i++ {
		if !b.Feed(ctx, mkFrame(5000)) {
			t.Fatalf("frame %d should be soft-paused", i)
		}
	}
	// stage 2: silence closes the utterance → STT confirms
	b.Feed(ctx, silence())
	select {
	case txt := <-confirms:
		if txt != "stop doing that" {
			t.Fatalf("confirmed %q", txt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no confirmation fired")
	}
	// the STT got real speech audio
	if len(stt.got) != 1 || len(stt.got[0]) < 5*FrameLen {
		t.Fatalf("transcribe got %d buffers of %d samples", len(stt.got), len(stt.got[0]))
	}
}

func TestBargeInShortNoiseNoConfirm(t *testing.T) {
	stt := &fakeSTT{text: "x"}
	confirms := make(chan string, 4)
	b := NewBargeIn(stt, func(text string) { confirms <- text })
	b.MinSpeechFrames = 5
	ctx := context.Background()
	for i := 0; i < 3; i++ { // too short
		b.Feed(ctx, mkFrame(5000))
	}
	b.Feed(ctx, silence())
	select {
	case <-confirms:
		t.Fatal("short noise burst must not confirm")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestParseSherpaText(t *testing.T) {
	got := parseSherpaText("Num frames: 100\nResult 0: text: hello world\n")
	if strings.TrimSpace(got) != "hello world" {
		t.Fatalf("%q", got)
	}
}

func TestDetectPlayerFallback(t *testing.T) {
	p := DetectPlayer()
	if p == "" {
		t.Fatal("player detection must return a fallback")
	}
}
