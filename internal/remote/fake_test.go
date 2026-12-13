package remote_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/reapi"
	"github.com/zoctl/everything/internal/remote"
	"github.com/zoctl/everything/internal/rpc"
)

// A step is what a fake server does with one call of Execute or
// WaitExecution: the operations it sends, then how the call ends.
type step struct {
	method string // the call this step expects
	name   string // for WaitExecution, the operation it's asked for
	ops    []*reapi.Operation
	err    error
	hang   bool // wait for the caller to go away instead of ending
}

// An executor answers the calls it gets with its steps, in order.
type executor struct {
	t     *testing.T
	mu    sync.Mutex
	steps []step
	calls int
}

func (e *executor) handle(method string) rpc.Handler {
	return func(st *rpc.ServerStream) error {
		req, err := st.Recv()
		if err != nil {
			return err
		}
		e.mu.Lock()
		i := e.calls
		e.calls++
		e.mu.Unlock()
		if i >= len(e.steps) {
			e.t.Errorf("call %d, %s, is one more than the script has", i, method)
			return rpc.Errorf(rpc.Internal, "off the script")
		}
		s := e.steps[i]
		if s.method != method {
			e.t.Errorf("call %d is %s, want %s", i, method, s.method)
		}
		if method == reapi.MethodWaitExecution {
			if name, err := reapi.UnmarshalName(req); err != nil || name != s.name {
				e.t.Errorf("call %d waits for %q, want %q (%v)", i, name, s.name, err)
			}
		} else if r, err := reapi.UnmarshalExecute(req); err != nil || r.Action != action || r.Instance != "inst" {
			e.t.Errorf("call %d executes %+v, %v", i, r, err)
		}
		for _, op := range s.ops {
			if err := st.Send(op.Marshal()); err != nil {
				return err
			}
		}
		if s.hang {
			<-st.Context().Done()
		}
		return s.err
	}
}

var action = reapi.DigestOf([]byte("an action"))

// execute runs Execute against a server following steps, and checks it
// made every call of them.
func execute(t *testing.T, c context.Context, steps ...step) (*reapi.ActionResult, string, error) {
	t.Helper()
	e := &executor{t: t, steps: steps}
	s := &rpc.Server{}
	s.Handle(reapi.MethodExecute, e.handle(reapi.MethodExecute))
	s.Handle(reapi.MethodWaitExecution, e.handle(reapi.MethodWaitExecution))
	res, msg, err := dial(t, listen(t, s)+"/inst").Execute(c, action)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.calls != len(steps) {
		t.Errorf("%d calls, want %d", e.calls, len(steps))
	}
	return res, msg, err
}

