// Package config handles wingtip's three inference modes and the TOML
// configuration file, plus the first-run wizard data model. The
// local-server and managed modes end at a llama.cpp-compatible server
// that enforces the GBNF grammar (verified at startup). The api mode is
// the opt-in fallback for standard OpenAI-compatible providers without
// GBNF support: wingtip still parses replies strictly first, recovers
// common formatting slips leniently, and never executes anything that
// does not parse — but syntax reliability depends on the model.
package config

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/BurntSushi/toml"
)

// Mode selects the inference backend.
type Mode string

const (
	ModeLocalServer Mode = "local-server" // the user's own llama.cpp-compatible server
	ModeManaged     Mode = "managed"      // wingtip-managed llama-server
	ModeAPI         Mode = "api"          // opt-in: any OpenAI-compatible provider (no GBNF)
)

// Config is the on-disk configuration.
type Config struct {
	Title string `toml:"-"`

	Inference Inference `toml:"inference"`

	Voice Voice `toml:"voice"`

	UI UI `toml:"ui"`

	Agent AgentCfg `toml:"agent"`
}

// Inference selects and configures the model backend.
type Inference struct {
	Mode Mode `toml:"mode"`

	// local-server fields (ignored by managed mode)
	BaseURL string `toml:"base_url"`
	// APIKey is only for an authenticated self-hosted server.
	APIKey string `toml:"api_key"`
	Model  string `toml:"model"`

	// local extras
	ContextWindow int `toml:"context_window"` // tokens; 0 = 8192 default

	// managed llama.cpp launcher fields
	Managed Managed `toml:"managed"`
}

// Managed configures the wingtip-managed llama-server.
type Managed struct {
	// Model spec: either an HF GGUF repo ("ggml-org/SmolVLM-500M-GGUF")
	// plus filename, or direct URLs.
	Repo     string `toml:"repo"`     // huggingface repo
	Filename string `toml:"filename"` // gguf file in repo
	MMProj   string `toml:"mmproj"`   // mmproj filename in repo (optional)
	Lora     string `toml:"lora"`     // optional LoRA filename
	// OR direct URLs
	ModelURL  string `toml:"model_url"`
	MMProjURL string `toml:"mmproj_url"`

	Quant     string `toml:"quant"`   // e.g. "q4_k_m" when repo has several
	Port      int    `toml:"port"`    // 0 = auto
	Context   int    `toml:"context"` // context size (default 16384)
	Threads   int    `toml:"threads"`
	GPULayers int    `toml:"gpu_layers"`
}

// Voice configures STT/TTS engines.
type Voice struct {
	Enabled bool `toml:"enabled"`
	// STT: "sherpa" (default local) or a custom command template.
	STT string `toml:"stt"`
	// TTS: "piper" (default local) or a custom command template.
	TTS string `toml:"tts"`
	// Voice names for piper.
	TTSVoice string `toml:"tts_voice"`
}

// UI configures the frontends.
type UI struct {
	// Overlay position offset from the cursor.
	TooltipDX int `toml:"tooltip_dx"`
	TooltipDY int `toml:"tooltip_dy"`
	// Chat front end: "auto" (GTK chat when the desktop stack is
	// available, else terminal), "gtk" (prefer, fall back with a note)
	// or "tui" (terminal only).
	Chat string `toml:"chat"`
}

// AgentCfg tunes engine behavior.
type AgentCfg struct {
	// Manual override of the HiDPI scale factor.
	Scale float64 `toml:"scale"`
	// Disable the hardware takeover guard (debug only).
	NoTakeover bool `toml:"no_takeover"`
}

// Path returns the config file location.
func Path() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = os.Getenv("HOME")
	}
	return filepath.Join(dir, "wingtip", "wingtip.toml")
}

// DataDir is where models & state live.
func DataDir() string {
	base, err := os.UserCacheDir()
	if err != nil {
		base = os.Getenv("HOME")
	}
	return filepath.Join(base, "wingtip")
}

