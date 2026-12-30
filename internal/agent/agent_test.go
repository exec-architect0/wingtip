package agent

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/exec-architect0/wingtip/internal/bus"
	"github.com/exec-architect0/wingtip/internal/diff"
	"github.com/exec-architect0/wingtip/internal/llm"
	"github.com/exec-architect0/wingtip/internal/ui"
	"github.com/exec-architect0/wingtip/internal/voice"
)

// --- fakes --------------------------------------------------------------

type fakeModel struct {
	mu             sync.Mutex
	scripts        []string // normal-turn responses, consumed in order
	requests       []llm.Request
	blocking       bool   // first call blocks until ctx.Done (simulates long inference)
	failing        bool   // all calls error (non-ctx)
	promptTokens   int    // usage reported on every normal turn (0 = none)
	imageSummaries string // the reply to the image-summarization request (type-1 compaction)
}

func newFakeModel(scripts ...string) *fakeModel {
	return &fakeModel{scripts: scripts}
}

func (f *fakeModel) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	n := len(f.requests)
	blocking, failing := f.blocking, f.failing
	if blocking {
		f.blocking = false
	}
	f.mu.Unlock()

	if failing {
		return llm.Response{}, fmt.Errorf("boom: no model")
	}

	// the warm-up and the post-swap re-prefill are 1-token cache primes:
	// same contract as the real mock server — no script consumed
	if req.MaxTokens == 1 && !req.Reasoning {
		return llm.Response{}, nil
	}

	if req.Reasoning {
		for _, m := range req.Messages {
			if strings.Contains(m.Text(), "Compress the task history") {
				return llm.Response{Text: "GOAL: the objective\nDONE: /C 1 1\nSTATE: something on screen\nOPEN: next steps"}, nil
			}
		}
		for _, m := range req.Messages {
			if strings.Contains(m.Text(), "numbered screenshots") {
				if f.imageSummaries != "" {
					return llm.Response{Text: f.imageSummaries}, nil
				}
				return llm.Response{Text: "1: the desktop with a red square\n2: the red square clicked, a menu is open"}, nil
			}
		}
		return llm.Response{Text: "Try a different target and verify the result."}, nil
	}
	if blocking && n == 1 {
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.scripts) == 0 {
		return llm.Response{Text: "/D\n"}, nil
	}
	resp := f.scripts[0]
	f.scripts = f.scripts[1:]
	out := llm.Response{Text: resp}
	out.Usage.PromptTokens = f.promptTokens
	return out, nil
}

func (f *fakeModel) requestAt(i int) llm.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i < 0 || i >= len(f.requests) {
		return llm.Request{}
	}
	return f.requests[i]
}

func (f *fakeModel) snapshot() []llm.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]llm.Request(nil), f.requests...)
}

type fakeCapture struct {
	mu      sync.Mutex
	frames  []*Frame
	current *Frame
	calls   int
}

func newFakeCapture(initial *Frame) *fakeCapture {
	return &fakeCapture{current: initial}
}

func (f *fakeCapture) push(fr *Frame) {
	f.mu.Lock()
	f.frames = append(f.frames, fr)
	f.mu.Unlock()
}

func (f *fakeCapture) set(fr *Frame) {
	f.mu.Lock()
	f.current = fr
	f.mu.Unlock()
}

func (f *fakeCapture) Capture(ctx context.Context) (*Frame, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if len(f.frames) > 0 {
		fr := f.frames[0]
		f.frames = f.frames[1:]
		return fr, nil
	}
	return f.current, nil
}

type fakeActor struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeActor) rec(s string, xs ...int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	args := ""
	for _, x := range xs {
		args += fmt.Sprintf(" %d", x)
	}
	f.calls = append(f.calls, s+args)
}

func (f *fakeActor) Click(x, y int) error          { f.rec("/C", x, y); return nil }
func (f *fakeActor) DoubleClick(x, y int) error    { f.rec("/2", x, y); return nil }
func (f *fakeActor) RightClick(x, y int) error     { f.rec("/R", x, y); return nil }
func (f *fakeActor) Move(x, y int) error           { f.rec("/M", x, y); return nil }
func (f *fakeActor) Drag(x1, y1, x2, y2 int) error { f.rec("/G", x1, y1, x2, y2); return nil }
func (f *fakeActor) Scroll(dx, dy int) error       { f.rec("/S", dx, dy); return nil }
func (f *fakeActor) Type(text string) error        { f.rec("/I " + text); return nil }
func (f *fakeActor) Key(combo string) error        { f.rec("/K " + combo); return nil }

func (f *fakeActor) strings() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

type fakeSpeaker struct {
	mu   sync.Mutex
	said []string
	urg  []string
	intr []string
	stop int
}

func (f *fakeSpeaker) Say(s string)       { f.mu.Lock(); f.said = append(f.said, s); f.mu.Unlock() }
func (f *fakeSpeaker) SayUrgent(s string) { f.mu.Lock(); f.urg = append(f.urg, s); f.mu.Unlock() }
func (f *fakeSpeaker) InterruptAndSay(s string) {
	f.mu.Lock()
	f.intr = append(f.intr, s)
	f.mu.Unlock()
}
func (f *fakeSpeaker) StopSpeaking() { f.mu.Lock(); f.stop++; f.mu.Unlock() }

func (f *fakeSpeaker) snap() (said, urg, intr []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.said...), append([]string(nil), f.urg...), append([]string(nil), f.intr...)
}

type fakeAsker struct {
	choice int
	ok     bool
}

func (f *fakeAsker) Ask(ctx context.Context, q string, opts []string) (int, bool) {
	return f.choice, f.ok
}

type fakeShell struct {
	out string
	ran bool
}

func (f *fakeShell) Run(ctx context.Context, cmd string) (string, bool) { return f.out, f.ran }

// --- helpers -------------------------------------------------------------

func solidFrame(w, h int, c color.Color, mutate func(*image.RGBA)) *Frame {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	if mutate != nil {
		mutate(img)
	}
	return &Frame{Image: img, W: w, H: h, When: time.Now()}
}

type tlog struct{ t *testing.T }

var _ Logger = (*tlog)(nil)

func (l *tlog) Printf(f string, v ...interface{}) { l.t.Logf(f, v...) }
func (l *tlog) Println(v ...interface{})          { l.t.Log(fmt.Sprintln(v...)) }

