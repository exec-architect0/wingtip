// Command mock-model is a standalone grammar-faithful model server for
// the full-stack e2e runs: it wraps the llmtest mock (canary + grammar
// probes + scripted turns) so the REAL wingtip binary can run its
// entire production flow — GBNF verification included — against it.
//
// WINGTIP_MOCK_PORT selects the listen port; the harness discovers the
// endpoint as http://127.0.0.1:PORT/v1. WINGTIP_MOCK_SCENARIO selects
// the scripted reply list: "fullstack" (default) or "voice" (the voice
// e2e: longer speech lines so the reply's TTS plays through the real
// audio graph). WINGTIP_MOCK_LOG, when set, appends one JSON line per
// request so the harness can assert the SPOKEN transcript actually
// reached the model as the task objective.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/exec-architect0/wingtip/build/grammar"
	"github.com/exec-architect0/wingtip/internal/llm/llmtest"
)

func scripts(scenario string) []llmtest.Script {
	switch scenario {
	case "voice":
		return []llmtest.Script{
			{Text: "\"voice run: looking at the screen and clicking the square now\" /C 250 250\n"},
			{Text: "\"voice run: typing the requested text\" /I \"hello e2e\"\n"},
			{Text: "\"voice run complete: every step of your task is finished\" /D\n"},
		}
	case "compact":
		// the auto-compaction run: turn 1 pushes the estimate past 80%
		// of the small configured window, so the agent fires the
		// context-compaction pass between turns — the second script is
		// consumed by THAT free-text request (no grammar; a valid
		// four-label summary), and the task then continues on the
		// compacted transcript to completion.
		return []llmtest.Script{
			{Text: "\"compact run: clicking\" /C 250 250\n"},
			{Text: "GOAL: click the square, then type hello e2e, then finish\nDONE: /C 250 250 executed\nSTATE: the desktop is visible\nOPEN: type the text, then end with /D\n"},
			{Text: "\"compact run: continuing after the context summary\" /I \"hello e2e\"\n"},
			{Text: "\"compact run complete\" /D\n"},
		}
	case "question":
		// the pure question-answer flow: one speech-only reply, which
		// IS the final answer — the turn that used to reach the user
		// only as a transient tooltip (the "I asked if it can see my
		// screen and it was silent" report)
		return []llmtest.Script{
			{Text: "\"yes — I can see your screen and the colored test pattern\"\n"},
		}
	default: // fullstack
		return []llmtest.Script{
			{Text: "\"full stack: clicking\" /C 250 250\n"},
			{Text: "\"full stack: typing\" /I \"hello e2e\"\n"},
			{Text: "\"full stack done\" /D\n"},
		}
	}
}

func main() {
	port := 8081
	if v := os.Getenv("WINGTIP_MOCK_PORT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			port = n
		}
	}
	// Strict forces every scripted reply through the protocol parser
	// first, exactly like a real grammar-constrained server
	mock, err := llmtest.NewOn(fmt.Sprintf("127.0.0.1:%d", port),
		scripts(os.Getenv("WINGTIP_MOCK_SCENARIO"))...)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	mock.Strict = true
	_ = grammar.G()
	fmt.Printf("MOCK_URL=%s\n", mock.URL())
	if logPath := os.Getenv("WINGTIP_MOCK_LOG"); logPath != "" {
		dumpRequests(mock, logPath)
	}
	select {} // serve until the harness kills it
}

// dumpRequests writes one JSON line per completed model request:
// every message role + text (images only counted), so the harness can
// assert exactly what the real binary sent — including the voice
// transcript that must arrive as "TASK OBJECTIVE: ...".
func dumpRequests(mock *llmtest.Server, logPath string) {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return
	}
	seen := 0
	go func() {
		for {
			reqs := mock.Requests()
			for ; seen < len(reqs); seen++ {
				line, _ := json.Marshal(reqs[seen].Messages)
				f.Write(append(line, '\n'))
			}
			f.Sync()
			// poll: a test helper, and it must never spin hot
			time.Sleep(200 * time.Millisecond)
		}
	}()
}
