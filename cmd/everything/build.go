package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/fetch"
	"github.com/zoctl/everything/internal/gc"
	exec "github.com/zoctl/everything/internal/run"
)

// stateDir is the workspace's own directory for what builds leave.
const stateDir = ".everything"

// cacheDir is $EVERYTHING_CACHE, else the dir of the workspace's cache
// block c, else everything in the user cache directory: one cache for
// every workspace, so repos shared between them build once.
func cacheDir(c *build.Cache) (string, error) {
	if d := os.Getenv("EVERYTHING_CACHE"); d != "" {
		return filepath.Abs(d)
	}
	if c != nil && c.Dir != "" {
		return c.Dir, nil
	}
	d, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "everything"), nil
}

// tally counts how actions and tests ended.
type tally struct {
	ran, cached, failed, skipped     int
	passed, tfailed, tskipped, total int
	remote                           int // ran on the server, or came from its cache
}

func (a *app) build(args []string, test bool) int {
	name, help := "build", `Runs the actions the patterns' targets need: each target with a cmd,
from the cache when its inputs, command and env haven't changed. Tests
don't run. The targets' outs go under the workspace's .everything/out,
and their paths are printed.`
	if test {
		name, help = "test", `Builds what the patterns' targets need, then runs the tests among them.
A test passes when its cmd exits 0; one that passed stays passed until
its inputs change.`
	}
	help += `

Actions run in an OS sandbox (sandbox-exec on macOS, namespaces on
Linux) without the network, with /usr/bin, /bin and the toolchains they
name on PATH, and nothing from the environment. Toolchains and Go
modules are fetched first, as everything fetch does.

With a remote server, from -remote-cache, $EVERYTHING_REMOTE_CACHE or
the workspace's remote block, results come from its cache and what runs
here is added to it; toolchains and modules are then fetched when the
first action runs here. With -remote-exec, $EVERYTHING_REMOTE_EXEC or the
block's exec, the actions run on its workers, all but those tagged
local. everything serve is such a server.`
	fs := a.flags(name, "[-j n] [-k] [-sandbox=false] [-remote-cache url] [-remote-exec url] patterns", help)
	jobs := fs.Int("j", 0, "actions at once (default one per CPU)")
	keep := fs.Bool("k", false, "keep going after a failed action, running what doesn't need it")
	box := fs.Bool("sandbox", true, "run actions in the OS sandbox; without it nothing they make is cached")
	rf := addRemoteFlags(fs)
	pats, err := parse(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(pats) == 0 {
		fs.Usage()
		return 2
	}
	w, g, ok := a.load()
	if !ok {
		return 1
	}
	roots, err := a.resolve(w, g, pats)
	if err != nil {
		return a.fail(err)
	}
	dir, err := cacheDir(a.cache)
	if err != nil {
		return a.fail(err)
	}
	store, err := cas.Open(dir)
	if err != nil {
		return a.fail(err)
	}
	defer a.autoGC(dir)
	state := filepath.Join(w.Root, stateDir)
	if err := os.MkdirAll(state, 0o755); err != nil {
		return a.fail(err)
	}
	// Nothing in it belongs in version control.
	if err := os.WriteFile(filepath.Join(state, ".gitignore"), []byte("*\n"), 0o644); err != nil {
		return a.fail(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rs, err := a.remote(ctx, w, rf)
	if err != nil {
		return a.fail(err)
	}
	defer rs.close()
	var n tally
	opts := exec.Options{
		Store:     store,
		Out:       filepath.Join(state, "out"),
		Jobs:      *jobs,
		KeepGoing: *keep,
		Test:      test,
		Fetcher:   a.fetcher(dir),
		NoSandbox: !*box,
		Report:    func(ev exec.Event) { a.report(&n, ev) },
		Warn: func(format string, args ...any) {
			fmt.Fprintf(a.stderr, "everything: warning: "+format+"\n", args...)
		},
	}
	if rs != nil {
		// A nil *remote.Client in the interface wouldn't be nil.
		opts.Remote, opts.Execute, opts.NoUpload = rs.client, rs.execute, rs.noUpload
	}
	outs, err := exec.Run(ctx, w, g, roots, opts)
	if err != nil {
		return a.fail(err)
	}
	cwd, err := filepath.EvalSymlinks(a.cwd)
	if err != nil {
		cwd = a.cwd
	}
	for _, o := range outs {
		// Relative when under the working directory, else absolute.
		if r, err := filepath.Rel(cwd, o); err == nil && !strings.HasPrefix(r, "..") {
			o = r
		}
		fmt.Fprintln(a.stdout, o)
	}
	fmt.Fprintln(a.stderr, n.summary(test))
	if n.failed+n.skipped+n.tfailed+n.tskipped > 0 {
		return 1
	}
	return 0
}

// goReleases is the index go versions are picked from, "" for go.dev's.
var goReleases = ""

func (a *app) fetcher(dir string) *fetch.Fetcher {
	if err := gc.Tag(dir); err != nil {
		fmt.Fprintln(a.stderr, "everything: warning:", err)
	}
	return &fetch.Fetcher{Dir: dir, GoReleases: goReleases, Log: func(format string, args ...any) {
		fmt.Fprintf(a.stderr, format+"\n", args...)
	}}
}

func (a *app) fetch(args []string) int {
	fs := a.flags("fetch", "[-sandbox=false] patterns", `Fetches what the patterns' targets need from the network, which their
actions don't get: the toolchain archives they name, checked against
their sha256, with the install of those that have one run, and the
modules in their go_module targets' go.sum, with go mod download. build
and test do it too; fetch lets the network go first, say before going
offline. A system toolchain is probed, and what that printed is shown.`)
	box := fs.Bool("sandbox", true, "run a toolchain's install and a system one's probe in the OS sandbox")
	pats, err := parse(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(pats) == 0 {
		fs.Usage()
		return 2
	}
	w, g, ok := a.load()
	if !ok {
		return 1
	}
	roots, err := a.resolve(w, g, pats)
	if err != nil {
		return a.fail(err)
	}
	dir, err := cacheDir(a.cache)
	if err != nil {
		return a.fail(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	defer a.autoGC(dir)
	f := a.fetcher(dir)
	f.NoSandbox = !*box
	tools, err := f.All(ctx, w, g, roots)
	if err != nil {
		return a.fail(err)
	}
	var names []string
	for n := range tools.Toolchains {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		tc := tools.Toolchains[n]
		if tc.System {
			// What its probe printed, on a line.
			fmt.Fprintf(a.stdout, "%s system: %s\n", n, strings.Join(strings.Fields(tc.Probed), " "))
			continue
		}
		fmt.Fprintf(a.stdout, "%s %s\n", n, tc.Root)
	}
	return 0
}

// report prints how an action ended: tests on stdout, a build action on
// stderr when it ran or failed.
func (a *app) report(n *tally, ev exec.Event) {
	if ev.Remote && ev.Status != exec.Skipped {
		n.remote++
	}
	if ev.Test {
		n.total++
		word := "PASS"
		switch ev.Status {
		case exec.Ran, exec.Cached:
			n.passed++
		case exec.Failed:
			n.tfailed++
			word = "FAIL"
		case exec.Skipped:
			n.tskipped++
			word = "SKIP"
		}
		fmt.Fprintf(a.stdout, "%-6s %s%s\n", word, ev.Label, a.detail(ev))
		a.output(a.stdout, ev)
		return
	}
	switch ev.Status {
	case exec.Ran:
		n.ran++
		fmt.Fprintf(a.stderr, "%-6s %s%s\n", "built", ev.Label, a.detail(ev))
	case exec.Cached:
		n.cached++
	case exec.Failed:
		n.failed++
		fmt.Fprintf(a.stderr, "%-6s %s%s\n", "FAILED", ev.Label, a.detail(ev))
		a.output(a.stderr, ev)
	case exec.Skipped:
		n.skipped++
	}
}

func (a *app) detail(ev exec.Event) string {
	where := ""
	if ev.Remote {
		where = " remote"
	}
	switch {
	case ev.Status == exec.Cached && ev.Remote:
		return " (remote cache)"
	case ev.Status == exec.Cached:
		return " (cached)"
	case ev.Status == exec.Skipped:
		return " (not run: what it needs failed)"
	case ev.Err != nil:
		return fmt.Sprintf(" %s%s: %v", ev.Duration.Round(time.Millisecond), where, ev.Err)
	}
	return " " + ev.Duration.Round(time.Millisecond).String() + where
}

func (a *app) output(w interface{ Write([]byte) (int, error) }, ev exec.Event) {
	if len(ev.Output) == 0 {
		return
	}
	w.Write(ev.Output)
	if !strings.HasSuffix(string(ev.Output), "\n") {
		fmt.Fprintln(w)
	}
}

func (n *tally) summary(test bool) string {
	actions := n.ran + n.cached + n.failed + n.skipped
	s := fmt.Sprintf("everything: %d %s", actions, plural(actions, "action"))
	if actions > 0 {
		s += fmt.Sprintf(": %d ran, %d cached", n.ran, n.cached)
		if n.failed > 0 {
			s += fmt.Sprintf(", %d failed", n.failed)
		}
		if n.skipped > 0 {
			s += fmt.Sprintf(", %d not run", n.skipped)
		}
	}
	if test {
		s += fmt.Sprintf("; %d %s: %d passed", n.total, plural(n.total, "test"), n.passed)
		if n.tfailed > 0 {
			s += fmt.Sprintf(", %d failed", n.tfailed)
		}
		if n.tskipped > 0 {
			s += fmt.Sprintf(", %d not run", n.tskipped)
		}
	}
	if n.remote > 0 {
		// Ran on the server, or came from its cache.
		s += fmt.Sprintf("; %d remote", n.remote)
	}
	return s
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

func (a *app) clean(args []string) int {
	fs := a.flags("clean", "[-cache]", "Removes the workspace's .everything: the outs builds put there.")
	all := fs.Bool("cache", false, "remove the cache too, which every workspace shares (everything gc trims it instead)")
	rest, err := parse(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(rest) > 0 {
		fs.Usage()
		return 2
	}
	root, ok := a.root(false)
	if !ok {
		return 1
	}
	dirs := []string{filepath.Join(root, stateDir)}
	if *all {
		if !a.cacheOK() {
			return 1
		}
		d, err := cacheDir(a.cache)
		if err != nil {
			return a.fail(err)
		}
		dirs = append(dirs, d)
	}
	for _, d := range dirs {
		if err := fetch.RemoveAll(d); err != nil {
			return a.fail(err)
		}
	}
	return 0
}
