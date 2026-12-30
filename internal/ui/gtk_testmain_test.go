//go:build gtk

package ui

import (
	"os"
	"testing"
)

// TestMain defaults the GTK test binary to the CAIRO renderer: on a
// GL-less Xvfb the GL renderer dies at window present with an X
// BadAccess (GLX make-current), which kills the whole test process.
// The e2e harnesses pin GSK_RENDERER=cairo for the same reason; an
// explicit GSK_RENDERER from the environment always wins.
func TestMain(m *testing.M) {
	if os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "" {
		if os.Getenv("GSK_RENDERER") == "" {
			os.Setenv("GSK_RENDERER", "cairo")
		}
	}
	os.Exit(m.Run())
}
