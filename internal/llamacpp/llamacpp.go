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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Spec describes what to launch.
type Spec struct {
	Repo     string // e.g. "ggml-org/Qwen2.5-VL-2B-GGUF"
	Filename string // gguf in the repo
	MMProj   string // mmproj in the repo (optional)
	Lora     string // optional LoRA adapter

	ModelURL  string // direct fallback
	MMProjURL string

	Quant     string
	Port      int // 0 = pick a free port
	Context   int // default 16384 (the 8 GB laptop sanity baseline)
	Threads   int
	GPULayers int
}

const (
	// llama.cpp publishes one GitHub release per build (`bNNNNN`). Its CPU
	// archives are `llama-<build>-bin-ubuntu-<arch>.tar.gz`, each holding a
	// `llama-<build>/` directory with the binaries. The stable release (for
	// example `v1.2.0`) carries only markerAsset, a text file naming the
	// build it tracks, so the build is resolved at download time. There is
	// no release called "latest": which release is the latest is known to
	// the API and to the redirect of the releases/latest page only.
	markerAsset = "nightly-tag.txt"
	// metaTimeout bounds a release-metadata request (API, marker,
	// redirect); only file transfers get downloadTimeout.
	metaTimeout = 20 * time.Second
	// downloadTimeout bounds one whole file transfer; GGUF models are
	// gigabytes and transfers resume from the `.part` file on retry.
	downloadTimeout = 30 * time.Minute
	// maxMarkerBytes caps the marker / API responses read into memory.
	maxMarkerBytes = 1 << 20
)

var (
	// serverRepo is the upstream llama.cpp repository; tests point it at a
	// local server.
	serverRepo = "ggml-org/llama.cpp"
	// releaseBase is the GitHub front page; tests point it at a local server.
	releaseBase = "https://github.com"
	// apiBase is the GitHub REST API, used only when a release has no marker.
	apiBase = "https://api.github.com"
	// httpClient is shared so tests can shorten the timeout.
	httpClient = &http.Client{Timeout: downloadTimeout}
	// metaClient fetches release metadata.
	metaClient = &http.Client{Timeout: metaTimeout}
)

// Server binary cache location.
func binDir() string {
	base, _ := os.UserCacheDir()
	return filepath.Join(base, "wingtip", "llamacpp")
}

// ModelsDir is where model files are cached (downloaded or generated).
// The real-model e2e harness puts the tiny random GGUF there.
func ModelsDir() string {
	return filepath.Join(binDir(), "models")
}

// ServerBin returns the cached llama-server path ("" when absent).
func ServerBin() string {
	p := filepath.Join(binDir(), "llama-server")
	if fileExists(p) {
		return p
	}
	return ""
}

