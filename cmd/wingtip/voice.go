package main

import (
	"archive/tar"
	"compress/bzip2"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/exec-architect0/wingtip/internal/config"
)

// voiceInit downloads the local voice engines and models:
//   - piper (TTS) release binary + an English voice model,
//   - the sherpa-onnx Parakeet TDT 0.6B v3 int8 STT model.
//
// The sherpa-onnx CLI itself is installed by the user (the doctor prints
// the exact command).
func voiceInit() error {
	vdir, err := voiceModelsDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(vdir, 0o755); err != nil {
		return err
	}

	// 1. piper binary + voice
	if _, err := exec.LookPath("piper"); err != nil {
		fmt.Println("piper: downloading release binary")
		url := "https://github.com/rhasspy/piper/releases/latest/download/piper_linux_x64.tar.gz"
		dst := filepath.Join(vdir, "piper.tar.gz")
		if err := downloadTo(url, dst); err != nil {
			return fmt.Errorf("piper download: %w", err)
		}
		if err := extractArchive(dst, filepath.Join(vdir, "piper"), false); err != nil {
			return err
		}
		fmt.Printf("piper: %s\n", filepath.Join(vdir, "piper", "piper", "piper"))
	} else {
		fmt.Println("piper: already installed")
	}

	// 2. sherpa-onnx Parakeet model
	parakeet := "https://github.com/k2-fsa/sherpa-onnx/releases/download/asr-models/sherpa-onnx-nemo-parakeet-tdt-0.6b-v3-int8.tar.bz2"
	dst := filepath.Join(vdir, "parakeet.tar.bz2")
	if _, err := os.Stat(filepath.Join(vdir, "sherpa-parakeet", "tokens.txt")); err != nil {
		fmt.Println("sherpa parakeet-tdt-0.6b-v3 int8: downloading model")
		if err := downloadTo(parakeet, dst); err != nil {
			return fmt.Errorf("parakeet download: %w", err)
		}
		if err := extractArchive(dst, filepath.Join(vdir, "sherpa-parakeet"), true); err != nil {
			return err
		}
		fmt.Printf("parakeet: %s\n", filepath.Join(vdir, "sherpa-parakeet"))
	} else {
		fmt.Println("sherpa parakeet: already downloaded")
	}

	// 3. sherpa-onnx CLI (expected by the STT engine)
	if _, err := exec.LookPath("sherpa-onnx-offline"); err != nil {
		fmt.Println("\nsherpa-onnx CLI missing. Install it:")
		fmt.Println("  download a prebuilt linux binary from https://github.com/k2-fsa/sherpa-onnx/releases")
		fmt.Println("  (or build: git clone --depth 1 https://github.com/k2-fsa/sherpa-onnx; cd sherpa-onnx; ./setup-installer.sh)")
	}

	fmt.Println("\nEnable voice in the config:")
	fmt.Printf("  %s:\n  [voice]\n  enabled = true\n", config.Path())
	return nil
}

func voiceModelsDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "wingtip", "voice"), nil
}

func downloadTo(url, dst string) error {
	fmt.Printf("  fetching %s\n", url)
	resp, err := http.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s: %s", url, resp.Status)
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

// extractArchive unpacks a tar.gz (bz2=false) or tar.bz2 (bz2=true)
// archive into dest, skipping symlinks and path escapes.
func extractArchive(archive, dest string, bz2 bool) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	var tr *tar.Reader
	if bz2 {
		tr = tar.NewReader(bzip2.NewReader(f))
	} else {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		tr = tar.NewReader(gz)
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(hdr.Name)
		if strings.HasPrefix(name, "..") || strings.Contains(name, ".."+string(filepath.Separator)) {
			continue // path escape: skip
		}
		target := filepath.Join(dest, name)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.Create(target)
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
			_ = os.Chmod(target, os.FileMode(hdr.Mode)&0o777)
		}
	}
}
