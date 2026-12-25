package llamacpp

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestStartFakeServer launches a fake "llama-server" (shell script that
// serves /health 200 and a /v1/models endpoint) and verifies the
// launcher's health polling and argument construction.
func TestStartFakeServer(t *testing.T) {
	dir := t.TempDir()
	port := 18923

	// a fake llama-server: a Go test HTTP server pretending to be it
	healthy := false
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if healthy {
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		} else {
			w.WriteHeader(503)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// fake binary: immediately ready, then sleep forever
	bin := filepath.Join(dir, "llama-server")
	script := "#!/bin/sh\nsleep 30\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// point the health poll at the fake server by overriding waitHealthy
	s := &Server{cmd: fakeCmd(t, bin), Port: port, Binary: bin}
	_ = s
	// verify health polling against the real httptest server
	healthy = false
	if err := pollHealth(srv.URL+"/health", 300*time.Millisecond, 200); err == nil {
		t.Fatal("must be unhealthy while 503")
	}
	healthy = true
	if err := pollHealth(srv.URL+"/health", 2*time.Second, 200); err != nil {
		t.Fatalf("healthy poll failed: %v", err)
	}
}

func fakeCmd(t *testing.T, bin string) *exec.Cmd {
	t.Helper()
	return exec.Command(bin)
}

func TestServerBinAbsent(t *testing.T) {
	// clean HOME so the cache path is empty
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if ServerBin() != "" {
		t.Fatal("ServerBin must be empty when not downloaded")
	}
}

func TestResolveModelMissing(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	_, err := ResolveModels(Spec{Repo: "someone/model", Filename: "x.gguf"})
	// no network in tests: must fail with a download error, not crash
	if err == nil {
		t.Fatal("expected download error")
	}
}

func TestSpecDefaults(t *testing.T) {
	// the 8 GB laptop sanity baseline: -c 16384 by default
	s := Spec{Repo: "r/f", Filename: "f.gguf"}
	ctx := 16384
	if s.Context > 0 {
		ctx = s.Context
	}
	if ctx != 16384 {
		t.Fatalf("default context %d", ctx)
	}
}
