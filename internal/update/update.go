// Package update implements wingtip's atomic self-updater: resolve the
// latest GitHub Release, download the platform tarball, verify it against
// the release's SHA256SUMS, then atomically swap the running binary
// (write temp in the same directory, chmod, rename over the old file).
package update

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/exec-architect0/wingtip/internal/version"
)

// Release describes a GitHub release.
type Release struct {
	TagName string  `json:"tag_name"`
	Assets  []Asset `json:"assets"`
}

// Asset is one release asset.
type Asset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
	Size int64  `json:"size"`
}

// Client talks to GitHub (injectable base for tests).
type Client struct {
	BaseURL string // default https://api.github.com
	HTTP    *http.Client
	// Token optionally authenticates API calls (GITHUB_TOKEN /
	// WINGTIP_GITHUB_TOKEN), e.g. behind rate limits.
	Token string
}

func (c *Client) base() string {
	if c.BaseURL != "" {
		return c.BaseURL
	}
	return "https://api.github.com"
}

func (c *Client) httpc() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 60 * time.Second}
}

// downloadHTTPClient is for the multi-megabyte tarball transfer: a
// 60-second cap aborts perfectly healthy downloads on slow links.
func (c *Client) downloadHTTPClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Minute}
}

// Latest fetches the latest release.
func (c *Client) Latest() (*Release, error) {
	req, err := http.NewRequest("GET", c.base()+"/repos/exec-architect0/wingtip/releases/latest", nil)
	if err != nil {
		return nil, err
	}
	c.authorize(req)
	resp, err := c.httpc().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("releases/latest: %s", resp.Status)
	}
	var r Release
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, err
	}
	return &r, nil
}

// assetName is the tarball name for the RUNNING flavor and arch: a
// gtk or desktop install updates in place instead of being silently
// replaced by the headless build.
func assetName() string { return assetNameFor(version.Flavor, runtime.GOARCH) }

// assetNameFor is the testable form of assetName.
func assetNameFor(flavor, arch string) string {
	switch flavor {
	case "gtk":
		return fmt.Sprintf("wingtip-gtk-linux-%s.tar.gz", arch)
	case "desktop":
		return fmt.Sprintf("wingtip-desktop-linux-%s.tar.gz", arch)
	default:
		return fmt.Sprintf("wingtip-linux-%s.tar.gz", arch)
	}
}

// binaryName is the name of the wingtip executable inside the flavor's
// tarball (the release workflow names each flavor's binary).
func binaryName() string { return binaryNameFor(version.Flavor, runtime.GOARCH) }

// binaryNameFor is the testable form of binaryName.
func binaryNameFor(flavor, arch string) string {
	switch flavor {
	case "gtk":
		if arch == "arm64" {
			return "wingtip-arm64-gtk"
		}
		return "wingtip-gtk"
	case "desktop":
		return "wingtip-desktop"
	default:
		if arch == "arm64" {
			return "wingtip-arm64"
		}
		return "wingtip"
	}
}

// sumsAsset is the checksums file name.
const sumsAsset = "SHA256SUMS"

// Plan describes what an update would do.
type Plan struct {
	Current  string
	Next     string
	URL      string
	Checksum string
	HasSums  bool
}

// Check compares the current version with the latest release and
// returns the download plan (nil when current >= latest).
func (c *Client) Check(current string) (*Plan, error) {
	rel, err := c.Latest()
	if err != nil {
		return nil, err
	}
	if rel.TagName == "" {
		return nil, errors.New("update: release has no tag")
	}
	if compareVersions(current, rel.TagName) >= 0 {
		return nil, nil
	}
	// the flavor of THIS binary, not the default one: a gtk/desktop
	// install must stay gtk/desktop across updates
	flavor, arch := version.Flavor, runtime.GOARCH
	tarName := assetNameFor(flavor, arch)
	var sums, tar Asset
	for _, a := range rel.Assets {
		if a.Name == sumsAsset {
			sums = a
		}
		if a.Name == tarName {
			tar = a
		}
	}
	if tar.Name == "" {
		return nil, fmt.Errorf("update: release %s has no %s asset (this is a %s build)", rel.TagName, tarName, flavor)
	}
	if sums.Name == "" {
		return nil, fmt.Errorf("update: release %s has no %s", rel.TagName, sumsAsset)
	}
	// fetch SHA256SUMS and extract the checksum line
	sumsBody, err := c.fetchText(sums.URL)
	if err != nil {
		return nil, err
	}
	want, err := checksumFor(sumsBody, tarName)
	if err != nil {
		return nil, err
	}
	return &Plan{
		Current:  current,
		Next:     rel.TagName,
		URL:      tar.URL,
		Checksum: want,
		HasSums:  true,
	}, nil
}

