// Package voice implements wingtip's voice stack: a pure-Go VAD gate,
// two-stage barge-in (VAD soft-pause → STT confirms real human speech →
// abort streams and timers), in-app frequency-domain
// acoustic echo cancellation on the mic + TTS reference streams
// (no virtual audio devices), and
// pluggable STT/TTS engines (sherpa-onnx Parakeet + piper by default,
// running as subprocesses so the core stays pure Go and static).
package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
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
//
// The threshold tracks the measured NOISE FLOOR (minimum-statistics
// style): a fixed threshold either false-triggered stage-1 barge-in
// after ~90 ms of fan noise on a hot mic (ducking the TTS and spamming
// STT) or missed quiet speakers outright. The floor drops instantly
// toward quieter frames but rises only very slowly toward louder ones
// (0.5 % per frame), so speech can never become "the noise" while a
// genuinely louder room still calibrates within seconds. The threshold
// rides 4x above the floor, clamped to a sane band.
type VAD struct {
	// Energy threshold (0..32767 RMS), recomputed each frame from the
	// tracked noise floor; the constructor's value is only the opening
	// guess.
	Energy float64

	noise float64 // the tracked noise floor

	history     []bool // frame history for hangover
	constFrames int
}

const (
	vadNoiseToSignal = 4.0    // threshold = floor x this
	vadMinEnergy     = 250.0  // never below: DC drift and quantization
	vadMaxEnergy     = 8000.0 // never above: quiet speech still passes
)

// clampVAD keeps the calibrated threshold inside the sane band.
func clampVAD(e float64) float64 {
	if e < vadMinEnergy {
		return vadMinEnergy
	}
	if e > vadMaxEnergy {
		return vadMaxEnergy
	}
	return e
}

// NewVAD builds the detector. The floor starts at a mid-band guess and
// settles onto the real ambient level within a few quiet frames.
func NewVAD() *VAD { return &VAD{Energy: 900, noise: 225} }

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

	// minimum-statistics floor: drop instantly toward quiet, creep up
	// toward loud. Speech (way above the floor) barely moves it; a fan
	// that turns on moves it within seconds; a room that quiets down
	// is adopted on the first frame.
	if rms < v.noise {
		v.noise = rms
	} else {
		v.noise += (rms - v.noise) * 0.005
	}
	v.Energy = clampVAD(v.noise * vadNoiseToSignal)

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

// Transcribe decodes one utterance. The FAST path runs the persistent
// in-process recognizer (libsherpa-onnx-c-api dlopen'd; the model
// loads once per session instead of once per utterance — the CLI path
// reloaded 600M parameters from disk for every spoken line, ~10 s of
// latency). The CLI is the fallback whenever the library is missing,
// an unsupported ABI, or the in-process path errors at load time.
//
// The per-utterance timing goes to the startup log: the field report
// "insane amounts of latency between saying something and it showing
// up" was diagnosed from exactly this number, which before now did
// not exist.
func (s *SherpaSTT) Transcribe(ctx context.Context, pcm []int16) (string, error) {
	if len(pcm) == 0 {
		return "", nil
	}
	start := time.Now()
	if nat, err := getSherpaNative(s); err == nil {
		text, terr := nat.Transcribe(pcm)
		sttLog("stt: %d ms (in-process)", time.Since(start).Milliseconds())
		return text, terr
	}
	text, err := s.transcribeCLI(ctx, pcm)
	sttLog("stt: %d ms (CLI fallback — run `wingtip voice init` for the in-process engine)", time.Since(start).Milliseconds())
	return text, err
}

// Warm loads the in-process recognizer NOW instead of on the first
// utterance. Without this the very FIRST spoken line paid the whole
// model load (dlopen + recognizer init, seconds to tens of seconds on
// a laptop) — the exact "insane latency the first time i say
// something" report. The returned engine string names what is live.
func (s *SherpaSTT) Warm() (string, error) {
	nat, err := getSherpaNative(s)
	if err != nil {
		return "", err
	}
	return "in-process (sherpa-onnx " + nat.ver + ")", nil
}

// sttLog writes one startup-log line; nil logger (tests) drops it.
var sttLog = func(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "wingtip: "+format+"\n", args...)
}

// transcribeCLI writes the WAV and invokes the CLI. The wav file is a
// positional argument; the parakeet model is a NeMo transducer, so the
// encoder/decoder/joiner trio plus --model-type=nemo_transducer are
// required (see the sherpa-onnx offline CLI usage).
func (s *SherpaSTT) transcribeCLI(ctx context.Context, pcm []int16) (string, error) {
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
	cmd := exec.CommandContext(ctx, s.cliBinary(), args...)
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("sherpa-onnx: %w: %s", err, errb.String())
	}
	return parseSherpaJSON(out.String())
}

