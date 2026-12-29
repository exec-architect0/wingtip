package portal

import (
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// mockPortal implements the RemoteDesktop (and ScreenCast SelectSources)
// portal interfaces on the SESSION bus for tests. Started only when a
// session bus is available (dbus-run-session in CI).
type mockPortal struct {
	mu sync.Mutex

	sessions       map[dbus.ObjectPath]chan *dbus.Signal
	requestN       int
	lastNotify     string
	lastNotifyArgs []any
	pwFiles        []*os.File
	closed         int
	noStreams      bool // a partial grant: devices, no screen
	hangPWR        bool // OpenPipeWireRemote never replies (the KDE stall)
}

const mockBusName = "org.freedesktop.portal.Desktop"

func (m *mockPortal) export(conn *dbus.Conn) error {
	m.sessions = map[dbus.ObjectPath]chan *dbus.Signal{}
	if err := conn.Export(m, portalPath, ifaceRemote); err != nil {
		return err
	}
	if err := conn.Export(m, portalPath, ifaceCast); err != nil {
		return err
	}
	// every REAL portal core implements Properties; the mock not doing
	// so made each Connect burn its full 5 s interface-readiness window
	// (the mock answering Peer.Ping but never the version probe)
	if err := conn.Export(mockProperties{}, portalPath, "org.freedesktop.DBus.Properties"); err != nil {
		return err
	}
	_, err := conn.RequestName(mockBusName, dbus.NameFlagReplaceExisting)
	return err
}

// mockProperties answers the client's interface probes exactly like a
// real portal: RemoteDesktop/ScreenCast version 2.
type mockProperties struct{}

func (mockProperties) Get(iface, prop string) (dbus.Variant, *dbus.Error) {
	if strings.HasSuffix(prop, "version") {
		return dbus.MakeVariant(uint32(2)), nil
	}
	return dbus.Variant{}, dbus.NewError("org.freedesktop.DBus.Error.InvalidArgs", []any{"no such property " + prop})
}

func (mockProperties) GetAll(iface string) (map[string]dbus.Variant, *dbus.Error) {
	return map[string]dbus.Variant{"version": dbus.MakeVariant(uint32(2))}, nil
}

func (mockProperties) Set(iface, prop string, val dbus.Variant) *dbus.Error {
	return dbus.NewError("org.freedesktop.DBus.Error.InvalidArgs", []any{"read-only"})
}

// mockSession implements org.freedesktop.portal.Session: the ONE
// interface real portals export on the session object path.
type mockSession struct{ m *mockPortal }

func (s *mockSession) Close() *dbus.Error {
	s.m.mu.Lock()
	s.m.closed++
	s.m.mu.Unlock()
	return nil
}

// CreateSession returns a request handle; the response carries the
// session handle.
func (m *mockPortal) CreateSession(options map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	m.mu.Lock()
	m.requestN++
	n := m.requestN
	m.mu.Unlock()
	handle := dbus.ObjectPath("/org/freedesktop/portal/desktop/request/mock" + itoa(n))
	go func() {
		session := dbus.ObjectPath("/org/freedesktop/portal/desktop/session/mock" + itoa(n))
		// the session object exports ONLY org.freedesktop.portal.Session
		// — exactly like a real xdg-desktop-portal (a mock that
		// re-exported the portal interfaces here once hid a client bug
		// that addressed every session method to the session path)
		if emitConn != nil {
			_ = emitConn.Export(&mockSession{m: m}, session, "org.freedesktop.portal.Session")
		}
		// the REAL core sends session_handle as a string variant
		// (g_variant_new_string), not an object path — the mock must
		// mirror the real wire, not the client's assumption
		m.emitResponse(handle, 0, map[string]dbus.Variant{
			"session_handle": dbus.MakeVariant(string(session)),
		})
	}()
	return handle, nil
}

// SelectDevices acknowledges.
func (m *mockPortal) SelectDevices(session dbus.ObjectPath, options map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	m.mu.Lock()
	m.requestN++
	n := m.requestN
	m.mu.Unlock()
	handle := dbus.ObjectPath("/org/freedesktop/portal/desktop/request/mock" + itoa(n))
	go m.emitResponse(handle, 0, map[string]dbus.Variant{})
	return handle, nil
}

// SelectSources acknowledges (ScreenCast interface).
func (m *mockPortal) SelectSources(session dbus.ObjectPath, options map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	m.mu.Lock()
	m.requestN++
	n := m.requestN
	m.mu.Unlock()
	handle := dbus.ObjectPath("/org/freedesktop/portal/desktop/request/mock" + itoa(n))
	go m.emitResponse(handle, 0, map[string]dbus.Variant{})
	return handle, nil
}

// mockStreamTuple is the wire form of one ScreenCast stream entry.
type mockStreamTuple struct {
	NodeID uint32
	Props  map[string]dbus.Variant
}

func mockPairVariant(x, y int32) dbus.Variant {
	return dbus.MakeVariantWithSignature(mockPair{X: x, Y: y}, dbus.ParseSignatureMust("(ii)"))
}

type mockPair struct {
	X, Y int32
}

// Start returns devices + a restore token + one monitor stream.
func (m *mockPortal) Start(session dbus.ObjectPath, parent string, options map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	m.mu.Lock()
	m.requestN++
	n := m.requestN
	m.mu.Unlock()
	handle := dbus.ObjectPath("/org/freedesktop/portal/desktop/request/mock" + itoa(n))
	streams := dbus.MakeVariantWithSignature([]mockStreamTuple{{
		NodeID: 42,
		Props: map[string]dbus.Variant{
			"position":        mockPairVariant(0, 0),
			"size":            mockPairVariant(2560, 1440),
			"source_type":     dbus.MakeVariant(uint32(1)),
			"pipewire-serial": dbus.MakeVariant(uint64(1234)),
		},
	}}, dbus.ParseSignatureMust("a(ua{sv})"))
	results := map[string]dbus.Variant{
		"devices":       dbus.MakeVariant(uint32(DeviceKeyboard | DevicePointer)),
		"restore_token": dbus.MakeVariant("mock-restore-token-42"),
	}
	m.mu.Lock()
	noStreams := m.noStreams
	m.mu.Unlock()
	if !noStreams {
		results["streams"] = streams
	}
	go m.emitResponse(handle, 0, results)
	return handle, nil
}

// OpenPipeWireRemote hands out a live fd (a pipe end stands in for the
// portal's private PipeWire socket).
func (m *mockPortal) OpenPipeWireRemote(session dbus.ObjectPath, options map[string]dbus.Variant) (dbus.UnixFD, *dbus.Error) {
	m.mu.Lock()
	hang := m.hangPWR
	m.mu.Unlock()
	if hang {
		// the real-world stall: xdg-desktop-portal-kde sometimes never
		// answers this call after consent. The client MUST come back
		// on its own deadline — this sleep only needs to outlive the
		// test's 500 ms deadline. Should the client (wrongly) wait it
		// out, hand back an ERROR, never a bogus fd.
		time.Sleep(3 * time.Second)
		return 0, dbus.NewError("org.freedesktop.portal.Error.Failed",
			[]any{"handover finally failed"})
	}
	f, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return 0, dbus.MakeFailedError(err)
	}
	m.pwFiles = append(m.pwFiles, f) // keep the fd alive past the reply
	return dbus.UnixFD(f.Fd()), nil
}

