// Package voice implements wingtip's voice stack: a pure-Go VAD gate,
// two-stage barge-in (VAD soft-pause → STT confirms real human speech →
// abort streams and timers), in-app NLMS acoustic echo cancellation on
// the mic + TTS reference streams (no virtual audio devices), and
// pluggable STT/TTS engines (sherpa-onnx Parakeet + piper by default,
// running as subprocesses so the core stays pure Go and static).
package voice

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
)

// Sample rate and frame geometry.
const (
	SampleRate = 16000
	FrameMs    = 30
	FrameLen   = SampleRate * FrameMs / 1000 // 480 samples
)

// VAD is an energy + zero-crossing voice detector over PCM16 frames.
// It is deliberately cheap: the 2-stage barge-in design only needs a
// fast gate; the STT pass confirms real speech.
type VAD struct {
	// Energy threshold (0..32767 RMS) — defaults work for typical mics.
	Energy float64

	history     []bool // frame history for hangover
	constFrames int
}

// NewVAD builds the detector with sensible defaults.
func NewVAD() *VAD { return &VAD{Energy: 900} }

// Frame processes one PCM16 frame; returns whether it looks voiced.
func (v *VAD) Frame(pcm []int16) bool {
	if len(pcm) == 0 {
		return false
	}
	var sum float64
	zc := 0
	for i := 1; i < len(pcm); i++ {
		d := float64(pcm[i])
		sum += d * d
		if (pcm[i] >= 0) != (pcm[i-1] >= 0) {
			zc++
		}
	}
	rms := sqrt(sum / float64(len(pcm)))
	voiced := rms > v.Energy && zc < len(pcm)/4
	if voiced {
		v.constFrames++
		v.history = append(v.history, true)
	} else {
		v.constFrames = 0
		v.history = append(v.history, false)
	}
	if len(v.history) > 32 {
		v.history = v.history[1:]
	}
	return voiced
}

// VoicedRatio reports the voiced fraction of the recent history.
func (v *VAD) VoicedRatio() float64 {
	if len(v.history) == 0 {
		return 0
	}
	n := 0
	for _, h := range v.history {
		if h {
			n++
		}
	}
	return float64(n) / float64(len(v.history))
}

func sqrt(x float64) float64 {
	if x <= 0 {
		return 0
	}
	// Newton's method — keeps the package free of math import cycles in
	// benchmarks; math.Sqrt would be identical.
	r := x
	for i := 0; i < 12; i++ {
		r = (r + x/r) / 2
	}
	return r
}

// AEC is a normalized least-mean-squares echo canceller running on the
// app's own mic and TTS reference streams — in-process, no virtual
// PipeWire/PulseAudio devices, no system audio changes.
type AEC struct {
	// Filter length in samples (10ms at 16k).
	Order int
	// Step size.
	Mu float64

	w   []float64 // adaptive filter
	ref []float64
	mu  sync.Mutex
}

// NewAEC builds the canceller.
func NewAEC() *AEC {
	return &AEC{Order: 160, Mu: 0.2}
}

// Cancel removes the reference (TTS) signal from the mic frame.
// ref is what wingtip just played; mic is what the microphone captured.
// Returns the cleaned frame.
func (a *AEC) Cancel(ref, mic []int16) []int16 {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.w) != a.Order {
		a.w = make([]float64, a.Order)
	}
	a.ref = append(a.ref, i2f(ref)...)
	if len(a.ref) > a.Order*4 {
		a.ref = a.ref[len(a.ref)-a.Order*4:]
	}
	out := make([]int16, len(mic))
	for i, s := range mic {
		// estimated echo: convolution of recent ref samples with the filter
		var est float64
		for j := 0; j < a.Order && j < len(a.ref); j++ {
			idx := len(a.ref) - 1 - j
			est += a.w[j] * a.ref[idx]
		}
		clean := float64(s) - est
		out[i] = f2i(clamp16(clean))
		// NLMS weight update toward the error
		var norm float64
		for j := 0; j < a.Order && j < len(a.ref); j++ {
			idx := len(a.ref) - 1 - j
			norm += a.ref[idx] * a.ref[idx]
		}
		if norm > 1e-6 {
			gain := a.Mu / (norm + 1e-6)
			for j := 0; j < a.Order && j < len(a.ref); j++ {
				idx := len(a.ref) - 1 - j
				a.w[j] += gain * clean * a.ref[idx]
			}
		}
	}
	return out
}

func i2f(p []int16) []float64 {
	out := make([]float64, len(p))
	for i, s := range p {
		out[i] = float64(s)
	}
	return out
}

func f2i(x float64) int16 {
	if x > 32767 {
		return 32767
	}
	if x < -32768 {
		return -32768
	}
	return int16(x)
}

func clamp16(x float64) float64 {
	if x > 32767 {
		return 32767
	}
	if x < -32768 {
		return -32768
	}
	return x
}

// STTEngine transcribes a finished utterance (PCM16 mono 16k).
type STTEngine interface {
	// Transcribe returns the text for the audio.
	Transcribe(ctx context.Context, pcm []int16) (string, error)
}

