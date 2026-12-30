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
// header. The formatting lives here so the chat reads as a
// conversation — the model's speech lines appear as the agent's
// replies (they once reached only a transient tooltip, which read as
// the agent answering with silence), and every silent path (retries,
// protocol errors, the thinking turn itself) now shows something.
//
// The thinking ticker exists because "thinking…" with no elapsed time
// is indistinguishable from a dead app: a slow local VLM can spend
// minutes on image prefill, and the user must be able to TELL a live
// long turn ("thinking… 40s") from a hang ("thinking… 300s") — the
// field report was "it just shows thinking at the top infinitely".
func feedGUI(events <-chan bus.Event, g *ui.GTKFrontend) {
	var turnTicker *time.Ticker
	var turnStart time.Time
	stopTicker := func() {
		if turnTicker != nil {
			turnTicker.Stop()
			turnTicker = nil
		}
	}
	defer stopTicker()
	for e := range events {
		// any of these events means the turn produced something —
		// "thinking" is over the moment the agent has news
		switch e.(type) {
		case bus.Said, bus.Notice, bus.StepDone, bus.TaskDone,
			bus.TaskFailed, bus.Stopped, bus.Paused, bus.Resumed:
			stopTicker()
		}
		switch v := e.(type) {
		case bus.TaskStarted:
			g.UserSaid(v.Objective)
			g.SetStatus("on it — looking at your screen…")
		case bus.TurnStarted:
			stopTicker() // a previous turn's ticker, if any
			turnStart = time.Now()
			g.SetStatus("thinking…")
			turnTicker = time.NewTicker(10 * time.Second)
			go func(t *time.Ticker) {
				for range t.C {
					g.SetStatus(fmt.Sprintf("thinking… %ds", int(time.Since(turnStart).Seconds())))
				}
			}(turnTicker)
		case bus.Said:
			g.Say(v.Text)
			g.SetStatus("listening")
		case bus.Notice:
			g.NoticeLine(v.Text)
		case bus.UserSteered:
			// words that steer a running (or paused) task are the
			// user's words and belong in the conversation — they once
			// vanished into the task transcript with no signal at all
			g.UserSaid(v.Text)
		case bus.StepDone:
			g.Action(v.Action, v.Executed)
			g.SetStatus(v.Action)
		case bus.TaskDone:
			// the reply itself already scrolled past as Said lines;
			// this is the completion mark
			g.Outcome(true, "done")
			g.SetStatus("listening")
		case bus.TaskFailed:
			g.Outcome(false, "failed: "+v.Reason)
			g.SetStatus("listening")
		case bus.Stopped:
			g.Outcome(true, "stopped")
			g.SetStatus("listening")
		case bus.Paused:
			g.NoticeLine("paused — you have control")
			g.SetStatus("paused")
			g.SetPaused(true)
		case bus.Resumed:
			g.SetStatus("listening")
			g.SetPaused(false)
		}
	}
}

// Label names the GTK front end in the startup log.
func (f *gtkFE) Label() string { return "gtk chat window" }
