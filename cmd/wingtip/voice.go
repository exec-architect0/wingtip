package main

import (
	"archive/tar"
	"compress/bzip2"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/exec-architect0/wingtip/internal/config"
	"github.com/exec-architect0/wingtip/internal/voice"
)

// voiceInit downloads the local voice engines and models:
//   - piper (TTS) release binary + the en_US-amy-medium voice,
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

	// 1. piper binary (PATH, or the cached download)
	if voice.PiperBinary() == "" {
		fmt.Println("piper: downloading release binary")
		url := "https://github.com/rhasspy/piper/releases/latest/download/piper_linux_x86_64.tar.gz"
		dst := filepath.Join(vdir, "piper.tar.gz")
		if err := downloadTo(url, dst); err != nil {
			return fmt.Errorf("piper download: %w", err)
		}
		if err := extractArchive(dst, filepath.Join(vdir, "piper"), false); err != nil {
			return err
		}
		_ = os.Remove(dst)
		fmt.Printf("piper: %s\n", voice.PiperBinary())
	} else {
		fmt.Println("piper: already installed")
	}

	// 2. piper voice model (en_US-amy-medium + its .onnx.json config)
	voiceOnnx := filepath.Join(vdir, "piper", "en_US-amy-medium.onnx")
	if _, err := os.Stat(voiceOnnx); err != nil {
		if err := os.MkdirAll(filepath.Dir(voiceOnnx), 0o755); err != nil {
			return err
		}
		fmt.Println("piper voice: downloading en_US-amy-medium")
		// The URL is the one piper's own downloader uses (download.py).
		const base = "https://huggingface.co/rhasspy/piper-voices/resolve/v1.0.0/en/en_US/amy/medium/en_US-amy-medium"
		if err := downloadTo(base+".onnx", voiceOnnx); err != nil {
			return fmt.Errorf("piper voice download: %w", err)
		}
		if err := downloadTo(base+".onnx.json", voiceOnnx+".json"); err != nil {
			return fmt.Errorf("piper voice config download: %w", err)
		}
	} else {
		fmt.Println("piper voice: already downloaded")
	}

	// 3. sherpa-onnx Parakeet model (encoder/decoder/joiner/tokens)
	stt := voice.NewSherpaSTT()
	missing := false
	for _, f := range stt.Files() {
		if _, err := os.Stat(f); err != nil {
			missing = true
			break
		}
	}
	if missing {
		fmt.Println("sherpa parakeet-tdt-0.6b-v3 int8: downloading model")
		parakeet := "https://github.com/k2-fsa/sherpa-onnx/releases/download/asr-models/sherpa-onnx-nemo-parakeet-tdt-0.6b-v3-int8.tar.bz2"
		dst := filepath.Join(vdir, "parakeet.tar.bz2")
		if err := downloadTo(parakeet, dst); err != nil {
			return fmt.Errorf("parakeet download: %w", err)
		}
		if err := extractArchive(dst, stt.ModelDir, true); err != nil {
			return err
		}
		_ = os.Remove(dst)
		fmt.Printf("parakeet: %s\n", stt.ModelDir)
	} else {
		fmt.Println("sherpa parakeet: already downloaded")
	}

	// 4. the sherpa-onnx 1.13 shared library + CLI. The library is what
	// makes STT fast: wingtip dlopens it and keeps the recognizer in
	// process, so a spoken line decodes in ~1 s instead of cold-spawning
	// the CLI (which reloads the whole 600M-parameter model from disk
	// EVERY utterance, ~3-10 s). Machines that only ran the old steps
	// 1-3 got the CLI fallback silently — the "insane latency between
	// saying something and it showing up" report.
	libDst := filepath.Join(vdir, "sherpa-lib", "libsherpa-onnx-c-api.so")
	if _, err := os.Stat(libDst); err != nil {
		fmt.Println("sherpa-onnx: downloading the shared library (v1.13.8)")
		pkg := "https://github.com/k2-fsa/sherpa-onnx/releases/download/v1.13.8/sherpa-onnx-v1.13.8-linux-x64-shared-no-tts-lib.tar.bz2"
		dst := filepath.Join(vdir, "sherpa.tar.bz2")
		if err := downloadTo(pkg, dst); err != nil {
			return fmt.Errorf("sherpa-onnx download: %w", err)
		}
		extract := filepath.Join(vdir, "sherpa-unpack")
		if err := os.RemoveAll(extract); err != nil {
			return err
		}
		if err := extractArchive(dst, extract, true); err != nil {
			return err
		}
		_ = os.Remove(dst)
		// extractArchive hoists the wrapper dir, so lib/ sits directly
		// under extract; the .so pair lands in sherpa-lib/ (the
		// library's RPATH is $ORIGIN, so they must live together)
		if err := os.MkdirAll(filepath.Dir(libDst), 0o755); err != nil {
			return err
		}
		for _, so := range []string{"libsherpa-onnx-c-api.so", "libonnxruntime.so"} {
			if err := copyFile(filepath.Join(extract, "lib", so), filepath.Join(vdir, "sherpa-lib", so)); err != nil {
				return fmt.Errorf("sherpa-onnx lib %s: %w", so, err)
			}
		}
		_ = os.RemoveAll(extract)
		fmt.Printf("sherpa-onnx: %s\n", libDst)
	} else {
		fmt.Println("sherpa-onnx library: already installed")
	}

	// 5. sherpa-onnx CLI (the fallback when the library cannot load).
	// Bundled beside the models: a PATH-only fallback is no fallback.
	cliDst := filepath.Join(vdir, "sherpa-cli-bin", "sherpa-onnx-offline")
	if _, err := os.Stat(cliDst); err != nil {
		fmt.Println("sherpa-onnx: downloading the CLI (v1.13.8)")
		pkg := "https://github.com/k2-fsa/sherpa-onnx/releases/download/v1.13.8/sherpa-onnx-v1.13.8-linux-x64-static-no-tts.tar.bz2"
		dst := filepath.Join(vdir, "sherpa-cli.tar.bz2")
		if err := downloadTo(pkg, dst); err != nil {
			return fmt.Errorf("sherpa-onnx CLI download: %w", err)
		}
		extract := filepath.Join(vdir, "sherpa-cli-unpack")
		if err := os.RemoveAll(extract); err != nil {
			return err
		}
		if err := extractArchive(dst, extract, true); err != nil {
			return err
		}
		_ = os.Remove(dst)
		if err := os.MkdirAll(filepath.Dir(cliDst), 0o755); err != nil {
			return err
		}
		if err := copyFile(filepath.Join(extract, "bin", "sherpa-onnx-offline"), cliDst); err != nil {
			return fmt.Errorf("sherpa-onnx CLI: %w", err)
		}
		_ = os.Chmod(cliDst, 0o755)
		_ = os.RemoveAll(extract)
		fmt.Printf("sherpa-onnx CLI: %s\n", cliDst)
	} else {
		fmt.Println("sherpa-onnx CLI: already installed")
	}

	fmt.Println("\nEnable voice in the config:")
	fmt.Printf("  %s:\n  [voice]\n  enabled = true\n", config.Path())
	return nil
}

