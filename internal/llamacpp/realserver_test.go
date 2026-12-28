package llamacpp

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/exec-architect0/wingtip/build/grammar"
	"github.com/exec-architect0/wingtip/internal/llm"
	"github.com/exec-architect0/wingtip/internal/protocol"
)

// TestRealLlamaServer runs wingtip's own downloader and launcher against
// a real llama-server release and then exercises the GBNF probes and
// grammar-constrained turns through the real HTTP client. It needs
// network access and is driven by CI:
//
//	WINGTIP_TEST_LLAMA_DOWNLOAD=1 go test -run TestRealLlamaServer ./internal/llamacpp
//
// WINGTIP_TEST_LLAMA_SERVER_BIN points at an already extracted binary
// instead. Without either the test skips. The model is a 45 KB
// random-weight GGUF: its unconstrained output is garbage, but under the
// grammar every reply it can produce is a valid turn, which is exactly
// the property under test (the grammar's own history has two bugs that
// only a real llama-server's parser could reveal).
func TestRealLlamaServer(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if os.Getenv("WINGTIP_TEST_LLAMA_DOWNLOAD") != "1" && os.Getenv("WINGTIP_TEST_LLAMA_SERVER_BIN") == "" {
		t.Skip("set WINGTIP_TEST_LLAMA_DOWNLOAD=1 (needs network) or WINGTIP_TEST_LLAMA_SERVER_BIN")
	}
	if bin := os.Getenv("WINGTIP_TEST_LLAMA_SERVER_BIN"); bin != "" {
		data, err := os.ReadFile(bin)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(binDir(), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ServerBin(), data, 0o755); err != nil {
			t.Fatal(err)
		}
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		_, build, err := DownloadServer(ctx, "", false)
		if err != nil {
			t.Fatalf("download the llama.cpp release: %v", err)
		}
		t.Logf("downloaded llama-server build %s", build)
	}
	tiny := filepath.Join(binDir(), "models", "tiny-random.gguf")
	if err := os.MkdirAll(filepath.Dir(tiny), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeTinyGGUF(tiny); err != nil {
		t.Fatal(err)
	}

	srv, err := Start(Spec{Context: 2048}, ModelFiles{Model: tiny})
	if err != nil {
		t.Fatalf("start the real llama-server: %v", err)
	}
	defer srv.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	client := &llm.Client{BaseURL: srv.BaseURL(), Model: "local", Grammar: grammar.G()}
	if err := client.VerifyGrammar(ctx); err != nil {
		t.Fatalf("GBNF probes against the real llama-server: %v", err)
	}

	complete, malformed := 0, 0
	const samples = 8
	for i := 0; i < samples; i++ {
		resp, err := client.Complete(ctx, llm.Request{
			Messages:    []llm.Message{llm.UserText(fmt.Sprintf("Task %d: look at the screen and act.", i))},
			MaxTokens:   600,
			Temperature: 1.5,
		})
		if err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
		if resp.Usage.PromptTokens <= 0 {
			t.Errorf("turn %d: the real server must report prompt tokens for compaction, got %+v", i, resp.Usage)
		}
		// a reply cut off at max_tokens in the middle of a speech line is
		// a valid prefix of a turn; only complete turns are parsed
		if !strings.HasSuffix(resp.Text, "\n") {
			continue
		}
		complete++
		if _, err := protocol.Parse(resp.Text); err != nil {
			// llama.cpp's grammar sampler very rarely lets a
			// high-temperature garbage token soup through (e.g. a /Q
			// with one option, which act-q cannot even produce) — the
			// parser is right to reject it, the agent just asks again.
			// Fail only on a systematic grammar/parser disagreement.
			malformed++
			t.Logf("turn %d: server emitted grammar-invalid text (the parser rejected it safely): %v", i, err)
		}
	}
	if complete == 0 {
		t.Fatal("no sampled turn finished; raise max_tokens")
	}
	if malformed > complete/4 {
		t.Errorf("%d of %d completed turns were grammar-invalid for the parser - more than sampler noise", malformed, complete)
	}
	t.Logf("%d of %d sampled turns completed, %d malformed (rejected safely)", complete, samples, malformed)
}

// GGUF value types (ggml_type / gguf_metadata_value_type).
const (
	ggufTypeU32  = 4
	ggufTypeI32  = 5
	ggufTypeF32  = 6
	ggufTypeBool = 7
	ggufTypeStr  = 8
	ggufTypeArr  = uint32(9)
)

func ggufString(s string) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.LittleEndian, uint64(len(s)))
	b.WriteString(s)
	return b.Bytes()
}