func (c *Client) fetchText(url string) (string, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return "", err
	}
	c.authorize(req)
	resp, err := c.httpc().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("GET: %s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// checksumFor extracts the hex sha256 for a file from SHA256SUMS text.
func checksumFor(sums, name string) (string, error) {
	for _, line := range strings.Split(sums, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) == 2 {
			if strings.TrimPrefix(fields[1], "*") == name {
				return strings.ToLower(fields[0]), nil
			}
		}
	}
	return "", fmt.Errorf("update: %s not listed in SHA256SUMS", name)
}

// Apply downloads the plan's tarball, verifies the checksum, extracts
// the wingtip binary, and atomically swaps it in. Returns the new version.
func (c *Client) Apply(plan *Plan, currentExe string) error {
	if plan == nil {
		return errors.New("update: nil plan")
	}
	// 1. download
	tmpDir, err := os.MkdirTemp("", "wingtip-update-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	tarPath := filepath.Join(tmpDir, assetName())
	if err := c.downloadFile(plan.URL, tarPath); err != nil {
		return err
	}
	// 2. verify sha256 against SHA256SUMS
	got, err := fileSHA256(tarPath)
	if err != nil {
		return err
	}
	if got != plan.Checksum {
		return fmt.Errorf("update: checksum mismatch: got %s want %s", got, plan.Checksum)
	}
	// 3. extract the flavor's binary from the tar.gz (the release
	// names it per flavor — headless amd64 "wingtip", arm64
	// "wingtip-arm64", gtk "wingtip[-arm64]-gtk", desktop
	// "wingtip-desktop")
	binPath := filepath.Join(tmpDir, "wingtip")
	if err := extractBinary(tarPath, binPath, binaryName()); err != nil {
		return err
	}
	// 4. atomic swap: same-directory temp file + rename
	if currentExe == "" {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		currentExe = exe
	}
	dstDir := filepath.Dir(currentExe)
	tmpBin := filepath.Join(dstDir, ".wingtip.new")
	if err := copyFile(binPath, tmpBin); err != nil {
		return err
	}
	if err := os.Chmod(tmpBin, 0o755); err != nil {
		return err
	}
	// keep the previous binary for rollback as a COPY first: the old
	// two-rename dance had a crash window in which the install had NO
	// binary at all. One rename over the live path is atomic on Linux.
	old := currentExe + ".old"
	_ = os.Remove(old)
	if err := copyFile(currentExe, old); err != nil {
		return fmt.Errorf("update: keeping the old binary for rollback: %w", err)
	}
	if err := os.Rename(tmpBin, currentExe); err != nil {
		// the live binary is untouched — nothing to roll back
		_ = os.Remove(old)
		return fmt.Errorf("update: swap failed: %w", err)
	}
	// flush the directory entry too, so the swap itself survives
	// power loss and not just the file contents
	if d, err := os.Open(dstDir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func (c *Client) downloadFile(url, dst string) error {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return err
	}
	c.authorize(req)
	resp, err := c.downloadHTTPClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("GET %s: %s", filepath.Base(url), resp.Status)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// fileSHA256 hex-hashes a file.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// compareVersions returns >0 when a > b ("v0.2.0" vs "0.1.0").
func compareVersions(a, b string) int {
	av := parseSemver(a)
	bv := parseSemver(b)
	for i := 0; i < 3; i++ {
		if av[i] != bv[i] {
			if av[i] > bv[i] {
				return 1
			}
			return -1
		}
	}
	return 0
}

func parseSemver(s string) [3]int {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	var out [3]int
	parts := strings.SplitN(s, ".", 3)
	for i, p := range parts {
		if i > 2 {
			break
		}
		n := 0
		for _, r := range p {
			if r < '0' || r > '9' {
				break
			}
			n = n*10 + int(r-'0')
		}
		out[i] = n
	}
	return out
}

// extractBinary pulls the flavor's binary out of the tar.gz: only the
// entry named `want` is accepted, so a headless tarball can never
// satisfy (or silently overwrite) a gtk/desktop update.
func extractBinary(tarPath, binPath, want string) error {
	f, err := os.Open(tarPath)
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
		if hdr.Typeflag == tar.TypeReg && filepath.Base(hdr.Name) == want {
			out, err := os.Create(binPath)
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
	return fmt.Errorf("update: %s not in archive", want)
}

// copyFile duplicates a file with mode preserved.
// copyFile copies src to dst, flushing it to disk before returning —
// a binary that lives in the page cache only does not survive power
// loss.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	si, err := os.Stat(src)
	if err != nil {
		return err
	}
	return os.Chmod(dst, si.Mode())
}

// authorize attaches the optional token and a user agent.
func (c *Client) authorize(req *http.Request) {
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "wingtip")
	}
	tok := c.Token
	if tok == "" {
		tok = os.Getenv("WINGTIP_GITHUB_TOKEN")
	}
	if tok == "" {
		tok = os.Getenv("GITHUB_TOKEN")
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
}
