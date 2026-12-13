// Package run builds and tests targets. Each target with a cmd is one
// action: sh -c cmd in its package's directory of an input root holding
// only what it declares, cached by its REAPI action digest in a local
// store. Actions run in parallel as the graph allows, each in an OS
// sandbox without the network, with the system's /usr/bin and /bin and
// the toolchains it names, and none of the host's environment.
package run

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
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
}

// SystemPath is PATH in every action's key. The toolchains' directories
// go in front of it when the action runs; their keys are in its
// platform.
const SystemPath = "/usr/bin:/bin:/usr/sbin:/sbin"

// NetworkTag on a target lets its action use the network.
const NetworkTag = "requires-network"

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
		case t.Cmd == "" && len(t.Outs) == 0:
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
	if !opts.NoSandbox && len(p.order) > 0 {
		if err := sandbox.Check(sandboxes); err != nil {
			return nil, fmt.Errorf("can't sandbox actions here (%v); -sandbox=false runs them without it, and without caching what they make", err)
		}
	}
	f := opts.Fetcher
	if f == nil {
		f = &fetch.Fetcher{Dir: opts.Store.Dir()}
	}
	tools, err := f.All(ctx, w, g, roots)
	if err != nil {
		return nil, err
	}
	r := &runner{store: opts.Store, sandboxes: sandboxes, sources: map[string]file{}, tools: tools, noSandbox: opts.NoSandbox}
	jobs := opts.Jobs
	if jobs <= 0 {
		jobs = runtime.NumCPU()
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
			ev := r.execute(ctx, n)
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
	}
	return outs, nil
}

// runner runs actions in sandboxes on this machine.
type runner struct {
	store     *cas.Store
	sandboxes string
	tools     *fetch.Tools
	noSandbox bool

	mu      sync.Mutex
	sources map[string]file // by absolute path, path unset
}

// source stores a source file and returns its content.
func (r *runner) source(abs string) (file, error) {
	r.mu.Lock()
	f, ok := r.sources[abs]
	r.mu.Unlock()
	if ok {
		return f, nil
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return file{}, err
	}
	if !fi.Mode().IsRegular() {
		return file{}, fmt.Errorf("%s isn't a regular file", abs)
	}
	d, err := r.store.PutFile(abs)
	if err != nil {
		return file{}, err
	}
	f = file{digest: d, executable: fi.Mode()&0o111 != 0}
	r.mu.Lock()
	r.sources[abs] = f
	r.mu.Unlock()
	return f, nil
}

// execute runs n, or finds its result in the cache.
func (r *runner) execute(ctx context.Context, n *node) Event {
	ev := Event{Label: n.t.Label, Test: n.t.Test, Status: Failed}
	files := make([]file, 0, len(n.in))
	for _, in := range n.in {
		var f file
		if in.from != nil {
			of := in.from.result[in.path]
			f = file{digest: of.Digest, executable: of.Executable}
		} else {
			var err error
			if f, err = r.source(in.src); err != nil {
				ev.Err = err
				return ev
			}
		}
		f.path = in.path
		files = append(files, f)
	}
	cmd := n.command(r.tools)
	key, err := r.key(cmd, files, n.dir)
	if err != nil {
		ev.Err = err
		return ev
	}
	if res, err := r.store.Action(key); err == nil && res != nil && r.complete(res) {
		n.setResult(res)
		ev.Status = Cached
		return ev
	}
	start := time.Now()
	res, out, err := r.local(ctx, n, cmd, files)
	ev.Duration = time.Since(start)
	ev.Output = out
	switch {
	case err != nil:
		ev.Err = err
	case res.ExitCode != 0:
		ev.Err = fmt.Errorf("exit status %d", res.ExitCode)
	default:
		if !r.noSandbox {
			if err := r.store.PutAction(key, res); err != nil {
				ev.Err = err
				return ev
			}
		}
		n.setResult(res)
		ev.Status, ev.Output = Ran, nil
	}
	return ev
}

// key stores the action's input root, command and action, and returns
// the action's digest.
func (r *runner) key(cmd *reapi.Command, files []file, dir string) (reapi.Digest, error) {
	root, err := buildTree(r.store, files, []string{dir})
	if err != nil {
		return reapi.Digest{}, err
	}
	cd, err := r.store.Put(cmd.Marshal())
	if err != nil {
		return reapi.Digest{}, err
	}
	return r.store.Put((&reapi.Action{CommandDigest: cd, InputRootDigest: root}).Marshal())
}

// complete reports whether every output of a cached result is still in
// the store.
func (r *runner) complete(res *reapi.ActionResult) bool {
	for _, f := range res.OutputFiles {
		if !r.store.Has(f.Digest) {
			return false
		}
	}
	return true
}

func (n *node) setResult(res *reapi.ActionResult) {
	n.result = map[string]reapi.OutputFile{}
	for _, f := range res.OutputFiles {
		n.result[path.Join(n.dir, f.Path)] = f
	}
}