// voiceModelsDir matches internal/voice.voiceDir: the model paths baked
// into the engines must be the ones init downloads into.
func voiceModelsDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "wingtip", "voice"), nil
}

// copyFile copies one regular file (used by the sherpa-onnx step to
// place the .so pair and the CLI where the engines expect them).
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// dlClient bounds voice-model downloads: a stalled connection used to
// hang `wingtip voice init` indefinitely.
var dlClient = &http.Client{Timeout: 30 * time.Minute}

func downloadTo(url, dst string) error {
	fmt.Printf("  fetching %s\n", url)
	resp, err := dlClient.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	// download to .part and rename: an interrupted multi-hundred-MB
	// model was previously left behind and then treated as complete on
	// the next run ("already downloaded"), failing only inside piper
	f, err := os.Create(dst + ".part")
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(dst+".part", dst) // atomic: complete files only
}

// extractArchive unpacks a tar.gz (bz2=false) or tar.bz2 (bz2=true)
// archive into dest, skipping symlinks and path escapes, and hoists a
// single top-level directory (both the piper and parakeet tarballs wrap
// everything in one root folder) so dest holds the files directly.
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
			return flattenArchive(dest)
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

// flattenArchive moves the contents of dest's single root directory up
// into dest itself and removes the wrapper; anything else (no entries,
// several entries, a lone file) is left untouched.
func flattenArchive(dest string) error {
	entries, err := os.ReadDir(dest)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		return err
	}
	root := filepath.Join(dest, entries[0].Name())
	inner, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, e := range inner {
		if err := os.Rename(filepath.Join(root, e.Name()), filepath.Join(dest, e.Name())); err != nil {
			return err
		}
	}
	return os.Remove(root)
}