type harness struct {
	agent  *Agent
	model  *fakeModel
	cap    *fakeCapture
	actor  *fakeActor
	speak  *fakeSpeaker
	events <-chan bus.Event
}

func newHarness(t *testing.T, scripts ...string) *harness {
	t.Helper()
	model := newFakeModel(scripts...)
	cap := newFakeCapture(solidFrame(1000, 600, color.Gray{90}, nil))
	actor := &fakeActor{}
	speaker := &fakeSpeaker{}
	b := bus.New()
	sub, _ := b.Subscribe()
	ag := New(Deps{
		ModelIface: model,
		Capture:    cap,
		Actor:      actor,
		Speaker:    speaker,
		Asker:      &fakeAsker{},
		Shell:      &fakeShell{},
		SysPrompt:  func() string { return "SYSTEM PROMPT" },
		Bus:        b,
		Settle:     40 * time.Millisecond,
		WatchPoll:  40 * time.Millisecond,
		Logger:     &tlog{t: t},
	})
	return &harness{agent: ag, model: model, cap: cap, actor: actor, speak: speaker, events: sub}
}

func waitEvent(t *testing.T, ev <-chan bus.Event, kinds ...string) bus.Event {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for event %v", kinds)
		case e := <-ev:
			for _, k := range kinds {
				if e.Kind() == k {
					return e
				}
			}
		}
	}
}

func runAgent(t *testing.T, h *harness) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = h.agent.Run(ctx) }()
	return cancel
}

func requestTexts(req llm.Request) string {
	var b strings.Builder
	for _, m := range req.Messages {
		b.WriteString(m.Role + ": " + m.Text() + "\n")
	}
	return b.String()
}

func countImages(req llm.Request) int {
	n := 0
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			if p.Image != nil {
				n++
			}
		}
	}
	return n
}

// --- tests ---------------------------------------------------------------

func TestHappyPath(t *testing.T) {
	h := newHarness(t,
		"\"let me look first\" /V\n",
		"\"opening the app\" /C 500 500\n",
		"\"typing now\" /I \"hello world\"\n",
		"\"all done\" /D\n",
	)
	stop := runAgent(t, h)
	defer stop()

	h.agent.Submit("open the app and type hello world")
	waitEvent(t, h.events, "task.done")

	calls := h.actor.strings()
	if len(calls) != 2 || calls[0] != "/C 500 500" || calls[1] != "/I hello world" {
		t.Fatalf("actor calls: %v", calls)
	}
	said, _, intr := h.speak.snap()
	if len(said) != 3 { // /V + /C + /I speech lines (/D speaks as completion)
		t.Fatalf("speech: %v", said)
	}
	if len(intr) == 0 || !strings.Contains(intr[0], "all done") {
		t.Fatalf("completion speech: %v", intr)
	}
	// the FIRST request is text-only (no screenshot until the model
	// asks), so request 0 carries the objective and zero images…
	if n := countImages(h.model.requestAt(0)); n != 0 {
		t.Fatalf("first request must be text-only under the explicit-vision policy, got %d images", n)
	}
	if !strings.Contains(requestTexts(h.model.requestAt(0)), "open the app and type hello world") {
		t.Fatal("objective missing from first request")
	}
	// …and the request AFTER the /V turn carries the earned screenshot
	if n := countImages(h.model.requestAt(1)); n != 1 {
		t.Fatalf("the turn after /V must carry the earned screenshot, got %d", n)
	}
}