// StateDir is where persistent memory lives.
func StateDir() string {
	dir, err := os.UserHomeDir()
	if err != nil {
		dir = os.Getenv("HOME")
	}
	return filepath.Join(dir, ".local", "share", "wingtip")
}

// Default builds the initial configuration.
func Default() Config {
	return Config{
		Inference: Inference{
			Mode:          ModeLocalServer,
			BaseURL:       "http://127.0.0.1:8080/v1",
			Model:         "local-model",
			ContextWindow: 16384,
			Managed: Managed{
				Context: 16384,
			},
		},
		Voice: Voice{Enabled: false, STT: "sherpa", TTS: "piper"},
		UI:    UI{TooltipDX: 16, TooltipDY: 16, Chat: "auto"},
	}
}

// Load reads the config file (or returns defaults when absent).
func Load() (Config, error) {
	c := Default()
	p := Path()
	if _, err := os.Stat(p); os.IsNotExist(err) {
		return c, nil
	}
	if _, err := toml.DecodeFile(p, &c); err != nil {
		return c, fmt.Errorf("config: %w", err)
	}
	// "cloud" was the old name for a user-provided endpoint. There is no
	// ungrammared mode any more: every endpoint proves it enforces GBNF
	// at startup, so the old setting simply means local-server.
	if c.Inference.Mode == "cloud" {
		c.Inference.Mode = ModeLocalServer
	}
	if err := c.Validate(); err != nil {
		return c, err
	}
	return c, nil
}

// Save writes the config with 0600 permissions — atomically: a crash
// or full disk mid-write must never destroy the file that holds the
// api_key, so the new content lands in a temp file that is renamed
// over the target only after a successful encode + fsync.
func (c Config) Save() error {
	p := Path()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), "wingtip.toml.*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if tmp != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	if err := toml.NewEncoder(tmp).Encode(c); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		return err
	}
	tmp = nil // renamed: nothing to clean up
	// flush the directory entry too: on power loss the rename itself
	// must survive, or the new api_key silently never existed
	if d, err := os.Open(filepath.Dir(p)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// Validate checks the mode fields.
func (c *Config) Validate() error {
	switch c.Inference.Mode {
	case ModeLocalServer:
		if c.Inference.BaseURL == "" {
			return fmt.Errorf("local-server mode needs base_url (e.g. http://127.0.0.1:8080/v1)")
		}
	case ModeManaged:
		m := c.Inference.Managed
		if m.Repo == "" && m.ModelURL == "" {
			return fmt.Errorf("managed mode needs repo or model_url")
		}
		// both spec shapes name an archive the downloader caches under
		// `filename`; without it nothing is ever downloaded and the server
		// starts with -m "" and dies with a confusing health-check error
		if m.Filename == "" {
			return fmt.Errorf("managed mode needs a filename (the cached name for the model download)")
		}
		if m.MMProjURL != "" && m.MMProj == "" {
			// the projector would be silently skipped: the model would run
			// text-only when the user paid for vision
			return fmt.Errorf("managed mode needs mmproj when mmproj_url is set (the cached name for the projector)")
		}
	case ModeAPI:
		if c.Inference.BaseURL == "" {
			return fmt.Errorf("api mode needs base_url (e.g. https://api.openai.com/v1)")
		}
		if c.Inference.Model == "" {
			return fmt.Errorf("api mode needs a model name (e.g. gpt-4o)")
		}
	default:
		return fmt.Errorf("unknown inference mode %q", c.Inference.Mode)
	}
	return nil
}

// Grammared reports whether the mode is grammar-enforced on a
// llama.cpp-compatible server (the default; the api mode is not).
func (c *Config) Grammared() bool { return c.Inference.Mode != ModeAPI }

// EffectiveContext returns the context window with defaults applied.
func (c *Config) EffectiveContext() int {
	if c.Inference.ContextWindow > 0 {
		return c.Inference.ContextWindow
	}
	if c.Inference.Mode == ModeManaged && c.Inference.Managed.Context > 0 {
		return c.Inference.Managed.Context
	}
	return 8192
}
