package llamacpp

// The 45 KB random-weight GGUF used by the real-server tests and the
// real-model e2e harness: one 16-wide llama-architecture layer over a
// 257-token byte-level vocabulary. Unconstrained output is garbage —
// but under wingtip's GBNF grammar every reply it CAN produce is a
// valid turn, which is exactly the property the tests need: a real
// llama-server, real streaming, real grammar enforcement, real
// client-side parsing, with zero model-download weight.

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/rand"
	"os"
	"path/filepath"
)

// WriteTinyGGUF writes the random-weight grammar-check model to path.
// The real-model e2e harness calls this when no real GGUF is given.
func WriteTinyGGUF(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return writeTinyGGUF(path)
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
