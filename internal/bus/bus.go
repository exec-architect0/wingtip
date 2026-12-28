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