func TestExecute(t *testing.T) {
	defer remote.SetRetryWait(remote.SetRetryWait(time.Millisecond))
	const exec, wait = reapi.MethodExecute, reapi.MethodWaitExecution
	want := &reapi.ActionResult{ExitCode: 3, StdoutDigest: reapi.DigestOf([]byte("out"))}
	queued := &reapi.Operation{Name: "operations/7", Stage: 2}
	running := &reapi.Operation{Name: "operations/7", Stage: 3}
	done := &reapi.Operation{Name: "operations/7", Stage: 4, Done: true,
		Response: &reapi.ExecuteResponse{Result: want.Marshal(), Message: "a note"}}
	down := rpc.Errorf(rpc.Unavailable, "going down")
	good := func(name string, steps ...step) {
		t.Helper()
		res, msg, err := execute(t, ctx(t), steps...)
		if err != nil || msg != "a note" || !reflect.DeepEqual(res, want) {
			t.Errorf("%s: %+v, %q, %v", name, res, msg, err)
		}
	}
	good("one call", step{method: exec, ops: []*reapi.Operation{queued, running, done}})
	// A call that breaks off, with a status or without, is picked up
	// by the operation's name.
	good("a broken call",
		step{method: exec, ops: []*reapi.Operation{queued}, err: down},
		step{method: wait, name: "operations/7", ops: []*reapi.Operation{running}},
		step{method: wait, name: "operations/7", ops: []*reapi.Operation{done}})
	// One that broke before it had a name starts over.
	good("a call broken before its first operation",
		step{method: exec, err: down},
		step{method: exec, err: errors.New("plain")},
		step{method: exec, ops: []*reapi.Operation{done}})
	// An operation the server forgot starts over too.
	good("a forgotten operation",
		step{method: exec, ops: []*reapi.Operation{queued}},
		step{method: wait, name: "operations/7", err: rpc.Errorf(rpc.NotFound, "no such operation")},
		step{method: exec, ops: []*reapi.Operation{done}})
	// As long as each call gets somewhere, the breaks don't add up.
	var long []step
	long = append(long, step{method: exec, ops: []*reapi.Operation{queued}, err: down})
	for i := 0; i < 8; i++ {
		long = append(long, step{method: wait, name: "operations/7", ops: []*reapi.Operation{running}, err: down})
	}
	good("many breaks with progress", append(long, step{method: wait, name: "operations/7", ops: []*reapi.Operation{done}})...)

	// Six breaks in a row with nothing between them is the end.
	var dead []step
	for i := 0; i < 6; i++ {
		dead = append(dead, step{method: exec, err: down})
	}
	if _, _, err := execute(t, ctx(t), dead...); rpc.Code(err) != rpc.Unavailable || !strings.Contains(err.Error(), "going down") {
		t.Errorf("a server that stays down: %v", err)
	}
	// Any other status is the answer.
	for _, code := range []int{rpc.InvalidArgument, rpc.FailedPrecondition, rpc.PermissionDenied, rpc.NotFound} {
		if _, _, err := execute(t, ctx(t), step{method: exec, err: rpc.Errorf(code, "no")}); rpc.Code(err) != code {
			t.Errorf("status %s: %v", rpc.CodeName(code), err)
		}
	}
	if _, _, err := execute(t, ctx(t),
		step{method: exec, ops: []*reapi.Operation{queued}, err: down},
		step{method: wait, name: "operations/7", err: rpc.Errorf(rpc.PermissionDenied, "no")}); rpc.Code(err) != rpc.PermissionDenied {
		t.Errorf("a refused WaitExecution: %v", err)
	}

	// What a finished operation can say besides a result.
	for _, tc := range []struct {
		name string
		op   *reapi.Operation
		code int
		msg  string
		text string
	}{
		{"an error", &reapi.Operation{Done: true, Error: &reapi.Status{Code: rpc.DeadlineExceeded, Message: "too slow"}}, rpc.DeadlineExceeded, "", "too slow"},
		{"a failed status", &reapi.Operation{Done: true, Response: &reapi.ExecuteResponse{
			Status: reapi.Status{Code: rpc.FailedPrecondition, Message: "no worker"}, Message: "what it printed"}}, rpc.FailedPrecondition, "what it printed", "no worker"},
		{"nothing", &reapi.Operation{Done: true}, rpc.Unknown, "", "neither a result nor an error"},
		{"no result", &reapi.Operation{Done: true, Response: &reapi.ExecuteResponse{Message: "m"}}, rpc.Unknown, "m", "has no result"},
	} {
		res, msg, err := execute(t, ctx(t), step{method: exec, ops: []*reapi.Operation{tc.op}})
		if res != nil || msg != tc.msg || rpc.Code(err) != tc.code || !strings.Contains(fmt.Sprint(err), tc.text) {
			t.Errorf("%s: %+v, %q, %v", tc.name, res, msg, err)
		}
	}

	// A caller that gives up gets its own error, not the server's.
	c, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if _, _, err := execute(t, c, step{method: exec, ops: []*reapi.Operation{queued}, hang: true}); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled Execute: %v", err)
	}
}

// fakeCAS is a CAS that counts what each call names and answers as its
// funcs say.
type fakeCAS struct {
	mu      sync.Mutex
	asked   []int // digests per FindMissingBlobs
	sent    []int // blobs per BatchUpdateBlobs
	read    []int // digests per BatchReadBlobs
	missing func(ds []reapi.Digest) []reapi.Digest
	update  func(b reapi.Blob) reapi.Status
	blob    func(d reapi.Digest) reapi.Blob
	write   func(st *rpc.ServerStream) error
	stream  func(st *rpc.ServerStream) error
}

