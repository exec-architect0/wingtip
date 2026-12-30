package voice

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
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

func TestAECCancelsDelayedEcho(t *testing.T) {
	// a real room: the echo of a ref sample reaches the mic ~25 ms
	// later, inside the 100 ms filter window, while near-end speech at
	// another frequency must survive the cancellation
	a := NewAEC()
	const delay = 400 // samples = 25 ms
	var hist []int16
	total := 0
	var lastIn, lastOut int
	for iter := 0; iter < 400; iter++ {
		ref := make([]int16, FrameLen)
		for i := range ref {
			ref[i] = int16(toneAmp(total+i, 4000))
		}
		hist = append(hist, ref...)
		mic := make([]int16, FrameLen)
		for i := range mic {
			src := total + i - delay
			if src >= 0 {
				mic[i] = int16(0.7 * float64(hist[src]))
			}
			// near-end voice: 1900 Hz, much quieter than the echo
			mic[i] += int16(600 * math.Sin(2*math.Pi*float64(total+i)*1900/16000))
		}
		total += FrameLen
		lastIn, lastOut = energy(mic), energy(a.Cancel(ref, mic))
	}
	// the echo (~2800 amplitude) must be gone…
	if lastOut > lastIn/2 {
		t.Fatalf("delayed echo not cancelled: in=%d out=%d", lastIn, lastOut)
	}
	// …while the near-end tone (RMS ~424) stays audible in the output
	if lastOut < 200 {
		t.Fatalf("near-end speech damaged by over-cancellation: out=%d", lastOut)
	}
}

func TestAECAddRefResamplesToMicClock(t *testing.T) {
	// the TTS tap streams at 22050 Hz; the AEC must land it on 16 kHz
	a := NewAEC()
	a.AddRef(mkFrame(4000), SampleRate) // 480 aligned samples
	tts := make([]int16, 2205)          // 100 ms at 22050 Hz
	for i := range tts {
		tts[i] = int16(3000 * math.Sin(2*math.Pi*float64(i)*440/22050))
	}
	a.AddRef(tts, 22050)
	a.mu.Lock()
	got := len(a.ref) - a.preRoll // minus the pipeline pre-roll zeros
	a.mu.Unlock()
	// 480 + 100 ms resampled to 16 kHz = 480 + 1600
	if got < 2080-1 || got > 2080+1 {
		t.Fatalf("reference history = %d samples, want ~2080", got)
	}
}

