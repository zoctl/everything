package cas

import (
	"os"
	"path/filepath"
	"testing"
)

// On a volume that clones, Link's file is its own, with the blob's
// bytes and mode; where it doesn't, or once that's known, a hard link.
func TestLinkClones(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.Put([]byte("hello\n"))
	if err != nil {
		t.Fatal(err)
	}
	blob, err := os.Stat(s.path("cas", d))
	if err != nil {
		t.Fatal(err)
	}
	was := cloneless.Load()
	defer cloneless.Store(was)
	dir := t.TempDir()
	for _, tc := range []struct {
		name       string
		executable bool
		hard       bool
		mode       os.FileMode
	}{
		{"clone", false, false, 0o444},
		{"clone.x", true, false, 0o555},
		{"hard", false, true, 0o444},
	} {
		if tc.hard {
			cloneless.Store(true)
		}
		dst := filepath.Join(dir, tc.name)
		if err := s.Link(d, dst, tc.executable); err != nil {
			t.Fatal(err)
		}
		if err := s.Link(d, dst, tc.executable); err == nil {
			t.Errorf("%s: linked over a file that was there", tc.name)
		}
		b, err := os.ReadFile(dst)
		fi, serr := os.Stat(dst)
		if err != nil || serr != nil || string(b) != "hello\n" || fi.Mode().Perm() != tc.mode {
			t.Fatalf("%s: %q %v %v %v", tc.name, b, fi.Mode(), err, serr)
		}
		// A volume without clones has every one a hard link.
		if same := os.SameFile(blob, fi); same != (tc.hard || cloneless.Load()) {
			t.Errorf("%s: the blob's own file is %v, cloneless is %v", tc.name, same, cloneless.Load())
		}
	}
}
