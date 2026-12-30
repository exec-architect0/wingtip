//go:build gtk

package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/exec-architect0/wingtip/internal/agent"
	"github.com/exec-architect0/wingtip/internal/bus"
	"github.com/exec-architect0/wingtip/internal/config"
	"github.com/exec-architect0/wingtip/internal/shell"
	"github.com/exec-architect0/wingtip/internal/ui"
)

// newFrontend picks the GTK chat when the desktop stack is loadable,
// the terminal chat otherwise. config chat = "auto" (the default),
// "gtk" (prefer, warn and fall back) or "tui" (never try).
func newFrontend(c config.Config) frontEnd {
	mode := c.UI.Chat
	if mode == "" || mode == "auto" || mode == "gtk" || mode == "gui" {
		if g, err := ui.NewGTKFrontend(); err == nil {
			return &gtkFE{g: g}
		} else if mode == "gtk" || mode == "gui" {
			fmt.Fprintf(os.Stderr, "gtk chat unavailable (%v); using the terminal\n", err)
		} else {
			// the auto fallback was once silent — a missing GTK library
			// then looked like wingtip hanging with no window and no
			// terminal chat
			fmt.Fprintf(os.Stderr, "gtk chat unavailable (%v); using the terminal chat (install gtk4 for the window)\n", err)
		}
	}
	return &termUI{}
}

// gtkFE adapts the GTK chat to the front-end contract.
type gtkFE struct {
	g *ui.GTKFrontend
}

func (f *gtkFE) Confirm(ctx context.Context, command string, risk shell.Risk) bool {
	return f.g.Confirm(ctx, command, fmt.Sprint(risk))
}

func (f *gtkFE) Ask(ctx context.Context, question string, options []string) (int, bool) {
	return f.g.Ask(ctx, question, options)
}

func (f *gtkFE) Serve(ctx context.Context, ag *agent.Agent) error {
	events, cancel := ag.Bus().Subscribe()
	defer cancel()
	go feedGUI(events, f.g)
	return f.g.Serve(ctx, ag)
}

// feedGUI translates bus events into the conversation and the status
// header. The status line is a STATE MACHINE with its own elapsed
// clock per state, per the field report's exact spec:
//
//	ready       waiting for a command (idle)
//	processing  the request is in flight, no byte back — the server is
//	            digesting the prompt and the screenshot (PREFILL)
//	thinking    the first content byte arrived — the model is actually
//	            generating
//	waiting     a timer is running (/W screen watch, /P pause)
//	paused      the takeover guard tripped
//	stopped     the user stopped the task
//
// …each with the exact seconds since it was entered. And ONLY while a
// job is actually running, "working… <elapsed>" is appended beside the
// state — the total clock since the job started.
//
// Why processing and thinking are separate: on a CPU-only box a big
// vision prefill can take minutes with ZERO bytes flowing. Before this
// split that state read "thinking" forever and the user had no way to
// tell a slow-but-alive prefill from a dead request — the report asked,
// in caps, WHY IS IT THINKING.
type guiPhase struct {
	phase   string
	phaseAt time.Time
	job     bool
	jobAt   time.Time
}

// fmtDur renders an elapsed time: "7s", "1m 5s", "2m 0s".
func fmtDur(d time.Duration) string {
	s := int(d.Seconds())
	if s < 60 {
		return fmt.Sprintf("%ds", s)
	}
	return fmt.Sprintf("%dm %ds", s/60, s%60)
}

// compose renders the status text: "<state> <elapsed>" plus
// " · working… <elapsed>" — but the working clock appears ONLY AND
// ONLY IF a job is running (the warm-up at startup must not read as
// work; it is preparation).
func (p *guiPhase) compose() string {
	s := p.phase + " " + fmtDur(time.Since(p.phaseAt))
	if p.job {
		s += " · working… " + fmtDur(time.Since(p.jobAt))
	}
	return s
}

func (p *guiPhase) set(phase string) {
	p.phase, p.phaseAt = phase, time.Now()
}

func feedGUI(events <-chan bus.Event, g *ui.GTKFrontend) {
	p := &guiPhase{phase: "ready", phaseAt: time.Now()}
	render := func() { g.SetStatus(p.compose()) }
	// the 1-second clock: every state's elapsed ticks, and a long
	// prefill ("processing 40s") is visibly ALIVE instead of reading
	// as a hang. One ticker, always running — status rendering is
	// cheap, and a state machine that forgets to tick is the bug this
	// whole redesign exists to kill.
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case t := <-ticker.C:
			_ = t
			// skip identical repeats only for the seconds-less states
			render()
		case e, ok := <-events:
			if !ok {
				return
			}
			dirty := true
			switch v := e.(type) {
			case bus.TaskStarted:
				g.UserSaid(v.Objective)
				p.job, p.jobAt = true, time.Now()
				p.set("processing")
			case bus.TurnStarted:
				// the pipeline is running: capture+settle then the model
				// call — ModelPhase refines processing→thinking the
				// moment the server emits
				if p.phase != "thinking" && p.phase != "processing" {
					p.set("processing")
				}
			case bus.ModelPhase:
				// processing (in flight, no bytes) vs thinking (first
				// byte arrived) — the report's core demand. "ready"
				// ends the startup warm-up.
				switch v.Phase {
				case "processing", "thinking":
					p.set(v.Phase)
				case "ready":
					// the warm-up finished; never overwrite a live
					// task's phase with it
					if !p.job {
						p.set("ready")
					}
				}
			case bus.Waiting:
				g.NoticeLine(v.Label)
				p.set("waiting")
			case bus.Said:
				g.Say(v.Text)
				dirty = false // speech does not change the phase
			case bus.Notice:
				g.NoticeLine(v.Text)
				dirty = false
			case bus.UserSteered:
				// words that steer a running (or paused) task are the
				// user's words and belong in the conversation — they
				// once vanished into the task transcript silently
				g.UserSaid(v.Text)
			case bus.StepDone:
				g.Action(v.Action, v.Executed)
				// the next model turn begins immediately; processing
				// will arrive on its own event. Don't flicker here.
				dirty = false
			case bus.TaskDone:
				// the reply already scrolled past as Said lines; this
				// is the completion mark
				g.Outcome(true, "done")
				p.job = false
				p.set("ready")
			case bus.TaskFailed:
				g.Outcome(false, "failed: "+v.Reason)
				p.job = false
				p.set("ready")
			case bus.Stopped:
				g.Outcome(true, "stopped")
				p.job = false
				p.set("stopped")
			case bus.Paused:
				g.NoticeLine("paused — you have control")
				p.set("paused")
				g.SetPaused(true)
			case bus.Resumed:
				p.set("processing")
				g.SetPaused(false)
			default:
				dirty = false
			}
			if dirty {
				render()
			}
		}
	}
}

// Label names the GTK front end in the startup log.
func (f *gtkFE) Label() string { return "gtk chat window" }

// LastSelfInput forwards the window's self-input timestamps to the
// takeover guard's correlation filter. The wrapper struct does not
// embed the frontend, and without this method the guard's selfInputOf
// type assertion silently returned nil — the correlation was NEVER live
// in the real binary (unit tests passed against the bare frontend), and
// every click on wingtip's own window paused the agent. This forwarding
// method is what makes the filter exist at all.
func (f *gtkFE) LastSelfInput() (time.Time, bool) { return f.g.LastSelfInput() }