// cliBinary resolves the CLI: the configured name on PATH, or — the
// common install — the binary sitting beside the models
// (<voice>/sherpa-cli-bin/, where fetch-voice-models.sh puts it). A
// fallback that only works after the user edits PATH is no fallback.
func (s *SherpaSTT) cliBinary() string {
	if strings.Contains(s.Binary, string(os.PathSeparator)) {
		return s.Binary
	}
	if p, err := exec.LookPath(s.Binary); err == nil {
		return p
	}
	beside := filepath.Join(voiceDir(), "sherpa-cli-bin", s.Binary)
	if _, err := os.Stat(beside); err == nil {
		return beside
	}
	return s.Binary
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

// sampleRate is this voice's rate: the --config override when one is
// set (ModelSampleRate once ignored it and guessed from the model
// path), else the model's own json.
func (p *PiperTTS) sampleRate() int {
	if p.Config != "" {
		// ModelSampleRate appends ".json" itself
		return ModelSampleRate(strings.TrimSuffix(p.Config, ".json"))
	}
	return ModelSampleRate(p.Model)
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
	player = strings.ReplaceAll(player, "{rate}", strconv.Itoa(p.sampleRate()))

	args := []string{"--model", p.Model, "--output-raw"}
	if p.Config != "" {
		args = append(args, "--config", p.Config)
	}
	args = append(args, "--length-scale", "1.0")

	cmd := exec.CommandContext(ctx, p.Binary, args...)
	cmd.Stdin = strings.NewReader(text + "\n")
	// the downloaded piper binary dlopens its bundled .so libs from its
	// own directory: without that on the loader path it dies instantly
	// and — with stderr once discarded — as total silence
	binDir := filepath.Dir(p.Binary)
	if old, ok := os.LookupEnv("LD_LIBRARY_PATH"); ok && old != "" {
		cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH="+binDir+":"+old)
	} else {
		cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH="+binDir)
	}
	errBuf := &bytes.Buffer{}
	cmd.Stderr = io.MultiWriter(errBuf)
	wavOut, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("piper: %w", err)
	}
	rate := p.sampleRate()
	tap := p.Tap

	// stream the raw samples through the tap (echo reference) into the
	// player
	play := exec.CommandContext(ctx, "sh", "-c", player)
	// The AEC reference is tapped as samples are written here. The
	// kernel default pipe capacity is 64 KiB = ~1.5 s of 22 kHz s16le:
	// on a fast machine piper fills it instantly and the tap then runs
	// ~1.5 s AHEAD of the speaker — past the AEC's lag window, so
	// cancellation silently never engaged. Capping the pipe to 16 KiB
	// (~370 ms) throttles synthesis to near-realtime and keeps the
	// reference inside the window.
	playRd, playWr, err := os.Pipe()
	if err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	_, _ = unix.FcntlInt(playRd.Fd(), unix.F_SETPIPE_SZ, 16384) // best effort
	play.Stdin = playRd
	playIn := io.WriteCloser(playWr)
	if err := play.Start(); err != nil {
		_ = playWr.Close()
		_ = playRd.Close()
		_ = cmd.Process.Kill()
		return fmt.Errorf("player: %w", err)
	}
	// the child holds its own dup of the read end: the parent's copy
	// must not outlive the spawn, or one fd leaks on every spoken line
	_ = playRd.Close()
	go func() {
		// a broken pipe between piper and the player must not
		// silently truncate the utterance: kill both sides so
		// the Waits below surface the failure
		if err := copyPCM(playIn, wavOut, tap, rate); err != nil {
			_ = cmd.Process.Kill()
			_ = play.Process.Kill()
		}
		_ = playIn.Close()
	}()
	errP := play.Wait()
	errC := cmd.Wait()
	if errC != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg == "" {
			return errC
		}
		return fmt.Errorf("piper: %v: %s", errC, msg)
	}
	if errP != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg == "" {
			return errP
		}
		return fmt.Errorf("player: %v: %s", errP, msg)
	}
	return nil
}

// copyPCM streams raw s16le bytes from src to dst and hands every
// sample-aligned chunk to tap (if set). Pipe reads are not guaranteed
// to be even-length, so a lone byte at the end of a read is carried
// into the next one — without the carry, one odd read would misalign
// every later int16 sample of the AEC reference. Returns the first
// write error, if any; a trailing byte at end-of-stream is no sample
// at all and is dropped.
func copyPCM(dst io.Writer, src io.Reader, tap func(pcm []int16, rate int), rate int) error {
	buf := make([]byte, 8192)
	var carry []byte // 0 or 1 byte from the previous read
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			data := buf[:n]
			if len(carry) > 0 {
				data = append(carry, data...)
				carry = nil
			}
			if len(data)&1 == 1 {
				carry = append(carry[:0], data[len(data)-1])
				data = data[:len(data)-1]
			}
			if len(data) > 0 {
				if tap != nil {
					tap(pcmFromBytes(data), rate)
				}
				if _, werr := dst.Write(data); werr != nil {
					return werr
				}
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				return nil // clean end of stream
			}
			return rerr // real read failure: surface it, do not swallow
		}
	}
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

