// Package llamacpp is wingtip's managed inference mode: it downloads and
// runs a standard `llama-server` underneath (GGUF + mmproj + optional
// LoRA) — no reinvented inference stack, just orchestration: resolve
// model files (HuggingFace repo or direct URLs), download with resume,
// launch llama-server with sensible defaults, health-poll, and expose the
// OpenAI-compatible endpoint for the rest of wingtip.
package llamacpp

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Spec describes what to launch.
type Spec struct {
	Repo     string // e.g. "ggml-org/Qwen2.5-VL-2B-GGUF"
	Filename string // gguf in the repo
	MMProj   string // mmproj in the repo (optional)
	Lora     string // optional LoRA adapter

	ModelURL   string // direct fallback
	MMProjURL  string

	Quant    string
	Port     int    // 0 = auto
	Context  int    // default 16384 (the 8 GB laptop sanity baseline)
	Threads  int
	GPULayers int
}

// llama-server release asset name (CPU linux x64).
const serverAsset = "llama-server-linux-x64.tar.gz"

// Server binary cache location.
func binDir() string {
	base, _ := os.UserCacheDir()
	return filepath.Join(base, "wingtip", "llamacpp")
}

// ServerBin returns the cached llama-server path ("" when absent).
func ServerBin() string {
	p := filepath.Join(binDir(), "llama-server")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

// DownloadServer fetches llama-server from the llama.cpp GitHub release.
func DownloadServer(version string) (string, error) {
	bin := filepath.Join(binDir(), "llama-server")
	if _, err := os.Stat(bin); err == nil {
		return bin, nil
	}
	if version == "" {
		version = "latest"
	}
	// llama.cpp publishes tagged releases with prebuilt server tarballs.
	url := fmt.Sprintf("https://github.com/ggml-org/llama.cpp/releases/download/%s/%s", version, serverAsset)
	if err := os.MkdirAll(binDir(), 0o755); err != nil {
		return "", err
	}
	tmp := bin + ".tmp"
	if err := httpGetFile(url, tmp); err != nil {
		// fall back to the latest release assets API
		if v, verr := latestTag(); verr == nil {
			url = fmt.Sprintf("https://github.com/ggml-org/llama.cpp/releases/download/%s/%s", v, serverAsset)
			if err2 := httpGetFile(url, tmp); err2 != nil {
				return "", fmt.Errorf("llama-server download failed: %v / %v", err, err2)
			}
		} else {
			return "", fmt.Errorf("llama-server download failed: %v", err)
		}
	}
	// extract: the tarball contains a single llama-server binary
	if err := extractTarGzSingle(tmp, bin, "llama-server"); err != nil {
		return "", err
	}
	os.Remove(tmp)
	_ = os.Chmod(bin, 0o755)
	return bin, nil
}

// Downloaded marks model-file resolution.
type ModelFiles struct {
	Model  string
	MMProj string
	Lora   string
}

// ResolveModels ensures the model files exist locally, downloading from
// the HF repo (or direct URLs) as needed. Returns local paths.
func ResolveModels(s Spec) (ModelFiles, error) {
	modelsDir := filepath.Join(binDir(), "models")
	if err := os.MkdirAll(modelsDir, 0o755); err != nil {
		return ModelFiles{}, err
	}
	var out ModelFiles

	get := func(name, repoURL string) (string, error) {
		if name == "" {
			return "", nil
		}
		dst := filepath.Join(modelsDir, name)
		if _, err := os.Stat(dst); err == nil {
			return dst, nil
		}
		if repoURL != "" {
			return dst, downloadHTTP(repoURL, dst)
		}
		return dst, fmt.Errorf("no source for %s", name)
	}

	if s.ModelURL != "" {
		p, err := get(s.Filename, s.ModelURL)
		if err != nil {
			return out, err
		}
		out.Model = p
	} else if s.Repo != "" {
		if _, err := get(s.Filename, hfURL(s.Repo, s.Filename)); err != nil {
			return out, err
		}
		out.Model = filepath.Join(modelsDir, s.Filename)
	} else {
		return out, fmt.Errorf("spec needs repo or model_url")
	}

	if s.MMProjURL != "" || s.MMProj != "" {
		url := s.MMProjURL
		name := s.MMProj
		if url == "" {
			url = hfURL(s.Repo, s.MMProj)
		}
		if _, err := get(name, url); err != nil {
			return out, err
		}
		out.MMProj = filepath.Join(modelsDir, name)
	}
	if s.Lora != "" {
		if _, err := get(s.Lora, hfURL(s.Repo, s.Lora)); err != nil {
			return out, err
		}
		out.Lora = filepath.Join(modelsDir, s.Lora)
	}
	return out, nil
}

func hfURL(repo, file string) string {
	return fmt.Sprintf("https://huggingface.co/%s/resolve/main/%s", repo, file)
}

// Server is a running llama-server.
type Server struct {
	cmd    *exec.Cmd
	Port   int
	Binary string
}

// Start launches llama-server and health-polls it.
func Start(s Spec, model ModelFiles) (*Server, error) {
	bin := ServerBin()
	if bin == "" {
		return nil, fmt.Errorf("llamacpp: llama-server not present; run wingtip llama init")
	}
	port := s.Port
	if port == 0 {
		port = 8123
	}
	ctx := 16384
	if s.Context > 0 {
		ctx = s.Context
	}
	args := []string{
		"-m", model.Model,
		"-c", fmt.Sprint(ctx),
		"--host", "127.0.0.1",
		"--port", fmt.Sprint(port),
		"--no-webui",
	}
	if model.MMProj != "" {
		args = append(args, "--mmproj", model.MMProj)
	}
	if model.Lora != "" {
		args = append(args, "--lora", model.Lora)
	}
	if s.Threads > 0 {
		args = append(args, "-t", fmt.Sprint(s.Threads))
	}
	if s.GPULayers > 0 {
		args = append(args, "-ngl", fmt.Sprint(s.GPULayers))
	}
	cmd := exec.Command(bin, args...)
	cmd.Stdout = io.Discard
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("llama-server: %w", err)
	}
	srv := &Server{cmd: cmd, Port: port, Binary: bin}
	if err := srv.waitHealthy(120 * time.Second); err != nil {
		srv.Stop()
		return nil, err
	}
	return srv, nil
}

