//go:build !desktop

package pipewire

import (
	"context"

	"github.com/exec-architect0/wingtip/internal/agent"
)

// Capture is the pure-Go build's placeholder: it can never produce a
// frame. Use the desktop build (make build-desktop) to link
// libpipewire and capture the portal's ScreenCast streams.
type Capture struct{}

// New always fails with ErrUnavailable outside the desktop build.
func New(fd uintptr, serial uint64, node uint32) (*Capture, error) {
	_ = fd
	_ = serial
	_ = node
	return nil, ErrUnavailable
}

// Capture never runs; New fails first.
func (cap *Capture) Capture(ctx context.Context) (*agent.Frame, error) {
	return nil, ErrUnavailable
}

// Size reports nothing.
func (cap *Capture) Size() (int, int) { return 0, 0 }

// Close does nothing.
func (cap *Capture) Close() {}
