// Command wingtip runs the universal Linux computer-use agent: two
// independent loops, native X11/Wayland backends, a local model server
// constrained by one GBNF grammar, voice with in-app AEC, a click-through
// cursor tooltip, and a SHA256-verified atomic self-updater.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/exec-architect0/wingtip/build/grammar"
	"github.com/exec-architect0/wingtip/internal/config"
	"github.com/exec-architect0/wingtip/internal/llamacpp"
	"github.com/exec-architect0/wingtip/internal/llm"
	"github.com/exec-architect0/wingtip/internal/platform"
	"github.com/exec-architect0/wingtip/internal/portal"
	"github.com/exec-architect0/wingtip/internal/ui"
	"github.com/exec-architect0/wingtip/internal/update"
	"github.com/exec-architect0/wingtip/internal/version"
	"github.com/exec-architect0/wingtip/internal/voice"
	"github.com/exec-architect0/wingtip/internal/wayland"
)

func main() {
	args := os.Args[1:]
	cmd := "run"
	// flag-style global flags must be routed before the '-' heuristic
	// below, or "wingtip --version" would fall through to the agent
	// (starting the model server and popping portal consent instead of
	// printing one line)
	if len(args) > 0 {
		switch args[0] {
		case "--version", "-v":
			cmd = "version"
			args = args[1:]
		}
	}
	if cmd == "run" && len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		cmd = args[0]
		args = args[1:]
	}
	var err error
	switch cmd {
	case "run":
		err = cmdRun(args)
	case "doctor":
		err = cmdDoctor(args)
	case "init":
		err = cmdInit(args)
	case "update":
		err = cmdUpdate(args)
	case "uninstall":
		err = cmdUninstall(args)
	case "voice":
		err = cmdVoice(args)
	case "llama":
		err = cmdLlama(args)
	case "version", "--version", "-v":
		fmt.Printf("wingtip %s (%s flavor)\n", version.Build, version.Flavor)
	default:
		fmt.Fprintf(os.Stderr, "wingtip: unknown command %q\n\nUsage:\n  wingtip [run]   start the agent (default)\n  wingtip doctor  diagnose the environment\n  wingtip init    write a starter config\n  wingtip update  atomic self-update (SHA256-verified)\n  wingtip uninstall\n  wingtip voice init\n  wingtip llama init\n  wingtip version\n", cmd)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "wingtip: %v\n", err)
		os.Exit(1)
	}
}

func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	mode := fs.String("mode", "", "inference mode: local-server (your llama.cpp-compatible server) | managed (wingtip runs llama-server) | api (any OpenAI-compatible provider, no GBNF: syntax depends on the model)")
	baseURL := fs.String("base-url", "", "model endpoint base URL (local-server)")
	apiKey := fs.String("api-key", "", "API key of an authenticated self-hosted server (local-server)")
	model := fs.String("model", "", "model name (local-server)")
	repo := fs.String("repo", "", "HuggingFace GGUF repo (managed)")
	file := fs.String("file", "", "GGUF file in the repo (managed)")
	mmproj := fs.String("mmproj", "", "vision projector file in the repo (managed)")
	_ = fs.Parse(args)

	c, err := config.Load()
	if err != nil {
		c = config.Default()
	}
	if *mode == "cloud" { // the pre-1.0 name for a user-provided endpoint
		*mode = string(config.ModeLocalServer)
	}
	if *mode != "" {
		c.Inference.Mode = config.Mode(*mode)
	}
	if *baseURL != "" {
		c.Inference.BaseURL = *baseURL
	}
	if *apiKey != "" {
		c.Inference.APIKey = *apiKey
	}
	if *model != "" {
		c.Inference.Model = *model
	}
	if *repo != "" {
		c.Inference.Managed.Repo = *repo
	}
	if *file != "" {
		c.Inference.Managed.Filename = *file
	}
	if *mmproj != "" {
		c.Inference.Managed.MMProj = *mmproj
	}
	if err := c.Validate(); err != nil {
		return fmt.Errorf("init: %w (edit %s by hand)", err, config.Path())
	}
	if err := c.Save(); err != nil {
		return err
	}
	fmt.Printf("wrote %s\nmode: %s\n", config.Path(), c.Inference.Mode)
	switch c.Inference.Mode {
	case config.ModeManaged:
		fmt.Println("\nNext: `wingtip llama init` downloads llama-server and the model;")
	case config.ModeAPI:
		fmt.Println("\nNote: api mode has no GBNF grammar enforcement; the /-verb syntax")
		fmt.Println("depends on the model. For guaranteed syntax use `wingtip llama init`.")
	default:
		fmt.Println("\nNext: start your llama-server, then run `wingtip doctor`;")
	}
	fmt.Println("`wingtip` starts the agent.")
	return nil
}

