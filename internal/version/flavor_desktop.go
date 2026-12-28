//go:build desktop

package version

// Flavor is the release flavor this binary was built as — see
// flavor_default.go. The desktop build adds GNOME portal capture (cgo,
// libpipewire) on top of the GTK4 chat.
const Flavor = "desktop"
