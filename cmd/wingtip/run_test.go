package main

import (
	"context"
	"testing"
	"time"
)

// TestExitWatchdogForcesAfterGrace pins the Ctrl+C guarantee: when the
// run context is cancelled and shutdown does NOT finish within the
// grace period (a backend wedged in a call that never selects on the
// context), the watchdog must fire the force-exit path — exactly the
// "I hit Ctrl+C and nothing happened" failure from the real desktop.
func TestExitWatchdogForcesAfterGrace(t *testing.T) {
	forced := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	_ = armExitWatchdog(ctx, 50*time.Millisecond, func(msg string) {
		forced <- msg
	})
	cancel()
	select {
	case msg := <-forced:
		if msg == "" {
			t.Fatal("force message must say why")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watchdog never forced the exit after the grace period")
	}
}

// TestExitWatchdogSilentOnCleanShutdown: a normal return (disarm)
// before the grace period must never fire the force path.
func TestExitWatchdogSilentOnCleanShutdown(t *testing.T) {
	forced := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	disarm := armExitWatchdog(ctx, 50*time.Millisecond, func(msg string) {
		forced <- msg
	})
	cancel()
	time.Sleep(10 * time.Millisecond) // interrupt logged, shutdown begins
	disarm()                          // clean shutdown finished in time
	select {
	case msg := <-forced:
		t.Fatalf("watchdog fired on a clean shutdown: %s", msg)
	case <-time.After(200 * time.Millisecond):
	}
}

// TestExitWatchdogNoInterruptNoFire: without an interrupt the watchdog
// stays silent for the whole run.
func TestExitWatchdogNoInterruptNoFire(t *testing.T) {
	forced := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = armExitWatchdog(ctx, 50*time.Millisecond, func(msg string) { forced <- msg })
	select {
	case msg := <-forced:
		t.Fatalf("watchdog fired without any interrupt: %s", msg)
	case <-time.After(200 * time.Millisecond):
	}
}
