// Package server is a Remote Execution API v2 server: a content
// addressable store, an action cache, ByteStream for blobs too big for
// one message, and an Execution service that hands actions to the
// workers connected to it. A cache directory holds it all, laid out as
// a build's own, so the same gc trims it.
package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zoctl/everything/internal/auth"
	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/gc"
	"github.com/zoctl/everything/internal/reapi"
	"github.com/zoctl/everything/internal/rpc"
	"github.com/zoctl/everything/internal/zstd"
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
	// Auth is who may call and what each may do, nil for anyone and
	// anything.
	Auth *auth.Policy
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
	running  map[reapi.Digest]*execution // by action cache key, until they're done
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
	if !opts.Auth.Open() {
		r.Auth = s.authorize
	}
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

// RPC is the gRPC server holding the methods, to serve it.
func (s *Server) RPC() *rpc.Server { return s.rpc }

// needs is the role a call of each method takes. The rest take none
// beyond being let in.
var needs = map[string]auth.Role{
	reapi.MethodBatchUpdateBlobs:   auth.Write,
	reapi.MethodWrite:              auth.Write,
	reapi.MethodQueryWriteStatus:   auth.Write,
	reapi.MethodUpdateActionResult: auth.Write,
	reapi.MethodExecute:            auth.Write,
	reapi.MethodWaitExecution:      auth.Write,
	reapi.MethodWork:               auth.Work,
}

// blobWrites are the methods a worker needs besides its own, to send
// what an action made.
var blobWrites = map[string]bool{
	reapi.MethodBatchUpdateBlobs: true,
	reapi.MethodWrite:            true,
	reapi.MethodQueryWriteStatus: true,
}

// authorize lets a call through if its caller is known and may make
// it, and puts who that is in the call's context.
func (s *Server) authorize(ctx context.Context, method string, c rpc.Caller) (context.Context, error) {
	u, err := s.opts.Auth.User(c.Token, c.Cert)
	if err != nil {
		return nil, rpc.Errorf(rpc.Unauthenticated, "%v", err)
	}
	need, ok := needs[method]
	if ok && !u.May(need) && !(blobWrites[method] && u.May(auth.Work)) {
		return nil, rpc.Errorf(rpc.PermissionDenied, "%s can't call that here: it takes the %s role", u, need)
	}
	return auth.With(ctx, u), nil
}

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

// functions are the digest functions blobs go by, and the length of
// each one's hash in hex: what tells them apart where a request doesn't
// say. SHA-1 and MD5 aren't among them, as blobs with the same hash can
// be made for both.
var functions = map[int32]int{reapi.SHA256: 64, reapi.SHA384: 96, reapi.SHA512: 128}

// check refuses a digest that can't name a blob here.
func check(d reapi.Digest) error {
	if !cas.ValidHash(d.Hash) || d.Size < 0 {
		return rpc.Errorf(rpc.InvalidArgument, "%q with size %d isn't a SHA-256, SHA-384 or SHA-512 digest", d.Hash, d.Size)
	}
	return nil
}

// checkFunc refuses a digest function that isn't one of functions, and
// digests that aren't of the one a request names. A request needn't
// name any.
func checkFunc(f int32, ds ...reapi.Digest) error {
	if f == 0 {
		return nil
	}
	n, ok := functions[f]
	if !ok {
		return rpc.Errorf(rpc.InvalidArgument, "digest function %d isn't supported: SHA-256, SHA-384 and SHA-512 are", f)
	}
	for _, d := range ds {
		if len(d.Hash) != n {
			return rpc.Errorf(rpc.InvalidArgument, "%q isn't a digest of function %d, which the request names", d.Hash, f)
		}
	}
	return nil
}

// reserved are the words a resource name is taken apart at, which no
// part of an instance name may be.
var reserved = map[string]bool{
	"blobs": true, "uploads": true, "actions": true, "actionResults": true,
	"operations": true, "capabilities": true, "compressed-blobs": true,
}

