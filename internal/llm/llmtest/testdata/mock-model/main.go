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
		// the explicit-vision shape: the first turn is text-only, the
		// model asks to look (/V earns the screenshot), then acts
		return []llmtest.Script{
			{Text: "\"voice run: let me look at the screen\" /V\n"},
			{Text: "\"voice run: clicking the square now\" /C 250 250\n"},
			{Text: "\"voice run: typing the requested text\" /I \"hello e2e\"\n"},
			{Text: "\"voice run complete: every step of your task is finished\" /D\n"},
		}
	case "compact":
		// the auto-compaction run under the explicit-vision policy: the
		// FIRST image-bearing request is turn 2 (the /C that follows /V
		// — /V's own request is text-only). THAT image pushes the
		// estimate past 80% of the small configured window, so the
		// agent fires the TYPE-1 compaction after turn 2 (images at or
		// above the cutoff: one screenshot IS the context on a 1500-
		// token window) — the numbered-lines script is consumed by the
		// image-summarization request, the summaries are swapped in,
		// the history is re-prefilled, and the task continues on the
		// swapped transcript to completion. (The 1-token re-prefill
		// consumes no script — the grammar probe case.)
		return []llmtest.Script{
			{Text: "\"compact run: let me look first\" /V\n"},
			{Text: "\"compact run: clicking\" /C 250 250\n"},
			{Text: "1: the desktop with a red square visible in the center\n"},
			{Text: "\"compact run: continuing on the summarized screenshots\" /I \"hello e2e\"\n"},
			{Text: "\"compact run complete\" /D\n"},
		}
	case "question":
		// the question-answer flow under the new protocol: the model
		// asks to LOOK first (/V earns the screenshot), then packs its
		// answer in quotes together with /D — bare speech alone no
		// longer ends the task
		return []llmtest.Script{
			{Text: "\"let me look at your screen first\" /V\n"},
			{Text: "\"yes — I can see your screen and the colored test pattern\" /D\n"},
		}
	case "confirm":
		// a task that must show the command confirmation card (/X with
		// a write command asks first): the harness answers via the GUI
		// and the marker file proves the command really ran
		return []llmtest.Script{
			{Text: "\"let me look first\" /V\n"},
			{Text: "\"creating the marker file now\" /X \"touch /tmp/wingtip-e2e-marker\"\n"},
			{Text: "\"the marker file is created\" /D\n"},
		}
	case "ask":
		// a task where the model asks the user a multiple-choice
		// question (/Q): the cards appear in the GUI, the harness
		// answers through them, and the task finishes
		return []llmtest.Script{
			{Text: "\"let me look first\" /V\n"},
			{Text: "\"which color should i click?\" /Q \"red\" \"blue\"\n"},
			{Text: "\"clicking the chosen square\" /C 250 250\n"},
			{Text: "\"done with the chosen color\" /D\n"},
		}
	case "long":
		// a many-step task that is still running when the harness
		// pauses and then stops it — the Pause/Resume/Stop flows need a
		// task that does not finish on its own first. /P is a plain
		// interruptible sleep, so four steps run ~20 s.
		return []llmtest.Script{
			{Text: "\"long run: sleeping, step one\" /P 5\n"},
			{Text: "\"long run: sleeping, step two\" /P 5\n"},
			{Text: "\"long run: sleeping, step three\" /P 5\n"},
			{Text: "\"long run: sleeping, step four\" /P 5\n"},
			{Text: "\"long run complete\" /D\n"},
		}
	case "slow":
		// a HEALTHY-but-slow model: the whole reply (headers included)
		// is held 12 s — a local VLM's image prefill. The client must
		// wait it out, not abort: the status shows processing with a
		// climbing elapsed counter and the reply lands whole.
		return []llmtest.Script{
			{Text: "\"slow server: finally answering after the long prefill\" /D\n", Delay: 12 * time.Second},
		}
	default: // fullstack
		return []llmtest.Script{
			{Text: "\"full stack: let me look at the screen\" /V\n"},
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