// Notify* record calls.

func (m *mockPortal) NotifyPointerMotionAbsolute(session dbus.ObjectPath, opts map[string]dbus.Variant, stream uint32, x, y float64) *dbus.Error {
	m.recordNotify("MotionAbsolute", session, stream, x, y)
	return nil
}

func (m *mockPortal) NotifyPointerButton(session dbus.ObjectPath, opts map[string]dbus.Variant, button int32, state uint32) *dbus.Error {
	m.recordNotify("PointerButton", session, button, state)
	return nil
}

func (m *mockPortal) NotifyKeyboardKeycode(session dbus.ObjectPath, opts map[string]dbus.Variant, keycode int32, state uint32) *dbus.Error {
	m.recordNotify("Keycode", session, keycode, state)
	return nil
}

func (m *mockPortal) NotifyPointerAxis(session dbus.ObjectPath, opts map[string]dbus.Variant, dx, dy float64) *dbus.Error {
	m.recordNotify("PointerAxis", session, dx, dy)
	return nil
}

func (m *mockPortal) NotifyPointerAxisDiscrete(session dbus.ObjectPath, opts map[string]dbus.Variant, axis uint32, steps int32) *dbus.Error {
	m.recordNotify("AxisDiscrete", session, axis, steps)
	return nil
}

