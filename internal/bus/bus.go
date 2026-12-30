// Package bus is wingtip's typed pub/sub used to surface task progress to
// the UI (pill checklist, chat, confirmations) without coupling.
package bus

import "sync"

// Event is any task event published by the agent.
type Event interface {
	Kind() string
}

// TaskStarted signals a new task objective.
type TaskStarted struct{ Objective string }

func (TaskStarted) Kind() string { return "task.started" }

// StepDone signals one executed action.
type StepDone struct {
	Index    int
	Action   string
	Speech   string
	Executed bool
}

func (StepDone) Kind() string { return "task.step" }

// TaskDone signals a finished task.
type TaskDone struct {
	Objective string
	Summary   string
}

func (TaskDone) Kind() string { return "task.done" }

// TaskFailed signals a failed task.
type TaskFailed struct{ Reason string }

func (TaskFailed) Kind() string { return "task.failed" }

// Paused signals the takeover guard tripped.
type Paused struct{}

func (Paused) Kind() string { return "task.paused" }

// Resumed signals user resumed after takeover.
type Resumed struct{}

func (Resumed) Kind() string { return "task.resumed" }

// Bus is a minimal fan-out event bus.
type Bus struct {
	mu   sync.Mutex
	subs []chan Event
}

// New creates a bus.
func New() *Bus { return &Bus{} }

// Subscribe returns a buffered channel of events plus a cancel func.
func (b *Bus) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, 64)
	b.mu.Lock()
	b.subs = append(b.subs, ch)
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		for i, c := range b.subs {
			if c == ch {
				b.subs = append(b.subs[:i], b.subs[i+1:]...)
				close(ch)
				return
			}
		}
	}
}

// Publish fans an event out to subscribers (non-blocking; slow
// subscribers must not stall the agent). Sending and unsubscribing are
// both critical sections under the same mutex, so a cancelled subscriber
// is never sent to after close.
func (b *Bus) Publish(e Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, ch := range b.subs {
		select {
		case ch <- e:
		default: // drop for slow consumer
		}
	}
}

// Said is one line of model speech from a parsed reply. Published the
// moment a reply parses — this is the agent's REPLY channel, and before
// it existed a speech-only answer ("yes I can see your screen") was
// visible only as a 2.5 s tooltip near the cursor: to a user reading
// the chat, the agent answered with silence.
type Said struct{ Text string }

func (Said) Kind() string { return "task.said" }

// TurnStarted signals one model turn is in flight (capture done, the
// request sent). A UI shows "thinking…" from here until the next
// event; without it a slow local VLM looks exactly like a dead app.
type TurnStarted struct{}

func (TurnStarted) Kind() string { return "turn.started" }

// Notice is a non-speech status the user should see in the chat:
// retries, protocol errors, loop guards, compaction. All of these were
// once silent — a small model whose replies failed to parse retried
// three times with the chat showing NOTHING between "task started"
// and "task failed".
type Notice struct{ Text string }

func (Notice) Kind() string { return "task.notice" }

// UserSteered is user words that arrived while a task was already
// running (or paused): they steer it. Before this event existed those
// words were appended straight into the task transcript with no
// signal to any front end — the field report read "the cli keeps
// showing what i say using mic, but neither bot response nor anything
// really shows up in the ui". Every word a user says must appear in
// the conversation.
type UserSteered struct{ Text string }

func (UserSteered) Kind() string { return "user.steered" }

// Stopped signals the user stopped the running task (Stop button,
// :stop). It must reach the UIs: without it a stopped task left the
// chat with no verdict at all.
type Stopped struct{}

func (Stopped) Kind() string { return "task.stopped" }

// ModelPhase is the live phase of the model roundtrip. "processing" =
// the request is in flight and no byte has come back yet: the server is
// digesting the prompt and the screenshot (prefill). "thinking" = the
// first content byte arrived: the model is actually generating. Before
// this event existed both halves looked identical from outside — a
// multi-minute CPU prefill was indistinguishable from reasoning, and
// the user's field report read "WHY IS IT THINKING" about a state that
// was not thinking at all.
type ModelPhase struct{ Phase string } // "processing" | "thinking"

func (ModelPhase) Kind() string { return "model.phase" }

// Waiting signals the agent is inside a timer action (/W waits for the
// screen to change, /P sleeps) — a distinct state from the model
// phases, with its own elapsed clock in the UI.
type Waiting struct{ Label string }

func (Waiting) Kind() string { return "task.waiting" }
