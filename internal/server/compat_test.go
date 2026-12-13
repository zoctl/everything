package server_test

import (
	"bytes"
	"crypto/sha512"
	"encoding/hex"
	"io"
	"strings"
	"testing"

	"github.com/zoctl/everything/internal/reapi"
	"github.com/zoctl/everything/internal/remote"
	"github.com/zoctl/everything/internal/rpc"
	"github.com/zoctl/everything/internal/server"
	"github.com/zoctl/everything/internal/zstd"
)

// These are what other clients ask of a cache and this one doesn't:
// digests that aren't SHA-256, instance names, compressed blobs.

func sha384(b []byte) reapi.Digest {
	s := sha512.Sum384(b)
	return reapi.Digest{Hash: hex.EncodeToString(s[:]), Size: int64(len(b))}
}

func sha512sum(b []byte) reapi.Digest {
	s := sha512.Sum512(b)
	return reapi.Digest{Hash: hex.EncodeToString(s[:]), Size: int64(len(b))}
}

// writeBlob makes a ByteStream write, and returns the size the server
// says it has.
func writeBlob(t *testing.T, r *rig, name string, pieces ...reapi.WriteRequest) (int64, error) {
	t.Helper()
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
	b, err := st.Recv()
	if err != nil {
		return 0, err
	}
	n, _, err := reapi.UnmarshalWritten(b)
	return n, err
}