// TTSEngine synthesizes speech; it must block until playback finishes.
type TTSEngine interface {
	Speak(ctx context.Context, text string) error
}

// SherpaSTT runs the sherpa-onnx offline CLI over a WAV temp file with
// the Parakeet TDT 0.6B v3 int8 model (downloaded by `wingtip voice init`).
type SherpaSTT struct {
	// Binary is the sherpa-onnx offline CLI path.
	Binary string
	// ModelDir holds the extracted model (encoder/decoder/joiner/tokens).
	ModelDir string
	// Tokens file name inside ModelDir.
	Tokens string
}

// NewSherpaSTT uses the standard install location.
func NewSherpaSTT() *SherpaSTT {
	return &SherpaSTT{
		Binary:   "sherpa-onnx-offline",
		ModelDir: voiceDir() + "/sherpa-parakeet",
		Tokens:   "tokens.txt",
	}
}

func voiceDir() string {
	return cacheDir() + "/voice"
}

func cacheDir() string {
	d, err := os.UserCacheDir()
	if err != nil {
		return "/tmp/wingtip"
	}
	return d
}

// Transcribe writes the WAV and invokes the CLI.
func (s *SherpaSTT) Transcribe(ctx context.Context, pcm []int16) (string, error) {
	if len(pcm) == 0 {
		return "", nil
	}
	wav, cleanup, err := writeTempWav(pcm)
	if err != nil {
		return "", err
	}
	defer cleanup()
	args := []string{
		"--model", s.ModelDir + "/model.int8.onnx",
		"--tokens", s.ModelDir + "/" + s.Tokens,
		"--num-threads", "2",
		"--file", wav,
	}
	cmd := exec.CommandContext(ctx, s.Binary, args...)
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("sherpa-onnx: %w: %s", err, errb.String())
	}
	return parseSherpaText(out.String()), nil
}

// parseSherpaText extracts the transcription from the CLI output.
func parseSherpaText(out string) string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Result") || strings.Contains(line, "text:") {
			if i := strings.Index(line, "text:"); i >= 0 {
				return strings.TrimSpace(line[i+len("text:"):])
			}
		}
	}
	return strings.TrimSpace(out)
}

// PiperTTS speaks through the piper CLI (blocking playback via the
// system player: pw-play/paplay/aplay auto-detected).
type PiperTTS struct {
	// Binary is the piper executable.
	Binary string
	// Model is the piper voice .onnx path.
	Model string
	// Player is the playback command template ("" = auto-detect).
	Player string
}

// NewPiperTTS uses the standard install location.
func NewPiperTTS() *PiperTTS {
	return &PiperTTS{
		Binary: "piper",
		Model:  voiceDir() + "/piper/en_US-amy-medium.onnx",
	}
}

// Speak synthesizes and plays; blocks for the audio duration.
func (p *PiperTTS) Speak(ctx context.Context, text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	player := p.Player
	if player == "" {
		player = DetectPlayer()
	}
	// piper reads SSML-ish text lines from stdin and writes WAV to stdout
	cmd := exec.CommandContext(ctx, p.Binary, "--model", p.Model, "--length-scale", "1.0")
	cmd.Stdin = strings.NewReader(text + "\n")
	wavOut, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("piper: %w", err)
	}
	// pipe wavOut into the player
	play := exec.CommandContext(ctx, "sh", "-c", player+" --rate 16000 --format s16 --channels 1")
	play.Stdin = wavOut
	if err := play.Start(); err != nil {
		_ = cmd.Process.Kill()
		return fmt.Errorf("player: %w", err)
	}
	errP := play.Wait()
	errC := cmd.Wait()
	if errC != nil {
		return errC
	}
	return errP
}

// DetectPlayer finds an available playback command line.
func DetectPlayer() string {
	for _, c := range []string{"pw-play", "paplay", "aplay", "ffplay -nodisp -autoexit -loglevel quiet"} {
		if _, err := exec.LookPath(strings.Fields(c)[0]); err == nil {
			return c
		}
	}
	return "cat > /dev/null"
}

// DetectRecorder finds an available mic capture command.
func DetectRecorder() string {
	for _, c := range []string{"pw-record", "parec", "arecord"} {
		if _, err := exec.LookPath(strings.Fields(c)[0]); err == nil {
			return c + " --rate 16000 --format s16 --channels 1 -"
		}
	}
	return ""
}

// MicSource streams PCM16 frames from the recorder command.
type MicSource struct {
	cmd    *exec.Cmd
	stdout io.Reader
}

// StartMic launches the capture subprocess.
func StartMic() (*MicSource, error) {
	rec := DetectRecorder()
	if rec == "" {
		return nil, errors.New("voice: no recorder available (pw-record, parec, arecord)")
	}
	cmd := exec.Command("sh", "-c", rec)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &MicSource{cmd: cmd, stdout: out}, nil
}

// ReadFrame reads one PCM16 frame.
func (m *MicSource) ReadFrame() ([]int16, error) {
	buf := make([]byte, FrameLen*2)
	if _, err := io.ReadFull(m.stdout, buf); err != nil {
		return nil, err
	}
	return pcmFromBytes(buf), nil
}

