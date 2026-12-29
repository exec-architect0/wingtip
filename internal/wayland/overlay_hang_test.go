package wayland

import (
	"strings"
	"testing"
	"time"
)

// TestOverlayInitialConfigureTimeout pins the real-world Plasma freeze:
// a compositor that accepts the layer surface but never sends its
// first configure must cost wingtip the tooltip within the bound —
// never hang startup with the chat front end unreached and SIGINT
// swallowed by an unbounded select. NewOverlay must return an error,
// clean up its objects, and leave the connection usable.
func TestOverlayInitialConfigureTimeout(t *testing.T) {
	m := startMockCompositor(t)
	m.mu.Lock()
	m.neverConfigure = true
	m.mu.Unlock()
	c, err := ConnectClient(m.Path())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Close()
	if !c.HasLayerShell() {
		t.Fatal("mock must advertise layer-shell for this test")
	}

	// shrink the bound for the test (production: 3 s)
	orig := overlayConfigureTimeout
	overlayConfigureTimeout = 250 * time.Millisecond
	defer func() { overlayConfigureTimeout = orig }()

	start := time.Now()
	_, err = NewOverlay(c)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("a never-configuring compositor must fail NewOverlay, not succeed")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("NewOverlay waited %v — the initial configure wait must be bounded (250 ms)", elapsed)
	}
	if !strings.Contains(err.Error(), "tooltip disabled") {
		t.Fatalf("the error must say the tooltip is disabled, not fatal: %v", err)
	}
	// the connection must still be fully usable: the cleanup destroyed
	// its objects; a round trip proves nothing was wedged
	if err := c.roundTrip(); err != nil {
		t.Fatalf("connection unusable after the timeout cleanup: %v", err)
	}
	// and a second overlay attempt on the same client must not panic on
	// the destroyed objects (it creates fresh ones)
	overlayConfigureTimeout = 100 * time.Millisecond
	_, err = NewOverlay(c)
	if err == nil || !strings.Contains(err.Error(), "tooltip disabled") {
		t.Fatalf("second attempt must fail cleanly too: %v", err)
	}
}
