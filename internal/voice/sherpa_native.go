package voice

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// The persistent in-process STT recognizer, via dlopen of the
// sherpa-onnx C API. The CLI path spawns a fresh process per
// utterance and reloads the whole 600M-parameter model from disk
// every time — ~10 s of latency per spoken line. Here the model loads
// ONCE when voice starts and every utterance decodes in-process.
//
// Safety: the recognizer config is a big C struct, and its field
// offsets are only valid for the sherpa-onnx 1.13 ABI they were
// computed from (sizeof 608; offsets generated against the v1.13.8
// header with a C offsetof program). SherpaOnnxGetVersionStr is
// checked before the fast path is used — anything that is not 1.13.x
// falls back to the CLI, which always works.
//
// The .so is looked up beside the voice models (the wingtip layout:
// <cache>/wingtip/voice/sherpa-lib/libsherpa-onnx-c-api.so), via
// WINGTIP_SHERPA_LIB, or on the loader's default path.

// sherpa-onnx 1.13 ABI offsets, SherpaOnnxOfflineRecognizerConfig.
const (
	sherpaCfgSize      = 608 // sizeof(config)
	sherpaOffSampleHz  = 0   // feat_config.sample_rate
	sherpaOffFeatDim   = 4   // feat_config.feature_dim
	sherpaOffEncoder   = 8   // model_config.transducer.encoder
	sherpaOffDecoder   = 16  // model_config.transducer.decoder
	sherpaOffJoiner    = 24  // model_config.transducer.joiner
	sherpaOffTokens    = 104 // model_config.tokens
	sherpaOffThreads   = 112 // model_config.num_threads
	sherpaOffDebug     = 116 // model_config.debug
	sherpaOffProvider  = 120 // model_config.provider
	sherpaOffModelType = 128 // model_config.model_type
	sherpaOffDecoding  = 528 // decoding_method
)

// sherpaNative is one loaded library + one persistent recognizer.
type sherpaNative struct {
	fCreate, fDestroyRec,
	fNewStream, fDelStream,
	fAccept, fDecode,
	fGetResult, fDelResult,
	strlenFn, memcpyFn uintptr
	rec uintptr
	ver string // the ABI the offsets below are pinned to
	mu  sync.Mutex
}

var (
	sherpaOnce  sync.Once
	sherpaCache *sherpaNative
	sherpaErr   error
)

// sherpaLibCandidates lists the .so paths to try, best first.
func sherpaLibCandidates() []string {
	var out []string
	if p := os.Getenv("WINGTIP_SHERPA_LIB"); p != "" {
		out = append(out, p)
	}
	out = append(out,
		filepath.Join(voiceDir(), "sherpa-lib", "libsherpa-onnx-c-api.so"),
		filepath.Join(voiceDir(), "libsherpa-onnx-c-api.so"))
	out = append(out, "libsherpa-onnx-c-api.so") // loader default
	return out
}

// getSherpaNative lazily loads the library and builds the recognizer
// once. A nil result (with the error) means the CLI fallback runs.
func getSherpaNative(stt *SherpaSTT) (*sherpaNative, error) {
	sherpaOnce.Do(func() {
		sherpaCache, sherpaErr = loadSherpaNative(stt)
	})
	return sherpaCache, sherpaErr
}

