package cas

import (
	"bytes"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zoctl/everything/internal/gc"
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

// What a server is sent: blobs that have to match their digests, and
// digests that have to be digests.
func TestFromOutside(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "cache"))
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("some data")
	d := reapi.DigestOf(data)
	for what, want := range map[string]reapi.Digest{
		"another hash": {Hash: reapi.DigestOf([]byte("else")).Hash, Size: d.Size},
		"another size": {Hash: d.Hash, Size: d.Size + 1},
		"a path":       {Hash: "../../../../escaped", Size: d.Size},
		"no hash":      {Size: d.Size},
	} {
		if err := s.PutReader(bytes.NewReader(data), want); !errors.Is(err, ErrDigest) {
			t.Errorf("PutReader with %s: %v", what, err)
		}
		if s.Has(want) {
			t.Errorf("PutReader with %s left a blob", what)
		}
	}
	if left, _ := os.ReadDir(filepath.Join(s.Dir(), "tmp")); len(left) != 0 {
		t.Errorf("refused blobs left %d temporary files", len(left))
	}
	if err := s.PutReader(bytes.NewReader(data), d); err != nil || !s.Has(d) {
		t.Fatalf("PutReader: %v", err)
	}
	f, err := s.Open(d)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	f.Close()
	if !bytes.Equal(got, data) {
		t.Errorf("Open read %q", got)
	}
	if sized, ok := s.Sized(d.Hash); !ok || sized != d {
		t.Errorf("Sized = %v, %v", sized, ok)
	}
	if _, ok := s.Sized(reapi.DigestOf([]byte("absent")).Hash); ok {
		t.Error("Sized found a blob that isn't there")
	}

	// Digests that aren't: nothing is there, nothing panics, nothing
	// lands outside the store.
	for _, hash := range []string{"", "ab", "../../../../escaped", strings.ToUpper(d.Hash), d.Hash + "0", d.Hash[:63] + "g"} {
		bad := reapi.Digest{Hash: hash, Size: d.Size}
		if ValidHash(hash) {
			t.Errorf("ValidHash(%q)", hash)
		}
		if s.Has(bad) {
			t.Errorf("Has(%q)", hash)
		}
		if _, err := s.Open(bad); err == nil {
			t.Errorf("Open(%q) worked", hash)
		}
		if _, ok := s.Sized(hash); ok {
			t.Errorf("Sized(%q)", hash)
		}
		if b, err := s.ActionBytes(bad); b != nil || err != nil {
			t.Errorf("ActionBytes(%q) = %q, %v", hash, b, err)
		}
		if err := s.PutActionBytes(bad, []byte("x")); err == nil {
			t.Errorf("PutActionBytes(%q) worked", hash)
		}
		if err := s.Link(bad, filepath.Join(t.TempDir(), "f"), false); err == nil {
			t.Errorf("Link(%q) worked", hash)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(s.Dir()), "escaped")); err == nil {
		t.Error("a digest that's a path made a file outside the store")
	}

	// A result is kept as it came, fields this package doesn't know
	// included, and an empty one isn't no result.
	key := reapi.DigestOf([]byte("an action"))
	if b, err := s.ActionBytes(key); b != nil || err != nil {
		t.Errorf("ActionBytes before any = %q, %v", b, err)
	}
	raw := append((&reapi.ActionResult{ExitCode: 2}).Marshal(), 0x7a, 0x01, 'x') // and a field 15
	if err := s.PutActionBytes(key, raw); err != nil {
		t.Fatal(err)
	}
	if b, err := s.ActionBytes(key); err != nil || !bytes.Equal(b, raw) {
		t.Errorf("ActionBytes = %x, %v; want %x", b, err, raw)
	}
	if r, err := s.Action(key); err != nil || r == nil || r.ExitCode != 2 {
		t.Errorf("Action = %+v, %v", r, err)
	}
	empty := reapi.DigestOf([]byte("another"))
	if err := s.PutAction(empty, &reapi.ActionResult{}); err != nil {
		t.Fatal(err)
	}
	if b, err := s.ActionBytes(empty); b == nil || len(b) != 0 || err != nil {
		t.Errorf("an empty result = %v, %v", b, err)
	}
	if r, err := s.Action(empty); r == nil || err != nil {
		t.Errorf("an empty result decodes to %v, %v", r, err)
	}
}

// The longer hashes a server takes are entries to gc as SHA-256's are.
func TestLongHashesAndGC(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "cache"))
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("some data"), 1000)
	h384, h512 := sha512.Sum384(data), sha512.Sum512(data)
	var want []string
	for _, sum := range [][]byte{h384[:], h512[:]} {
		d := reapi.Digest{Hash: hex.EncodeToString(sum), Size: int64(len(data))}
		if err := s.PutReader(bytes.NewReader(data), d); err != nil || !s.Has(d) {
			t.Fatalf("PutReader with a hash of %d: %v", len(d.Hash), err)
		}
		want = append(want, "cas/"+d.Hash[:2]+"/"+d.Hash)
	}
	listed := func() map[string]bool {
		t.Helper()
		ents, err := gc.Entries(s.Dir())
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, e := range ents {
			out[e.Path] = true
		}
		return out
	}
	if got := listed(); !got[want[0]] || !got[want[1]] {
		t.Fatalf("gc lists %v, without %v", got, want)
	}
	// Nothing may stay, a day on.
	res, err := gc.Run(s.Dir(), gc.Options{Max: 0, Now: time.Now().Add(24 * time.Hour)})
	if err != nil || len(res.Removed) != 2 {
		t.Fatalf("gc.Run removed %v, %v; want both blobs", res, err)
	}
	if got := listed(); got[want[0]] || got[want[1]] {
		t.Errorf("gc left %v", got)
	}
}
