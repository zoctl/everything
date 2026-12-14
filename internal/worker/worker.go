// Package worker runs the actions a server hands out: it fetches an
// action's inputs and toolchains from the server's CAS, runs it in a
// sandbox as a build here would, and uploads what it made.
package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/fetch"
	"github.com/zoctl/everything/internal/gc"
	"github.com/zoctl/everything/internal/reapi"
	"github.com/zoctl/everything/internal/remote"
	"github.com/zoctl/everything/internal/rpc"
	"github.com/zoctl/everything/internal/run"
	"github.com/zoctl/everything/internal/sandbox"
)

// Options are a worker's.
type Options struct {
	Name string // what the server calls it, the host's name without one
	Dir  string // its cache: blobs, unpacked toolchains, modules, sandboxes
	Jobs int    // actions at once; 0 for one per CPU
	// Platform is what the worker says it is besides its OSFamily and
	// ISA: an action asking for a property runs only on a worker that
	// has it.
	Platform map[string]string
	// NoSandbox runs actions without the OS sandbox. The server doesn't
	// cache what such a worker makes.
	NoSandbox bool
	// System are the host's paths an action's system toolchains may
	// name, each or anything under it, and UserTemp lets one have the
	// per-user temporary directories. A build file a client sends
	// can't open more of this machine than that: without System an
	// action with a system toolchain is refused.
	System   []string
	UserTemp bool
	// Timeout is the longest an action runs, whatever it asks for; 0
	// for no limit.
	Timeout time.Duration
	// Max and MaxAge are the cache's limits, as gc.Options has them.
	Max    int64
	MaxAge time.Duration
	// Log hears what the worker does, one line at a time.
	Log func(format string, args ...any)
}

// A Worker runs actions for one server.
type Worker struct {
	opts    Options
	client  *remote.Client
	store   *cas.Store
	local   *run.Local
	fetcher *fetch.Fetcher
	hello   *reapi.Hello

	unpack sync.Mutex // one toolchain is unpacked at a time
}

// New returns a Worker for the server client talks to.
func New(client *remote.Client, opts Options) (*Worker, error) {
	if opts.Jobs <= 0 {
		opts.Jobs = runtime.NumCPU()
	}
	if opts.Name == "" {
		opts.Name, _ = os.Hostname()
	}
	store, err := cas.Open(opts.Dir)
	if err != nil {
		return nil, err
	}
	sandboxes := filepath.Join(opts.Dir, "sandbox")
	if err := os.MkdirAll(sandboxes, 0o755); err != nil {
		return nil, err
	}
	if !opts.NoSandbox {
		if err := sandbox.Check(sandboxes); err != nil {
			return nil, fmt.Errorf("can't sandbox actions here (%v); -sandbox=false runs them without it, and the server won't cache what they make", err)
		}
	}
	w := &Worker{
		opts:    opts,
		client:  client,
		store:   store,
		local:   &run.Local{Store: store, Sandboxes: sandboxes, NoSandbox: opts.NoSandbox},
		fetcher: &fetch.Fetcher{Dir: opts.Dir, Log: opts.Log, NoSandbox: opts.NoSandbox},
	}
	props := map[string]string{"OSFamily": build.OSFamily(runtime.GOOS), "ISA": build.ISA(runtime.GOARCH)}
	for k, v := range opts.Platform {
		props[k] = v
	}
	w.hello = &reapi.Hello{Name: opts.Name, Unsandboxed: opts.NoSandbox}
	for k, v := range props {
		w.hello.Platform = append(w.hello.Platform, reapi.Property{Name: k, Value: v})
	}
	sort.Slice(w.hello.Platform, func(i, j int) bool { return w.hello.Platform[i].Name < w.hello.Platform[j].Name })
	return w, nil
}

func (w *Worker) log(format string, args ...any) {
	if w.opts.Log != nil {
		w.opts.Log(format, args...)
	}
}

// Run takes actions from the server until ctx is done, connecting again
// whenever the server goes away.
func (w *Worker) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for i := 0; i < w.opts.Jobs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.slot(ctx, i == 0)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		w.housekeep(ctx)
	}()
	wg.Wait()
}

