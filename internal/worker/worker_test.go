package worker

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/fetch"
	"github.com/zoctl/everything/internal/gc"
	"github.com/zoctl/everything/internal/reapi"
	"github.com/zoctl/everything/internal/remote"
	"github.com/zoctl/everything/internal/rpc"
	"github.com/zoctl/everything/internal/run"
	"github.com/zoctl/everything/internal/server"
)

// A rig is everything's server with its Work method played by the
// test: what a worker says, the jobs it's handed and its answers.
type rig struct {
	t      *testing.T
	store  *cas.Store // the server's
	client *remote.Client
	hellos chan *reapi.Hello
	jobs   chan *reapi.Job
	done   chan *reapi.Done
	hangup chan struct{} // a stream that reads it ends

	mu   sync.Mutex
	logs []string
}

func start(t *testing.T) *rig {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the actions here are sh's")
	}
	st, err := cas.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, store: st, hellos: make(chan *reapi.Hello, 16), jobs: make(chan *reapi.Job), done: make(chan *reapi.Done, 1), hangup: make(chan struct{})}
	s := server.New(st, server.Options{})
	s.RPC().Handle(reapi.MethodWork, r.work)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("can't listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- s.RPC().Serve(ctx, l, "", "") }()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	if r.client, err = remote.Dial("grpc://"+l.Addr().String(), rpc.Options{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.client.Close)
	return r
}

func (r *rig) work(st *rpc.ServerStream) error {
	b, err := st.Recv()
	if err != nil {
		return err
	}
	h, err := reapi.UnmarshalHello(b)
	if err != nil {
		return err
	}
	r.hellos <- h
	for {
		select {
		case <-st.Context().Done():
			return nil
		case <-r.hangup:
			return rpc.Errorf(rpc.Unavailable, "going down")
		case j := <-r.jobs:
			if err := st.Send(j.Marshal()); err != nil {
				return err
			}
			if b, err = st.Recv(); err != nil {
				return err
			}
			d, err := reapi.UnmarshalDone(b)
			if err != nil {
				return err
			}
			r.done <- d
		}
	}
}

func (r *rig) logf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.logs = append(r.logs, fmt.Sprintf(format, args...))
}

func (r *rig) logged(text string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range r.logs {
		if strings.Contains(l, text) {
			return true
		}
	}
	return false
}

// worker starts a worker and returns it once it has said hello.
func (r *rig) worker(o Options) (*Worker, *reapi.Hello) {
	r.t.Helper()
	o.Dir, o.NoSandbox, o.Log = r.t.TempDir(), true, r.logf
	w, err := New(r.client, o)
	if err != nil {
		r.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan struct{})
	go func() { defer close(ran); w.Run(ctx) }()
	r.t.Cleanup(func() {
		cancel()
		select {
		case <-ran:
		case <-time.After(10 * time.Second):
			r.t.Error("the worker didn't stop")
		}
		gc.RemoveAll(o.Dir)
	})
	return w, r.hello()
}

func (r *rig) hello() *reapi.Hello {
	r.t.Helper()
	select {
	case h := <-r.hellos:
		return h
	case <-time.After(10 * time.Second):
		r.t.Fatal("no worker said hello")
		return nil
	}
}

func (r *rig) put(b []byte) reapi.Digest {
	r.t.Helper()
	d, err := r.store.Put(b)
	if err != nil {
		r.t.Fatal(err)
	}
	return d
}

// action stores an action of cmd over root on the server.
func (r *rig) action(cmd *reapi.Command, root *reapi.Directory, a reapi.Action) reapi.Digest {
	a.CommandDigest = r.put(cmd.Marshal())
	a.InputRootDigest = r.put(root.Marshal())
	return r.put(a.Marshal())
}

// run hands a job to a worker and returns its answer.
func (r *rig) run(job *reapi.Job) *reapi.Done {
	r.t.Helper()
	select {
	case r.jobs <- job:
	case <-time.After(10 * time.Second):
		r.t.Fatal("no worker took the job")
	}
	select {
	case d := <-r.done:
		if d.ID != job.ID {
			r.t.Errorf("the answer is to %q, not %q", d.ID, job.ID)
		}
		return d
	case <-time.After(30 * time.Second):
		r.t.Fatal("the job didn't finish")
		return nil
	}
}

