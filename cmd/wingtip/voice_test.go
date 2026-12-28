package main

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

// mkTar builds a tar.gz containing the given entries:
// name -> contents; names ending in "/" become plain directories.
func mkTar(t *testing.T, path string, entries map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for name, body := range entries {
		if name == "" {
			continue
		}
		if name[len(name)-1] == '/' {
			if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		hdr := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

func TestExtractArchiveFlattensRootDir(t *testing.T) {
	dir := t.TempDir()
	// the shape of both real downloads: one wrapper directory
	archive := filepath.Join(dir, "models.tar")
	mkTar(t, archive, map[string]string{
		"sherpa-onnx-nemo-parakeet-tdt-0.6b-v3-int8/":                 "",
		"sherpa-onnx-nemo-parakeet-tdt-0.6b-v3-int8/tokens.txt":       "a b c",
		"sherpa-onnx-nemo-parakeet-tdt-0.6b-v3-int8/test_wavs/":       "",
		"sherpa-onnx-nemo-parakeet-tdt-0.6b-v3-int8/test_wavs/en.wav": "RIFF",
	})
	dest := filepath.Join(dir, "out")
	if err := extractArchive(archive, dest, false); err != nil {
		t.Fatal(err)
	}
	// the model files must sit directly in dest — that is where
	// NewSherpaSTT().ModelDir points the engine
	body, err := os.ReadFile(filepath.Join(dest, "tokens.txt"))
	if err != nil {
		t.Fatalf("tokens.txt not hoisted: %v", err)
	}
	if string(body) != "a b c" {
		t.Fatalf("tokens.txt = %q", body)
	}
	if _, err := os.Stat(filepath.Join(dest, "test_wavs", "en.wav")); err != nil {
		t.Fatalf("nested files not preserved: %v", err)
	}
	// the wrapper directory must be gone
	if _, err := os.Stat(filepath.Join(dest, "sherpa-onnx-nemo-parakeet-tdt-0.6b-v3-int8")); !os.IsNotExist(err) {
		t.Fatal("wrapper directory still present")
	}
}

func TestExtractArchiveNoRootDir(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "flat.tar")
	mkTar(t, archive, map[string]string{
		"piper":  "binary",
		"README": "hi",
	})
	dest := filepath.Join(dir, "out")
	if err := extractArchive(archive, dest, false); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"piper": "binary", "README": "hi"} {
		body, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if string(body) != want {
			t.Fatalf("%s = %q", name, body)
		}
	}
}

func TestExtractArchiveSkipsPathEscape(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "evil.tar")
	mkTar(t, archive, map[string]string{
		"ok.txt":        "fine",
		"../escape.txt": "bad",
	})
	dest := filepath.Join(dir, "out")
	if err := extractArchive(archive, dest, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "escape.txt")); !os.IsNotExist(err) {
		t.Fatal("path escape was not skipped")
	}
	if _, err := os.Stat(filepath.Join(dest, "ok.txt")); err != nil {
		t.Fatal("safe entry dropped")
	}
}
