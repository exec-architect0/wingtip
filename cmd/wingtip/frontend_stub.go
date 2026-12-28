//go:build !gtk

package main

import (
	"fmt"
	"os"

	"github.com/exec-architect0/wingtip/internal/config"
)

// newFrontend in the pure build: the terminal chat. A config that asks
// for the GTK chat is answered with an explanation, never a crash.
func newFrontend(c config.Config) frontEnd {
	if c.UI.Chat == "gtk" || c.UI.Chat == "gui" {
		fmt.Fprintln(os.Stderr, "this wingtip binary has no GTK chat (pure build); using the terminal")
	}
	return &termUI{}
}
