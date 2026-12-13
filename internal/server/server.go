// Package server is a Remote Execution API v2 server: a content
// addressable store, an action cache, ByteStream for blobs too big for
// one message, and an Execution service that hands actions to the
// workers connected to it. A cache directory holds it all, laid out as
// a build's own, so the same gc trims it.
package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/gc"
	"github.com/zoctl/everything/internal/reapi"
	"github.com/zoctl/everything/internal/rpc"
)

// Options are a Server's.
type Options struct {
	// Max and MaxAge are the store's limits, as gc.Options has them:
	// Run trims it to them every hour.
	Max    int64
	MaxAge time.Duration
	// NoWorkerWait is how long an action waits for a worker that could
	// run it to connect before it fails, 0 for 30 seconds.
	NoWorkerWait time.Duration
	// Log hears what the server does, one line at a time.
	Log func(format string, args ...any)
}

// A Server serves one store.
type Server struct {
	store *cas.Store
	opts  Options
	rpc   *rpc.Server

	mu       sync.Mutex
	id       string // of this run, in operation names
	seq      int
	queue    []*execution
	execs    map[string]*execution       // by name, until a while after they're done
	running  map[reapi.Digest]*execution // by action, until they're done
	workers  map[*worker]bool
	wake     chan struct{} // closed when the queue grows
	lastTrim time.Time
}

// New returns a Server over store.
func New(store *cas.Store, opts Options) *Server {
	if opts.NoWorkerWait <= 0 {
		opts.NoWorkerWait = 30 * time.Second
	}
	s := &Server{
		id:      strconv.FormatInt(time.Now().UnixNano(), 36),
		store:   store,
		opts:    opts,
		rpc:     &rpc.Server{},
		execs:   map[string]*execution{},
		running: map[reapi.Digest]*execution{},
		workers: map[*worker]bool{},
		wake:    make(chan struct{}),
	}
	r := s.rpc
	r.Unary(reapi.MethodGetCapabilities, s.capabilities)
	r.Unary(reapi.MethodFindMissingBlobs, s.findMissing)
	r.Unary(reapi.MethodBatchUpdateBlobs, s.batchUpdate)
	r.Unary(reapi.MethodBatchReadBlobs, s.batchRead)
	r.Handle(reapi.MethodGetTree, s.getTree)
	r.Unary(reapi.MethodGetActionResult, s.getActionResult)
	r.Unary(reapi.MethodUpdateActionResult, s.updateActionResult)
	r.Handle(reapi.MethodRead, s.read)
	r.Handle(reapi.MethodWrite, s.write)
	r.Unary(reapi.MethodQueryWriteStatus, s.queryWriteStatus)
	r.Handle(reapi.MethodExecute, s.execute)
	r.Handle(reapi.MethodWaitExecution, s.waitExecution)
	r.Handle(reapi.MethodWork, s.work)
	return s
}

// RPC is the gRPC server holding the methods, to set its token and
// serve it.
func (s *Server) RPC() *rpc.Server { return s.rpc }

func (s *Server) log(format string, args ...any) {
	if s.opts.Log != nil {
		s.opts.Log(format, args...)
	}
}

// Run keeps house until ctx is done: it fails the actions no worker
// came for, forgets finished ones, and trims the store.
func (s *Server) Run(ctx context.Context) {
	tick := min(s.opts.NoWorkerWait/4, time.Second)
	t := time.NewTicker(max(tick, 10*time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			s.sweep(now)
			if now.Sub(s.lastTrim) >= time.Minute {
				s.lastTrim = now
				s.trim(now)
			}
		}
	}
}

// trim runs gc on the store when it's due.
func (s *Server) trim(now time.Time) {
	dir := s.store.Dir()
	if !gc.Due(dir, now) {
		return
	}
	res, err := gc.Run(dir, gc.Options{Max: s.opts.Max, MaxAge: s.opts.MaxAge, Keep: gc.Keep, Now: now})
	switch {
	case errors.Is(err, gc.ErrBusy):
	case err != nil:
		s.log("gc: %v", err)
	case len(res.Removed) > 0:
		s.log("gc: removed %d entries, %s; %s left", len(res.Removed), gc.FormatSize(res.Freed), gc.FormatSize(res.Left))
	}
}

