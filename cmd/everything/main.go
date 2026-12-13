// Command everything reads a workspace's everything.hcl and BUILD.hcl
// files and answers questions about its targets and their dependencies.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/fetch"
	"github.com/zoctl/everything/internal/gen"
	"github.com/zoctl/everything/internal/graph"
	"github.com/zoctl/everything/internal/label"
)

var version = "dev"

const usage = `everything reads a workspace's everything.hcl and BUILD.hcl files.

Usage:
  everything [-w dir] [-C dir] <command> [flags] [patterns]

Commands:
  targets   list the targets the patterns match (every target without any)
  deps      list what the patterns' targets depend on, directly or not
  rdeps     list what depends on the patterns' targets, directly or not
  path      print the shortest dependency chain from one target to another
  graph     print the patterns' targets and everything they depend on
  gen       write the inferred Go targets into BUILD.hcl files
  fmt       format everything.hcl and BUILD.hcl files
  repo      list the workspace's repos, or add one
  fetch     fetch the toolchains and Go modules the patterns' targets need
  build     run the actions the patterns' targets need, from the cache when it can
  test      build, then run the patterns' tests
  clean     remove the workspace's .everything (and with -cache, the cache)
  gc        trim the cache to its size and age limits
  init      write an everything.hcl for a repo, with the toolchains it needs
  lock      pick the toolchains' versions and sums into everything.hcl.lock
  serve     serve a remote cache, and run actions on the workers that join it
  worker    run actions for a server
  token     make a token for a user of a server
  version   print the version

Patterns:
  //pkg:name      one target          @repo//pkg:name  one in another repo
  //pkg:all       a package's targets //pkg/...        and every package below
  :name, sub/...  relative to the package the working directory is in

Environment:
  EVERYTHING_CACHE       the cache of blobs, action results, toolchains
                         and modules (default the user cache directory's
                         everything)
  EVERYTHING_CACHE_SIZE  its size limit, like 10G (the default) or off
  EVERYTHING_CACHE_AGE   how long an entry in it stays unused, like 30d
                         (the default) or off
  EVERYTHING_REMOTE_CACHE  a remote cache, grpc://host:port or grpcs://
  EVERYTHING_REMOTE_EXEC   a server to run the actions on too
  EVERYTHING_REMOTE_TOKEN  the token it wants (or _TOKEN_FILE, a file's)
  EVERYTHING_REMOTE_CA     a file of certificates to trust for grpcs
  EVERYTHING_REMOTE_CERT   a certificate's file, for a server that wants
                           one (and _KEY, its key's)
  The workspace's everything.hcl says the same in its cache and remote
  blocks, all but the token itself, and the environment wins.

Flags:
  -w dir   the workspace (default $EVERYTHING_WORKSPACE, else the nearest
           everything.hcl at or above the working directory, else the
           Git repository's root, which gets one as init writes)
  -C dir   run as if started in dir

Run everything <command> -h for a command's flags.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

type app struct {
	stdout, stderr io.Writer
	cwd            string
	workspace      string
	warned         bool // the inference warnings are printed
	// cache is the cache block of the workspace's everything.hcl, nil
	// without one. cacheFile and cacheDiags are what's wrong with it,
	// for the commands that don't load the workspace to print.
	cache      *build.Cache
	cacheFile  *build.Workspace
	cacheDiags hcl.Diagnostics
}

func run(args []string, stdout, stderr io.Writer) int {
	build.Version = version
	fs := flag.NewFlagSet("everything", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	workspace := fs.String("w", os.Getenv("EVERYTHING_WORKSPACE"), "")
	chdir := fs.String("C", "", "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(stderr, "everything:", err)
		return 1
	}
	if *chdir != "" {
		cwd = abs(cwd, *chdir)
	}
	a := &app{stdout: stdout, stderr: stderr, cwd: cwd}
	if *workspace != "" {
		a.workspace = abs(cwd, *workspace)
	}
	root := a.workspace
	if root == "" {
		root, _ = build.Find(cwd)
	}
	a.useCache(root)
	cmd, rest := fs.Arg(0), fs.Args()[1:]
	switch cmd {
	case "targets":
		return a.targets(rest)
	case "deps":
		return a.deps(rest, false)
	case "rdeps":
		return a.deps(rest, true)
	case "path":
		return a.path(rest)
	case "graph":
		return a.graph(rest)
	case "gen":
		return a.gen(rest)
	case "fetch":
		return a.fetch(rest)
	case "build":
		return a.build(rest, false)
	case "test":
		return a.build(rest, true)
	case "clean":
		return a.clean(rest)
	case "gc":
		return a.gc(rest)
	case "init":
		return a.init(rest)
	case "lock":
		return a.lock(rest)
	case "fmt":
		return a.fmt(rest)
	case "repo":
		return a.repo(rest)
	case "serve":
		return a.serve(rest)
	case "worker":
		return a.worker(rest)
	case "token":
		return a.token(rest)
	case "version":
		fmt.Fprintln(stdout, "everything", version)
		return 0
	case "help":
		fmt.Fprint(stdout, usage)
		return 0
	}
	fmt.Fprintf(stderr, "everything: unknown command %q\n\n%s", cmd, usage)
	return 2
}

func abs(cwd, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(cwd, p)
}

// parse parses flags anywhere among args and returns the rest.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func (a *app) flags(name, args, help string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	fs.Usage = func() {
		fmt.Fprintf(a.stderr, "Usage: everything %s %s\n\n%s\n", name, args, help)
		fs.PrintDefaults()
	}
	return fs
}

func flagExit(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return 2
}

// useCache takes the cache's directory and limits from the cache block
// of root's everything.hcl, when root has one, and points build.Git at
// the directory: loading fetches git repos into it, so this comes
// first.
func (a *app) useCache(root string) {
	a.cache, a.cacheFile, a.cacheDiags = nil, nil, nil
	if root != "" && fileExists(filepath.Join(root, build.ConfigFile)) {
		w, diags := build.LoadCache(root)
		a.cache, a.cacheFile, a.cacheDiags = w.Cache, w, diags
	}
	build.Git = nil
	if dir, err := cacheDir(a.cache); err == nil {
		build.Git = &fetch.Git{Dir: dir, Log: func(format string, args ...any) {
			fmt.Fprintf(a.stderr, format+"\n", args...)
		}}
	}
}

// cacheOK prints what's wrong with the workspace's cache block, false
// when something is. Commands that load the workspace get it from that.
func (a *app) cacheOK() bool {
	if !a.cacheDiags.HasErrors() {
		return true
	}
	a.printDiags(a.cacheFile, a.cacheDiags)
	return false
}

// root returns the workspace's directory, printing why when there's none.
// With create, a workspace without an everything.hcl gets one: the -w
// directory, else the nearest Git repository's root.
func (a *app) root(create bool) (string, bool) {
	dir := a.workspace
	if dir == "" {
		root, err := build.Find(a.cwd)
		if err == nil {
			return root, true
		}
		repo, ok := gitRoot(a.cwd)
		if !create || !ok {
			fmt.Fprintf(a.stderr, "everything: %v; everything init makes one\n", err)
			return "", false
		}
		dir = repo
	} else if !create || fileExists(filepath.Join(dir, build.ConfigFile)) {
		return dir, true
	}
	if err := a.initConfig(dir); err != nil {
		fmt.Fprintln(a.stderr, "everything:", err)
		return "", false
	}
	return dir, true
}

// load reads the workspace and checks its graph, printing what's wrong.
func (a *app) load() (*build.Workspace, *graph.Graph, bool) {
	root, ok := a.root(true)
	if !ok {
		return nil, nil, false
	}
	w, diags := build.LoadWith(root, a.inferrer())
	if !a.warned {
		for _, warn := range w.Warnings {
			fmt.Fprintln(a.stderr, "everything: warning:", a.rel(w.Root, warn))
		}
		a.warned = true
	}
	if diags.HasErrors() {
		a.printDiags(w, diags)
		return nil, nil, false
	}
	g, diags := graph.New(w.Targets)
	if diags.HasErrors() {
		a.printDiags(w, diags)
		return nil, nil, false
	}
	return w, g, true
}

func (a *app) printDiags(w *build.Workspace, diags hcl.Diagnostics) {
	tw := hcl.NewDiagnosticTextWriter(a.stderr, w.Files(), 0, false)
	tw.WriteDiagnostics(diags)
	n := len(diags.Errs())
	plural := "s"
	if n == 1 {
		plural = ""
	}
	fmt.Fprintf(a.stderr, "%d error%s in %s\n", n, plural, w.Root)
}

// where returns the package the working directory is in, as a label
// without a name, or false when it's in none of the workspace's repos.
func (a *app) where(w *build.Workspace) (label.Label, bool) {
	cwd, err := filepath.EvalSymlinks(a.cwd)
	if err != nil {
		return label.Label{}, false
	}
	var best *build.Repo
	var bestRel string
	for _, r := range w.Repos {
		rel, err := filepath.Rel(r.Dir, cwd)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if best == nil || len(r.Dir) > len(best.Dir) {
			best, bestRel = r, rel
		}
	}
	if best == nil {
		return label.Label{}, false
	}
	pkg := filepath.ToSlash(bestRel)
	if pkg == "." {
		pkg = ""
	}
	return label.Label{Repo: best.Name, Pkg: pkg}, true
}

// resolve returns the targets the patterns match, sorted, every one when
// there are no patterns.
func (a *app) resolve(w *build.Workspace, g *graph.Graph, patterns []string) ([]label.Label, error) {
	if len(patterns) == 0 {
		return g.Labels(), nil
	}
	from, inRepo := a.where(w)
	set := map[label.Label]bool{}
	for _, s := range patterns {
		if label.Relative(s) && !inRepo {
			return nil, fmt.Errorf("%s is relative, and %s isn't in any repo of the workspace at %s", s, a.cwd, w.Root)
		}
		p, err := label.ParsePattern(s, from)
		if err != nil {
			return nil, err
		}
		if w.Repo(p.Repo) == nil {
			return nil, fmt.Errorf("%s: there's no repo %s in %s", s, p.Repo, filepath.Join(w.Root, build.ConfigFile))
		}
		n := 0
		for _, l := range g.Labels() {
			if p.Match(l) {
				set[l] = true
				n++
			}
		}
		if n == 0 {
			return nil, fmt.Errorf("%s matches no targets", s)
		}
	}
	out := make([]label.Label, 0, len(set))
	for l := range set {
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return label.Compare(out[i], out[j]) < 0 })
	return out, nil
}

func (a *app) fail(err error) int {
	fmt.Fprintln(a.stderr, "everything:", err)
	return 1
}

// write prints targets in the -o format.
func (a *app) write(g *graph.Graph, ls []label.Label, format string) int {
	var err error
	switch format {
	case "label":
		err = graph.WriteLabels(a.stdout, ls)
	case "kind":
		err = graph.WriteKinds(a.stdout, g, ls)
	case "json":
		err = graph.WriteTargetsJSON(a.stdout, g, ls)
	default:
		fmt.Fprintf(a.stderr, "everything: -o takes label, kind or json, not %q\n", format)
		return 2
	}
	if err != nil {
		return a.fail(err)
	}
	return 0
}

func (a *app) targets(args []string) int {
	fs := a.flags("targets", "[-o label|kind|json] [-kind k,...] [patterns]", "Lists the targets the patterns match, every target without any.")
	format := fs.String("o", "label", "output: label, kind or json")
	kinds := fs.String("kind", "", "only targets of these kinds, comma separated")
	pats, err := parse(fs, args)
	if err != nil {
		return flagExit(err)
	}
	w, g, ok := a.load()
	if !ok {
		return 1
	}
	ls, err := a.resolve(w, g, pats)
	if err != nil {
		return a.fail(err)
	}
	if *kinds != "" {
		want := map[string]bool{}
		for _, k := range strings.Split(*kinds, ",") {
			want[strings.TrimSpace(k)] = true
		}
		var kept []label.Label
		for _, l := range ls {
			if want[g.Target(l).Kind] {
				kept = append(kept, l)
			}
		}
		ls = kept
	}
	return a.write(g, ls, *format)
}

func (a *app) deps(args []string, reverse bool) int {
	name, help := "deps", "Lists what the patterns' targets depend on, directly or not."
	if reverse {
		name, help = "rdeps", "Lists what depends on the patterns' targets, directly or not, across the whole workspace."
	}
	fs := a.flags(name, "[-o label|kind|json] [-depth n] patterns", help)
	format := fs.String("o", "label", "output: label, kind or json")
	depth := fs.Int("depth", -1, "how many edges to follow; 1 for direct only (default no limit)")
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
	if reverse {
		return a.write(g, g.RDeps(roots, *depth), *format)
	}
	return a.write(g, g.Deps(roots, *depth), *format)
}

func (a *app) path(args []string) int {
	fs := a.flags("path", "from to", "Prints the shortest dependency chain from one target to another, one label a line.")
	pats, err := parse(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(pats) != 2 {
		fs.Usage()
		return 2
	}
	w, g, ok := a.load()
	if !ok {
		return 1
	}
	var ends [2]label.Label
	for i, s := range pats {
		ls, err := a.resolve(w, g, []string{s})
		if err != nil {
			return a.fail(err)
		}
		if len(ls) != 1 {
			return a.fail(fmt.Errorf("%s matches %d targets; path takes one target at each end", s, len(ls)))
		}
		ends[i] = ls[0]
	}
	p := g.Path(ends[0], ends[1])
	if p == nil {
		return a.fail(fmt.Errorf("%s doesn't depend on %s", ends[0], ends[1]))
	}
	if err := graph.WriteLabels(a.stdout, p); err != nil {
		return a.fail(err)
	}
	return 0
}

func (a *app) gen(args []string) int {
	fs := a.flags("gen", "[-check] [dirs]", `Writes the go_module, go_library, go_binary and go_test targets the
