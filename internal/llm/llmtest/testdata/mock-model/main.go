// Command mock-model is a standalone grammar-faithful model server for
// the full-stack e2e runs: it wraps the llmtest mock (canary + grammar
// probes + scripted turns) so the REAL wingtip binary can run its
// entire production flow — GBNF verification included — against it.
//
// WINGTIP_MOCK_PORT selects the listen port; the harness discovers the
// endpoint as http://127.0.0.1:PORT/v1.
package main

import (
	"fmt"
	"os"
	"strconv"

	"github.com/exec-architect0/wingtip/build/grammar"
	"github.com/exec-architect0/wingtip/internal/llm/llmtest"
)

func main() {
	port := 8081
	if v := os.Getenv("WINGTIP_MOCK_PORT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			port = n
		}
	}
	// the full-stack task: click, type, finish — Strict forces every
	// scripted reply through the protocol parser first, exactly like a
	// real grammar-constrained server
	mock, err := llmtest.NewOn(fmt.Sprintf("127.0.0.1:%d", port),
		llmtest.Script{Text: "\"full stack: clicking\" /C 250 250\n"},
		llmtest.Script{Text: "\"full stack: typing\" /T \"hello e2e\"\n"},
		llmtest.Script{Text: "\"full stack done\" /D\n"},
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	mock.Strict = true
	_ = grammar.G()
	fmt.Printf("MOCK_URL=%s\n", mock.URL())
	select {} // serve until the harness kills it
}
