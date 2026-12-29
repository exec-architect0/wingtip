// Package portal implements xdg-desktop-portal RemoteDesktop input: the
// wingtip Wayland input backend that works on GNOME and KDE Plasma
// (with ScreenCast-combined sessions and persistent restore tokens, so
// consent is granted once, not re-asked).
package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/exec-architect0/wingtip/internal/agent"
)

const (
	portalBusName = "org.freedesktop.portal.Desktop"
	portalPath    = "/org/freedesktop/portal/desktop"
	ifaceRemote   = "org.freedesktop.portal.RemoteDesktop"
	ifaceCast     = "org.freedesktop.portal.ScreenCast"
	ifaceRequest  = "org.freedesktop.portal.Request"
)

// Device bits (RemoteDesktop portal).
const (
	DeviceKeyboard = 1
	DevicePointer  = 2
	DeviceTouch    = 4
)

// keyLeftShift is KEY_LEFTSHIFT (Linux event code), used to reach the
// shifted level of the keyboard.
const keyLeftShift = 42

// Stream describes one ScreenCast stream of a started session: the
// PipeWire node on the portal's private remote plus its geometry.
type Stream struct {
	// NodeID targets the stream node on the remote. Deprecated for
	// targeting since portal v6 (ids are reused after destruction) but
	// still what older portals hand out.
	NodeID uint32
	// Serial is the pipewire-serial property (portal v6+), preferred
	// for targeting when present.
	Serial uint64
	// X, Y is the stream position in compositor coordinates (monitor
	// streams only).
	X, Y int
	// W, H is the stream size as the compositor displays it — the
	// logical space absolute pointer motion maps onto.
	W, H int
}

// Actor is the portal input backend implementing agent.Actor in
// normalized coordinates mapped onto the captured stream's logical size.
type Actor struct {
	conn *dbus.Conn

	mu      sync.Mutex
	session dbus.ObjectPath
	streams []Stream
	streamW int // logical stream size (set from capture geometry/scale)

	// ownerLost fires when the portal bus name loses its owner: the
	// portal process died, and any pending Response will NEVER arrive
	// (the bus-activated replacement owns a fresh /request tree) —
	// without this, every portal crash hung the client for the full
	// request timeout.
	ownerLost <-chan struct{}

	// pendingSession: a CreateSession that has not reached Start yet —
	// Close() must release it too or the portal keeps a live session
	// object per failed attempt until process exit
	pendingSession dbus.ObjectPath

	// ScreenCast availability (checked once, mu-guarded)
	castChecked bool
	castOK      bool
	// SelectSources error from the last StartSession (nil when the
	// call was not made or succeeded)
	sourcesErr error

	// virtual pointer position for RELATIVE motion (input-only sessions
	// have no stream, so the core rejects every absolute coordinate:
	// check_position requires the point to fall inside a stream). The
	// position is seeded at the logical center and moved by deltas.
	vx, vy  float64
	haveV   bool
	streamH int
}

// tokenPath persists the restore token between runs.
func tokenPath() string {
	dir, _ := os.UserConfigDir()
	return filepath.Join(dir, "wingtip", "portal.json")
}

// savedToken loads a stored restore token.
func savedToken() string {
	b, err := os.ReadFile(tokenPath())
	if err != nil {
		return ""
	}
	var m map[string]string
	if json.Unmarshal(b, &m) == nil {
		return m["restore_token"]
	}
	return ""
}

// isUUIDToken mirrors the REAL portal's restore-token validator
// (g_uuid_string_is_valid): tokens must be UUIDs. Persisting anything
// else means re-sending it fails every later session with a hard
// "Restore token is not a valid UUID string" on the first call.
// declineHint maps the portal's spec'd response codes to what the user
// actually did, so the error reads like a diagnosis instead of a number.
func declineHint(code uint32) string {
	switch code {
	case 1:
		return ": the consent dialog was denied or dismissed"
	case 2:
		return ": the interaction ended unexpectedly (the dialog crashed?)"
	default:
		return ""
	}
}

// isValidPortalToken mirrors the REAL portal's restore-token validator:
// it accepts generated UUIDs AND xdp_generate_token's [A-Za-z0-9_]
// tokens (xdp_is_valid_token) — current GNOME/KDE issue the latter, and
// accepting only UUIDs silently disabled consent persistence on every
// modern desktop (the dialog re-appeared on each run).
func isValidPortalToken(tok string) bool {
	if tok == "" || len(tok) > 64 {
		return false
	}
	if isUUIDToken(tok) {
		return true
	}
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_') {
			return false
		}
	}
	return true
}

func isUUIDToken(tok string) bool {
	if len(tok) != 36 {
		return false
	}
	for i, c := range tok {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
	}
	return true
}

func saveToken(tok string) {
	if !isValidPortalToken(tok) {
		return // a malformed token is worse than none
	}
	p := tokenPath()
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	b, _ := json.Marshal(map[string]string{"restore_token": tok})
	_ = os.WriteFile(p, b, 0o600)
}

// clearToken drops a stored restore token: used when a portal rejects
// the token it once issued (re-issued tokens are rotated per session),
// so one stale value can never wedge every future session.
func clearToken() {
	_ = os.Remove(tokenPath())
}