func sh(script string, outputs ...string) *reapi.Command {
	return &reapi.Command{Arguments: []string{"/bin/sh", "-c", script}, OutputPaths: outputs}
}

func TestHello(t *testing.T) {
	r := start(t)
	_, h := r.worker(Options{Name: "w1", Jobs: 3, Platform: map[string]string{"pool": "big", "ISA": "made-up"}})
	want := &reapi.Hello{Name: "w1", Unsandboxed: true, Platform: reapi.Platform{
		{Name: "ISA", Value: "made-up"}, {Name: "OSFamily", Value: build.OSFamily(runtime.GOOS)}, {Name: "pool", Value: "big"}}}
	// A stream for each action it runs at once, all saying the same.
	for i := 0; i < 3; i++ {
		if i > 0 {
			h = r.hello()
		}
		if !reflect.DeepEqual(h, want) {
			t.Errorf("hello %d = %+v, want %+v", i, h, want)
		}
	}
	select {
	case h := <-r.hellos:
		t.Errorf("a fourth hello: %+v", h)
	case <-time.After(100 * time.Millisecond):
	}

	// Without a name it's the host's, and what it is on its own.
	r = start(t)
	_, h = r.worker(Options{Jobs: 1})
	host, _ := os.Hostname()
	want = &reapi.Hello{Name: host, Unsandboxed: true, Platform: reapi.Platform{
		{Name: "ISA", Value: build.ISA(runtime.GOARCH)}, {Name: "OSFamily", Value: build.OSFamily(runtime.GOOS)}}}
	if !reflect.DeepEqual(h, want) {
		t.Errorf("hello = %+v, want %+v", h, want)
	}
}

// An action's inputs come from the server, and what it makes goes back.
func TestRun(t *testing.T) {
	r := start(t)
	r.worker(Options{Name: "w", Jobs: 1})
	sub := &reapi.Directory{Files: []reapi.FileNode{{Name: "tool", Digest: r.put([]byte("#!/bin/sh\necho tooled\n")), Executable: true}, {Name: "zero", Digest: reapi.DigestOf(nil)}}}
	root := &reapi.Directory{
		Files:       []reapi.FileNode{{Name: "in.txt", Digest: r.put([]byte("hello\n"))}},
		Directories: []reapi.DirectoryNode{{Name: "empty", Digest: reapi.DigestOf(nil)}, {Name: "sub", Digest: r.put(sub.Marshal())}},
		Symlinks:    []reapi.SymlinkNode{{Name: "link", Target: "sub/tool"}},
	}
	cmd := sh(`cat ../in.txt > out.txt && test -d ../empty && test ! -s ../sub/zero && mkdir made && ../link > made/a && echo printed && echo oops >&2`, "out.txt", "made", "never")
	cmd.WorkingDirectory = "wd"
	cmd.Env = []reapi.EnvVar{{Name: "LANG", Value: "C"}}
	d := r.run(&reapi.Job{ID: "j1", Action: r.action(cmd, root, reapi.Action{})})
	if d.Status.Code != rpc.OK || d.Message != "" {
		t.Fatalf("the job: %+v", d)
	}
	res, err := reapi.UnmarshalActionResult(d.Result)
	if err != nil {
		t.Fatal(err)
	}
	read := func(d reapi.Digest) string {
		t.Helper()
		if d.Size == 0 {
			return ""
		}
		b, err := r.store.Read(d)
		if err != nil {
			t.Errorf("the server lacks %s: %v", d, err)
		}
		return string(b)
	}
	if res.ExitCode != 0 || read(res.StdoutDigest) != "printed\n" || read(res.StderrDigest) != "oops\n" {
		t.Errorf("exit %d, stdout %q, stderr %q", res.ExitCode, read(res.StdoutDigest), read(res.StderrDigest))
	}
	if len(res.OutputFiles) != 1 || res.OutputFiles[0].Path != "out.txt" || read(res.OutputFiles[0].Digest) != "hello\n" {
		t.Errorf("output files = %+v", res.OutputFiles)
	}
	if len(res.OutputDirectories) != 1 || res.OutputDirectories[0].Path != "made" {
		t.Fatalf("output directories = %+v", res.OutputDirectories)
	}
	made, err := run.TreeFiles(r.store, res.OutputDirectories[0].Tree)
	if err != nil || len(made) != 1 || made[0].Path != "a" || read(made[0].Digest) != "tooled\n" {
		t.Errorf("the output directory = %+v, %v", made, err)
	}
	if !r.logged(" ran in ") {
		t.Errorf("the log: %q", r.logs)
	}

	// A command that exits non-zero is a result too.
	d = r.run(&reapi.Job{ID: "j2", Action: r.action(sh("echo no; exit 3"), &reapi.Directory{}, reapi.Action{})})
	res, err = reapi.UnmarshalActionResult(d.Result)
	if err != nil || d.Status.Code != rpc.OK || res.ExitCode != 3 || read(res.StdoutDigest) != "no\n" {
		t.Errorf("exit 3: %+v, %+v, %v", d, res, err)
	}
	// The platform's properties are the action's, or else the
	// command's: either can ask for the network.
	for i, where := range []string{"action", "command"} {
		cmd, a := sh("true"), reapi.Action{}
		plat := reapi.Platform{{Name: run.ToolchainsProperty, Value: "zig"}}
		if where == "action" {
			a.Platform = plat
			cmd.Platform = reapi.Platform{{Name: run.ToolchainsProperty, Value: "other"}}
		} else {
			cmd.Platform = plat
		}
		d = r.run(&reapi.Job{ID: fmt.Sprint("p", i), Action: r.action(cmd, &reapi.Directory{}, a)})
		if d.Status.Code != rpc.InvalidArgument || !strings.Contains(d.Status.Message, `toolchain "zig"`) {
			t.Errorf("a platform on the %s: %+v", where, d.Status)
		}
	}
}