func TestUnchangedFrameNotResent(t *testing.T) {
	// /V earns the first screenshot, /C earns the second — but the
	// screen is static, so the /C turn sees the UNCHANGED marker, not
	// a re-sent image
	h := newHarness(t, "/V\n", "/C 100 100\n", "/S 0 100\n", "/D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("scroll test")
	waitEvent(t, h.events, "task.done")

	req := h.model.requestAt(2)
	last := req.Messages[len(req.Messages)-1]
	if last.Text() != "[screen unchanged]" {
		t.Fatalf("the post-/C turn should send the unchanged marker, got %q", last.Text())
	}
	if n := countImages(req); n != 1 { // only the /V turn's image
		t.Fatalf("unchanged turn must not resend images, found %d total", n)
	}
}

func TestPreClickDiffCancelsStaleClick(t *testing.T) {
	frameA := solidFrame(1000, 600, color.Gray{90}, nil)
	frameB := solidFrame(1000, 600, color.Gray{90}, func(img *image.RGBA) {
		for y := 280; y < 320; y++ {
			for x := 480; x < 520; x++ {
				img.Set(x, y, color.Gray{230})
			}
		}
	})
	// /V first: the model must have SEEN a frame before a staleness
	// check is even possible (under the explicit-vision policy a blind
	// click has no reference frame — and the pre-click guard skips)
	h := newHarness(t, "/V\n", "/C 500 500\n", "/C 500 500\n", "/D\n")
	h.cap.set(frameA)
	h.cap.push(frameA) // /V capture (the earned screenshot: frameA)
	h.cap.push(frameA) // turn-2 capture (unchanged vs the /V frame)
	h.cap.push(frameB) // turn-2 pre-click fresh capture (target changed → cancel)
	h.cap.push(frameB) // turn-3 capture (frameB is sent: the model sees the change)
	h.cap.push(frameB) // turn-3 settle
	h.cap.push(frameB) // turn-3 pre-click fresh capture (matches seen frame)
	h.cap.set(frameB)

	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("click the button")
	waitEvent(t, h.events, "task.done")

	clicks := 0
	for _, c := range h.actor.strings() {
		if c == "/C 500 500" {
			clicks++
		}
	}
	if clicks != 1 {
		t.Fatalf("want exactly 1 executed click, got %d (%v)", clicks, h.actor.strings())
	}
	if !strings.Contains(requestTexts(h.model.requestAt(2)), "the click was cancelled") {
		t.Fatal("stale-click note missing from follow-up request")
	}
	_, urg, _ := h.speak.snap()
	found := false
	for _, u := range urg {
		if strings.Contains(u, "[target moved") {
			found = true
		}
	}
	if !found {
		t.Fatalf("urgent re-look speech missing: %v", urg)
	}
}

func TestBargeInAbortsStreamAndInjectsMessage(t *testing.T) {
	h := newHarness(t, "/D\n")
	h.model.blocking = true
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("do the thing")
	time.Sleep(300 * time.Millisecond) // let the blocked request start
	h.agent.Interrupt("stop doing that")
	waitEvent(t, h.events, "task.done")

	if !strings.Contains(requestTexts(h.model.requestAt(1)), "stop doing that") {
		t.Fatalf("barge-in message missing: %q", requestTexts(h.model.requestAt(1)))
	}
	if len(h.actor.strings()) != 0 {
		t.Fatal("no actions should have executed")
	}
}

func TestWatchInterruptsImmediately(t *testing.T) {
	h := newHarness(t, "/W 30\n", "/D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("wait for change")
	// wait until the /W turn has actually been requested and dispatched
	// (a fixed sleep is flaky under the race detector on a loaded runner)
	deadline := time.Now().Add(10 * time.Second)
	for len(h.model.snapshot()) < 1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	h.agent.Interrupt("nevermind")
	waitEvent(t, h.events, "task.done")
	if time.Since(start) > 3*time.Second {
		t.Fatal("/W did not wake immediately on interrupt")
	}
	if !strings.Contains(requestTexts(h.model.requestAt(1)), "[watch interrupted by user]") {
		t.Fatalf("watch interrupt note missing: %q", requestTexts(h.model.requestAt(1)))
	}
}

func TestWatchTimesOut(t *testing.T) {
	h := newHarness(t, "/W 1\n", "/D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("wait briefly")
	waitEvent(t, h.events, "task.done")
	if !strings.Contains(requestTexts(h.model.requestAt(1)), "[watch: 1s timeout") {
		t.Fatalf("watch timeout note missing: %q", requestTexts(h.model.requestAt(1)))
	}
}

func TestCompactionFiresOnce(t *testing.T) {
	h := newHarness(t, "/C 1 1\n", "/D\n")
	h.agent.deps.ContextWindow = 10 // tiny: threshold crossed immediately
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("long task")
	waitEvent(t, h.events, "task.done")

	req := h.model.requestAt(2) // 0=turn1, 1=compaction request, 2=post-compaction turn
	found := false
	for _, m := range req.Messages {
		if strings.Contains(m.Text(), "CONTEXT SUMMARY") && strings.Contains(m.Text(), "GOAL:") && strings.Contains(m.Text(), "OPEN:") {
			found = true
		}
	}
	if !found {
		t.Fatalf("compacted summary missing from post-compaction request: %q", requestTexts(req))
	}
}

// TYPE-1 compaction: with the images at or above the cutoff, the agent
// summarizes every screenshot, swaps each for its one-line summary —
// NO text is rewritten — and re-prefills the smaller history (a 1-token
// cache prime) so the next turn starts fast.
func TestCompactionBySummarizingImages(t *testing.T) {
	h := newHarness(t, "/V\n", "/C 1 1\n", "/D\n")
	h.model.imageSummaries = "1: the desktop with a red square"
	h.agent.deps.ContextWindow = 1500 // threshold 1200; cutoff 1: any image → type 1
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("click things")
	waitEvent(t, h.events, "task.done")

	// 0=turn1 (text-only), 1=turn2 (the /V image), 2=summary, 3=reprefill, 4=turn3
	sum := h.model.requestAt(2)
	if !sum.Reasoning {
		t.Fatalf("the summary request must be free text (no grammar): %+v", sum)
	}
	if n := countImages(sum); n != 1 {
		t.Fatalf("summary request images = %d, want 1 (the one in-context screenshot)", n)
	}
	if !strings.Contains(requestTexts(sum), "SCREENSHOT 1") {
		t.Fatalf("the images must be numbered for the summaries: %q", requestTexts(sum))
	}
	re := h.model.requestAt(3)
	if re.MaxTokens != 1 {
		t.Fatalf("the re-prefill must be a 1-token cache prime, got max_tokens %d", re.MaxTokens)
	}
	if n := countImages(re); n != 0 {
		t.Fatalf("the re-prefilled transcript must carry no images, got %d", n)
	}
	reText := requestTexts(re)
	if !strings.Contains(reText, "[screenshot 1 summarized: the desktop with a red square]") {
		t.Fatalf("the swapped-in summary is missing from the re-prefill: %q", reText)
	}
	if !strings.Contains(reText, "TASK OBJECTIVE: click things") {
		t.Fatal("type 1 must keep every word of text — the objective was rewritten")
	}
	// the post-compaction turn still runs on the swapped transcript
	post := h.model.requestAt(4)
	if n := countImages(post); n > 1 {
		t.Fatalf("the post-compaction turn must not re-send the old image, got %d", n)
	}
	if !strings.Contains(requestTexts(post), "[screenshot 1 summarized:") {
		t.Fatalf("the swap did not persist into the next turn: %q", requestTexts(post))
	}
}

// TYPE-2 compaction: when the in-context images sit BELOW the cutoff,
// summarizing them would free almost nothing — the full GOAL/DONE/
// STATE/OPEN pass must run instead.
func TestCompactionFullWhenImagesFewForWindow(t *testing.T) {
	h := newHarness(t, "/V\n", "/C 1 1\n", "/D\n")
	h.agent.deps.ContextWindow = 16384 // cutoff 5: one image is far below it
	h.model.promptTokens = 15000       // server-side count forces the trigger
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("long task")
	waitEvent(t, h.events, "task.done")

	// 0=turn1, 1=the compaction request — the FULL pass, not the
	// image summarizer
	req := h.model.requestAt(1)
	if !req.Reasoning || !strings.Contains(requestTexts(req), "Compress the task history") {
		t.Fatalf("few images must trigger the full pass: %q", requestTexts(req))
	}
	if strings.Contains(requestTexts(req), "numbered screenshots") {
		t.Fatal("the image summarizer must not run below the cutoff")
	}
	if !strings.Contains(requestTexts(h.model.requestAt(2)), "CONTEXT SUMMARY") {
		t.Fatalf("compacted summary missing from post-compaction request: %q", requestTexts(h.model.requestAt(2)))
	}
}

// A type-1 attempt whose reply cannot be parsed falls back to the full
// pass — the context must still be compacted that turn.
func TestCompactionImageSummaryFallsBackToFull(t *testing.T) {
	h := newHarness(t, "/V\n", "/C 1 1\n", "/D\n")
	h.model.imageSummaries = "I refuse to number anything"
	h.agent.deps.ContextWindow = 1500 // cutoff 1 → type 1 attempted
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("click things")
	waitEvent(t, h.events, "task.done")

	var full *llm.Request
	for i, req := range h.model.snapshot() {
		if req.Reasoning && strings.Contains(requestTexts(req), "Compress the task history") {
			full = &h.model.snapshot()[i]
			break
		}
	}
	if full == nil {
		t.Fatal("an unusable summary reply must fall back to the full compaction pass")
	}
}

func TestImageCutoff(t *testing.T) {
	// the cutoff answers: how many screenshots must be in context
	// before their bulk is worth summarizing (30% of the window)?
	for _, tc := range []struct{ window, want int }{
		{1500, 1},  // one image is 80% of this window — clearly worth it
		{8192, 3},  // ceil(2457/1200)
		{16384, 5}, // ceil(4915/1200)
		{32768, 9}, // ceil(9830/1200)
	} {
		if c := imageCutoff(tc.window); c != tc.want {
			t.Errorf("imageCutoff(%d) = %d, want %d", tc.window, c, tc.want)
		}
	}
	if c := imageCutoff(0); c < 1<<20 {
		t.Error("without window info the full pass must be the only choice (cutoff must be unreachable)")
	}
}

func TestParseNumberedLines(t *testing.T) {
	got := parseNumberedLines("1: the desktop\n2) the menu open\n\n3 - the file saved", 3)
	if len(got) != 3 || got[0] != "the desktop" || got[1] != "the menu open" || got[2] != "the file saved" {
		t.Fatalf("parseNumberedLines = %q", got)
	}
	if parseNumberedLines("1: only one", 2) != nil {
		t.Error("a missing number must reject the whole reply")
	}
	if parseNumberedLines("", 1) != nil {
		t.Error("an empty reply must be rejected")
	}
	// duplicated numbers are tolerated — the first wins, the rest of
	// the coverage must still be complete
	if got := parseNumberedLines("1: first\n1: dup\n2: second", 2); got == nil || got[0] != "first" || got[1] != "second" {
		t.Errorf("duplicates must not break coverage: %q", got)
	}
}

// The server's token count is exact; the character estimate is only a
// fallback. A long transcript on a server that reports usage must
// compact even when the estimate says the window is nearly empty.
func TestCompactionUsesServerPromptTokens(t *testing.T) {
	h := newHarness(t, "/C 1 1\n", "/D\n")
	h.agent.deps.ContextWindow = 8192
	h.model.promptTokens = 7000 // 85% of the window
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("long task")
	waitEvent(t, h.events, "task.done")

	req := h.model.requestAt(1) // 0=turn1, 1=compaction request
	if !req.Reasoning || !strings.Contains(requestTexts(req), "Compress the task history") {
		t.Fatalf("compaction must follow the server's count: %q", requestTexts(req))
	}
}

// The same transcript on a server that reports no usage stays under the
// threshold: the estimate is far below the window.
func TestNoCompactionWithoutUsage(t *testing.T) {
	h := newHarness(t, "/C 1 1\n", "/D\n")
	h.agent.deps.ContextWindow = 8192
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("short task")
	waitEvent(t, h.events, "task.done")

	for _, req := range h.model.snapshot() {
		if req.Reasoning {
			t.Fatal("a short transcript must not be compacted")
		}
	}
}

func TestPromptTokens(t *testing.T) {
	tr := &taskState{transcript: []llm.Message{
		llm.UserText(strings.Repeat("x", 4000)),
		llm.Assistant("/D\n"),
		llm.UserText("appended after the counted request"),
	}}
	estimate := llm.EstimateTokens(tr.transcript)
	if got := promptTokens(tr, 0, 0); got != estimate {
		t.Errorf("no usage: got %d, want the estimate %d", got, estimate)
	}
	since := len(tr.transcript) - 1
	want := 1000 + llm.EstimateTokens(tr.transcript[since:])
	if got := promptTokens(tr, since, 1000); got != want {
		t.Errorf("reported: got %d, want %d", got, want)
	}
	if got := promptTokens(tr, 99, 1000); got != 1000 {
		t.Errorf("out-of-range since: got %d, want 1000", got)
	}
}

// Prose is not rescued by a lenient parser: nothing runs, the model is
// told, and three broken turns in a row trigger a reasoning pass.
func TestUnparseableTurnIsNotRescued(t *testing.T) {
	h := newHarness(t,
		"Sure, I'll click there for you.",
		"```/C 500 500```",
		"/C 500 500 trailing commentary",
		"/D\n",
	)
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("click it")
	waitEvent(t, h.events, "task.done")

	if calls := h.actor.strings(); len(calls) != 0 {
		t.Fatalf("prose must not execute anything, got %v", calls)
	}
	for i := 0; i < 3; i++ {
		if txt := requestTexts(h.model.requestAt(i + 1)); !strings.Contains(txt, "[protocol error: your reply was not one valid /-verb turn") {
			t.Fatalf("request %d lacks the protocol error note: %q", i+1, txt)
		}
	}
	if req := h.model.requestAt(3); !req.Reasoning {
		t.Fatal("three broken turns must trigger a reasoning pass")
	}
}

// waitForRequests blocks until the model has seen n requests.
func waitForRequests(t *testing.T, h *harness, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for len(h.model.snapshot()) < n {
		if time.Now().After(deadline) {
			t.Fatalf("model never received request %d", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Stage 1 of barge-in: while the voice front-end holds the agent, the
// finished turn is not dispatched; a false alarm releases it and the
// turn simply proceeds.
func TestHoldBlocksDispatchUntilReleased(t *testing.T) {
	h := newHarness(t, "/C 1 1\n", "/D\n")
	h.agent.Hold()
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("click")
	waitForRequests(t, h, 1)
	time.Sleep(300 * time.Millisecond)
	if calls := h.actor.strings(); len(calls) != 0 {
		t.Fatalf("nothing may be dispatched while held, got %v", calls)
	}
	h.agent.ReleaseHold()
	waitEvent(t, h.events, "task.done")
	if calls := h.actor.strings(); len(calls) != 1 || calls[0] != "/C 1 1" {
		t.Fatalf("the held turn must run exactly once after release, got %v", calls)
	}
}

// Stage 2 of barge-in during a hold: the confirmed speech cancels the
// held turn instead of running it.
func TestHoldThenInterruptCancelsHeldTurn(t *testing.T) {
	h := newHarness(t, "/C 1 1\n", "/D\n")
	h.agent.Hold()
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("click")
	waitForRequests(t, h, 1)
	time.Sleep(200 * time.Millisecond)
	h.agent.Interrupt("no, do not click")
	// the hold lasts as long as the user speaks; the turn that replaces
	// the cancelled one waits for its end like any other
	h.agent.ReleaseHold()
	waitEvent(t, h.events, "task.done")
	if calls := h.actor.strings(); len(calls) != 0 {
		t.Fatalf("the held turn must not run after an interrupt, got %v", calls)
	}
	if txt := requestTexts(h.model.requestAt(1)); !strings.Contains(txt, "no, do not click") {
		t.Fatalf("barge-in message missing: %q", txt)
	}
}

// Two corrections that land while the cancelled turn is still ending
// both reach the model: the signal watcher used to keep only the last
// one.
func TestInterruptsBeforeRestartAreKept(t *testing.T) {
	h := newHarness(t, "/D\n")
	h.model.blocking = true
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("do the thing")
	time.Sleep(300 * time.Millisecond) // the blocked request is running
	h.agent.Interrupt("first correction")
	h.agent.Interrupt("second correction")
	waitRequestWith(t, h, "first correction", "second correction")
}

// A stop that arrives while nothing runs is stale by the time the next
// task starts; it used to end that task at once.
func TestStopWhileIdleSparesTheNextTask(t *testing.T) {
	h := newHarness(t, "/D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.StopTask()
	h.agent.Submit("a task")
	waitEvent(t, h.events, "task.done")
}

// Words that arrive while a task is being stopped are not dropped with
// it: they start the next task.
func TestMessageDuringStopStartsNextTask(t *testing.T) {
	h := newHarness(t, "/D\n")
	h.model.blocking = true
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("first task")
	time.Sleep(300 * time.Millisecond)
	h.agent.StopTask()
	h.agent.Interrupt("and then this")
	waitRequestWith(t, h, "TASK OBJECTIVE: and then this")
	waitEvent(t, h.events, "task.done")
}

// A message that arrives while the task is paused resumes it and
// belongs to it.
func TestMessageWhilePausedResumes(t *testing.T) {
	h := newHarness(t, "/D\n")
	h.model.blocking = true
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("a task")
	time.Sleep(300 * time.Millisecond)
	h.agent.Pause()
	waitEvent(t, h.events, "task.paused")
	h.agent.Interrupt("also check the settings")
	waitEvent(t, h.events, "task.resumed")
	waitRequestWith(t, h, "also check the settings")
	waitEvent(t, h.events, "task.done")
}

// The words that steer a paused task are the USER's words and must
// reach every front end. Before bus.UserSteered existed they fell into
// the task transcript with no signal at all — the field report read
// "the cli keeps on showing what i say using mic, but neither bot
// response nor anything really shows up in the ui".
func TestSteeringWordsAreVisible(t *testing.T) {
	h := newHarness(t, "/D\n")
	h.model.blocking = true
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("a task")
	time.Sleep(300 * time.Millisecond)
	h.agent.Pause()
	waitEvent(t, h.events, "task.paused")
	h.agent.Interrupt("also check the settings")
	ev := waitEvent(t, h.events, "user.steered")
	v, ok := ev.(bus.UserSteered)
	if !ok || v.Text != "also check the settings" {
		t.Fatalf("steering event = %#v, want the user's words", ev)
	}
	waitEvent(t, h.events, "task.resumed")
	waitEvent(t, h.events, "task.done")
}

// Steering a RUNNING task must be visible too — an interrupt mid-turn
// is the barge-in path (a spoken correction while the agent works).
func TestBargeInWordsAreVisible(t *testing.T) {
	h := newHarness(t, "/D\n")
	h.model.blocking = true
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("a task")
	waitEvent(t, h.events, "task.started")
	h.agent.Interrupt("actually click the other one")
	ev := waitEvent(t, h.events, "user.steered")
	v, ok := ev.(bus.UserSteered)
	if !ok || v.Text != "actually click the other one" {
		t.Fatalf("steering event = %#v, want the user's words", ev)
	}
	waitRequestWith(t, h, "actually click the other one")
	waitEvent(t, h.events, "task.done")
}

// Stopping a task must publish a verdict: the Stop button once ended
// the task with the chat showing nothing at all — no ✓, no status
// change, indistinguishable from a dead app.
func TestStopPublishesVerdict(t *testing.T) {
	h := newHarness(t, "/W 3\n/D\n")
	h.model.blocking = true
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("a task")
	time.Sleep(300 * time.Millisecond)
	h.agent.StopTask()
	waitEvent(t, h.events, "task.stopped")
}

// waitRequestWith returns the text of the first model request that
// contains every subs.
func waitRequestWith(t *testing.T, h *harness, subs ...string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, req := range h.model.snapshot() {
			txt := requestTexts(req)
			all := true
			for _, sub := range subs {
				if !strings.Contains(txt, sub) {
					all = false
				}
			}
			if all {
				return txt
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no request contained %v", subs)
	return ""
}

// A spoken correction that lands after the task finished starts a new
// task instead of being dropped.
func TestInterruptWhileIdleSubmits(t *testing.T) {
	h := newHarness(t, "/D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Interrupt("now open the other app")
	ev := waitEvent(t, h.events, "task.started", "task.done")
	if ev.Kind() != "task.started" {
		t.Fatalf("idle interrupt must start a task, got %v", ev)
	}
	waitEvent(t, h.events, "task.done")
	if !strings.Contains(requestTexts(h.model.requestAt(0)), "TASK OBJECTIVE: now open the other app") {
		t.Fatalf("objective missing: %q", requestTexts(h.model.requestAt(0)))
	}
}

func TestAskCardAnswered(t *testing.T) {
	h := newHarness(t, "/Q \"which site?\" \"reddit\" \"hn\"\n", "/D\n")
	h.agent.deps.Asker = &fakeAsker{choice: 1, ok: true}
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("pick a site")
	waitEvent(t, h.events, "task.done")
	if !strings.Contains(requestTexts(h.model.requestAt(1)), "user chose option 2: hn") {
		t.Fatalf("answer missing: %q", requestTexts(h.model.requestAt(1)))
	}
}

func TestShellOutputAppended(t *testing.T) {
	h := newHarness(t, "/X \"df -h\"\n", "/D\n")
	h.agent.deps.Shell = &fakeShell{out: "42G total", ran: true}
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("check disk")
	waitEvent(t, h.events, "task.done")
	txt := requestTexts(h.model.requestAt(1))
	if !strings.Contains(txt, "shell output") || !strings.Contains(txt, "42G total") {
		t.Fatalf("shell output missing: %q", txt)
	}
}

func TestPauseAndResume(t *testing.T) {
	h := newHarness(t, "/D\n")
	h.model.blocking = true
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("resumable task")
	time.Sleep(300 * time.Millisecond)
	h.agent.Pause()
	waitEvent(t, h.events, "task.paused")
	h.agent.Resume()
	waitEvent(t, h.events, "task.resumed")
	waitEvent(t, h.events, "task.done")
}

func TestAntiLoopTriggersReasoning(t *testing.T) {
	h := newHarness(t, "/C 100 100\n", "/C 100 100\n", "/C 100 100\n", "/D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("loop task")
	waitEvent(t, h.events, "task.done")
	reasoning := 0
	for _, r := range h.model.snapshot() {
		if r.Reasoning {
			reasoning++
		}
	}
	if reasoning == 0 {
		t.Fatal("anti-loop should have triggered a reasoning request")
	}
}

func TestSteeringSubmissionMidTask(t *testing.T) {
	h := newHarness(t, "/D\n")
	h.model.blocking = true
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("first objective")
	time.Sleep(300 * time.Millisecond)
	h.agent.Submit("actually do this instead")
	waitEvent(t, h.events, "task.done")
	if !strings.Contains(requestTexts(h.model.requestAt(1)), "actually do this instead") {
		t.Fatalf("steered objective missing: %q", requestTexts(h.model.requestAt(1)))
	}
}

func TestModelFailureFailsTaskAfterRetries(t *testing.T) {
	h := newHarness(t)
	h.model.failing = true
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("doomed")
	ev := waitEvent(t, h.events, "task.failed")
	if !strings.Contains(ev.(bus.TaskFailed).Reason, "model failed 3 times") {
		t.Fatalf("reason: %v", ev)
	}
}

func TestDoneSpeechIsInterrupting(t *testing.T) {
	h := newHarness(t, "\"finished everything\" /D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("quick task")
	waitEvent(t, h.events, "task.done")
	_, _, intr := h.speak.snap()
	if len(intr) != 1 || !strings.Contains(intr[0], "finished everything") {
		t.Fatalf("/D must interrupt TTS and speak the completion line: %v", intr)
	}
}

// A reply with speech and no verb is the answer: the task ends at once,
// with no further screenshots and no task loop.
// The NEW semantics (the field redesign): bare speech is NOT an
// implicit /D — it speaks and the loop continues; the answer reaches
// task.done only when it is packed in quotes WITH /D.
func TestTextOnlyReplyEndsTheTask(t *testing.T) {
	h := newHarness(t, "\"the answer is 42\"\n", "\"wrapping up\" \"the answer is 42\" /D\n", "/D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("what is the answer")
	ev := waitEvent(t, h.events, "task.done")
	if td, ok := ev.(bus.TaskDone); !ok || !strings.Contains(td.Summary, "the answer is 42") {
		t.Fatalf("task.done summary = %+v", ev)
	}
	if calls := h.actor.strings(); len(calls) != 0 {
		t.Fatalf("a text answer must act on nothing, got %v", calls)
	}
}

// /X returns its output as text: the next turn carries no screenshot.
func TestShellOutputIsTextOnlyNextTurn(t *testing.T) {
	h := newHarness(t, "/X \"df -h\"\n", "/D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("how much disk is free")
	waitEvent(t, h.events, "task.done")
	if len(h.model.snapshot()) < 2 {
		t.Fatal("the shell turn must be followed by a model turn")
	}
	second := h.model.requestAt(1)
	if turnHasImage(second.Messages[len(second.Messages)-1]) {
		t.Fatal("the turn after /X must not carry a screenshot")
	}
	if !strings.Contains(requestTexts(second), diff.TextOnlyMarker) {
		t.Fatalf("the turn after /X must carry the text-only marker: %q", requestTexts(second))
	}
}

// /V is a one-shot look: the next turn carries a fresh screenshot even
// when the screen did not change.
func TestPeekForcesAFreshScreenshot(t *testing.T) {
	h := newHarness(t, "/V\n", "/D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("look again")
	waitEvent(t, h.events, "task.done")
	if len(h.model.snapshot()) < 2 {
		t.Fatal("the peek turn must be followed by a model turn")
	}
	second := h.model.requestAt(1)
	if !turnHasImage(second.Messages[len(second.Messages)-1]) {
		t.Fatal("the turn after /V must carry a screenshot")
	}
}

func turnHasImage(m llm.Message) bool {
	for _, p := range m.Parts {
		if p.Image != nil {
			return true
		}
	}
	return false
}

func (f *fakeCapture) snapshotCalls() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []int{f.calls}
}

// The full two-stage barge-in chain exactly as startVoice wires it:
// the VAD holds the agent and ducks the speech router at speech onset
// (stage 1), the STT confirmation interrupts the in-flight turn and
// un-ducks it (stage 2), the spoken correction becomes the next task,
// and nothing double-dispatches.
func TestBargeInEndToEnd(t *testing.T) {
	h := newHarness(t, "/D\n")
	h.model.blocking = true // the first turn's inference is in flight
	stop := runAgent(t, h)
	defer stop()

	// the router exactly as buildAgent wires it, over a TTS that only
	// ends when it is cancelled — the stand-in for a piper utterance
	rctx, rtcs := context.WithCancel(context.Background())
	defer rtcs()
	tts := &blockingTTS{}
	router := ui.NewRouter(rctx, tts, nil, nil)
	router.Say("i am talking over you") // an utterance is in flight

	stt := &sttStub{text: "stop doing that"}
	bar := voice.NewBargeIn(stt, func(text string) {
		router.Unduck()         // the reply must be audible again
		h.agent.Interrupt(text) // aborts the blocked stream
		h.agent.ReleaseHold()   // the utterance is over
	})
	bar.OnSpeechStart = func() { // stage 1: soft-pause + duck
		h.agent.Hold()
		router.Duck()
	}
	bar.OnRejected = func() { // stage 2 miss: carry on
		h.agent.ReleaseHold()
		router.Unduck()
	}
	bar.MinSpeechFrames = 5

	h.agent.Submit("click the thing")
	waitForRequests(t, h, 1) // the turn's request is now blocking

	ctx := context.Background()
	// ~90 ms of speech fires the stage-1 hold — and the duck must cut
	// the active utterance right away…
	for i := 0; i < 3; i++ {
		bar.Feed(ctx, toneFrame(5000))
	}
	waitFor(t, func() bool { return tts.cuts() == 1 && !router.Busy() },
		"stage 1 must cancel the in-flight utterance")
	// …routine lines stay silent while the user talks…
	router.Say("stale routine line")
	if router.Busy() {
		t.Fatal("a ducked router must not start new speech")
	}
	// …a quarter second of speech makes it worth transcribing…
	for i := 0; i < 5; i++ {
		bar.Feed(ctx, toneFrame(5000))
	}
	// …and the full soft pause closes the utterance → STT confirms →
	// interrupt (the hangover bridges inter-word gaps before that)
	for i := 0; i < bar.SilenceFrames; i++ {
		bar.Feed(ctx, make([]int16, voice.FrameLen))
	}

	waitEvent(t, h.events, "task.done")
	// the confirmed speech unducked the router before it interrupted,
	// so the next routine line speaks again
	router.Say("back to normal")
	if !router.Busy() {
		t.Fatal("an un-ducked router must speak routine lines again")
	}
	router.StopSpeaking()

	// nothing was dispatched while held or interrupted
	if calls := h.actor.strings(); len(calls) != 0 {
		t.Fatalf("nothing may run through a barge-in, got %v", calls)
	}
	// the confirmed speech became the steering message of the next task
	var saw bool
	for _, m := range h.model.requestAt(1).Messages {
		if strings.Contains(m.Text(), "stop doing that") {
			saw = true
		}
	}
	if !saw {
		t.Fatal("the confirmed speech never reached the model")
	}
}

// sttStub stands in for the sherpa engine in the barge-in e2e test.
type sttStub struct{ text string }

// blockingTTS stands in for a piper utterance: Speak blocks for the
// full audio duration and only ends when the router cancels it, which
// is exactly what Duck/StopSpeaking must do to the active utterance.
type blockingTTS struct {
	mu  sync.Mutex
	cut int
}

func (b *blockingTTS) Speak(ctx context.Context, text string) error {
	<-ctx.Done()
	b.mu.Lock()
	b.cut++
	b.mu.Unlock()
	return ctx.Err()
}

func (b *blockingTTS) cuts() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cut
}

// waitFor polls cond until it holds or the deadline expires.
func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out: %s", what)
}

func (s *sttStub) Transcribe(ctx context.Context, pcm []int16) (string, error) {
	return s.text, nil
}

// toneFrame builds one 30 ms voiced mic frame at voice.SampleRate.
func toneFrame(amp float64) []int16 {
	f := make([]int16, voice.FrameLen)
	for i := range f {
		f[i] = int16(amp * math.Sin(2*math.Pi*float64(i)*440/16000))
	}
	return f
}

// api mode: the strict parse fails, the lenient recovery parser fixes
// the formatting slip, and the action still executes exactly once.
func TestLenientRecoversMalformedReply(t *testing.T) {
	model := newFakeModel(
		"opening settings\n/C 512 384", // unquoted speech: recover
		"```\n/I \"hello there\"\n```", // fenced verb: recover
		"/D\n",
	)
	cap := newFakeCapture(solidFrame(1000, 600, color.Gray{90}, nil))
	actor := &fakeActor{}
	b := bus.New()
	sub, _ := b.Subscribe()
	ag := New(Deps{
		ModelIface: model,
		Lenient:    true,
		Capture:    cap,
		Actor:      actor,
		Speaker:    &fakeSpeaker{},
		Asker:      &fakeAsker{},
		Shell:      &fakeShell{},
		SysPrompt:  func() string { return "SYSTEM PROMPT" },
		Bus:        b,
		Settle:     40 * time.Millisecond,
		Logger:     &tlog{t: t},
	})
	h := &harness{agent: ag, model: model, cap: cap, actor: actor, speak: &fakeSpeaker{}, events: sub}
	stop := runAgent(t, h)
	defer stop()
	ag.Submit("open settings and type")
	waitEvent(t, sub, "task.done")
	calls := actor.strings()
	if len(calls) != 2 || calls[0] != "/C 512 384" || calls[1] != "/I hello there" {
		t.Fatalf("recovered actions = %v", calls)
	}
}

// api mode: garbage is never executed, even with the lenient parser on.
func TestLenientNeverExecutesGarbage(t *testing.T) {
	model := newFakeModel(
		"Sure, I'll click there for you.",
		"/click 512 384",
		"/D\n",
	)
	cap := newFakeCapture(solidFrame(1000, 600, color.Gray{90}, nil))
	actor := &fakeActor{}
	b := bus.New()
	sub, _ := b.Subscribe()
	ag := New(Deps{
		ModelIface: model,
		Lenient:    true,
		Capture:    cap,
		Actor:      actor,
		Speaker:    &fakeSpeaker{},
		Asker:      &fakeAsker{},
		Shell:      &fakeShell{},
		SysPrompt:  func() string { return "SYSTEM PROMPT" },
		Bus:        b,
		Settle:     40 * time.Millisecond,
		Logger:     &tlog{t: t},
	})
	h := &harness{agent: ag, model: model, cap: cap, actor: actor, speak: &fakeSpeaker{}, events: sub}
	stop := runAgent(t, h)
	defer stop()
	ag.Submit("do it")
	waitEvent(t, sub, "task.done")
	if calls := actor.strings(); len(calls) != 0 {
		t.Fatalf("garbage must never execute, got %v", calls)
	}
	for i := 0; i < 2; i++ {
		if txt := requestTexts(model.requestAt(i + 1)); !strings.Contains(txt, "[protocol error") {
			t.Fatalf("request %d lacks the protocol error note: %q", i+1, txt)
		}
	}
}

// TestWarmupPrefetchesBeforeAnyTask pins the startup fix: the system
// prompt + one screenshot fire at the server BEFORE any user task —
// with max_tokens 1 (cache-warming, no generation) and no objective.
// The field report named the root cause exactly: wingtip "waits for
// the user to say something" before sending anything, so the first
// task silently paid the whole cold cost.
func TestWarmupPrefetchesBeforeAnyTask(t *testing.T) {
	h := newHarness(t, "/D\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = h.agent.Run(ctx) }()
	h.agent.Warmup(ctx)
	deadline := time.After(10 * time.Second)
	for len(h.model.snapshot()) == 0 {
		select {
		case <-deadline:
			t.Fatal("the warm-up never reached the model")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	req := h.model.snapshot()[0]
	if req.MaxTokens != 1 {
		t.Errorf("warm-up max_tokens = %d, want 1 (warm the cache, generate nothing)", req.MaxTokens)
	}
	if n := countImages(req); n != 0 {
		t.Errorf("warm-up images = %d, want 0 — under the explicit-vision policy no screenshot is sent until the model asks (the report: why pass the image into a text turn?)", n)
	}
	if strings.Contains(requestTexts(req), "TASK OBJECTIVE") {
		t.Error("the warm-up must not carry a task objective — no task exists yet")
	}
	if !strings.Contains(requestTexts(req), "SYSTEM PROMPT") {
		t.Error("the warm-up must carry the system prompt")
	}
}

// TestFirstTurnIsTextOnly pins the core of the explicit-vision
// redesign: the first request carries the objective and NO screenshot
// — the model has not asked to look yet. Eyes are earned with /V or a
// UI verb, never defaulted.
func TestFirstTurnIsTextOnly(t *testing.T) {
	h := newHarness(t, "/V\n", "/D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("open the settings")
	waitRequestWith(t, h, "TASK OBJECTIVE: open the settings")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, r := range h.model.snapshot() {
			if strings.Contains(requestTexts(r), "TASK OBJECTIVE: open the settings") {
				if n := countImages(r); n != 0 {
					t.Errorf("first request images = %d, want 0 — the first turn is text-only until the model asks to look", n)
				}
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the first request never appeared")
}

// TestVerbvPushesScreenshot pins the earning rule: after a /V turn the
// next request carries exactly one screenshot.
func TestVerbvPushesScreenshot(t *testing.T) {
	h := newHarness(t, "\"looking at the screen\" /V\n", "\"enough, done\" /D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("look around")
	waitEvent(t, h.events, "task.step") // the /V dispatched
	// the request AFTER the /V turn must carry the image
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, r := range h.model.snapshot() {
			if strings.Contains(requestTexts(r), "one-shot look") && countImages(r) == 1 {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no request after /V carried a screenshot")
}

// TestSpeechOnlyDoesNotEndTask pins the protocol change: bare quoted
// speech (no verb) just SPEAKS — the loop continues and only speech
// packed with /D finishes the task.
func TestSpeechOnlyDoesNotEndTask(t *testing.T) {
	h := newHarness(t, "\"just talking here\"\n", "\"now wrapping up\" /D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("say hi")
	waitEvent(t, h.events, "task.said")
	// the loop CONTINUED past the speech-only turn: a second model
	// request happened (the old code ENDED the task on bare speech —
	// with it, this count would stall at 1 forever)
	waitForRequests(t, h, 2)
	// and the /D reply then finishes the task
	waitEvent(t, h.events, "task.done")
}

// TestTimerImagePolicy pins the timer rule: a RUN of timers carries a
// fresh screenshot only when the turn before the run started was a UI
// verb or /V; a run that follows speech (or nothing) gets none.
func TestTimerImagePolicy(t *testing.T) {
	// a UI verb before the timer -> the timer turn sees the screen
	h := newHarness(t, "\"clicking first\" /C 250 250\n", "\"waiting now\" /P 1\n", "\"done\" /D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("click then wait")
	waitRequestWith(t, h, "waiting now")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, r := range h.model.snapshot() {
			if strings.Contains(requestTexts(r), "waiting now") && countImages(r) == 1 {
				goto afterUI
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the timer run after a UI verb never received a screenshot")
afterUI:
	stop()

	// speech before the timer -> NO screenshot for the run
	h2 := newHarness(t, "\"just talking\"\n", "\"waiting now\" /P 1\n", "\"done\" /D\n")
	stop2 := runAgent(t, h2)
	defer stop2()
	h2.agent.Submit("talk then wait")
	waitRequestWith(t, h2, "waiting now")
	for _, r := range h2.model.snapshot() {
		if strings.Contains(requestTexts(r), "waiting now") && countImages(r) != 0 {
			t.Fatal("a timer run that followed speech received a screenshot — the run earns eyes only after UI//V")
		}
	}
	waitEvent(t, h2.events, "task.done")
}

// TestTimerPublishesWaiting pins the timer state: /P (and /W) publish
// task.waiting — a running timer is its own visible state, not a model
// phase.
func TestTimerPublishesWaiting(t *testing.T) {
	h := newHarness(t, "/P 2\n", "/D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("wait a bit then finish")
	waitEvent(t, h.events, "task.waiting")
	waitEvent(t, h.events, "task.done")
}

// TestModelPhasesPublished pins the phase split: processing before the
// request is in flight, thinking on the first byte — the two states the
// field report demanded be told apart.
func TestModelPhasesPublished(t *testing.T) {
	h := newHarness(t, "/D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("do the thing")
	ev := waitEvent(t, h.events, "model.phase")
	if v, ok := ev.(bus.ModelPhase); !ok || v.Phase != "processing" {
		t.Fatalf("first model phase = %#v, want processing", ev)
	}
	waitEvent(t, h.events, "task.done")
}

// TestHoldIsBounded pins the anti-hang rule: a stage-1 barge-in hold
// that never releases (a stalled mic stream) must NOT block a dispatch
// forever — after holdMax the turn proceeds. The unbounded hold was
// the mechanism behind a stuck "thinking" agent that did nothing.
func TestHoldIsBounded(t *testing.T) {
	h := newHarness(t, "/C 100 100\n", "/D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("click something")
	// hold and NEVER release it
	h.agent.Hold()
	start := time.Now()
	// the dispatch of the /C must complete within holdMax + margin even
	// though nothing releases the hold
	deadline := time.Now().Add(holdMax + 5*time.Second)
	for time.Now().Before(deadline) {
		if len(h.actor.strings()) > 0 {
			took := time.Since(start)
			if took < 2*time.Second {
				t.Fatalf("the dispatch ran after %v — it must wait out the hold first (testing for the hold semantics)", took)
			}
			t.Logf("dispatch proceeded after %v with the hold never released (bounded)", took)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the dispatch stayed blocked %v past the hold with no release — an unbounded hold hangs the agent", holdMax)
}