// Connect opens the session bus and checks the portal is reachable.
func Connect() (*Actor, error) {
	conn, err := dbus.SessionBus()
	if err != nil {
		return nil, fmt.Errorf("portal: session bus: %w", err)
	}
	obj := conn.Object(portalBusName, portalPath)
	if err := obj.Call("org.freedesktop.DBus.Peer.Ping", 0).Err; err != nil {
		return nil, fmt.Errorf("portal: %s unreachable: %w", portalBusName, err)
	}
	// a bus-activated portal owns its name a beat BEFORE it exports its
	// interfaces: a client that proceeds on the ping alone dies on
	// "No such interface" — exactly what happened to the crash-recovery
	// path when the restarted core was still coming up. Wait (bounded)
	// until the RemoteDesktop interface is actually served.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := conn.Object(portalBusName, portalPath).GetProperty(ifaceRemote + ".version"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("portal: %s is up but never exported RemoteDesktop", portalBusName)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return &Actor{conn: conn, streamW: 1920, streamH: 1080, ownerLost: watchPortalOwner(conn)}, nil
}

// watchPortalOwner installs ONE process-wide NameOwnerChanged watch on
// the shared session bus: a channel per Actor (plus a match rule each)
// leaked a goroutine per bus name change once the channel filled —
// the shared singleton drains forever and never needs removal.
var (
	ownerOnce   sync.Once
	ownerLostCh chan struct{}
)

func watchPortalOwner(conn *dbus.Conn) <-chan struct{} {
	ownerOnce.Do(func() {
		ownerLostCh = make(chan struct{}, 1)
		ch := make(chan *dbus.Signal, 256)
		_ = conn.AddMatchSignal(
			dbus.WithMatchInterface("org.freedesktop.DBus"),
			dbus.WithMatchMember("NameOwnerChanged"),
		)
		conn.Signal(ch)
		go func() {
			for sig := range ch { // closed when the bus connection dies
				if sig == nil || len(sig.Body) != 3 {
					continue
				}
				if name, _ := sig.Body[0].(string); name != portalBusName {
					continue
				}
				if newOwner, _ := sig.Body[2].(string); newOwner == "" {
					select {
					case ownerLostCh <- struct{}{}:
					default:
					}
				}
			}
		}()
	})
	return ownerLostCh
}

// SetStreamSize records the stream's logical size used to map normalized
// coordinates (0..1000) onto portal absolute pointer coordinates.
func (a *Actor) SetStreamSize(w, h int) {
	a.mu.Lock()
	a.streamW, a.streamH = w, h
	a.mu.Unlock()
}

// StartSession runs the consent flow (RemoteDesktop combined with
// ScreenCast sources where supported) and returns the device mask.
func (a *Actor) StartSession() (uint32, error) {
	devices, err := a.startSession(savedToken())
	if err == nil {
		return devices, nil
	}
	// a restore token the portal no longer honors (rotated, expired,
	// or from a different desktop) must not wedge every future run:
	// discard it and start fresh, asking for consent once more
	if tok := savedToken(); tok != "" && isValidPortalToken(tok) && strings.Contains(err.Error(), "token") {
		clearToken()
		return a.startSession("")
	}
	return devices, err
}

