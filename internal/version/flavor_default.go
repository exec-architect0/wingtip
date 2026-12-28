//go:build !gtk && !desktop

package version

// Flavor is the release flavor this binary was built as: "headless"
// (pure Go, no GUI stack), "gtk" (GTK4 chat via purego dlopen) or
// "desktop" (portal capture + GTK4 chat, cgo). The self-updater needs
// it to download the matching tarball instead of silently replacing a
// GUI install with the headless build.
const Flavor = "headless"
