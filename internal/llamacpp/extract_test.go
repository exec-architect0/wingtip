package llamacpp

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtractTarGzAllRestoresSONAMELinks(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "llama.tar.gz")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)

	reg := func(name string) {
		hdr := &tar.Header{Name: name, Mode: 0o755, Size: 4, Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte("DATA")); err != nil {
			t.Fatal(err)
		}
	}
	link := func(name, target string) {
		hdr := &tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: target, Mode: 0o777}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
	}
	hard := func(name, target string) {
		hdr := &tar.Header{Name: name, Typeflag: tar.TypeLink, Linkname: target, Mode: 0o644}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
	}

	reg("llama-b1/llama-server")
	reg("llama-b1/libllama-common.so.1.2.0")
	link("llama-b1/libllama-common.so.1", "libllama-common.so.1.2.0")
	link("llama-b1/libllama-common.so", "libllama-common.so.1")
	hard("llama-b1/llama-server-alias", "llama-b1/llama-server")
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(dir, "out")
	if err := extractTarGzAll(archive, dst); err != nil {
		t.Fatalf("extract: %v", err)
	}

	// the SONAME the loader looks for must resolve to the versioned file
	so := filepath.Join(dst, "libllama-common.so.1")
	fi, err := os.Lstat(so)
	if err != nil {
		t.Fatalf("the SONAME link was not restored: %v", err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("libllama-common.so.1 should be a symlink, not a copy")
	}
	got, err := os.ReadFile(so)
	if err != nil || string(got) != "DATA" {
		t.Fatalf("reading through the SONAME link: %q %v", got, err)
	}
	alias, err := os.ReadFile(filepath.Join(dst, "llama-server-alias"))
	if err != nil || string(alias) != "DATA" {
		t.Fatalf("the hard link was not restored: %q %v", alias, err)
	}
}

func TestExtractTarGzAllRejectsEscapingLinks(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "evil.tar.gz")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, name := range []string{"llama-b1/lib.so.2", "llama-b1/escape"} {
		var hdr *tar.Header
		if strings.HasSuffix(name, "escape") {
			hdr = &tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: "../../etc/passwd", Mode: 0o777}
		} else {
			hdr = &tar.Header{Name: name, Mode: 0o755, Size: 1, Typeflag: tar.TypeReg}
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "out")
	if err := extractTarGzAll(archive, dst); err == nil {
		t.Fatal("a symlink escaping the destination must be rejected")
	} else if !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("wrong error: %v", err)
	}
}