func (a *Actor) startSession(restore string) (uint32, error) {

	// 1. CreateSession. session_handle_token is MANDATORY on real
	// xdg-desktop-portal (xdp-session.c: "Missing token") — a client
	// that omits it dies on the very first call, before any consent
	// dialog is ever shown.
	results, err := a.request(ifaceRemote+".CreateSession", map[string]dbus.Variant{
		"session_handle_token": dbus.MakeVariant("wingtip_session_" + a.nextToken()),
	})
	if err != nil {
		return 0, err
	}
	// the real core sends session_handle as a plain STRING
	// (g_variant_new_string in remote-desktop.c), not an object-path
	// variant — accept both shapes
	var session dbus.ObjectPath
	switch v := results["session_handle"].Value().(type) {
	case dbus.ObjectPath:
		session = v
	case string:
		session = dbus.ObjectPath(v)
	default:
		return 0, fmt.Errorf("portal: CreateSession returned no session_handle")
	}

	// 2. SelectDevices (keyboard + pointer). persist_mode + the saved
	// restore_token belong here too (spec v2): without them the
	// RemoteDesktop half of the consent is never persisted and the
	// dialog re-appears every run despite the stored token.
	devOpts := map[string]dbus.Variant{
		"types":        dbus.MakeVariant(uint32(DeviceKeyboard | DevicePointer)),
		"persist_mode": dbus.MakeVariant(uint32(2)),
	}
	if restore != "" {
		devOpts["restore_token"] = dbus.MakeVariant(restore)
	}
	a.mu.Lock()
	a.pendingSession = session // Close()/closePending() can release it from here on
	a.mu.Unlock()
	if _, err := a.requestOn(session, ifaceRemote+".SelectDevices", devOpts); err != nil {
		a.closePending()
		return 0, err
	}

	// 3. ScreenCast.SelectSources on the same session (combined flow;
	// persist_mode=2 so consent is granted once, not re-asked). Only
	// when the portal actually exports the ScreenCast interface — a
	// RemoteDesktop-only portal must not be poked with ScreenCast
	// calls (a real 1.21 core segfaulted in that path).
	if a.castAvailable() {
		// Combined-session persistence is owned by the RemoteDesktop
		// half (SelectDevices carries persist_mode + restore_token):
		// the real core REJECTS restore tokens on the ScreenCast half
		// of a combined session ("Remote desktop sessions cannot
		// persist") — a stale token here once hard-failed source
		// selection and, swallowed, silently degraded the session to
		// input-only. No persist options on SelectSources, ever.
		opts := map[string]dbus.Variant{
			"types":    dbus.MakeVariant(uint32(1)), // monitor
			"multiple": dbus.MakeVariant(false),
		}
		if _, err := a.requestOn(session, ifaceCast+".SelectSources", opts); err != nil {
			// The REAL core CLOSES the session on any non-zero
			// SelectSources response (declined dialog, backend error):
			// Start on the corpse once surfaced as a baffling
			// "Invalid session". Record the failure, release the
			// session, and return it — it IS the user's answer (a
			// code-1 decline classifies as a user denial; everything
			// else is retryable, and callers decide the fallback).
			a.mu.Lock()
			a.sourcesErr = err
			a.mu.Unlock()
			a.closePending()
			return 0, err
		}
	}

	// 4. Start — returns devices (+ streams for combined sessions); the
	// method is called on the PORTAL path with the session handle as
	// its first argument (real portals export no interfaces on the
	// session path)
	startRes, err := a.requestAt(portalPath, ifaceRemote+".Start", map[string]dbus.Variant{}, session, "")
	if err != nil {
		a.closePending()
		return 0, err
	}

	a.mu.Lock()
	a.session = session
	a.pendingSession = ""
	a.haveV = false // new session: the virtual pointer re-seeds on next use
	a.streams = parseStreams(startRes["streams"])
	// the coordinate space for Notify* absolute positions is the
	// session's real stream geometry — seed it from the Start results
	// so the actor is correct even when no caller overrides it (a
	// hardcoded 1920x1080 default once made the core reject every
	// click with "Invalid position" on smaller streams)
	if len(a.streams) > 0 && a.streams[0].W > 0 && a.streams[0].H > 0 {
		a.streamW, a.streamH = a.streams[0].W, a.streams[0].H
	}
	a.mu.Unlock()
	if streams := a.Streams(); len(streams) == 0 {
		// An input-only grant must NEVER be persisted: the restore
		// token would silently auto-restore "no screen selected" on
		// every future run — the user would never see the screen
		// selection again while capture stays broken. Clear any
		// stored token too, so the next run asks fresh.
		clearToken()
	} else if tok, ok := startRes["restore_token"].Value().(string); ok && tok != "" {
		saveToken(tok)
	}
	devices, _ := startRes["devices"].Value().(uint32)
	return devices, nil
}

// SourcesFailure returns the ScreenCast SelectSources error from the
// last StartSession, if any — input-only flows tolerate it, but
// callers whose capture depends on the portal must surface it.
func (a *Actor) SourcesFailure() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sourcesErr
}

// castAvailable reports whether the portal exports the ScreenCast
// interface, checked once per Actor (the interface set does not change
// while a portal lives). A portal without ScreenCast is a legitimate
// configuration — RemoteDesktop input plus compositor-protocol capture
// — and must not receive ScreenCast calls.
func (a *Actor) castAvailable() bool {
	a.mu.Lock()
	if a.castChecked {
		a.mu.Unlock()
		return a.castOK
	}
	a.mu.Unlock()
	// reading the interface's version property is the availability
	// probe libportal-style clients use. ONLY an explicit "no such
	// interface" answer counts as absent — a transport hiccup, a busy
	// core or an unusual property layout once made this probe fail on
	// a real desktop and silently skipped the whole ScreenCast half:
	// the user got an input-only dialog and could never share a
	// screen. Unknown errors fall back to TRYING ScreenCast.
	_, err := a.conn.Object(portalBusName, portalPath).GetProperty(ifaceCast + ".version")
	ok := err == nil || !strings.Contains(strings.ToLower(err.Error()), "no such interface")
	a.mu.Lock()
	a.castChecked, a.castOK = true, ok
	a.mu.Unlock()
	return ok
}

// StartSessionInputOnly runs the MINIMAL RemoteDesktop flow:
// CreateSession + SelectDevices(types) + Start — no ScreenCast
// combination, no persistence options. This is the v1 shape every
// portal backend supports, and it is the recovery path when a full
// combined session dies mid-flow: the portal is bus-activated, so a
// fresh connection gets a fresh instance, and an input-only session
// with compositor-protocol capture (screencopy / ext-image-copy) is a
// fully functional configuration — streams are optional on Wayland.
func (a *Actor) StartSessionInputOnly() (uint32, error) {
	results, err := a.request(ifaceRemote+".CreateSession", map[string]dbus.Variant{
		"session_handle_token": dbus.MakeVariant("wingtip_session_" + a.nextToken()),
	})
	if err != nil {
		return 0, err
	}
	var session dbus.ObjectPath
	switch v := results["session_handle"].Value().(type) {
	case dbus.ObjectPath:
		session = v
	case string:
		session = dbus.ObjectPath(v)
	default:
		return 0, fmt.Errorf("portal: CreateSession returned no session_handle")
	}
	a.mu.Lock()
	a.pendingSession = session
	a.mu.Unlock()
	if _, err := a.requestOn(session, ifaceRemote+".SelectDevices", map[string]dbus.Variant{
		"types": dbus.MakeVariant(uint32(DeviceKeyboard | DevicePointer)),
	}); err != nil {
		a.closePending()
		return 0, err
	}
	startRes, err := a.requestAt(portalPath, ifaceRemote+".Start", map[string]dbus.Variant{}, session, "")
	if err != nil {
		return 0, err
	}
	a.mu.Lock()
	a.session = session
	a.pendingSession = ""
	a.haveV = false
	a.streams = nil
	a.mu.Unlock()
	devices, _ := startRes["devices"].Value().(uint32)
	return devices, nil
}