// checkInstance refuses an instance name that can't be told from the
// rest of a resource name.
func checkInstance(name string) error {
	if name == "" {
		return nil
	}
	if len(name) > 255 {
		return rpc.Errorf(rpc.InvalidArgument, "an instance name of %d bytes is too long", len(name))
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || reserved[part] {
			return rpc.Errorf(rpc.InvalidArgument, "%q isn't an instance name: %q can't be a part of one", name, part)
		}
	}
	return nil
}

// resultKey is what the action cache holds an action's result under.
// Each instance has results of its own, so the key of any but the
// unnamed one is a hash of both; blobs are everyone's, as a digest
// names the same bytes whoever asks.
func resultKey(instance string, action reapi.Digest) reapi.Digest {
	if instance == "" {
		return action
	}
	return reapi.Digest{Hash: reapi.DigestOf([]byte("instance\x00" + instance + "\x00" + action.Hash)).Hash, Size: action.Size}
}

func (s *Server) has(d reapi.Digest) bool {
	return cas.Empty(d) || s.store.Has(d)
}

// blob returns a small blob, and whether the store has it.
func (s *Server) blob(d reapi.Digest) ([]byte, bool) {
	if cas.Empty(d) {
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
	instance, err := reapi.UnmarshalName(req)
	if err != nil {
		return nil, bad(err)
	}
	if err := checkInstance(instance); err != nil {
		return nil, err
	}
	// What this caller can do: a build with a token that only reads
	// then knows not to send what it makes.
	write := auth.From(ctx).May(auth.Write)
	return (&reapi.Capabilities{
		Exec: write, UpdateActions: write, MaxBatch: maxBatch,
		Functions: []byte{reapi.SHA256, reapi.SHA384, reapi.SHA512}, Zstd: true,
	}).Marshal(), nil
}

func (s *Server) findMissing(ctx context.Context, b []byte) ([]byte, error) {
	req, err := reapi.UnmarshalFindMissing(b)
	if err != nil {
		return nil, bad(err)
	}
	if err := checkInstance(req.Instance); err != nil {
		return nil, err
	}
	if err := checkFunc(req.Func, req.Digests...); err != nil {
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
	if err := checkInstance(req.Instance); err != nil {
		return nil, err
	}
	if err := checkFunc(req.Func); err != nil {
		return nil, err
	}
	out := make([]reapi.Blob, 0, len(req.Blobs))
	for _, bl := range req.Blobs {
		r := reapi.Blob{Digest: bl.Digest}
		switch {
		case check(bl.Digest) != nil || checkFunc(req.Func, bl.Digest) != nil:
			r.Status = status(rpc.InvalidArgument, "not a digest of a function the request could name")
		case bl.Compressor != 0 && bl.Compressor != reapi.ZSTD:
			r.Status = status(rpc.InvalidArgument, "compressor %d isn't supported: zstd is", bl.Compressor)
		case s.has(bl.Digest):
		default:
			var src io.Reader = bytes.NewReader(bl.Data)
			if bl.Compressor == reapi.ZSTD {
				src = inflate(src, bl.Digest.Size)
			}
			err := s.store.PutReader(src, bl.Digest)
			var e *rpc.Error
			switch {
			case errors.As(err, &e):
				r.Status = status(e.Code, "%s", e.Message)
			case errors.Is(err, cas.ErrDigest):
				r.Status = status(rpc.InvalidArgument, "%v", err)
			case err != nil:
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
	if err := checkInstance(req.Instance); err != nil {
		return nil, err
	}
	if err := checkFunc(req.Func, req.Digests...); err != nil {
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
	zstds := bytes.IndexByte(req.Compressors, reapi.ZSTD) >= 0
	out := make([]reapi.Blob, 0, len(req.Digests))
	for _, d := range req.Digests {
		r := reapi.Blob{Digest: d}
		if data, ok := s.blob(d); ok {
			r.Data = data
			// Compressed where the client takes that and it's less.
			if z := deflate(data); zstds && len(z) < len(data) {
				r.Data, r.Compressor = z, reapi.ZSTD
			}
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
	if err := checkInstance(req.Instance); err != nil {
		return err
	}
	if err := checkFunc(req.Func, req.Root); err != nil {
		return err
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
		// Each directory once, not the tree walked out: one that has
		// the same few directories under many names is as long as the
		// names multiplied, and it's anyone's who may write here.
		ok = true
		seen := map[reapi.Digest]bool{}
		tree.Dirs(func(dir *reapi.Directory) {
			for _, f := range dir.Files {
				if seen[f.Digest] {
					continue
				}
				seen[f.Digest] = true
				if check(f.Digest) != nil || !s.has(f.Digest) {
					ok = false
				}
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

// cached returns the action cache's result under key as it was stored,
// nil when there's none whose outputs are all still here.
func (s *Server) cached(key reapi.Digest) []byte {
	raw, err := s.store.ActionBytes(key)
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
	if err := checkInstance(req.Instance); err != nil {
		return nil, err
	}
	if err := checkFunc(req.Func, req.Action); err != nil {
		return nil, err
	}
	if err := check(req.Action); err != nil {
		return nil, err
	}
	raw := s.cached(resultKey(req.Instance, req.Action))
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
	if err := checkInstance(req.Instance); err != nil {
		return nil, err
	}
	if err := checkFunc(req.Func, req.Action); err != nil {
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
	if err := s.store.PutActionBytes(resultKey(req.Instance, req.Action), req.Result); err != nil {
		s.log("storing the result of %s: %v", req.Action, err)
		return nil, rpc.Errorf(rpc.Internal, "the result couldn't be stored")
	}
	return req.Result, nil
}

// inflated is a zstd frame being read, where what's wrong with it is
// the client's doing.
type inflated struct{ r io.Reader }

func (i inflated) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	var e *rpc.Error
	if err != nil && err != io.EOF && !errors.As(err, &e) {
		err = rpc.Errorf(rpc.InvalidArgument, "the data isn't a zstd frame: %v", err)
	}
	return n, err
}

// inflate reads the zstd frame r holds: a byte more than a blob of size
// bytes at most, so one that's too long is seen and the rest isn't read.
func inflate(r io.Reader, size int64) io.Reader {
	return inflated{io.LimitReader(zstd.NewReader(r), size+1)}
}

// deflate returns data as a zstd frame.
func deflate(data []byte) []byte {
	var out bytes.Buffer
	w := zstd.NewWriter(&out)
	w.Write(data)
	w.Close()
	return out.Bytes()
}

// pieces sends what's written to it as the pieces of a read.
type pieces struct {
	st  *rpc.ServerStream
	err error
}

func (p *pieces) Write(b []byte) (int, error) {
	if p.err = p.st.Send(reapi.MarshalReadResponse(b)); p.err != nil {
		return 0, p.err
	}
	return len(b), nil
}

// A blobName is a ByteStream resource name taken apart.
type blobName struct {
	instance string
	digest   reapi.Digest
	zstd     bool // the data goes over the wire compressed
}

// resource takes a ByteStream resource name apart: an instance name,
// then blobs/<hash>/<size> for a read, uploads/<id>/blobs/<hash>/<size>
// for a write, compressed-blobs/zstd/ in place of blobs/ in either, and
// after it whatever the client likes.
func resource(name string, write bool) (blobName, error) {
	var n blobName
	wrong := rpc.Errorf(rpc.InvalidArgument, "%q isn't a blob's resource name", name)
	parts := strings.Split(name, "/")
	i := 0
	for i < len(parts) && !reserved[parts[i]] {
		i++
	}
	n.instance = strings.Join(parts[:i], "/")
	if err := checkInstance(n.instance); err != nil {
		return n, err
	}
	rest := parts[i:]
	if write {
		if len(rest) < 2 || rest[0] != "uploads" {
			return n, wrong
		}
		rest = rest[2:]
	}
	switch {
	case len(rest) > 0 && rest[0] == "blobs":
		rest = rest[1:]
	case len(rest) > 1 && rest[0] == "compressed-blobs":
		if rest[1] != "zstd" {
			return n, rpc.Errorf(rpc.InvalidArgument, "compressor %q isn't supported: zstd is", rest[1])
		}
		n.zstd, rest = true, rest[2:]
	default:
		return n, wrong
	}
	if len(rest) < 2 {
		return n, wrong
	}
	size, err := strconv.ParseInt(rest[1], 10, 64)
	n.digest = reapi.Digest{Hash: rest[0], Size: size}
	if err != nil || check(n.digest) != nil {
		return n, wrong
	}
	return n, nil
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
	name, err := resource(req.Resource, false)
	if err != nil {
		return err
	}
	d := name.digest
	if req.Offset < 0 || req.Offset > d.Size || req.Limit < 0 {
		return rpc.Errorf(rpc.OutOfRange, "offset %d and limit %d don't fit a blob of %d bytes", req.Offset, req.Limit, d.Size)
	}
	// A compressed read's offset is into the blob as it is, and the
	// frame holds everything from there on.
	if name.zstd && req.Limit != 0 {
		return rpc.Errorf(rpc.InvalidArgument, "a compressed read takes no limit")
	}
	var src io.Reader = strings.NewReader("")
	if !cas.Empty(d) {
		f, err := s.store.Open(d)
		if err != nil {
			return rpc.Errorf(rpc.NotFound, "blob %s isn't in the store", d)
		}
		defer f.Close()
		left := d.Size - req.Offset
		if req.Limit > 0 {
			left = min(left, req.Limit)
		}
		src = io.NewSectionReader(f, req.Offset, left)
	}
	out := &pieces{st: st}
	if name.zstd {
		w := zstd.NewWriter(out)
		_, err = io.Copy(w, src)
		if err == nil {
			err = w.Close()
		}
	} else {
		_, err = io.CopyBuffer(out, struct{ io.Reader }{src}, make([]byte, 1<<20))
	}
	switch {
	case out.err != nil:
		return out.err
	case err != nil:
		s.log("reading %s: %v", d, err)
		return rpc.Errorf(rpc.Internal, "the blob couldn't be read")
	}
	return nil
}

// uploadReader reads the data of a ByteStream write: each piece where
// the last ended, and no more of it than size.
type uploadReader struct {
	st     *rpc.ServerStream
	first  *reapi.WriteRequest
	size   int64 // the blob's, or the most a frame holding it can be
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
			return 0, rpc.Errorf(rpc.InvalidArgument, "more data than the %d bytes the blob's name allows", u.size)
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
	name, err := resource(first.Resource, true)
	if err != nil {
		return err
	}
	d := name.digest
	// A blob that's here needs no more of the client's data. A
	// compressed write hears that as -1, as its count is of the frame.
	if s.has(d) {
		if name.zstd {
			return st.Send(reapi.MarshalWritten(-1, false))
		}
		return st.Send(reapi.MarshalWritten(d.Size, false))
	}
	up := &uploadReader{st: st, first: first, size: d.Size}
	var src io.Reader = up
	if name.zstd {
		// A frame of data that doesn't shrink is a little more than the
		// data, and no frame needs to be half as much again.
		up.size = d.Size + d.Size/2 + 64<<10
		src = inflate(up, d.Size)
	}
	err = s.store.PutReader(src, d)
	var e *rpc.Error
	switch {
	case err == nil:
		return st.Send(reapi.MarshalWritten(up.offset, false))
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
	n, err := resource(name, true)
	if err != nil {
		return nil, err
	}
	d := n.digest
	// Writes aren't resumed: one that didn't finish starts over.
	if s.has(d) {
		return reapi.MarshalWritten(d.Size, true), nil
	}
	return reapi.MarshalWritten(0, false), nil
}
