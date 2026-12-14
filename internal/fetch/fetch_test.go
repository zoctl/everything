package fetch

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func tarOf(t *testing.T, hs ...tar.Header) *os.File {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range hs {
		h.Size = int64(len(h.Name))
		if h.Typeflag != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			tw.Write([]byte(h.Name))
		}
	}
	tw.Close()
	f, err := os.Create(filepath.Join(t.TempDir(), "a.tar"))
	if err != nil {
		t.Fatal(err)
	}
	f.Write(buf.Bytes())
	return f
}

func TestUnpack(t *testing.T) {
	f := tarOf(t,
		tar.Header{Name: "tc/bin/tool", Mode: 0o755, Typeflag: tar.TypeReg},
		tar.Header{Name: "tc/lib/", Mode: 0o755, Typeflag: tar.TypeDir},
		tar.Header{Name: "tc/lib/link", Linkname: "../bin/tool", Typeflag: tar.TypeSymlink},
	)
	dir := t.TempDir()
	if err := unpack(f, dir); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, "tc", "lib", "link"))
	if err != nil || fi.Mode()&0o100 == 0 {
		t.Errorf("link: %v %v", fi, err)
	}
	if err := readOnly(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tc", "bin", "new"), nil, 0o644); err == nil {
		t.Errorf("wrote into a read-only toolchain")
	}
	if err := RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
}

func TestUnpackEscapes(t *testing.T) {
	for _, h := range []tar.Header{
		{Name: "../evil", Typeflag: tar.TypeReg},
		{Name: "/etc/evil", Typeflag: tar.TypeReg},
		{Name: "a/link", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink},
		{Name: "a/link", Linkname: "../../x", Typeflag: tar.TypeSymlink},
	} {
		err := unpack(tarOf(t, h), t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "outside the archive") {
			t.Errorf("%s -> %s: %v", h.Name, h.Linkname, err)
		}
	}
}

// The archives in testdata hold one file, tc/bin/tool, packed by
// Python's tarfile.
func TestUnpackFormats(t *testing.T) {
	for _, name := range []string{"tool.tar.xz", "tool.tar.bz2"} {
		f, err := os.Open(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := unpack(f, dir); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		f.Close()
		b, err := os.ReadFile(filepath.Join(dir, "tc", "bin", "tool"))
		if err != nil || string(b) != "#!/bin/sh\necho tool\n" {
			t.Errorf("%s: tool = %q, %v", name, b, err)
		}
	}
	zst := filepath.Join(t.TempDir(), "a.tar.zst")
	if err := os.WriteFile(zst, []byte("\x28\xb5\x2f\xfd and the rest"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(zst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := unpack(f, t.TempDir()); err == nil || !strings.Contains(err.Error(), "zstd") {
		t.Errorf("zstd: %v", err)
	}
}

// A link whose target reads as inside the archive can still lead out of
// it through another link: x/y/b is the archive's top, so b/../../out
// is two directories above it. Nothing is written through either.
func TestUnpackThroughLinks(t *testing.T) {
	top := t.TempDir()
	dir := filepath.Join(top, "tmp", "toolchain")
	out := filepath.Join(top, "out")
	for _, d := range []string{dir, out} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	err := unpack(tarOf(t,
		tar.Header{Name: "x/y/b", Linkname: "../..", Typeflag: tar.TypeSymlink},
		tar.Header{Name: "x/y/link", Linkname: "b/../../out", Typeflag: tar.TypeSymlink},
		tar.Header{Name: "x/y/link/evil", Mode: 0o644, Typeflag: tar.TypeReg},
	), dir)
	if err == nil {
		t.Errorf("unpacked a file through a link out of the archive")
	}
	if items, _ := os.ReadDir(out); len(items) > 0 {
		t.Errorf("the archive wrote %s outside itself", items[0].Name())
	}
	// A hard link to a file outside, by the same road.
	if err := os.WriteFile(filepath.Join(out, "secret"), []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir2 := filepath.Join(top, "tmp", "toolchain2")
	os.MkdirAll(dir2, 0o755)
	err = unpack(tarOf(t,
		tar.Header{Name: "x/y/b", Linkname: "../..", Typeflag: tar.TypeSymlink},
		tar.Header{Name: "x/y/link", Linkname: "b/../../out", Typeflag: tar.TypeSymlink},
		tar.Header{Name: "got", Linkname: "x/y/link/secret", Typeflag: tar.TypeLink},
	), dir2)
	if _, serr := os.Lstat(filepath.Join(dir2, "got")); err == nil || serr == nil {
		t.Errorf("hard-linked a file outside the archive into it: %v", err)
	}
	// Links that stay inside still work, files through them too.
	dir3 := filepath.Join(top, "tmp", "toolchain3")
	os.MkdirAll(dir3, 0o755)
	err = unpack(tarOf(t,
		tar.Header{Name: "real/", Mode: 0o755, Typeflag: tar.TypeDir},
		tar.Header{Name: "alias", Linkname: "real", Typeflag: tar.TypeSymlink},
		tar.Header{Name: "alias/file", Mode: 0o644, Typeflag: tar.TypeReg},
	), dir3)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir3, "real", "file")); err != nil {
		t.Error(err)
	}
}
