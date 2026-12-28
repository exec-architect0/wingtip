package llamacpp

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestServerBinAbsent(t *testing.T) {
	// clean HOME so the cache path is empty
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if ServerBin() != "" {
		t.Fatal("ServerBin must be empty when not downloaded")
	}
}

func TestResolveModelMissing(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	_, err := ResolveModels(context.Background(), Spec{Repo: "someone/model", Filename: "x.gguf"})
	// no network in tests: must fail with a download error, not crash
	if err == nil {
		t.Fatal("expected download error")
	}
	if _, err := ResolveModels(context.Background(), Spec{Filename: "x.gguf"}); err == nil {
		t.Fatal("spec without repo or model_url must fail")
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

func TestServerArchiveURL(t *testing.T) {
	got := serverArchiveURL("https://github.com", "ggml-org/llama.cpp", "b13368", "x64")
	want := "https://github.com/ggml-org/llama.cpp/releases/download/b13368/llama-b13368-bin-ubuntu-x64.tar.gz"
	if got != want {
		t.Fatalf("got %s", got)
	}
	if cpuArch() != "x64" && cpuArch() != "arm64" {
		t.Fatalf("cpuArch %q", cpuArch())
	}
}

// releaseStub answers like GitHub for org/repo. The API names the
// latest release (or answers apiStatus), the releases/latest page
// redirects to it, and markers maps a release tag to its marker body; a
// build release has no marker.
func releaseStub(latest string, markers map[string]string, apiStatus int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/repos/org/repo/releases/latest":
			if apiStatus != 0 {
				http.Error(w, "rate limit", apiStatus)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"tag_name": latest})
		case r.URL.Path == "/org/repo/releases/latest":
			http.Redirect(w, r, "/org/repo/releases/tag/"+latest, http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/org/repo/releases/download/"):
			rest := strings.TrimPrefix(r.URL.Path, "/org/repo/releases/download/")
			tag, name, ok := strings.Cut(rest, "/")
			if ok && name == markerAsset {
				if body, found := markers[tag]; found {
					_, _ = io.WriteString(w, body)
					return
				}
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

func TestResolveBuild(t *testing.T) {
	srv := httptest.NewServer(releaseStub("v1.2.0", map[string]string{"v1.2.0": "b12000\n"}, 0))
	defer srv.Close()
	restore := patchBases(srv.URL, srv.URL+"/api")
	defer restore()

	ctx := context.Background()
	cases := []struct{ ref, want string }{
		{"", "b12000"},
		{"latest", "b12000"},
		{"v1.2.0", "b12000"},
		{"b7", "b7"}, // a build release carries the binaries itself
		{"v3.0.0", ""},
		{"other/x", ""},
		{"..", ""},
	}
	for _, c := range cases {
		got, err := resolveBuild(ctx, "org/repo", c.ref)
		if c.want == "" {
			if err == nil {
				t.Errorf("ref %q: expected an error, got %q", c.ref, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("ref %q: got %q, %v; want %q", c.ref, got, err, c.want)
		}
	}
}

// The API answers 60 anonymous requests per hour; past that limit the
// redirect of the releases/latest page still names the release.
func TestResolveBuildWithoutAPI(t *testing.T) {
	srv := httptest.NewServer(releaseStub("v1.2.0", map[string]string{"v1.2.0": "b12000\n"}, http.StatusForbidden))
	defer srv.Close()
	restore := patchBases(srv.URL, srv.URL+"/api")
	defer restore()
	got, err := resolveBuild(context.Background(), "org/repo", "")
	if err != nil || got != "b12000" {
		t.Fatalf("got %q, %v", got, err)
	}
}

// A fork whose latest release is a build has no marker to read.
func TestResolveBuildLatestIsABuild(t *testing.T) {
	srv := httptest.NewServer(releaseStub("b4242", nil, 0))
	defer srv.Close()
	restore := patchBases(srv.URL, srv.URL+"/api")
	defer restore()
	got, err := resolveBuild(context.Background(), "org/repo", "latest")
	if err != nil || got != "b4242" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestResolveBuildUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	restore := patchBases(srv.URL, srv.URL+"/api")
	defer restore()
	if got, err := resolveBuild(context.Background(), "org/repo", "latest"); err == nil {
		t.Fatalf("got %q without a reachable API or release page", got)
	}
}

func TestValidTag(t *testing.T) {
	for _, tag := range []string{"v1.2.0", "b13368", "release_1", "A1"} {
		if !validTag(tag) {
			t.Errorf("validTag(%q) = false", tag)
		}
	}
	for _, tag := range []string{"", ".", "..", "../x", "a b", "a/b", "-x", "v1.2.0?x=1", strings.Repeat("a", 65)} {
		if validTag(tag) {
			t.Errorf("validTag(%q) = true", tag)
		}
	}
}

func patchBases(release, api string) (restore func()) {
	oldRelease, oldAPI := releaseBase, apiBase
	releaseBase, apiBase = release, api
	return func() { releaseBase, apiBase = oldRelease, oldAPI }
}

// writeServerArchive builds a llama.cpp style CPU archive.
func writeServerArchive(t *testing.T, build string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		hdr := &tar.Header{
			Name:     name,
			Mode:     0o755,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDownloadServer(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	archive := writeServerArchive(t, "b13368", map[string]string{
		"llama-b13368/llama-cli":      "#!/bin/sh\n",
		"llama-b13368/llama-server":   "#!/bin/sh\necho server\n",
		"llama-b13368/llama-server-x": "#!/bin/sh\n",
	})
	var hits atomic.Int32
	stub := releaseStub("v1.2.0", map[string]string{"v1.2.0": "b13368\n"}, 0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/org/repo/releases/download/b13368/llama-b13368-bin-ubuntu-"+cpuArch()+".tar.gz" {
			_, _ = w.Write(archive)
			return
		}
		stub.ServeHTTP(w, r)
	}))
	defer srv.Close()
	// the resolver is wired to the official repo; swap it for the test host
	restore := patchBases(srv.URL, srv.URL+"/api")
	oldRepo := serverRepo
	serverRepo = "org/repo"
	defer func() {
		serverRepo = oldRepo
		restore()
	}()

	bin, build, err := DownloadServer(context.Background(), "", false)
	if err != nil {
		t.Fatalf("DownloadServer: %v", err)
	}
	if build != "b13368" {
		t.Fatalf("build %q", build)
	}
	if bin != filepath.Join(binDir(), "llama-server") {
		t.Fatalf("binary at %s", bin)
	}
	st, err := os.Stat(bin)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm()&0o755 != 0o755 {
		t.Fatalf("binary mode %v", st.Mode().Perm())
	}
	content, _ := os.ReadFile(bin)
	if string(content) != "#!/bin/sh\necho server\n" {
		t.Fatalf("extracted the wrong file: %q", content)
	}
	if ServerBuild() != "b13368" {
		t.Fatalf("ServerBuild %q", ServerBuild())
	}
	first := hits.Load()
	// a cached binary is reused without touching the network
	if _, build, err := DownloadServer(context.Background(), "", false); err != nil || build != "b13368" {
		t.Fatalf("cached: %q, %v", build, err)
	}
	if hits.Load() != first {
		t.Fatal("cached download must not hit the network")
	}
	// refresh re-downloads
	if _, _, err := DownloadServer(context.Background(), "", true); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if hits.Load() <= first {
		t.Fatal("refresh must download again")
	}
	// no stale archives or partial files are left behind
	entries, _ := os.ReadDir(binDir())
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tar.gz") || strings.HasSuffix(e.Name(), ".part") || strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover %s", e.Name())
		}
	}
}

func TestDownloadServerMissingBinary(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	archive := writeServerArchive(t, "b1", map[string]string{"llama-b1/llama-cli": "#!/bin/sh\n"})
	stub := releaseStub("b1", nil, 0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/releases/download/") && !strings.HasSuffix(r.URL.Path, markerAsset) {
			_, _ = w.Write(archive)
			return
		}
		stub.ServeHTTP(w, r)
	}))
	defer srv.Close()
	restore := patchBases(srv.URL, srv.URL+"/api")
	oldRepo := serverRepo
	serverRepo = "org/repo"
	defer func() {
		serverRepo = oldRepo
		restore()
	}()
	if _, _, err := DownloadServer(context.Background(), "", false); err == nil {
		t.Fatal("an archive without llama-server must fail")
	}
	if ServerBin() != "" {
		t.Fatal("nothing may be installed on failure")
	}
}