func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	consent := fs.Bool("consent", false, "also run the full portal consent flow (a dialog appears on Wayland)")
	_ = fs.Parse(args)

	ctx, cancel := signalCtx()
	defer cancel()
	sess := platform.Detect(nil)
	probe := platform.DefaultProbe()
	// voice engines
	if voice.PiperBinary() != "" {
		probe = appendProbe(probe, "tts_engine", "piper")
	}
	if _, err := exec.LookPath("sherpa-onnx-offline"); err == nil {
		probe = appendProbe(probe, "stt_engine", "sherpa-onnx parakeet")
	}
	probe = appendProbe(probe, "chat", ui.ChatBackend())
	// what the compositor ACTUALLY advertises for capture: the capture
	// row used to be hardcoded ✓ while kwin had neither protocol
	if sess.Type == platform.SessionWayland {
		if wlc, werr := wayland.ConnectClient(""); werr == nil {
			switch {
			case wlc.HasScreencopy():
				probe = appendProbe(probe, "wl_capture", "screencopy")
			case wlc.HasExtCopy():
				probe = appendProbe(probe, "wl_capture", "ext")
			default:
				probe = appendProbe(probe, "wl_capture", "none")
			}
			wlc.Close()
		} else {
			probe = appendProbe(probe, "wl_capture", "unknown: "+werr.Error())
		}
	}
	// the one honest portal probe: a real, side-effect-free
	// CreateSession + Session.Close round trip through the actual
	// xdg-desktop-portal — no consent dialog involved. A filesystem
	// stat or a bus ping cannot tell "installed" from "works", and
	// doctor once reported ✓ while the run failed.
	if sess.Type == platform.SessionWayland {
		if p, err := portal.Connect(); err == nil {
			if err := p.ProbeSession(); err == nil {
				probe = appendProbe(probe, "portal_probe", "ok")
			} else {
				probe = appendProbe(probe, "portal_probe", "fail: "+err.Error())
			}
			p.Close()
		} else {
			probe = appendProbe(probe, "portal_probe", "fail: "+err.Error())
		}
	}
	checks := platform.Doctor(sess, probe)
	checks = append(checks, grammarCheck(ctx))
	fmt.Print(platform.RenderDoctor(checks))
	fmt.Printf("\nwingtip %s  |  config: %s\n", version.Build, config.Path())

	// the default doctor verifies the portal with a side-effect-free
	// round trip; --consent additionally drives the FULL flow — the
	// same StartSession the agent runs, dialog included — because the
	// round trip cannot prove the consent path (a backend that crashes
	// at Start passed the plain probe on real desktops).
	if *consent {
		fmt.Println()
		if sess.Type != platform.SessionWayland {
			fmt.Println("consent check: skipped (X11 input does not use the portal)")
			return nil
		}
		fmt.Println(consentCheck())
	}
	return nil
}

// consentCheck runs the production portal flow end to end, including
// the consent dialog, and reports exactly what happened — the same
// fallback chain waylandInput uses.
func consentCheck() string {
	p, err := portal.Connect()
	if err != nil {
		return "consent check: ✗ portal unreachable: " + err.Error()
	}
	devices, err := p.StartSession()
	if err == nil {
		defer p.Close()
		ss := p.Streams()
		if devices&portal.DevicePointer == 0 {
			return fmt.Sprintf("consent check: ✗ granted, but without the pointer device (devices=%d) — input will not work", devices)
		}
		return fmt.Sprintf("consent check: ✓ granted (devices=%d, streams=%d) — input works", devices, len(ss))
	}
	if portal.IsUserDenial(err) {
		p.Close()
		return "consent check: ✗ the consent dialog was denied — allow it (or run without --consent to skip this check)"
	}
	first := err
	p.Close()
	if p2, err2 := portal.Connect(); err2 == nil {
		devices2, serr := p2.StartSessionInputOnly()
		p2.Close()
		switch {
		case serr == nil && devices2&portal.DevicePointer == 0:
			return fmt.Sprintf("consent check: ✗ full flow failed (%v) and the input-only retry granted no pointer (devices=%d)", first, devices2)
		case serr == nil:
			return fmt.Sprintf("consent check: ~ full flow failed (%v) — but the minimal input-only session works (devices=%d); the agent will use that automatically", first, devices2)
		}
		return fmt.Sprintf("consent check: ✗ full flow failed (%v); input-only retry failed (%v) — report this with `wingtip doctor` output", first, serr)
	}
	return "consent check: ✗ portal flow failed: " + first.Error() + " — report this with `wingtip doctor` output"
}

