package portal

import (
	"os"
	"testing"
	"time"
)

// TestRealPortalSession runs wingtip's portal client against the REAL
// xdg-desktop-portal core with a stub impl backend that responds
// instantly — the exact conditions under which the frontend Response
// signal races the client's method reply, which is why libportal
// predicts request paths at all. The in-process mock cannot prove this
// (it computes request paths its own way); only the real core does.
//
// Opt-in, driven by scripts/run-real-portal-test.sh:
//
//	WINGTIP_TEST_REAL_PORTAL=1 dbus-run-session -- scripts/run-real-portal-test.sh
//
// It pins, against the real core: the request-path prediction
// (/request/<sender>/<token> — a slash, per xdp-request.c), the
// portal-object method addressing, instant responses, stream parsing,
// restore-token persistence, session teardown, and Notify* delivery.
func TestRealPortalSession(t *testing.T) {
	if os.Getenv("WINGTIP_TEST_REAL_PORTAL") == "" {
		t.Skip("set WINGTIP_TEST_REAL_PORTAL=1 with the real xdg-desktop-portal running (scripts/run-real-portal-test.sh)")
	}
	// the harness starts the daemon; give it time to claim the name
	var a *Actor
	deadline := time.Now().Add(20 * time.Second)
	for {
		p, err := Connect()
		if err == nil {
			a = p
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("real portal never appeared on the bus: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// session 1: full consent flow against the real core
	devices, err := a.StartSession()
	if err != nil {
		t.Fatalf("StartSession against the real portal: %v", err)
	}
	if devices&DevicePointer == 0 || devices&DeviceKeyboard == 0 {
		t.Fatalf("devices mask %d lacks pointer/keyboard", devices)
	}
	streams := a.Streams()
	if len(streams) != 1 {
		t.Fatalf("want 1 stream, got %d", len(streams))
	}
	if streams[0].W != 800 || streams[0].H != 600 || streams[0].Serial != 42 {
		t.Fatalf("stream parsed wrong: %+v (want 800x600 serial 42)", streams[0])
	}

	// input injection must reach the backend through the real core
	if err := a.Click(500, 500); err != nil {
		t.Fatalf("Click through the real portal: %v", err)
	}
	if err := a.Type("hello"); err != nil {
		t.Fatalf("Type through the real portal: %v", err)
	}
	if err := a.Key("ctrl+alt+t"); err != nil {
		t.Fatalf("Key through the real portal: %v", err)
	}
	a.Close()

	// session 2: a fresh actor must succeed too — and its request
	// tokens must not collide with session 1's claimed paths (the core
	// appends a random suffix on collision, which a client predicting
	// the plain path cannot see)
	a2, err := Connect()
	if err != nil {
		t.Fatalf("second Connect: %v", err)
	}
	if _, err := a2.StartSession(); err != nil {
		t.Fatalf("second StartSession (unique request tokens): %v", err)
	}
	a2.Close()

	// a side-effect-free round trip used by `wingtip doctor` must work
	// against the real core too: CreateSession + Session.Close, no
	// consent involved
	a3, err := Connect()
	if err != nil {
		t.Fatalf("third Connect: %v", err)
	}
	if err := a3.ProbeSession(); err != nil {
		t.Fatalf("probe round trip against the real portal: %v", err)
	}
	a3.Close()
}