// local runs cmd in a fresh sandbox holding files, and stores what it
// makes. The output is its stdout and stderr as they came.
func (r *runner) local(ctx context.Context, n *node, cmd *reapi.Command, files []file) (*reapi.ActionResult, []byte, error) {
	box, err := os.MkdirTemp(r.sandboxes, "a")
	if err != nil {
		return nil, nil, err
	}
	defer removeAll(box)
	root, tmp, home := filepath.Join(box, "root"), filepath.Join(box, "tmp"), filepath.Join(box, "home")
	for _, d := range []string{tmp, home} {
		if err := os.Mkdir(d, 0o755); err != nil {
			return nil, nil, err
		}
	}
	for _, f := range files {
		dst := filepath.Join(root, filepath.FromSlash(f.path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, nil, err
		}
		if err := r.store.Link(f.digest, dst, f.executable); err != nil {
			return nil, nil, err
		}
	}
	wd := filepath.Join(root, filepath.FromSlash(cmd.WorkingDirectory))
	for _, o := range cmd.OutputPaths {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(wd, filepath.FromSlash(o))), 0o755); err != nil {
			return nil, nil, err
		}
	}
	if err := os.MkdirAll(wd, 0o755); err != nil {
		return nil, nil, err
	}

	spec := sandbox.Spec{Args: cmd.Arguments, Dir: wd, Writable: []string{box}, Network: hasTag(n.t, NetworkTag)}
	// Besides the key's environment: where the toolchains are, their
	// caches, and a home and temporary directory of its own.
	var dirs []string
	for _, name := range n.t.Toolchains {
		tc := r.tools.Toolchains[name]
		r.tools.Use(tc)
		dirs = append(dirs, tc.Dirs...)
		spec.Readable = append(spec.Readable, tc.Dir)
		if len(tc.Caches) > 0 {
			spec.Writable = append(spec.Writable, tc.CacheDir())
		}
		spec.Env = append(spec.Env, r.tools.Env(tc)...)
		if name == "go" && r.tools.GoModCache != "" {
			if err := os.MkdirAll(r.tools.GoModCache, 0o755); err != nil {
				return nil, nil, err
			}
			spec.Readable = append(spec.Readable, r.tools.GoModCache)
		}
	}
	spec.Env = append(spec.Env, "HOME="+home, "TMPDIR="+tmp)
	for _, v := range cmd.Env {
		if v.Name == "PATH" && len(dirs) > 0 {
			v.Value = strings.Join(dirs, string(os.PathListSeparator)) + string(os.PathListSeparator) + v.Value
		}
		spec.Env = append(spec.Env, v.Name+"="+v.Value)
	}
	var c *exec.Cmd
	if r.noSandbox {
		c = sandbox.Direct(ctx, spec)
	} else if c, err = sandbox.Command(ctx, spec); err != nil {
		return nil, nil, err
	}
	var stdout, stderr bytes.Buffer
	all := &lockedBuffer{}
	c.Stdout = multi{&stdout, all}
	c.Stderr = multi{&stderr, all}
	err = c.Run()
	res := &reapi.ActionResult{}
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return nil, all.Bytes(), ctx.Err()
	case errors.As(err, &exit):
		res.ExitCode = int32(exit.ExitCode()) // -1 when a signal stopped it
	case err != nil:
		return nil, all.Bytes(), err
	}
	for _, b := range []struct {
		buf *bytes.Buffer
		d   *reapi.Digest
	}{{&stdout, &res.StdoutDigest}, {&stderr, &res.StderrDigest}} {
		if b.buf.Len() > 0 {
			if *b.d, err = r.store.Put(b.buf.Bytes()); err != nil {
				return nil, all.Bytes(), err
			}
		}
	}
	if res.ExitCode != 0 {
		return res, all.Bytes(), nil
	}
	for _, o := range cmd.OutputPaths {
		p := filepath.Join(wd, filepath.FromSlash(o))
		fi, err := os.Lstat(p)
		if err != nil {
			return nil, all.Bytes(), fmt.Errorf("it didn't make %s", o)
		}
		if !fi.Mode().IsRegular() {
			return nil, all.Bytes(), fmt.Errorf("%s isn't a regular file", o)
		}
		d, err := r.store.PutFile(p)
		if err != nil {
			return nil, all.Bytes(), err
		}
		res.OutputFiles = append(res.OutputFiles, reapi.OutputFile{Path: o, Digest: d, Executable: fi.Mode()&0o111 != 0})
	}
	return res, all.Bytes(), nil
}

// place puts an out at dst, replacing what's there.
func (r *runner) place(f reapi.OutputFile, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp%d", dst, os.Getpid())
	os.Remove(tmp)
	if err := r.store.Link(f.Digest, tmp, f.Executable); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// removeAll removes a sandbox, even one whose command left read-only
// directories behind.
func removeAll(dir string) { fetch.RemoveAll(dir) }

func hasTag(t *build.Target, tag string) bool {
	for _, x := range t.Tags {
		if x == tag {
			return true
		}
	}
	return false
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Bytes()
}

// multi writes to each writer; unlike io.MultiWriter it's two named
// fields, enough for stdout and stderr.
type multi struct {
	a *bytes.Buffer
	b *lockedBuffer
}

func (m multi) Write(p []byte) (int, error) {
	m.a.Write(p)
	return m.b.Write(p)
}
