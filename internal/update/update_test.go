package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// buildReleaseTar creates a wingtip tar.gz and returns its bytes. The
// inner binary carries the RUNNING flavor's release name — the desktop
// sweep must exercise the real desktop path, not the headless layout.
func buildReleaseTar(t *testing.T, binary string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{Name: binaryName(), Mode: 0o755, Size: int64(len(binary))}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(binary)); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func TestExtractBinaryAcceptsArm64InnerName(t *testing.T) {
	// the release workflow names the arm64 binary wingtip-arm64 inside
	// the tarball; the swap must still find it
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{Name: "wingtip-arm64", Mode: 0o755, Size: int64(len("NEW"))}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("NEW")); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gz.Close()

	tarPath := filepath.Join(t.TempDir(), "wingtip.tar.gz")
	if err := os.WriteFile(tarPath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(t.TempDir(), "wingtip")
	if err := extractBinary(tarPath, binPath, "wingtip-arm64"); err != nil {
		t.Fatalf("extract: %v", err)
	}
	b, err := os.ReadFile(binPath)
	if err != nil || string(b) != "NEW" {
		t.Fatalf("extracted %q %v", b, err)
	}
}

// TestExtractBinaryRejectsOtherFlavors is the guard for the flavor bug:
// a tarball that only contains the headless binary must NOT satisfy a
// gtk update — otherwise the GUI install is silently replaced.
func TestExtractBinaryRejectsOtherFlavors(t *testing.T) {
	tarBytes := buildReleaseTar(t, "headless-binary")
	tarPath := filepath.Join(t.TempDir(), "wingtip.tar.gz")
	if err := os.WriteFile(tarPath, tarBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(t.TempDir(), "wingtip")
	if err := extractBinary(tarPath, binPath, "wingtip-gtk"); err == nil {
		t.Fatal("a tarball with only the headless binary must not satisfy a gtk update")
	}
}

// TestFlavorAssetNames pins the release asset layout per flavor and
// arch — exactly what the release workflow uploads (see release.yml).
func TestFlavorAssetNames(t *testing.T) {
	cases := []struct {
		flavor, arch, tar, bin string
	}{
		{"headless", "amd64", "wingtip-linux-amd64.tar.gz", "wingtip"},
		{"headless", "arm64", "wingtip-linux-arm64.tar.gz", "wingtip-arm64"},
		{"gtk", "amd64", "wingtip-gtk-linux-amd64.tar.gz", "wingtip-gtk"},
		{"gtk", "arm64", "wingtip-gtk-linux-arm64.tar.gz", "wingtip-arm64-gtk"},
		{"desktop", "amd64", "wingtip-desktop-linux-amd64.tar.gz", "wingtip-desktop"},
	}
	for _, c := range cases {
		if got := assetNameFor(c.flavor, c.arch); got != c.tar {
			t.Errorf("assetNameFor(%s,%s) = %q, want %q", c.flavor, c.arch, got, c.tar)
		}
		if got := binaryNameFor(c.flavor, c.arch); got != c.bin {
			t.Errorf("binaryNameFor(%s,%s) = %q, want %q", c.flavor, c.arch, got, c.bin)
		}
	}
}

func mockReleaseServer(t *testing.T, binary string) *httptest.Server {
	t.Helper()
	tarBytes := buildReleaseTar(t, binary)
	sum := sha256.Sum256(tarBytes)
	// the mock release lists the RUNNING flavor's asset: a desktop-tag
	// test run must not fail because the stub only listed the headless
	// tarball (the updater refuses cross-flavor assets by design —
	// TestExtractBinaryRejectsOtherFlavors pins that)
	tarName := assetName()
	sumsFile := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), tarName)
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/exec-architect0/wingtip/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"tag_name":"v0.2.0","assets":[
                        {"name":"SHA256SUMS","browser_download_url":"%[1]s/sums"},
                        {"name":"%[3]s","browser_download_url":"%[2]s/tar"}
                ]}`, "http://"+r.Host, "http://"+r.Host, tarName)
	})
	mux.HandleFunc("/sums", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, sumsFile)
	})
	mux.HandleFunc("/tar", func(w http.ResponseWriter, r *http.Request) {
		w.Write(tarBytes)
	})
	return httptest.NewServer(mux)
}

func TestCheckFindsUpdate(t *testing.T) {
	srv := mockReleaseServer(t, "#!/bin/false\nv0.2.0\n")
	defer srv.Close()
	c := &Client{BaseURL: srv.URL}
	plan, err := c.Check("0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	if plan == nil {
		t.Fatal("plan expected for 0.1.0 → v0.2.0")
	}
	if plan.Next != "v0.2.0" || plan.Checksum == "" {
		t.Fatalf("%+v", plan)
	}
}

func TestCheckCurrentIsLatest(t *testing.T) {
	srv := mockReleaseServer(t, "x")
	defer srv.Close()
	c := &Client{BaseURL: srv.URL}
	plan, err := c.Check("0.2.0")
	if err != nil {
		t.Fatal(err)
	}
	if plan != nil {
		t.Fatalf("no plan expected, got %+v", plan)
	}
}

func TestApplySwapsAtomically(t *testing.T) {
	srv := mockReleaseServer(t, "#!/bin/sh\necho v0.2.0\n")
	defer srv.Close()
	c := &Client{BaseURL: srv.URL}

	// fake current binary
	dir := t.TempDir()
	exe := filepath.Join(dir, "wingtip")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\necho 0.1.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	plan, err := c.Check("0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Apply(plan, exe); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "#!/bin/sh\necho v0.2.0\n" {
		t.Fatalf("binary not swapped: %q", b)
	}
	// the old binary is preserved for rollback
	if _, err := os.Stat(exe + ".old"); err != nil {
		t.Fatal("old binary not preserved")
	}
}

func TestApplyRejectsBadChecksum(t *testing.T) {
	var tarBytes = buildReleaseTar(t, "tampered-binary")
	sum := sha256.Sum256(tarBytes)
	wrong := sha256.Sum256([]byte("not-the-real-tar"))
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/exec-architect0/wingtip/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"tag_name":"v9.9.9","assets":[
                        {"name":"SHA256SUMS","browser_download_url":"http://%[1]s/sums"},
                        {"name":"%[3]s","browser_download_url":"http://%[2]s/tar"}
                ]}`, r.Host, r.Host, assetName())
	})
	mux.HandleFunc("/sums", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(wrong[:]), assetName())
	})
	mux.HandleFunc("/tar", func(w http.ResponseWriter, r *http.Request) {
		w.Write(tarBytes)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	_ = sum
	c := &Client{BaseURL: srv.URL}
	dir := t.TempDir()
	exe := filepath.Join(dir, "wingtip")
	os.WriteFile(exe, []byte("old"), 0o755)
	plan, err := c.Check("0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	err = c.Apply(plan, exe)
	if err == nil {
		t.Fatal("checksum mismatch must fail the update")
	}
	if !os.IsNotExist(errNotExist()) {
		_ = errNotExist()
	}
}

func errNotExist() error { return os.ErrNotExist }

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.1.0", "0.0.9", 1},
		{"v0.1.0", "0.0.9", 1},
		{"0.1.0", "0.1.0", 0},
		{"0.1.0", "0.2.0", -1},
		{"1.0.0", "0.9.9", 1},
	}
	for _, c := range cases {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("compareVersions(%q,%q)=%d want %d", c.a, c.b, got, c.want)
		}
	}
}