func (m *mockPortal) emitResponse(handle dbus.ObjectPath, code uint32, results map[string]dbus.Variant) {
	// find the connection through the exported object: tests provide it
	if emitConn == nil {
		return
	}
	_ = emitConn.Emit(handle, ifaceRequest+".Response", code, results)
}

var emitConn *dbus.Conn

func (m *mockPortal) recordNotify(method string, session dbus.ObjectPath, args ...any) {
	if recordNotifyHook != nil {
		recordNotifyHook(method, args...)
		return
	}
	m.mu.Lock()
	m.lastNotify = method
	m.lastNotifyArgs = args
	m.mu.Unlock()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	s := ""
	for n > 0 {
		s = string(rune('0'+n%10)) + s
		n /= 10
	}
	return s
}

// TestPartialGrantNeverPersistsToken pins the self-healing rule with
// the in-process mock: a Start that grants devices but no streams must
// leave no stored restore token (and clear one), because auto-restoring
// an input-only grant would wedge portal capture forever — the exact
// real-world report that motivated it.
func TestPartialGrantNeverPersistsToken(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	saveToken("12345678-1234-1234-1234-123456789abc") // a stale grant to clear

	if emitConn == nil {
		t.Skip("no session bus")
	}
	mock := &mockPortal{noStreams: true}
	if err := mock.export(emitConn); err != nil {
		t.Skipf("no session bus: %v", err)
	}
	a, err := Connect()
	if err != nil {
		t.Skipf("portal unreachable: %v", err)
	}
	defer a.Close()
	if _, err := a.StartSession(); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if streams := a.Streams(); len(streams) != 0 {
		t.Fatalf("mock was set to grant no streams: %+v", streams)
	}
	if tok := savedToken(); tok != "" {
		t.Fatalf("input-only grant persisted token %q — it would auto-restore 'no screen' on every future run", tok)
	}
}

// TestOpenPipeWireRemoteBoundedOnHangingBackend pins the fix for the
// real-desktop freeze: a portal that never answers the PipeWire
// handover (the known xdg-desktop-portal-kde stall) must yield a
// STAGED, actionable error within the deadline — never a silent hang
// with a dead Ctrl+C.
func TestOpenPipeWireRemoteBoundedOnHangingBackend(t *testing.T) {
	if emitConn == nil {
		t.Skip("no session bus")
	}
	mock := &mockPortal{hangPWR: true}
	if err := mock.export(emitConn); err != nil {
		t.Skipf("no session bus: %v", err)
	}
	a, err := Connect()
	if err != nil {
		t.Skipf("portal unreachable: %v", err)
	}
	defer a.Close()
	if _, err := a.StartSession(); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	// shrink the deadline for the test (production: 15 s)
	orig := openPipeWireTimeout
	openPipeWireTimeout = 500 * time.Millisecond
	defer func() { openPipeWireTimeout = orig }()

	start := time.Now()
	_, err = a.OpenPipeWireRemote()
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("a hanging handover must fail, not succeed")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("client waited %v — the handover must be bounded (deadline 500 ms)", elapsed)
	}
	msg := err.Error()
	for _, want := range []string{"PipeWire socket", "systemctl --user restart"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error must tell the user what to do (missing %q): %v", want, msg)
		}
	}
	// restore a CLEAN portal for the tests that follow: the hanging
	// mock owns the bus name now, and its delayed error reply once
	// leaked into the next test's handover
	if err := (&mockPortal{}).export(emitConn); err != nil {
		t.Fatalf("restoring the clean mock: %v", err)
	}
}