func TestResamplerKeepsStreamAndLength(t *testing.T) {
	r := Resampler{From: 22050, To: SampleRate}
	var total int
	for chunk := 0; chunk < 10; chunk++ {
		in := make([]int16, 2205) // 100 ms
		for i := range in {
			in[i] = int16(toneAmp(i+chunk*2205, 3000) * 22050 / SampleRate)
		}
		out := r.Process(in)
		total += len(out)
	}
	// 1 s of 22050 Hz → ~16000 samples at 16 kHz (±1 per chunk)
	if total < 16000-10 || total > 16000+10 {
		t.Fatalf("resampled length = %d, want ~16000", total)
	}
	// and the waveform survives: RMS of one chunk stays in the ballpark
	r = Resampler{From: 22050, To: SampleRate}
	in := make([]int16, 2205)
	for i := range in {
		in[i] = int16(toneAmp(i, 3000) * 22050 / SampleRate)
	}
	out := r.Process(in)
	inRMS, outRMS := energy(in), energy(out)
	if float64(outRMS) < 0.8*float64(inRMS) || float64(outRMS) > 1.25*float64(inRMS) {
		t.Fatalf("waveform amplitude distorted: in=%d out=%d", inRMS, outRMS)
	}
	// passthrough when rates match
	pas := Resampler{From: SampleRate, To: SampleRate}
	if got := pas.Process(in); len(got) != len(in) {
		t.Fatalf("passthrough changed length: %d", len(got))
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
	b.SilenceFrames = 1 // close on the first unvoiced frame (unit level)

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
	b.SilenceFrames = 1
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

func TestBargeInStage1HoldAndReject(t *testing.T) {
	stt := &fakeSTT{text: ""}
	confirms := make(chan string, 4)
	holds, rejects := 0, 0
	b := NewBargeIn(stt, func(text string) { confirms <- text })
	b.MinSpeechFrames = 5
	b.SilenceFrames = 1
	b.OnSpeechStart = func() { holds++ }
	b.OnRejected = func() { rejects++ }
	ctx := context.Background()

	// four voiced frames: the hold fires at frame 3
	for i := 0; i < 4; i++ {
		b.Feed(ctx, mkFrame(5000))
	}
	if holds != 1 {
		t.Fatalf("stage-1 holds = %d, want 1", holds)
	}
	// silence with too little speech: the hold is released, no confirm
	b.Feed(ctx, silence())
	if rejects != 1 {
		t.Fatalf("rejections = %d, want 1", rejects)
	}
	select {
	case <-confirms:
		t.Fatal("short burst must not confirm")
	default:
	}
}

func TestBargeInEmptyTranscriptReleases(t *testing.T) {
	stt := &fakeSTT{text: "   "} // STT ran, heard nothing
	confirms := make(chan string, 4)
	rejected := make(chan struct{}, 4)
	b := NewBargeIn(stt, func(text string) { confirms <- text })
	b.MinSpeechFrames = 5
	b.SilenceFrames = 1
	b.OnRejected = func() { rejected <- struct{}{} }
	ctx := context.Background()
	for i := 0; i < 8; i++ {
		b.Feed(ctx, mkFrame(5000))
	}
	b.Feed(ctx, silence())
	select {
	case <-rejected:
	case <-time.After(2 * time.Second):
		t.Fatal("empty transcript must release the hold")
	}
	select {
	case <-confirms:
		t.Fatal("empty transcript must not confirm")
	default:
	}
}

func TestBargeInCapsLongUtterances(t *testing.T) {
	stt := &fakeSTT{text: "stop right there"}
	confirms := make(chan string, 4)
	b := NewBargeIn(stt, func(text string) { confirms <- text })
	b.MinSpeechFrames = 5
	b.MaxUtteranceFrames = 10 // short cap for the test
	ctx := context.Background()
	// speech never pauses: the cap alone must close the utterance (12
	// frames → one capped confirmation, then a fresh start that is too
	// short to close)
	for i := 0; i < 12; i++ {
		b.Feed(ctx, mkFrame(5000))
	}
	select {
	case txt := <-confirms:
		if txt != "stop right there" {
			t.Fatalf("confirmed %q", txt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the utterance cap never confirmed")
	}
	if len(stt.got) != 1 || len(stt.got[0]) != 10*FrameLen {
		t.Fatalf("transcribe got %d buffers of %d samples", len(stt.got), len(stt.got[0]))
	}
}

// TestBargeInHangoverBridgesWordGaps pins the soft pause: one or two
// unvoiced frames mid-speech are part of the utterance, only the full
// SilenceFrames run closes it — so "hey wingtip … stop that" is ONE STT
// confirmation, not per-word fragments.
func TestBargeInHangoverBridgesWordGaps(t *testing.T) {
	stt := &fakeSTT{text: "hey wingtip stop that"}
	confirms := make(chan string, 4)
	rejected := make(chan struct{}, 4)
	b := NewBargeIn(stt, func(text string) { confirms <- text })
	b.MinSpeechFrames = 5
	b.OnRejected = func() { rejected <- struct{}{} }
	ctx := context.Background()

	for i := 0; i < 6; i++ {
		b.Feed(ctx, mkFrame(5000))
	}
	// a two-frame inter-word gap must not close the utterance…
	for i := 0; i < 2; i++ {
		if !b.Feed(ctx, silence()) {
			t.Fatalf("gap frame %d closed the utterance (no hangover)", i)
		}
	}
	select {
	case <-rejected:
		t.Fatal("an inter-word gap must not reject the utterance")
	default:
	}
	for i := 0; i < 4; i++ {
		b.Feed(ctx, mkFrame(5000))
	}
	// …only the full SilenceFrames run does
	for i := 0; i < b.SilenceFrames; i++ {
		b.Feed(ctx, silence())
	}
	select {
	case txt := <-confirms:
		if txt != "hey wingtip stop that" {
			t.Fatalf("confirmed %q", txt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("utterance never confirmed after the full pause")
	}
	// one utterance: 6 voiced + 2 gap + 4 voiced frames, plus the
	// SilenceFrames tail that closed it (the whole buffered window)
	want := (6 + 2 + 4 + b.SilenceFrames) * FrameLen
	if len(stt.got) != 1 || len(stt.got[0]) != want {
		t.Fatalf("transcribe got %d buffers of %d samples, want 1 of %d", len(stt.got), len(stt.got[0]), want)
	}
}

// TestCopyPCMReturnsReadErrors pins the error semantics: a broken read
// must surface (the old copy returned nil for every read error).
func TestCopyPCMReturnsReadErrors(t *testing.T) {
	boom := errors.New("pipe broken")
	src := io.MultiReader(strings.NewReader("\x01\x02\x03\x04"), errReader{boom})
	var dst bytes.Buffer
	err := copyPCM(&dst, src, nil, 16000)
	if err == nil || !strings.Contains(err.Error(), "pipe broken") {
		t.Fatalf("copyPCM err = %v, want the read error", err)
	}
	if dst.String() != "\x01\x02\x03\x04" {
		t.Fatalf("written %q", dst.String())
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// TestTempWavHeader checks the canonical 16-bit mono 16k header: byte
// rate 32000 and block align 2 (the old header repeated the sample rate
// and claimed 1-byte blocks, breaking frame-count-validating readers).
func TestTempWavHeader(t *testing.T) {
	pcm := mkFrame(100)
	path, cleanup, err := writeTempWav(pcm)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 44 {
		t.Fatalf("file too short: %d", len(raw))
	}
	sampleRate := binary.LittleEndian.Uint32(raw[24:28])
	byteRate := binary.LittleEndian.Uint32(raw[28:32])
	blockAlign := binary.LittleEndian.Uint16(raw[32:34])
	bits := binary.LittleEndian.Uint16(raw[34:36])
	if sampleRate != 16000 || byteRate != 32000 || blockAlign != 2 || bits != 16 {
		t.Fatalf("rate=%d byteRate=%d align=%d bits=%d", sampleRate, byteRate, blockAlign, bits)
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

func TestPiperTapStreamsReference(t *testing.T) {
	dir := t.TempDir()
	// a fake piper: ignores its args, streams a fixed byte pattern to
	// stdout after reading stdin (octal escapes: printf must stay POSIX)
	script := filepath.Join(dir, "piper")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nhead -c 64 >/dev/null\nprintf '\\001\\000\\002\\000\\377\\177'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	model := filepath.Join(dir, "voice.onnx")
	if err := os.WriteFile(model, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(model+".json", []byte(`{"audio":{"sample_rate":16000}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var got []int16
	gotRate := 0
	p := &PiperTTS{
		Binary: script,
		Model:  model,
		Player: "cat > /dev/null",
		Tap: func(pcm []int16, rate int) {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, pcm...)
			gotRate = rate
		},
	}
	if err := p.Speak(context.Background(), "hello"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotRate != 16000 {
		t.Fatalf("tap rate = %d, want 16000", gotRate)
	}
	want := []int16{1, 2, 32767}
	if len(got) != len(want) {
		t.Fatalf("tap got %d samples, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("tap[%d] = %d, want %d", i, got[i], want[i])
		}
	}
}

// oddReader hands out deliberately odd-sized chunks: 3, 7, 1, 2049,
// bytes… whatever pipe buffering happens to produce. Any byte that
// cannot form a sample yet must be carried into the next read.
func TestCopyPCMKeepsSamplesAlignedAcrossOddReads(t *testing.T) {
	samples := make([]int16, 500)
	for i := range samples {
		samples[i] = int16(i*7 - 3000)
	}
	raw := make([]byte, len(samples)*2)
	for i, s := range samples {
		raw[2*i] = byte(uint16(s))
		raw[2*i+1] = byte(uint16(s) >> 8)
	}

	chunkSizes := []int{3, 7, 1, 2049, 5, 8192, 13, 41, 2, 1}
	pr, pw := io.Pipe()
	go func() {
		for off := 0; off < len(raw); {
			n := chunkSizes[off%len(chunkSizes)]
			if off+n > len(raw) {
				n = len(raw) - off
			}
			if _, err := pw.Write(raw[off : off+n]); err != nil {
				pw.CloseWithError(err)
				return
			}
			off += n
		}
		pw.Close()
	}()

	var tapMu sync.Mutex
	var tapped []int16
	dst := &bytes.Buffer{}
	if err := copyPCM(dst, pr, func(pcm []int16, rate int) {
		if rate != 16000 {
			t.Errorf("tap rate = %d, want 16000", rate)
		}
		tapMu.Lock()
		tapped = append(tapped, pcm...)
		tapMu.Unlock()
	}, 16000); err != nil {
		t.Fatal(err)
	}
	tapMu.Lock()
	defer tapMu.Unlock()

	if !bytesEqual(dst.Bytes(), raw) {
		t.Fatal("the player stream lost or reordered bytes")
	}
	if len(tapped) != len(samples) {
		t.Fatalf("tap got %d samples, want %d", len(tapped), len(samples))
	}
	for i := range samples {
		if tapped[i] != samples[i] {
			t.Fatalf("tap[%d] = %d, want %d — a sample was misaligned", i, tapped[i], samples[i])
		}
	}
}

// Close must be callable from the reader loop and the cancellation
// watchdog alike — the first one wins, the second is a no-op.
func TestMicSourceCloseIsIdempotent(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 30")
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start a subprocess here: %v", err)
	}
	m := &MicSource{cmd: cmd}
	var wg sync.WaitGroup
	wg.Add(2)
	for range 2 {
		go func() {
			defer wg.Done()
			_ = m.Close()
		}()
	}
	wg.Wait()
	// the third Close replays the first result: it must not wait again
	// (which would be "exec: Wait was already called") or panic
	if err := m.Close(); err == nil {
		t.Fatal("Close must report the kill it performed")
	}
	if cmd.ProcessState == nil {
		t.Fatal("the recorder subprocess was not reaped")
	}
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestDetectPlayerFallback(t *testing.T) {
	p := DetectPlayer()
	if p == "" {
		t.Fatal("player detection must return a fallback")
	}
}

// TestBargeInDefaultHangoverSegmentsSentences pins the DEFAULT
// segmentation: a ~500 ms mid-sentence pause (people pause 300–600 ms
// between words and phrases) must NOT close the utterance — the 300 ms
// default once shredded every sentence into fragments, each fragment
// interrupting the model mid-turn ("thrown a short phrase, then
// interrupted, then another short phrase"). Only a real sentence pause
// (~800 ms) closes it.
func TestBargeInDefaultHangoverSegmentsSentences(t *testing.T) {
	stt := &fakeSTT{text: "please click the green square over there"}
	confirms := make(chan string, 4)
	b := NewBargeIn(stt, func(text string) { confirms <- text })
	b.MinSpeechFrames = 5
	ctx := context.Background()

	// "please click the …" — six voiced frames
	for i := 0; i < 6; i++ {
		b.Feed(ctx, mkFrame(5000))
	}
	// …a 500 ms mid-sentence pause: 16 frames at ~30 ms must NOT close
	for i := 0; i < 16; i++ {
		if !b.Feed(ctx, silence()) {
			t.Fatal("a 500ms mid-sentence pause closed the utterance — the default hangover is too short")
		}
	}
	// "…green square over there" — the rest of the sentence
	for i := 0; i < 6; i++ {
		b.Feed(ctx, mkFrame(5000))
	}
	select {
	case <-confirms:
		t.Fatal("the utterance closed early — the sentence was split")
	default:
	}
	// a real sentence pause (~840 ms: 28 frames) closes it
	for i := 0; i < 28; i++ {
		b.Feed(ctx, silence())
	}
	select {
	case txt := <-confirms:
		if txt != "please click the green square over there" {
			t.Fatalf("confirmed %q", txt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the sentence pause never closed the utterance")
	}
	if len(stt.got) != 1 {
		t.Fatalf("got %d utterances, want exactly 1 — the sentence must arrive as ONE piece", len(stt.got))
	}
}