// ServerBuild returns the build tag of the cached llama-server ("" when
// unknown).
func ServerBuild() string {
	b, err := os.ReadFile(filepath.Join(binDir(), "llama-server.build"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// cpuArch maps GOARCH onto the llama.cpp archive suffix.
func cpuArch() string {
	if runtime.GOARCH == "arm64" {
		return "arm64"
	}
	return "x64"
}

// serverArchiveURL builds the CPU archive URL for one build.
func serverArchiveURL(base, repo, build, arch string) string {
	return fmt.Sprintf("%s/%s/releases/download/%s/llama-%s-bin-ubuntu-%s.tar.gz", base, repo, build, build, arch)
}

// resolveBuild returns the llama.cpp build tag for a release ref: "" or
// "latest" tracks the stable release, "v1.2.0" a stable tag, and "b13368"
// a build release, which carries its binaries itself.
func resolveBuild(ctx context.Context, repo, ref string) (string, error) {
	if ref == "" {
		ref = "latest"
	}
	if ref == "latest" {
		var err error
		if ref, err = latestReleaseTag(ctx, repo); err != nil {
			return "", err
		}
	}
	if isBuildTag(ref) {
		return ref, nil
	}
	if !validTag(ref) {
		return "", fmt.Errorf("llamacpp: %q is not a llama.cpp release tag", ref)
	}
	build, err := markerBuild(ctx, repo, ref)
	if err != nil {
		return "", err
	}
	if build == "" {
		return "", fmt.Errorf("llamacpp: release %s has no %s; pin a build tag such as b13368", ref, markerAsset)
	}
	return build, nil
}

// isBuildTag reports whether tag names a build release (b13368).
func isBuildTag(tag string) bool {
	digits := strings.TrimPrefix(tag, "b")
	if digits == tag || digits == "" || len(digits) > 7 {
		return false
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// markerBuild reads markerAsset from the release tagged tag: the build a
// stable release tracks. An empty string means the release has no marker.
func markerBuild(ctx context.Context, repo, tag string) (string, error) {
	u := fmt.Sprintf("%s/%s/releases/download/%s/%s", releaseBase, repo, tag, markerAsset)
	body, status, err := getBody(ctx, u)
	if err != nil {
		return "", err
	}
	switch status {
	case http.StatusOK:
		build := strings.TrimSpace(string(body))
		if !isBuildTag(build) {
			return "", fmt.Errorf("llamacpp: %s does not name a build: %q", markerAsset, clampS(build))
		}
		return build, nil
	case http.StatusNotFound:
		return "", nil
	}
	return "", fmt.Errorf("GET %s: %s", u, http.StatusText(status))
}

// latestReleaseTag returns the tag of the repository's latest release.
// The REST API answers first; when it is unreachable or has exhausted
// its anonymous rate limit, the redirect of the releases/latest page
// names the same tag.
func latestReleaseTag(ctx context.Context, repo string) (string, error) {
	tag, apiErr := apiReleaseTag(ctx, fmt.Sprintf("%s/repos/%s/releases/latest", apiBase, repo))
	if apiErr == nil && validTag(tag) {
		return tag, nil
	}
	web, webErr := redirectReleaseTag(ctx, fmt.Sprintf("%s/%s/releases/latest", releaseBase, repo))
	if webErr == nil && validTag(web) {
		return web, nil
	}
	if apiErr == nil {
		apiErr = errors.New("llamacpp: could not resolve the latest llama.cpp release")
	}
	return "", apiErr
}

// apiReleaseTag asks the GitHub REST API which release is the latest.
func apiReleaseTag(ctx context.Context, api string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	// The API answers 60 anonymous requests per hour. A token in the
	// environment raises that limit; it is only ever sent to GitHub.
	if tok := os.Getenv("GH_TOKEN"); tok != "" && req.URL.Hostname() == "api.github.com" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := metaClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET %s: %s", api, http.StatusText(resp.StatusCode))
	}
	var m struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMarkerBytes)).Decode(&m); err != nil {
		return "", fmt.Errorf("llamacpp: latest release: %w", err)
	}
	return m.TagName, nil
}

// redirectReleaseTag follows nothing: it reads the tag from the redirect
// target of the releases/latest page.
func redirectReleaseTag(ctx context.Context, page string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, page, nil)
	if err != nil {
		return "", err
	}
	client := *metaClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	loc := resp.Header.Get("Location")
	if (resp.StatusCode != http.StatusFound && resp.StatusCode != http.StatusMovedPermanently) || loc == "" {
		return "", fmt.Errorf("GET %s: %s without a release redirect", page, http.StatusText(resp.StatusCode))
	}
	u, err := url.Parse(loc)
	if err != nil {
		return "", err
	}
	return filepath.Base(u.Path), nil
}

func validTag(tag string) bool {
	if tag == "" || len(tag) > 64 {
		return false
	}
	for i, r := range tag {
		ok := r == '.' || r == '-' || r == '_' ||
			(r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		// the first character must be alphanumeric: "." and ".." would
		// otherwise walk out of the download directory
		if !ok || (i == 0 && (r == '.' || r == '-' || r == '_')) {
			return false
		}
	}
	return true
}

// getBody fetches url and returns (body, status); only transport errors
// are errors.
func getBody(ctx context.Context, url string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := metaClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMarkerBytes))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}

