// Command stub-backend is a configurable xdg-desktop-portal IMPL
// backend used by TestRealPortalSession. It owns the bus name
// org.freedesktop.impl.portal.desktop.wingtiptest and implements the
// RemoteDesktop (+ScreenCast) impl interfaces against the REAL
// xdg-desktop-portal core.
//
// WINGTIP_STUB_MODE selects the scenario — because a backend that only
// answers instantly and happily can never expose the failure modes of
// real desktop portals:
//
//	instant    method returns immediately (the fast path)
//	slow       Start answers after 3s — a real consent dialog takes time,
//	           and the response then lands long AFTER the method reply
//	deny       Start answers response=1 — the user refused the dialog
//	crash      the FIRST Start kills the backend mid-call (the real-world
//	           "Remote peer disconnected": a portal backend dying), later
//	           Starts answer instantly; the harness restarts the process
//	failsel    ScreenCast SelectSources answers response=1 — the
//	           combined session degrades to input-only
//	nosc       ScreenCast is not exported at all (RemoteDesktop-only portal)
//
// WINGTIP_STUB_STATE points at the crash-once marker file.
package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	busName = "org.freedesktop.impl.portal.desktop.wingtiptest"
	objPath = "/org/freedesktop/portal/desktop"
	ifaceRD = "org.freedesktop.impl.portal.RemoteDesktop"
	ifaceSC = "org.freedesktop.impl.portal.ScreenCast"
)

func mode() string {
	m := os.Getenv("WINGTIP_STUB_MODE")
	if m == "" {
		return "instant"
	}
	return m
}

func statePath() string { return os.Getenv("WINGTIP_STUB_STATE") }

func crashedOnce() bool {
	_, err := os.Stat(statePath())
	return err == nil
}

func markCrashed() {
	if p := statePath(); p != "" {
		_ = os.WriteFile(p, []byte("1"), 0o644)
	}
}

// logger records every call the core forwarded, with its options, so
// the harness can trigger on them (and tests can assert what the
// portal actually delivered to the backend).
type logger struct{ f *os.File }

// event logs a wire-level event with typed key/values (the harness
// asserts exact injection coordinates from these lines).
func (l *logger) event(event string, kv ...any) {
	if l.f == nil {
		return
	}
	line := `{"event":"` + event + `"`
	for i := 0; i+1 < len(kv); i += 2 {
		line += fmt.Sprintf(",%q:%v", kv[i], kv[i+1])
	}
	_, _ = l.f.WriteString(line + "}\n")
}

func (l *logger) record(event string, opts map[string]dbus.Variant) {
	if l.f == nil {
		return
	}
	// one compact JSON line per event INCLUDING the options: the
	// harness asserts persist_mode/restore_token reach the backend
	// ("consent asked once" finally has wire-level coverage)
	line := `{"event":"` + event + `"`
	for k, v := range opts {
		line += `,"` + k + `":` + fmt.Sprintf("%v", v.Value())
	}
	_, _ = l.f.WriteString(line + "}\n")
}

// rdStub implements org.freedesktop.impl.portal.RemoteDesktop.
type rdStub struct{ log *logger }

func (s *rdStub) CreateSession(handle, session dbus.ObjectPath, appID string, opts map[string]dbus.Variant) (uint32, map[string]dbus.Variant, *dbus.Error) {
	s.log.record("rd_create_session", opts)
	return 0, map[string]dbus.Variant{}, nil
}

func (s *rdStub) SelectDevices(handle, session dbus.ObjectPath, appID string, opts map[string]dbus.Variant) (uint32, map[string]dbus.Variant, *dbus.Error) {
	s.log.record("rd_select_devices", opts)
	if mode() == "corekill" {
		// hold the answer so the harness's killer (triggered by this
		// very event) can take the CORE down while the client has a
		// response pending — deterministically, not by racing a 10ms
		// flow with a 50ms poll
		time.Sleep(500 * time.Millisecond)
	}
	return 0, map[string]dbus.Variant{}, nil
}