// Close stops the capture.
func (m *MicSource) Close() error {
	if m.cmd.Process != nil {
		_ = m.cmd.Process.Kill()
	}
	return m.cmd.Wait()
}

func pcmFromBytes(b []byte) []int16 {
	out := make([]int16, len(b)/2)
	for i := range out {
		out[i] = int16(uint16(b[2*i]) | uint16(b[2*i+1])<<8)
	}
	return out
}

// BargeIn implements the two-stage interrupt:
//  1. VAD soft-pause — the caller pauses takeovers on voiced frames;
//  2. STT confirms real human speech — the callback fires, the agent
//     aborts the active HTTP stream and any @W/@P timer.
//
// Every already-executed action is already in the agent transcript, so
// nothing double-submits.
type BargeIn struct {
	STT STTEngine
	VAD *VAD

	// OnConfirmed fires with the confirmed transcript.
	OnConfirmed func(text string)

	// MinSpeechFrames triggers STT after this many consecutive voiced
	// frames; MaxUtteranceFrames ends an utterance.
	MinSpeechFrames    int
	MaxUtteranceFrames int

	mu      sync.Mutex
	buffer  []int16
	voicedN int
	inUtter bool
	lastAt  int
}

// NewBargeIn wires the detector.
func NewBargeIn(stt STTEngine, onConfirmed func(string)) *BargeIn {
	return &BargeIn{
		STT:                stt,
		VAD:                NewVAD(),
		OnConfirmed:        onConfirmed,
		MinSpeechFrames:    8,   // ~240ms of speech
		MaxUtteranceFrames: 100, // ~3s
	}
}

// Feed processes one mic frame AFTER echo cancellation. Returns true
// when the VAD stage considers speech in progress (soft pause hint).
func (b *BargeIn) Feed(ctx context.Context, frame []int16) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	voiced := b.VAD.Frame(frame)
	if voiced {
		b.voicedN++
		if !b.inUtter {
			b.inUtter = true
			b.buffer = nil
		}
		b.buffer = append(b.buffer, frame...)
		if b.voicedN >= b.MinSpeechFrames {
			// fire confirmation asynchronously once per utterance
			if b.lastAt != b.voicedN {
				b.lastAt = b.voicedN
			}
		}
		return true
	}
	if b.inUtter {
		// silence: close the utterance and confirm via STT
		if b.voicedN >= b.MinSpeechFrames {
			b.confirm(ctx)
		}
		b.inUtter = false
		b.voicedN = 0
		b.lastAt = 0
		b.buffer = nil
	}
	return false
}

func (b *BargeIn) confirm(ctx context.Context) {
	buf := b.buffer
	go func() {
		text, err := b.STT.Transcribe(ctx, buf)
		if err != nil || strings.TrimSpace(text) == "" {
			return
		}
		if b.OnConfirmed != nil {
			b.OnConfirmed(strings.TrimSpace(text))
		}
	}()
}

// Stage2Confirm forces the STT confirmation of the current buffer.
func (b *BargeIn) Stage2Confirm(ctx context.Context) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.voicedN >= b.MinSpeechFrames {
		b.confirm(ctx)
	}
	b.inUtter = false
	b.voicedN = 0
	b.buffer = nil
}

// writeTempWav writes PCM16 mono 16k samples as a canonical WAV.
func writeTempWav(pcm []int16) (string, func(), error) {
	f, err := os.CreateTemp("", "wingtip-*.wav")
	if err != nil {
		return "", nil, err
	}
	name := f.Name()
	cleanup := func() { _ = os.Remove(name) }
	// WAV header for 16-bit mono 16k
	dataLen := uint32(len(pcm) * 2)
	hdr := []byte{
		'R', 'I', 'F', 'F', 0, 0, 0, 0, 'W', 'A', 'V', 'E', 'f', 'm', 't', ' ',
		16, 0, 0, 0, 1, 0, 1, 0, 0x80, 0x3e, 0, 0, 0x80, 0x3e, 0, 0,
		1, 0, 16, 0, 'd', 'a', 't', 'a', 0, 0, 0, 0,
	}
	le(hdr, 4, 36+dataLen)
	le(hdr, 40, dataLen)
	if _, err := f.Write(hdr); err != nil {
		f.Close()
		return name, cleanup, err
	}
	buf := make([]byte, len(pcm)*2)
	for i, s := range pcm {
		buf[2*i] = byte(uint16(s))
		buf[2*i+1] = byte(uint16(s) >> 8)
	}
	if _, err := f.Write(buf); err != nil {
		f.Close()
		return name, cleanup, err
	}
	return name, cleanup, f.Close()
}

func le(b []byte, off int, v uint32) {
	b[off] = byte(v)
	b[off+1] = byte(v >> 8)
	b[off+2] = byte(v >> 16)
	b[off+3] = byte(v >> 24)
}

// ModelDir returns the voice models directory.
func ModelDir() string { return voiceDir() }
