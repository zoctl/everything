package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"syscall"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/gen"
)

func (a *app) init(args []string) int {
	fs := a.flags("init", "[dir]", `Writes an everything.hcl in dir (the working directory without one):
required_version for this everything's minor version, a cache block
with the default limits, there to be changed, and a go toolchain at the
newest Go release when the repo has Go code, its sums in
everything.hcl.lock. Every other command does the same at the root of a
Git repository without one.`)
	rest, err := parse(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(rest) > 1 {
		fs.Usage()
		return 2
	}
	dir := a.cwd
	if len(rest) == 1 {
		dir = abs(a.cwd, rest[0])
	}
	if fileExists(filepath.Join(dir, build.ConfigFile)) {
		return a.fail(fmt.Errorf("%s already has an %s", dir, build.ConfigFile))
	}
	if err := a.initConfig(dir); err != nil {
		return a.fail(err)
	}
	return 0
}

// initConfig writes dir's everything.hcl with the cache's default
// limits and what its targets need: a go toolchain at the newest Go
// release when they use one, and the lock with its sums. Without the
// network the toolchain block has no version, and fetching picks one.
func (a *app) initConfig(dir string) error {
	file := filepath.Join(dir, build.ConfigFile)
	if err := writeNew(file, gen.Config(nil)); err != nil {
		return err
	}
	// The cache is this file's now, not that of a workspace around it.
	a.useCache(dir)
	// Load what's there to see the toolchains its targets name.
	w, _ := build.LoadWith(dir, a.inferrer())
	needs := false
	for _, t := range w.Targets {
		for _, n := range t.Toolchains {
			needs = needs || n == "go" && w.Toolchains[n] == nil
		}
	}
	if !needs {
		fmt.Fprintf(a.stderr, "everything: wrote %s\n", file)
		return nil
	}
	cache, err := cacheDir(a.cache)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	f := a.fetcher(cache)
	version, err := f.LatestGo(ctx)
	if err != nil {
		fmt.Fprintf(a.stderr, "everything: warning: no go version picked (%v); the first build picks one\n", err)
	}
	if err := os.WriteFile(file, gen.Config(map[string]string{"go": version}), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(a.stderr, "everything: wrote %s\n", file)
	if version == "" {
		return nil
	}
	w, diags := build.LoadConfig(dir)
	if diags.HasErrors() {
		a.printDiags(w, diags)
		return fmt.Errorf("can't load the %s it wrote", build.ConfigFile)
	}
	return f.Lock(ctx, w, false)
}

func (a *app) lock(args []string) int {
	fs := a.flags("lock", "[-upgrade]", `Picks what the toolchains in everything.hcl without a sha256 of their own
need and writes it to everything.hcl.lock: for go, the newest stable
release its version allows and go.dev's sums of its archives; for any
other, the sha256 of this platform's archive, which it fetches. What the
lock has already stays, unless -upgrade. build, test and fetch pick what
they need the same way. The lock also holds the commit each git repo's
ref was at when it was first loaded. It prints each toolchain's version
and each git repo's commit.`)
	upgrade := fs.Bool("upgrade", false, "pick everything again: the newest go versions allowed, other archives summed again, git repos' refs resolved again")
	rest, err := parse(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(rest) > 0 {
		fs.Usage()
		return 2
	}
	root, ok := a.root(true)
	if !ok {
		return 1
	}
	build.UpgradeRepos = *upgrade
	w, diags := build.LoadConfig(root)
	build.UpgradeRepos = false
	if diags.HasErrors() {
		a.printDiags(w, diags)
		return 1
	}
	cache, err := cacheDir(a.cache)
	if err != nil {
		return a.fail(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	defer a.autoGC(cache)
	if err := a.fetcher(cache).Lock(ctx, w, *upgrade); err != nil {
		return a.fail(err)
	}
	var names []string
	for n := range w.Toolchains {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		v := w.Toolchains[n].Version
		switch {
		case w.Toolchains[n].System:
			v = "system" // whatever each machine's probe prints
		case v == "":
			v = "-"
		}
		fmt.Fprintf(a.stdout, "%s %s\n", n, v)
	}
	for _, r := range w.Repos {
		if r.Git != nil {
			fmt.Fprintf(a.stdout, "@%s %s\n", r.Name, r.Git.Commit)
		}
	}
	return 0
}

// inferrer is the loader's Inferrer, with the scan cache when there's a
// cache directory.
func (a *app) inferrer() build.Inferrer {
	if dir, err := cacheDir(a.cache); err == nil {
		return gen.CachedInfer(dir)
	}
	return gen.Infer
}

// gitRoot returns the nearest directory at or above dir with a .git.
func gitRoot(dir string) (string, bool) {
	for d := dir; ; {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d, true
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", false
		}
		d = parent
	}
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// writeNew writes a file that mustn't exist yet.
func writeNew(file string, data []byte) error {
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
