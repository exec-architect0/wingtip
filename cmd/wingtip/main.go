// Command wingtip runs the universal Linux computer-use agent: two
// independent loops, native X11/Wayland backends, cloud or local models,
// voice with in-app AEC, a click-through cursor tooltip, and a
// SHA256-verified atomic self-updater.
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
	"github.com/exec-architect0/wingtip/internal/update"
	"github.com/exec-architect0/wingtip/internal/version"
)

func main() {
	args := os.Args[1:]
	cmd := "run"
	if len(args) > 0 && args[0][0] != '-' {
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
		fmt.Println("wingtip " + version.Build)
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
	mode := fs.String("mode", "", "inference mode: cloud | local-server | managed")
	baseURL := fs.String("base-url", "", "model endpoint base URL")
	apiKey := fs.String("api-key", "", "API key")
	model := fs.String("model", "", "model name")
	_ = fs.Parse(args)

	c, err := config.Load()
	if err != nil {
		c = config.Default()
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
	if err := c.Validate(); err != nil {
		return fmt.Errorf("init: %w (edit %s by hand)", err, config.Path())
	}
	if err := c.Save(); err != nil {
		return err
	}
	fmt.Printf("wrote %s\nmode: %s\n", config.Path(), c.Inference.Mode)
	fmt.Println("\nNext: `wingtip doctor` verifies your environment; `wingtip` starts the agent.")
	return nil
}

func cmdDoctor(args []string) error {
	sess := platform.Detect(nil)
	probe := platform.DefaultProbe()
	// voice engines
	if _, err := lookPath("piper"); err == nil {
		probe = appendProbe(probe, "tts_engine", "piper")
	}
	if _, err := lookPath("sherpa-onnx-offline"); err == nil {
		probe = appendProbe(probe, "stt_engine", "sherpa-onnx parakeet")
	}
	checks := platform.Doctor(sess, probe)
	fmt.Print(platform.RenderDoctor(checks))
	fmt.Printf("\nwingtip %s  |  config: %s\n", version.Build, config.Path())
	return nil
}

func appendProbe(base func(string) string, key, val string) func(string) string {
	return func(k string) string {
		if k == key {
			return val
		}
		return base(k)
	}
}

func lookPath(name string) (string, error) {
	return execLookPath(name)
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
	fmt.Printf("update available: %s → %s\n", plan.Current, plan.Next)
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
	fmt.Printf("\nAdd to %s:\n[inference]\nmode = \"managed\"\n[inference.managed]\nrepo = %q\nfilename = %q\nmmproj = %q\ncontext = 16384\n",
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

// engineFor builds the LLM client per inference mode.
func engineFor(c config.Config) (*llm.Client, *llamacpp.Server, error) {
	client := &llm.Client{
		BaseURL:       c.Inference.BaseURL,
		APIKey:        c.Inference.APIKey,
		Model:         c.Inference.Model,
		ContextWindow: c.EffectiveContext(),
	}
	if c.GrammarEnabled() {
		client.Grammar = grammar.G()
	}
	var server *llamacpp.Server
	switch c.Inference.Mode {
	case config.ModeManaged:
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
		files, err := llamacpp.ResolveModels(context.Background(), spec)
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
	default:
		if client.BaseURL == "" {
			return nil, nil, fmt.Errorf("no model endpoint configured; run `wingtip init --mode ...`")
		}
	}
	return client, server, nil
}

// cmdRun is the default subcommand entry point (implemented in run.go).
func cmdRun(args []string) error {
	return runAgent(signalCtx(), args)
}

// configPathFor exposes the config path to sibling files.
func configPathFor() string { return config.Path() }

func signalCtx() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
		<-ch
		cancel()
	}()
	return ctx
}

func execLookPath(name string) (string, error) {
	return exec.LookPath(name)
}
