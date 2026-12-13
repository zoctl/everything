package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/zoctl/everything/internal/auth"
	"github.com/zoctl/everything/internal/fetch"
	"github.com/zoctl/everything/internal/reapi"
	"github.com/zoctl/everything/internal/rpc"
)

// The platform properties a worker reads itself rather than has: an
// action's toolchains, their order, and whether it gets the network.
// internal/run sets them.
const (
	toolchainProperty  = "toolchain:"
	toolchainsProperty = "toolchains"
	networkProperty    = "network"
)

const (
	// attempts is how many workers an action may lose before it fails.
	attempts = 3
	// forget is how long a finished execution can still be waited on.
	forget = 10 * time.Minute
	// unwatched is how long a queued action nobody waits on stays
	// queued.
	unwatched = time.Minute
)

// An execution is one action, queued, running or done.
type execution struct {
	name     string
	instance string
	action   reapi.Digest
	key      reapi.Digest // in the action cache
	platform reapi.Platform
	archives []reapi.Archive
	noCache  bool

	// What follows is the Server's, under its mu.
	stage    int32
	queued   time.Time
	tries    int
	watchers int
	alone    time.Time // when the last watcher left
	response *reapi.ExecuteResponse
	doneAt   time.Time
	changed  chan struct{} // closed when the stage changes
}

// A worker is one stream from a worker: a slot for one action.
type worker struct {
	hello *reapi.Hello
	props map[string]string
}

// fits reports whether a worker has every property an action asks for.
func (w *worker) fits(p reapi.Platform) bool {
	for _, prop := range p {
		if prop.Name == toolchainsProperty || prop.Name == networkProperty || strings.HasPrefix(prop.Name, toolchainProperty) {
			continue
		}
		if v, ok := w.props[prop.Name]; !ok || v != prop.Value {
			return false
		}
	}
	return true
}

func describe(p reapi.Platform) string {
	var parts []string
	for _, prop := range p {
		if prop.Name == toolchainsProperty || prop.Name == networkProperty || strings.HasPrefix(prop.Name, toolchainProperty) {
			continue
		}
		parts = append(parts, prop.Name+"="+prop.Value)
	}
	if len(parts) == 0 {
		return "any platform"
	}
	return strings.Join(parts, " ")
}

// operation is e as a client sees it. The Server's mu is held.
func (e *execution) operation() *reapi.Operation {
	return &reapi.Operation{Name: e.name, Stage: e.stage, Action: e.action, Done: e.response != nil, Response: e.response}
}

// moved tells e's watchers it changed. The Server's mu is held.
func (e *execution) moved() {
	close(e.changed)
	e.changed = make(chan struct{})
}

// prepare reads an action from the store: what it needs of a worker,
// and the archives of its toolchains.
func (s *Server) prepare(instance string, action reapi.Digest) (*execution, error) {
	missing := func(what string, d reapi.Digest) error {
		return rpc.Errorf(rpc.FailedPrecondition, "%s %s isn't in the store: upload an action's blobs before running it", what, d)
	}
	raw, ok := s.blob(action)
	if !ok {
		return nil, missing("action", action)
	}
	a, err := reapi.UnmarshalAction(raw)
	if err != nil {
		return nil, rpc.Errorf(rpc.InvalidArgument, "blob %s isn't an Action: %v", action, err)
	}
	if check(a.CommandDigest) != nil || check(a.InputRootDigest) != nil {
		return nil, rpc.Errorf(rpc.InvalidArgument, "action %s names a command or an input root that isn't a digest", action)
	}
	raw, ok = s.blob(a.CommandDigest)
	if !ok {
		return nil, missing("command", a.CommandDigest)
	}
	cmd, err := reapi.UnmarshalCommand(raw)
	if err != nil {
		return nil, rpc.Errorf(rpc.InvalidArgument, "blob %s isn't a Command: %v", a.CommandDigest, err)
	}
	if !s.has(a.InputRootDigest) {
		return nil, missing("input root", a.InputRootDigest)
	}
	e := &execution{
		instance: instance, action: action, key: resultKey(instance, action),
		noCache: a.DoNotCache, platform: a.Platform, changed: make(chan struct{}),
	}
	if len(e.platform) == 0 {
		e.platform = cmd.Platform
	}
	for _, prop := range e.platform {
		name, ok := strings.CutPrefix(prop.Name, toolchainProperty)
		if !ok {
			continue
		}
		k, err := fetch.ParseKey(prop.Value)
		if err != nil {
			return nil, rpc.Errorf(rpc.InvalidArgument, "toolchain %q: %v", name, err)
		}
		if k.System != nil {
			continue // the worker's own: there's no archive
		}
		sum := k.Sum
		d, ok := s.store.Sized(sum)
		if !ok {
			return nil, rpc.Errorf(rpc.FailedPrecondition, "toolchain %q: its archive %s isn't in the store: upload it before running the action", name, sum)
		}
		e.archives = append(e.archives, reapi.Archive{Name: name, Digest: d})
	}
	return e, nil
}