// DownloadServer fetches the CPU llama-server build from the llama.cpp
// GitHub releases. pin selects a release: "" or "latest" tracks the
// stable release, "v1.2.0" a stable tag, "b13368" one build. A cached
// binary is reused unless refresh is set. It returns the binary path and
// the build tag.
func DownloadServer(ctx context.Context, pin string, refresh bool) (string, string, error) {
	if !refresh {
		if bin, build, ok := cachedServer(); ok {
			return bin, build, nil
		}
	}
	build, err := resolveBuild(ctx, serverRepo, pin)
	if err != nil {
		return "", "", err
	}
	url := serverArchiveURL(releaseBase, serverRepo, build, cpuArch())
	if err := os.MkdirAll(binDir(), 0o755); err != nil {
		return "", "", err
	}
	tmp := filepath.Join(binDir(), "llama-server.download.tar.gz")
	if err := downloadHTTP(ctx, url, tmp); err != nil {
		return "", "", fmt.Errorf("llama-server download failed: %w", err)
	}
	defer os.Remove(tmp)
	// The release binary is dynamically linked against the libggml and
	// libllama that ship in the same archive, so the whole build is
	// unpacked into one directory and run from there with
	// LD_LIBRARY_PATH pointing at it. Extracting only the executable
	// leaves the loader unable to find its libraries, which is exactly
	// what "llama-server exited with status 127" meant.
	dir := binDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	if err := extractTarGzAll(tmp, dir); err != nil {
		return "", "", err
	}
	bin := filepath.Join(dir, "llama-server")
	if !fileExists(bin) {
		return "", "", fmt.Errorf("llama-server not found in the %s archive", build)
	}
	if err := os.WriteFile(filepath.Join(binDir(), "llama-server.build"), []byte(build+"\n"), 0o644); err != nil {
		return "", "", err
	}
	return bin, build, nil
}

// cachedServer returns the unpacked build directory when it is still
// there (the binary alone is not enough: it needs its libraries).
func cachedServer() (string, string, bool) {
	build := ServerBuild()
	if build == "" {
		build = "cached"
	}
	if bin := filepath.Join(binDir(), "llama-server"); fileExists(bin) {
		return bin, build, true
	}
	return "", "", false
}

// ModelFiles are the resolved local model files.
type ModelFiles struct {
	Model  string
	MMProj string
	Lora   string
}

// ResolveModels ensures the model files exist locally, downloading from
// the HF repo (or direct URLs) as needed. Returns local paths.
func ResolveModels(ctx context.Context, s Spec) (ModelFiles, error) {
	modelsDir := filepath.Join(binDir(), "models")
	if err := os.MkdirAll(modelsDir, 0o755); err != nil {
		return ModelFiles{}, err
	}
	var out ModelFiles

	get := func(name, url string) (string, error) {
		if name == "" {
			return "", nil
		}
		dst, err := modelPath(modelsDir, name)
		if err != nil {
			return "", err
		}
		if fileExists(dst) {
			return dst, nil
		}
		if url == "" {
			return "", fmt.Errorf("no source for %s", name)
		}
		return dst, downloadHTTP(ctx, url, dst)
	}

	modelSrc := s.ModelURL
	if modelSrc == "" {
		if s.Repo == "" {
			return out, errors.New("spec needs repo or model_url")
		}
		modelSrc = hfURL(s.Repo, s.Filename)
	}
	p, err := get(s.Filename, modelSrc)
	if err != nil {
		return out, err
	}
	out.Model = p

	if s.MMProj != "" || s.MMProjURL != "" {
		url := s.MMProjURL
		if url == "" {
			url = hfURL(s.Repo, s.MMProj)
		}
		p, err := get(s.MMProj, url)
		if err != nil {
			return out, err
		}
		out.MMProj = p
	}
	if s.Lora != "" {
		p, err := get(s.Lora, hfURL(s.Repo, s.Lora))
		if err != nil {
			return out, err
		}
		out.Lora = p
	}
	return out, nil
}

// modelPath keeps a model file inside modelsDir. Repo files may live in
// subdirectories, but the relative path must stay below the model cache.
func modelPath(modelsDir, name string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(name))
	if clean == "." || filepath.IsAbs(clean) || clean == ".." ||
		strings.HasPrefix(clean, ".."+string(filepath.Separator)) ||
		strings.Contains(clean, "\\") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("invalid model file name %q", name)
	}
	dst := filepath.Join(modelsDir, clean)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	return dst, nil
}

func hfURL(repo, file string) string {
	return fmt.Sprintf("https://huggingface.co/%s/resolve/main/%s", repo, file)
}