// slot keeps one stream to the server open. Only the first says what
// went wrong: they all fail alike.
func (w *Worker) slot(ctx context.Context, loud bool) {
	wait := time.Second
	for ctx.Err() == nil {
		ran, err := w.serve(ctx)
		if ctx.Err() != nil {
			return
		}
		if ran {
			wait = time.Second
		}
		if loud {
			w.log("the server went away (%v); trying again in %s", err, wait)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, 30*time.Second)
	}
}

// serve says hello on a new stream and runs the jobs that come down it.
// It reports whether any did.
func (w *Worker) serve(ctx context.Context) (bool, error) {
	st := w.client.RPC().Stream(ctx, reapi.MethodWork)
	defer st.Close()
	if err := st.Send(w.hello.Marshal()); err != nil {
		return false, err
	}
	ran := false
	for {
		b, err := st.Recv()
		if err != nil {
			return ran, err
		}
		job, err := reapi.UnmarshalJob(b)
		if err != nil {
			return ran, err
		}
		ran = true
		start := time.Now()
		done := w.do(ctx, job)
		if ctx.Err() != nil {
			return ran, ctx.Err() // the server gives the job to another
		}
		if done.Status.Code != rpc.OK {
			w.log("%s failed after %s: %s", job.Action.Hash[:12], time.Since(start).Round(time.Millisecond), done.Status.Message)
		} else {
			w.log("%s ran in %s", job.Action.Hash[:12], time.Since(start).Round(time.Millisecond))
		}
		if err := st.Send(done.Marshal()); err != nil {
			return ran, err
		}
	}
}

// housekeep trims the cache when it's due.
func (w *Worker) housekeep(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if !gc.Due(w.opts.Dir, now) {
				continue
			}
			res, err := gc.Run(w.opts.Dir, gc.Options{Max: w.opts.Max, MaxAge: w.opts.MaxAge, Keep: gc.Keep, Now: now})
			switch {
			case errors.Is(err, gc.ErrBusy):
			case err != nil:
				w.log("gc: %v", err)
			case len(res.Removed) > 0:
				w.log("gc: removed %d entries, %s; %s left", len(res.Removed), gc.FormatSize(res.Freed), gc.FormatSize(res.Left))
			}
		}
	}
}

// A failure is a job that couldn't run, and the status that says why.
type failure struct {
	code int
	err  error
}

func (f *failure) Error() string { return f.err.Error() }
func (f *failure) Unwrap() error { return f.err }

func failf(code int, format string, args ...any) error {
	return &failure{code: code, err: fmt.Errorf(format, args...)}
}

// tail is the end of what a failed action printed, which goes back in a
// message.
const tail = 64 << 10

// do runs a job and returns the answer for the server.
func (w *Worker) do(ctx context.Context, job *reapi.Job) *reapi.Done {
	done := &reapi.Done{ID: job.ID}
	res, out, err := w.execute(ctx, job)
	if err == nil {
		done.Result = res.Marshal()
		return done
	}
	if len(out) > tail {
		out = out[len(out)-tail:]
	}
	done.Message = string(out)
	code := rpc.Internal
	var f *failure
	var e *rpc.Error
	switch {
	case errors.As(err, &f):
		code = f.code
	case errors.Is(err, run.ErrTimeout):
		code = rpc.DeadlineExceeded
	case errors.As(err, &e):
		// The server's own answer about a blob.
		code = rpc.FailedPrecondition
	}
	done.Status = reapi.Status{Code: int32(code), Message: err.Error()}
	return done
}

// blob fetches a small blob from the server and decodes nothing.
func (w *Worker) blob(ctx context.Context, what string, d reapi.Digest) ([]byte, error) {
	if d.Size == 0 {
		return nil, nil
	}
	if err := w.client.Download(ctx, w.store, []reapi.Digest{d}); err != nil {
		return nil, failf(rpc.FailedPrecondition, "fetching the %s: %v", what, err)
	}
	return w.store.Read(d)
}

