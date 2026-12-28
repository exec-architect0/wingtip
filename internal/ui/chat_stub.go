//go:build !gtk

package ui

// ChatBackend reports which chat front end this build uses; the pure
// build only has the terminal.
func ChatBackend() string {
	return "terminal (pure build; rebuild with make build-desktop for the GTK chat)"
}
