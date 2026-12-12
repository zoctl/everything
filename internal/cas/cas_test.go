package cas

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/zoctl/everything/internal/reapi"
)

func TestStore(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "cache"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.Put([]byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if d != reapi.DigestOf([]byte("hello")) || !s.Has(d) {
		t.Fatalf("Put = %s, not in the store", d)
	}
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	fd, err := s.PutFile(src)
	if err != nil || fd != d {
		t.Fatalf("PutFile = %s, %v; want %s", fd, err, d)
	}
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(other, []byte("other"), 0o644); err != nil {
		t.Fatal(err)
	}
	od, err := s.PutFile(other)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := s.Read(od); err != nil || string(b) != "other" {
		t.Fatalf("Read = %q, %v", b, err)
	}

	for _, exe := range []bool{false, true} {
		dst := filepath.Join(dir, "out", map[bool]string{false: "plain", true: "exe"}[exe])
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := s.Link(d, dst, exe); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode()&0o111 != 0; got != exe {
			t.Errorf("Link(executable %v): mode %v", exe, fi.Mode())
		}
		if b, _ := os.ReadFile(dst); string(b) != "hello" {
			t.Errorf("Link: %q", b)
		}
	}

	key := reapi.DigestOf([]byte("action"))
	if r, err := s.Action(key); r != nil || err != nil {
		t.Fatalf("Action before PutAction = %v, %v", r, err)
	}
	want := &reapi.ActionResult{OutputFiles: []reapi.OutputFile{{Path: "x", Digest: d}}}
	if err := s.PutAction(key, want); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Action(key); err != nil || !reflect.DeepEqual(r, want) {
		t.Fatalf("Action = %+v, %v", r, err)
	}
}