// TestMain gates the suite on a session bus. When the real-portal test
// runs (WINGTIP_TEST_REAL_PORTAL=1) the in-process mock MUST NOT be
// exported: it owns org.freedesktop.portal.Desktop itself and would
// silently answer every call, defeating the point of testing against
// the real xdg-desktop-portal (exactly the mock-mirrors-the-blind-spot
// failure mode this suite is otherwise built to avoid).
func TestMain(m *testing.M) {
	conn, err := dbus.SessionBus()
	if err != nil {
		os.Exit(0) // no session bus in this environment: skip
	}
	defer conn.Close()

	if os.Getenv("WINGTIP_TEST_REAL_PORTAL") != "" {
		os.Exit(m.Run())
	}

	mock := &mockPortal{}
	if err := mock.export(conn); err != nil {
		os.Exit(0)
	}
	emitConn = conn
	os.Exit(m.Run())
}

func TestPortalSessionAndInput(t *testing.T) {
	actor, err := Connect()
	if err != nil {
		t.Skipf("portal unreachable: %v", err)
	}
	defer actor.Close()

	devices, err := actor.StartSession()
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if devices&DevicePointer == 0 {
		t.Fatalf("pointer device not granted: %d", devices)
	}
	if actor.Session() == "" {
		t.Fatal("session handle not set")
	}

	// input through the portal: click at normalized (500, 500) on a
	// 1000x1000 logical stream
	actor.SetStreamSize(1000, 1000)
	if err := actor.Click(500, 500); err != nil {
		t.Fatalf("Click: %v", err)
	}

	// the mock recorded motion + button down/up
	method, _ := mockLast(t)
	if method != "PointerButton" {
		t.Fatalf("last notify: %s", method)
	}

	if err := actor.Move(250, 500); err != nil {
		t.Fatalf("Move: %v", err)
	}
	method, args := mockLast(t)
	if method != "MotionAbsolute" {
		t.Fatalf("last notify: %s", method)
	}
	// recorded args for MotionAbsolute: [stream, x, y]
	if len(args) < 3 {
		t.Fatalf("args: %v", args)
	}
	if x, ok := args[1].(float64); !ok || x != 250 {
		t.Fatalf("args=%v x=%v (want 250 logical)", args, args[1])
	}
}

func TestPortalKeyAndType(t *testing.T) {
	// SessionBus is a shared singleton (TestMain owns it); closing it
	// here would tear down the mock portal for every later test
	actor, err := Connect()
	if err != nil {
		t.Skipf("portal unreachable: %v", err)
	}
	defer actor.Close()
	if _, err := actor.StartSession(); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if err := actor.Type("hi"); err != nil {
		t.Fatalf("Type: %v", err)
	}
	if err := actor.Key("ctrl+alt+t"); err != nil {
		t.Fatalf("Key: %v", err)
	}
}

// TestPortalTypeShiftedTypes drives the shift level through the mock:
// uppercase and the shifted symbol row must produce KEY_LEFTSHIFT down,
// the base key, and KEY_LEFTSHIFT back up — while unshifted characters
// must never touch the shift key.
func TestPortalTypeShiftedTypes(t *testing.T) {
	actor, err := Connect()
	if err != nil {
		t.Skipf("portal unreachable: %v", err)
	}
	defer actor.Close()
	if _, err := actor.StartSession(); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	var seq []any // keycode/state pairs in arrival order
	hookSwap := recordNotifyHook
	recordNotifyHook = func(method string, args ...any) {
		if method != "Keycode" {
			return
		}
		// the hook receives exactly the notify payload: keycode, state
		mu.Lock()
		seq = append(seq, args...)
		mu.Unlock()
	}
	defer func() { recordNotifyHook = hookSwap }()

	if err := actor.Type("A:b"); err != nil {
		t.Fatalf("Type: %v", err)
	}
	want := []any{
		int32(keyLeftShift), uint32(1), // A = shift down
		int32(30), uint32(1), int32(30), uint32(0),
		int32(keyLeftShift), uint32(0),
		int32(keyLeftShift), uint32(1), // : = shift down
		int32(39), uint32(1), int32(39), uint32(0),
		int32(keyLeftShift), uint32(0),
		int32(48), uint32(1), int32(48), uint32(0), // b, no shift
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seq) != len(want) {
		t.Fatalf("key sequence = %v, want %v", seq, want)
	}
	for i := range want {
		if seq[i] != want[i] {
			t.Fatalf("key sequence[%d] = %v (%T), want %v (%T)", i, seq[i], seq[i], want[i], want[i])
		}
	}
}

