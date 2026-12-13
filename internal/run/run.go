// Package run builds and tests targets. Each target with a cmd is one
// action: sh -c cmd in its package's directory of an input root holding
// only what it declares, cached by its REAPI action digest in a local
// store, and in a remote one when there is one. Actions run in parallel
// as the graph allows, each in an OS sandbox without the network, with
// the system's /usr/bin and /bin and the toolchains it names, and none
// of the host's environment: here, or on a remote server's workers.
package run

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/fetch"
	"github.com/zoctl/everything/internal/graph"
	"github.com/zoctl/everything/internal/label"
	"github.com/zoctl/everything/internal/reapi"
	"github.com/zoctl/everything/internal/sandbox"
)

// Options say how to run.
type Options struct {
	Store     *cas.Store
	Out       string // where the roots' outs go, laid out like an input root
	Jobs      int    // actions at once; 0 for one per CPU
	KeepGoing bool   // after a failed action, run what doesn't need it
	Test      bool   // run the tests among the roots too
	// Fetcher fetches the toolchains and Go modules actions need before
	// any run.
	Fetcher *fetch.Fetcher
	// NoSandbox runs actions without the OS sandbox, for machines that
	// can't make one. They still get only their inputs, toolchains and
	// environment, but nothing stops them reaching for more, so what
	// they make isn't cached.
	NoSandbox bool
	// Remote is a Remote Execution API server whose cache results are
	// looked up in and, unless NoUpload, added to. With Execute it also
	// runs the actions, all but those tagged local.
	Remote   Remote
	Execute  bool
	NoUpload bool
	// Warn hears what went wrong with the remote cache, which never
	// fails a build.
	Warn func(format string, args ...any)
	// Report is told about each action as it ends, one call at a time.
	Report func(Event)
}

// A Status is how an action ended.
type Status int

const (
	Ran     Status = iota // ran and succeeded
	Cached                // its result was in the cache
	Failed                // failed, or a test that didn't pass
	Skipped               // never ran: something it needs failed
)

// An Event is one action ending.
type Event struct {
	Label    label.Label
	Test     bool
	Status   Status
	Duration time.Duration
	Output   []byte // stdout and stderr, when it failed
	Err      error  // why it failed
	Remote   bool   // the remote server ran it, or had its result
}

// A Remote is a Remote Execution API server.
type Remote interface {
	// ActionResult returns what the server's cache has for an action,
	// nil when it has nothing.
	ActionResult(ctx context.Context, action reapi.Digest) (*reapi.ActionResult, error)
	PutActionResult(ctx context.Context, action reapi.Digest, res *reapi.ActionResult) error
	// Upload sends the blobs among ds the server lacks, from the store.
	Upload(ctx context.Context, s *cas.Store, ds []reapi.Digest) error
	// UploadFile sends a file whose digest is d when the server lacks it.
	UploadFile(ctx context.Context, name string, d reapi.Digest) error
	// Download fetches the blobs among ds the store lacks.
	Download(ctx context.Context, s *cas.Store, ds []reapi.Digest) error
	// Execute runs an action whose inputs are uploaded and returns its
	// result, and what the server has to say about it.
	Execute(ctx context.Context, action reapi.Digest) (*reapi.ActionResult, string, error)
}

// SystemPath is PATH in every action's key. The toolchains' directories
// go in front of it when the action runs; their keys are in its
// platform.
const SystemPath = fetch.SystemPath

// NetworkTag on a target lets its action use the network.
const NetworkTag = "requires-network"

// LocalTag on a target keeps its action on this machine when the rest
// run on a remote server's workers.
const LocalTag = "local"

// The platform properties everything sets itself: each toolchain's key,
// their order on PATH, and whether the action gets the network. A
// worker reads them back.
const (
	ToolchainProperty  = "toolchain:"
	ToolchainsProperty = "toolchains"
	NetworkProperty    = "network"
)