func (s *rdStub) Start(handle, session dbus.ObjectPath, appID, parentWindow string, opts map[string]dbus.Variant) (uint32, map[string]dbus.Variant, *dbus.Error) {
	s.log.record("rd_start", opts)
	switch mode() {
	case "slow":
		// a real dialog takes seconds: answer asynchronously, long
		// after the frontend method reply reached the client
		time.Sleep(3 * time.Second)
	case "deny":
		return 1, map[string]dbus.Variant{}, nil // user refused
	case "crash":
		if !crashedOnce() {
			// the real-world portal-backend crash: die mid-call. The
			// core reports "interaction ended unexpectedly" (code 2);
			// the harness restarts this process for the retry.
			markCrashed()
			go func() {
				time.Sleep(100 * time.Millisecond)
				os.Exit(1)
			}()
			select {} // never answer
		}
	}
	// failsel, nosc and the crash-recovery session must be genuinely
	// STREAM-LESS so the scenarios pin the input-only degradation
	// instead of vacuously passing through the streamed path
	switch mode() {
	case "failsel", "nosc", "crash", "partial", "selerr":
		// stream-less. partial = the user allowed input but shared no
		// screen in the combined dialog (the real-world partial
		// grant); selerr = source selection itself failed.
		return 0, map[string]dbus.Variant{
			"devices":       dbus.MakeVariant(uint32(7)),
			"restore_token": dbus.MakeVariant("12345678-1234-1234-1234-123456789abc"),
		}, nil
	}
	// combined-session Start: devices AND streams. With
	// WINGTIP_STUB_NODE_ID the stream targets a REAL node on the real
	// pipewire daemon (an SPA videotestsrc the harness starts): the
	// portal core grants that node's permissions in
	// OpenPipeWireRemote, and the client's cgo pipewire capture
	// receives REAL frames — the exact software path a desktop uses.
	node := uint32(1)
	serial := uint64(42)
	w, h := 800, 600
	if v := os.Getenv("WINGTIP_STUB_NODE_ID"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			node = uint32(n)
		}
		serial = 0 // target by node id: the harness source has no serial
		w, h = 640, 480
	}
	if s := os.Getenv("WINGTIP_STUB_STREAM_SIZE"); s != "" {
		if sw, sh, found := strings.Cut(s, "x"); found {
			if a, e1 := strconv.Atoi(sw); e1 == nil {
				if b, e2 := strconv.Atoi(sh); e2 == nil {
					w, h = a, b
				}
			}
		}
	}
	stream := streamEntry{
		Node: node,
		Props: map[string]dbus.Variant{
			"position":    dbus.MakeVariant(xy{0, 0}),
			"size":        dbus.MakeVariant(xy{int32(w), int32(h)}),
			"source_type": dbus.MakeVariant(uint32(1)), // monitor
		},
	}
	if serial > 0 {
		stream.Props["pipewire-serial"] = dbus.MakeVariant(serial)
	}
	return 0, map[string]dbus.Variant{
		"devices":       dbus.MakeVariant(uint32(7)), // keyboard|pointer|touchscreen
		"streams":       dbus.MakeVariant([]streamEntry{stream}),
		"restore_token": dbus.MakeVariant("12345678-1234-1234-1234-123456789abc"),
	}, nil
}

func (s *rdStub) NotifyPointerMotionAbsolute(session dbus.ObjectPath, opts map[string]dbus.Variant, stream uint32, x, y float64) *dbus.Error {
	s.log.event("notify_motion_absolute", "stream", stream, "x", x, "y", y)
	return nil
}
func (s *rdStub) NotifyPointerMotion(session dbus.ObjectPath, opts map[string]dbus.Variant, dx, dy float64) *dbus.Error {
	s.log.event("notify_motion_relative", "dx", dx, "dy", dy)
	return nil
}
func (s *rdStub) NotifyPointerButton(session dbus.ObjectPath, opts map[string]dbus.Variant, button int32, state uint32) *dbus.Error {
	s.log.event("notify_button", "button", button, "state", state)
	return nil
}
func (s *rdStub) NotifyKeyboardKeycode(session dbus.ObjectPath, opts map[string]dbus.Variant, keycode int32, state uint32) *dbus.Error {
	s.log.event("notify_keycode", "keycode", keycode, "state", state)
	return nil
}
func (s *rdStub) NotifyPointerAxis(session dbus.ObjectPath, opts map[string]dbus.Variant, dx, dy float64) *dbus.Error {
	return nil
}
func (s *rdStub) NotifyPointerAxisDiscrete(session dbus.ObjectPath, opts map[string]dbus.Variant, axis uint32, steps int32) *dbus.Error {
	return nil
}
func (s *rdStub) NotifyKeyboardKeysym(session dbus.ObjectPath, opts map[string]dbus.Variant, keysym int32, state uint32) *dbus.Error {
	return nil
}
func (s *rdStub) NotifyTouchDown(session dbus.ObjectPath, opts map[string]dbus.Variant, stream uint32, slot uint32, x, y float64) *dbus.Error {
	return nil
}
func (s *rdStub) NotifyTouchMotion(session dbus.ObjectPath, opts map[string]dbus.Variant, stream uint32, slot uint32, x, y float64) *dbus.Error {
	return nil
}
func (s *rdStub) NotifyTouchUp(session dbus.ObjectPath, opts map[string]dbus.Variant, slot uint32) *dbus.Error {
	return nil
}

