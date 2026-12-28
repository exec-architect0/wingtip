// Package voice implements wingtip's voice stack: a pure-Go VAD gate,
// two-stage barge-in (VAD soft-pause → STT confirms real human speech →
// abort streams and timers), in-app NLMS acoustic echo cancellation on
// the mic + TTS reference streams (no virtual audio devices), and
// pluggable STT/TTS engines (sherpa-onnx Parakeet + piper by default,
// running as subprocesses so the core stays pure Go and static).
package voice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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

// Resampler linearly converts between sample rates, carrying its phase
// across Process calls so a stream stays continuous. Linear
// interpolation is plenty for AEC reference material: the adaptive
// filter relearns the exact path anyway.
type Resampler struct {
	// From and To are the sample rates in Hz.
	From, To int

	prev float64 // last input sample
	pos  float64 // phase toward the current input sample, in [0,1)
}

// Process converts one buffer; the output length varies by ±1 sample.
// From == To (or unset rates) passes the input through untouched.
func (r *Resampler) Process(in []int16) []int16 {
	if r.From <= 0 || r.To <= 0 || r.From == r.To {
		return in
	}
	step := float64(r.From) / float64(r.To) // input samples per output sample
	out := make([]int16, 0, len(in)*r.To/r.From+2)
	for _, s := range in {
		cur := float64(s)
		for r.pos < 1 {
			out = append(out, f2i(r.prev+(cur-r.prev)*r.pos))
			r.pos += step
		}
		r.pos--
		r.prev = cur
	}
	return out
}

// AEC is a block-NLMS echo canceller running on the app's own mic and
// TTS reference streams — in-process, no virtual PipeWire/PulseAudio
// devices, no system audio changes.
//
// The reference ring is fed by AddRef (TTS output, resampled to the
// 16 kHz mic clock) or the immediate ref argument of Cancel; the filter
// spans Order samples of echo path, which covers the speaker→mic
// acoustic delay plus one frame of arrival skew.
type AEC struct {
	// Order is the adaptive filter length in samples (10 ms per 160).
	Order int
	// Mu is the NLMS step size (0 < Mu ≤ 2; 0.5 is a safe default).
	Mu float64

	w   []float64
	ref []float64
	rs  Resampler
	mu  sync.Mutex
}

// NewAEC builds the canceller: 1600 taps = 100 ms of echo path.
func NewAEC() *AEC { return &AEC{Order: 1600, Mu: 0.5} }

// AddRef feeds TTS output at rate Hz into the reference ring. Safe for
// concurrent use with Cancel (the mic loop and the TTS tap run on
// different goroutines).
func (a *AEC) AddRef(pcm []int16, rate int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.rs.From != rate || a.rs.To != SampleRate {
		a.rs = Resampler{From: rate, To: SampleRate}
	}
	a.ref = append(a.ref, i2f(a.rs.Process(pcm))...)
	a.trim()
}

func (a *AEC) trim() {
	if len(a.ref) > a.Order*2 {
		a.ref = a.ref[len(a.ref)-a.Order*2:]
	}
}

// Cancel removes the reference (TTS) signal from the mic frame and
// adapts the filter. A non-nil ref appends it to the ring first
// (aligned streams); nil uses what AddRef has fed so far. Returns the
// cleaned frame.
func (a *AEC) Cancel(ref, mic []int16) []int16 {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Order <= 0 {
		return mic
	}
	if len(a.w) != a.Order {
		a.w = make([]float64, a.Order)
	}
	if ref != nil {
		a.ref = append(a.ref, i2f(ref)...)
		a.trim()
	}
	if len(a.ref) < a.Order {
		// not enough history to model the path yet: pass through
		return mic
	}
	out := make([]int16, len(mic))
	for i, s := range mic {
		n := len(a.ref)
		// estimated echo: the newest reference samples are the echo of
		// the recent past the filter spans
		var est, pwr float64
		for j := 0; j < a.Order; j++ {
			x := a.ref[n-1-j]
			est += a.w[j] * x
			pwr += x * x
		}
		e := float64(s) - est
		out[i] = f2i(clamp16(e))
		// NLMS weight update toward the error (stable for 0 < Mu < 2)
		if pwr > 1e-6 {
			g := a.Mu / pwr
			for j := 0; j < a.Order; j++ {
				a.w[j] += g * e * a.ref[n-1-j]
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
	return d + "/wingtip"
}

// Files returns the model files Transcribe needs; all must exist after
// `wingtip voice init`.
func (s *SherpaSTT) Files() []string {
	return []string{
		filepath.Join(s.ModelDir, "encoder.int8.onnx"),
		filepath.Join(s.ModelDir, "decoder.int8.onnx"),
		filepath.Join(s.ModelDir, "joiner.int8.onnx"),
		filepath.Join(s.ModelDir, s.Tokens),
	}
}

// Transcribe writes the WAV and invokes the CLI. The wav file is a
// positional argument; the parakeet model is a NeMo transducer, so the
// encoder/decoder/joiner trio plus --model-type=nemo_transducer are
// required (see the sherpa-onnx offline CLI usage).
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
		"--encoder=" + filepath.Join(s.ModelDir, "encoder.int8.onnx"),
		"--decoder=" + filepath.Join(s.ModelDir, "decoder.int8.onnx"),
		"--joiner=" + filepath.Join(s.ModelDir, "joiner.int8.onnx"),
		"--tokens=" + filepath.Join(s.ModelDir, s.Tokens),
		"--model-type=nemo_transducer",
		"--num-threads=2",
		wav,
	}
	cmd := exec.CommandContext(ctx, s.Binary, args...)
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("sherpa-onnx: %w: %s", err, errb.String())
	}
	return parseSherpaJSON(out.String())
}