// A job that can't run is answered with why, and the next one runs.
func TestRefused(t *testing.T) {
	r := start(t)
	w, _ := r.worker(Options{Name: "w", Jobs: 1, Timeout: 300 * time.Millisecond})
	gone := reapi.DigestOf([]byte("nobody has this"))
	garbage := r.put([]byte{0x0a, 0x7f, 0x01})
	dir := func(d *reapi.Directory) *reapi.Directory { return d }
	deep := &reapi.Directory{}
	for i := 0; i < maxDepth+2; i++ {
		deep = &reapi.Directory{Directories: []reapi.DirectoryNode{{Name: "d", Digest: r.put(deep.Marshal())}}}
	}
	key := fetch.Key(strings.Repeat("0", 64), "", nil, nil)
	tools := func(names string, props ...reapi.Property) reapi.Action {
		return reapi.Action{Platform: append(reapi.Platform{{Name: run.ToolchainsProperty, Value: names}}, props...)}
	}
	archive := r.put([]byte("not the archive the key names"))
	for _, tc := range []struct {
		name string
		job  *reapi.Job
		code int
		want string
	}{
		{"no action", &reapi.Job{Action: gone}, rpc.FailedPrecondition, "fetching the action"},
		{"a broken action", &reapi.Job{Action: garbage}, rpc.InvalidArgument, "the action doesn't decode"},
		{"no command", &reapi.Job{Action: r.put((&reapi.Action{CommandDigest: gone}).Marshal())}, rpc.FailedPrecondition, "fetching the command"},
		{"a broken command", &reapi.Job{Action: r.put((&reapi.Action{CommandDigest: garbage}).Marshal())}, rpc.InvalidArgument, "the command doesn't decode"},
		{"no input root", &reapi.Job{Action: r.put((&reapi.Action{CommandDigest: r.put(sh("true").Marshal()), InputRootDigest: gone}).Marshal())},
			rpc.FailedPrecondition, "fetching the input root"},
		{"a broken input root", &reapi.Job{Action: r.put((&reapi.Action{CommandDigest: r.put(sh("true").Marshal()), InputRootDigest: garbage}).Marshal())},
			rpc.InvalidArgument, "a directory of the input root doesn't decode"},
		{"a file with a slash", &reapi.Job{Action: r.action(sh("true"), dir(&reapi.Directory{Files: []reapi.FileNode{{Name: "a/b", Digest: garbage}}}), reapi.Action{})},
			rpc.InvalidArgument, `a file named "a/b"`},
		{"a directory named ..", &reapi.Job{Action: r.action(sh("true"), dir(&reapi.Directory{Directories: []reapi.DirectoryNode{{Name: ".."}}}), reapi.Action{})},
			rpc.InvalidArgument, `a directory named ".."`},
		{"a symlink with no name", &reapi.Job{Action: r.action(sh("true"), dir(&reapi.Directory{Symlinks: []reapi.SymlinkNode{{Target: "x"}}}), reapi.Action{})},
			rpc.InvalidArgument, `a symlink named ""`},
		{"an absolute symlink", &reapi.Job{Action: r.action(sh("true"), dir(&reapi.Directory{Symlinks: []reapi.SymlinkNode{{Name: "l", Target: "/etc/passwd"}}}), reapi.Action{})},
			rpc.InvalidArgument, "the input root: "},
		{"a symlink out of the root", &reapi.Job{Action: r.action(sh("true"), dir(&reapi.Directory{Symlinks: []reapi.SymlinkNode{{Name: "l", Target: "../x"}}}), reapi.Action{})},
			rpc.InvalidArgument, "the input root: "},
		{"too deep", &reapi.Job{Action: r.action(sh("true"), deep, reapi.Action{})}, rpc.InvalidArgument, fmt.Sprintf("more than %d directories deep", maxDepth)},
		{"a missing input", &reapi.Job{Action: r.action(sh("true"), dir(&reapi.Directory{Files: []reapi.FileNode{{Name: "f", Digest: gone}}}), reapi.Action{})},
			rpc.FailedPrecondition, "fetching the inputs"},
		{"a toolchain without its key", &reapi.Job{Action: r.action(sh("true"), &reapi.Directory{}, tools("zig"))},
			rpc.InvalidArgument, `lists toolchain "zig" and has no toolchain:zig property`},
		{"a key that isn't one", &reapi.Job{Action: r.action(sh("true"), &reapi.Directory{}, tools("zig", reapi.Property{Name: "toolchain:zig", Value: "?"}))},
			rpc.FailedPrecondition, "isn't a toolchain key"},
		{"a toolchain without its archive", &reapi.Job{Action: r.action(sh("true"), &reapi.Directory{}, tools("zig", reapi.Property{Name: "toolchain:zig", Value: key}))},
			rpc.FailedPrecondition, "the server sent no archive for it"},
		{"an archive nobody has", &reapi.Job{Archives: []reapi.Archive{{Name: "zig", Digest: gone}},
			Action: r.action(sh("true"), &reapi.Directory{}, tools("zig", reapi.Property{Name: "toolchain:zig", Value: key}))},
			rpc.FailedPrecondition, gone.Hash},
		{"another archive", &reapi.Job{Archives: []reapi.Archive{{Name: "other", Digest: gone}, {Name: "zig", Digest: archive}},
			Action: r.action(sh("true"), &reapi.Directory{}, tools("zig", reapi.Property{Name: "toolchain:zig", Value: key}))},
			rpc.FailedPrecondition, "its archive has sha256 " + archive.Hash},
		{"no arguments", &reapi.Job{Action: r.action(&reapi.Command{}, &reapi.Directory{}, reapi.Action{})}, rpc.Internal, "the command has no arguments"},
		{"an output outside the root", &reapi.Job{Action: r.action(sh("true", "../out"), &reapi.Directory{}, reapi.Action{})}, rpc.Internal, "outside the input root"},
		{"too slow", &reapi.Job{Action: r.action(sh("echo started; sleep 30"), &reapi.Directory{}, reapi.Action{})}, rpc.DeadlineExceeded, run.ErrTimeout.Error()},
		{"too slow for the worker", &reapi.Job{Action: r.action(sh("echo started; sleep 30"), &reapi.Directory{}, reapi.Action{Timeout: time.Hour})}, rpc.DeadlineExceeded, run.ErrTimeout.Error()},
	} {
		tc.job.ID = tc.name
		d := r.run(tc.job)
		if int(d.Status.Code) != tc.code || !strings.Contains(d.Status.Message, tc.want) || d.Result != nil {
			t.Errorf("%s: %s %q, want %s with %q", tc.name, rpc.CodeName(int(d.Status.Code)), d.Status.Message, rpc.CodeName(tc.code), tc.want)
		}
		if strings.HasPrefix(tc.name, "too slow") && d.Message != "started\n" {
			t.Errorf("%s: what it printed came back as %q", tc.name, d.Message)
		}
	}
	if !r.logged(" failed after ") || !r.logged(run.ErrTimeout.Error()) {
		t.Errorf("the log: %q", r.logs)
	}
	// An action's own limit holds when it's the shorter.
	started := time.Now()
	d := r.run(&reapi.Job{ID: "short", Action: r.action(sh("sleep 30"), &reapi.Directory{}, reapi.Action{Timeout: 50 * time.Millisecond})})
	if d.Status.Code != rpc.DeadlineExceeded || time.Since(started) > 10*time.Second {
		t.Errorf("an action with 50ms: %+v after %s", d.Status, time.Since(started))
	}
	d = r.run(&reapi.Job{ID: "fine", Action: r.action(sh("true"), &reapi.Directory{}, reapi.Action{})})
	if d.Status.Code != rpc.OK || d.Result == nil {
		t.Errorf("the job after them: %+v", d.Status)
	}
	// Nothing of them is left in its sandboxes.
	left, err := os.ReadDir(filepath.Join(w.opts.Dir, "sandbox"))
	if err != nil || len(left) != 0 {
		t.Errorf("left in the sandboxes: %v, %v", left, err)
	}
}

