package x11

import (
	"context"
	"sync"
	"time"

	"github.com/jezek/xgb/xproto"
)

// TakeoverMonitor is the X11 hardware-takeover guard: it polls the root
// pointer position on a light interval (never pixel loops) and emits an
// event whenever the pointer moved WITHOUT wingtip injecting recently —
// i.e., a human grabbed the mouse. Pointer motion within
// injectionGrace of an injection by wingtip's own Actor is ignored.
//
// evdev (/dev/input/event*, see internal/takeover) is preferred when
// readable; this monitor is the X11-anywhere fallback.
type TakeoverMonitor struct {
	conn   *Conn
	actor  *Actor
	events chan struct{}
	poll   time.Duration
	grace  time.Duration

	lastX, lastY int16
	started      bool
	mu           sync.Mutex
}

// NewTakeoverMonitor wires the monitor to the input actor whose injections
// must be filtered.
func NewTakeoverMonitor(conn *Conn, actor *Actor) *TakeoverMonitor {
	return &TakeoverMonitor{
		conn:   conn,
		actor:  actor,
		events: make(chan struct{}, 16),
		poll:   200 * time.Millisecond,
		grace:  350 * time.Millisecond,
	}
}

// Events yields a value whenever physical (non-wingtip) input is detected.
func (m *TakeoverMonitor) Events() <-chan struct{} { return m.events }

// Run polls until ctx is done.
func (m *TakeoverMonitor) Run(ctx context.Context) {
	m.mu.Lock()
	first := !m.started
	m.started = true
	m.mu.Unlock()
	if first {
		if r, err := xproto.QueryPointer(m.conn.c, m.conn.root).Reply(); err == nil {
			m.lastX, m.lastY = r.RootX, r.RootY
		}
	} else {
		return // one poller: a second Run would double events and race
	}
	tick := time.NewTicker(m.poll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			r, err := xproto.QueryPointer(m.conn.c, m.conn.root).Reply()
			if err != nil {
				continue
			}
			moved := r.RootX != m.lastX || r.RootY != m.lastY
			m.lastX, m.lastY = r.RootX, r.RootY
			if !moved {
				continue
			}
			if time.Since(time.UnixMilli(m.actor.LastInjection())) < m.grace {
				continue // our own injection (or ambiguous): ignore
			}
			select {
			case m.events <- struct{}{}:
			default:
			}
		}
	}
}

// Close stops the monitor.
func (m *TakeoverMonitor) Close() {}