func (f *fakeCAS) serve(t *testing.T) *remote.Client {
	s := &rpc.Server{}
	s.Unary(reapi.MethodFindMissingBlobs, func(_ context.Context, b []byte) ([]byte, error) {
		req, err := reapi.UnmarshalFindMissing(b)
		if err != nil {
			return nil, err
		}
		f.mu.Lock()
		f.asked = append(f.asked, len(req.Digests))
		f.mu.Unlock()
		if f.missing == nil {
			return reapi.MarshalMissing(req.Digests), nil
		}
		return reapi.MarshalMissing(f.missing(req.Digests)), nil
	})
	s.Unary(reapi.MethodBatchUpdateBlobs, func(_ context.Context, b []byte) ([]byte, error) {
		req, err := reapi.UnmarshalBatchUpdateBlobsRequest(b)
		if err != nil {
			return nil, err
		}
		f.mu.Lock()
		f.sent = append(f.sent, len(req.Blobs))
		f.mu.Unlock()
		var out []reapi.Blob
		for _, bl := range req.Blobs {
			if reapi.DigestOf(bl.Data) != bl.Digest {
				t.Errorf("a blob sent as %s isn't that", bl.Digest)
			}
			st := reapi.Status{}
			if f.update != nil {
				st = f.update(bl)
			}
			out = append(out, reapi.Blob{Digest: bl.Digest, Status: st})
		}
		return reapi.MarshalBatchUpdateResponse(out), nil
	})
	s.Unary(reapi.MethodBatchReadBlobs, func(_ context.Context, b []byte) ([]byte, error) {
		req, err := reapi.UnmarshalBatchRead(b)
		if err != nil {
			return nil, err
		}
		f.mu.Lock()
		f.read = append(f.read, len(req.Digests))
		f.mu.Unlock()
		var out []reapi.Blob
		for _, d := range req.Digests {
			if bl := f.blob(d); bl.Digest.Hash != "" {
				out = append(out, bl)
			}
		}
		return reapi.MarshalBatchReadResponse(out), nil
	})
	if f.write != nil {
		s.Handle(reapi.MethodWrite, f.write)
	}
	if f.stream != nil {
		s.Handle(reapi.MethodRead, f.stream)
	}
	return dial(t, listen(t, s))
}

// Calls stay under what a server takes: so many digests, so many bytes.
func TestBatches(t *testing.T) {
	mine := store(t)
	bodies := map[reapi.Digest][]byte{}
	var big []reapi.Digest
	for i := 0; i < 5; i++ {
		b := random(t, 900<<10)
		d := put(t, mine, b)
		bodies[d] = b
		big = append(big, d)
	}
	f := &fakeCAS{blob: func(d reapi.Digest) reapi.Blob { return reapi.Blob{Digest: d, Data: bodies[d]} }}
	c := f.serve(t)
	var many []reapi.Digest
	for i := 0; i < 2*remote.BatchDigests+500; i++ {
		many = append(many, reapi.DigestOf([]byte(fmt.Sprint("blob ", i))))
	}
	missing, err := c.Missing(ctx(t), many)
	if err != nil || len(missing) != len(many) || !reflect.DeepEqual(f.asked, []int{remote.BatchDigests, remote.BatchDigests, 500}) {
		t.Errorf("Missing: %d missing in calls of %v, %v", len(missing), f.asked, err)
	}
	// Five blobs of 900 KiB, two to a call of 2 MiB, each once however
	// often it's named.
	twice := append(append([]reapi.Digest{}, big...), big...)
	f.asked = nil
	if err := c.Upload(ctx(t), mine, twice); err != nil || !reflect.DeepEqual(f.sent, []int{2, 2, 1}) || !reflect.DeepEqual(f.asked, []int{5}) {
		t.Errorf("Upload asked about %v and sent calls of %v, %v", f.asked, f.sent, err)
	}
	other := store(t)
	if err := c.Download(ctx(t), other, twice); err != nil || !reflect.DeepEqual(f.read, []int{2, 2, 1}) {
		t.Errorf("Download read calls of %v, %v", f.read, err)
	}
	for d := range bodies {
		if !other.Has(d) {
			t.Errorf("blob %s didn't arrive", d)
		}
	}
	// What the server says it has isn't sent.
	f.sent, f.missing = nil, func(ds []reapi.Digest) []reapi.Digest { return ds[:1] }
	if err := c.Upload(ctx(t), mine, big); err != nil || !reflect.DeepEqual(f.sent, []int{1}) {
		t.Errorf("Upload of one missing blob sent calls of %v, %v", f.sent, err)
	}
	// Small ones go many to a call, the digests' limit apart.
	small := store(t)
	var ds []reapi.Digest
	for i := 0; i < remote.BatchDigests+3; i++ {
		b := []byte(fmt.Sprint("small ", i))
		d := put(t, mine, b)
		bodies[d] = b
		ds = append(ds, d)
	}
	f.read = nil
	if err := c.Download(ctx(t), small, ds); err != nil || !reflect.DeepEqual(f.read, []int{remote.BatchDigests, 3}) {
		t.Errorf("Download of small blobs read calls of %v, %v", f.read, err)
	}
}