// Server is a running llama-server.
type Server struct {
	cmd    *exec.Cmd
	Port   int
	Binary string

	done    chan struct{}
	exitErr error
}

// Exited reports whether the managed llama-server process has died, and
// why. A server that dies mid-task surfaces as generic connection
// errors from the model client; callers use this to say what actually
// happened.
func (s *Server) Exited() (bool, error) {
	select {
	case <-s.done:
		return true, s.exitErr
	default:
		return false, nil
	}
}

// Start launches llama-server on a free port and health-polls it.
func Start(s Spec, model ModelFiles) (*Server, error) {
	bin := ServerBin()
	if bin == "" {
		return nil, errors.New("llamacpp: llama-server not present; run wingtip llama init")
	}
	port := s.Port
	if port == 0 {
		var err error
		if port, err = pickPort(); err != nil {
			return nil, err
		}
	}
	ctxSize := 16384
	if s.Context > 0 {
		ctxSize = s.Context
	}
	args := []string{
		"-m", model.Model,
		"-c", fmt.Sprint(ctxSize),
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
	cmd.Dir = filepath.Dir(bin)
	// the release binary links the libggml/libllama that ship beside it
	// in the unpacked build; the loader needs LD_LIBRARY_PATH for them
	// (prepended so an existing one still works)
	libDir := filepath.Dir(bin)
	cmd.Env = append(os.Environ(),
		"LD_LIBRARY_PATH="+libDir+string(os.PathListSeparator)+os.Getenv("LD_LIBRARY_PATH"))
	cmd.Stdout = io.Discard
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("llama-server: %w", err)
	}
	srv := &Server{cmd: cmd, Port: port, Binary: bin, done: make(chan struct{})}
	go func() {
		srv.exitErr = cmd.Wait()
		close(srv.done)
	}()
	if err := srv.waitHealthy(120 * time.Second); err != nil {
		srv.Stop()
		return nil, err
	}
	if err := srv.checkModel(model.Model); err != nil {
		srv.Stop()
		return nil, err
	}
	return srv, nil
}

// pickPort asks the kernel for a free loopback port.
func pickPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// waitHealthy polls /health until the server is ready, the deadline passes
// or the process exits.
func (s *Server) waitHealthy(timeout time.Duration) error {
	url := fmt.Sprintf("http://127.0.0.1:%d/health", s.Port)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-s.done:
			return fmt.Errorf("llama-server exited before it became healthy: %v", s.exitErr)
		default:
		}
		if err := pollHealth(url, 500*time.Millisecond, http.StatusOK); err == nil {
			return nil
		}
	}
	return fmt.Errorf("llama-server not healthy after %v", timeout)
}

// checkModel refuses a port that is already served by another
// llama-server: /props names the loaded model, and it must be ours.
// propsClient is a short-deadline client: /props must answer in
// seconds, and the 30-minute download client once let a hanging probe
// block startup for half an hour.
var propsClient = &http.Client{Timeout: 10 * time.Second}

