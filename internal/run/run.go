// Package run builds and tests targets. Each target with a cmd is one
// action: sh -c cmd in its package's directory of an input root holding
// only what it declares, cached by its REAPI action digest in a local
// store. Actions run in parallel as the graph allows.
package run

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/graph"
	"github.com/zoctl/everything/internal/label"
	"github.com/zoctl/everything/internal/reapi"
)

// Options say how to run.
type Options struct {
	Store     *cas.Store
	Out       string // where the roots' outs go, laid out like an input root
	Jobs      int    // actions at once; 0 for one per CPU
	KeepGoing bool   // after a failed action, run what doesn't need it
	Test      bool   // run the tests among the roots too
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

// PassEnv are the variables actions get from the environment besides
// PATH, outside the cache key: where things are and who's running, not
// what gets made.
var PassEnv = []string{
	"HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "TERM",
	"GOCACHE", "GOMODCACHE", "GOPATH", "GOENV", "GOPROXY", "GOPRIVATE", "GONOPROXY", "GONOSUMDB",
}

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
	r := &runner{store: opts.Store, sandboxes: sandboxes, sources: map[string]file{}}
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
	cmd := n.command()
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
	res, out, err := r.local(ctx, cmd, files)
	ev.Duration = time.Since(start)
	ev.Output = out
	switch {
	case err != nil:
		ev.Err = err
	case res.ExitCode != 0:
		ev.Err = fmt.Errorf("exit status %d", res.ExitCode)
	default:
		if err := r.store.PutAction(key, res); err != nil {
			ev.Err = err
			return ev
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
func (r *runner) local(ctx context.Context, cmd *reapi.Command, files []file) (*reapi.ActionResult, []byte, error) {
	box, err := os.MkdirTemp(r.sandboxes, "a")
	if err != nil {
		return nil, nil, err
	}
	defer removeAll(box)
	root, tmp := filepath.Join(box, "root"), filepath.Join(box, "tmp")
	if err := os.Mkdir(tmp, 0o755); err != nil {
		return nil, nil, err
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

	c := exec.CommandContext(ctx, cmd.Arguments[0], cmd.Arguments[1:]...)
	c.Dir = wd
	for _, k := range PassEnv {
		if v, ok := os.LookupEnv(k); ok {
			c.Env = append(c.Env, k+"="+v)
		}
	}
	c.Env = append(c.Env, "TMPDIR="+tmp)
	for _, v := range cmd.Env {
		c.Env = append(c.Env, v.Name+"="+v.Value)
	}
	var stdout, stderr bytes.Buffer
	all := &lockedBuffer{}
	c.Stdout = multi{&stdout, all}
	c.Stderr = multi{&stderr, all}
	// The command's children go with it when it's stopped.
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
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
func removeAll(dir string) {
	if os.RemoveAll(dir) == nil {
		return
	}
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			os.Chmod(p, 0o755)
		}
		return nil
	})
	os.RemoveAll(dir)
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