// Streams returns the session's ScreenCast streams (empty when the
// portal granted RemoteDesktop only).
func (a *Actor) Streams() []Stream {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Stream(nil), a.streams...)
}

// parseStreams reads the Start result's streams value, a(ua{sv}): a
// PipeWire node id plus a vardict with position (ii), size (ii) and —
// since portal v6 — pipewire-serial (t). godbus decodes arrays of
// structs as [][]interface{}.
func parseStreams(v dbus.Variant) []Stream {
	var out []Stream
	for _, tuple := range streamEntries(v.Value()) {
		if len(tuple) < 2 {
			continue
		}
		var s Stream
		s.NodeID, _ = tuple[0].(uint32)
		props, _ := tuple[1].(map[string]dbus.Variant)
		s.Serial, _ = props["pipewire-serial"].Value().(uint64)
		s.X, s.Y = pairOf(props["position"])
		s.W, s.H = pairOf(props["size"])
		out = append(out, s)
	}
	return out
}

// streamEntries normalizes godbus's decodings of a(ua{sv}) — a real
// wire message yields [][]interface{}, a locally built variant
// []interface{}.
func streamEntries(val interface{}) [][]interface{} {
	switch arr := val.(type) {
	case [][]interface{}:
		return arr
	case []interface{}:
		out := make([][]interface{}, 0, len(arr))
		for _, e := range arr {
			if t, ok := e.([]interface{}); ok {
				out = append(out, t)
			}
		}
		return out
	}
	return nil
}

// pairOf reads an (ii) variant.
func pairOf(v dbus.Variant) (int, int) {
	tuple, ok := v.Value().([]interface{})
	if !ok || len(tuple) < 2 {
		return 0, 0
	}
	x, _ := tuple[0].(int32)
	y, _ := tuple[1].(int32)
	return int(x), int(y)
}

// openPipeWireTimeout bounds the PipeWire handover. This was once a
// plain D-Bus call with no deadline: xdg-desktop-portal-kde
// intermittently never answers it after consent (its own PipeWire
// handshake stalls), and wingtip then sat silent with the SIGINT
// context cancelled but nobody selecting on it — a frozen terminal and
// a dead Ctrl+C on the real desktop that no test environment could
// see, because no test ever bounded this call.
var openPipeWireTimeout = 15 * time.Second

// OpenPipeWireRemote returns a connected socket to the portal's private
// PipeWire instance — the ScreenCast stream nodes are reachable only
// there. The fd should be the transport of a new PipeWire connection.
func (a *Actor) OpenPipeWireRemote() (*os.File, error) {
	return a.OpenPipeWireRemoteCtx(context.Background())
}

// OpenPipeWireRemoteCtx is OpenPipeWireRemote under a context AND a
// hard deadline: a portal that never hands the socket over must fail
// loudly with an actionable message, not hang the startup silently.
// The in-flight D-Bus call is abandoned on timeout (godbus drops the
// reply); the portal session stays valid.
func (a *Actor) OpenPipeWireRemoteCtx(ctx context.Context) (*os.File, error) {
	a.mu.Lock()
	session := a.session
	a.mu.Unlock()
	if session == "" {
		return nil, fmt.Errorf("portal: no session")
	}
	ch := make(chan *dbus.Call, 1)
	a.conn.Object(portalBusName, portalPath).
		Go(ifaceCast+".OpenPipeWireRemote", 0, ch, session, map[string]dbus.Variant{})
	ctx, cancel := context.WithTimeout(ctx, openPipeWireTimeout)
	defer cancel()
	select {
	case call := <-ch:
		if call.Err != nil {
			return nil, fmt.Errorf("portal: OpenPipeWireRemote: %w", call.Err)
		}
		var fd dbus.UnixFD
		if err := call.Store(&fd); err != nil {
			return nil, fmt.Errorf("portal: OpenPipeWireRemote: %w", err)
		}
		return os.NewFile(uintptr(fd), "pipewire-remote"), nil
	case <-ctx.Done():
		return nil, fmt.Errorf(
			"the portal never handed over the PipeWire socket (a known xdg-desktop-portal-kde stall after consent) "+
				"— restart it and try again: systemctl --user restart xdg-desktop-portal xdg-desktop-portal-kde: %w", ctx.Err())
	}
}

