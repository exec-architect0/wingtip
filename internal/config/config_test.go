package config

import (
	"os"
	"path/filepath"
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
	c.Inference.BaseURL = ""
	if err := c.Validate(); err == nil {
		t.Fatal("local-server without base_url must fail")
	}
	c.Inference.BaseURL = "http://192.168.1.20:8080/v1"
	c.Inference.APIKey = "self-hosted-token"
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

// A config written by an older wingtip keeps working: "cloud" simply
// names the user-provided endpoint mode, which is grammar-checked like
// any other.
func TestLegacyCloudModeMapsToLocalServer(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Dir(Path()), 0o700); err != nil {
		t.Fatal(err)
	}
	tomlFile := "mode = \"cloud\"\nbase_url = \"http://127.0.0.1:8080/v1\"\napi_key = \"k\"\n"
	if err := os.WriteFile(Path(), []byte("[inference]\n"+tomlFile), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Inference.Mode != ModeLocalServer || c.Inference.APIKey != "k" {
		t.Fatalf("legacy config: %+v", c.Inference)
	}
	c.Inference.Mode = Mode("cloud")
	if err := c.Validate(); err == nil {
		t.Fatal("the cloud mode must not be accepted as a distinct mode")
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

func TestValidateAPIMode(t *testing.T) {
	c := Default()
	c.Inference.Mode = ModeAPI
	c.Inference.BaseURL = ""
	if err := c.Validate(); err == nil {
		t.Fatal("api mode without base_url must fail")
	}
	c.Inference.BaseURL = "https://api.openai.com/v1"
	c.Inference.Model = ""
	if err := c.Validate(); err == nil {
		t.Fatal("api mode without a model must fail")
	}
	c.Inference.Model = "gpt-4o"
	if err := c.Validate(); err != nil {
		t.Fatalf("valid api mode rejected: %v", err)
	}
	if c.Grammared() {
		t.Fatal("api mode is not grammar-enforced")
	}
	d := Default()
	if !d.Grammared() {
		t.Fatal("local-server mode is grammar-enforced")
	}
}