// Run runs the actions the roots need: every target with a cmd among
// them and what they depend on, except tests, which run only when
// opts.Test is set and they're among the roots. It returns where the
// roots' outs went. An action failing isn't an error: Report hears it.
func Run(ctx context.Context, w *build.Workspace, g *graph.Graph, roots []label.Label, opts Options) ([]string, error) {
	p := newPlanner(w, g)
	isRoot := map[label.Label]bool{}
	for _, l := range roots {
		isRoot[l] = true
	}
	for _, l := range g.Closure(roots) {
		t := g.Target(l)
		test := opts.Test && isRoot[l] && t.Test
		switch {
		case t.Test && !test:
			continue
		case t.Cmd == "" && test:
			return nil, fmt.Errorf("%s is a test with no cmd", l)
		case t.Cmd == "" && !t.Makes():
			continue
		}
		if _, err := p.node(t); err != nil {
			return nil, err
		}
	}

	sandboxes := filepath.Join(opts.Store.Dir(), "sandbox")
	if err := os.MkdirAll(sandboxes, 0o755); err != nil {
		return nil, err
	}
	remoteOnly := opts.Remote != nil && opts.Execute
	for _, n := range p.order {
		if hasTag(n.t, LocalTag) || n.t.Cmd == "" {
			remoteOnly = false
		}
	}
	if !opts.NoSandbox && len(p.order) > 0 && !remoteOnly {
		if err := sandbox.Check(sandboxes); err != nil {
			return nil, fmt.Errorf("can't sandbox actions here (%v); -sandbox=false runs them without it, and without caching what they make", err)
		}
	}
	f := opts.Fetcher
	if f == nil {
		f = &fetch.Fetcher{Dir: opts.Store.Dir()}
	}
	// With a remote server an action may never run here, so All only
	// works out the keys, and the first action that does run here
	// unpacks the toolchains and downloads the Go modules.
	f.KeysOnly = opts.Remote != nil
	f.NoSandbox = opts.NoSandbox
	tools, err := f.All(ctx, w, g, roots)
	if err != nil {
		return nil, err
	}
	r := &runner{
		store:    opts.Store,
		local:    &Local{Store: opts.Store, Sandboxes: sandboxes, NoSandbox: opts.NoSandbox},
		sources:  map[string]File{},
		tools:    tools,
		fetcher:  f,
		remote:   opts.Remote,
		execute:  opts.Remote != nil && opts.Execute,
		upload:   opts.Remote != nil && !opts.NoUpload && !opts.NoSandbox,
		warn:     opts.Warn,
		archives: map[string]archive{},
		mods:     map[string]*sent{},
		staged:   map[string]*sent{},
	}
	r.goHere = func() (*fetch.Toolchain, error) {
		tc := w.Toolchains["go"]
		if tc == nil {
			return nil, fmt.Errorf("there's no toolchain %q", "go")
		}
		return f.Toolchain(ctx, tc)
	}
	if f.KeysOnly {
		r.unpack = func() (*fetch.Tools, error) {
			f.KeysOnly = false
			return f.All(ctx, w, g, roots)
		}
	} else {
		r.here = tools
	}
	jobs := opts.Jobs
	if jobs <= 0 {
		jobs = runtime.NumCPU()
		if r.execute {
			// The workers set the pace, not this machine.
			jobs *= 4
		}
	}
	sem := make(chan struct{}, jobs)
	var stop atomic.Bool
	var mu sync.Mutex
	report := func(ev Event) {
		if opts.Report != nil {
			mu.Lock()
			defer mu.Unlock()
			opts.Report(ev)
		}
	}
	var wg sync.WaitGroup
	for _, n := range p.order {
		wg.Add(1)
		go func(n *node) {
			defer wg.Done()
			defer close(n.done)
			skip := Event{Label: n.t.Label, Test: n.t.Test, Status: Skipped}
			for _, d := range n.waits {
				<-d.done
				if !d.ok {
					report(skip)
					return
				}
			}
			sem <- struct{}{}
			defer func() { <-sem }()
			if stop.Load() || ctx.Err() != nil {
				report(skip)
				return
			}
			ev := r.run(ctx, n)
			n.ok = ev.Status == Ran || ev.Status == Cached
			if !n.ok && !n.t.Test && !opts.KeepGoing {
				stop.Store(true)
			}
			report(ev)
		}(n)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var outs []string
	for _, l := range roots {
		n := p.nodes[l]
		if n == nil || !n.ok {
			continue
		}
		for _, o := range n.outs {
			rp := path.Join(n.dir, o)
			dst := filepath.Join(opts.Out, filepath.FromSlash(rp))
			if err := r.place(n.result[rp], dst); err != nil {
				return outs, err
			}
			outs = append(outs, dst)
		}
		for _, o := range n.outDirs {
			rp := path.Join(n.dir, o)
			dst := filepath.Join(opts.Out, filepath.FromSlash(rp))
			if err := r.placeDir(n.dirs[rp], dst); err != nil {
				return outs, err
			}
			outs = append(outs, dst)
		}
	}
	return outs, nil
}

// runner runs actions: on this machine, or on a remote server.
type runner struct {
	store   *cas.Store
	local   *Local
	tools   *fetch.Tools
	fetcher *fetch.Fetcher
	remote  Remote
	execute bool // run actions on the remote server
	upload  bool // add what runs here to the remote cache
	warn    func(format string, args ...any)

	mu       sync.Mutex
	sources  map[string]File // by absolute path, Path unset
	archives map[string]archive
	sending  sync.Mutex       // held while an archive is fetched and uploaded
	fetching sync.Mutex       // held while toolchains are unpacked here
	mods     map[string]*sent // by a go.mod's directory and a go toolchain's key
	staged   map[string]*sent // by a go.mod's directory
	warned   bool

	// goHere unpacks the go toolchain for this machine, whatever the
	// actions' platforms are: it downloads the modules a build leaves
	// on the server for its workers.
	goHere func() (*fetch.Toolchain, error)

	// here is tools unpacked on this machine, with the Go modules
	// downloaded: from the start without a remote server, else from
	// unpack, once.
	here     *fetch.Tools
	hereErr  error
	hereOnce sync.Once
	unpack   func() (*fetch.Tools, error)
}

// unpacked returns the toolchains as an action running here gets them.
func (r *runner) unpacked() (*fetch.Tools, error) {
	r.hereOnce.Do(func() {
		if r.here == nil {
			r.fetching.Lock()
			defer r.fetching.Unlock()
			r.here, r.hereErr = r.unpack()
		}
	})
	return r.here, r.hereErr
}

// An archive is a toolchain's, as a remote worker is sent it.
type archive struct {
	name string
	d    reapi.Digest
}

// source stores a source file and returns its content.
func (r *runner) source(abs string) (File, error) {
	r.mu.Lock()
	f, ok := r.sources[abs]
	r.mu.Unlock()
	if ok {
		return f, nil
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return File{}, err
	}
	if !fi.Mode().IsRegular() {
		return File{}, fmt.Errorf("%s isn't a regular file", abs)
	}
	d, err := r.store.PutFile(abs)
	if err != nil {
		return File{}, err
	}
	f = File{Digest: d, Executable: fi.Mode()&0o111 != 0}
	r.mu.Lock()
	r.sources[abs] = f
	r.mu.Unlock()
	return f, nil
}

// remoteWarn says once that the remote cache isn't working.
func (r *runner) remoteWarn(what string, err error) {
	r.mu.Lock()
	first := !r.warned
	r.warned = true
	r.mu.Unlock()
	if first && r.warn != nil {
		r.warn("remote cache: %s: %v; carrying on without it where it fails", what, err)
	}
}

// run runs n, or finds its result in a cache.
func (r *runner) run(ctx context.Context, n *node) Event {
	ev := Event{Label: n.t.Label, Test: n.t.Test, Status: Failed}
	files := make([]File, 0, len(n.in))
	for _, in := range n.in {
		switch {
		case in.dir:
			for _, f := range in.from.dirs[in.path] {
				f.Path = in.path + "/" + f.Path
				files = append(files, f)
			}
		case in.from != nil:
			f := in.from.result[in.path]
			f.Path = in.path
			files = append(files, f)
		default:
			f, err := r.source(in.src)
			if err != nil {
				ev.Err = err
				return ev
			}
			f.Path = in.path
			files = append(files, f)
		}
	}
	cmd, err := n.command(r.tools)
	if err != nil {
		ev.Err = err
		return ev
	}
	key, blobs, err := r.key(cmd, files, n.dir)
	if err != nil {
		ev.Err = err
		return ev
	}
	if res, err := r.store.Action(key); err == nil && res != nil && r.complete(res) {
		if err := n.setResult(r.store, res); err == nil {
			ev.Status = Cached
			return ev
		}
	}
	if r.remote != nil {
		res, err := r.remote.ActionResult(ctx, key)
		if err != nil && ctx.Err() == nil {
			r.remoteWarn("looking up a result", err)
		}
		if err == nil && res != nil && res.ExitCode == 0 && r.fetch(ctx, n, key, res) == nil {
			ev.Status, ev.Remote = Cached, true
			return ev
		}
	}
	start := time.Now()
	var res *reapi.ActionResult
	var out []byte
	remote := r.execute && !hasTag(n.t, LocalTag)
	if remote {
		ev.Remote = true
		res, out, err = r.remoteRun(ctx, n, key, blobs, files)
	} else {
		res, out, err = r.localRun(ctx, n, cmd, files)
	}
	ev.Duration = time.Since(start)
	ev.Output = out
	switch {
	case err != nil:
		ev.Err = err
	case res.ExitCode != 0:
		ev.Err = fmt.Errorf("exit status %d", res.ExitCode)
	default:
		if err := n.check(res); err != nil {
			ev.Err = err
			return ev
		}
		keep := !r.local.NoSandbox
		if remote {
			// The server caches what its sandboxed workers make and
			// nothing else, and so does this cache.
			kept, err := r.remote.ActionResult(ctx, key)
			keep = err == nil && kept != nil
		}
		if keep {
			if err := r.store.PutAction(key, res); err != nil {
				ev.Err = err
				return ev
			}
		}
		if err := n.setResult(r.store, res); err != nil {
			ev.Err = err
			return ev
		}
		if r.upload && !remote {
			if err := r.share(ctx, key, res); err != nil && ctx.Err() == nil {
				r.remoteWarn("adding a result", err)
			}
		}
		ev.Status, ev.Output = Ran, nil
	}
	return ev
}

// localRun runs n's command here.
func (r *runner) localRun(ctx context.Context, n *node, cmd *reapi.Command, files []File) (*reapi.ActionResult, []byte, error) {
	if host := build.Platform(); n.platform != host {
		return nil, nil, fmt.Errorf("its platform is %s and this machine is %s: a remote server with such a worker can run it", n.platform, host)
	}
	tools, err := r.unpacked()
	if err != nil {
		return nil, nil, err
	}
	j := Job{Cmd: cmd, Files: files, Tools: tools, Network: hasTag(n.t, NetworkTag)}
	for _, name := range n.t.Toolchains {
		tc := tools.Toolchains[name]
		if tc == nil || tc.Dir == "" && !tc.System {
			return nil, nil, fmt.Errorf("toolchain %q isn't unpacked here", name)
		}
		j.Toolchains = append(j.Toolchains, tc)
	}
	return r.local.Run(ctx, j)
}

// remoteRun uploads what n's action needs and runs it on the server,
// then fetches what it made.
func (r *runner) remoteRun(ctx context.Context, n *node, key reapi.Digest, blobs []reapi.Digest, files []File) (*reapi.ActionResult, []byte, error) {
	for _, f := range files {
		if f.Link == "" {
			blobs = append(blobs, f.Digest)
		}
	}
	if err := r.remote.Upload(ctx, r.store, blobs); err != nil {
		return nil, nil, fmt.Errorf("uploading its inputs: %w", err)
	}
	for _, name := range n.t.Toolchains {
		if err := r.sendArchive(ctx, name, n.platform); err != nil {
			return nil, nil, err
		}
	}
	r.goModules(ctx, n)
	res, msg, err := r.remote.Execute(ctx, key)
	if err != nil {
		return nil, []byte(msg), err
	}
	var out []byte
	logs := []reapi.Digest{}
	for _, d := range []reapi.Digest{res.StdoutDigest, res.StderrDigest} {
		if d.Hash != "" && d.Size > 0 {
			logs = append(logs, d)
		}
	}
	if err := r.remote.Download(ctx, r.store, logs); err == nil {
		for _, d := range logs {
			b, _ := r.store.Read(d)
			out = append(out, b...)
		}
	}
	if msg != "" {
		out = append(out, msg...)
	}
	if res.ExitCode != 0 {
		return res, out, nil
	}
	if err := r.download(ctx, res); err != nil {
		return nil, out, fmt.Errorf("fetching what it made: %w", err)
	}
	return res, out, nil
}

// sendArchive uploads a toolchain's archive for platform, once.
func (r *runner) sendArchive(ctx context.Context, name, platform string) error {
	tc := r.tools.Get(name, platform)
	if tc == nil {
		return fmt.Errorf("toolchain %q isn't fetched for %s", name, platform)
	}
	if tc.System {
		return nil // the worker's own
	}
	// One at a time: the actions that start together want the same one.
	r.sending.Lock()
	defer r.sending.Unlock()
	r.mu.Lock()
	_, done := r.archives[tc.Key]
	r.mu.Unlock()
	if done {
		return nil
	}
	file, sum, size, err := r.fetcher.Archive(ctx, tc.Toolchain)
	if err != nil {
		return err
	}
	d := reapi.Digest{Hash: sum, Size: size}
	if err := r.remote.UploadFile(ctx, file, d); err != nil {
		return fmt.Errorf("uploading toolchain %q: %w", name, err)
	}
	r.mu.Lock()
	r.archives[tc.Key] = archive{name: name, d: d}
	r.mu.Unlock()
	return nil
}

// fetch takes a remote result for n: its outputs into the store, and
// the result into the local cache.
func (r *runner) fetch(ctx context.Context, n *node, key reapi.Digest, res *reapi.ActionResult) error {
	if err := r.download(ctx, res); err != nil {
		return err
	}
	if err := n.check(res); err != nil {
		return err
	}
	if err := n.setResult(r.store, res); err != nil {
		return err
	}
	return r.store.PutAction(key, res)
}

// download fetches the outputs of a result the store lacks.
func (r *runner) download(ctx context.Context, res *reapi.ActionResult) error {
	var ds []reapi.Digest
	for _, f := range res.OutputFiles {
		ds = append(ds, f.Digest)
	}
	var trees []reapi.Digest
	for _, d := range res.OutputDirectories {
		trees = append(trees, d.Tree)
	}
	if err := r.remote.Download(ctx, r.store, append(ds, trees...)); err != nil {
		return err
	}
	ds = ds[:0]
	for _, t := range trees {
		files, err := TreeFiles(r.store, t)
		if err != nil {
			return err
		}
		for _, f := range files {
			if f.Link == "" {
				ds = append(ds, f.Digest)
			}
		}
	}
	return r.remote.Download(ctx, r.store, ds)
}

// share adds a result that ran here to the remote cache.
func (r *runner) share(ctx context.Context, key reapi.Digest, res *reapi.ActionResult) error {
	var ds []reapi.Digest
	for _, f := range res.OutputFiles {
		ds = append(ds, f.Digest)
	}
	for _, d := range res.OutputDirectories {
		ds = append(ds, d.Tree)
		files, err := TreeFiles(r.store, d.Tree)
		if err != nil {
			return err
		}
		for _, f := range files {
			if f.Link == "" {
				ds = append(ds, f.Digest)
			}
		}
	}
	for _, d := range []reapi.Digest{res.StdoutDigest, res.StderrDigest} {
		if d.Hash != "" && d.Size > 0 {
			ds = append(ds, d)
		}
	}
	if err := r.remote.Upload(ctx, r.store, ds); err != nil {
		return err
	}
	return r.remote.PutActionResult(ctx, key, res)
}

// key stores the action's input root, command and action, and returns
// the action's digest, and the digests of all three.
func (r *runner) key(cmd *reapi.Command, files []File, dir string) (reapi.Digest, []reapi.Digest, error) {
	root, blobs, err := buildTree(r.store, files, []string{dir})
	if err != nil {
		return reapi.Digest{}, nil, err
	}
	cd, err := r.store.Put(cmd.Marshal())
	if err != nil {
		return reapi.Digest{}, nil, err
	}
	ad, err := r.store.Put((&reapi.Action{CommandDigest: cd, InputRootDigest: root}).Marshal())
	return ad, append(blobs, cd, ad), err
}

// complete reports whether every output of a cached result is still in
// the store.
func (r *runner) complete(res *reapi.ActionResult) bool {
	for _, f := range res.OutputFiles {
		if !r.store.Has(f.Digest) {
			return false
		}
	}
	for _, d := range res.OutputDirectories {
		if !r.store.Has(d.Tree) {
			return false
		}
		files, err := TreeFiles(r.store, d.Tree)
		if err != nil {
			return false
		}
		for _, f := range files {
			if f.Link == "" && !r.store.Has(f.Digest) {
				return false
			}
		}
	}
	return true
}

// check reports what n says it makes and res doesn't have.
func (n *node) check(res *reapi.ActionResult) error {
	files, dirs := map[string]bool{}, map[string]bool{}
	for _, f := range res.OutputFiles {
		files[f.Path] = true
	}
	for _, l := range res.OutputSymlinks {
		files[l.Path] = true
	}
	for _, d := range res.OutputDirectories {
		dirs[d.Path] = true
	}
	for _, o := range n.outs {
		switch {
		case dirs[o]:
			return fmt.Errorf("%s is a directory: name it in out_dirs", o)
		case !files[o]:
			return fmt.Errorf("it didn't make %s", o)
		}
	}
	for _, o := range n.outDirs {
		switch {
		case files[o]:
			return fmt.Errorf("%s is a file: name it in outs", o)
		case !dirs[o]:
			return fmt.Errorf("it didn't make the directory %s", o)
		}
	}
	return nil
}

// setResult keeps what n made for the actions using it.
func (n *node) setResult(s *cas.Store, res *reapi.ActionResult) error {
	n.result = map[string]File{}
	for _, f := range res.OutputFiles {
		n.result[path.Join(n.dir, f.Path)] = File{Digest: f.Digest, Executable: f.Executable}
	}
	for _, l := range res.OutputSymlinks {
		n.result[path.Join(n.dir, l.Path)] = File{Link: l.Target}
	}
	n.dirs = map[string][]File{}
	for _, d := range res.OutputDirectories {
		files, err := TreeFiles(s, d.Tree)
		if err != nil {
			return err
		}
		sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
		n.dirs[path.Join(n.dir, d.Path)] = files
	}
	return nil
}

// place puts an out at dst, replacing what's there.
func (r *runner) place(f File, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp%d", dst, os.Getpid())
	removeAll(tmp)
	if f.Link != "" {
		if err := os.Symlink(filepath.FromSlash(f.Link), tmp); err != nil {
			return err
		}
	} else if err := r.store.Link(f.Digest, tmp, f.Executable); err != nil {
		return err
	}
	if fi, err := os.Lstat(dst); err == nil && fi.IsDir() {
		removeAll(dst)
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	// Renaming a link onto another link to the same file does nothing
	// and says it worked: the out is as it was last time, and tmp is
	// still there.
	os.Remove(tmp)
	return nil
}

// placeDir puts an out directory at dst, replacing what's there.
func (r *runner) placeDir(files []File, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp%d", dst, os.Getpid())
	removeAll(tmp)
	if err := os.Mkdir(tmp, 0o755); err != nil {
		return err
	}
	for _, f := range files {
		p := filepath.Join(tmp, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if f.Link != "" {
			if err := os.Symlink(filepath.FromSlash(f.Link), p); err != nil {
				return err
			}
			continue
		}
		if err := r.store.Link(f.Digest, p, f.Executable); err != nil {
			return err
		}
	}
	removeAll(dst)
	return os.Rename(tmp, dst)
}

func hasTag(t *build.Target, tag string) bool {
	for _, x := range t.Tags {
		if x == tag {
			return true
		}
	}
	return false
}