func (s *Server) checkModel(model string) error {
	url := fmt.Sprintf("http://127.0.0.1:%d/props", s.Port)
	resp, err := propsClient.Get(url)
	if err != nil {
		// "could not verify" is NOT "verified": a non-llama server that
		// stole the picked port must fail startup loudly, not pass
		return fmt.Errorf("llama-server health probe failed on port %d: %w", s.Port, err)
	}
	defer resp.Body.Close()
	var props struct {
		ModelPath string `json:"model_path"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMarkerBytes)).Decode(&props); err != nil {
		return fmt.Errorf("llama-server health probe on port %d returned no props: %w", s.Port, err)
	}
	if props.ModelPath != "" && !sameFile(props.ModelPath, model) {
		return fmt.Errorf("port %d is served by another llama-server (model %s)", s.Port, props.ModelPath)
	}
	return nil
}

func sameFile(a, b string) bool {
	if a == b {
		return true
	}
	ai, errA := os.Stat(a)
	bi, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ai, bi)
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

// BaseURL returns the OpenAI-compatible endpoint.
func (s *Server) BaseURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/v1", s.Port)
}

// Stop terminates the server and waits for it.
func (s *Server) Stop() {
	if s.cmd == nil || s.cmd.Process == nil {
		return
	}
	_ = s.cmd.Process.Kill()
	if s.done != nil {
		<-s.done
	}
}

// --- downloads ----------------------------------------------------------

// downloadHTTP fetches url into dst through a `.part` file, resuming an
// interrupted transfer when the server honours Range requests, and
// renames it into place only once the body is complete.
func downloadHTTP(ctx context.Context, url, dst string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	part := dst + ".part"
	var offset int64
	if st, err := os.Stat(part); err == nil && st.Size() > 0 {
		offset = st.Size()
	}
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		if offset > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return err
		}
		if offset > 0 && resp.StatusCode != http.StatusPartialContent {
			// the server ignored the range (or the partial file is stale):
			// start over instead of appending to the wrong bytes
			resp.Body.Close()
			offset = 0
			continue
		}
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			resp.Body.Close()
			return fmt.Errorf("GET %s: %s", url, resp.Status)
		}
		err = storeBody(resp, part, offset)
		resp.Body.Close()
		if err != nil {
			return err
		}
		if err := os.Rename(part, dst); err != nil {
			return err
		}
		return nil
	}
	return fmt.Errorf("GET %s: server does not resume transfers", url)
}

// storeBody appends (offset > 0) or writes the body to part and checks
// its length against Content-Length.
func storeBody(resp *http.Response, part string, offset int64) error {
	flags := os.O_WRONLY | os.O_CREATE
	if offset > 0 {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(part, flags, 0o644)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, resp.Body)
	if err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if resp.ContentLength >= 0 && n != resp.ContentLength {
		return fmt.Errorf("truncated download: got %d of %d bytes", n, resp.ContentLength)
	}
	return nil
}

func clampS(s string) string {
	if len(s) > 60 {
		return s[:60] + "…"
	}
	return s
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

// extractTarGzAll unpacks a whole release archive into dst, keeping the
// executable bits and refusing paths that escape dst.
func extractTarGzAll(archive, dst string) error {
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
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(hdr.Name)
		if name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) || filepath.IsAbs(name) {
			return fmt.Errorf("archive path escapes the destination: %s", hdr.Name)
		}
		// a release archive wraps its files in one top-level directory
		// (llama-<build>/...); the build is unpacked flat so the binary
		// sits beside the libraries it links against
		if dir := filepath.Dir(name); dir != "." {
			name = filepath.Base(name)
		}
		target := filepath.Join(dst, name)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(hdr.Mode) & 0o777
			if mode == 0 {
				mode = 0o644
			}
			out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink:
			// llama.cpp's release ships SONAME links (libllama.so.1 ->
			// libllama.so.1.2.0); without them the loader cannot resolve
			// the binary's NEEDED entries, which is what "exit status 127"
			// meant. Only relative targets inside dst are accepted.
			link := filepath.Clean(hdr.Linkname)
			if filepath.IsAbs(link) {
				return fmt.Errorf("archive symlink %s has an absolute target", hdr.Name)
			}
			resolved := filepath.Join(filepath.Dir(target), link)
			rel, lerr := filepath.Rel(dst, resolved)
			if lerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("archive symlink %s escapes the destination", hdr.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := makeLink(link, target); err != nil && !isExist(err) {
				return err
			}
		case tar.TypeLink:
			// hard links always point at a file earlier in the archive;
			// after flattening, its base name is in dst already
			source := filepath.Join(dst, filepath.Base(filepath.Clean(hdr.Linkname)))
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := linkFile(source, target); err != nil {
				// a source that fell under a different archive layout is
				// simply copied, so the link still resolves after unpack
				data, rerr := os.ReadFile(source)
				if rerr != nil {
					return fmt.Errorf("archive hard link %s -> %s: %w", hdr.Name, hdr.Linkname, rerr)
				}
				if werr := os.WriteFile(target, data, 0o755); werr != nil {
					return werr
				}
			}
		}
	}
}

// makeLink creates the relative SONAME link the release archives use;
// the tiny indirection keeps the extractor portable and testable.
var makeLink = os.Symlink

// linkFile creates a hard link between two extracted entries.
var linkFile = os.Link

func isExist(err error) bool { return err != nil && os.IsExist(err) }