func loadSherpaNative(stt *SherpaSTT) (*sherpaNative, error) {
	var lib uintptr
	var lastErr error
	for _, cand := range sherpaLibCandidates() {
		if cand == "libsherpa-onnx-c-api.so" {
			l, err := purego.Dlopen(cand, purego.RTLD_NOW)
			if err == nil {
				lib = l
				break
			}
			lastErr = err
			continue
		}
		if _, err := os.Stat(cand); err != nil {
			lastErr = fmt.Errorf("not found: %s", cand)
			continue
		}
		l, err := purego.Dlopen(cand, purego.RTLD_NOW)
		if err == nil {
			lib = l
			break
		}
		lastErr = err
	}
	if lib == 0 {
		return nil, fmt.Errorf("libsherpa-onnx-c-api not loadable: %v", lastErr)
	}
	sym := func(name string) (uintptr, error) {
		f, err := purego.Dlsym(lib, name)
		if err != nil {
			return 0, err
		}
		return f, nil
	}
	// libc is how C memory gets copied out without ever turning a
	// uintptr into an unsafe.Pointer (the conversion go vet's unsafeptr
	// check exists for). Both symbols are REQUIRED here — see cStr.
	libc, err := purego.Dlopen("libc.so.6", purego.RTLD_NOW)
	if err != nil {
		return nil, err
	}
	strlenFn, err := purego.Dlsym(libc, "strlen")
	if err != nil {
		return nil, fmt.Errorf("libc strlen: %w", err)
	}
	memcpyFn, err := purego.Dlsym(libc, "memcpy")
	if err != nil {
		return nil, fmt.Errorf("libc memcpy: %w", err)
	}

	// the ABI pin: the config offsets below are only valid for 1.13.x
	getVer, err := sym("SherpaOnnxGetVersionStr")
	if err != nil {
		return nil, fmt.Errorf("symbol: %w", err)
	}
	ver := cStr(callC(getVer), strlenFn, memcpyFn)
	if !strings.HasPrefix(ver, "1.13.") {
		return nil, fmt.Errorf("unsupported sherpa-onnx ABI %q (need 1.13.x; using the CLI fallback)", ver)
	}

	s := &sherpaNative{ver: ver}
	var errStr error
	for name, dst := range map[string]*uintptr{
		"SherpaOnnxCreateOfflineRecognizer":        &s.fCreate,
		"SherpaOnnxDestroyOfflineRecognizer":       &s.fDestroyRec,
		"SherpaOnnxCreateOfflineStream":            &s.fNewStream,
		"SherpaOnnxDestroyOfflineStream":           &s.fDelStream,
		"SherpaOnnxAcceptWaveformOffline":          &s.fAccept,
		"SherpaOnnxDecodeOfflineStream":            &s.fDecode,
		"SherpaOnnxGetOfflineStreamResult":         &s.fGetResult,
		"SherpaOnnxDestroyOfflineRecognizerResult": &s.fDelResult,
	} {
		if *dst, errStr = sym(name); errStr != nil {
			return nil, fmt.Errorf("symbol %s: %w", name, errStr)
		}
	}

	// the zero-initialized config, poked at the pinned 1.13 offsets.
	// create copies every string it needs, so the pins only have to
	// cover the Create call.
	cfg := make([]byte, sherpaCfgSize)
	cstrings := [][]byte{
		append([]byte(filepath.Join(stt.ModelDir, "encoder.int8.onnx")), 0),
		append([]byte(filepath.Join(stt.ModelDir, "decoder.int8.onnx")), 0),
		append([]byte(filepath.Join(stt.ModelDir, "joiner.int8.onnx")), 0),
		append([]byte(filepath.Join(stt.ModelDir, stt.Tokens)), 0),
		[]byte("cpu\x00"),
		[]byte("nemo_transducer\x00"),
		[]byte("greedy_search\x00"),
	}
	var p runtime.Pinner
	defer p.Unpin()
	pin := func(b []byte) uintptr {
		p.Pin(&b[0])
		return uintptr(unsafe.Pointer(&b[0]))
	}
	putPtr(cfg, sherpaOffEncoder, pin(cstrings[0]))
	putPtr(cfg, sherpaOffDecoder, pin(cstrings[1]))
	putPtr(cfg, sherpaOffJoiner, pin(cstrings[2]))
	putPtr(cfg, sherpaOffTokens, pin(cstrings[3]))
	putPtr(cfg, sherpaOffProvider, pin(cstrings[4]))
	putPtr(cfg, sherpaOffModelType, pin(cstrings[5]))
	putPtr(cfg, sherpaOffDecoding, pin(cstrings[6]))
	binary.LittleEndian.PutUint32(cfg[sherpaOffSampleHz:], uint32(SampleRate))
	binary.LittleEndian.PutUint32(cfg[sherpaOffFeatDim:], 80)
	binary.LittleEndian.PutUint32(cfg[sherpaOffThreads:], 2)

	p.Pin(&cfg[0])
	rec := callC(s.fCreate, uintptr(unsafe.Pointer(&cfg[0])))
	if rec == 0 {
		return nil, fmt.Errorf("sherpa-onnx: recognizer create failed (model files present under %s?)", stt.ModelDir)
	}
	s.strlenFn, s.memcpyFn = strlenFn, memcpyFn
	s.rec = rec
	return s, nil
}

