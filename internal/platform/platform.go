// Package platform detects the session, compositor, DPI/scale and
// hardware-input permissions, and powers `wingtip doctor` with exact
// fix commands. Pure logic, unit-testable via env overrides.
package platform

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// SessionType is the display session flavor.
type SessionType int

const (
	SessionUnknown SessionType = iota
	SessionWayland
	SessionX11
	SessionHeadless
)

func (s SessionType) String() string {
	switch s {
	case SessionWayland:
		return "wayland"
	case SessionX11:
		return "x11"
	case SessionHeadless:
		return "headless"
	}
	return "unknown"
}

// Session is the detected desktop environment.
type Session struct {
	Type           SessionType
	Desktop        string // XDG_CURRENT_DESKTOP (KDE, GNOME, sway…)
	Compositor     string // best-effort guess for reporting
	WaylandDisplay string
	XDisplay       string
	Scale          float64
}

// Detect inspects the environment (parameters are injectable for tests;
// empty strings mean "read the real environment").
func Detect(env map[string]string) Session {
	get := func(k string) string {
		if v, ok := env[k]; ok {
			return v
		}
		return os.Getenv(k)
	}
	s := Session{
		Desktop:        get("XDG_CURRENT_DESKTOP"),
		WaylandDisplay: get("WAYLAND_DISPLAY"),
		XDisplay:       get("DISPLAY"),
	}
	switch {
	case get("XDG_SESSION_TYPE") == "wayland" || s.WaylandDisplay != "":
		s.Type = SessionWayland
	case s.XDisplay != "":
		s.Type = SessionX11
	default:
		s.Type = SessionHeadless
	}
	s.Compositor = compositorGuess(s)
	s.Scale = ScaleFactor(get, s)
	return s
}

func compositorGuess(s Session) string {
	d := strings.ToLower(s.Desktop)
	switch {
	case strings.Contains(d, "kde"):
		if s.Type == SessionWayland {
			return "kwin_wayland (Plasma)"
		}
		return "kwin_x11 (Plasma)"
	case strings.Contains(d, "gnome"):
		if s.Type == SessionWayland {
			return "mutter (GNOME)"
		}
		return "GNOME on Xorg"
	case strings.Contains(d, "sway"):
		return "sway (wlroots)"
	case strings.Contains(d, "hyprland"):
		return "Hyprland (wlroots)"
	case strings.Contains(d, "river"):
		return "river (wlroots)"
	case strings.Contains(d, "niri"):
		return "niri"
	case strings.Contains(d, "labwc"):
		return "labwc (wlroots)"
	case strings.Contains(d, "xfce"):
		return "xfce (X11)"
	case strings.Contains(d, "i3"):
		return "i3 (X11)"
	case s.Type == SessionWayland:
		return "wlroots-compatible"
	case s.Type == SessionX11:
		return "X11"
	}
	return "unknown"
}

// ScaleFactor computes the HiDPI scale: explicit env (GDK_SCALE /
// wingtip's own config value wins — passed via get("WINGTIP_SCALE")),
// else Xft.dpi heuristic (via get("XFT_DPI")), else 1.
func ScaleFactor(get func(string) string, s Session) float64 {
	if v := get("WINGTIP_SCALE"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			return f
		}
	}
	if v := get("GDK_SCALE"); v != "" {
		if i, err := strconv.Atoi(v); err == nil && i > 0 {
			return float64(i)
		}
	}
	if v := get("XFT_DPI"); v != "" {
		if dpi, err := strconv.Atoi(strings.TrimSpace(strings.TrimSuffix(v, "dpi"))); err == nil && dpi > 0 {
			f := float64(dpi) / 96.0
			if f >= 1 && f <= 4 {
				return f
			}
		}
	}
	return 1
}

// Check is one doctor row.
type Check struct {
	Name   string
	Detail string
	OK     bool
	Fix    string // exact one-line fix command, empty when OK
}

