// Command stub-backend is a minimal xdg-desktop-portal IMPL backend
// used by TestRealPortalSession: it owns the bus name
// org.freedesktop.impl.portal.desktop.wingtiptest and implements the
// RemoteDesktop and ScreenCast impl interfaces with INSTANT,
// auto-approving responses — the worst case for a portal client's
// request-path prediction, because the frontend Response signal can
// race the client's method reply (exactly what a restore-token fast
// path does on real desktops).
//
// It is run by scripts/run-real-portal-test.sh together with the REAL
// xdg-desktop-portal core; the two together exercise the actual wire
// behavior the in-process mock cannot prove.
package main

import (
	"encoding/json"
	"os"

	"github.com/godbus/dbus/v5"
)

const (
	busName = "org.freedesktop.impl.portal.desktop.wingtiptest"
	objPath = "/org/freedesktop/portal/desktop"
	ifaceRD = "org.freedesktop.impl.portal.RemoteDesktop"
	ifaceSC = "org.freedesktop.impl.portal.ScreenCast"
)

// logger records every call the core forwarded, with its options, so
// tests can assert what the portal actually delivered to the backend.
type logger struct{ f *os.File }

func (l *logger) record(event string, opts map[string]dbus.Variant) {
	if l.f == nil {
		return
	}
	m := map[string]any{"event": event}
	for k, v := range opts {
		m[k] = v.Value()
	}
	b, _ := json.Marshal(m)
	l.f.Write(append(b, '\n'))
}

// rdStub implements org.freedesktop.impl.portal.RemoteDesktop.
type rdStub struct{ log *logger }

func (s *rdStub) CreateSession(handle, session dbus.ObjectPath, appID string, opts map[string]dbus.Variant) (uint32, map[string]dbus.Variant, *dbus.Error) {
	s.log.record("rd_create_session", opts)
	return 0, map[string]dbus.Variant{}, nil
}

func (s *rdStub) SelectDevices(handle, session dbus.ObjectPath, appID string, opts map[string]dbus.Variant) (uint32, map[string]dbus.Variant, *dbus.Error) {
	s.log.record("rd_select_devices", opts)
	// instant approval — no dialog, method-return only
	return 0, map[string]dbus.Variant{}, nil
}

func (s *rdStub) Start(handle, session dbus.ObjectPath, appID, parentWindow string, opts map[string]dbus.Variant) (uint32, map[string]dbus.Variant, *dbus.Error) {
	s.log.record("rd_start", opts)
	// a real combined-session backend (KDE, GNOME) returns devices AND
	// streams from the RemoteDesktop Start: the core forwards only this
	// call, never the ScreenCast one
	stream := streamEntry{
		Node: 1,
		Props: map[string]dbus.Variant{
			"position":        dbus.MakeVariant(xy{0, 0}),
			"size":            dbus.MakeVariant(xy{800, 600}),
			"source_type":     dbus.MakeVariant(uint32(1)), // monitor
			"pipewire-serial": dbus.MakeVariant(uint64(42)),
		},
	}
	return 0, map[string]dbus.Variant{
		"devices":       dbus.MakeVariant(uint32(7)), // keyboard|pointer|touchscreen
		"streams":       dbus.MakeVariant([]streamEntry{stream}),
		"restore_token": dbus.MakeVariant("12345678-1234-1234-1234-123456789abc"),
	}, nil
}

func (s *rdStub) NotifyPointerMotion(session dbus.ObjectPath, opts map[string]dbus.Variant, dx, dy float64) *dbus.Error {
	return nil
}
func (s *rdStub) NotifyPointerMotionAbsolute(session dbus.ObjectPath, opts map[string]dbus.Variant, stream uint32, x, y float64) *dbus.Error {
	return nil
}
func (s *rdStub) NotifyPointerButton(session dbus.ObjectPath, opts map[string]dbus.Variant, button int32, state uint32) *dbus.Error {
	return nil
}
func (s *rdStub) NotifyPointerAxis(session dbus.ObjectPath, opts map[string]dbus.Variant, dx, dy float64) *dbus.Error {
	return nil
}
func (s *rdStub) NotifyPointerAxisDiscrete(session dbus.ObjectPath, opts map[string]dbus.Variant, axis uint32, steps int32) *dbus.Error {
	return nil
}
func (s *rdStub) NotifyKeyboardKeycode(session dbus.ObjectPath, opts map[string]dbus.Variant, keycode int32, state uint32) *dbus.Error {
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
	return 0, map[string]dbus.Variant{}, nil
}

// a(ua{sv}) wire shapes: godbus marshals exported Go structs as D-Bus
// structs, field order = struct order.
type xy struct{ X, Y int32 }

type streamEntry struct {
	Node  uint32
	Props map[string]dbus.Variant
}

func (s *scStub) Start(handle, session dbus.ObjectPath, appID, parentWindow string, opts map[string]dbus.Variant) (uint32, map[string]dbus.Variant, *dbus.Error) {
	s.log.record("sc_start", opts)
	// one 800x600 stream at (0,0), a(ua{sv}) exactly like real backends
	stream := streamEntry{
		Node: 1,
		Props: map[string]dbus.Variant{
			"position":        dbus.MakeVariant(xy{0, 0}),
			"size":            dbus.MakeVariant(xy{800, 600}),
			"source_type":     dbus.MakeVariant(uint32(1)), // monitor
			"pipewire-serial": dbus.MakeVariant(uint64(42)),
		},
	}
	return 0, map[string]dbus.Variant{
		"streams":       dbus.MakeVariant([]streamEntry{stream}),
		"restore_token": dbus.MakeVariant("12345678-1234-1234-1234-123456789abc"),
	}, nil
}

// props answers org.freedesktop.DBus.Properties for the impl
// interfaces: the core creates its backend proxies WITHOUT
// DO_NOT_LOAD_PROPERTIES and reads the interface "version".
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
	if err := conn.Export(&scStub{log: l}, objPath, ifaceSC); err != nil {
		os.Stderr.WriteString("stub-backend: export ScreenCast: " + err.Error() + "\n")
		os.Exit(1)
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
