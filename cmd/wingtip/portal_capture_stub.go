//go:build !desktop

package main

import (
	"github.com/exec-architect0/wingtip/internal/pipewire"
	"github.com/exec-architect0/wingtip/internal/portal"
)

// portalCapture is the pure-Go build's answer: the portal granted a
// ScreenCast stream, but capturing it needs libpipewire — link the
// desktop build.
func portalCapture(p *portal.Actor) (portalStreamCapturer, error) {
	_ = p
	return nil, pipewire.ErrUnavailable
}
