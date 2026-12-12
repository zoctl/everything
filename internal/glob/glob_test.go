package glob

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestMatch(t *testing.T) {
	for _, tc := range []struct {
		pattern, name string
		want          bool
	}{
		{"*.go", "a.go", true},
		{"*.go", "sub/a.go", false},
		{"**/*.go", "a.go", true},
		{"**/*.go", "sub/deep/a.go", true},
		{"sub/**", "sub/a/b", true},
		{"sub/**/x.txt", "sub/x.txt", true},
		{"sub/**/x.txt", "sub/a/b/x.txt", true},
		{"sub/**/x.txt", "other/x.txt", false},
		{"**/**/a", "a", true},
		{"a?.txt", "ab.txt", true},
		{"[ab].txt", "c.txt", false},
		{"*", "a/b", false},
	} {
		if got := Match(tc.pattern, tc.name); got != tc.want {
			t.Errorf("Match(%q, %q) = %v, want %v", tc.pattern, tc.name, got, tc.want)
		}
	}
}

func TestValid(t *testing.T) {
	for _, p := range []string{"*.go", "**/*.go", "a/[bc]/d"} {
		if err := Valid(p); err != nil {
			t.Errorf("Valid(%q): %v", p, err)
		}
	}
	for _, p := range []string{"", "/abs", "a//b", "../x", "./x", "a**", "[", "a/**b"} {
		if Valid(p) == nil {
			t.Errorf("Valid(%q) = nil, want an error", p)
		}
	}
}

func TestFilesAndFilter(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"a.go", "a_test.go", "b.txt", "sub/c.go", "skip/d.go", ".hidden/e.go", ".dotfile"} {
		p := filepath.Join(dir, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files, err := Files(dir, func(rel string) bool { return rel == "skip" })
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".dotfile", "a.go", "a_test.go", "b.txt", "sub/c.go"}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("Files = %q, want %q", files, want)
	}
	got := Filter(files, []string{"**/*.go"}, []string{"*_test.go"})
	if want := []string{"a.go", "sub/c.go"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Filter = %q, want %q", got, want)
	}
}
