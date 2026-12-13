package run

import (
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/fetch"
	"github.com/zoctl/everything/internal/graph"
	"github.com/zoctl/everything/internal/label"
	"github.com/zoctl/everything/internal/reapi"
)

// ExternalDir is where the workspace's other repos go in an input root:
// @name's files under external/name, the main repo's at the top.
const ExternalDir = "external"

// RootPath returns where a repo's file goes in an input root.
func RootPath(repo, p string) string {
	if repo == "" {
		return p
	}
	return path.Join(ExternalDir, repo, p)
}

// An input is one file in an action's input root.
type input struct {
	path string // in the input root
	src  string // a source file's absolute path
	from *node  // or the action that makes it
	dir  bool   // from makes a directory there: every file in it
}

// A node is one action: a target with a cmd.
type node struct {
	t    *build.Target
	dir  string   // the working directory, in the input root
	in   []input  // sorted by path
	srcs []string // $SRCS, relative to dir
	outs []string // $OUTS, relative to dir
	// outDirs are $OUT_DIRS, relative to dir.
	outDirs []string
	// platform is the os_arch the action runs on.
	platform string
	waits    []*node // the actions making its inputs

	done   chan struct{}
	ok     bool
	result map[string]reapi.OutputFile // by input root path
	dirs   map[string][]File           // its out_dirs' files, by input root path
}

// planner turns targets into actions.
type planner struct {
	w     *build.Workspace
	g     *graph.Graph
	nodes map[label.Label]*node
	order []*node
	prov  map[provKey][]input
}

type provKey struct {
	l    label.Label
	kind build.RefKind
}

func newPlanner(w *build.Workspace, g *graph.Graph) *planner {
	return &planner{w: w, g: g, nodes: map[label.Label]*node{}, prov: map[provKey][]input{}}
}

// provided returns the files a target hands what refers to it. Through
// srcs and tools, that's its outs when it has any. Through deps, it's
// its outs and what they're made from, so a test can depend on the
// binary it tests and get its sources. A target without outs hands its
// own files and what its srcs and deps hand it. Tools aren't passed on.
func (p *planner) provided(l label.Label, kind build.RefKind) ([]input, error) {
	if kind == build.Tool {
		kind = build.Src
	}
	key := provKey{l, kind}
	if in, ok := p.prov[key]; ok {
		return in, nil
	}
	t := p.g.Target(l)
	var out []input
	if t.Makes() {
		n, err := p.node(t)
		if err != nil {
			return nil, err
		}
		for _, o := range t.Outs {
			out = append(out, input{path: RootPath(l.Repo, o), from: n})
		}
		for _, o := range t.OutDirs {
			out = append(out, input{path: RootPath(l.Repo, o), from: n, dir: true})
		}
	}
	if !t.Makes() || kind == build.Dep {
		own, err := p.sources(t)
		if err != nil {
			return nil, err
		}
		out = append(out, own...)
		for _, r := range t.Refs {
			if r.Kind == build.Tool {
				continue
			}
			sub, err := p.provided(r.To, r.Kind)
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
		}
	}
	out, err := merge(out)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", l, err)
	}
	p.prov[key] = out
	return out, nil
}

// sources returns t's own files.
func (p *planner) sources(t *build.Target) ([]input, error) {
	r := p.w.Repo(t.Label.Repo)
	out := make([]input, 0, len(t.Srcs))
	for _, s := range t.Srcs {
		rp := RootPath(r.Name, s)
		if r.Name == "" {
			for _, o := range p.w.Repos[1:] {
				if dir := path.Join(ExternalDir, o.Name); rp == dir || strings.HasPrefix(rp, dir+"/") {
					return nil, fmt.Errorf("%s: %s is where repo %s goes in an action's inputs; move it or rename the repo", t.Label, s, o.Name)
				}
			}
		}
		out = append(out, input{path: rp, src: filepath.Join(r.Dir, filepath.FromSlash(s))})
	}
	return out, nil
}