// maxBatch is the most blob data a batch call may carry: under the 4
// MiB a gRPC client takes in one message unless told otherwise.
const maxBatch = 4<<20 - 64<<10

// emptyHash is the SHA-256 of nothing: a blob every store has.
const emptyHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// check refuses a digest that can't name a blob here.
func check(d reapi.Digest) error {
	if !cas.ValidHash(d.Hash) || d.Size < 0 {
		return rpc.Errorf(rpc.InvalidArgument, "%q with size %d isn't a SHA-256 digest", d.Hash, d.Size)
	}
	return nil
}

func checkFunc(f int32) error {
	if f != 0 && f != reapi.SHA256 {
		return rpc.Errorf(rpc.InvalidArgument, "digest function %d isn't supported: SHA-256 is", f)
	}
	return nil
}

func (s *Server) has(d reapi.Digest) bool {
	return d.Size == 0 && d.Hash == emptyHash || s.store.Has(d)
}

// blob returns a small blob, and whether the store has it.
func (s *Server) blob(d reapi.Digest) ([]byte, bool) {
	if d.Size == 0 && d.Hash == emptyHash {
		return []byte{}, true
	}
	if !s.store.Has(d) {
		return nil, false
	}
	b, err := s.store.Read(d)
	return b, err == nil
}

func bad(err error) error {
	return rpc.Errorf(rpc.InvalidArgument, "the request doesn't decode: %v", err)
}

func (s *Server) capabilities(ctx context.Context, req []byte) ([]byte, error) {
	return (&reapi.Capabilities{Exec: true, UpdateActions: true, MaxBatch: maxBatch}).Marshal(), nil
}

func (s *Server) findMissing(ctx context.Context, b []byte) ([]byte, error) {
	req, err := reapi.UnmarshalFindMissing(b)
	if err != nil {
		return nil, bad(err)
	}
	if err := checkFunc(req.Func); err != nil {
		return nil, err
	}
	var missing []reapi.Digest
	for _, d := range req.Digests {
		if err := check(d); err != nil {
			return nil, err
		}
		if !s.has(d) {
			missing = append(missing, d)
		}
	}
	return reapi.MarshalMissing(missing), nil
}

func status(code int, format string, args ...any) reapi.Status {
	return reapi.Status{Code: int32(code), Message: fmt.Sprintf(format, args...)}
}

func (s *Server) batchUpdate(ctx context.Context, b []byte) ([]byte, error) {
	req, err := reapi.UnmarshalBatchUpdateBlobsRequest(b)
	if err != nil {
		return nil, bad(err)
	}
	if err := checkFunc(req.Func); err != nil {
		return nil, err
	}
	out := make([]reapi.Blob, 0, len(req.Blobs))
	for _, bl := range req.Blobs {
		r := reapi.Blob{Digest: bl.Digest}
		switch {
		case check(bl.Digest) != nil:
			r.Status = status(rpc.InvalidArgument, "not a SHA-256 digest")
		case bl.Compressed:
			r.Status = status(rpc.InvalidArgument, "compressed blobs aren't supported")
		case reapi.DigestOf(bl.Data) != bl.Digest:
			r.Status = status(rpc.InvalidArgument, "the data is %s, not %s", reapi.DigestOf(bl.Data), bl.Digest)
		default:
			if _, err := s.store.Put(bl.Data); err != nil {
				s.log("storing %s: %v", bl.Digest, err)
				r.Status = status(rpc.Internal, "the blob couldn't be stored")
			}
		}
		out = append(out, r)
	}
	return reapi.MarshalBatchUpdateResponse(out), nil
}