// Transcribe decodes one utterance through the persistent recognizer.
func (s *sherpaNative) Transcribe(pcm []int16) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec == 0 {
		return "", fmt.Errorf("sherpa: recognizer not loaded")
	}
	// the C API takes FLOAT samples in [-1, 1]
	fl := make([]float32, len(pcm))
	for i, v := range pcm {
		fl[i] = float32(v) / 32768
	}
	stream := callC(s.fNewStream, s.rec)
	if stream == 0 {
		return "", fmt.Errorf("sherpa: stream create failed")
	}
	defer callC(s.fDelStream, stream)
	if len(fl) > 0 {
		var p runtime.Pinner
		p.Pin(&fl[0])
		callC(s.fAccept, stream, uintptr(uint32(SampleRate)),
			uintptr(unsafe.Pointer(&fl[0])), uintptr(uint32(len(fl))))
		p.Unpin()
	}
	callC(s.fDecode, s.rec, stream)
	res := callC(s.fGetResult, stream)
	if res == 0 {
		return "", fmt.Errorf("sherpa: no result")
	}
	defer callC(s.fDelResult, res)
	// result.text is the struct's first pointer; valid until DelResult
	return cStr(loadPtr(res, 0, s.memcpyFn), s.strlenFn, s.memcpyFn), nil
}

// Close destroys the recognizer (best effort, process exit).
func (s *sherpaNative) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec != 0 {
		callC(s.fDestroyRec, s.rec)
		s.rec = 0
	}
}

// ---- uintptr helpers ------------------------------------------------

func callC(fn uintptr, args ...uintptr) uintptr {
	r, _, _ := purego.SyscallN(fn, args...)
	return r
}

func putPtr(b []byte, off int, p uintptr) {
	binary.LittleEndian.PutUint64(b[off:], uint64(p))
}

// loadPtr reads one pointer-sized word out of C memory, through libc:
// no uintptr is ever converted back to an unsafe.Pointer (the exact
// conversion go vet's unsafeptr check exists to stop).
func loadPtr(p, off, memcpyFn uintptr) uintptr {
	var v uintptr
	var pin runtime.Pinner
	pin.Pin(&v)
	defer pin.Unpin()
	callC(memcpyFn, uintptr(unsafe.Pointer(&v)), p+off, unsafe.Sizeof(v))
	return v
}

// cStr copies a NUL-terminated C string into a Go string through libc.
// strlen and memcpy are REQUIRED — resolved at library load, where
// their absence is a load error. The first version of this helper took
// them OPTIONAL and returned a zeroed buffer when neither was handed
// in: the ABI gate then read a phantom "\x00\x00\x00\x00\x00\x00"
// version (exactly len("1.13.8") NULs) and silently refused a perfectly
// good library — caught by the very test that pins this path.
func cStr(c, strlenFn, memcpyFn uintptr) string {
	if c == 0 {
		return ""
	}
	n := callC(strlenFn, c)
	if n == 0 {
		return ""
	}
	if n > 1<<20 { // a garbage pointer must not be copied to the horizon
		n = 1 << 20
	}
	buf := make([]byte, n)
	var p runtime.Pinner
	p.Pin(&buf[0])
	defer p.Unpin()
	callC(memcpyFn, uintptr(unsafe.Pointer(&buf[0])), c, n)
	return string(buf)
}
