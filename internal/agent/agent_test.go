package agent

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/exec-architect0/wingtip/internal/bus"
	"github.com/exec-architect0/wingtip/internal/llm"
)

// --- fakes --------------------------------------------------------------

type fakeModel struct {
	mu       sync.Mutex
	scripts  []string // normal-turn responses, consumed in order
	requests []llm.Request
	blocking bool // first call blocks until ctx.Done (simulates long inference)
	failing  bool // all calls error (non-ctx)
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

	if req.Reasoning {
		for _, m := range req.Messages {
			if strings.Contains(m.Text(), "Compress the task history") {
				return llm.Response{Text: "GOAL: the objective\nDONE: @C 1 1\nSTATE: something on screen\nOPEN: next steps"}, nil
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
		return llm.Response{Text: "@D\n"}, nil
	}
	resp := f.scripts[0]
	f.scripts = f.scripts[1:]
	return llm.Response{Text: resp}, nil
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
	mu     sync.Mutex
	frames []*Frame
	current *Frame
	calls  int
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

func (f *fakeActor) Click(x, y int) error          { f.rec("@C", x, y); return nil }
func (f *fakeActor) DoubleClick(x, y int) error    { f.rec("@2", x, y); return nil }
func (f *fakeActor) RightClick(x, y int) error     { f.rec("@R", x, y); return nil }
func (f *fakeActor) Move(x, y int) error           { f.rec("@M", x, y); return nil }
func (f *fakeActor) Drag(x1, y1, x2, y2 int) error { f.rec("@G", x1, y1, x2, y2); return nil }
func (f *fakeActor) Scroll(dx, dy int) error       { f.rec("@S", dx, dy); return nil }
func (f *fakeActor) Type(text string) error        { f.rec("@I " + text); return nil }
func (f *fakeActor) Key(combo string) error        { f.rec("@K " + combo); return nil }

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

func (f *fakeSpeaker) Say(s string)             { f.mu.Lock(); f.said = append(f.said, s); f.mu.Unlock() }
func (f *fakeSpeaker) SayUrgent(s string)       { f.mu.Lock(); f.urg = append(f.urg, s); f.mu.Unlock() }
func (f *fakeSpeaker) InterruptAndSay(s string) { f.mu.Lock(); f.intr = append(f.intr, s); f.mu.Unlock() }
func (f *fakeSpeaker) StopSpeaking()            { f.mu.Lock(); f.stop++; f.mu.Unlock() }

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
func (l *tlog) Println(v ...interface{})           { l.t.Log(fmt.Sprintln(v...)) }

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
		"\"opening the app\" @C 500 500\n",
		"\"typing now\" @I \"hello world\"\n",
		"\"all done\" @D\n",
	)
	stop := runAgent(t, h)
	defer stop()

	h.agent.Submit("open the app and type hello world")
	waitEvent(t, h.events, "task.done")

	calls := h.actor.strings()
	if len(calls) != 2 || calls[0] != "@C 500 500" || calls[1] != "@I hello world" {
		t.Fatalf("actor calls: %v", calls)
	}
	said, _, intr := h.speak.snap()
	if len(said) != 2 {
		t.Fatalf("speech: %v", said)
	}
	if len(intr) == 0 || !strings.Contains(intr[0], "all done") {
		t.Fatalf("completion speech: %v", intr)
	}
	if n := countImages(h.model.requestAt(0)); n != 1 {
		t.Fatalf("first request should carry 1 image, got %d", n)
	}
	if !strings.Contains(requestTexts(h.model.requestAt(0)), "open the app and type hello world") {
		t.Fatal("objective missing from first request")
	}
}

func TestUnchangedFrameNotResent(t *testing.T) {
	h := newHarness(t, "@C 100 100\n", "@S 0 100\n", "@D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("scroll test")
	waitEvent(t, h.events, "task.done")

	req := h.model.requestAt(1)
	last := req.Messages[len(req.Messages)-1]
	if last.Text() != "[screen unchanged]" {
		t.Fatalf("second turn should send the unchanged marker, got %q", last.Text())
	}
	if n := countImages(req); n != 1 { // only the first turn's image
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
	h := newHarness(t, "@C 500 500\n", "@C 500 500\n", "@D\n")
	h.cap.set(frameA)
	h.cap.push(frameA) // turn-1 capture
	h.cap.push(frameB) // pre-click fresh capture (target changed → cancel)
	h.cap.push(frameB) // turn-2 capture
	h.cap.push(frameB) // turn-2 settle
	h.cap.push(frameB) // turn-2 pre-click fresh capture (matches seen frame)
	h.cap.set(frameB)

	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("click the button")
	waitEvent(t, h.events, "task.done")

	clicks := 0
	for _, c := range h.actor.strings() {
		if c == "@C 500 500" {
			clicks++
		}
	}
	if clicks != 1 {
		t.Fatalf("want exactly 1 executed click, got %d (%v)", clicks, h.actor.strings())
	}
	if !strings.Contains(requestTexts(h.model.requestAt(1)), "the click was cancelled") {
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
	h := newHarness(t, "@D\n")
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
	h := newHarness(t, "@W 30\n", "@D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("wait for change")
	time.Sleep(300 * time.Millisecond) // let @W start
	start := time.Now()
	h.agent.Interrupt("nevermind")
	waitEvent(t, h.events, "task.done")
	if time.Since(start) > 3*time.Second {
		t.Fatal("@W did not wake immediately on interrupt")
	}
	if !strings.Contains(requestTexts(h.model.requestAt(1)), "[watch interrupted by user]") {
		t.Fatalf("watch interrupt note missing: %q", requestTexts(h.model.requestAt(1)))
	}
}

func TestWatchTimesOut(t *testing.T) {
	h := newHarness(t, "@W 1\n", "@D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("wait briefly")
	waitEvent(t, h.events, "task.done")
	if !strings.Contains(requestTexts(h.model.requestAt(1)), "[watch: 1s timeout") {
		t.Fatalf("watch timeout note missing: %q", requestTexts(h.model.requestAt(1)))
	}
}

func TestCompactionFiresOnce(t *testing.T) {
	h := newHarness(t, "@C 1 1\n", "@D\n")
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

func TestAskCardAnswered(t *testing.T) {
	h := newHarness(t, "@Q \"which site?\" \"reddit\" \"hn\"\n", "@D\n")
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
	h := newHarness(t, "@X \"df -h\"\n", "@D\n")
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
	h := newHarness(t, "@D\n")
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
	h := newHarness(t, "@C 100 100\n", "@C 100 100\n", "@C 100 100\n", "@D\n")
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
	h := newHarness(t, "@D\n")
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
	h := newHarness(t, "\"finished everything\" @D\n")
	stop := runAgent(t, h)
	defer stop()
	h.agent.Submit("quick task")
	waitEvent(t, h.events, "task.done")
	_, _, intr := h.speak.snap()
	if len(intr) != 1 || !strings.Contains(intr[0], "finished everything") {
		t.Fatalf("@D must interrupt TTS and speak the completion line: %v", intr)
	}
}