// execute fetches what a job needs, runs it and uploads what it made.
// The bytes are what a failed one printed.
func (w *Worker) execute(ctx context.Context, job *reapi.Job) (*reapi.ActionResult, []byte, error) {
	raw, err := w.blob(ctx, "action", job.Action)
	if err != nil {
		return nil, nil, err
	}
	action, err := reapi.UnmarshalAction(raw)
	if err != nil {
		return nil, nil, failf(rpc.InvalidArgument, "the action doesn't decode: %v", err)
	}
	if raw, err = w.blob(ctx, "command", action.CommandDigest); err != nil {
		return nil, nil, err
	}
	cmd, err := reapi.UnmarshalCommand(raw)
	if err != nil {
		return nil, nil, failf(rpc.InvalidArgument, "the command doesn't decode: %v", err)
	}
	files, dirs, err := w.inputs(ctx, action.InputRootDigest)
	if err != nil {
		return nil, nil, err
	}
	j := run.Job{Cmd: cmd, Files: files, Dirs: dirs, Timeout: action.Timeout, Tools: &fetch.Tools{Toolchains: map[string]*fetch.Toolchain{}}}
	if w.opts.Timeout > 0 && (j.Timeout <= 0 || j.Timeout > w.opts.Timeout) {
		j.Timeout = w.opts.Timeout
	}
	platform := action.Platform
	if len(platform) == 0 {
		platform = cmd.Platform
	}
	props := map[string]string{}
	for _, p := range platform {
		props[p.Name] = p.Value
	}
	j.Network = props[run.NetworkProperty] == "true"
	var names []string
	if s := props[run.ToolchainsProperty]; s != "" {
		names = strings.Split(s, ",")
	}
	for _, name := range names {
		key, ok := props[run.ToolchainProperty+name]
		if !ok {
			return nil, nil, failf(rpc.InvalidArgument, "the action lists toolchain %q and has no %s%s property for it", name, run.ToolchainProperty, name)
		}
		tc, err := w.toolchain(ctx, name, key, job.Archives)
		if err != nil {
			return nil, nil, err
		}
		j.Toolchains = append(j.Toolchains, tc)
		j.Tools.Toolchains[name] = tc
	}
	if goTC := j.Tools.Toolchains["go"]; goTC != nil {
		// The modules each go.mod among the inputs needs, as a build
		// here fetches them before its actions run: from what the
		// client left in the CAS, or else the network.
		j.Tools.GoModCache = filepath.Join(w.opts.Dir, "gomod")
		proxy := w.goProxy(job.Instance, props[run.ToolchainProperty+"go"])
		j.Prepare = func(root string) error {
			for _, f := range files {
				if path.Base(f.Path) != "go.mod" {
					continue
				}
				dir := filepath.Join(root, filepath.FromSlash(path.Dir(f.Path)))
				if err := w.fetcher.GoModulesFrom(ctx, goTC, j.Tools.GoModCache, dir, proxy); err != nil {
					return failf(rpc.FailedPrecondition, "%s: %v", f.Path, err)
				}
			}
			return nil
		}
	}
	res, out, err := w.local.Run(ctx, j)
	if err != nil {
		return nil, out, err
	}
	blobs := []reapi.Digest{res.StdoutDigest, res.StderrDigest}
	for _, f := range res.OutputFiles {
		blobs = append(blobs, f.Digest)
	}
	for _, d := range res.OutputDirectories {
		blobs = append(blobs, d.Tree)
		made, err := run.TreeFiles(w.store, d.Tree)
		if err != nil {
			return nil, nil, err
		}
		for _, f := range made {
			if f.Link == "" {
				blobs = append(blobs, f.Digest)
			}
		}
	}
	if err := w.client.Upload(ctx, w.store, blobs); err != nil {
		return nil, nil, fmt.Errorf("uploading what it made: %w", err)
	}
	return res, nil, nil
}

// maxDepth is how deep an input root may go.
const maxDepth = 200