func TestPortalStreamsAndPipeWireRemote(t *testing.T) {
	actor, err := Connect()
	if err != nil {
		t.Skipf("portal unreachable: %v", err)
	}
	defer actor.Close()
	if _, err := actor.StartSession(); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	streams := actor.Streams()
	if len(streams) != 1 {
		t.Fatalf("streams = %+v, want 1", streams)
	}
	s := streams[0]
	if s.NodeID != 42 || s.W != 2560 || s.H != 1440 || s.Serial != 1234 {
		t.Fatalf("stream = %+v", s)
	}

	// the PipeWire remote fd must arrive usable
	f, err := actor.OpenPipeWireRemote()
	if err != nil {
		t.Fatalf("OpenPipeWireRemote: %v", err)
	}
	defer f.Close()
	if _, err := f.Write([]byte("ping")); err != nil {
		t.Fatalf("fd not usable: %v", err)
	}
}

// parseStreams must survive the wire forms real portals send, including
// the older a(ua{sv}) without pipewire-serial.
func TestParseStreams(t *testing.T) {
	// the form godbus hands the client after decoding a(ua{sv}) off the
	// wire: an array of struct tuples, each []interface{}{node, props}
	v := dbus.MakeVariantWithSignature([][]interface{}{
		{
			uint32(7),
			map[string]dbus.Variant{
				"size": dbus.MakeVariantWithSignature(
					[]interface{}{int32(1920), int32(1080)},
					dbus.ParseSignatureMust("(ii)")),
			},
		},
	}, dbus.ParseSignatureMust("a(ua{sv})"))
	got := parseStreams(v)
	if len(got) != 1 || got[0].NodeID != 7 || got[0].W != 1920 || got[0].H != 1080 || got[0].Serial != 0 {
		t.Fatalf("parseStreams = %+v", got)
	}
	// a locally built variant (decoded form []interface{}) must parse too
	v2 := dbus.MakeVariantWithSignature([]interface{}{
		[]interface{}{
			uint32(9),
			map[string]dbus.Variant{
				"size": dbus.MakeVariantWithSignature(
					[]interface{}{int32(800), int32(600)},
					dbus.ParseSignatureMust("(ii)")),
			},
		},
	}, dbus.ParseSignatureMust("a(ua{sv})"))
	if got2 := parseStreams(v2); len(got2) != 1 || got2[0].NodeID != 9 || got2[0].W != 800 {
		t.Fatalf("parseStreams(local form) = %+v", got2)
	}
	if parseStreams(dbus.MakeVariant("")) != nil {
		t.Fatal("non-array streams must parse to nil")
	}
}

// mockLast reads the shared mock's last notification. The mock is owned
// by TestMain's connection; state is process-global.
func mockLast(t *testing.T) (string, []any) {
	t.Helper()
	mu.Lock()
	defer mu.Unlock()
	return lastNotify, lastNotifyArgs
}

var _ = testing.Short

var (
	mu             sync.Mutex
	lastNotify     string
	lastNotifyArgs []any
)

// wrap recordNotify of the shared mock
func init() {
	recordNotifyHook = func(method string, args ...any) {
		mu.Lock()
		lastNotify = method
		lastNotifyArgs = args
		mu.Unlock()
	}
}

var recordNotifyHook func(string, ...any)