func readBlob(t *testing.T, r *rig, req reapi.ReadRequest) ([]byte, error) {
	t.Helper()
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

func missing(t *testing.T, r *rig, req *reapi.BlobsRequest) ([]reapi.Digest, error) {
	t.Helper()
	b, err := call(t, r, reapi.MethodFindMissingBlobs, req.MarshalFindMissing())
	if err != nil {
		return nil, err
	}
	return reapi.UnmarshalMissing(b)
}

func update(t *testing.T, r *rig, req *reapi.BatchUpdateBlobsRequest) []reapi.Blob {
	t.Helper()
	b, err := call(t, r, reapi.MethodBatchUpdateBlobs, req.Marshal())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := reapi.UnmarshalBatchUpdateResponse(b)
	if err != nil || len(resp) != len(req.Blobs) {
		t.Fatalf("BatchUpdateBlobs = %+v, %v", resp, err)
	}
	return resp
}

func batchRead(t *testing.T, r *rig, req *reapi.BlobsRequest) []reapi.Blob {
	t.Helper()
	b, err := call(t, r, reapi.MethodBatchReadBlobs, req.MarshalBatchRead())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := reapi.UnmarshalBatchReadResponse(b)
	if err != nil || len(resp) != len(req.Digests) {
		t.Fatalf("BatchReadBlobs = %+v, %v", resp, err)
	}
	return resp
}

func TestDigestFunctions(t *testing.T) {
	r := start(t, server.Options{}, "")
	caps, err := r.client.Capabilities(ctx(t))
	if err != nil || !bytes.Equal(caps.Functions, []byte{reapi.SHA256, reapi.SHA384, reapi.SHA512}) || !caps.Zstd {
		t.Errorf("capabilities = %+v, %v", caps, err)
	}

	one, two := []byte("by SHA-512"), []byte("by SHA-384")
	d1, d2 := sha512sum(one), sha384(two)
	if got, err := missing(t, r, &reapi.BlobsRequest{Digests: []reapi.Digest{d1, d2, sha512sum(nil), sha384(nil)}}); err != nil || len(got) != 2 {
		t.Errorf("missing before = %v, %v", got, err)
	}
	// Said or told by the length of the hash, and never one for another.
	resp := update(t, r, &reapi.BatchUpdateBlobsRequest{Func: reapi.SHA512, Blobs: []reapi.Blob{
		{Digest: d1, Data: one},
		{Digest: sha512sum([]byte("a lie")), Data: []byte("b lie")},
		{Digest: d2, Data: two},
	}})
	if resp[0].Status.Code != rpc.OK || resp[1].Status.Code != rpc.InvalidArgument || resp[2].Status.Code != rpc.InvalidArgument {
		t.Errorf("an update by SHA-512 = %+v", resp)
	}
	if got, err := missing(t, r, &reapi.BlobsRequest{Digests: []reapi.Digest{d1}, Func: reapi.SHA512}); err != nil || len(got) != 0 {
		t.Errorf("missing after = %v, %v", got, err)
	}
	for _, f := range []int32{reapi.SHA256, reapi.SHA384, 2, 3, 9} {
		if _, err := missing(t, r, &reapi.BlobsRequest{Digests: []reapi.Digest{d1}, Func: f}); rpc.Code(err) != rpc.InvalidArgument {
			t.Errorf("a SHA-512 digest as function %d: %v", f, err)
		}
	}
	if got := batchRead(t, r, &reapi.BlobsRequest{Digests: []reapi.Digest{d1}}); string(got[0].Data) != string(one) {
		t.Errorf("read back = %+v", got)
	}
	// A blob is its bytes under one function: the same bytes under
	// another are another upload.
	if got, err := missing(t, r, &reapi.BlobsRequest{Digests: []reapi.Digest{reapi.DigestOf(one), sha384(one)}}); err != nil || len(got) != 2 {
		t.Errorf("the same bytes by other functions = %v, %v", got, err)
	}

	name := "uploads/u/blobs/" + d2.Hash + "/10"
	if _, err := writeBlob(t, r, name, reapi.WriteRequest{Data: []byte("not the 10"), Finish: true}); rpc.Code(err) != rpc.InvalidArgument {
		t.Errorf("a SHA-384 write of other data: %v", err)
	}
	if n, err := writeBlob(t, r, name, reapi.WriteRequest{Data: two, Finish: true}); err != nil || n != 10 {
		t.Errorf("a SHA-384 write = %d, %v", n, err)
	}
	if got, err := readBlob(t, r, reapi.ReadRequest{Resource: "blobs/" + d2.Hash + "/10", Offset: 3}); err != nil || string(got) != "SHA-384" {
		t.Errorf("a SHA-384 read = %q, %v", got, err)
	}

	// The action cache takes them, and a result's blobs in any.
	key := sha512sum([]byte("an action"))
	res := &reapi.ActionResult{OutputFiles: []reapi.OutputFile{{Path: "o", Digest: d1}, {Path: "e", Digest: sha512sum(nil)}}}
	req := &reapi.ActionRequest{Action: key, Result: res.Marshal(), Func: reapi.SHA512}
	if _, err := call(t, r, reapi.MethodUpdateActionResult, req.MarshalUpdate()); err != nil {
		t.Fatal(err)
	}
	b, err := call(t, r, reapi.MethodGetActionResult, req.MarshalGet())
	if got, _ := reapi.UnmarshalActionResult(b); err != nil || got == nil || len(got.OutputFiles) != 2 || got.OutputFiles[0].Digest != d1 {
		t.Errorf("a result by SHA-512 = %+v, %v", got, err)
	}
	// Running is SHA-256's.
	st := r.client.RPC().Stream(ctx(t), reapi.MethodExecute)
	defer st.Close()
	st.Send((&reapi.ActionRequest{Action: key, Func: reapi.SHA512}).MarshalExecute())
	st.CloseSend()
	if _, err := st.Recv(); rpc.Code(err) != rpc.InvalidArgument || !strings.Contains(err.Error(), "SHA-256") {
		t.Errorf("Execute by SHA-512: %v", err)
	}
}

func TestInstances(t *testing.T) {
	r := start(t, server.Options{}, "")
	dial := func(instance string) *remote.Client {
		c, err := remote.Dial(r.url+"/"+instance, rpc.Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		return c
	}
	a, b := dial("team/a"), dial("b")
	c := ctx(t)
	out := put(t, r.local, []byte("made in a"))
	key := reapi.DigestOf([]byte("an action"))
	// Blobs are everyone's.
	if err := a.Upload(c, r.local, []reapi.Digest{out}); err != nil {
		t.Fatal(err)
	}
	for name, cl := range map[string]*remote.Client{"another": b, "the unnamed": r.client} {
		if got, err := cl.Missing(c, []reapi.Digest{out}); err != nil || len(got) != 0 {
			t.Errorf("%s instance is missing %v, %v", name, got, err)
		}
	}
	// Results are an instance's own.
	if err := a.PutActionResult(c, key, &reapi.ActionResult{OutputFiles: []reapi.OutputFile{{Path: "o", Digest: out}}}); err != nil {
		t.Fatal(err)
	}
	if got, err := a.ActionResult(c, key); err != nil || got == nil || got.OutputFiles[0].Digest != out {
		t.Errorf("the instance's own result = %+v, %v", got, err)
	}
	for name, cl := range map[string]*remote.Client{"another": b, "the unnamed": r.client, "one named like its start": dial("team")} {
		if got, err := cl.ActionResult(c, key); err != nil || got != nil {
			t.Errorf("%s instance has the result: %+v, %v", name, got, err)
		}
	}

	for _, bad := range []string{"a//b", "/a", "a/blobs", "uploads", "x/compressed-blobs/y", strings.Repeat("n", 300)} {
		if _, err := missing(t, r, &reapi.BlobsRequest{Instance: bad}); rpc.Code(err) != rpc.InvalidArgument {
			t.Errorf("instance %q: %v", bad, err)
		}
		if _, err := call(t, r, reapi.MethodGetCapabilities, reapi.MarshalName(bad)); rpc.Code(err) != rpc.InvalidArgument {
			t.Errorf("the capabilities of instance %q: %v", bad, err)
		}
	}
	if _, err := readBlob(t, r, reapi.ReadRequest{Resource: "a//b/blobs/" + out.Hash + "/9"}); rpc.Code(err) != rpc.InvalidArgument {
		t.Errorf("a read in instance a//b: %v", err)
	}
	if got, err := readBlob(t, r, reapi.ReadRequest{Resource: "team/a/blobs/" + out.Hash + "/9"}); err != nil || string(got) != "made in a" {
		t.Errorf("a read in an instance = %q, %v", got, err)
	}
}

// TestInstanceExecute runs an action in an instance: its result is
// cached there and nowhere else.
func TestInstanceExecute(t *testing.T) {
	needSandbox(t)
	r := start(t, server.Options{}, "")
	r.worker(1, true, nil)
	ad := r.action(`echo ran > out.txt`, nil, []string{"out.txt"}, nil, 0)
	c := ctx(t)
	in, err := remote.Dial(r.url+"/elsewhere", rpc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	res, _, err := in.Execute(c, ad)
	if err != nil || res == nil || res.ExitCode != 0 || len(res.OutputFiles) != 1 {
		t.Fatalf("Execute in an instance = %+v, %v", res, err)
	}
	if got, err := r.client.ActionResult(c, ad); err != nil || got != nil {
		t.Errorf("the unnamed instance has the result: %+v, %v", got, err)
	}
	if got, err := in.ActionResult(c, ad); err != nil || got == nil {
		t.Errorf("the instance's own result = %+v, %v", got, err)
	}
}

func deflated(t *testing.T, data []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w := zstd.NewWriter(&out)
	w.Write(data)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func inflated(t *testing.T, z []byte) []byte {
	t.Helper()
	b, err := io.ReadAll(zstd.NewReader(bytes.NewReader(z)))
	if err != nil {
		t.Fatalf("not a zstd frame: %v", err)
	}
	return b
}

func TestCompressedBlobs(t *testing.T) {
	r := start(t, server.Options{}, "")
	text := bytes.Repeat([]byte("all work and no play makes a dull blob. "), 20000)
	noise := random(t, 300<<10)
	for name, data := range map[string][]byte{"text": text, "noise": noise, "nothing": nil} {
		d := reapi.DigestOf(data)
		z := deflated(t, data)
		res := "uploads/u/compressed-blobs/zstd/" + d.Hash + "/" + strings.TrimPrefix(d.String(), d.Hash+"/")
		// In two pieces: the second starts where the frame's first
		// bytes ended, not the blob's.
		half := len(z) / 2
		n, err := writeBlob(t, r, res, reapi.WriteRequest{Data: z[:half]}, reapi.WriteRequest{Offset: int64(half), Data: z[half:], Finish: true})
		if data == nil {
			// Every store has the blob of nothing.
			if err != nil || n != -1 {
				t.Errorf("%s: a compressed write of what's there = %d, %v", name, n, err)
			}
		} else if err != nil || n != int64(len(z)) {
			t.Errorf("%s: a compressed write of %d bytes = %d, %v", name, len(z), n, err)
		}
		if !r.server.Has(d) && data != nil {
			t.Fatalf("%s: the write left nothing", name)
		}
		if n, err := writeBlob(t, r, res, reapi.WriteRequest{Data: z, Finish: true}); err != nil || n != -1 {
			t.Errorf("%s: a compressed write again = %d, %v", name, n, err)
		}
		read := "main/compressed-blobs/zstd/" + strings.TrimPrefix(res, "uploads/u/compressed-blobs/zstd/")
		got, err := readBlob(t, r, reapi.ReadRequest{Resource: read})
		if err != nil || !bytes.Equal(inflated(t, got), data) {
			t.Errorf("%s: a compressed read: %d bytes of frame, %v", name, len(got), err)
		}
		if name == "text" && len(got) > len(data)/10 {
			t.Errorf("text of %d bytes was read as a frame of %d", len(data), len(got))
		}
		if len(data) > 100 {
			got, err := readBlob(t, r, reapi.ReadRequest{Resource: read, Offset: d.Size - 100})
			if err != nil || !bytes.Equal(inflated(t, got), data[len(data)-100:]) {
				t.Errorf("%s: a compressed read from an offset: %v", name, err)
			}
		}
		if _, err := readBlob(t, r, reapi.ReadRequest{Resource: read, Limit: 5}); rpc.Code(err) != rpc.InvalidArgument && data != nil {
			t.Errorf("%s: a compressed read with a limit: %v", name, err)
		}
	}

	data := []byte("some data that's told apart")
	d := reapi.DigestOf(data)
	res := "uploads/u/compressed-blobs/zstd/" + d.Hash + "/27"
	bomb := deflated(t, make([]byte, 8<<20))
	for what, z := range map[string][]byte{
		"not a frame":   data,
		"half a frame":  deflated(t, data)[:12],
		"another's":     deflated(t, []byte("some data that's another's.")),
		"too much":      deflated(t, append(data, data...)),
		"a lot of zero": bomb,
	} {
		if _, err := writeBlob(t, r, res, reapi.WriteRequest{Data: z, Finish: true}); rpc.Code(err) != rpc.InvalidArgument {
			t.Errorf("a compressed write of %s: %v", what, err)
		}
	}
	if _, err := writeBlob(t, r, "uploads/u/compressed-blobs/brotli/"+d.Hash+"/27", reapi.WriteRequest{Data: data, Finish: true}); rpc.Code(err) != rpc.InvalidArgument {
		t.Errorf("a brotli write: %v", err)
	}
	if r.server.Has(d) {
		t.Error("a refused write left its blob")
	}

	// Batches: a frame up, and frames down for whoever takes them.
	big := reapi.DigestOf(text)
	resp := update(t, r, &reapi.BatchUpdateBlobsRequest{Blobs: []reapi.Blob{
		{Digest: d, Data: deflated(t, data), Compressor: reapi.ZSTD},
		{Digest: reapi.DigestOf([]byte("x")), Data: []byte("x"), Compressor: reapi.ZSTD},
		{Digest: reapi.DigestOf([]byte("y")), Data: []byte("y"), Compressor: 2},
		{Digest: reapi.DigestOf([]byte("z")), Data: bomb, Compressor: reapi.ZSTD},
	}})
	if resp[0].Status.Code != rpc.OK || resp[1].Status.Code != rpc.InvalidArgument || resp[2].Status.Code != rpc.InvalidArgument || resp[3].Status.Code != rpc.InvalidArgument {
		t.Errorf("a compressed update = %+v", resp)
	}
	if !r.server.Has(d) {
		t.Error("a compressed update left nothing")
	}
	got := batchRead(t, r, &reapi.BlobsRequest{Digests: []reapi.Digest{big, d}, Compressors: []byte{reapi.ZSTD}})
	if got[0].Compressor != reapi.ZSTD || !bytes.Equal(inflated(t, got[0].Data), text) || len(got[0].Data) > len(text)/10 {
		t.Errorf("a compressed batch read of text: compressor %d, %d bytes", got[0].Compressor, len(got[0].Data))
	}
	// What a frame wouldn't make smaller comes as it is.
	if got[1].Compressor != 0 || string(got[1].Data) != string(data) {
		t.Errorf("a compressed batch read of a little = %+v", got[1])
	}
	got = batchRead(t, r, &reapi.BlobsRequest{Digests: []reapi.Digest{big}})
	if got[0].Compressor != 0 || !bytes.Equal(got[0].Data, text) {
		t.Errorf("a batch read by a client that takes no zstd: compressor %d, %d bytes", got[0].Compressor, len(got[0].Data))
	}
}

// TestSymlinks runs an action over an input root with symlinks, which
// makes more: they're links on the worker and links in what comes back.
func TestSymlinks(t *testing.T) {
	r := start(t, server.Options{}, "")
	r.worker(1, false, nil)
	c := ctx(t)
	file := put(t, r.local, []byte("the file\n"))
	sub := put(t, r.local, (&reapi.Directory{
		Files:    []reapi.FileNode{{Name: "f", Digest: file}},
		Symlinks: []reapi.SymlinkNode{{Name: "up", Target: "../top"}},
	}).Marshal())
	root := put(t, r.local, (&reapi.Directory{
		Directories: []reapi.DirectoryNode{{Name: "d", Digest: sub}},
		Symlinks:    []reapi.SymlinkNode{{Name: "dir", Target: "d"}, {Name: "gone", Target: "nowhere"}, {Name: "top", Target: "d/f"}},
	}).Marshal())
	script := `test -L top && test -L dir && test -L gone && test -L d/up && test "$(readlink d/up)" = ../top &&
		cat top dir/f d/up > out.txt && ln -s out.txt link && ln -s nothing dangling &&
		mkdir -p tree/in && echo x > tree/in/x && ln -s in/x tree/lx && ln -s in tree/ld`
	cmd := put(t, r.local, (&reapi.Command{
		Arguments:   []string{"/bin/sh", "-c", script},
		Env:         []reapi.EnvVar{{Name: "PATH", Value: "/usr/bin:/bin"}},
		OutputPaths: []string{"dangling", "link", "out.txt", "tree"},
	}).Marshal())
	ad := put(t, r.local, (&reapi.Action{CommandDigest: cmd, InputRootDigest: root}).Marshal())
	if err := r.client.Upload(c, r.local, []reapi.Digest{file, sub, root, cmd, ad}); err != nil {
		t.Fatal(err)
	}
	res, msg, err := r.client.Execute(c, ad)
	if err != nil || res == nil || res.ExitCode != 0 {
		t.Fatalf("Execute = %+v, %q, %v", res, msg, err)
	}
	want := []reapi.OutputSymlink{{Path: "dangling", Target: "nothing"}, {Path: "link", Target: "out.txt"}}
	if len(res.OutputSymlinks) != 2 || res.OutputSymlinks[0] != want[0] || res.OutputSymlinks[1] != want[1] {
		t.Errorf("output symlinks = %+v, want %+v", res.OutputSymlinks, want)
	}
	if len(res.OutputFiles) != 1 || res.OutputFiles[0].Path != "out.txt" || res.OutputFiles[0].Digest != reapi.DigestOf([]byte("the file\nthe file\nthe file\n")) {
		t.Errorf("output files = %+v", res.OutputFiles)
	}
	if len(res.OutputDirectories) != 1 {
		t.Fatalf("output directories = %+v", res.OutputDirectories)
	}
	if err := r.client.Download(c, r.local, []reapi.Digest{res.OutputDirectories[0].Tree}); err != nil {
		t.Fatal(err)
	}
	raw, _ := r.local.Read(res.OutputDirectories[0].Tree)
	tree, err := reapi.UnmarshalTree(raw)
	if err != nil {
		t.Fatal(err)
	}
	links := map[string]string{}
	tree.Walk(func(string, reapi.FileNode) {}, func(p string, n reapi.SymlinkNode) { links[p] = n.Target })
	if len(links) != 2 || links["lx"] != "in/x" || links["ld"] != "in" {
		t.Errorf("the tree's symlinks = %v", links)
	}

	// Links an action makes to an absolute path or out of the root
	// aren't results.
	for _, target := range []string{"/etc/passwd", "../../../x"} {
		cmd := put(t, r.local, (&reapi.Command{
			Arguments:   []string{"/bin/sh", "-c", "ln -s " + target + " bad"},
			Env:         []reapi.EnvVar{{Name: "PATH", Value: "/usr/bin:/bin"}},
			OutputPaths: []string{"bad"},
		}).Marshal())
		ad := put(t, r.local, (&reapi.Action{CommandDigest: cmd, InputRootDigest: reapi.DigestOf(nil)}).Marshal())
		if err := r.client.Upload(c, r.local, []reapi.Digest{cmd, ad}); err != nil {
			t.Fatal(err)
		}
		if res, msg, err := r.client.Execute(c, ad); err == nil && !strings.Contains(msg, "symlink") {
			t.Errorf("an output symlink to %s = %+v, %q", target, res, msg)
		} else if err != nil && !strings.Contains(err.Error(), "symlink") {
			t.Errorf("an output symlink to %s: %v", target, err)
		}
	}
}