func (s *Server) execute(st *rpc.ServerStream) error {
	b, err := st.Recv()
	if err != nil {
		return rpc.Errorf(rpc.InvalidArgument, "the call has no request")
	}
	req, err := reapi.UnmarshalExecute(b)
	if err != nil {
		return bad(err)
	}
	if err := checkInstance(req.Instance); err != nil {
		return err
	}
	if err := checkFunc(req.Func, req.Action); err != nil {
		return err
	}
	if err := check(req.Action); err != nil {
		return err
	}
	// Workers name what they make by SHA-256, so an action's own blobs
	// have to be too: a result in two functions is no use to its client.
	if len(req.Action.Hash) != functions[reapi.SHA256] {
		return rpc.Errorf(rpc.InvalidArgument, "action %s isn't a SHA-256 digest: actions run with SHA-256 alone, the cache takes the others", req.Action)
	}
	e, err := s.prepare(req.Instance, req.Action)
	if err != nil {
		return err
	}
	if !req.SkipCacheLookup && !e.noCache {
		if raw := s.cached(e.key); raw != nil {
			return st.Send((&reapi.Operation{
				Name: "operations/cached-" + req.Action.Hash, Stage: reapi.StageCompleted, Action: req.Action, Done: true,
				Response: &reapi.ExecuteResponse{Result: raw, Cached: true},
			}).Marshal())
		}
	}
	s.mu.Lock()
	if old := s.running[e.key]; old != nil && !e.noCache {
		e = old // the same action is on its way already
	} else {
		s.seq++
		e.name = fmt.Sprintf("operations/%s-%d", s.id, s.seq)
		e.stage, e.queued = reapi.StageQueued, time.Now()
		s.execs[e.name] = e
		if !e.noCache {
			s.running[e.key] = e
		}
		s.queue = append(s.queue, e)
		s.woke()
	}
	s.mu.Unlock()
	return s.watch(st, e)
}

func (s *Server) waitExecution(st *rpc.ServerStream) error {
	b, err := st.Recv()
	if err != nil {
		return rpc.Errorf(rpc.InvalidArgument, "the call has no request")
	}
	name, err := reapi.UnmarshalName(b)
	if err != nil {
		return bad(err)
	}
	s.mu.Lock()
	e := s.execs[name]
	s.mu.Unlock()
	if e == nil {
		return rpc.Errorf(rpc.NotFound, "no operation %q: it was never here, or it ended a while ago", name)
	}
	return s.watch(st, e)
}

// watch sends e's operation as it is and each time its stage changes,
// until it's done or the client is gone.
func (s *Server) watch(st *rpc.ServerStream, e *execution) error {
	s.mu.Lock()
	e.watchers++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if e.watchers--; e.watchers == 0 {
			e.alone = time.Now()
		}
		s.mu.Unlock()
	}()
	for {
		s.mu.Lock()
		op, changed := e.operation(), e.changed
		s.mu.Unlock()
		if err := st.Send(op.Marshal()); err != nil {
			return err
		}
		if op.Done {
			return nil
		}
		select {
		case <-changed:
		case <-st.Context().Done():
			return st.Context().Err()
		}
	}
}

// woke tells waiting workers the queue grew. mu is held.
func (s *Server) woke() {
	close(s.wake)
	s.wake = make(chan struct{})
}

// end finishes e with resp. mu is held.
func (s *Server) end(e *execution, resp *reapi.ExecuteResponse) {
	if e.response != nil {
		return
	}
	e.response, e.stage, e.doneAt = resp, reapi.StageCompleted, time.Now()
	if s.running[e.key] == e {
		delete(s.running, e.key)
	}
	for i, q := range s.queue {
		if q == e {
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			break
		}
	}
	e.moved()
}

func failed(code int, format string, args ...any) *reapi.ExecuteResponse {
	return &reapi.ExecuteResponse{Status: status(code, format, args...)}
}

