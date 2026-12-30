package voice

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSherpaNativeRealModel drives the REAL persistent recognizer
// (dlopen libsherpa-onnx-c-api + the Parakeet int8 model) against the
// model tarball's own English test wav and compares with the CLI path.
//
// This is the test that pins the whole reason the native path exists:
// the CLI reloads the 600M-parameter model from disk on EVERY
// utterance; the recognizer loads once. The timing section asserts the
// difference on real hardware rather than assuming it.
//
// Gated: run scripts/fetch-voice-models.sh first (models + the shared
// library), then set WINGTIP_TEST_STT=1.
func TestSherpaNativeRealModel(t *testing.T) {
	if os.Getenv("WINGTIP_TEST_STT") == "" {
		t.Skip("set WINGTIP_TEST_STT=1 with the voice models fetched (scripts/fetch-voice-models.sh)")
	}
	stt := NewSherpaSTT()
	for _, f := range stt.Files() {
		if _, err := os.Stat(f); err != nil {
			t.Skipf("voice model missing (%s): run scripts/fetch-voice-models.sh", f)
		}
	}

	nat, err := getSherpaNative(stt)
	if err != nil {
		t.Skipf("native recognizer unavailable, CLI fallback in use: %v", err)
	}

	// the model tarball's own test wav — a known sentence
	wavPath := filepath.Join(stt.ModelDir, "test_wavs", "en.wav")
	if _, err := os.Stat(wavPath); err != nil {
		t.Skipf("test wav missing: %v", err)
	}
	pcm, err := readWavMono16k(wavPath)
	if err != nil {
		t.Fatalf("read wav: %v", err)
	}
	if len(pcm) == 0 {
		t.Fatal("empty wav")
	}

	// 1. correctness: the known sentence comes back
	start := time.Now()
	text, err := nat.Transcribe(pcm)
	if err != nil {
		t.Fatalf("native transcribe: %v", err)
	}
	first := time.Since(start)
	t.Logf("native first utterance (includes decode): %v -> %q", first, text)
	if !strings.Contains(text, "Ask not what your country") {
		t.Errorf("native transcript wrong: %q", text)
	}

	// 2. the persistence claim: the SECOND utterance must not pay the
	// model-load again — it is the exact cost the CLI pays forever
	start = time.Now()
	text2, err := nat.Transcribe(pcm)
	if err != nil {
		t.Fatalf("native transcribe 2: %v", err)
	}
	second := time.Since(start)
	t.Logf("native second utterance (warm): %v", second)
	if !strings.Contains(text2, "Ask not what your country") {
		t.Errorf("warm transcript wrong: %q", text2)
	}

	// 3. the CLI comparison: same audio, cold process
	start = time.Now()
	cliText, err := stt.transcribeCLI(context.Background(), pcm)
	if err != nil {
		t.Fatalf("cli transcribe: %v", err)
	}
	cli := time.Since(start)
	t.Logf("cli utterance (cold process, every time): %v -> %q", cli, cliText)
	if !strings.Contains(cliText, "Ask not what your country") {
		t.Errorf("cli transcript wrong: %q", cliText)
	}

	// the honest claim: warm native beats the CLI
	if second > cli {
		t.Errorf("warm native %v is SLOWER than the CLI %v — the persistence fix regressed", second, cli)
	}
	t.Logf("PERSISTENT STT: warm in-process %v vs CLI %v (%.1fx faster)",
		second, cli, float64(cli)/float64(second))
}

// readWavMono16k decodes a canonical 16-bit mono 16k WAV into PCM16.
func readWavMono16k(path string) ([]int16, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(b) < 44 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return nil, os.ErrInvalid
	}
	// walk the chunks to the data block
	off := 12
	for off+8 <= len(b) {
		id := string(b[off : off+4])
		sz := int(b[off+4]) | int(b[off+5])<<8 | int(b[off+6])<<16 | int(b[off+7])<<24
		if id == "data" {
			data := b[off+8 : off+8+sz]
			out := make([]int16, len(data)/2)
			for i := range out {
				out[i] = int16(uint16(data[2*i]) | uint16(data[2*i+1])<<8)
			}
			return out, nil
		}
		off += 8 + sz
		if sz%2 == 1 {
			off++
		}
	}
	return nil, os.ErrInvalid
}