// ProbeSession performs a full side-effect-free round trip against the
// real portal: CreateSession (no consent dialog is involved) followed
// by org.freedesktop.portal.Session.Close. It proves the bus, the
// portal object, the request/response signal machinery and session
// teardown all work — everything except the interactive consent — and
// powers `wingtip doctor`'s input line with an honest verdict.
func (a *Actor) ProbeSession() error {
	res, err := a.request(ifaceRemote+".CreateSession", map[string]dbus.Variant{
		"session_handle_token": dbus.MakeVariant("wingtip_session_" + a.nextToken()),
	})
	if err != nil {
		return err
	}
	// the real core sends session_handle as a plain string — accept
	// both shapes, exactly like StartSession
	var session dbus.ObjectPath
	switch v := res["session_handle"].Value().(type) {
	case dbus.ObjectPath:
		session = v
	case string:
		session = dbus.ObjectPath(v)
	default:
		return fmt.Errorf("portal: CreateSession returned no session_handle")
	}
	if err := a.conn.Object(portalBusName, session).Call("org.freedesktop.portal.Session.Close", 0).Err; err != nil {
		return err
	}
	a.mu.Lock()
	a.pendingSession = ""
	a.mu.Unlock()
	return nil
}

// Session returns the session handle ("" before StartSession).
func (a *Actor) Session() dbus.ObjectPath {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.session
}

// Close releases the session: org.freedesktop.portal.Session.Close on
// the session object — the ONE method real portals export on the
// session path (RemoteDesktop has no Close of its own).
func (a *Actor) Close() {
	a.mu.Lock()
	session := a.session
	pending := a.pendingSession
	a.session, a.pendingSession = "", ""
	a.mu.Unlock()
	if session != "" {
		_ = a.conn.Object(portalBusName, session).Call("org.freedesktop.portal.Session.Close", 0).Err
	}
	if pending != "" && pending != session {
		_ = a.conn.Object(portalBusName, pending).Call("org.freedesktop.portal.Session.Close", 0).Err
	}
}

// closePending releases a session that was created but never started —
// the portal would keep it alive until process exit otherwise.
func (a *Actor) closePending() {
	a.mu.Lock()
	pending := a.pendingSession
	a.pendingSession = ""
	a.mu.Unlock()
	if pending != "" {
		_ = a.conn.Object(portalBusName, pending).Call("org.freedesktop.portal.Session.Close", 0).Err
	}
}

// tokenCounter is process-global: request paths are claimed per sender
// on the bus, so two Actors in one process reusing the same token
// would collide and the core would rename the second request path to
// something unpredictable.
var tokenCounter atomic.Uint64

func (a *Actor) nextToken() string {
	return fmt.Sprintf("wingtip_%d_%d", os.Getpid(), tokenCounter.Add(1))
}

// request issues a portal method and awaits its Response. The signal
// subscription happens BEFORE the call, on the predicted request path
// (sender + handle_token), so responses that fire immediately are never
// missed. Falls back to accepting the actual returned handle too.
func (a *Actor) request(method string, options map[string]dbus.Variant) (map[string]dbus.Variant, error) {
	return a.requestAt(portalPath, method, options)
}

// requestOn issues a session-scoped portal method and awaits the
// response. The METHOD lives on the portal object
// (/org/freedesktop/portal/desktop) — real xdg-desktop-portal exports
// the RemoteDesktop/ScreenCast interfaces there only, never on the
// session path — and the session_handle travels as the first wire
// argument, per the portal interface spec.
func (a *Actor) requestOn(session dbus.ObjectPath, method string, options map[string]dbus.Variant) (map[string]dbus.Variant, error) {
	return a.requestAt(portalPath, method, options, session)
}

// requestTimeout bounds each portal request's wait for the Response
// signal. 120s covers the slowest consent dialog; tests shrink it.
var requestTimeout = 120 * time.Second

// DeclinedError is a portal Response with a non-zero code: the portal
// answered the request with a refusal instead of a result.
type DeclinedError struct {
	Code   uint32
	Method string
}

func (e *DeclinedError) Error() string {
	return fmt.Sprintf("portal: request declined (%d)%s", e.Code, declineHint(e.Code))
}

// IsUserDenial reports whether the error is the user actively refusing
// the consent dialog (code 1). Retrying a denial would only spam
// another dialog, so callers must not.
func IsUserDenial(err error) bool {
	var d *DeclinedError
	return errors.As(err, &d) && d.Code == 1
}

// IsRetryableFailure reports whether a StartSession failure is worth
// one clean retry: the interaction broke without the user saying no
// (backend crash → code 2) or the portal connection died mid-call.
// Both are exactly what a crashed xdg-desktop-portal looks like — and
// the portal is bus-activated, so a fresh connection gets a fresh
// instance.
func IsRetryableFailure(err error) bool {
	if IsUserDenial(err) {
		return false
	}
	var d *DeclinedError
	if errors.As(err, &d) {
		return true // code 2 and any other non-denial code
	}
	// transport failures: dead peer, closed connection, timeouts
	return true
}