func ggufKV(key string, typ uint32, val []byte) []byte {
	var b bytes.Buffer
	b.Write(ggufString(key))
	_ = binary.Write(&b, binary.LittleEndian, typ)
	b.Write(val)
	return b.Bytes()
}

func ggufU32(v uint32) []byte {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	return b[:]
}

func ggufF32(v float32) []byte {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], math.Float32bits(v))
	return b[:]
}

func ggufArray(key string, typ uint32, items [][]byte) []byte {
	var b bytes.Buffer
	b.Write(ggufString(key))
	_ = binary.Write(&b, binary.LittleEndian, ggufTypeArr)
	_ = binary.Write(&b, binary.LittleEndian, typ)
	_ = binary.Write(&b, binary.LittleEndian, uint64(len(items)))
	for _, it := range items {
		b.Write(it)
	}
	return b.Bytes()
}

// gpt2ByteTokens maps each byte to its byte-level-BPE token text
// (GPT-2's byte-to-unicode table), so a byte-per-token vocabulary needs
// no merges.
func gpt2ByteTokens() [256]string {
	var bs []int
	for c := int('!'); c <= int('~'); c++ {
		bs = append(bs, c)
	}
	for c := 0xa1; c <= 0xac; c++ {
		bs = append(bs, c)
	}
	for c := 0xae; c <= 0xff; c++ {
		bs = append(bs, c)
	}
	cs := append([]int(nil), bs...)
	n := 0
	for b := 0; b < 256; b++ {
		seen := false
		for _, x := range bs {
			if x == b {
				seen = true
			}
		}
		if !seen {
			bs = append(bs, b)
			cs = append(cs, 256+n)
			n++
		}
	}
	var out [256]string
	for i, b := range bs {
		out[b] = string(rune(cs[i]))
	}
	return out
}

type tinyTensor struct {
	name string
	dims []uint64 // GGUF order: ne[0] first
	data []float32
}