func appendProbe(base func(string) string, key, val string) func(string) string {
	return func(k string) string {
		if k == key {
			return val
		}
		return base(k)
	}
}

// grammarCheck is the one requirement wingtip cannot work around: the
// model server must enforce GBNF grammars. A user-provided server is
// probed live; the managed llama-server is probed when wingtip starts it.
func grammarCheck(ctx context.Context) platform.Check {
	c, err := config.Load()
	if err != nil {
		return platform.Check{Name: "gbnf", Detail: "config unreadable: " + err.Error(), OK: false, Fix: "wingtip init"}
	}
	if c.Inference.Mode == config.ModeManaged {
		if llamacpp.ServerBin() == "" {
			return platform.Check{Name: "gbnf", Detail: "managed llama-server not downloaded yet", OK: false, Fix: "wingtip llama init"}
		}
		return platform.Check{Name: "gbnf", Detail: "managed llama-server " + llamacpp.ServerBuild() + " (verified when wingtip starts it)", OK: true}
	}
	if c.Inference.Mode == config.ModeAPI {
		return platform.Check{Name: "gbnf", Detail: "api mode: " + c.Inference.BaseURL + " — grammar not enforced, /-verb syntax depends on the model", OK: true, Fix: "optional: `wingtip llama init` sets up a grammar-guaranteed server"}
	}
	client := &llm.Client{
		BaseURL: c.Inference.BaseURL,
		APIKey:  c.Inference.APIKey,
		Model:   c.Inference.Model,
		Grammar: grammar.G(),
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := client.VerifyGrammar(ctx); err != nil {
		fix := "start the server, or run `wingtip llama init` to let wingtip manage one"
		if _, ok := err.(*llm.GrammarError); ok {
			fix = "point [inference] base_url at a llama.cpp-compatible server (`wingtip llama init` sets one up)"
		}
		return platform.Check{Name: "gbnf", Detail: err.Error(), OK: false, Fix: fix}
	}
	return platform.Check{Name: "gbnf", Detail: c.Inference.BaseURL + " enforces the wingtip grammar", OK: true}
}

func cmdUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	check := fs.Bool("check", false, "only check; do not apply")
	_ = fs.Parse(args)
	c := &update.Client{}
	plan, err := c.Check(version.Build)
	if err != nil {
		return err
	}
	if plan == nil {
		fmt.Printf("wingtip %s is the latest release\n", version.Build)
		return nil
	}
	fmt.Printf("update available: %s → %s (%s flavor, flavor is kept across the update)\n", plan.Current, plan.Next, version.Flavor)
	if *check {
		return nil
	}
	if err := c.Apply(plan, ""); err != nil {
		return fmt.Errorf("update: %w (rolled back; nothing changed)", err)
	}
	fmt.Printf("updated to %s (restart wingtip to run it)\n", plan.Next)
	return nil
}

func cmdUninstall(args []string) error {
	fs := flag.NewFlagSet("uninstall", flag.ExitOnError)
	yes := fs.Bool("yes", false, "do not ask")
	_ = fs.Parse(args)

	exe, _ := os.Executable()
	targets := []string{exe, config.Path(), config.DataDir(), config.StateDir()}
	fmt.Println("wingtip uninstall will remove:")
	for _, t := range targets {
		if t != "" {
			fmt.Printf("  %s\n", t)
		}
	}
	if !*yes {
		fmt.Print("continue? [y/N] ")
		var answer string
		fmt.Scanln(&answer)
		if answer != "y" && answer != "Y" {
			fmt.Println("aborted")
			return nil
		}
	}
	for _, t := range targets {
		if t == "" {
			continue
		}
		if err := os.RemoveAll(t); err != nil {
			fmt.Fprintf(os.Stderr, "  could not remove %s: %v\n", t, err)
		}
	}
	fmt.Println("wingtip fully removed (binary, config, data, cache)")
	return nil
}

