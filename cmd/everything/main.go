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
  version   print the version

Patterns:
  //pkg:name      one target          @repo//pkg:name  one in another repo
  //pkg:all       a package's targets //pkg/...        and every package below
  :name, sub/...  relative to the package the working directory is in

Flags:
  -w dir   the workspace (default $EVERYTHING_WORKSPACE, else the nearest
           everything.hcl at or above the working directory)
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
}

func run(args []string, stdout, stderr io.Writer) int {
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

// load reads the workspace and checks its graph, printing what's wrong.
func (a *app) load() (*build.Workspace, *graph.Graph, bool) {
	root := a.workspace
	if root == "" {
		var err error
		if root, err = build.Find(a.cwd); err != nil {
			fmt.Fprintln(a.stderr, "everything:", err)
			return nil, nil, false
		}
	}
	w, diags := build.Load(root)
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