// MicSource streams PCM16 frames from the recorder command. Close is
// idempotent, so the reader loop and a cancellation watchdog can both
// stop it without racing on the subprocess.
type MicSource struct {
	cmd       *exec.Cmd
	stdout    io.Reader
	closeOnce sync.Once
	closeErr  error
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

// Close stops the capture and reaps the subprocess. Safe to call more
// than once, and safe to call concurrently with ReadFrame: the first
// caller wins, the kill closes the pipe, and ReadFrame then returns.
func (m *MicSource) Close() error {
	m.closeOnce.Do(func() {
		if m.cmd.Process != nil {
			_ = m.cmd.Process.Kill()
		}
		m.closeErr = m.cmd.Wait()
	})
	return m.closeErr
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
//  2. STT confirms real human speech once the utterance closes — the
//     pause that closes it is SilenceFrames consecutive unvoiced
//     frames (a hangover, so inter-word gaps do not split a sentence
//     into word-chunks) — OnConfirmed fires and the caller Interrupts
//     (aborting streams and timers) — or OnRejected fires and the hold
//     is released: the held turn simply proceeds.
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
	// SilenceFrames is the unvoiced-frame run that closes the
	// utterance — the hangover. Inter-word gaps routinely dip
	// unvoiced for one or two 30 ms frames; closing there fragmented
	// every sentence into per-word STT confirmations.
	SilenceFrames int
	// MinSpeechFrames transcribes an utterance once it has at least
	// this many voiced frames; MaxUtteranceFrames closes it even mid
	// speech so a rambling user cannot grow the buffer forever.
	MinSpeechFrames    int
	MaxUtteranceFrames int

	mu      sync.Mutex
	buffer  []int16
	voicedN int
	heldN   int
	silentN int
	totalN  int
	started bool
	inUtter bool
}

// NewBargeIn wires the detector.
func NewBargeIn(stt STTEngine, onConfirmed func(string)) *BargeIn {
	return &BargeIn{
		STT:             stt,
		VAD:             NewVAD(),
		OnConfirmed:     onConfirmed,
		HoldFrames:      3,  // ~90 ms of speech → hold
		SilenceFrames:   24, // ~720 ms pause → the utterance ends. 300 ms split every sentence mid-thought (people pause 300–600 ms between words): the agent got a fragment, interrupted its own model turn, got another fragment — the "thrown a short phrase, then interrupted, then another short phrase" report
		MinSpeechFrames: 8,  // ~240ms of speech → worth transcribing
		// ~9s per utterance: with the longer hangover the buffer needs
		// headroom for a genuinely long spoken instruction
		MaxUtteranceFrames: 300,
	}
}

// Feed processes one mic frame AFTER echo cancellation. Returns true
// when the VAD stage considers speech in progress (including the
// hangover window that follows it).
func (b *BargeIn) Feed(ctx context.Context, frame []int16) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	voiced := b.VAD.Frame(frame)
	if voiced {
		b.voicedN++
		b.heldN++
		b.silentN = 0
		if !b.inUtter {
			b.inUtter = true
			b.buffer = nil
			b.totalN = 0
		}
		b.buffer = append(b.buffer, frame...)
		b.totalN++
		if b.heldN == b.HoldFrames && !b.started && b.OnSpeechStart != nil {
			b.started = true // once per utterance, gaps included
			b.OnSpeechStart()
		}
		if b.totalN >= b.MaxUtteranceFrames {
			// spoken for the whole window: confirm what is buffered
			// without waiting for the pause
			b.confirm(ctx)
			b.reset()
		}
		return true
	}
	b.heldN = 0
	if !b.inUtter {
		return false
	}
	// hangover: short pauses are part of the utterance, and only
	// SilenceFrames consecutive unvoiced frames close it
	b.silentN++
	b.buffer = append(b.buffer, frame...)
	b.totalN++
	if b.silentN < b.SilenceFrames && b.totalN < b.MaxUtteranceFrames {
		return true // speech in progress, pause tolerated
	}
	if b.voicedN >= b.MinSpeechFrames {
		b.confirm(ctx)
	} else if b.OnRejected != nil {
		// too short to transcribe after a stage-1 hold
		b.OnRejected()
	}
	b.reset()
	return false
}

func (b *BargeIn) reset() {
	b.inUtter = false
	b.voicedN = 0
	b.heldN = 0
	b.silentN = 0
	b.totalN = 0
	b.started = false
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
	// WAV header for 16-bit mono 16k: byte rate = rate × channels ×
	// 2 = 32000, block align = channels × 2 = 2 (readers that check
	// frame counts reject the old sample-rate-duplicated header)
	dataLen := uint32(len(pcm) * 2)
	hdr := []byte{
		'R', 'I', 'F', 'F', 0, 0, 0, 0, 'W', 'A', 'V', 'E', 'f', 'm', 't', ' ',
		16, 0, 0, 0, 1, 0, 1, 0, 0x80, 0x3e, 0, 0, 0x00, 0x7d, 0, 0,
		2, 0, 16, 0, 'd', 'a', 't', 'a', 0, 0, 0, 0,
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