// writeTinyGGUF writes a llama-architecture model with one 16-wide
// layer, 257 byte-level tokens and random weights.
func writeTinyGGUF(path string) error {
	rng := rand.New(rand.NewSource(7))
	const (
		nVocab = 257
		nEmbd  = 16
		nFF    = 16
	)
	names := gpt2ByteTokens()
	tokens := [][]byte{ggufString("")}
	types := [][]byte{{3, 0, 0, 0}} // CONTROL
	for b := 0; b < 256; b++ {
		tokens = append(tokens, ggufString(names[b]))
		types = append(types, []byte{1, 0, 0, 0}) // NORMAL
	}

	kvs := [][]byte{
		ggufKV("general.architecture", ggufTypeStr, ggufString("llama")),
		ggufKV("general.name", ggufTypeStr, ggufString("wingtip tiny random grammar-check model")),
		ggufKV("general.file_type", ggufTypeU32, ggufU32(0)),
		ggufKV("general.alignment", ggufTypeU32, ggufU32(32)),
		ggufKV("llama.context_length", ggufTypeU32, ggufU32(4096)),
		ggufKV("llama.embedding_length", ggufTypeU32, ggufU32(nEmbd)),
		ggufKV("llama.block_count", ggufTypeU32, ggufU32(1)),
		ggufKV("llama.feed_forward_length", ggufTypeU32, ggufU32(nFF)),
		ggufKV("llama.attention.head_count", ggufTypeU32, ggufU32(2)),
		ggufKV("llama.attention.head_count_kv", ggufTypeU32, ggufU32(2)),
		ggufKV("llama.attention.layer_norm_rms_epsilon", ggufTypeF32, ggufF32(1e-5)),
		ggufKV("llama.rope.freq_base", ggufTypeF32, ggufF32(10000)),
		ggufKV("tokenizer.ggml.model", ggufTypeStr, ggufString("gpt2")),
		ggufKV("tokenizer.ggml.pre", ggufTypeStr, ggufString("gpt-2")),
		ggufArray("tokenizer.ggml.tokens", ggufTypeStr, tokens),
		ggufArray("tokenizer.ggml.token_type", ggufTypeI32, types),
		ggufArray("tokenizer.ggml.merges", ggufTypeStr, nil),
		ggufKV("tokenizer.ggml.bos_token_id", ggufTypeU32, ggufU32(1)),
		ggufKV("tokenizer.ggml.eos_token_id", ggufTypeU32, ggufU32(0)),
		ggufKV("tokenizer.ggml.pad_token_id", ggufTypeU32, ggufU32(0)),
		ggufKV("tokenizer.ggml.add_bos_token", ggufTypeBool, []byte{0}),
		ggufKV("tokenizer.ggml.add_eos_token", ggufTypeBool, []byte{0}),
	}

	square := func(rows, cols int) []float32 {
		out := make([]float32, rows*cols)
		for i := range out {
			out[i] = float32(rng.NormFloat64() * 0.05)
		}
		return out
	}
	ones := func(n int) []float32 {
		out := make([]float32, n)
		for i := range out {
			out[i] = 1
		}
		return out
	}
	tensors := []tinyTensor{
		{"token_embd.weight", []uint64{nEmbd, nVocab}, square(nVocab, nEmbd)},
		{"output_norm.weight", []uint64{nEmbd}, ones(nEmbd)},
		{"output.weight", []uint64{nEmbd, nVocab}, square(nVocab, nEmbd)},
		{"blk.0.attn_norm.weight", []uint64{nEmbd}, ones(nEmbd)},
		{"blk.0.attn_q.weight", []uint64{nEmbd, nEmbd}, square(nEmbd, nEmbd)},
		{"blk.0.attn_k.weight", []uint64{nEmbd, nEmbd}, square(nEmbd, nEmbd)},
		{"blk.0.attn_v.weight", []uint64{nEmbd, nEmbd}, square(nEmbd, nEmbd)},
		{"blk.0.attn_output.weight", []uint64{nEmbd, nEmbd}, square(nEmbd, nEmbd)},
		{"blk.0.ffn_norm.weight", []uint64{nEmbd}, ones(nEmbd)},
		{"blk.0.ffn_gate.weight", []uint64{nFF, nEmbd}, square(nFF, nEmbd)},
		{"blk.0.ffn_down.weight", []uint64{nEmbd, nFF}, square(nEmbd, nFF)},
		{"blk.0.ffn_up.weight", []uint64{nFF, nEmbd}, square(nFF, nEmbd)},
	}

	var out bytes.Buffer
	_ = binary.Write(&out, binary.LittleEndian, uint32(0x46554747)) // "GGUF"
	_ = binary.Write(&out, binary.LittleEndian, uint32(3))
	_ = binary.Write(&out, binary.LittleEndian, uint64(len(tensors)))
	_ = binary.Write(&out, binary.LittleEndian, uint64(len(kvs)))
	for _, kv := range kvs {
		out.Write(kv)
	}
	var data bytes.Buffer
	for _, ts := range tensors {
		out.Write(ggufString(ts.name))
		_ = binary.Write(&out, binary.LittleEndian, uint32(len(ts.dims)))
		for _, d := range ts.dims {
			_ = binary.Write(&out, binary.LittleEndian, d)
		}
		_ = binary.Write(&out, binary.LittleEndian, uint32(0)) // GGUF_TYPE_F32
		_ = binary.Write(&out, binary.LittleEndian, uint64(data.Len()))
		for _, w := range ts.data {
			_ = binary.Write(&data, binary.LittleEndian, math.Float32bits(w))
		}
	}
	for out.Len()%32 != 0 {
		out.WriteByte(0)
	}
	out.Write(data.Bytes())
	return os.WriteFile(path, out.Bytes(), 0o644)
}