// scStub implements org.freedesktop.impl.portal.ScreenCast.
type scStub struct{ log *logger }

func (s *scStub) CreateSession(handle, session dbus.ObjectPath, appID string, opts map[string]dbus.Variant) (uint32, map[string]dbus.Variant, *dbus.Error) {
	s.log.record("sc_create_session", opts)
	return 0, map[string]dbus.Variant{}, nil
}

func (s *scStub) SelectSources(handle, session dbus.ObjectPath, appID string, opts map[string]dbus.Variant) (uint32, map[string]dbus.Variant, *dbus.Error) {
	s.log.record("sc_select_sources", opts)
	switch mode() {
	case "failsel":
		return 1, map[string]dbus.Variant{}, nil // declined: response code 1
	case "selerr":
		// a hard D-Bus method error (backend bug / validation): the
		// client must RECORD this, not swallow it
		return 0, nil, dbus.NewError("org.freedesktop.portal.Error.Failed",
			[]any{"xdg-desktop-portal-kde crashed selecting sources"})
	}
	return 0, map[string]dbus.Variant{}, nil
}

func (s *scStub) Start(handle, session dbus.ObjectPath, appID, parentWindow string, opts map[string]dbus.Variant) (uint32, map[string]dbus.Variant, *dbus.Error) {
	s.log.record("sc_start", opts)
	return 0, map[string]dbus.Variant{}, nil
}

// a(ua{sv}) wire shapes: godbus marshals exported Go structs as D-Bus
// structs, field order = struct order.
type xy struct{ X, Y int32 }

type streamEntry struct {
	Node  uint32
	Props map[string]dbus.Variant
}

// props answers org.freedesktop.DBus.Properties: the core reads the
// interface "version" when creating its backend proxies.
type props struct{}

func (p *props) Get(iface, prop string) (dbus.Variant, *dbus.Error) {
	if prop == "version" {
		return dbus.MakeVariant(uint32(2)), nil
	}
	return dbus.Variant{}, dbus.NewError("org.freedesktop.DBus.Error.InvalidArgs", []any{"no such property " + prop})
}

func (p *props) GetAll(iface string) (map[string]dbus.Variant, *dbus.Error) {
	return map[string]dbus.Variant{"version": dbus.MakeVariant(uint32(2))}, nil
}

func (p *props) Set(iface, prop string, val dbus.Variant) *dbus.Error {
	return dbus.NewError("org.freedesktop.DBus.Error.InvalidArgs", []any{"read-only"})
}

func main() {
	logPath := ""
	if len(os.Args) > 1 {
		logPath = os.Args[1]
	}
	l := &logger{}
	if logPath != "" {
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err == nil {
			l.f = f
		}
	}
	conn, err := dbus.SessionBus()
	if err != nil {
		os.Stderr.WriteString("stub-backend: session bus: " + err.Error() + "\n")
		os.Exit(1)
	}
	if err := conn.Export(&rdStub{log: l}, objPath, ifaceRD); err != nil {
		os.Stderr.WriteString("stub-backend: export RemoteDesktop: " + err.Error() + "\n")
		os.Exit(1)
	}
	if mode() != "nosc" {
		if err := conn.Export(&scStub{log: l}, objPath, ifaceSC); err != nil {
			os.Stderr.WriteString("stub-backend: export ScreenCast: " + err.Error() + "\n")
			os.Exit(1)
		}
	}
	p := &props{}
	_ = conn.Export(p, objPath, "org.freedesktop.DBus.Properties")
	reply, err := conn.RequestName(busName, dbus.NameFlagReplaceExisting)
	if err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		os.Stderr.WriteString("stub-backend: request name failed\n")
		os.Exit(1)
	}
	select {} // serve until killed by the harness
}
