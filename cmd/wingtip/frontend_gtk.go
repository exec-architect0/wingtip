//go:build gtk

package main

import (
	"context"
	"fmt"
	"os"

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

// feedGUI translates bus events into transcript lines and pill text.
func feedGUI(events <-chan bus.Event, g *ui.GTKFrontend) {
	for e := range events {
		switch v := e.(type) {
		case bus.TaskStarted:
			g.Print("▶ task: " + v.Objective)
			g.SetPill("▶ " + v.Objective)
		case bus.StepDone:
			mark := "+"
			if !v.Executed {
				mark = "~"
			}
			g.Print("  " + mark + " " + v.Action)
			g.SetPill("  " + mark + " " + v.Action)
		case bus.TaskDone:
			g.Print("ok  done: " + v.Summary)
			g.SetPill("done: " + v.Summary)
		case bus.TaskFailed:
			g.Print("x  failed: " + v.Reason)
			g.SetPill("failed: " + v.Reason)
		case bus.Paused:
			g.Print("|| paused (you have control)")
			g.SetPill("|| paused")
		case bus.Resumed:
			g.Print(">  resumed")
			g.SetPill("listening")
		}
	}
}
