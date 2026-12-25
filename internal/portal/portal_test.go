package portal

import (
	"os"
	"sync"
	"testing"

	"github.com/godbus/dbus/v5"
)

// mockPortal implements the RemoteDesktop (and ScreenCast SelectSources)
// portal interfaces on the SESSION bus for tests. Started only when a
// session bus is available (dbus-run-session in CI).
type mockPortal struct {
	t  *testing.T
	mu sync.Mutex

	sessions  map[dbus.ObjectPath]chan *dbus.Signal
	requestN  int
	lastNotify string
	lastNotifyArgs []any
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
	_, err := conn.RequestName(mockBusName, dbus.NameFlagReplaceExisting)
	return err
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
		// the session object must exist on the bus for session-scoped calls
		if emitConn != nil {
			_ = emitConn.Export(m, session, ifaceRemote)
		}
		m.emitResponse(handle, 0, map[string]dbus.Variant{
			"session_handle": dbus.MakeVariant(session),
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

// Start returns devices + a restore token.
func (m *mockPortal) Start(session dbus.ObjectPath, parent string, options map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	m.mu.Lock()
	m.requestN++
	n := m.requestN
	m.mu.Unlock()
	handle := dbus.ObjectPath("/org/freedesktop/portal/desktop/request/mock" + itoa(n))
	go m.emitResponse(handle, 0, map[string]dbus.Variant{
		"devices":       dbus.MakeVariant(uint32(DeviceKeyboard | DevicePointer)),
		"restore_token": dbus.MakeVariant("mock-restore-token-42"),
	})
	return handle, nil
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

func (m *mockPortal) last() (string, []any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastNotify, m.lastNotifyArgs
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

// TestMain gates the suite on a session bus.
func TestMain(m *testing.M) {
	conn, err := dbus.SessionBus()
	if err != nil {
		os.Exit(0) // no session bus in this environment: skip
	}
	defer conn.Close()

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
	conn, err := dbus.SessionBus()
	if err != nil {
		t.Skipf("no session bus: %v", err)
	}
	defer conn.Close()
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
	mu            sync.Mutex
	lastNotify    string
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