func (s *Server) batchRead(ctx context.Context, b []byte) ([]byte, error) {
	req, err := reapi.UnmarshalBatchRead(b)
	if err != nil {
		return nil, bad(err)
	}
	if err := checkFunc(req.Func); err != nil {
		return nil, err
	}
	total := int64(0)
	for _, d := range req.Digests {
		if err := check(d); err != nil {
			return nil, err
		}
		total += d.Size
	}
	if total > maxBatch {
		return nil, rpc.Errorf(rpc.InvalidArgument, "%d bytes of blobs is too much for one call: ByteStream reads the big ones", total)
	}
	out := make([]reapi.Blob, 0, len(req.Digests))
	for _, d := range req.Digests {
		r := reapi.Blob{Digest: d}
		if data, ok := s.blob(d); ok {
			r.Data = data
		} else {
			r.Status = status(rpc.NotFound, "no such blob")
		}
		out = append(out, r)
	}
	return reapi.MarshalBatchReadResponse(out), nil
}

// getTree streams a directory and every one below it, those the store
// has, a level at a time.
func (s *Server) getTree(st *rpc.ServerStream) error {
	b, err := st.Recv()
	if err != nil {
		return rpc.Errorf(rpc.InvalidArgument, "the call has no request")
	}
	req, err := reapi.UnmarshalGetTreeRequest(b)
	if err != nil {
		return bad(err)
	}
	if err := check(req.Root); err != nil {
		return err
	}
	skip := 0
	if req.PageToken != "" {
		if skip, err = strconv.Atoi(req.PageToken); err != nil || skip < 0 {
			return rpc.Errorf(rpc.InvalidArgument, "%q isn't a page token of this server", req.PageToken)
		}
	}
	root, ok := s.blob(req.Root)
	if !ok {
		return rpc.Errorf(rpc.NotFound, "directory %s isn't in the store", req.Root)
	}
	seen := map[reapi.Digest]bool{req.Root: true}
	level := [][]byte{root}
	var page reapi.GetTreeResponse
	size, n := 0, 0
	flush := func() error {
		if len(page.Directories) == 0 && page.NextPageToken == "" {
			return nil
		}
		err := st.Send(page.Marshal())
		page, size = reapi.GetTreeResponse{}, 0
		return err
	}
	for len(level) > 0 {
		var next [][]byte
		for _, raw := range level {
			dir, err := reapi.UnmarshalDirectory(raw)
			if err != nil {
				return rpc.Errorf(rpc.FailedPrecondition, "a blob in the tree isn't a Directory")
			}
			if n++; n > skip {
				if req.PageSize > 0 && len(page.Directories) >= int(req.PageSize) {
					page.NextPageToken = strconv.Itoa(n - 1)
					return flush()
				}
				if size+len(raw) > rpc.MaxSend {
					if err := flush(); err != nil {
						return err
					}
				}
				page.Directories = append(page.Directories, raw)
				size += len(raw)
			}
			for _, sub := range dir.Directories {
				if seen[sub.Digest] || check(sub.Digest) != nil {
					continue
				}
				seen[sub.Digest] = true
				if child, ok := s.blob(sub.Digest); ok {
					next = append(next, child)
				}
			}
		}
		level = next
	}
	return flush()
}

// complete reports whether every blob an action result names is in the
// store, and marks them used.
func (s *Server) complete(res *reapi.ActionResult) bool {
	for _, f := range res.OutputFiles {
		if check(f.Digest) != nil || !s.has(f.Digest) {
			return false
		}
	}
	for _, d := range res.OutputDirectories {
		if check(d.Tree) != nil {
			return false
		}
		raw, ok := s.blob(d.Tree)
		if !ok {
			return false
		}
		tree, err := reapi.UnmarshalTree(raw)
		if err != nil {
			return false
		}
		ok = true
		tree.Files(func(_ string, f reapi.FileNode) {
			if check(f.Digest) != nil || !s.has(f.Digest) {
				ok = false
			}
		})
		if !ok {
			return false
		}
	}
	for _, d := range []reapi.Digest{res.StdoutDigest, res.StderrDigest} {
		if d.Hash != "" && (check(d) != nil || !s.has(d)) {
			return false
		}
	}
	return true
}

