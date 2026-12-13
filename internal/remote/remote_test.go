package remote_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/reapi"
	"github.com/zoctl/everything/internal/remote"
	"github.com/zoctl/everything/internal/rpc"
	"github.com/zoctl/everything/internal/server"
)

func store(t *testing.T) *cas.Store {
	t.Helper()
	s, err := cas.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return c
}

func random(t *testing.T, n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func put(t *testing.T, s *cas.Store, b []byte) reapi.Digest {
	t.Helper()
	d, err := s.Put(b)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// listen serves s on a port of its own and returns a client's target.
func listen(t *testing.T, s *rpc.Server, also ...func(context.Context)) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("can't listen: %v", err)
	}
	c, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for _, f := range also {
		wg.Add(1)
		go func() { defer wg.Done(); f(c) }()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := s.Serve(c, l, "", ""); err != nil {
			t.Errorf("Serve: %v", err)
		}
	}()
	t.Cleanup(func() { cancel(); wg.Wait() })
	return "grpc://" + l.Addr().String()
}

func dial(t *testing.T, target string) *remote.Client {
	t.Helper()
	c, err := remote.Dial(target, rpc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

// real is a client of everything's own server, and the server's store.
func real(t *testing.T) (*remote.Client, *cas.Store, string) {
	t.Helper()
	st := store(t)
	s := server.New(st, server.Options{})
	target := listen(t, s.RPC(), s.Run)
	return dial(t, target), st, target
}

// Blobs of every size go up and come back: the ones a batch takes, the
// ones that fill several, the ones that go through ByteStream, and the
// empty one, which nobody sends.
func TestBlobs(t *testing.T) {
	c, theirs, _ := real(t)
	mine := store(t)
	blobs := [][]byte{
		nil,
		[]byte("small"),
		random(t, 900<<10), random(t, 900<<10), random(t, 900<<10), // three don't fit one batch
		random(t, 1<<20),   // the biggest a batch takes
		random(t, 1<<20+1), // ByteStream, in two pieces
		random(t, 5<<20+7), // and in several
	}
	var ds []reapi.Digest
	for _, b := range blobs {
		ds = append(ds, put(t, mine, b))
	}
	missing, err := c.Missing(ctx(t), ds[1:])
	if err != nil || len(missing) != len(ds)-1 {
		t.Fatalf("Missing = %d of %d, %v", len(missing), len(ds)-1, err)
	}
	// Twice over, and one the server already has.
	put(t, theirs, blobs[2])
	if err := c.Upload(ctx(t), mine, append(append([]reapi.Digest{}, ds...), ds...)); err != nil {
		t.Fatal(err)
	}
	for i, d := range ds[1:] {
		got, err := theirs.Read(d)
		if err != nil || !bytes.Equal(got, blobs[i+1]) {
			t.Errorf("blob %d of %d bytes on the server: %v", i+1, d.Size, err)
		}
	}
	if missing, err := c.Missing(ctx(t), ds[1:]); err != nil || len(missing) != 0 {
		t.Errorf("after the upload, Missing = %v, %v", missing, err)
	}
	// Again changes nothing.
	if err := c.Upload(ctx(t), mine, ds); err != nil {
		t.Errorf("a second upload: %v", err)
	}

	other := store(t)
	if err := c.Download(ctx(t), other, append(append([]reapi.Digest{}, ds...), ds...)); err != nil {
		t.Fatal(err)
	}
	for i, d := range ds {
		got, err := other.Read(d)
		if err != nil || !bytes.Equal(got, blobs[i]) {
			t.Errorf("blob %d of %d bytes downloaded: %v", i, d.Size, err)
		}
	}
	// What the store has isn't asked for: the server can lose it.
	if err := os.RemoveAll(filepath.Join(theirs.Dir(), "cas")); err != nil {
		t.Fatal(err)
	}
	if err := c.Download(ctx(t), other, ds); err != nil {
		t.Errorf("a download of what's here: %v", err)
	}
	// And what neither has is an error naming the blob.
	for _, d := range []reapi.Digest{reapi.DigestOf([]byte("gone")), {Hash: reapi.DigestOf([]byte("big and gone")).Hash, Size: 3 << 20}} {
		err := c.Download(ctx(t), store(t), []reapi.Digest{d})
		if rpc.Code(err) != rpc.NotFound || !strings.Contains(err.Error(), d.Hash) {
			t.Errorf("a blob nobody has: %v", err)
		}
	}
	// A blob the store doesn't have can't go up.
	if err := c.Upload(ctx(t), store(t), []reapi.Digest{reapi.DigestOf([]byte("never stored"))}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an upload from a store without the blob: %v", err)
	}
}

// A file goes up under the digest it's said to have, when the server
// lacks it and it is what it's said to be.
func TestUploadFile(t *testing.T) {
	c, theirs, _ := real(t)
	for _, size := range []int{12, 3<<20 + 1} {
		body := random(t, size)
		name := filepath.Join(t.TempDir(), "f")
		if err := os.WriteFile(name, body, 0o644); err != nil {
			t.Fatal(err)
		}
		d := reapi.DigestOf(body)
		if err := c.UploadFile(ctx(t), name, d); err != nil {
			t.Fatalf("%d bytes: %v", size, err)
		}
		if got, err := theirs.Read(d); err != nil || !bytes.Equal(got, body) {
			t.Errorf("%d bytes on the server: %v", size, err)
		}
		// The server has it now, so the file isn't read again.
		if err := c.UploadFile(ctx(t), filepath.Join(t.TempDir(), "gone"), d); err != nil {
			t.Errorf("a file the server has: %v", err)
		}
		// One that isn't what its digest says is refused.
		wrong := reapi.DigestOf(append([]byte("x"), body[1:]...))
		if err := c.UploadFile(ctx(t), name, wrong); rpc.Code(err) != rpc.InvalidArgument {
			t.Errorf("%d bytes under another digest: %v", size, err)
		}
		if theirs.Has(wrong) {
			t.Errorf("the server kept %d bytes under the wrong digest", size)
		}
	}
	if err := c.UploadFile(ctx(t), filepath.Join(t.TempDir(), "gone"), reapi.DigestOf([]byte("gone"))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a file that isn't there: %v", err)
	}
}

// The instance in the target's path is the one every call names: each
// has its own action cache, over the one blob store.
func TestInstances(t *testing.T) {
	c, theirs, target := real(t)
	a := dial(t, target+"/team/a/")
	b := c.Instance("/team/b")
	mine := store(t)
	out := put(t, mine, []byte("made"))
	big := put(t, mine, random(t, 2<<20))
	if err := a.Upload(ctx(t), mine, []reapi.Digest{out, big}); err != nil {
		t.Fatal(err)
	}
	if !theirs.Has(out) || !theirs.Has(big) {
		t.Fatal("an instance's upload isn't in the store")
	}
	// Another instance reads the same blobs.
	other := store(t)
	if err := b.Download(ctx(t), other, []reapi.Digest{out, big}); err != nil || !other.Has(big) {
		t.Errorf("a download through another instance: %v", err)
	}
	action := reapi.DigestOf([]byte("an action"))
	res := &reapi.ActionResult{OutputFiles: []reapi.OutputFile{{Path: "o", Digest: out}}, ExitCode: 0}
	for _, cl := range []*remote.Client{c, a, b} {
		if got, err := cl.ActionResult(ctx(t), action); got != nil || err != nil {
			t.Fatalf("before any result: %+v, %v", got, err)
		}
	}
	if err := a.PutActionResult(ctx(t), action, res); err != nil {
		t.Fatal(err)
	}
	got, err := a.ActionResult(ctx(t), action)
	if err != nil || got == nil || len(got.OutputFiles) != 1 || got.OutputFiles[0].Digest != out {
		t.Errorf("the instance's result = %+v, %v", got, err)
	}
	for _, cl := range []*remote.Client{c, b} {
		if got, err := cl.ActionResult(ctx(t), action); got != nil || err != nil {
			t.Errorf("another instance's result = %+v, %v", got, err)
		}
	}
	// A result naming a blob the server lacks isn't one it hands out.
	lost := &reapi.ActionResult{OutputFiles: []reapi.OutputFile{{Path: "o", Digest: reapi.DigestOf([]byte("lost"))}}}
	if err := b.PutActionResult(ctx(t), action, lost); err != nil {
		t.Fatal(err)
	}
	if got, err := b.ActionResult(ctx(t), action); got != nil || err != nil {
		t.Errorf("a result with a lost output = %+v, %v", got, err)
	}
	// A name the API keeps for itself is refused, whatever the call.
	bad := c.Instance("a/blobs/b")
	if _, err := bad.ActionResult(ctx(t), action); rpc.Code(err) != rpc.InvalidArgument {
		t.Errorf("an instance named a/blobs/b: %v", err)
	}
	if _, err := bad.Missing(ctx(t), []reapi.Digest{out}); rpc.Code(err) != rpc.InvalidArgument {
		t.Errorf("Missing in an instance named a/blobs/b: %v", err)
	}
	caps, err := a.Capabilities(ctx(t))
	if err != nil || !caps.UpdateActions || caps.MaxBatch <= 0 {
		t.Errorf("Capabilities = %+v, %v", caps, err)
	}
}

func TestDial(t *testing.T) {
	for _, target := range []string{"://nowhere", "http://host:1", "host:1", ""} {
		if c, err := remote.Dial(target, rpc.Options{}); err == nil {
			c.Close()
			t.Errorf("Dial(%q) worked", target)
		}
	}
	// Nothing connects until the first call, which says what's wrong.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("can't listen: %v", err)
	}
	target := "grpc://" + l.Addr().String()
	l.Close()
	c := dial(t, target)
	if _, err := c.Capabilities(ctx(t)); rpc.Code(err) != rpc.Unavailable {
		t.Errorf("a call to nobody: %v", err)
	}
	defer remote.SetRetryWait(remote.SetRetryWait(time.Millisecond))
	if _, _, err := c.Execute(ctx(t), reapi.DigestOf([]byte("a"))); rpc.Code(err) != rpc.Unavailable {
		t.Errorf("Execute with nobody there: %v", err)
	}
}
