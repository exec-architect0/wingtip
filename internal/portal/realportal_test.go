package portal

import (
	"os"
	"strings"
	"testing"
	"time"
)

// scenario is the stub backend's behavior for this run, set by
// scripts/run-real-portal-test.sh (WINGTIP_TEST_STUB_MODE). A backend
// that only answers instantly and happily can never expose the failure
// modes of real desktop portals — each scenario below was a real
// user-visible failure or is one waiting to happen.
func scenario() string {
	if m := os.Getenv("WINGTIP_TEST_STUB_MODE"); m != "" {
		return m
	}
	return "full"
}

// waitForPortal connects once the real portal claims its bus name.
func waitForPortal(t *testing.T) *Actor {
	t.Helper()
	var a *Actor
	// generous: a core restarted by bus activation after a crash can
	// sit out systemd's crash-loop rate limit before it comes back
	deadline := time.Now().Add(60 * time.Second)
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
	return a
}

// TestRealPortalSession runs wingtip's portal client against the REAL
// xdg-desktop-portal core, one scenario per invocation (the harness
// loops). It pins, against the real core: the request-path prediction,
// portal-object method addressing, instant AND delayed responses
// (dialog latency racing the method reply), denial, backend crashes
// mid-Start with recovery through the minimal input-only flow, missing
// ScreenCast, source-selection failure, stream parsing, restore-token
// persistence, session teardown, and Notify* delivery.
func TestRealPortalSession(t *testing.T) {
	if os.Getenv("WINGTIP_TEST_REAL_PORTAL") == "" {
		t.Skip("set WINGTIP_TEST_REAL_PORTAL=1 with the real xdg-desktop-portal running (scripts/run-real-portal-test.sh)")
	}
	// keep failure-path waits bounded in tests (production: 120s)
	requestTimeout = 5 * time.Second
	defer func() { requestTimeout = 120 * time.Second }()

	switch scenario() {
	case "full":
		scenarioFull(t)
	case "slow":
		scenarioSlowDialog(t)
	case "deny":
		scenarioDenial(t)
	case "crash":
		scenarioBackendCrash(t)
	case "failsel":
		scenarioSelectSourcesFailed(t)
	case "nosc":
		scenarioNoScreenCast(t)
	case "corekill":
		scenarioCoreDied(t)
	default:
		t.Fatalf("unknown scenario %q", scenario())
	}
}

// scenarioFull: the happy path — combined session with devices AND
// streams, live input injection, restore-token persistence, a second
// session (unique tokens), and the side-effect-free probe.
func scenarioFull(t *testing.T) {
	a := waitForPortal(t)
	devices, err := a.StartSession()
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if devices&DevicePointer == 0 || devices&DeviceKeyboard == 0 {
		t.Fatalf("devices mask %d lacks pointer/keyboard", devices)
	}
	streams := a.Streams()
	if len(streams) != 1 || streams[0].W != 800 || streams[0].H != 600 || streams[0].Serial != 42 {
		t.Fatalf("streams: %+v (want one 800x600 serial 42)", streams)
	}
	if err := a.Click(500, 500); err != nil {
		t.Fatalf("Click: %v", err)
	}
	if err := a.Type("hello"); err != nil {
		t.Fatalf("Type: %v", err)
	}
	if err := a.Key("ctrl+alt+t"); err != nil {
		t.Fatalf("Key: %v", err)
	}
	a.Close()

	// the saved restore token must be the UUID the backend issued
	if tok := savedToken(); !isUUIDToken(tok) {
		t.Fatalf("restore token not persisted as UUID: %q", tok)
	}
	// second session: request tokens must not collide with the first's
	a2 := waitForPortal(t)
	if _, err := a2.StartSession(); err != nil {
		t.Fatalf("second StartSession (unique request tokens): %v", err)
	}
	a2.Close()

	// doctor's probe round trip
	a3 := waitForPortal(t)
	if err := a3.ProbeSession(); err != nil {
		t.Fatalf("probe: %v", err)
	}
	a3.Close()
}

