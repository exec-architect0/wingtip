package main

import (
	"sync/atomic"
	"testing"
	"time"
)

// TestRelayTakeoverCorrelatesSelfInput pins the fix for the "clicking
// the window pauses the agent. why?" report: a raw input event whose
// twin landed on wingtip's OWN window is interaction, not a desktop
// grab — the guard must NOT pause. A raw event with no window click
// under it is a real grab — the guard MUST pause.
func TestRelayTakeoverCorrelatesSelfInput(t *testing.T) {
	// 1. a click on our own window: the GUI timestamps it as the evdev
	// event arrives, so by the time the relay looks (after the settle
	// sleep) the timestamp is recent
	recent := time.Now().Add(-30 * time.Millisecond)
	events := make(chan struct{}, 2)
	var pauses atomic.Int32
	ag := &spyPauser{pauses: &pauses}
	self := func() (time.Time, bool) { return recent, true }
	go relayTakeover(events, ag, self)
	events <- struct{}{}
	deadline := time.After(2 * time.Second)
	for {
		if pauses.Load() == 0 && reachedEnd(deadline) {
			break
		}
		if pauses.Load() > 0 {
			t.Fatal("a click on wingtip's own window paused the agent — the correlation filter is broken")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 2. a real desktop grab: no self-input timestamp anywhere near it
	stale := time.Now().Add(-10 * time.Second)
	events2 := make(chan struct{}, 2)
	var pauses2 atomic.Int32
	ag2 := &spyPauser{pauses: &pauses2}
	self2 := func() (time.Time, bool) { return stale, true }
	go relayTakeover(events2, ag2, self2)
	events2 <- struct{}{}
	for {
		if pauses2.Load() > 0 {
			break
		}
		if reachedEnd(deadline) {
			t.Fatal("a real desktop grab did not pause the agent")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// 3. no self-input source at all (terminal front end): every raw event
// pauses, exactly like the old behavior.
func TestRelayTakeoverNoSource(t *testing.T) {
	events := make(chan struct{}, 2)
	var pauses atomic.Int32
	go relayTakeover(events, &spyPauser{pauses: &pauses}, nil)
	events <- struct{}{}
	deadline := time.After(2 * time.Second)
	for {
		if pauses.Load() > 0 {
			return
		}
		if reachedEnd(deadline) {
			t.Fatal("without a self-input source every raw event must pause")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func reachedEnd(d <-chan time.Time) bool {
	select {
	case <-d:
		return true
	default:
		return false
	}
}

type spyPauser struct{ pauses *atomic.Int32 }

func (s *spyPauser) Pause() { s.pauses.Add(1) }