// cached returns the action cache's result for an action as it was
// stored, nil when there's none whose outputs are all still here.
func (s *Server) cached(action reapi.Digest) []byte {
	raw, err := s.store.ActionBytes(action)
	if raw == nil || err != nil {
		return nil
	}
	res, err := reapi.UnmarshalActionResult(raw)
	if err != nil || !s.complete(res) {
		return nil
	}
	return raw
}

func (s *Server) getActionResult(ctx context.Context, b []byte) ([]byte, error) {
	req, err := reapi.UnmarshalGetActionResult(b)
	if err != nil {
		return nil, bad(err)
	}
	if err := checkFunc(req.Func); err != nil {
		return nil, err
	}
	if err := check(req.Action); err != nil {
		return nil, err
	}
	raw := s.cached(req.Action)
	if raw == nil {
		return nil, rpc.Errorf(rpc.NotFound, "no result for action %s", req.Action)
	}
	return raw, nil
}

func (s *Server) updateActionResult(ctx context.Context, b []byte) ([]byte, error) {
	req, err := reapi.UnmarshalUpdateActionResult(b)
	if err != nil {
		return nil, bad(err)
	}
	if err := checkFunc(req.Func); err != nil {
		return nil, err
	}
	if err := check(req.Action); err != nil {
		return nil, err
	}
	if _, err := reapi.UnmarshalActionResult(req.Result); err != nil {
		return nil, rpc.Errorf(rpc.InvalidArgument, "the result doesn't decode: %v", err)
	}
	if req.Result == nil {
		req.Result = []byte{}
	}
	if err := s.store.PutActionBytes(req.Action, req.Result); err != nil {
		s.log("storing the result of %s: %v", req.Action, err)
		return nil, rpc.Errorf(rpc.Internal, "the result couldn't be stored")
	}
	return req.Result, nil
}

// resource takes a ByteStream resource name apart: an instance name,
// then blobs/<hash>/<size> for a read, uploads/<id>/blobs/<hash>/<size>
// for a write, and after it whatever the client likes.
func resource(name string, write bool) (reapi.Digest, error) {
	parts := strings.Split(name, "/")
	want := "blobs"
	if write {
		want = "uploads"
	}
	for i, p := range parts {
		switch {
		case p == "compressed-blobs":
			return reapi.Digest{}, rpc.Errorf(rpc.Unimplemented, "compressed blobs aren't supported")
		case p != want:
			continue
		}
		rest := parts[i+1:]
		if write {
			if len(rest) < 2 {
				break
			}
			if rest[1] == "compressed-blobs" {
				return reapi.Digest{}, rpc.Errorf(rpc.Unimplemented, "compressed blobs aren't supported")
			}
			if rest[1] != "blobs" {
				break
			}
			rest = rest[2:]
		}
		if len(rest) < 2 {
			break
		}
		size, err := strconv.ParseInt(rest[1], 10, 64)
		d := reapi.Digest{Hash: rest[0], Size: size}
		if err != nil || check(d) != nil {
			break
		}
		return d, nil
	}
	return reapi.Digest{}, rpc.Errorf(rpc.InvalidArgument, "%q isn't a blob's resource name", name)
}