// requestAt runs one portal round trip.
func (a *Actor) requestAt(dest dbus.ObjectPath, method string, options map[string]dbus.Variant, leadArgs ...any) (map[string]dbus.Variant, error) {
	token := a.nextToken()
	options["handle_token"] = dbus.MakeVariant(token)
	predicted := a.predictedRequestPath(token)

	ch := make(chan *dbus.Signal, 8)
	matchOpts := []dbus.MatchOption{
		dbus.WithMatchInterface(ifaceRequest),
		dbus.WithMatchSender(portalBusName),
	}
	if err := a.conn.AddMatchSignal(matchOpts...); err != nil {
		return nil, err
	}
	// the match rule must not outlive the round trip: every request
	// used to leave another identical rule registered on the bus
	defer func() { _ = a.conn.RemoveMatchSignal(matchOpts...) }()
	a.conn.Signal(ch)
	defer a.conn.RemoveSignal(ch)

	callArgs := append([]any{}, leadArgs...)
	callArgs = append(callArgs, options)
	var handle dbus.ObjectPath
	if err := a.conn.Object(portalBusName, dest).Call(method, 0, callArgs...).Store(&handle); err != nil {
		return nil, fmt.Errorf("portal: %s: %w", method, err)
	}

	// a bare time.After would hold its timer (and the response
	// goroutine's frame) alive for the full two minutes of every
	// successful request too
	deadline := time.NewTimer(requestTimeout)
	defer deadline.Stop()
	for {
		select {
		case sig, ok := <-ch:
			if !ok {
				// godbus closes signal channels when the connection
				// dies; `continue` here once hot-spun until the full
				// deadline after a portal crash
				return nil, fmt.Errorf("portal: connection lost waiting for %s", method)
			}
			if sig.Name != ifaceRequest+".Response" {
				continue
			}
			if sig.Path != predicted && sig.Path != handle {
				continue
			}
			if len(sig.Body) < 2 {
				return nil, fmt.Errorf("portal: malformed response")
			}
			code, ok := sig.Body[0].(uint32)
			if !ok {
				return nil, fmt.Errorf("portal: malformed response code")
			}
			if code != 0 {
				return nil, &DeclinedError{Code: code, Method: method}
			}
			results, ok := sig.Body[1].(map[string]dbus.Variant)
			if !ok {
				return nil, fmt.Errorf("portal: malformed results")
			}
			return results, nil
		case <-a.ownerLost:
			// the portal bus name lost its owner mid-request: the
			// process died, and the Response we are waiting for can
			// never arrive now (this also covers the bus dying: the
			// watch goroutine's channel closes, and a closed channel
			// fires immediately — no nil-signal deref is possible)
			return nil, fmt.Errorf("portal: portal process died while waiting for %s", method)
		case <-deadline.C:
			return nil, fmt.Errorf("portal: response timeout waiting for %s", method)
		}
	}
}

// predictedRequestPath computes the request object path the way the
// REAL xdg-desktop-portal does (xdp-request.c): the sender's unique
// name with ':' skipped and '.' → '_', then a SLASH, then the token:
//
//	/org/freedesktop/portal/desktop/request/1_42/<token>
//
// The separator matters: an underscore here once meant the prediction
// never matched, and wingtip only received responses that were slower
// than its own method reply — instant responses (a restore-token fast
// path, SelectDevices on KDE) got dropped and hung for the full
// timeout.
func (a *Actor) predictedRequestPath(token string) dbus.ObjectPath {
	sender := ""
	if names := a.conn.Names(); len(names) > 0 {
		sender = names[0]
	}
	sender = strings.TrimPrefix(sender, ":")
	sender = strings.ReplaceAll(sender, ".", "_")
	if sender == "" {
		sender = "wingtip"
	}
	return dbus.ObjectPath("/org/freedesktop/portal/desktop/request/" + sender + "/" + token)
}

// notify issues a Notify* method: called on the PORTAL path with the
// session handle as the first argument (the session path exports only
// org.freedesktop.portal.Session).
func (a *Actor) notify(method string, args ...any) error {
	a.mu.Lock()
	session := a.session
	a.mu.Unlock()
	if session == "" {
		return fmt.Errorf("portal: no session")
	}
	full := append([]any{session, map[string]dbus.Variant{}}, args...)
	return a.conn.Object(portalBusName, portalPath).Call(ifaceRemote+"."+method, 0, full...).Err
}

// normToLogical maps normalized 0..1000 onto the stream's logical space.
func (a *Actor) normToLogical(n int, max int) float64 {
	if max <= 0 {
		return 0
	}
	return float64(n) / 1000.0 * float64(max)
}

// streamID is the PipeWire stream node absolute motion is relative to
// (the RemoteDesktop spec's third argument). Combined sessions carry at
// least one stream; RemoteDesktop-only sessions have none, where 0 asks
// the portal to use the whole desktop.
func (a *Actor) streamID() uint32 {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, s := range a.streams {
		if s.NodeID != 0 {
			return s.NodeID
		}
	}
	return 0
}

// Click moves and clicks at normalized (x, y).
func (a *Actor) Click(x, y int) error {
	if err := a.moveTo(x, y); err != nil {
		return err
	}
	time.Sleep(15 * time.Millisecond)
	if err := a.notify("NotifyPointerButton", int32(0x110) /*BTN_LEFT*/, uint32(1)); err != nil {
		return err
	}
	time.Sleep(15 * time.Millisecond)
	return a.notify("NotifyPointerButton", int32(0x110), uint32(0))
}

