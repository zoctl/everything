package server_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zoctl/everything/internal/auth"
	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/gc"
	"github.com/zoctl/everything/internal/reapi"
	"github.com/zoctl/everything/internal/remote"
	"github.com/zoctl/everything/internal/rpc"
	"github.com/zoctl/everything/internal/sandbox"
	"github.com/zoctl/everything/internal/server"
	"github.com/zoctl/everything/internal/worker"
)

type rig struct {
	t      *testing.T
	url    string
	server *cas.Store // the server's
	local  *cas.Store // the client's
	client *remote.Client
	logs   *logger
	// workers hears what the rig's workers log.
	workers *logger
	// warn hears a build's warnings, which fail the test without it.
	warn func(format string, args ...any)
}

type logger struct {
	mu    sync.Mutex
	lines []string
}

func (l *logger) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, format)
}

// has reports whether the log heard a line of this format.
func (l *logger) has(format string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, f := range l.lines {
		if f == format {
			return true
		}
	}
	return false
}

func store(t *testing.T) *cas.Store {
	t.Helper()
	s, err := cas.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func start(t *testing.T, opts server.Options, token string) *rig {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("can't listen: %v", err)
	}
	r := &rig{t: t, server: store(t), local: store(t), logs: &logger{}, workers: &logger{}}
	opts.Log = r.logs.logf
	if token != "" {
		policy := auth.Policy{}
		if opts.Auth != nil {
			policy = *opts.Auth
		}
		policy.Token = token
		opts.Auth = &policy
	}
	s := server.New(r.server, opts)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); s.Run(ctx) }()
	go func() {
		defer wg.Done()
		if err := s.RPC().Serve(ctx, l, "", ""); err != nil {
			t.Errorf("Serve: %v", err)
		}
	}()
	t.Cleanup(func() { cancel(); wg.Wait() })
	r.url = "grpc://" + l.Addr().String()
	r.client = r.dial(token)
	return r
}

func (r *rig) dial(token string) *remote.Client {
	r.t.Helper()
	c, err := remote.Dial(r.url, rpc.Options{Token: token})
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(c.Close)
	return c
}

