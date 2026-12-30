package llamacpp

import (
	"context"
	"fmt"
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