// What an action printed comes back cut to its end.
func TestTail(t *testing.T) {
	r := start(t)
	r.worker(Options{Name: "w", Jobs: 1, Timeout: 2 * time.Second})
	script := `i=0; while [ $i -lt 3000 ]; do echo "line $i padded out to be longer than it needs to be"; i=$((i+1)); done; echo the end; sleep 30`
	d := r.run(&reapi.Job{ID: "loud", Action: r.action(sh(script), &reapi.Directory{}, reapi.Action{})})
	if d.Status.Code != rpc.DeadlineExceeded || len(d.Message) != tail || !strings.HasSuffix(d.Message, "the end\n") {
		t.Errorf("a loud action: %+v, %d bytes of message ending %q", d.Status, len(d.Message), d.Message[max(0, len(d.Message)-20):])
	}
}

// A worker whose server goes away says hello again, to the same one
// when it's back.
func TestReconnect(t *testing.T) {
	r := start(t)
	r.worker(Options{Name: "w", Jobs: 1})
	if d := r.run(&reapi.Job{ID: "before", Action: r.action(sh("true"), &reapi.Directory{}, reapi.Action{})}); d.Status.Code != rpc.OK {
		t.Fatalf("before: %+v", d.Status)
	}
	r.hangup <- struct{}{}
	if h := r.hello(); h.Name != "w" {
		t.Errorf("the second hello = %+v", h)
	}
	if !r.logged("the server went away (going down (UNAVAILABLE)); trying again in 1s") {
		t.Errorf("the log: %q", r.logs)
	}
	if d := r.run(&reapi.Job{ID: "after", Action: r.action(sh("true"), &reapi.Directory{}, reapi.Action{})}); d.Status.Code != rpc.OK {
		t.Errorf("after: %+v", d.Status)
	}
}

