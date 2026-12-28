package voice

import (
	"context"
	"math"
	"os"
	"path/filepath"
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

func TestParseSherpaJSON(t *testing.T) {
	// the exact shape the sherpa-onnx-offline CLI prints to stdout
	out := `{"lang": "en", "lang_probs": [], "emotion": "", "event": "", "text": "hello world", "timestamps": [0.1, 0.2], "tokens": []}`
	got, err := parseSherpaJSON(out)
	if err != nil {
		t.Fatal(err)
	}
	if got != "hello world" {
		t.Fatalf("%q", got)
	}
	if _, err := parseSherpaJSON("not json at all"); err == nil {
		t.Fatal("garbage output must error")
	}
}

func TestModelSampleRate(t *testing.T) {
	dir := t.TempDir()
	// the amy voice's .onnx.json carries its real 22050 Hz rate
	model := filepath.Join(dir, "voice.onnx")
	if err := os.WriteFile(model+".json", []byte(`{"audio":{"sample_rate":22050},"espeak":{"voice":"en-us"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := ModelSampleRate(model); got != 22050 {
		t.Fatalf("sample rate = %d, want 22050", got)
	}
	// missing config falls back rather than failing
	if got := ModelSampleRate(filepath.Join(dir, "absent.onnx")); got != 22050 {
		t.Fatalf("fallback rate = %d, want 22050", got)
	}
}

func TestPlayerTemplatesCarryRate(t *testing.T) {
	for _, tmpl := range playerTemplates {
		if !strings.Contains(tmpl, "{rate}") {
			t.Fatalf("template %q lacks a {rate} placeholder", tmpl)
		}
		if cmd := strings.ReplaceAll(tmpl, "{rate}", "22050"); strings.Contains(cmd, "{") {
			t.Fatalf("rate substitution left a placeholder in %q", cmd)
		}
	}
}

func TestRecorderTemplatesAreRaw16k(t *testing.T) {
	for _, tmpl := range recorderTemplates {
		if !strings.Contains(tmpl, "16000") {
			t.Fatalf("template %q does not record at 16 kHz", tmpl)
		}
	}
}

func TestDetectPlayerFallback(t *testing.T) {
	p := DetectPlayer()
	if p == "" {
		t.Fatal("player detection must return a fallback")
	}
}