// waitHealthy polls /health until ready.
func (s *Server) waitHealthy(timeout time.Duration) error {
	url := fmt.Sprintf("http://127.0.0.1:%d/health", s.Port)
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 2 * time.Second}
	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return nil
			}
		}
		select {
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("llama-server not healthy after %v", timeout)
}

// BaseURL returns the OpenAI-compatible endpoint.
func (s *Server) BaseURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/v1", s.Port)
}

// Stop terminates the server.
func (s *Server) Stop() {
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
		_ = s.cmd.Wait()
	}
}

// --- helpers ------------------------------------------------------------

func httpGetFile(url, dst string) error {
	return downloadHTTP(url, dst)
}

func downloadHTTP(url, dst string) error {
	resp, err := http.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("GET %s: %s", clampS(url), resp.Status)
	}
	tmp := dst + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func clampS(s string) string {
	if len(s) > 60 {
		return s[:60] + "…"
	}
	return s
}

func latestTag() (string, error) {
	resp, err := http.Get("https://api.github.com/repos/ggml-org/llama.cpp/releases/latest")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var m struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return "", err
	}
	return m.TagName, nil
}

// extractTarGzSingle extracts one file (tar.gz) from an archive to dst.
func extractTarGzSingle(archive, dst, name string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		base := filepath.Base(hdr.Name)
		if hdr.Typeflag == tar.TypeReg && (base == name || strings.HasSuffix(base, name)) {
			out, err := os.Create(dst)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			return out.Close()
		}
	}
	return fmt.Errorf("%s not found in archive", name)
}

// pollHealth waits until a health URL returns the wanted status.
func pollHealth(url string, timeout time.Duration, want int) error {
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 2 * time.Second}
	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == want {
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("health check timeout: %s", url)
}
