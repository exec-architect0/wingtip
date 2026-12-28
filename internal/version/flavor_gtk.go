//go:build gtk && !desktop

package version

// Flavor is the release flavor this binary was built as — see
// flavor_default.go. The gtk build carries the GTK4 chat window.
const Flavor = "gtk"