func cmdLlama(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: wingtip llama init [--repo R --file F --mmproj M]")
	}
	fs := flag.NewFlagSet("llama", flag.ExitOnError)
	repo := fs.String("repo", "ggml-org/SmolVLM2-226M-GGUF", "HuggingFace GGUF repo")
	file := fs.String("file", "SmolVLM2-226M-Q4_K_M.gguf", "model file in the repo")
	mmproj := fs.String("mmproj", "mmproj-SmolVLM2-226M-Q4_K_M.gguf", "mmproj file")
	pin := fs.String("server-build", "", "llama.cpp release to fetch (default: the stable release)")
	refresh := fs.Bool("refresh-server", false, "download llama-server again even if it is cached")
	// args[0] is the subcommand; the flags follow it
	_ = fs.Parse(args[1:])
	switch args[0] {
	case "init":
	default:
		return fmt.Errorf("unknown llama subcommand %q", args[0])
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()
	bin, build, err := llamacpp.DownloadServer(ctx, *pin, *refresh)
	if err != nil {
		return fmt.Errorf("llama-server download: %w", err)
	}
	fmt.Printf("llama-server: %s (build %s)\n", bin, build)
	files, err := llamacpp.ResolveModels(ctx, llamacpp.Spec{
		Repo:     *repo,
		Filename: *file,
		MMProj:   *mmproj,
	})
	if err != nil {
		return err
	}
	fmt.Printf("model: %s\nmmproj: %s\n", files.Model, files.MMProj)
	fmt.Printf("\nSwitch to it with:\n  wingtip init --mode managed --repo %s --file %s --mmproj %s\n", *repo, *file, *mmproj)
	fmt.Printf("or add to %s:\n[inference]\nmode = \"managed\"\n[inference.managed]\nrepo = %q\nfilename = %q\nmmproj = %q\ncontext = 16384\n",
		config.Path(), *repo, *file, *mmproj)
	return nil
}

func cmdVoice(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: wingtip voice init")
	}
	if args[0] != "init" {
		return fmt.Errorf("unknown voice subcommand %q", args[0])
	}
	return voiceInit()
}

// engineFor builds the grammar-constrained model client for the
// configured mode and proves that the server enforces the grammar before
// any task can run. In managed mode it starts (and returns) the
// llama-server; the caller must Stop it.
func engineFor(ctx context.Context, c config.Config) (*llm.Client, *llamacpp.Server, error) {
	client := &llm.Client{
		BaseURL:       c.Inference.BaseURL,
		APIKey:        c.Inference.APIKey,
		Model:         c.Inference.Model,
		Grammar:       grammar.G(),
		ContextWindow: c.EffectiveContext(),
	}
	var server *llamacpp.Server
	if c.Inference.Mode == config.ModeManaged {
		spec := llamacpp.Spec{
			Repo:      c.Inference.Managed.Repo,
			Filename:  c.Inference.Managed.Filename,
			MMProj:    c.Inference.Managed.MMProj,
			Lora:      c.Inference.Managed.Lora,
			ModelURL:  c.Inference.Managed.ModelURL,
			MMProjURL: c.Inference.Managed.MMProjURL,
			Port:      c.Inference.Managed.Port,
			Context:   c.Inference.Managed.Context,
			Threads:   c.Inference.Managed.Threads,
			GPULayers: c.Inference.Managed.GPULayers,
		}
		files, err := llamacpp.ResolveModels(ctx, spec)
		if err != nil {
			return nil, nil, fmt.Errorf("managed models: %w", err)
		}
		srv, err := llamacpp.Start(spec, files)
		if err != nil {
			return nil, nil, fmt.Errorf("llama-server: %w", err)
		}
		server = srv
		client.BaseURL = srv.BaseURL()
		client.Model = "local"
		client.APIKey = ""
	} else if c.Inference.Mode == config.ModeAPI {
		// opt-in fallback: a standard OpenAI-compatible provider that
		// cannot enforce GBNF. No grammar is sent; the agent parses
		// strictly first and recovers common slips leniently, and a
		// reply that still does not parse is rejected and fed back
		// instead of executed.
		client.Grammar = ""
		fmt.Fprintf(os.Stderr, "notice: %s is used without GBNF grammar enforcement; the /-verb syntax depends on the model following the instructions (a llama.cpp server guarantees it: `wingtip llama init`)\n", c.Inference.BaseURL)
	} else if client.BaseURL == "" {
		return nil, nil, fmt.Errorf("no model endpoint configured; run `wingtip init --mode local-server --base-url URL`, `wingtip init --mode api --base-url URL --model NAME` or `wingtip llama init`")
	}
	// grammar-enforced modes prove enforcement before any task runs.
	// Bounded: a hung endpoint must not wedge startup (doctor bounds
	// the identical call at 30s).
	if client.Grammar != "" {
		vctx, vcancel := context.WithTimeout(ctx, 30*time.Second)
		defer vcancel()
		if err := client.VerifyGrammar(vctx); err != nil {
			if server != nil {
				server.Stop()
			}
			return nil, nil, err
		}
	}
	return client, server, nil
}

// cmdRun is the default subcommand entry point (implemented in run.go).
func cmdRun(args []string) error {
	ctx, cancel := signalCtx()
	defer cancel()
	return runAgent(ctx, args)
}

func signalCtx() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
}