// Doctor assembles the doctor report rows for the detected session.
// probe supplies environment facts (injectable for tests).
func Doctor(sess Session, probe func(string) string) []Check {
	var checks []Check
	add := func(name, detail string, ok bool, fix string) {
		checks = append(checks, Check{Name: name, Detail: detail, OK: ok, Fix: fix})
	}

	add("session", sess.Type.String()+" "+compositorHint(sess), sess.Type != SessionHeadless, "")
	if sess.Type == SessionWayland {
		add("compositor", sess.Compositor, true, "")
		add("wayland display", sess.WaylandDisplay, sess.WaylandDisplay != "", "")
	}
	if sess.Type == SessionX11 || sess.XDisplay != "" {
		add("x display", sess.XDisplay, sess.XDisplay != "", "start an X session or run wingtip inside one")
	}
	add("scale", fmt.Sprintf("%.2fx", sess.Scale), true, "")

	// capture/input backend selection (informational)
	switch sess.Type {
	case SessionX11:
		add("capture", "XShm (MIT-SHM)", true, "")
		add("input", "XTest", true, "")
		add("overlay", "override-redirect + XShape click-through", true, "")
	case SessionWayland:
		// the capture row reflects what the compositor ACTUALLY
		// advertises (probed live by cmdDoctor) — a hardcoded
		// "✓ screencopy / ext-image-copy" once printed on a desktop
		// whose kwin has neither protocol, while the run died at the
		// portal capture path
		switch probe("wl_capture") {
		case "screencopy":
			add("capture", "wlr-screencopy (compositor protocol)", true, "")
		case "ext":
			add("capture", "ext-image-copy-capture (compositor protocol)", true, "")
		case "none":
			ok := probe("portal_probe") == "ok"
			add("capture", "portal ScreenCast (this compositor advertises no capture protocol)", ok,
				"capture depends entirely on the portal granting a screen — verify with `wingtip doctor --consent`")
		}
		// the input row reflects a REAL portal round trip when the
		// probe ran (cmdDoctor); before, it was hardcoded ✓ while the
		// actual run failed on the very same machine
		if v := probe("portal_probe"); v == "ok" {
			add("input", "portal RemoteDesktop (round trip verified; consent asked once per session)", true, "")
		} else if v, ok := strings.CutPrefix(probe("portal_probe"), "fail:"); ok {
			add("input", "portal RemoteDesktop: "+v, false,
				"the portal refused a side-effect-free round trip — usually the desktop backend is not running: systemctl --user status xdg-desktop-portal xdg-desktop-portal-kde (or -gnome / -wlr)")
		} else if probe("uinput_writable") == "yes" {
			add("input", "portal RemoteDesktop (probe unavailable; uinput fallback ready)", true, "")
		} else {
			// no probe ran AND uinput is dead: claiming input works
			// here was the last doctor lie this section told
			add("input", "portal RemoteDesktop (probe unavailable; /dev/uinput not writable)", false,
				"start xdg-desktop-portal, or enable the uinput fallback: sudo usermod -aG input $USER && sudo chmod 0660 /dev/uinput")
		}
		add("overlay", "layer-shell (click-through tooltip)", true, "")
	}

	// chat front end (informational)
	if v := probe("chat"); v != "" {
		add("chat", v, true, "")
	}

	// hardware takeover permissions
	evdevOK := probe("evdev_readable") == "yes"
	add("takeover (evdev)",
		"/dev/input/event* readable",
		evdevOK,
		"sudo usermod -aG input $USER  # then re-login (X11 falls back to a pointer-motion monitor automatically)")
	if probe("uinput_writable") != "yes" {
		add("uinput", "/dev/uinput writable (optional input fallback)", false,
			"sudo usermod -aG input $USER && sudo chmod 0660 /dev/uinput  # then re-login")
	}

	// portals. DefaultProbe cannot reach the bus itself, so "maybe"
	// (portal backends installed under /usr/share/xdg-desktop-portal)
	// still counts as present — reporting "not found" on machines
	// where the portal is installed was exactly backwards
	if v := probe("portal_probe"); v == "ok" {
		add("xdg-desktop-portal", "available (real round trip verified)", true, "")
	} else if v, isFail := strings.CutPrefix(probe("portal_probe"), "fail:"); isFail {
		// the probe FAILED: a directory stat must not print ✓ next to
		// it — that contradiction is exactly what hid broken portals
		add("xdg-desktop-portal", "present but refused a round trip: "+v, false,
			"systemctl --user status xdg-desktop-portal xdg-desktop-portal-kde (or -gnome / -wlr)")
	} else if v := probe("portal"); v == "yes" || v == "maybe" {
		add("xdg-desktop-portal", "available (ScreenCast/RemoteDesktop)", true, "")
	} else if sess.Type == SessionWayland {
		add("xdg-desktop-portal", "not found", false,
			"sudo apt install xdg-desktop-portal xdg-desktop-portal-gtk   # or the -kde / -wlr flavor for your desktop")
	}

	// voice tooling (optional; probes filled by the voice stack)
	if v := probe("stt_engine"); v != "" {
		add("voice.stt", v, true, "")
	} else {
		add("voice.stt", "not installed (optional)", false, "wingtip voice init")
	}
	if v := probe("tts_engine"); v != "" {
		add("voice.tts", v, true, "")
	} else {
		add("voice.tts", "not installed (optional)", false, "wingtip voice init")
	}

	return checks
}

func compositorHint(s Session) string {
	if s.Desktop != "" {
		return "(" + s.Desktop + ")"
	}
	return ""
}

// RenderDoctor formats the doctor report.
func RenderDoctor(checks []Check) string {
	var b strings.Builder
	fmt.Fprintln(&b, "wingtip doctor")
	for _, c := range checks {
		mark := "✓"
		if !c.OK {
			mark = "✗"
		}
		fmt.Fprintf(&b, "  %-18s: %s %s\n", c.Name, mark, c.Detail)
		// a fix line under a ✓ is noise (and once made passing checks
		// look like failures); fixes belong to failures only
		if c.Fix != "" && !c.OK {
			fmt.Fprintf(&b, "    fix: %s\n", c.Fix)
		}
	}
	return b.String()
}

// DefaultProbe probes the real machine.
func DefaultProbe() func(string) string {
	return func(key string) string {
		switch key {
		case "evdev_readable":
			if matches, _ := filepath.Glob("/dev/input/event*"); len(matches) > 0 {
				for _, m := range matches {
					f, err := os.Open(m)
					if err != nil {
						continue
					}
					f.Close()
					return "yes"
				}
			}
			return "no"
		case "uinput_writable":
			f, err := os.OpenFile("/dev/uinput", os.O_RDWR, 0)
			if err != nil {
				return "no"
			}
			f.Close()
			return "yes"
		case "portal":
			// D-Bus probe handled by the caller (needs a bus); text probe:
			if _, err := os.Stat("/usr/share/xdg-desktop-portal/portals"); err == nil {
				return "maybe"
			}
			return "no"
		}
		return ""
	}
}