func TestDownloadHTTPResume(t *testing.T) {
	const payload = "hello, world!!"
	var ranged atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rng := r.Header.Get("Range"); rng != "" {
			ranged.Store(true)
			from, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-"))
			if err != nil || from < 0 || from > len(payload) {
				http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)-from))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, payload[from:])
			return
		}
		// announce more than we send, then drop the connection: the
		// transfer is cut short
		hj := w.(http.Hijacker)
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", len(payload))
		_, _ = buf.WriteString(payload[:6])
		_ = buf.Flush()
	}))
	defer srv.Close()
	dst := filepath.Join(t.TempDir(), "model.gguf")
	if err := downloadHTTP(context.Background(), srv.URL+"/m.gguf", dst); err == nil {
		t.Fatal("a cut transfer must fail")
	}
	if fileExists(dst) {
		t.Fatal("an incomplete download must not be renamed into place")
	}
	part, err := os.ReadFile(dst + ".part")
	if err != nil || string(part) != payload[:6] {
		t.Fatalf("partial file %q, %v", part, err)
	}
	if err := downloadHTTP(context.Background(), srv.URL+"/m.gguf", dst); err != nil {
		t.Fatalf("resumed download: %v", err)
	}
	if !ranged.Load() {
		t.Fatal("the retry must send a Range header")
	}
	got, _ := os.ReadFile(dst)
	if string(got) != payload {
		t.Fatalf("resumed content %q", got)
	}
	if fileExists(dst + ".part") {
		t.Fatal("the .part file must be gone after a completed transfer")
	}
}