// scenarioSlowDialog: Start answers after 3 seconds — the Response
// signal lands LONG after the method reply. The client must wait on
// the predicted request path, not give up or misattribute.
func scenarioSlowDialog(t *testing.T) {
	a := waitForPortal(t)
	start := time.Now()
	devices, err := a.StartSession()
	if err != nil {
		t.Fatalf("StartSession with a slow dialog: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 2*time.Second {
		t.Fatalf("dialog was not actually slow: %v", elapsed)
	}
	if devices&DevicePointer == 0 {
		t.Fatalf("devices mask %d lacks pointer", devices)
	}
	a.Close()
}

// scenarioDenial: the user refuses the dialog. The error must say so,
// be classified as a user denial (never retried — a retry just spams
// another dialog), and the session must close.
func scenarioDenial(t *testing.T) {
	a := waitForPortal(t)
	_, err := a.StartSession()
	if err == nil {
		a.Close()
		t.Fatal("denied consent must fail the session")
	}
	if !IsUserDenial(err) {
		t.Fatalf("denial not classified: %v", err)
	}
	if IsRetryableFailure(err) {
		t.Fatalf("a user denial must never be retried: %v", err)
	}
	if !strings.Contains(err.Error(), "denied") {
		t.Fatalf("error must say the dialog was denied: %v", err)
	}
	a.Close()
}

// scenarioBackendCrash: the backend DIES mid-Start (the real-world
// "Remote peer disconnected" family). The full session must fail with
// a retryable error — and the documented recovery (fresh connection,
// minimal input-only flow) must succeed against the restarted backend
// and yield a working input-only session.
func scenarioBackendCrash(t *testing.T) {
	a := waitForPortal(t)
	_, err := a.StartSession()
	if err == nil {
		a.Close()
		t.Fatal("StartSession must fail when the backend crashes mid-Start")
	}
	if !IsRetryableFailure(err) {
		t.Fatalf("backend crash not retryable-classified: %v", err)
	}
	if IsUserDenial(err) {
		t.Fatalf("backend crash misread as user denial: %v", err)
	}
	a.Close()

	// the recovery path, exactly as waylandInput runs it: fresh
	// connection (bus activation restarts the backend), minimal flow
	time.Sleep(500 * time.Millisecond) // let the harness restart the stub
	a2 := waitForPortal(t)
	devices, err := a2.StartSessionInputOnly()
	if err != nil {
		t.Fatalf("input-only recovery after backend crash: %v", err)
	}
	if devices&DevicePointer == 0 || devices&DeviceKeyboard == 0 {
		t.Fatalf("recovery devices mask %d lacks pointer/keyboard", devices)
	}
	if streams := a2.Streams(); len(streams) != 0 {
		t.Fatalf("input-only session must have no streams: %+v", streams)
	}
	// NOT the logical center: a center click's relative delta is (0,0)
	// and proves nothing — (300,200) forces a real delta through the
	// relative-motion path
	if err := a2.Click(300, 200); err != nil {
		t.Fatalf("Click after recovery: %v", err)
	}
	a2.Close()
}

// scenarioSelectSourcesFailed: source selection is refused. The
// combined Start still succeeds (the backend answers Start without
// streams), and the session is usable input-only — the degradation
// must not lose the input devices.
func scenarioSelectSourcesFailed(t *testing.T) {
	a := waitForPortal(t)
	devices, err := a.StartSession()
	if err != nil {
		t.Fatalf("StartSession with failed source selection: %v", err)
	}
	if devices&DevicePointer == 0 {
		t.Fatalf("input devices lost when sources failed: %d", devices)
	}
	// the degradation itself: failed source selection must leave the
	// session stream-less (a phantom-stream regression passed this
	// scenario untouched before this assert existed)
	if streams := a.Streams(); len(streams) != 0 {
		t.Fatalf("failed source selection must degrade to input-only, got streams: %+v", streams)
	}
	if err := a.Click(300, 200); err != nil {
		t.Fatalf("Click on the degraded session: %v", err)
	}
	a.Close()
}

// scenarioNoScreenCast: a portal without any ScreenCast interface
// (RemoteDesktop-only). The full flow must still deliver a session —
// SelectSources failures are non-fatal, and input-only is a fully
// functional configuration on Wayland (capture uses the compositor
// protocols).
func scenarioNoScreenCast(t *testing.T) {
	a := waitForPortal(t)
	devices, err := a.StartSession()
	if err != nil {
		t.Fatalf("StartSession without ScreenCast: %v", err)
	}
	if devices&DevicePointer == 0 || devices&DeviceKeyboard == 0 {
		t.Fatalf("devices mask %d lacks pointer/keyboard", devices)
	}
	if streams := a.Streams(); len(streams) != 0 {
		t.Fatalf("a RemoteDesktop-only portal must yield a stream-less session: %+v", streams)
	}
	if err := a.Click(300, 200); err != nil {
		t.Fatalf("Click without ScreenCast: %v", err)
	}
	a.Close()
}

// scenarioCoreDied: the CORE portal is killed as it forwards Start.
// The client must fail fast with a retryable transport error — never
// hang for the production timeout.
func scenarioCoreDied(t *testing.T) {
	a := waitForPortal(t)
	start := time.Now()
	_, err := a.StartSession()
	elapsed := time.Since(start)
	if err == nil {
		a.Close()
		t.Fatal("StartSession must fail when the core dies mid-call")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("client took %v after the core died — the owner watch must fail fast, not near the %v timeout", elapsed, requestTimeout)
	}
	if !IsRetryableFailure(err) {
		t.Fatalf("core death not retryable-classified: %v", err)
	}
	a.Close()
}
