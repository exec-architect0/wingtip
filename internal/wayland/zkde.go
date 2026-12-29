package wayland

import (
	"errors"
	"fmt"
	"os"
	"time"
)

// BindGlobal binds any advertised global at the given version and
// returns the new object id. Exposed for test tooling that drives
// protocols wingtip itself does not use.
func (c *Client) BindGlobal(g Global, version uint32) (uint32, error) {
	if g.Interface == "" {
		return 0, errors.New("wayland: empty global")
	}
	return c.bind(g, version)
}

// ZkdeRequestOutputStream requests a screencast stream of the given
// wl_output through KDE kwin's private zkde_screencast_unstable_v1
// protocol (registry request 0: new_id stream, wl_output, uint pointer
// mode), then waits (bounded) for the stream's `created` event, which
// carries the pipewire node id of kwin's real screencast source.
//
// The protocol is what xdg-desktop-portal-kde binds on a Plasma
// desktop; test tooling uses it to make kwin create the one true
// source wingtip's capture meets in production — kwin's own
// negotiation, buffers and frame content.
func (c *Client) ZkdeRequestOutputStream(mgrID uint32, output Global, pointerMode uint32) (streamID, node uint32, err error) {
	// kwin's request wants a BOUND wl_output object: use the first
	// output this client bound at startup
	c.mu.Lock()
	outs := append([]uint32(nil), c.outputIDs...)
	c.mu.Unlock()
	if len(outs) == 0 {
		return 0, 0, errors.New("wayland: no bound wl_output for the screencast request")
	}
	streamID = c.conn.NewID()
	done := make(chan result, 1)
	c.conn.Register(streamID, "zkde_screencast_stream_unstable_v1", func(opcode uint16, r *Reader, _ []*os.File) {
		switch opcode {
		case 1: // created: the pipewire node id
			done <- result{node: r.Uint32()}
		case 2: // failed: human-readable reason
			done <- result{err: fmt.Errorf("kwin: %s", r.String())}
		}
	})
	if err := c.conn.Request(mgrID, 0, ObjectRef(streamID), ObjectRef(outs[0]), pointerMode); err != nil {
		return 0, 0, fmt.Errorf("stream_output request: %w", err)
	}
	select {
	case res := <-done:
		return streamID, res.node, res.err
	case <-time.After(5 * time.Second):
		return 0, 0, errors.New("kwin never answered the screencast request")
	}
}

type result struct {
	node uint32
	err  error
}