// sweep fails the queued actions no connected worker could run, drops
// the ones nobody waits for, and forgets the long done.
func (s *Server) sweep(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, e := range s.execs {
		if e.response != nil && now.Sub(e.doneAt) > forget {
			delete(s.execs, name)
		}
	}
	for _, e := range append([]*execution(nil), s.queue...) {
		if e.watchers == 0 && now.Sub(e.alone) > unwatched && now.Sub(e.queued) > unwatched {
			s.end(e, failed(rpc.Canceled, "nobody was waiting for the action"))
			continue
		}
		if now.Sub(e.queued) < s.opts.NoWorkerWait {
			continue
		}
		fit := false
		for w := range s.workers {
			if w.fits(e.platform) {
				fit = true
				break
			}
		}
		if !fit {
			s.end(e, failed(rpc.FailedPrecondition, "no worker for %s is connected to the server (%d are)", describe(e.platform), len(s.workers)))
		}
	}
}

// next waits for a queued action w can run and takes it.
func (s *Server) next(ctx context.Context, w *worker) (*execution, error) {
	for {
		s.mu.Lock()
		for i, e := range s.queue {
			if !w.fits(e.platform) {
				continue
			}
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			e.stage = reapi.StageExecuting
			e.tries++
			e.moved()
			s.mu.Unlock()
			return e, nil
		}
		wake := s.wake
		s.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// lost puts e back in the queue after the worker running it went away,
// or fails it when that's happened too often.
func (s *Server) lost(e *execution, w *worker, why error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.response != nil {
		return
	}
	s.log("worker %s lost %s: %v", w.hello.Name, e.name, why)
	if e.tries >= attempts {
		s.end(e, failed(rpc.Unavailable, "%d workers went away while running the action, the last being %s", e.tries, w.hello.Name))
		return
	}
	e.stage, e.queued = reapi.StageQueued, time.Now()
	s.queue = append([]*execution{e}, s.queue...)
	e.moved()
	s.woke()
}

// work serves one worker's stream: its Hello, then jobs for as long as
// it's there.
func (s *Server) work(st *rpc.ServerStream) error {
	b, err := st.Recv()
	if err != nil {
		return rpc.Errorf(rpc.InvalidArgument, "the call has no Hello")
	}
	hello, err := reapi.UnmarshalHello(b)
	if err != nil {
		return bad(err)
	}
	w := &worker{hello: hello, props: map[string]string{}}
	for _, p := range hello.Platform {
		w.props[p.Name] = p.Value
	}
	// A worker has a stream for each action it runs at once: the log
	// hears of the first to come and the last to go.
	streams := func() int {
		n := 0
		for o := range s.workers {
			if o.hello.Name == hello.Name {
				n++
			}
		}
		return n
	}
	s.mu.Lock()
	if streams() == 0 {
		as := ""
		if u := auth.From(st.Context()); u.Name != "" {
			as = ", as " + u.Name
		}
		s.log("worker %s joined with %s%s", hello.Name, describe(hello.Platform), as)
	}
	s.workers[w] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.workers, w)
		if streams() == 0 {
			s.log("worker %s left: %d slots now", hello.Name, len(s.workers))
		}
		s.mu.Unlock()
	}()
	for {
		e, err := s.next(st.Context(), w)
		if err != nil {
			return nil
		}
		job := &reapi.Job{ID: e.name, Action: e.action, Archives: e.archives, Instance: e.instance}
		if err := st.Send(job.Marshal()); err != nil {
			s.lost(e, w, err)
			return err
		}
		b, err := st.Recv()
		if err != nil {
			s.lost(e, w, err)
			return nil
		}
		done, err := reapi.UnmarshalDone(b)
		if err != nil || done.ID != e.name {
			s.lost(e, w, fmt.Errorf("its answer wasn't for the job it had"))
			return rpc.Errorf(rpc.InvalidArgument, "a Done that doesn't decode, or for another job than %s", e.name)
		}
		s.finish(e, w, done)
	}
}

// finish takes a worker's answer for e.
func (s *Server) finish(e *execution, w *worker, done *reapi.Done) {
	resp := &reapi.ExecuteResponse{Result: done.Result, Status: done.Status, Message: done.Message}
	if done.Status.Code == rpc.OK {
		res, err := reapi.UnmarshalActionResult(done.Result)
		switch {
		case done.Result == nil || err != nil:
			resp = failed(rpc.Internal, "worker %s answered without a result", w.hello.Name)
		case !s.complete(res):
			resp = failed(rpc.Internal, "worker %s named outputs it didn't upload", w.hello.Name)
		case res.ExitCode == 0 && !e.noCache && !w.hello.Unsandboxed:
			if err := s.store.PutActionBytes(e.key, done.Result); err != nil {
				s.log("storing the result of %s: %v", e.action, err)
			}
		}
	}
	s.mu.Lock()
	s.end(e, resp)
	s.mu.Unlock()
}
