//go:build desktop

package main

import (
	"context"
	"fmt"

	"github.com/exec-architect0/wingtip/internal/pipewire"
	"github.com/exec-architect0/wingtip/internal/portal"
)

// portalCapture turns the RemoteDesktop session's ScreenCast stream
// into a capturer: the fd is the portal's private PipeWire remote, the
// stream target comes from the session (the serial since portal v6,
// else the node id).
func portalCapture(ctx context.Context, p *portal.Actor) (portalStreamCapturer, error) {
	streams := p.Streams()
	if len(streams) == 0 {
		return nil, fmt.Errorf("the portal granted input but no ScreenCast stream; allow screen sharing when the dialog asks")
	}
	s := streams[0]
	f, err := p.OpenPipeWireRemoteCtx(ctx)
	if err != nil {
		return nil, err
	}
	defer f.Close() // PipeWire keeps its own dup of the fd
	return pipewire.New(f.Fd(), s.Serial, s.NodeID)
}