func (s *Server) read(st *rpc.ServerStream) error {
	b, err := st.Recv()
	if err != nil {
		return rpc.Errorf(rpc.InvalidArgument, "the call has no request")
	}
	req, err := reapi.UnmarshalReadRequest(b)
	if err != nil {
		return bad(err)
	}
	d, err := resource(req.Resource, false)
	if err != nil {
		return err
	}
	if req.Offset < 0 || req.Offset > d.Size || req.Limit < 0 {
		return rpc.Errorf(rpc.OutOfRange, "offset %d and limit %d don't fit a blob of %d bytes", req.Offset, req.Limit, d.Size)
	}
	if d.Size == 0 && d.Hash == emptyHash {
		return nil
	}
	f, err := s.store.Open(d)
	if err != nil {
		return rpc.Errorf(rpc.NotFound, "blob %s isn't in the store", d)
	}
	defer f.Close()
	left := d.Size - req.Offset
	if req.Limit > 0 {
		left = min(left, req.Limit)
	}
	r := io.NewSectionReader(f, req.Offset, left)
	buf := make([]byte, 1<<20)
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			if err := st.Send(reapi.MarshalReadResponse(buf[:n])); err != nil {
				return err
			}
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil
		}
		if err != nil {
			s.log("reading %s: %v", d, err)
			return rpc.Errorf(rpc.Internal, "the blob couldn't be read")
		}
	}
}

// uploadReader reads the data of a ByteStream write: each piece where
// the last ended, and no more of it than the blob's size.
type uploadReader struct {
	st     *rpc.ServerStream
	first  *reapi.WriteRequest
	size   int64
	offset int64
	buf    []byte
	done   bool
}

func (u *uploadReader) Read(p []byte) (int, error) {
	for len(u.buf) == 0 {
		if u.done {
			return 0, io.EOF
		}
		req := u.first
		u.first = nil
		if req == nil {
			b, err := u.st.Recv()
			if err == io.EOF {
				return 0, rpc.Errorf(rpc.InvalidArgument, "the write ended before its last piece")
			}
			if err != nil {
				return 0, err
			}
			if req, err = reapi.UnmarshalWriteRequest(b); err != nil {
				return 0, bad(err)
			}
		}
		if req.Offset != u.offset {
			return 0, rpc.Errorf(rpc.InvalidArgument, "a piece at offset %d where %d was due: writes start at 0 and don't skip", req.Offset, u.offset)
		}
		u.offset += int64(len(req.Data))
		if u.offset > u.size {
			return 0, rpc.Errorf(rpc.InvalidArgument, "more data than the %d bytes the blob's name says", u.size)
		}
		u.buf, u.done = req.Data, req.Finish
	}
	n := copy(p, u.buf)
	u.buf = u.buf[n:]
	return n, nil
}

func (s *Server) write(st *rpc.ServerStream) error {
	b, err := st.Recv()
	if err != nil {
		return rpc.Errorf(rpc.InvalidArgument, "the call has no request")
	}
	first, err := reapi.UnmarshalWriteRequest(b)
	if err != nil {
		return bad(err)
	}
	d, err := resource(first.Resource, true)
	if err != nil {
		return err
	}
	// A blob that's here needs no more of the client's data.
	if s.has(d) {
		return st.Send(reapi.MarshalWritten(d.Size, false))
	}
	err = s.store.PutReader(&uploadReader{st: st, first: first, size: d.Size}, d)
	var e *rpc.Error
	switch {
	case err == nil:
		return st.Send(reapi.MarshalWritten(d.Size, false))
	case errors.As(err, &e):
		return err
	case errors.Is(err, cas.ErrDigest):
		return rpc.Errorf(rpc.InvalidArgument, "%v", err)
	case st.Context().Err() != nil:
		return st.Context().Err()
	}
	s.log("storing %s: %v", d, err)
	return rpc.Errorf(rpc.Internal, "the blob couldn't be stored")
}

func (s *Server) queryWriteStatus(ctx context.Context, b []byte) ([]byte, error) {
	name, err := reapi.UnmarshalName(b)
	if err != nil {
		return nil, bad(err)
	}
	d, err := resource(name, true)
	if err != nil {
		return nil, err
	}
	// Writes aren't resumed: one that didn't finish starts over.
	if s.has(d) {
		return reapi.MarshalWritten(d.Size, true), nil
	}
	return reapi.MarshalWritten(0, false), nil
}