// inputs fetches an input root: its directories a level at a time,
// then its files. It returns the files, and the directories that have
// none.
func (w *Worker) inputs(ctx context.Context, root reapi.Digest) ([]run.File, []string, error) {
	type item struct {
		d    reapi.Digest
		path string
	}
	var files []run.File
	var empty []string
	var blobs []reapi.Digest
	needEmpty := false
	entries := 0
	level := []item{{d: root}}
	for depth := 0; len(level) > 0; depth++ {
		if depth > maxDepth {
			return nil, nil, failf(rpc.InvalidArgument, "the input root is more than %d directories deep", maxDepth)
		}
		ds := make([]reapi.Digest, len(level))
		for i, it := range level {
			ds[i] = it.d
		}
		if err := w.client.Download(ctx, w.store, ds); err != nil {
			return nil, nil, failf(rpc.FailedPrecondition, "fetching the input root: %v", err)
		}
		var next []item
		for _, it := range level {
			var dir reapi.Directory
			if it.d.Size > 0 {
				raw, err := w.store.Read(it.d)
				if err != nil {
					return nil, nil, err
				}
				d, err := reapi.UnmarshalDirectory(raw)
				if err != nil {
					return nil, nil, failf(rpc.InvalidArgument, "a directory of the input root doesn't decode: %v", err)
				}
				dir = *d
			}
			for _, l := range dir.Symlinks {
				if !validName(l.Name) {
					return nil, nil, failf(rpc.InvalidArgument, "the input root has a symlink named %q", l.Name)
				}
				f := run.File{Path: path.Join(it.path, l.Name), Link: l.Target}
				// What the capabilities say: no absolute targets. One
				// that leaves the root is no better.
				if err := run.CheckLink(f.Path, f.Link); err != nil {
					return nil, nil, failf(rpc.InvalidArgument, "the input root: %v", err)
				}
				files = append(files, f)
			}
			if len(dir.Files) == 0 && len(dir.Directories) == 0 && len(dir.Symlinks) == 0 && it.path != "" {
				empty = append(empty, it.path)
			}
			for _, f := range dir.Files {
				if !validName(f.Name) {
					return nil, nil, failf(rpc.InvalidArgument, "the input root has a file named %q", f.Name)
				}
				files = append(files, run.File{Path: path.Join(it.path, f.Name), Digest: f.Digest, Executable: f.Executable})
				blobs = append(blobs, f.Digest)
				needEmpty = needEmpty || f.Digest.Size == 0
			}
			// The same directory under many names, level upon level, is
			// a small root that's more files than there's room for.
			if entries += len(dir.Files) + len(dir.Symlinks) + len(dir.Directories); entries > reapi.MaxTreeFiles {
				return nil, nil, failf(rpc.InvalidArgument, "the input root has more than %d files", reapi.MaxTreeFiles)
			}
			for _, sub := range dir.Directories {
				if !validName(sub.Name) {
					return nil, nil, failf(rpc.InvalidArgument, "the input root has a directory named %q", sub.Name)
				}
				next = append(next, item{d: sub.Digest, path: path.Join(it.path, sub.Name)})
			}
		}
		level = next
	}
	if needEmpty {
		if _, err := w.store.Put(nil); err != nil {
			return nil, nil, err
		}
	}
	if err := w.client.Download(ctx, w.store, blobs); err != nil {
		return nil, nil, failf(rpc.FailedPrecondition, "fetching the inputs: %v", err)
	}
	return files, empty, nil
}

func validName(name string) bool {
	return reapi.ValidName(name) && !strings.Contains(name, "\\")
}