// ByteStream's resource names start with the instance, when there's
// one.
func TestResourceNames(t *testing.T) {
	mine := store(t)
	body := random(t, 2<<20)
	d := put(t, mine, body)
	var mu sync.Mutex
	var names []string
	name := func(n string) {
		mu.Lock()
		defer mu.Unlock()
		names = append(names, n)
	}
	f := &fakeCAS{
		write: func(st *rpc.ServerStream) error {
			b, err := st.Recv()
			if err != nil {
				return err
			}
			req, err := reapi.UnmarshalWriteRequest(b)
			if err != nil {
				return err
			}
			name(req.Resource)
			return st.Send(reapi.MarshalWritten(d.Size, true))
		},
		stream: func(st *rpc.ServerStream) error {
			b, err := st.Recv()
			if err != nil {
				return err
			}
			req, err := reapi.UnmarshalReadRequest(b)
			if err != nil {
				return err
			}
			name(req.Resource)
			return st.Send(reapi.MarshalReadResponse(body))
		},
	}
	whole := f.serve(t)
	for _, c := range []*remote.Client{whole, whole.Instance("team/a")} {
		if err := c.Upload(ctx(t), mine, []reapi.Digest{d}); err != nil {
			t.Fatal(err)
		}
		if err := c.Download(ctx(t), store(t), []reapi.Digest{d}); err != nil {
			t.Fatal(err)
		}
	}
	blob := fmt.Sprintf("blobs/%s/%d", d.Hash, d.Size)
	if len(names) != 4 || !strings.HasPrefix(names[0], "uploads/") || !strings.HasSuffix(names[0], "/"+blob) || names[1] != blob ||
		!strings.HasPrefix(names[2], "team/a/uploads/") || !strings.HasSuffix(names[2], "/"+blob) || names[3] != "team/a/"+blob {
		t.Errorf("resource names: %q", names)
	}
}

