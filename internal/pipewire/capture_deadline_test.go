//go:build desktop

package pipewire

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/exec-architect0/wingtip/internal/agent"
)

// The r9 field report: a screen source whose data loop died (an SPA
// teardown assertion kills the videotestsrc adapter mid-run) never
// fires the grab's own timeout — pw_capture_grab parked FOREVER in
// cgo, the agent's capture retry never got control back, and the chat
// showed "processing/thinking <climbing seconds>" with zero trace: the
// exact "thinking infinitely" the user reported. The grab must be
// bounded by a HARD deadline on OUR side, the source must be poisoned
// after a miss, and a poisoned or busy capture must fail FAST — never
// queue behind a possibly-dead grab.
func TestCaptureBoundedOnDeadSource(t *testing.T) {
	defer func(d, f time.Duration) { hardGrabBound, firstGrabBound = d, f }(hardGrabBound, firstGrabBound)
	hardGrabBound, firstGrabBound = 120*time.Millisecond, 120*time.Millisecond

	cap := &Capture{}
	cap.gotFrame.Store(true)
	release := make(chan struct{})
	cap.grabHook = func() (*agent.Frame, error) {
		<-release // the dead source: the grab never comes back
		return nil, context.Canceled
	}

	start := time.Now()
	_, err := cap.Capture(context.Background())
	if err == nil || !strings.Contains(err.Error(), "stopped delivering frames") {
		t.Fatalf("a grab past the hard deadline must fail with the dead-source error, got %v", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("the bound did not bound: %s", took)
	}
	// the source is poisoned: every later capture fails FAST
	start = time.Now()
	if _, err := cap.Capture(context.Background()); err == nil || !strings.Contains(err.Error(), "stopped delivering frames") {
		t.Fatalf("a poisoned capture must fail fast with the dead-source error, got %v", err)
	}
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Fatalf("a poisoned capture must not wait, took %s", took)
	}
	close(release) // let the parked helper goroutine finish and unlock
}

// A capture whose previous grab is still parked (dead source, helper
// goroutine holding opMu) must refuse to queue: fail fast with a
// distinct error instead of hanging the caller behind it.
func TestCaptureNeverQueuesBehindParkedGrab(t *testing.T) {
	cap := &Capture{}
	cap.opMu.Lock() // simulate the parked grab
	defer cap.opMu.Unlock()
	start := time.Now()
	_, err := cap.Capture(context.Background())
	if err == nil || !strings.Contains(err.Error(), "previous grab never returned") {
		t.Fatalf("want the parked-grab refusal, got %v", err)
	}
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Fatalf("the refusal must be immediate, took %s", took)
	}
}

// Close must not hang behind a parked grab either — the r9 exit path:
// a dead source at shutdown would wait forever on opMu and the
// process would never exit.
func TestCloseNeverBlocksBehindParkedGrab(t *testing.T) {
	cap := &Capture{}
	cap.opMu.Lock() // simulate the parked grab
	defer cap.opMu.Unlock()
	done := make(chan struct{})
	go func() { cap.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Close hung behind a parked grab")
	}
	if !cap.closed.Load() {
		t.Fatal("Close must mark the capture closed even when the free is skipped")
	}
}

// A healthy grab must sail straight through the wrapper: result on the
// channel path, gotFrame set, no interference from the deadline.
func TestCaptureHealthyPathThroughWrapper(t *testing.T) {
	cap := &Capture{}
	fr := &agent.Frame{W: 4, H: 4}
	cap.grabHook = func() (*agent.Frame, error) { return fr, nil }
	got, err := cap.Capture(context.Background())
	if err != nil || got != fr {
		t.Fatalf("healthy grab broken: %v %v", got, err)
	}
	if !cap.gotFrame.Load() {
		t.Fatal("gotFrame must be set after a successful grab")
	}
	// a second grab: same result, no deadlock
	got2, err2 := cap.Capture(context.Background())
	if err2 != nil || got2 != fr {
		t.Fatalf("second healthy grab broken: %v %v", got2, err2)
	}
}