// goProxy returns where go finds the modules of a go.mod without the
// network: the files a client left in the instance's action cache
// under run.ModulesKey, for the go toolchain with the key toolchain,
// fetched from the CAS and laid out as a module proxy's. go checks what it reads there against go.sum, as it does
// what a proxy on the network sends.
func (w *Worker) goProxy(instance, toolchain string) fetch.GoProxy {
	return func(ctx context.Context, mod, sum []byte) (string, func(), error) {
		res, err := w.client.Instance(instance).ActionResult(ctx, run.ModulesKey(toolchain, mod, sum))
		if err != nil || res == nil {
			return "", nil, err
		}
		var tree reapi.Digest
		for _, d := range res.OutputDirectories {
			if d.Path == run.ModulesPath {
				tree = d.Tree
			}
		}
		if tree.Hash == "" {
			return "", nil, nil
		}
		if err := w.client.Download(ctx, w.store, []reapi.Digest{tree}); err != nil {
			return "", nil, err
		}
		all, err := run.TreeFiles(w.store, tree)
		if err != nil {
			return "", nil, err
		}
		var files []run.File
		var blobs []reapi.Digest
		for _, f := range all {
			if f.Link != "" {
				continue // a proxy has none
			}
			for _, name := range strings.Split(f.Path, "/") {
				if !validName(name) {
					return "", nil, fmt.Errorf("they have a file named %q", f.Path)
				}
			}
			files = append(files, f)
			blobs = append(blobs, f.Digest)
		}
		if err := w.client.Download(ctx, w.store, blobs); err != nil {
			return "", nil, err
		}
		tmp := filepath.Join(w.opts.Dir, "tmp")
		if err := os.MkdirAll(tmp, 0o755); err != nil {
			return "", nil, err
		}
		dir, err := os.MkdirTemp(tmp, "goproxy")
		if err != nil {
			return "", nil, err
		}
		done := func() { gc.RemoveAll(dir) }
		for _, f := range files {
			dst := filepath.Join(dir, filepath.FromSlash(f.Path))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				done()
				return "", nil, err
			}
			if err := w.store.Link(f.Digest, dst, false); err != nil {
				done()
				return "", nil, err
			}
		}
		return dir, done, nil
	}
}

// allowed refuses a system toolchain that names more of this machine
// than Options.System and Options.UserTemp give. Paths are compared as
// they resolve, so a link under one of them doesn't lead out of it.
func (w *Worker) allowed(name, key string) error {
	k, err := fetch.ParseKey(key)
	if err != nil || k.System == nil {
		return nil // an archive's, or no key at all, which unpacking says
	}
	s := k.System
	if len(w.opts.System) == 0 {
		return failf(rpc.FailedPrecondition, "toolchain %q is the system's, and this worker gives actions none of its own tools: -system names the paths they may use", name)
	}
	if s.UserTemp && !w.opts.UserTemp {
		return failf(rpc.FailedPrecondition, "toolchain %q wants the per-user temporary directories, which this worker gives only with -user-temp", name)
	}
	var roots []string
	for _, r := range w.opts.System {
		if real, err := filepath.EvalSymlinks(r); err == nil {
			roots = append(roots, real)
		}
	}
	for _, p := range append(append([]string(nil), s.Path...), s.Read...) {
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			return failf(rpc.FailedPrecondition, "toolchain %q: this worker has no %s", name, p)
		}
		ok := false
		for _, r := range roots {
			ok = ok || real == r || strings.HasPrefix(real, strings.TrimSuffix(r, string(filepath.Separator))+string(filepath.Separator))
		}
		if !ok {
			return failf(rpc.FailedPrecondition, "toolchain %q reads %s, which isn't in this worker's -system", name, p)
		}
	}
	return nil
}

// toolchain returns the toolchain a key names as its actions get it
// here: unpacked, and installed, from the archive the server has, the
// first time; or this machine's own, when the worker allows it.
func (w *Worker) toolchain(ctx context.Context, name, key string, archives []reapi.Archive) (*fetch.Toolchain, error) {
	if err := w.allowed(name, key); err != nil {
		return nil, err
	}
	w.unpack.Lock()
	defer w.unpack.Unlock()
	tc, err := w.fetcher.Unpacked(ctx, name, key, func() (*os.File, error) {
		for _, a := range archives {
			if a.Name != name {
				continue
			}
			if err := w.client.Download(ctx, w.store, []reapi.Digest{a.Digest}); err != nil {
				return nil, err
			}
			return w.store.Open(a.Digest)
		}
		return nil, errors.New("the server sent no archive for it")
	})
	if err != nil {
		return nil, failf(rpc.FailedPrecondition, "%v", err)
	}
	return tc, nil
}