// DoubleClick double-clicks at normalized (x, y).
func (a *Actor) DoubleClick(x, y int) error {
	if err := a.Click(x, y); err != nil {
		return err
	}
	time.Sleep(40 * time.Millisecond)
	return a.Click(x, y)
}

// moveTo drives the pointer to normalized (x, y): absolute motion when
// the session has a stream, relative deltas when it does not (an
// input-only session has no stream geometry, and the core rejects
// absolute coordinates that fall outside a stream — "Invalid
// position"). Relative deltas are applied to a virtual position seeded
// at the logical center.
func (a *Actor) moveTo(x, y int) error {
	a.mu.Lock()
	w, h := a.streamW, a.streamH
	inputOnly := len(a.streams) == 0
	a.mu.Unlock()
	if !inputOnly {
		return a.notify("NotifyPointerMotionAbsolute", a.streamID(), a.normToLogical(x, w), a.normToLogical(y, h))
	}
	tx := float64(x) * float64(w) / 1000
	ty := float64(y) * float64(h) / 1000
	// clamp like the compositor does: the real pointer stops at the
	// screen edge, and an unclamped virtual position accumulates a
	// permanent offset from every clamped move
	if tx < 0 {
		tx = 0
	} else if tx > float64(w) {
		tx = float64(w)
	}
	if ty < 0 {
		ty = 0
	} else if ty > float64(h) {
		ty = float64(h)
	}
	a.mu.Lock()
	if !a.haveV {
		a.vx = float64(w) / 2
		a.vy = float64(h) / 2
		a.haveV = true
	}
	dx, dy := tx-a.vx, ty-a.vy
	a.vx, a.vy = tx, ty
	a.mu.Unlock()
	return a.notify("NotifyPointerMotion", dx, dy)
}

// RightClick right-clicks at normalized (x, y).
func (a *Actor) RightClick(x, y int) error {
	if err := a.moveTo(x, y); err != nil {
		return err
	}
	time.Sleep(15 * time.Millisecond)
	if err := a.notify("NotifyPointerButton", int32(0x111) /*BTN_RIGHT*/, uint32(1)); err != nil {
		return err
	}
	time.Sleep(15 * time.Millisecond)
	return a.notify("NotifyPointerButton", int32(0x111), uint32(0))
}

// Move hovers the pointer.
func (a *Actor) Move(x, y int) error {
	return a.moveTo(x, y)
}