// parseSherpaJSON extracts the transcript from the JSON object the CLI
// prints to stdout — all logging goes to stderr, so stdout holds only
// something like {"lang":"en",...,"text":"hello world","timestamps":[]}.
func parseSherpaJSON(out string) (string, error) {
	var res struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &res); err != nil {
		return "", fmt.Errorf("sherpa-onnx: unexpected output: %.160s", out)
	}
	return res.Text, nil
}

// PiperTTS speaks through the piper CLI: `--output-raw` streams raw
// PCM16 samples at the voice's own sample rate, which is piped straight
// into a raw-capable system player (pw-play/paplay/aplay/ffplay).
type PiperTTS struct {
	// Binary is the piper executable (PATH or the `wingtip voice init`
	// download).
	Binary string
	// Model is the piper voice .onnx path.
	Model string
	// Config is the --config override; "" uses Model + ".onnx.json" (what
	// piper itself auto-discovers).
	Config string
	// Player is the raw-PCM playback template ("" = auto-detect).
	Player string
	// Tap, when set, receives every raw PCM chunk piper produces (at
	// rate Hz) as it streams to the player — the AEC reference signal.
	Tap func(pcm []int16, rate int)
}

// PiperBinary resolves the piper executable: PATH first, then the copy
// `wingtip voice init` downloads into the voice cache.
func PiperBinary() string {
	if _, err := exec.LookPath("piper"); err == nil {
		return "piper"
	}
	cached := filepath.Join(voiceDir(), "piper", "piper")
	if _, err := os.Stat(cached); err == nil {
		return cached
	}
	return ""
}

// NewPiperTTS uses the standard install locations.
func NewPiperTTS() *PiperTTS {
	return &PiperTTS{
		Binary: PiperBinary(),
		Model:  voiceDir() + "/piper/en_US-amy-medium.onnx",
	}
}

// ModelSampleRate reads audio.sample_rate from the voice's .onnx.json
// (the same file piper loads); the well-known 22050 is the fallback when
// the file is missing or unreadable.
func ModelSampleRate(model string) int {
	b, err := os.ReadFile(model + ".json")
	if err == nil {
		var cfg struct {
			Audio struct {
				SampleRate int `json:"sample_rate"`
			} `json:"audio"`
		}
		if json.Unmarshal(b, &cfg) == nil && cfg.Audio.SampleRate > 0 {
			return cfg.Audio.SampleRate
		}
	}
	return 22050
}

// Speak synthesizes and plays; blocks for the audio duration. piper
// reads text lines from stdin and streams raw PCM16 to stdout.
func (p *PiperTTS) Speak(ctx context.Context, text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	player := p.Player
	if player == "" {
		player = DetectPlayer()
	}
	player = strings.ReplaceAll(player, "{rate}", strconv.Itoa(ModelSampleRate(p.Model)))

	args := []string{"--model", p.Model, "--output-raw"}
	if p.Config != "" {
		args = append(args, "--config", p.Config)
	}
	args = append(args, "--length-scale", "1.0")

	cmd := exec.CommandContext(ctx, p.Binary, args...)
	cmd.Stdin = strings.NewReader(text + "\n")
	wavOut, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("piper: %w", err)
	}
	rate := ModelSampleRate(p.Model)
	tap := p.Tap

	// stream the raw samples through the tap (echo reference) into the
	// player
	play := exec.CommandContext(ctx, "sh", "-c", player)
	playIn, err := play.StdinPipe()
	if err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	if err := play.Start(); err != nil {
		_ = cmd.Process.Kill()
		return fmt.Errorf("player: %w", err)
	}
	go func() {
		buf := make([]byte, 8192)
		for {
			n, rerr := wavOut.Read(buf)
			if n > 0 {
				if tap != nil {
					tap(pcmFromBytes(buf[:n]), rate)
				}
				if _, werr := playIn.Write(buf[:n]); werr != nil {
					break
				}
			}
			if rerr != nil {
				break
			}
		}
		_ = playIn.Close()
	}()
	errP := play.Wait()
	errC := cmd.Wait()
	if errC != nil {
		return errC
	}
	return errP
}

