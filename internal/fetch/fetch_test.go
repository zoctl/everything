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