loader would infer from go.mod and Go files into each package's
BUILD.hcl, in repos with infer = false in their everything.hcl. A repo
that infers its targets (the default) needs none of them written down,
so gen leaves it alone. gen owns the Go targets' srcs and deps and
removes targets it no longer finds. Other targets and comments stay;
"# keep" on a target or on its srcs or deps leaves it alone. With dirs,
only BUILD.hcl files at or below them change. Then it loads the
workspace and checks it.`)
	check := fs.Bool("check", false, "change nothing; list the BUILD.hcl files that are out of date and exit 1 if any are")
	dirs, err := parse(fs, args)
	if err != nil {
		return flagExit(err)
	}
	root, ok := a.root(true)
	if !ok {
		return 1
	}
	var opts gen.Options
	for _, d := range dirs {
		dir, err := filepath.EvalSymlinks(abs(a.cwd, d))
		if err != nil {
			return a.fail(err)
		}
		opts.Dirs = append(opts.Dirs, dir)
	}
	if dir, err := cacheDir(a.cache); err == nil {
		opts.Cache = dir
	}
	w, res, diags := gen.Run(root, opts)
	if diags.HasErrors() {
		a.printDiags(w, diags)
		return 1
	}
	for _, warn := range res.Warnings {
		fmt.Fprintln(a.stderr, "everything gen:", a.rel(w.Root, warn))
	}
	for _, r := range res.Inferring {
		name := "this repo"
		if r.Name != "" {
			name = "@" + r.Name
		}
		fmt.Fprintf(a.stderr, "everything gen: %s infers its Go targets, so they need no BUILD.hcl (everything targets lists them); infer = false in its %s makes gen write them\n", name, build.ConfigFile)
	}
	a.warned = true
	for _, c := range res.Changes {
		verb := "write"
		switch {
		case *check:
			verb = "stale"
		case c.Delete:
			verb = "remove"
		case c.Old == nil:
			verb = "new"
		}
		fmt.Fprintf(a.stdout, "%-6s %s\n", verb, a.rel(w.Root, c.Path))
	}
	if *check {
		if len(res.Changes) > 0 {
			fmt.Fprintf(a.stderr, "everything gen: %d BUILD.hcl out of date; run everything gen\n", len(res.Changes))
			return 1
		}
		return 0
	}
	if err := gen.Apply(res.Changes); err != nil {
		return a.fail(err)
	}
	if _, _, ok := a.load(); !ok {
		return 1
	}
	return 0
}

// rel shortens absolute paths under root in s.
func (a *app) rel(root, s string) string {
	return strings.ReplaceAll(s, root+string(filepath.Separator), "")
}

func (a *app) graph(args []string) int {
	fs := a.flags("graph", "[-o dot|json] [patterns]", "Prints the patterns' targets and everything they depend on, the whole workspace without patterns.")
	format := fs.String("o", "dot", "output: dot or json")
	pats, err := parse(fs, args)
	if err != nil {
		return flagExit(err)
	}
	w, g, ok := a.load()
	if !ok {
		return 1
	}
	roots, err := a.resolve(w, g, pats)
	if err != nil {
		return a.fail(err)
	}
	ls := g.Closure(roots)
	switch *format {
	case "dot":
		err = graph.WriteDot(a.stdout, g, ls)
	case "json":
		err = graph.WriteGraphJSON(a.stdout, g, ls)
	default:
		fmt.Fprintf(a.stderr, "everything: -o takes dot or json, not %q\n", *format)
		return 2
	}
	if err != nil {
		return a.fail(err)
	}
	return 0
}