// node returns t's action, planning it and the actions it needs first.
func (p *planner) node(t *build.Target) (*node, error) {
	if n := p.nodes[t.Label]; n != nil {
		return n, nil
	}
	if t.Cmd == "" {
		return nil, fmt.Errorf("%s has outs but no cmd to make them", t.Label)
	}
	n := &node{t: t, dir: RootPath(t.Label.Repo, t.Label.Pkg), platform: build.OSArch(t.Platform), done: make(chan struct{})}
	files, err := p.sources(t)
	if err != nil {
		return nil, err
	}
	var srcs []string
	for _, f := range files {
		srcs = append(srcs, f.path)
	}
	for _, r := range t.Refs {
		sub, err := p.provided(r.To, r.Kind)
		if err != nil {
			return nil, err
		}
		files = append(files, sub...)
		if r.Kind == build.Src {
			for _, f := range sub {
				srcs = append(srcs, f.path)
			}
		}
	}
	if n.in, err = merge(files); err != nil {
		return nil, fmt.Errorf("%s: %w", t.Label, err)
	}
	seen := map[string]bool{}
	for _, s := range srcs {
		if !seen[s] {
			seen[s] = true
			n.srcs = append(n.srcs, rel(n.dir, s))
		}
	}
	for _, o := range t.Outs {
		n.outs = append(n.outs, rel(n.dir, RootPath(t.Label.Repo, o)))
	}
	for _, o := range t.OutDirs {
		n.outDirs = append(n.outDirs, rel(n.dir, RootPath(t.Label.Repo, o)))
	}
	waited := map[*node]bool{}
	for _, in := range n.in {
		if in.from != nil && !waited[in.from] {
			waited[in.from] = true
			n.waits = append(n.waits, in.from)
		}
	}
	p.nodes[t.Label] = n
	p.order = append(p.order, n)
	return n, nil
}

// merge sorts inputs by path and drops repeats.
func merge(in []input) ([]input, error) {
	sort.SliceStable(in, func(i, j int) bool { return in[i].path < in[j].path })
	out := in[:0:0]
	for _, f := range in {
		if k := len(out); k > 0 && out[k-1].path == f.path {
			if out[k-1] != f {
				return nil, fmt.Errorf("two different inputs at %s", f.path)
			}
			continue
		}
		out = append(out, f)
	}
	return out, nil
}

// rel returns target, a slash path in the input root, relative to dir.
func rel(dir, target string) string {
	if dir == "" {
		return target
	}
	r, err := filepath.Rel(filepath.FromSlash(dir), filepath.FromSlash(target))
	if err != nil {
		return target
	}
	return filepath.ToSlash(r)
}

// command returns the Command n runs: sh -c cmd in its package's
// directory, with SystemPath, its toolchains' env, the target's env,
// $SRCS, $OUTS and $OUT (with one out), $OUT_DIRS and $OUT_DIR. Its
// platform is the OS and the architecture, the target's own properties,
// each toolchain's key and their order, and whether it gets the
// network. All of it is the cache key.
func (n *node) command(tools *fetch.Tools) (*reapi.Command, error) {
	env := map[string]string{"PATH": SystemPath}
	goos, goarch, _ := strings.Cut(n.platform, "_")
	plat := map[string]string{"OSFamily": build.OSFamily(goos), "ISA": build.ISA(goarch)}
	for k, v := range n.t.Platform {
		plat[k] = v
	}
	for _, name := range n.t.Toolchains {
		tc := tools.Get(name, n.platform)
		if tc == nil {
			return nil, fmt.Errorf("toolchain %q isn't fetched for %s", name, n.platform)
		}
		for k, v := range tc.Env {
			env[k] = v
		}
		plat[ToolchainProperty+name] = tc.Key
	}
	// go beside a C toolchain compiles C: cgo is off only for want of
	// a declared compiler.
	if slices.Contains(n.t.Toolchains, "go") && slices.Contains(n.t.Toolchains, build.CToolchain) {
		env["CGO_ENABLED"] = "1"
	}
	if len(n.t.Toolchains) > 0 {
		plat[ToolchainsProperty] = strings.Join(n.t.Toolchains, ",")
	}
	if hasTag(n.t, NetworkTag) {
		plat[NetworkProperty] = "true"
	}
	for k, v := range n.t.Env {
		env[k] = v
	}
	env["SRCS"] = strings.Join(n.srcs, " ")
	env["OUTS"] = strings.Join(n.outs, " ")
	if len(n.outs) == 1 {
		env["OUT"] = n.outs[0]
	}
	if len(n.outDirs) > 0 {
		env["OUT_DIRS"] = strings.Join(n.outDirs, " ")
	}
	if len(n.outDirs) == 1 {
		env["OUT_DIR"] = n.outDirs[0]
	}
	names := make([]string, 0, len(env))
	for k := range env {
		names = append(names, k)
	}
	sort.Strings(names)
	c := &reapi.Command{
		Arguments:        []string{"/bin/sh", "-c", n.t.Cmd},
		WorkingDirectory: n.dir,
		OutputPaths:      append(append([]string(nil), n.outs...), n.outDirs...),
	}
	for _, k := range names {
		c.Env = append(c.Env, reapi.EnvVar{Name: k, Value: env[k]})
	}
	for k, v := range plat {
		c.Platform = append(c.Platform, reapi.Property{Name: k, Value: v})
	}
	sort.Slice(c.Platform, func(i, j int) bool { return c.Platform[i].Name < c.Platform[j].Name })
	sort.Strings(c.OutputPaths)
	return c, nil
}