// Drag presses, moves and releases.
func (a *Actor) Drag(x1, y1, x2, y2 int) error {
	if err := a.moveTo(x1, y1); err != nil {
		return err
	}
	if err := a.notify("NotifyPointerButton", int32(0x110), uint32(1)); err != nil {
		return err
	}
	steps := 8
	for i := 1; i <= steps; i++ {
		x := x1 + (x2-x1)*i/steps
		y := y1 + (y2-y1)*i/steps
		if err := a.moveTo(x, y); err != nil {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
	return a.notify("NotifyPointerButton", int32(0x110), uint32(0))
}

// Scroll scrolls: positive dy scrolls down (axis 0).
func (a *Actor) Scroll(dx, dy int) error {
	steps := clampSteps(dy)
	if steps == 0 && dy != 0 {
		steps = 1
	}
	for i := 0; i < steps; i++ {
		if err := a.notify("NotifyPointerAxis", float64(0), float64(dy)/100.0*12.0/float64(steps)); err != nil {
			return err
		}
		if err := a.notify("NotifyPointerAxisDiscrete", uint32(0), int32(sign(dy))); err != nil {
			return err
		}
	}
	if dx != 0 {
		_ = dx // horizontal scroll uses axis 1 (kept minimal in v0.1)
	}
	return nil
}

// Type types text through evdev keycodes with the shift level applied:
// "Hello" must not type "hello", and "a:b" must not fail on ':'.
func (a *Actor) Type(text string) error {
	for _, r := range text {
		code, shift, ok := evdevCode(r)
		if !ok {
			return fmt.Errorf("portal: no keycode for %q", r)
		}
		if shift {
			if err := a.notify("NotifyKeyboardKeycode", int32(keyLeftShift), uint32(1)); err != nil {
				return err
			}
		}
		if err := a.notify("NotifyKeyboardKeycode", int32(code), uint32(1)); err != nil {
			return err
		}
		if err := a.notify("NotifyKeyboardKeycode", int32(code), uint32(0)); err != nil {
			return err
		}
		if shift {
			if err := a.notify("NotifyKeyboardKeycode", int32(keyLeftShift), uint32(0)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Key injects a combo by name.
func (a *Actor) Key(combo string) error {
	codes, err := comboToCodes(combo)
	if err != nil {
		return err
	}
	for _, c := range codes {
		if err := a.notify("NotifyKeyboardKeycode", int32(c), uint32(1)); err != nil {
			return err
		}
	}
	for i := len(codes) - 1; i >= 0; i-- {
		if err := a.notify("NotifyKeyboardKeycode", int32(codes[i]), uint32(0)); err != nil {
			return err
		}
	}
	return nil
}

func clampSteps(d int) int {
	n := d / 100
	if n < 0 {
		n = -n
	}
	if n > 20 {
		n = 20
	}
	return n
}

func sign(d int) int {
	if d < 0 {
		return -1
	}
	return 1
}

// letterCodes maps one ASCII letter to its Linux event code — the
// keyboard is QWERTY-numbered, NOT alphabetical (KEY_A is 30, KEY_B is
// 48, KEY_M is 50): 30+(r-'a') typed the wrong key for nearly every
// letter. The same table lives in internal/takeover for the uinput path.
var letterCodes = map[rune]uint32{
	'q': 16, 'w': 17, 'e': 18, 'r': 19, 't': 20, 'y': 21, 'u': 22, 'i': 23, 'o': 24, 'p': 25,
	'a': 30, 's': 31, 'd': 32, 'f': 33, 'g': 34, 'h': 35, 'j': 36, 'k': 37, 'l': 38,
	'z': 44, 'x': 45, 'c': 46, 'v': 47, 'b': 48, 'n': 49, 'm': 50,
}

// evdevCode maps ASCII runes to Linux key codes plus the shift level
// (the same mapping the uinput backend uses, so the two input paths
// type identically). Uppercase letters and the shifted symbol row return
// shift=true.
func evdevCode(r rune) (code uint32, shift bool, ok bool) {
	if r >= 'a' && r <= 'z' {
		return letterCodes[r], false, true
	}
	if r >= 'A' && r <= 'Z' {
		return letterCodes[r+('a'-'A')], true, true
	}
	if r >= '1' && r <= '9' {
		return uint32(2 + int(r-'1')), false, true
	}
	if r == '0' {
		return 11, false, true
	}
	if r == ' ' {
		return 57, false, true
	}
	if r == '\n' {
		return 28, false, true
	}
	if r == '\t' {
		return 15, false, true
	}
	type sym struct {
		code  uint32
		shift bool
	}
	specials := map[rune]sym{
		'!': {2, true}, '@': {3, true}, '#': {4, true}, '$': {5, true},
		'%': {6, true}, '^': {7, true}, '&': {8, true}, '*': {9, true},
		'(': {10, true}, ')': {11, true}, '-': {12, false}, '_': {12, true},
		'=': {13, false}, '+': {13, true}, '[': {26, false}, ']': {27, false},
		'{': {26, true}, '}': {27, true}, ';': {39, false}, ':': {39, true},
		'\'': {40, false}, '"': {40, true}, '`': {41, false}, '~': {41, true},
		',': {51, false}, '<': {51, true}, '.': {52, false}, '>': {52, true},
		'/': {53, false}, '?': {53, true}, '\\': {43, false}, '|': {43, true},
	}
	if sp, found := specials[r]; found {
		return sp.code, sp.shift, true
	}
	return 0, false, false
}

// comboToCodes expands "ctrl+alt+t" into keycodes. Shift is PREPENDED
// when a member needs it (so ctrl+question injects ctrl+shift+slash —
// the shifted form of the same key — rather than ctrl+slash).
func comboToCodes(combo string) ([]uint32, error) {
	parts := strings.Split(combo, "+")
	var codes []uint32
	needShift := false
	for _, p := range parts {
		p = strings.TrimSpace(strings.ToLower(p))
		if p == "" {
			continue
		}
		var code uint32
		switch p {
		case "ctrl", "control":
			code = 29
		case "shift":
			code = 42
		case "alt":
			code = 56
		case "super", "win", "meta":
			code = 125
		default:
			if len(p) == 1 {
				c, shift, ok := evdevCode(rune(p[0]))
				if !ok {
					return nil, fmt.Errorf("portal: unknown key %q", p)
				}
				if shift {
					needShift = true
				}
				code = c
			} else {
				c, ok := namedKeyCode(p)
				if !ok {
					return nil, fmt.Errorf("portal: unknown key %q", p)
				}
				code = c
			}
		}
		codes = append(codes, code)
	}
	if len(codes) == 0 {
		return nil, fmt.Errorf("portal: empty combo")
	}
	if needShift {
		// the shifted member must be typed through Shift: prepend it so
		// the chord is e.g. ctrl+shift+slash, not ctrl+slash
		codes = append([]uint32{42 /* KEY_LEFTSHIFT */}, codes...)
	}
	return codes, nil
}

func namedKeyCode(name string) (uint32, bool) {
	switch name {
	case "enter", "return":
		return 28, true
	case "esc", "escape":
		return 1, true
	case "tab":
		return 15, true
	case "space":
		return 57, true
	case "backspace":
		return 14, true
	case "delete", "del":
		return 111, true
	case "home":
		return 102, true
	case "end":
		return 107, true
	case "pageup":
		return 104, true
	case "pagedown":
		return 109, true
	case "up":
		return 103, true
	case "down":
		return 108, true
	case "left":
		return 105, true
	case "right":
		return 106, true
	}
	if strings.HasPrefix(name, "f") && len(name) >= 2 {
		f := 0
		for _, c := range name[1:] {
			if c < '0' || c > '9' {
				return 0, false
			}
			f = f*10 + int(c-'0')
		}
		if f >= 1 && f <= 12 {
			return uint32(58 + f), true
		}
	}
	return 0, false
}

var _ agent.Actor = (*Actor)(nil)