func TestNew(t *testing.T) {
	r := start(t)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := New(r.client, Options{Dir: filepath.Join(file, "cache"), NoSandbox: true}); err == nil {
		t.Error("a cache under a file opened")
	}
	w, err := New(r.client, Options{Dir: t.TempDir(), NoSandbox: true})
	if err != nil {
		t.Fatal(err)
	}
	if w.opts.Jobs != runtime.NumCPU() || w.hello.Name == "" {
		t.Errorf("defaults: %d jobs, named %q", w.opts.Jobs, w.hello.Name)
	}
	w.log("nobody hears this")
}

// The modules a client left are laid out as a proxy's, for the
// instance and the go toolchain it left them under and no other.
func TestGoProxy(t *testing.T) {
	r := start(t)
	local, err := cas.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := New(r.client, Options{Dir: t.TempDir(), NoSandbox: true})
	if err != nil {
		t.Fatal(err)
	}
	mod, sum := []byte("module example.com/m\n"), []byte("example.com/dep v1.0.0 h1:x\n")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	leave := func(instance, toolchain string, tree *reapi.Tree, at string) {
		t.Helper()
		d, err := local.Put(tree.Marshal())
		if err != nil {
			t.Fatal(err)
		}
		c := r.client.Instance(instance)
		if err := c.Upload(ctx, local, []reapi.Digest{d}); err != nil {
			t.Fatal(err)
		}
		res := &reapi.ActionResult{OutputDirectories: []reapi.OutputDirectory{{Path: at, Tree: d}}}
		if err := c.PutActionResult(ctx, run.ModulesKey(toolchain, mod, sum), res); err != nil {
			t.Fatal(err)
		}
	}
	blob := func(s string) reapi.Digest {
		t.Helper()
		d, err := local.Put([]byte(s))
		if err != nil {
			t.Fatal(err)
		}
		if err := r.client.Upload(ctx, local, []reapi.Digest{d}); err != nil {
			t.Fatal(err)
		}
		return d
	}
	at := &reapi.Directory{
		Files:    []reapi.FileNode{{Name: "v1.0.0.mod", Digest: blob("module example.com/dep\n")}, {Name: "v1.0.0.zip", Digest: blob("a zip")}, {Name: "empty", Digest: reapi.DigestOf(nil)}},
		Symlinks: []reapi.SymlinkNode{{Name: "v1.0.0.info", Target: "/etc/passwd"}},
	}
	tree := func(name string, leaf *reapi.Directory) *reapi.Tree {
		return &reapi.Tree{Root: &reapi.Directory{Directories: []reapi.DirectoryNode{{Name: name, Digest: reapi.DigestOf(leaf.Marshal())}}}, Children: []*reapi.Directory{leaf}}
	}

	// Nothing left: no directory, and no error.
	none := func(what, instance, toolchain string) {
		t.Helper()
		dir, done, err := w.goProxy(instance, toolchain)(ctx, mod, sum)
		if dir != "" || done != nil || err != nil {
			t.Errorf("%s: %q, %v", what, dir, err)
		}
	}
	none("before anything's left", "inst", "go-a")
	leave("inst", "go-a", tree("@v", at), run.ModulesPath)
	none("another instance", "other", "go-a")
	none("no instance", "", "go-a")
	none("another toolchain", "inst", "go-b")
	leave("inst", "go-c", tree("@v", at), "elsewhere")
	none("a result without the directory", "inst", "go-c")
	if dir, _, err := w.goProxy("inst", "go-a")(ctx, []byte("module example.com/other\n"), sum); dir != "" || err != nil {
		t.Errorf("another go.mod: %q, %v", dir, err)
	}

	dir, done, err := w.goProxy("inst", "go-a")(ctx, mod, sum)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dir, filepath.Join(w.opts.Dir, "tmp")+string(filepath.Separator)) {
		t.Errorf("the proxy is at %s", dir)
	}
	var got []string
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			b, _ := os.ReadFile(p)
			got = append(got, filepath.ToSlash(rel)+"="+string(b))
		}
		return err
	})
	// The symlink isn't there: a proxy has none.
	want := []string{"@v/empty=", "@v/v1.0.0.mod=module example.com/dep\n", "@v/v1.0.0.zip=a zip"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the proxy's files = %q, want %q", got, want)
	}
	// Each call has a directory of its own, gone when it's done with.
	second, done2, err := w.goProxy("inst", "go-a")(ctx, mod, sum)
	if err != nil || second == dir {
		t.Errorf("a second proxy: %q, %v", second, err)
	}
	done()
	done2()
	for _, d := range []string{dir, second} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", d, err)
		}
	}

	// Names that would leave the directory are refused, and nothing's
	// left of the attempt.
	for i, name := range []string{"..", ".", `a\b`} {
		tc := fmt.Sprint("go-bad", i)
		leave("inst", tc, tree(name, at), run.ModulesPath)
		dir, _, err := w.goProxy("inst", tc)(ctx, mod, sum)
		if err == nil || dir != "" || !strings.Contains(err.Error(), "they have a file named") {
			t.Errorf("a directory named %q: %q, %v", name, dir, err)
		}
	}
	if left, _ := os.ReadDir(filepath.Join(w.opts.Dir, "tmp")); len(left) != 0 {
		t.Errorf("%d entries left in tmp", len(left))
	}
	// A server that isn't there is an error, which sends go to the
	// network.
	r.client.Close()
	away, err := remote.Dial("grpc://127.0.0.1:1", rpc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer away.Close()
	w.client = away
	if dir, _, err := w.goProxy("inst", "go-a")(ctx, mod, sum); err == nil || dir != "" {
		t.Errorf("with no server: %q, %v", dir, err)
	}
}

