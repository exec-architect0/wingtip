package platform

import (
	"strings"
	"testing"
)

func TestDetectX11(t *testing.T) {
	s := Detect(map[string]string{
		"XDG_SESSION_TYPE":    "x11",
		"DISPLAY":             ":0",
		"XDG_CURRENT_DESKTOP": "XFCE",
	})
	if s.Type != SessionX11 || s.Desktop != "XFCE" {
		t.Fatalf("%+v", s)
	}
	if s.Scale != 1 {
		t.Fatalf("scale %v", s.Scale)
	}
}

func TestDetectWayland(t *testing.T) {
	s := Detect(map[string]string{
		"WAYLAND_DISPLAY":     "wayland-0",
		"XDG_CURRENT_DESKTOP": "Hyprland",
	})
	if s.Type != SessionWayland || !strings.Contains(s.Compositor, "Hyprland") {
		t.Fatalf("%+v", s)
	}
}

func TestDetectHeadless(t *testing.T) {
	// explicit empty env: do not leak the ambient DISPLAY
	s := Detect(map[string]string{
		"DISPLAY": "", "WAYLAND_DISPLAY": "", "XDG_SESSION_TYPE": "", "XDG_CURRENT_DESKTOP": "",
		"GDK_SCALE": "", "WINGTIP_SCALE": "", "XFT_DPI": "",
	})
	if s.Type != SessionHeadless {
		t.Fatalf("%+v", s)
	}
}

func TestScaleFromEnv(t *testing.T) {
	env := map[string]string{"XDG_SESSION_TYPE": "x11", "DISPLAY": ":0", "WINGTIP_SCALE": "1.78"}
	if s := Detect(env); s.Scale != 1.78 {
		t.Fatalf("scale %v", s.Scale)
	}
	env["WINGTIP_SCALE"] = ""
	env["GDK_SCALE"] = "2"
	if s := Detect(env); s.Scale != 2 {
		t.Fatalf("scale %v", s.Scale)
	}
	env["GDK_SCALE"] = ""
	env["XFT_DPI"] = "168"
	if s := Detect(env); s.Scale != 1.75 {
		t.Fatalf("scale %v", s.Scale)
	}
}

func TestDoctorX11(t *testing.T) {
	s := Detect(map[string]string{"XDG_SESSION_TYPE": "x11", "DISPLAY": ":0"})
	probe := func(k string) string {
		switch k {
		case "evdev_readable":
			return "yes"
		case "uinput_writable":
			return "yes"
		case "portal":
			return "yes"
		case "stt_engine":
			return "sherpa-onnx parakeet-tdt-0.6b-v3 int8"
		}
		return ""
	}
	checks := Doctor(s, probe)
	for _, c := range []string{"session", "capture", "input", "overlay", "takeover (evdev)", "voice.stt"} {
		found := false
		for _, ck := range checks {
			if ck.Name == c {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("doctor missing check %q", c)
		}
	}
	rep := RenderDoctor(checks)
	if !strings.Contains(rep, "XShm") || !strings.Contains(rep, "✓") {
		t.Fatalf("report: %s", rep)
	}
}

func TestDoctorFixCommands(t *testing.T) {
	s := Detect(map[string]string{"XDG_SESSION_TYPE": "wayland", "WAYLAND_DISPLAY": "wayland-1"})
	probe := func(string) string { return "no" }
	checks := Doctor(s, probe)
	hasFix := false
	for _, c := range checks {
		if !c.OK && c.Fix != "" {
			hasFix = true
		}
	}
	if !hasFix {
		t.Fatal("failing checks must carry exact fix commands")
	}
}