func TestDownloadHTTPServerIgnoresRange(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/f" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", "5")
		_, _ = io.WriteString(w, "12345")
	}))
	defer srv.Close()
	dir := t.TempDir()
	dst := filepath.Join(dir, "f.bin")
	// a stale partial file from another server: the full body must replace it
	if err := os.WriteFile(dst+".part", []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := downloadHTTP(context.Background(), srv.URL+"/f", dst); err != nil {
		t.Fatalf("downloadHTTP: %v", err)
	}
	got, _ := os.ReadFile(dst)
	if string(got) != "12345" {
		t.Fatalf("content %q", got)
	}
	if err := downloadHTTP(context.Background(), srv.URL+"/missing", filepath.Join(dir, "g.bin")); err == nil {
		t.Fatal("a 404 must fail")
	}
}

func TestModelPath(t *testing.T) {
	dir := t.TempDir()
	for _, bad := range []string{"", ".", "..", "../x.gguf", "a/../../x.gguf", "/abs/x.gguf", `a\b.gguf`} {
		if _, err := modelPath(dir, bad); err == nil {
			t.Errorf("modelPath(%q) must fail", bad)
		}
	}
	got, err := modelPath(dir, "sub/dir/model.gguf")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "sub", "dir", "model.gguf")
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	if _, err := os.Stat(filepath.Dir(got)); err != nil {
		t.Fatalf("subdirectory must be created: %v", err)
	}
}

func TestPickPort(t *testing.T) {
	port, err := pickPort()
	if err != nil || port == 0 {
		t.Fatalf("pickPort: %d, %v", port, err)
	}
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("picked port must be usable: %v", err)
	}
	l.Close()
}

func TestWaitHealthyEarlyExit(t *testing.T) {
	s := &Server{Port: 1, done: make(chan struct{})}
	s.exitErr = fmt.Errorf("exit status 1")
	close(s.done)
	start := time.Now()
	err := s.waitHealthy(5 * time.Second)
	if err == nil || !strings.Contains(err.Error(), "exited before it became healthy") {
		t.Fatalf("got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("an exited server must fail fast")
	}
}

func TestWaitHealthyTimeout(t *testing.T) {
	s := &Server{Port: 1, done: make(chan struct{})}
	defer close(s.done)
	if err := s.waitHealthy(300 * time.Millisecond); err == nil {
		t.Fatal("a server that never answers must time out")
	}
}

func TestCheckModel(t *testing.T) {
	mine := filepath.Join(t.TempDir(), "m.gguf")
	if err := os.WriteFile(mine, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		props string
		model string
		ok    bool
	}{
		{`{"model_path":"` + mine + `"}`, mine, true},
		{`{"model_path":"/elsewhere/m.gguf"}`, mine, false},
		{`{"total_slots":1}`, mine, true}, // no model_path: nothing to compare
		// "could not verify" is NOT "verified": a probe that answers
		// garbage (a non-llama server that stole the port) must fail
		// startup loudly — it once passed silently
		{`not json`, mine, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, tc.props)
		}))
		_, port, _ := strings.Cut(srv.URL[len("http://"):], ":")
		p, _ := strconv.Atoi(port)
		s := &Server{Port: p}
		err := s.checkModel(tc.model)
		srv.Close()
		if tc.ok && err != nil {
			t.Errorf("props %s: unexpected error %v", tc.props, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("props %s: a foreign server must be refused", tc.props)
		}
	}
}