// A system toolchain is the worker's own tools, and a worker gives an
// action only the ones it was started with.
func TestSystem(t *testing.T) {
	r := start(t)
	host := t.TempDir()
	bin := filepath.Join(host, "sdk", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "tool"), []byte("#!/bin/sh\necho tool 1.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(host, "sdk2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(host, "sdk", "out")); err != nil {
		t.Fatal(err)
	}
	r.worker(Options{Name: "w", Jobs: 1, System: []string{filepath.Join(host, "sdk")}})
	key := func(k fetch.SystemKey) reapi.Action {
		k.Probe = "tool --version"
		return reapi.Action{Platform: reapi.Platform{
			{Name: run.ToolchainProperty + "sdk", Value: k.String()},
			{Name: run.ToolchainsProperty, Value: "sdk"},
		}}
	}
	cmd := sh("tool > out.txt", "out.txt")
	cmd.Env = []reapi.EnvVar{{Name: "PATH", Value: run.SystemPath}}
	d := r.run(&reapi.Job{ID: "ok", Action: r.action(cmd, &reapi.Directory{}, key(fetch.SystemKey{Version: "tool 1.0", Path: []string{bin}}))})
	res, err := reapi.UnmarshalActionResult(d.Result)
	if err != nil || d.Status.Code != rpc.OK || res.ExitCode != 0 || len(res.OutputFiles) != 1 {
		t.Fatalf("a system toolchain the worker has: %+v, %+v, %v", d.Status, res, err)
	}
	if b, err := r.store.Read(res.OutputFiles[0].Digest); err != nil || string(b) != "tool 1.0\n" {
		t.Errorf("out.txt = %q, %v", b, err)
	}
	for _, tc := range []struct {
		name string
		key  fetch.SystemKey
		want string
	}{
		{"another version", fetch.SystemKey{Version: "tool 2.0", Path: []string{bin}}, `this machine has "tool 1.0", not version "tool 2.0"`},
		{"a path outside -system", fetch.SystemKey{Version: "tool 1.0", Path: []string{bin}, Read: []string{outside}}, "which isn't in this worker's -system"},
		{"a link out of -system", fetch.SystemKey{Version: "tool 1.0", Path: []string{bin}, Read: []string{filepath.Join(host, "sdk", "out")}}, "which isn't in this worker's -system"},
		{"a sibling of -system", fetch.SystemKey{Version: "tool 1.0", Path: []string{bin}, Read: []string{filepath.Join(host, "sdk2")}}, "which isn't in this worker's -system"},
		{"a path it hasn't got", fetch.SystemKey{Version: "tool 1.0", Path: []string{filepath.Join(host, "sdk", "gone")}}, "this worker has no"},
		{"the per-user directories", fetch.SystemKey{Version: "tool 1.0", Path: []string{bin}, UserTemp: true}, "only with -user-temp"},
	} {
		d := r.run(&reapi.Job{ID: tc.name, Action: r.action(cmd, &reapi.Directory{}, key(tc.key))})
		if d.Status.Code != rpc.FailedPrecondition || !strings.Contains(d.Status.Message, tc.want) {
			t.Errorf("%s: %+v, want %q", tc.name, d.Status, tc.want)
		}
	}
}

// Without -system a worker runs no system toolchain at all.
func TestNoSystem(t *testing.T) {
	r := start(t)
	r.worker(Options{Name: "w", Jobs: 1})
	a := reapi.Action{Platform: reapi.Platform{
		{Name: run.ToolchainProperty + "sdk", Value: fetch.SystemKey{Version: "1", Probe: "echo 1"}.String()},
		{Name: run.ToolchainsProperty, Value: "sdk"},
	}}
	d := r.run(&reapi.Job{ID: "none", Action: r.action(sh("true"), &reapi.Directory{}, a)})
	if d.Status.Code != rpc.FailedPrecondition || !strings.Contains(d.Status.Message, "-system names the paths they may use") {
		t.Errorf("a system toolchain on a worker without -system: %+v", d.Status)
	}
}