// worker starts a worker with n slots, without the sandbox unless boxed.
func (r *rig) worker(n int, boxed bool, platform map[string]string) context.CancelFunc {
	r.t.Helper()
	dir := r.t.TempDir()
	w, err := worker.New(r.dial(""), worker.Options{Name: "w", Dir: dir, Jobs: n, NoSandbox: !boxed, Platform: platform, Log: r.workers.logf})
	if err != nil {
		r.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	stop := func() { cancel(); <-done }
	// Unpacked toolchains are read-only.
	r.t.Cleanup(func() { stop(); gc.RemoveAll(dir) })
	return stop
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return c
}

func put(t *testing.T, s *cas.Store, b []byte) reapi.Digest {
	t.Helper()
	d, err := s.Put(b)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func random(t *testing.T, n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBlobs(t *testing.T) {
	r := start(t, server.Options{}, "")
	c := ctx(t)
	caps, err := r.client.Capabilities(c)
	if err != nil || !caps.Exec || !caps.UpdateActions || caps.MaxBatch <= 0 {
		t.Fatalf("Capabilities = %+v, %v", caps, err)
	}
	small := put(t, r.local, []byte("small"))
	big := put(t, r.local, random(t, 5<<20+7)) // through ByteStream, in pieces
	mid := put(t, r.local, random(t, 1500<<10))
	empty := reapi.DigestOf(nil)
	all := []reapi.Digest{small, big, mid, empty, small}
	missing, err := r.client.Missing(c, []reapi.Digest{small, big, empty})
	if err != nil || len(missing) != 2 {
		t.Fatalf("Missing = %v, %v, want the two that aren't empty", missing, err)
	}
	if err := r.client.Upload(c, r.local, all); err != nil {
		t.Fatal(err)
	}
	for _, d := range all {
		if d.Size > 0 && !r.server.Has(d) {
			t.Errorf("the server lacks %s", d)
		}
	}
	if missing, err := r.client.Missing(c, all); err != nil || len(missing) != 0 {
		t.Errorf("Missing after the upload = %v, %v", missing, err)
	}
	// Again: nothing to send, and a ByteStream write of what's there
	// ends early.
	if err := r.client.Upload(c, r.local, all); err != nil {
		t.Error(err)
	}
	p, _ := filepath.Abs(filepath.Join(r.local.Dir(), "cas", big.Hash[:2], big.Hash))
	if err := r.client.UploadFile(c, p, big); err != nil {
		t.Error(err)
	}

	other := store(t)
	if err := r.client.Download(c, other, all); err != nil {
		t.Fatal(err)
	}
	for _, d := range all {
		want, _ := r.local.Read(d)
		got, err := other.Read(d)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("blob %s came back different: %v", d, err)
		}
	}
	gone := reapi.DigestOf([]byte("never uploaded"))
	if err := r.client.Download(c, other, []reapi.Digest{gone}); rpc.Code(err) != rpc.NotFound {
		t.Errorf("downloading a blob that isn't there: %v", err)
	}
	gone = reapi.DigestOf(random(t, 3<<20))
	if err := r.client.Download(c, other, []reapi.Digest{gone}); rpc.Code(err) != rpc.NotFound {
		t.Errorf("reading a big blob that isn't there: %v", err)
	}
}

// call makes one unary call on a raw connection.
func call(t *testing.T, r *rig, method string, req []byte) ([]byte, error) {
	t.Helper()
	return r.client.RPC().Unary(ctx(t), method, req)
}

func TestBadBlobs(t *testing.T) {
	r := start(t, server.Options{}, "")
	lie := reapi.Digest{Hash: reapi.DigestOf([]byte("a")).Hash, Size: 1}
	b, err := call(t, r, reapi.MethodBatchUpdateBlobs, (&reapi.BatchUpdateBlobsRequest{Blobs: []reapi.Blob{
		{Digest: lie, Data: []byte("b")},
		{Digest: reapi.Digest{Hash: "../../../etc/passwd", Size: 1}, Data: []byte("b")},
		{Digest: reapi.DigestOf([]byte("ok")), Data: []byte("ok")},
	}}).Marshal())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := reapi.UnmarshalBatchUpdateResponse(b)
	if err != nil || len(resp) != 3 || resp[0].Status.Code != rpc.InvalidArgument || resp[1].Status.Code != rpc.InvalidArgument || resp[2].Status.Code != rpc.OK {
		t.Errorf("BatchUpdateBlobs = %+v, %v", resp, err)
	}
	if r.server.Has(lie) {
		t.Error("the server kept a blob under another's digest")
	}
	for _, bad := range []reapi.Digest{{Hash: "../../x", Size: 1}, {Hash: strings.Repeat("A", 64), Size: 1}, {Hash: lie.Hash, Size: -1}} {
		if _, err := call(t, r, reapi.MethodFindMissingBlobs, (&reapi.BlobsRequest{Digests: []reapi.Digest{bad}}).MarshalFindMissing()); rpc.Code(err) != rpc.InvalidArgument {
			t.Errorf("FindMissingBlobs(%v): %v", bad, err)
		}
	}
	if _, err := call(t, r, reapi.MethodFindMissingBlobs, (&reapi.BlobsRequest{Digests: []reapi.Digest{lie}, Func: 2}).MarshalFindMissing()); rpc.Code(err) != rpc.InvalidArgument {
		t.Errorf("FindMissingBlobs with SHA-1: %v", err)
	}

	// ByteStream: data that isn't the digest, too much of it, a gap,
	// and names that aren't blobs.
	write := func(name string, pieces ...reapi.WriteRequest) error {
		st := r.client.RPC().Stream(ctx(t), reapi.MethodWrite)
		defer st.Close()
		for i := range pieces {
			if i == 0 {
				pieces[i].Resource = name
			}
			if st.Send(pieces[i].Marshal()) != nil {
				break
			}
		}
		st.CloseSend()
		_, err := st.Recv()
		return err
	}
	data := []byte("some data")
	d := reapi.DigestOf(data)
	name := "uploads/u1/blobs/" + d.Hash + "/9"
	for what, err := range map[string]error{
		"wrong data":     write(name, reapi.WriteRequest{Data: []byte("same size"), Finish: true}),
		"too much":       write(name, reapi.WriteRequest{Data: append(data, 'x'), Finish: true}),
		"a gap":          write(name, reapi.WriteRequest{Data: data[:2]}, reapi.WriteRequest{Offset: 5, Data: data[5:], Finish: true}),
		"cut short":      write(name, reapi.WriteRequest{Data: data[:2]}),
		"no blob":        write("uploads/u1/nope/"+d.Hash+"/9", reapi.WriteRequest{Data: data, Finish: true}),
		"a path":         write("uploads/u1/blobs/..%2f..%2fx/9", reapi.WriteRequest{Data: data, Finish: true}),
		"compressed":     write("uploads/u1/compressed-blobs/zstd/"+d.Hash+"/9", reapi.WriteRequest{Data: data, Finish: true}),
		"a read's name":  write("blobs/"+d.Hash+"/9", reapi.WriteRequest{Data: data, Finish: true}),
		"a short digest": write("uploads/u1/blobs/abc/9", reapi.WriteRequest{Data: data, Finish: true}),
	} {
		if code := rpc.Code(err); code != rpc.InvalidArgument && code != rpc.Unimplemented {
			t.Errorf("a write with %s: %v", what, err)
		}
	}
	if r.server.Has(d) {
		t.Error("a refused write left its blob")
	}
	// In two pieces, with an instance name and metadata after the size.
	if err := write("main/uploads/u1/blobs/"+d.Hash+"/9/meta/x", reapi.WriteRequest{Data: data[:4]}, reapi.WriteRequest{Offset: 4, Data: data[4:], Finish: true}); err != nil {
		t.Errorf("a good write: %v", err)
	}
	if !r.server.Has(d) {
		t.Error("a good write left nothing")
	}
	b, err = call(t, r, reapi.MethodQueryWriteStatus, reapi.MarshalName(name))
	if n, done, _ := reapi.UnmarshalWritten(b); err != nil || n != 9 || !done {
		t.Errorf("QueryWriteStatus = %d, %v, %v", n, done, err)
	}

	read := func(req reapi.ReadRequest) ([]byte, error) {
		st := r.client.RPC().Stream(ctx(t), reapi.MethodRead)
		defer st.Close()
		st.Send(req.Marshal())
		st.CloseSend()
		var out []byte
		for {
			b, err := st.Recv()
			if err == io.EOF {
				return out, nil
			}
			if err != nil {
				return out, err
			}
			piece, _ := reapi.UnmarshalReadResponse(b)
			out = append(out, piece...)
		}
	}
	if got, err := read(reapi.ReadRequest{Resource: "main/blobs/" + d.Hash + "/9", Offset: 5, Limit: 3}); err != nil || string(got) != "dat" {
		t.Errorf("a read of a part = %q, %v", got, err)
	}
	if got, err := read(reapi.ReadRequest{Resource: "blobs/" + d.Hash + "/9", Offset: 9}); err != nil || len(got) != 0 {
		t.Errorf("a read from the end = %q, %v", got, err)
	}
	if _, err := read(reapi.ReadRequest{Resource: "blobs/" + d.Hash + "/9", Offset: 10}); rpc.Code(err) != rpc.OutOfRange {
		t.Errorf("a read past the end: %v", err)
	}
	if _, err := read(reapi.ReadRequest{Resource: "blobs/" + d.Hash + "/8"}); rpc.Code(err) != rpc.NotFound {
		t.Errorf("a read with the wrong size: %v", err)
	}
}

func TestToken(t *testing.T) {
	r := start(t, server.Options{}, "s3cret")
	if _, err := r.client.Capabilities(ctx(t)); err != nil {
		t.Errorf("with the token: %v", err)
	}
	for _, token := range []string{"", "other"} {
		if _, err := r.dial(token).Capabilities(ctx(t)); rpc.Code(err) != rpc.Unauthenticated {
			t.Errorf("with token %q: %v", token, err)
		}
	}
}

func TestActionCache(t *testing.T) {
	r := start(t, server.Options{}, "")
	c := ctx(t)
	key := reapi.DigestOf([]byte("an action"))
	if res, err := r.client.ActionResult(c, key); res != nil || err != nil {
		t.Fatalf("an unknown action = %+v, %v", res, err)
	}
	out := put(t, r.local, []byte("made"))
	inTree := put(t, r.local, []byte("in a tree"))
	tree := put(t, r.local, (&reapi.Tree{Root: &reapi.Directory{Files: []reapi.FileNode{{Name: "f", Digest: inTree}}}}).Marshal())
	res := &reapi.ActionResult{
		OutputFiles:       []reapi.OutputFile{{Path: "o", Digest: out, Executable: true}, {Path: "e", Digest: reapi.DigestOf(nil)}},
		OutputDirectories: []reapi.OutputDirectory{{Path: "d", Tree: tree}},
	}
	if err := r.client.PutActionResult(c, key, res); err != nil {
		t.Fatal(err)
	}
	// Its outputs aren't uploaded: the result isn't there for anyone.
	if got, err := r.client.ActionResult(c, key); got != nil || err != nil {
		t.Errorf("a result without its outputs = %+v, %v", got, err)
	}
	if err := r.client.Upload(c, r.local, []reapi.Digest{out, tree}); err != nil {
		t.Fatal(err)
	}
	if got, err := r.client.ActionResult(c, key); got != nil || err != nil {
		t.Errorf("a result without a file of its tree = %+v, %v", got, err)
	}
	if err := r.client.Upload(c, r.local, []reapi.Digest{inTree}); err != nil {
		t.Fatal(err)
	}
	got, err := r.client.ActionResult(c, key)
	if err != nil || got == nil || len(got.OutputFiles) != 2 || got.OutputFiles[0] != res.OutputFiles[0] || len(got.OutputDirectories) != 1 {
		t.Errorf("the result = %+v, %v", got, err)
	}
	// A tree with one directory under two names, forty levels of it,
	// is 2^40 files to walk and 41 directories to check.
	dir := &reapi.Directory{Files: []reapi.FileNode{{Name: "f", Digest: inTree}}}
	wide := &reapi.Tree{}
	for i := 0; i < 40; i++ {
		wide.Children = append(wide.Children, dir)
		d := reapi.DigestOf(dir.Marshal())
		dir = &reapi.Directory{Directories: []reapi.DirectoryNode{{Name: "a", Digest: d}, {Name: "b", Digest: d}}}
	}
	wide.Root = dir
	tree = put(t, r.local, wide.Marshal())
	if err := r.client.Upload(c, r.local, []reapi.Digest{tree}); err != nil {
		t.Fatal(err)
	}
	key = reapi.DigestOf([]byte("a wide action"))
	res = &reapi.ActionResult{OutputDirectories: []reapi.OutputDirectory{{Path: "d", Tree: tree}}}
	if err := r.client.PutActionResult(c, key, res); err != nil {
		t.Fatal(err)
	}
	if got, err := r.client.ActionResult(c, key); got == nil || err != nil {
		t.Errorf("a wide tree's result = %+v, %v", got, err)
	}
}

func TestGetTree(t *testing.T) {
	r := start(t, server.Options{}, "")
	f := reapi.FileNode{Name: "f", Digest: put(t, r.server, []byte("x"))}
	leaf := &reapi.Directory{Files: []reapi.FileNode{f}}
	leafD := put(t, r.server, leaf.Marshal())
	mid := &reapi.Directory{Directories: []reapi.DirectoryNode{{Name: "leaf", Digest: leafD}, {Name: "same", Digest: leafD}}}
	midD := put(t, r.server, mid.Marshal())
	root := &reapi.Directory{Files: []reapi.FileNode{f}, Directories: []reapi.DirectoryNode{
		{Name: "gone", Digest: reapi.DigestOf([]byte("not stored"))}, {Name: "mid", Digest: midD}}}
	rootD := put(t, r.server, root.Marshal())
	get := func(size int32, token string) ([][]byte, string, error) {
		st := r.client.RPC().Stream(ctx(t), reapi.MethodGetTree)
		defer st.Close()
		st.Send((&reapi.GetTreeRequest{Root: rootD, PageSize: size, PageToken: token}).Marshal())
		st.CloseSend()
		var dirs [][]byte
		next := ""
		for {
			b, err := st.Recv()
			if err == io.EOF {
				return dirs, next, nil
			}
			if err != nil {
				return nil, "", err
			}
			page, err := reapi.UnmarshalGetTreeResponse(b)
			if err != nil {
				return nil, "", err
			}
			dirs = append(dirs, page.Directories...)
			next = page.NextPageToken
		}
	}
	want := [][]byte{root.Marshal(), mid.Marshal(), leaf.Marshal()}
	dirs, next, err := get(0, "")
	if err != nil || next != "" || len(dirs) != 3 {
		t.Fatalf("GetTree = %d directories, next %q, %v", len(dirs), next, err)
	}
	for i := range want {
		if !bytes.Equal(dirs[i], want[i]) {
			t.Errorf("directory %d is another", i)
		}
	}
	var paged [][]byte
	token := ""
	for i := 0; i < 5; i++ {
		dirs, next, err := get(2, token)
		if err != nil {
			t.Fatal(err)
		}
		paged = append(paged, dirs...)
		if token = next; token == "" {
			break
		}
	}
	if len(paged) != 3 || !bytes.Equal(paged[2], want[2]) {
		t.Errorf("GetTree in pages of 2 = %d directories", len(paged))
	}
}

// action stores an action running script over files and returns its
// digest, with every blob it needs uploaded.
func (r *rig) action(script string, files map[string]string, outs []string, platform reapi.Platform, timeout time.Duration) reapi.Digest {
	r.t.Helper()
	root := &reapi.Directory{}
	blobs := []reapi.Digest{}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sortStrings(names)
	for _, n := range names {
		d := put(r.t, r.local, []byte(files[n]))
		root.Files = append(root.Files, reapi.FileNode{Name: n, Digest: d})
		blobs = append(blobs, d)
	}
	cmd := &reapi.Command{
		Arguments:   []string{"/bin/sh", "-c", script},
		Env:         []reapi.EnvVar{{Name: "PATH", Value: "/usr/bin:/bin"}},
		Platform:    platform,
		OutputPaths: outs,
	}
	cd := put(r.t, r.local, cmd.Marshal())
	rd := put(r.t, r.local, root.Marshal())
	ad := put(r.t, r.local, (&reapi.Action{CommandDigest: cd, InputRootDigest: rd, Timeout: timeout}).Marshal())
	if err := r.client.Upload(ctx(r.t), r.local, append(blobs, cd, rd, ad)); err != nil {
		r.t.Fatal(err)
	}
	return ad
}

func sortStrings(s []string) {
	for i := range s {
		for j := i + 1; j < len(s); j++ {
			if s[j] < s[i] {
				s[i], s[j] = s[j], s[i]
			}
		}
	}
}

func TestExecute(t *testing.T) {
	for _, boxed := range []bool{false, true} {
		name := "unsandboxed"
		if boxed {
			name = "sandboxed"
		}
		t.Run(name, func(t *testing.T) {
			if boxed {
				if err := sandbox.Check(t.TempDir()); err != nil {
					if os.Getenv("EVERYTHING_REQUIRE_SANDBOX") != "" {
						t.Fatalf("no sandbox: %v", err)
					}
					t.Skipf("no sandbox here: %v", err)
				}
			}
			r := start(t, server.Options{}, "")
			r.worker(2, boxed, nil)
			c := ctx(t)
			ad := r.action(`tr a-z A-Z < in.txt > out.txt && mkdir -p d/sub && echo deep > d/sub/f && : > empty && echo said`,
				map[string]string{"in.txt": "hello\n", "blank": ""}, []string{"d", "empty", "out.txt", "never"}, nil, 0)
			res, msg, err := r.client.Execute(c, ad)
			if err != nil {
				t.Fatalf("Execute: %v (%s)", err, msg)
			}
			if res.ExitCode != 0 || len(res.OutputFiles) != 2 || len(res.OutputDirectories) != 1 {
				t.Fatalf("result = %+v", res)
			}
			blobs := []reapi.Digest{res.StdoutDigest, res.OutputDirectories[0].Tree}
			for _, f := range res.OutputFiles {
				blobs = append(blobs, f.Digest)
			}
			if err := r.client.Download(c, r.local, blobs); err != nil {
				t.Fatal(err)
			}
			for _, f := range res.OutputFiles {
				got, _ := r.local.Read(f.Digest)
				if want := map[string]string{"out.txt": "HELLO\n", "empty": ""}[f.Path]; string(got) != want {
					t.Errorf("%s = %q, want %q", f.Path, got, want)
				}
			}
			if out, _ := r.local.Read(res.StdoutDigest); string(out) != "said\n" {
				t.Errorf("stdout = %q", out)
			}
			// A sandboxed worker's result is cached, another's isn't.
			cached, err := r.client.ActionResult(c, ad)
			if err != nil || (cached != nil) != boxed {
				t.Errorf("the cache has %+v, %v for a worker with sandbox=%v", cached, err, boxed)
			}

			// A command that fails is a result, with what it said.
			ad = r.action(`echo broke >&2; exit 3`, nil, []string{"o"}, nil, 0)
			res, _, err = r.client.Execute(c, ad)
			if err != nil || res.ExitCode != 3 {
				t.Fatalf("a failing command = %+v, %v", res, err)
			}
			if err := r.client.Download(c, r.local, []reapi.Digest{res.StderrDigest}); err != nil {
				t.Fatal(err)
			}
			if out, _ := r.local.Read(res.StderrDigest); string(out) != "broke\n" {
				t.Errorf("stderr = %q", out)
			}
			if cached, _ := r.client.ActionResult(c, ad); cached != nil {
				t.Error("a failed action is cached")
			}

			// One that runs too long.
			ad = r.action(`echo started; sleep 30`, nil, []string{"o"}, nil, 300*time.Millisecond)
			_, msg, err = r.client.Execute(c, ad)
			if rpc.Code(err) != rpc.DeadlineExceeded || !strings.Contains(msg, "started") {
				t.Errorf("a slow command: %v (%q)", err, msg)
			}
		})
	}
}

func TestExecuteErrors(t *testing.T) {
	r := start(t, server.Options{NoWorkerWait: 200 * time.Millisecond}, "")
	c := ctx(t)
	if _, _, err := r.client.Execute(c, reapi.DigestOf([]byte("no such action"))); rpc.Code(err) != rpc.FailedPrecondition {
		t.Errorf("an action that isn't uploaded: %v", err)
	}
	notAction := put(t, r.local, []byte{0xff, 0xff})
	r.client.Upload(c, r.local, []reapi.Digest{notAction})
	if _, _, err := r.client.Execute(c, notAction); rpc.Code(err) != rpc.InvalidArgument {
		t.Errorf("a blob that isn't an action: %v", err)
	}
	// No worker at all, then none with the platform asked for.
	ad := r.action("true", nil, nil, nil, 0)
	if _, _, err := r.client.Execute(c, ad); rpc.Code(err) != rpc.FailedPrecondition || !strings.Contains(err.Error(), "no worker") {
		t.Errorf("without a worker: %v", err)
	}
	r.worker(1, false, map[string]string{"pool": "small"})
	ad = r.action("true", nil, nil, reapi.Platform{{Name: "pool", Value: "big"}}, 0)
	if _, _, err := r.client.Execute(c, ad); rpc.Code(err) != rpc.FailedPrecondition || !strings.Contains(err.Error(), "pool=big") {
		t.Errorf("without a worker of the platform: %v", err)
	}
	ad = r.action("true", nil, nil, reapi.Platform{{Name: "pool", Value: "small"}, {Name: "network", Value: "true"}}, 0)
	if res, _, err := r.client.Execute(c, ad); err != nil || res.ExitCode != 0 {
		t.Errorf("with a worker of the platform: %+v, %v", res, err)
	}
	// A toolchain whose archive nobody uploaded.
	key := "sha256:" + strings.Repeat("ab", 32) + " strip: path:bin caches:"
	ad = r.action("true", nil, nil, reapi.Platform{{Name: "toolchain:x", Value: key}, {Name: "toolchains", Value: "x"}}, 0)
	if _, _, err := r.client.Execute(c, ad); rpc.Code(err) != rpc.FailedPrecondition || !strings.Contains(err.Error(), "archive") {
		t.Errorf("a toolchain without its archive: %v", err)
	}
	// An input the client never sent.
	cmd := put(t, r.local, (&reapi.Command{Arguments: []string{"/bin/sh", "-c", "true"}}).Marshal())
	root := put(t, r.local, (&reapi.Directory{Files: []reapi.FileNode{{Name: "f", Digest: reapi.DigestOf([]byte("kept back"))}}}).Marshal())
	ad = put(t, r.local, (&reapi.Action{CommandDigest: cmd, InputRootDigest: root}).Marshal())
	r.client.Upload(c, r.local, []reapi.Digest{cmd, root, ad})
	if _, _, err := r.client.Execute(c, ad); rpc.Code(err) != rpc.FailedPrecondition || !strings.Contains(err.Error(), "fetching the inputs") {
		t.Errorf("an input that isn't uploaded: %v", err)
	}
	// Input roots with symlinks no worker makes: to an absolute path,
	// which the capabilities rule out, and to outside the root.
	for target, want := range map[string]string{"/etc/passwd": "relative", "../../x": "outside", "": "nothing"} {
		root = put(t, r.local, (&reapi.Directory{Symlinks: []reapi.SymlinkNode{{Name: "l", Target: target}}}).Marshal())
		ad = put(t, r.local, (&reapi.Action{CommandDigest: cmd, InputRootDigest: root}).Marshal())
		r.client.Upload(c, r.local, []reapi.Digest{root, ad})
		if _, _, err := r.client.Execute(c, ad); rpc.Code(err) != rpc.InvalidArgument || !strings.Contains(err.Error(), want) {
			t.Errorf("an input root with a symlink to %q: %v", target, err)
		}
	}
}

// fakeWorker takes one job on a raw stream and returns it with the
// stream, which the caller ends.
func fakeWorker(t *testing.T, r *rig) (*rpc.ClientStream, *reapi.Job) {
	t.Helper()
	st := r.client.RPC().Stream(ctx(t), reapi.MethodWork)
	hello := &reapi.Hello{Name: "fake"}
	if err := st.Send(hello.Marshal()); err != nil {
		t.Fatal(err)
	}
	b, err := st.Recv()
	if err != nil {
		t.Fatal(err)
	}
	job, err := reapi.UnmarshalJob(b)
	if err != nil {
		t.Fatal(err)
	}
	return st, job
}

func TestWorkerLost(t *testing.T) {
	r := start(t, server.Options{}, "")
	c := ctx(t)
	ad := r.action("echo again > o", nil, []string{"o"}, nil, 0)
	type answer struct {
		res *reapi.ActionResult
		err error
	}
	// Two clients ask for the same action: it runs once.
	answers := make(chan answer, 2)
	for i := 0; i < 2; i++ {
		go func() {
			res, _, err := r.client.Execute(c, ad)
			answers <- answer{res, err}
		}()
	}
	st, job := fakeWorker(t, r)
	if job.Action != ad {
		t.Fatalf("the job is for %s", job.Action)
	}
	st.Close() // gone with the job
	r.worker(1, false, nil)
	for i := 0; i < 2; i++ {
		a := <-answers
		if a.err != nil || len(a.res.OutputFiles) != 1 {
			t.Fatalf("after losing a worker: %+v, %v", a.res, a.err)
		}
	}
}

func TestWaitExecution(t *testing.T) {
	r := start(t, server.Options{}, "")
	ad := r.action("true", nil, nil, nil, 0)
	st := r.client.RPC().Stream(ctx(t), reapi.MethodExecute)
	st.Send((&reapi.ActionRequest{Action: ad}).MarshalExecute())
	st.CloseSend()
	b, err := st.Recv()
	if err != nil {
		t.Fatal(err)
	}
	op, err := reapi.UnmarshalOperation(b)
	if err != nil || op.Done || op.Stage != reapi.StageQueued || op.Action != ad || !strings.HasPrefix(op.Name, "operations/") {
		t.Fatalf("the first operation = %+v, %v", op, err)
	}
	st.Close() // the client's call breaks
	wst, job := fakeWorker(t, r)
	defer wst.Close()
	wait := r.client.RPC().Stream(ctx(t), reapi.MethodWaitExecution)
	defer wait.Close()
	wait.Send(reapi.MarshalName(op.Name))
	wait.CloseSend()
	b, err = wait.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := reapi.UnmarshalOperation(b); got.Name != op.Name || got.Stage != reapi.StageExecuting || got.Done {
		t.Fatalf("while it runs = %+v", got)
	}
	// The worker's answer names an output it never uploaded.
	res := &reapi.ActionResult{OutputFiles: []reapi.OutputFile{{Path: "o", Digest: reapi.DigestOf([]byte("kept"))}}}
	wst.Send((&reapi.Done{ID: job.ID, Result: res.Marshal()}).Marshal())
	b, err = wait.Recv()
	if err != nil {
		t.Fatal(err)
	}
	got, _ := reapi.UnmarshalOperation(b)
	if !got.Done || got.Response == nil || got.Response.Status.Code != rpc.Internal {
		t.Fatalf("with outputs missing = %+v %+v", got, got.Response)
	}
	if _, err := wait.Recv(); err != io.EOF {
		t.Errorf("after the last operation: %v", err)
	}
	unknown := r.client.RPC().Stream(ctx(t), reapi.MethodWaitExecution)
	defer unknown.Close()
	unknown.Send(reapi.MarshalName("operations/nope"))
	unknown.CloseSend()
	if _, err := unknown.Recv(); rpc.Code(err) != rpc.NotFound {
		t.Errorf("waiting on an unknown operation: %v", err)
	}
}
