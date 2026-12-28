//go:build !gtk

package ui

import "errors"

// ErrGTKUnavailable is what the pure build answers instead of a native
// chat window: the GTK front end only exists in the desktop flavor.
var ErrGTKUnavailable = errors.New("the GTK chat needs the desktop build (make build-desktop)")

// GTKFrontend is a placeholder in the pure build; only its constructor
// is callable, and it only reports the limit.
type GTKFrontend struct{}

// NewGTKFrontend reports the build flavor's limits.
func NewGTKFrontend() (*GTKFrontend, error) { return nil, ErrGTKUnavailable }