// A server that answers wrongly is found out, and nothing it sent that
// isn't what was asked for stays in the store.
func TestBadAnswers(t *testing.T) {
	mine := store(t)
	body := []byte("a blob")
	d := put(t, mine, body)
	big := random(t, 3<<20)
	bd := put(t, mine, big)

	answers := map[string]func(reapi.Digest) reapi.Blob{
		"left it out of its answer": func(reapi.Digest) reapi.Blob { return reapi.Blob{} },
		"it's ":                     func(d reapi.Digest) reapi.Blob { return reapi.Blob{Digest: d, Data: []byte("b blob")} },
		"gone here": func(d reapi.Digest) reapi.Blob {
			return reapi.Blob{Digest: d, Status: reapi.Status{Code: rpc.NotFound, Message: "gone here"}}
		},
	}
	for want, blob := range answers {
		f := &fakeCAS{blob: blob}
		into := store(t)
		err := f.serve(t).Download(ctx(t), into, []reapi.Digest{d})
		if err == nil || !strings.Contains(err.Error(), want) || into.Has(d) {
			t.Errorf("a batch read answered wrongly: %v, want %q", err, want)
		}
		if want == "it's " && !errors.Is(err, cas.ErrDigest) {
			t.Errorf("the wrong bytes: %v", err)
		}
		if want == "gone here" && rpc.Code(err) != rpc.NotFound {
			t.Errorf("a blob's status: %v", err)
		}
	}
	// A ByteStream read that's short, or isn't the blob.
	for name, send := range map[string][][]byte{"short": {big[:1<<20]}, "other": {big[:1<<20], big[:1<<20], big[:1<<20]}, "empty": nil} {
		f := &fakeCAS{stream: func(st *rpc.ServerStream) error {
			b, err := st.Recv()
			if err != nil {
				return err
			}
			if req, err := reapi.UnmarshalReadRequest(b); err != nil || req.Resource != fmt.Sprintf("blobs/%s/%d", bd.Hash, bd.Size) {
				t.Errorf("read of %+v, %v", req, err)
			}
			for _, piece := range send {
				if err := st.Send(reapi.MarshalReadResponse(piece)); err != nil {
					return err
				}
			}
			return nil
		}}
		into := store(t)
		if err := f.serve(t).Download(ctx(t), into, []reapi.Digest{bd}); !errors.Is(err, cas.ErrDigest) || into.Has(bd) {
			t.Errorf("a %s ByteStream read: %v", name, err)
		}
	}

	// A blob the server refuses fails the upload with its status.
	f := &fakeCAS{update: func(reapi.Blob) reapi.Status { return reapi.Status{Code: rpc.ResourceExhausted, Message: "full"} }}
	if err := f.serve(t).Upload(ctx(t), mine, []reapi.Digest{d}); rpc.Code(err) != rpc.ResourceExhausted || !strings.Contains(err.Error(), d.Hash) {
		t.Errorf("a refused blob: %v", err)
	}

	// ByteStream writes: the pieces as they should arrive, and what the
	// server may say about them.
	var got bytes.Buffer
	var resource string
	whole := func(st *rpc.ServerStream) error {
		got.Reset()
		for {
			b, err := st.Recv()
			if err == io.EOF {
				return rpc.Errorf(rpc.InvalidArgument, "no finish")
			}
			if err != nil {
				return err
			}
			req, err := reapi.UnmarshalWriteRequest(b)
			if err != nil {
				return err
			}
			if got.Len() == 0 {
				resource = req.Resource
			} else if req.Resource != "" {
				t.Errorf("a later piece names %q", req.Resource)
			}
			if req.Offset != int64(got.Len()) {
				t.Errorf("a piece at %d after %d bytes", req.Offset, got.Len())
			}
			if len(req.Data) == 0 {
				t.Error("a piece with nothing in it")
			}
			got.Write(req.Data)
			if req.Finish {
				return st.Send(reapi.MarshalWritten(int64(got.Len()), true))
			}
		}
	}
	f = &fakeCAS{write: whole}
	if err := f.serve(t).Upload(ctx(t), mine, []reapi.Digest{bd}); err != nil || !bytes.Equal(got.Bytes(), big) {
		t.Errorf("a ByteStream write: %v, %d bytes", err, got.Len())
	}
	parts := strings.Split(resource, "/")
	if len(parts) != 5 || parts[0] != "uploads" || len(parts[1]) != 36 || parts[2] != "blobs" || parts[3] != bd.Hash || parts[4] != fmt.Sprint(bd.Size) {
		t.Errorf("the write's resource is %q", resource)
	}
	for name, tc := range map[string]struct {
		write func(st *rpc.ServerStream) error
		want  string
	}{
		// A server that has the blob may say so before it read it all.
		"already there": {func(st *rpc.ServerStream) error {
			if _, err := st.Recv(); err != nil {
				return err
			}
			return st.Send(reapi.MarshalWritten(bd.Size, true))
		}, ""},
		"short": {func(st *rpc.ServerStream) error {
			if _, err := st.Recv(); err != nil {
				return err
			}
			return st.Send(reapi.MarshalWritten(bd.Size-1, true))
		}, fmt.Sprintf("the server took %d of %d bytes", bd.Size-1, bd.Size)},
		"no answer": {func(st *rpc.ServerStream) error {
			for {
				if _, err := st.Recv(); err != nil {
					return nil
				}
			}
		}, "the write ended without a response"},
		"refused": {func(st *rpc.ServerStream) error {
			st.Recv()
			return rpc.Errorf(rpc.PermissionDenied, "not you")
		}, "not you"},
	} {
		f := &fakeCAS{write: tc.write}
		err := f.serve(t).Upload(ctx(t), mine, []reapi.Digest{bd})
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("a write the server answers %q: %v", name, err)
		}
	}
}