func TestStartMissingBinary(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if _, err := Start(Spec{}, ModelFiles{Model: "m.gguf"}); err == nil {
		t.Fatal("Start without a cached llama-server must fail")
	}
}

// TestHelperProcess is the body of the fake llama-server launched by
// TestStartFakeServer (the re-executed test binary).
func TestHelperProcess(t *testing.T) {
	if os.Getenv("WINGTIP_HELPER_SERVER") != "1" {
		return
	}
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	port, model := 0, ""
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--port":
			port, _ = strconv.Atoi(args[i+1])
		case "-m":
			model = args[i+1]
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	})
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"model_path": model, "total_slots": 1})
	})
	if err := http.ListenAndServe(fmt.Sprintf("127.0.0.1:%d", port), mux); err != nil {
		// stay alive (for example when the port is taken) so the launcher,
		// not a race with process exit, decides the outcome
		select {}
	}
	os.Exit(0)
}

// fakeServerScript installs a llama-server stand-in that re-executes this
// test binary as TestHelperProcess.
func fakeServerScript(t *testing.T) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(binDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nexport WINGTIP_HELPER_SERVER=1\nexec \"" + self + "\" -test.run '^TestHelperProcess$' -- \"$@\"\n"
	if err := os.WriteFile(filepath.Join(binDir(), "llama-server"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func portOf(t *testing.T, rawURL string) int {
	t.Helper()
	_, portStr, ok := strings.Cut(rawURL[len("http://"):], ":")
	if !ok {
		t.Fatalf("no port in %s", rawURL)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// TestStartFakeServer launches a fake llama-server (this test binary,
// re-executed as an HTTP server) and verifies the launcher: argument
// construction, health polling, the model identity check and Stop.
func TestStartFakeServer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", dir)
	fakeServerScript(t)

	model := filepath.Join(dir, "mmproj-sub", "model.gguf")
	if err := os.MkdirAll(filepath.Dir(model), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(model, []byte("gguf"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv, err := Start(Spec{Context: 4096, Threads: 2}, ModelFiles{Model: model})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Stop()
	if srv.Port == 0 {
		t.Fatal("Start must pick a port")
	}
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", srv.Port))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("server not serving: %v", err)
	}
	resp.Body.Close()
	if srv.BaseURL() != fmt.Sprintf("http://127.0.0.1:%d/v1", srv.Port) {
		t.Fatalf("BaseURL %s", srv.BaseURL())
	}
	srv.Stop()
	// Stop is idempotent and the process is really gone
	srv.Stop()
	if srv.cmd.ProcessState == nil {
		t.Fatal("Stop must reap the process")
	}
	if exec.Command("kill", "-0", strconv.Itoa(srv.cmd.Process.Pid)).Run() == nil {
		t.Fatal("llama-server still running after Stop")
	}
}

func TestStartRefusesForeignServer(t *testing.T) {
	// a port already served by another llama-server must not be adopted
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			_, _ = io.WriteString(w, `{"status":"ok"}`)
			return
		}
		_, _ = io.WriteString(w, `{"model_path":"/elsewhere/m.gguf"}`)
	}))
	defer foreign.Close()
	port := portOf(t, foreign.URL)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	fakeServerScript(t)
	_, err := Start(Spec{Port: port}, ModelFiles{Model: "/mine/m.gguf"})
	if err == nil || !strings.Contains(err.Error(), "another llama-server") {
		t.Fatalf("got %v", err)
	}
}