// playerTemplates are raw-PCM16 playback command lines in preference
// order; {rate} is replaced with the stream's sample rate. Each one
// reads s16le mono samples from stdin.
var playerTemplates = []string{
	"pw-play --rate {rate} --format s16 --channels 1 -",
	"paplay --raw --format=s16le --rate={rate} --channels=1",
	"aplay -q -r {rate} -f S16_LE -c 1 -",
	"ffplay -nodisp -autoexit -loglevel quiet -f s16le -ar {rate} -ac 1 -",
}

// DetectPlayer finds an available raw playback command template.
func DetectPlayer() string {
	for _, c := range playerTemplates {
		if _, err := exec.LookPath(strings.Fields(c)[0]); err == nil {
			return c
		}
	}
	return "cat > /dev/null"
}

// recorderTemplates are mic capture command lines producing raw PCM16
// mono 16k on stdout, in preference order.
var recorderTemplates = []string{
	"pw-record --rate 16000 --format s16 --channels 1 -",
	"parec --format=s16le --rate=16000 --channels=1",
	"arecord -q -r 16000 -f S16_LE -c 1 -",
}

// DetectRecorder finds an available mic capture command line.
func DetectRecorder() string {
	for _, c := range recorderTemplates {
		if _, err := exec.LookPath(strings.Fields(c)[0]); err == nil {
			return c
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
//  1. VAD soft-pause — after HoldFrames consecutive voiced frames,
//     OnSpeechStart fires and the caller Holds the agent: no further
//     actions run, but the model stream is not cancelled, so a false
//     alarm costs nothing;
//  2. STT confirms real human speech once the utterance closes —
//     OnConfirmed fires and the caller Interrupts (aborting streams
//     and timers) — or OnRejected fires and the hold is released: the
//     held turn simply proceeds.
//
// Every already-executed action is already in the agent transcript, so
// nothing double-submits.
type BargeIn struct {
	STT STTEngine
	VAD *VAD

	// OnConfirmed fires with the confirmed transcript (stage 2 hit).
	OnConfirmed func(text string)
	// OnRejected fires when the utterance closes without real speech:
	// either too short for the STT or transcribed to nothing.
	OnRejected func()
	// OnSpeechStart fires at stage 1, once per utterance.
	OnSpeechStart func()

	// HoldFrames is the voiced-frame run that triggers stage 1.
	HoldFrames int
	// MinSpeechFrames transcribes an utterance once it has at least
	// this many voiced frames; MaxUtteranceFrames closes it even mid
	// speech so a rambling user cannot grow the buffer forever.
	MinSpeechFrames    int
	MaxUtteranceFrames int

	mu      sync.Mutex
	buffer  []int16
	voicedN int
	heldN   int
	inUtter bool
}

// NewBargeIn wires the detector.
func NewBargeIn(stt STTEngine, onConfirmed func(string)) *BargeIn {
	return &BargeIn{
		STT:                stt,
		VAD:                NewVAD(),
		OnConfirmed:        onConfirmed,
		HoldFrames:         3,   // ~90 ms of speech → hold
		MinSpeechFrames:    8,   // ~240ms of speech → worth transcribing
		MaxUtteranceFrames: 100, // ~3s per utterance
	}
}

// Feed processes one mic frame AFTER echo cancellation. Returns true
// when the VAD stage considers speech in progress.
func (b *BargeIn) Feed(ctx context.Context, frame []int16) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	voiced := b.VAD.Frame(frame)
	if voiced {
		b.voicedN++
		b.heldN++
		if !b.inUtter {
			b.inUtter = true
			b.buffer = nil
		}
		b.buffer = append(b.buffer, frame...)
		if b.heldN == b.HoldFrames && b.OnSpeechStart != nil {
			b.OnSpeechStart()
		}
		if b.voicedN >= b.MaxUtteranceFrames {
			// spoken for the whole window: confirm what is buffered
			// without waiting for the pause
			b.confirm(ctx)
			b.reset()
		}
		return true
	}
	b.heldN = 0
	if b.inUtter {
		if b.voicedN >= b.MinSpeechFrames {
			b.confirm(ctx)
		} else if b.OnRejected != nil {
			// too short to transcribe after a stage-1 hold
			b.OnRejected()
		}
		b.reset()
	}
	return false
}

func (b *BargeIn) reset() {
	b.inUtter = false
	b.voicedN = 0
	b.heldN = 0
	b.buffer = nil
}

func (b *BargeIn) confirm(ctx context.Context) {
	buf := b.buffer
	go func() {
		text, err := b.STT.Transcribe(ctx, buf)
		text = strings.TrimSpace(text)
		if err != nil || text == "" {
			if b.OnRejected != nil {
				b.OnRejected()
			}
			return
		}
		if b.OnConfirmed != nil {
			b.OnConfirmed(text)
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
	b.reset()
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
