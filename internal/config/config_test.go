package config

import (
	"os"
	"testing"
)

func TestLoadDefaultsAndRoundTrip(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Inference.Mode != ModeLocalServer {
		t.Fatalf("mode %v", c.Inference.Mode)
	}
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(Path())
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("perms %v", fi.Mode().Perm())
	}
	c2, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c2.Inference.BaseURL != c.Inference.BaseURL {
		t.Fatalf("round trip: %+v", c2.Inference)
	}
}

func TestValidate(t *testing.T) {
	c := Default()
	c.Inference.Mode = ModeCloud
	c.Inference.BaseURL = ""
	if err := c.Validate(); err == nil {
		t.Fatal("cloud without base_url must fail")
	}
	c.Inference.BaseURL = "https://api.example.com/v1"
	c.Inference.Model = "gpt-6.1"
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.Inference.Mode = ModeManaged
	if err := c.Validate(); err == nil {
		t.Fatal("managed without repo must fail")
	}
	c.Inference.Managed.Repo = "ggml-org/SmolVLM-500M-GGUF"
	c.Inference.Managed.Filename = "SmolVLM-500M-Q4_K_M.gguf"
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestGrammarEnabled(t *testing.T) {
	c := Default()
	c.Inference.Mode = ModeCloud
	if c.GrammarEnabled() {
		t.Fatal("cloud must not use grammar")
	}
	c.Inference.Mode = ModeManaged
	if !c.GrammarEnabled() {
		t.Fatal("managed llama must use grammar")
	}
}

func TestEffectiveContext(t *testing.T) {
	c := Default()
	c.Inference.ContextWindow = 0
	if c.EffectiveContext() != 8192 {
		t.Fatalf("local-server default ctx %d, want 8192", c.EffectiveContext())
	}
	c.Inference.Mode = ModeManaged
	if c.EffectiveContext() != 16384 {
		t.Fatalf("managed default ctx %d, want 16384", c.EffectiveContext())
	}
	c.Inference.ContextWindow = 4096
	if c.EffectiveContext() != 4096 {
		t.Fatal("explicit ctx must win")
	}
}
