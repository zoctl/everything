package build

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/agext/levenshtein"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"

	"github.com/zoctl/everything/internal/gc"
	"github.com/zoctl/everything/internal/glob"
	"github.com/zoctl/everything/internal/label"
)

// A RefKind says how a target uses another.
type RefKind string

const (
	Dep  RefKind = "dep"  // in deps
	Src  RefKind = "src"  // in srcs: its outs are inputs
	Tool RefKind = "tool" // in tools: its outs run during cmd
)

// A Ref is one target naming another.
type Ref struct {
	To    label.Label
	Kind  RefKind
	Range hcl.Range
}

// A Target is one block in a BUILD.hcl, with its rule's defaults filled
// in and its srcs resolved to files and targets.
type Target struct {
	Label label.Label
	Kind  string
	Test  bool
	Srcs  []string // source files, slash paths from the repo root
	Outs  []string // generated files, slash paths from the repo root
	// OutDirs are directories cmd makes, slash paths from the repo
	// root: whatever files it leaves in them are its outs too.
	OutDirs []string
	Refs    []Ref // srcs' targets, then deps, then tools
	Cmd     string
	Env     map[string]string
	Tags    []string
	// Toolchains name the workspace's toolchain blocks whose tools cmd
	// runs.
	Toolchains []string
	// Platform is what the action needs of the machine running it, for
	// remote workers: properties like OSFamily and ISA, or a site's own.
	Platform map[string]string
	Range    hcl.Range
}

// Makes reports whether t has outs or out_dirs.
func (t *Target) Makes() bool { return len(t.Outs)+len(t.OutDirs) > 0 }

// RefsOf returns the labels t refers to as kind, in order.
func (t *Target) RefsOf(kind RefKind) []label.Label {
	var out []label.Label
	for _, r := range t.Refs {
		if r.Kind == kind {
			out = append(out, r.To)
		}
	}
	return out
}

// tree is what package loading needs to know about a repo's layout.
type tree struct {
	repo   *Repo
	pkgs   map[string]bool
	ignore map[string]bool
	others []string // other repos' directories
}

// skip reports whether rel, a directory's slash path from the repo root,
// belongs to something else: an ignored directory, another repo,
// another repo's root that isn't declared, or a cache (gc.Tagged).
func (t *tree) skip(rel string) bool {
	if t.ignore[rel] {
		return true
	}
	abs := filepath.Join(t.repo.Dir, filepath.FromSlash(rel))
	for _, o := range t.others {
		if abs == o {
			return true
		}
	}
	if _, err := os.Stat(filepath.Join(abs, ConfigFile)); err == nil {
		return true
	}
	return gc.Tagged(abs)
}

func (w *Workspace) newTree(r *Repo) *tree {
	t := &tree{repo: r, pkgs: map[string]bool{}, ignore: map[string]bool{}}
	for _, d := range r.Ignore {
		t.ignore[d] = true
	}
	for _, o := range w.Repos {
		if o != r && within(r.Dir, o.Dir) {
			t.others = append(t.others, o.Dir)
		}
	}
	return t
}

// Dirs returns r's directories as slash paths from its root ("" for the
// root), parents first: the ones that can be packages. It leaves out
// directories starting with a dot, the ones in ignore, other repos, any
// with an everything.hcl of their own, and caches.
func (w *Workspace) Dirs(r *Repo) ([]string, error) {
	if d, ok := w.dirs[r]; ok {
		return d, nil
	}
	d, protos, err := w.newTree(r).dirs()
	if err == nil && w.dirs != nil {
		w.dirs[r] = d
		w.protos[r] = protos
	}
	return d, err
}

// Protos returns r's .proto files by directory, as Dirs has them: the
// names in each, sorted.
func (w *Workspace) Protos(r *Repo) (map[string][]string, error) {
	if _, err := w.Dirs(r); err != nil {
		return nil, err
	}
	return w.protos[r], nil
}

// Outs returns what the targets in r's BUILD.hcl files say they make,
// by package directory and relative to it, for inference to find the
// files that aren't there yet. It keeps to what it can read: a BUILD.hcl
// or an outs with an error is left for loading to report.
func (w *Workspace) Outs(r *Repo) map[string][]string {
	dirs, err := w.Dirs(r)
	if err != nil {
		return nil
	}
	t := w.newTree(r)
	out := map[string][]string{}
	for _, rel := range dirs {
		dir := filepath.Join(r.Dir, filepath.FromSlash(rel))
		file := filepath.Join(dir, BuildFile)
		src, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		f, diags := w.parser.ParseHCL(src, w.display(file))
		if diags.HasErrors() {
			continue
		}
		body := f.Body.(*hclsyntax.Body)
		pl := &pkgLoader{w: w, t: t, pkg: label.Label{Repo: r.Name, Pkg: rel}, dir: dir}
		var localBlocks []*hclsyntax.Block
		for _, b := range body.Blocks {
			if b.Type == "locals" {
				localBlocks = append(localBlocks, b)
			}
		}
		var locals cty.Value
		evaluated := false
		for _, b := range body.Blocks {
			if b.Type == "locals" || len(b.Labels) != 1 {
				continue
			}
			a := b.Body.Attributes["outs"]
			if a == nil {
				if rule := r.Rules[b.Type]; rule != nil {
					out[rel] = append(out[rel], rule.Outs...)
				}
				continue
			}
			if !evaluated {
				locals, _ = pl.locals(localBlocks)
				evaluated = true
			}
			outs, _, ds := evalStrings(a, pl.ctx(locals, b.Labels[0]))
			if ds.HasErrors() {
				continue
			}
			out[rel] = append(out[rel], outs...)
		}
	}
	return out
}

func (t *tree) dirs() ([]string, map[string][]string, error) {
	var out []string
	protos := map[string][]string{}
	err := filepath.WalkDir(t.repo.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			if n := d.Name(); strings.HasSuffix(n, ".proto") && !strings.HasPrefix(n, ".") {
				rp, err := filepath.Rel(t.repo.Dir, filepath.Dir(p))
				if err != nil {
					return err
				}
				rel := filepath.ToSlash(rp)
				if rel == "." {
					rel = ""
				}
				protos[rel] = append(protos[rel], n)
			}
			return nil
		}
		rel := ""
		if p != t.repo.Dir {
			rp, err := filepath.Rel(t.repo.Dir, p)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rp)
			if strings.HasPrefix(d.Name(), ".") || t.skip(rel) {
				return filepath.SkipDir
			}
		}
		out = append(out, rel)
		return nil
	})
	return out, protos, err
}

// loadRepo finds r's packages, the directories with a BUILD.hcl or
// inferred targets, and loads them.
func (w *Workspace) loadRepo(r *Repo, inferred map[string][]Inferred) hcl.Diagnostics {
	t := w.newTree(r)
	var diags hcl.Diagnostics
	dirs, err := w.Dirs(r)
	if err != nil {
		return append(diags, errorf("Can't read repo", "%v", err))
	}
	for _, rel := range dirs {
		dir := filepath.Join(r.Dir, filepath.FromSlash(rel))
		if _, err := os.Stat(filepath.Join(dir, BuildFile)); err != nil && len(inferred[rel]) == 0 {
			continue
		}
		if err := label.ValidPkg(rel); err != nil {
			diags = append(diags, errorf("Invalid package", "%s: %v.", w.display(dir), err))
			continue
		}
		t.pkgs[rel] = true
		r.Packages = append(r.Packages, rel)
	}
	sort.Strings(r.Packages)
	for _, pkg := range r.Packages {
		diags = append(diags, w.loadPackage(t, pkg, inferred[pkg])...)
	}
	return diags
}

// pkgLoader loads one BUILD.hcl.
type pkgLoader struct {
	w     *Workspace
	t     *tree
	pkg   label.Label // Name unset
	dir   string
	files []string // the package's files, listed on the first glob
	listd bool
}

// pending is a target whose srcs wait for the package's outs.
type pending struct {
	t      *Target
	srcs   []string
	ranges []hcl.Range
	refs   []Ref // deps and tools
	// found are srcs inference found that may be in a subpackage or a
	// directory the loader skips: go:embed reaches both.
	found map[string]bool
}

func (w *Workspace) loadPackage(t *tree, pkg string, inferred []Inferred) hcl.Diagnostics {
	pl := &pkgLoader{
		w:   w,
		t:   t,
		pkg: label.Label{Repo: t.repo.Name, Pkg: pkg},
		dir: filepath.Join(t.repo.Dir, filepath.FromSlash(pkg)),
	}
	file := filepath.Join(pl.dir, BuildFile)
	body := &hclsyntax.Body{}
	var diags hcl.Diagnostics
	src, err := os.ReadFile(file)
	switch {
	case err == nil:
		var f *hcl.File
		if f, diags = w.parser.ParseHCL(src, w.display(file)); diags.HasErrors() {
			return diags
		}
		body = f.Body.(*hclsyntax.Body)
	case !os.IsNotExist(err) || len(inferred) == 0:
		return hcl.Diagnostics{errorf("Can't read "+BuildFile, "%v", err)}
	}
	for _, a := range sortedAttrs(body) {
		diags = append(diags, errorAt(a.NameRange, "Unsupported argument", "%s takes only blocks: locals and targets like genrule \"name\" { ... }.", BuildFile))
	}
	var localBlocks []*hclsyntax.Block
	for _, b := range body.Blocks {
		if b.Type == "locals" {
			localBlocks = append(localBlocks, b)
		}
	}
	locals, ds := pl.locals(localBlocks)
	diags = append(diags, ds...)

	byName := map[string]*pending{}
	var todo []*pending
	for _, b := range body.Blocks {
		if b.Type == "locals" {
			continue
		}
		p, ds := pl.target(b, locals)
		diags = append(diags, ds...)
		if p == nil {
			continue
		}
		if prev := byName[p.t.Label.Name]; prev != nil {
			diags = append(diags, errorAt(b.LabelRanges[0], "Duplicate target", "%s is already defined at %s.", p.t.Label, where(prev.t.Range)))
			continue
		}
		byName[p.t.Label.Name] = p
		todo = append(todo, p)
	}
	// Inferred targets join a BUILD.hcl one of the same name and kind,
	// and give way to one of another kind.
	for _, in := range inferred {
		if label.ValidName(in.Name) != nil {
			continue
		}
		if prev := byName[in.Name]; prev != nil {
			if prev.t.Kind == in.Kind {
				diags = append(diags, pl.addInferred(prev, in)...)
				pl.addCgo(prev, in)
			}
			continue
		}
		p, ds := pl.inferred(in)
		diags = append(diags, ds...)
		byName[in.Name] = p
		todo = append(todo, p)
	}

	// Outs belong to one target each, and srcs can name them.
	outs := map[string]*Target{}
	dirs := map[string]*Target{}
	for _, p := range todo {
		for _, o := range p.t.Outs {
			if prev := outs[o]; prev != nil {
				diags = append(diags, errorAt(p.t.Range, "Duplicate out", "%s makes %s, which %s already makes.", p.t.Label, o, prev.Label))
				continue
			}
			outs[o] = p.t
		}
		for _, o := range p.t.OutDirs {
			if prev := outs[o]; prev != nil {
				diags = append(diags, errorAt(p.t.Range, "Duplicate out", "%s makes %s, which %s already makes.", p.t.Label, o, prev.Label))
				continue
			}
			outs[o], dirs[o] = p.t, p.t
		}
	}
	// Nothing else goes inside a directory a target makes.
	for _, p := range todo {
		for _, o := range append(append([]string(nil), p.t.Outs...), p.t.OutDirs...) {
			if owner := inDir(dirs, path.Dir(o)); owner != nil {
				diags = append(diags, errorAt(p.t.Range, "Duplicate out", "%s makes %s, which is inside a directory %s makes.", p.t.Label, o, owner.Label))
			}
		}
	}
	for d, t := range dirs {
		outs[d+"/"] = t
	}
	for _, p := range todo {
		diags = append(diags, pl.resolveSrcs(p, outs)...)
		w.Targets = append(w.Targets, p.t)
	}
	return diags
}

func (pl *pkgLoader) ctx(locals cty.Value, name string) *hcl.EvalContext {
	fns := funcs()
	fns["glob"] = pl.globFunc()
	vars := map[string]cty.Value{
		"local":   locals,
		"package": cty.StringVal(pl.pkg.Pkg),
		"repo":    cty.StringVal(pl.pkg.Repo),
	}
	if name != "" {
		vars["name"] = cty.StringVal(name)
	}
	return &hcl.EvalContext{Variables: vars, Functions: fns}
}

// locals evaluates the locals blocks, each local once the ones it uses
// are done.
func (pl *pkgLoader) locals(blocks []*hclsyntax.Block) (cty.Value, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	todo := map[string]*hclsyntax.Attribute{}
	for _, b := range blocks {
		if len(b.Labels) > 0 {
			diags = append(diags, errorAt(b.LabelRanges[0], "Invalid locals block", "A locals block has no labels."))
		}
		for _, nb := range b.Body.Blocks {
			diags = append(diags, unsupportedBlock(nb, "A locals block"))
		}
		for _, a := range sortedAttrs(b.Body) {
			if prev := todo[a.Name]; prev != nil {
				diags = append(diags, errorAt(a.NameRange, "Duplicate local", "local.%s is already defined at %s.", a.Name, where(prev.SrcRange)))
				continue
			}
			todo[a.Name] = a
		}
	}
	vals := map[string]cty.Value{}
	for len(todo) > 0 {
		names := make([]string, 0, len(todo))
		for n := range todo {
			names = append(names, n)
		}
		sort.Strings(names)
		progress := false
		for _, n := range names {
			a := todo[n]
			if !ready(a, todo) {
				continue
			}
			v, ds := a.Expr.Value(pl.ctx(cty.ObjectVal(vals), ""))
			diags = append(diags, ds...)
			if ds.HasErrors() {
				v = cty.DynamicVal
			}
			vals[n] = v
			delete(todo, n)
			progress = true
		}
		if !progress {
			for _, n := range names {
				diags = append(diags, errorAt(todo[n].SrcRange, "Circular locals", "local.%s refers to itself, directly or through other locals.", n))
			}
			break
		}
	}
	return cty.ObjectVal(vals), diags
}

// ready reports whether a uses no local still waiting in todo.
func ready(a *hclsyntax.Attribute, todo map[string]*hclsyntax.Attribute) bool {
	for _, tr := range a.Expr.Variables() {
		if tr.RootName() != "local" {
			continue
		}
		if len(tr) < 2 {
			// The whole local object: wait until it's the last one.
			return len(todo) == 1
		}
		if at, ok := tr[1].(hcl.TraverseAttr); ok && todo[at.Name] != nil {
			return false
		}
	}
	return true
}

var targetAttrs = map[string]bool{"srcs": true, "deps": true, "outs": true, "out_dirs": true, "tools": true, "toolchains": true, "cmd": true, "env": true, "tags": true, "platform": true}

// target reads one target block and fills in its rule's defaults.
func (pl *pkgLoader) target(b *hclsyntax.Block, locals cty.Value) (*pending, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	repo := pl.t.repo
	kind := b.Type
	rule := repo.Rules[kind]
	if rule == nil && !builtinKinds[kind] {
		detail := fmt.Sprintf("There's no kind %q: declare it with rule %q { ... } in %s.", kind, kind, pl.w.display(filepath.Join(repo.Dir, ConfigFile)))
		if s := pl.suggest(kind); s != "" {
			detail = fmt.Sprintf("There's no kind %q. Did you mean %q?", kind, s)
		}
		return nil, append(diags, errorAt(b.TypeRange, "Unknown kind", "%s", detail))
	}
	if len(b.Labels) != 1 {
		return nil, append(diags, errorAt(b.DefRange(), "Invalid target block", "A target block has one label, its name: %s \"name\" { ... }.", kind))
	}
	name := b.Labels[0]
	if err := label.ValidName(name); err != nil {
		return nil, append(diags, errorAt(b.LabelRanges[0], "Invalid target name", "%v.", err))
	}
	t := &Target{Label: label.Label{Repo: pl.pkg.Repo, Pkg: pl.pkg.Pkg, Name: name}, Kind: kind, Range: b.DefRange()}
	p := &pending{t: t}
	for _, nb := range b.Body.Blocks {
		diags = append(diags, unsupportedBlock(nb, "A target"))
	}
	ctx := pl.ctx(locals, name)
	set := map[string]bool{}
	for _, a := range sortedAttrs(b.Body) {
		if !targetAttrs[a.Name] {
			diags = append(diags, errorAt(a.NameRange, "Unsupported argument", "A target takes srcs, deps, outs, out_dirs, tools, toolchains, cmd, env, tags and platform, not %s.", a.Name))
			continue
		}
		set[a.Name] = true
		var ds hcl.Diagnostics
		switch a.Name {
		case "srcs":
			p.srcs, p.ranges, ds = evalStrings(a, ctx)
		case "deps", "tools":
			kind := Dep
			if a.Name == "tools" {
				kind = Tool
			}
			var ss []string
			var ranges []hcl.Range
			ss, ranges, ds = evalStrings(a, ctx)
			for i, s := range ss {
				l, err := label.Parse(s, pl.pkg)
				if err != nil {
					ds = append(ds, errorAt(ranges[i], "Invalid label", "%s: %v.", a.Name, err))
					continue
				}
				p.refs = append(p.refs, Ref{To: l, Kind: kind, Range: ranges[i]})
			}
		case "outs":
			var outs []string
			var ranges []hcl.Range
			outs, ranges, ds = evalStrings(a, ctx)
			for i, o := range outs {
				if err := pl.checkPath(o); err != nil {
					ds = append(ds, errorAt(ranges[i], "Invalid out", "outs: %v.", err))
					continue
				}
				t.Outs = append(t.Outs, o)
			}
		case "out_dirs":
			var dirs []string
			var ranges []hcl.Range
			dirs, ranges, ds = evalStrings(a, ctx)
			for i, o := range dirs {
				if err := pl.checkPath(o); err != nil {
					ds = append(ds, errorAt(ranges[i], "Invalid out", "out_dirs: %v.", err))
					continue
				}
				t.OutDirs = append(t.OutDirs, o)
			}
		case "platform":
			t.Platform, ds = evalProperties(a, ctx)
		case "cmd":
			t.Cmd, ds = evalString(a, ctx)
		case "toolchains":
			var ranges []hcl.Range
			t.Toolchains, ranges, ds = evalStrings(a, ctx)
			ds = append(ds, pl.w.checkToolchains(t.Toolchains, ranges, "toolchains")...)
		case "env":
			t.Env, ds = evalEnv(a, ctx)
		case "tags":
			t.Tags, _, ds = evalStrings(a, ctx)
		}
		diags = append(diags, ds...)
	}
	return p, append(diags, pl.defaults(p, set)...)
}

// defaults fills in what a target's attributes, set, leave out from its
// rule and its kind, then checks it.
func (pl *pkgLoader) defaults(p *pending, set map[string]bool) hcl.Diagnostics {
	t := p.t
	if rule := pl.t.repo.Rules[t.Kind]; rule != nil {
		pl.applyRule(p, rule, set)
	}
	if def := goDefaults[t.Kind]; def != nil {
		pl.applyRule(p, def, set)
		if t.Kind == KindGoBinary && !set["outs"] {
			t.Outs, set["outs"] = []string{t.Label.Name}, true
		}
	}
	diags := checkKind(t, set)
	for i, o := range t.Outs {
		t.Outs[i] = path.Join(pl.pkg.Pkg, o)
	}
	for i, o := range t.OutDirs {
		t.OutDirs[i] = path.Join(pl.pkg.Pkg, o)
	}
	return diags
}

// inferred makes a target from an inferred one, with its rule's and
// kind's defaults. Its range is its first src's, or the package
// directory's, as there's no block.
func (pl *pkgLoader) inferred(in Inferred) (*pending, hcl.Diagnostics) {
	file := pl.dir
	if len(in.Srcs) > 0 {
		file = filepath.Join(pl.dir, filepath.FromSlash(in.Srcs[0]))
	}
	pos := hcl.Pos{Line: 1, Column: 1, Byte: 0}
	rng := hcl.Range{Filename: pl.w.display(file), Start: pos, End: pos}
	t := &Target{Label: label.Label{Repo: pl.pkg.Repo, Pkg: pl.pkg.Pkg, Name: in.Name}, Kind: in.Kind, Range: rng}
	p := &pending{t: t}
	diags := pl.addInferred(p, in)
	diags = append(diags, pl.defaults(p, map[string]bool{})...)
	pl.addCgo(p, in)
	return p, diags
}

// addCgo gives a target that compiles C the cc toolchain.
func (pl *pkgLoader) addCgo(p *pending, in Inferred) {
	if in.Cgo && pl.w.Toolchains[CToolchain] != nil && !slices.Contains(p.t.Toolchains, CToolchain) {
		p.t.Toolchains = append(p.t.Toolchains, CToolchain)
	}
}

// addInferred adds an inferred target's srcs and deps to p's.
func (pl *pkgLoader) addInferred(p *pending, in Inferred) hcl.Diagnostics {
	var diags hcl.Diagnostics
	rng := p.t.Range
	srcs := append([]string(nil), in.Srcs...)
	if p.found == nil {
		p.found = map[string]bool{}
	}
	for _, s := range in.Srcs {
		p.found[s] = true
	}
	if len(in.Globs) > 0 {
		files, err := pl.list()
		if err != nil {
			return append(diags, errorAt(rng, "Can't list files", "%v", err))
		}
		srcs = append(srcs, glob.Filter(files, in.Globs, nil)...)
	}
	for _, s := range srcs {
		p.srcs = append(p.srcs, s)
		p.ranges = append(p.ranges, rng)
	}
	for _, d := range in.Deps {
		l, err := label.Parse(d, pl.pkg)
		if err != nil {
			diags = append(diags, errorAt(rng, "Invalid label", "deps of inferred %s: %v.", p.t.Label, err))
			continue
		}
		p.refs = append(p.refs, Ref{To: l, Kind: Dep, Range: rng})
	}
	return diags
}

// applyRule fills in what the target left out from its rule. env
// merges, the target's keys winning.
func (pl *pkgLoader) applyRule(p *pending, rule *Rule, set map[string]bool) {
	t := p.t
	t.Test = t.Test || rule.Test
	if !set["cmd"] && rule.set["cmd"] {
		t.Cmd, set["cmd"] = rule.Cmd, true
	}
	if !set["outs"] && rule.set["outs"] {
		t.Outs, set["outs"] = append([]string(nil), rule.Outs...), true
	}
	if !set["out_dirs"] && rule.set["out_dirs"] {
		t.OutDirs, set["out_dirs"] = append([]string(nil), rule.OutDirs...), true
	}
	if !set["toolchains"] && rule.set["toolchains"] {
		t.Toolchains, set["toolchains"] = append([]string(nil), rule.Toolchains...), true
	}
	if !set["tags"] && rule.set["tags"] {
		t.Tags = append([]string(nil), rule.Tags...)
	}
	if !set["tools"] && rule.set["tools"] {
		for _, l := range rule.Tools {
			p.refs = append(p.refs, Ref{To: l, Kind: Tool, Range: t.Range})
		}
		set["tools"] = true
	}
	if rule.set["env"] {
		env := map[string]string{}
		for k, v := range rule.Env {
			env[k] = v
		}
		for k, v := range t.Env {
			env[k] = v
		}
		t.Env, set["env"] = env, true
	}
	if rule.set["platform"] {
		plat := map[string]string{}
		for k, v := range rule.Platform {
			plat[k] = v
		}
		for k, v := range t.Platform {
			plat[k] = v
		}
		t.Platform, set["platform"] = plat, true
	}
}

// checkKind checks what the built-in kinds need. Rule kinds can be
// anything for now: running them comes later.
func checkKind(t *Target, set map[string]bool) hcl.Diagnostics {
	switch t.Kind {
	case KindGenrule:
		if t.Cmd == "" || !t.Makes() {
			return hcl.Diagnostics{errorAt(t.Range, "Incomplete genrule", "A genrule needs cmd, and outs or out_dirs.")}
		}
	case KindTest:
		t.Test = true
		if t.Cmd == "" {
			return hcl.Diagnostics{errorAt(t.Range, "Incomplete test", "A test needs cmd.")}
		}
	case KindGroup:
		for _, a := range []string{"cmd", "outs", "out_dirs", "tools", "toolchains", "env", "platform"} {
			if set[a] {
				return hcl.Diagnostics{errorAt(t.Range, "Invalid group", "A group takes only srcs, deps and tags, not %s.", a)}
			}
		}
	case KindGoTest:
		t.Test = true
	}
	return nil
}

func (pl *pkgLoader) suggest(kind string) string {
	best, bestD := "", 3
	try := func(k string) {
		if d := levenshtein.Distance(kind, k, nil); d < bestD {
			best, bestD = k, d
		}
	}
	for k := range builtinKinds {
		try(k)
	}
	for k := range pl.t.repo.Rules {
		try(k)
	}
	try("locals")
	return best
}

// checkPath checks a file path relative to the package: clean, and not
// inside a subpackage or a directory the package doesn't own.
func (pl *pkgLoader) checkPath(p string) error {
	if err := cleanRel(p); err != nil {
		return err
	}
	dir := path.Dir(p)
	for dir != "." {
		rel := path.Join(pl.pkg.Pkg, dir)
		if pl.t.pkgs[rel] {
			return fmt.Errorf("%s is in package %s; refer to a target there instead", p, label.Label{Repo: pl.pkg.Repo, Pkg: rel}.PkgString())
		}
		if strings.HasPrefix(path.Base(dir), ".") || pl.t.skip(rel) {
			return fmt.Errorf("%s is in a directory %s skips", p, pl.pkg.PkgString())
		}
		dir = path.Dir(dir)
	}
	return nil
}

// resolveSrcs sorts p's srcs into labels, files and other targets' outs,
// and puts the target's refs together.
func (pl *pkgLoader) resolveSrcs(p *pending, outs map[string]*Target) hcl.Diagnostics {
	var diags hcl.Diagnostics
	t := p.t
	seenFile := map[string]bool{}
	var refs []Ref
	for i, s := range p.srcs {
		if label.IsLabel(s) {
			l, err := label.Parse(s, pl.pkg)
			if err != nil {
				diags = append(diags, errorAt(p.ranges[i], "Invalid label", "srcs: %v.", err))
				continue
			}
			refs = append(refs, Ref{To: l, Kind: Src, Range: p.ranges[i]})
			continue
		}
		if err := pl.checkPath(s); err != nil && (!p.found[s] || cleanRel(s) != nil) {
			diags = append(diags, errorAt(p.ranges[i], "Invalid src", "srcs: %v.", err))
			continue
		}
		full := path.Join(pl.pkg.Pkg, s)
		if owner := outs[full]; owner != nil {
			refs = append(refs, Ref{To: owner.Label, Kind: Src, Range: p.ranges[i]})
			continue
		}
		// A file in a directory another target makes: the target hands
		// over the whole directory.
		if owner := inDirSlash(outs, path.Dir(full)); owner != nil {
			refs = append(refs, Ref{To: owner.Label, Kind: Src, Range: p.ranges[i]})
			continue
		}
		fi, err := os.Stat(filepath.Join(pl.dir, filepath.FromSlash(s)))
		switch {
		case err != nil:
			diags = append(diags, errorAt(p.ranges[i], "Missing src", "There's no file %s in %s, and no target there makes it.", s, pl.pkg.PkgString()))
		case fi.IsDir():
			diags = append(diags, errorAt(p.ranges[i], "Invalid src", "%s is a directory; use glob([\"%s/**\"]).", s, s))
		case !seenFile[full]:
			seenFile[full] = true
			t.Srcs = append(t.Srcs, full)
		}
	}
	seen := map[Ref]bool{}
	for _, r := range append(refs, p.refs...) {
		key := Ref{To: r.To, Kind: r.Kind}
		if !seen[key] {
			seen[key] = true
			t.Refs = append(t.Refs, r)
		}
	}
	return diags
}

// globFunc is glob(include, exclude...): the package's files matching
// an include pattern and no exclude pattern, never empty.
func (pl *pkgLoader) globFunc() function.Function {
	return function.New(&function.Spec{
		Description: "Lists the package's files matching include and not exclude.",
		Params:      []function.Parameter{{Name: "include", Type: cty.List(cty.String)}},
		VarParam:    &function.Parameter{Name: "exclude", Type: cty.List(cty.String)},
		Type:        function.StaticReturnType(cty.List(cty.String)),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			include := ctyStrings(args[0])
			var exclude []string
			for _, a := range args[1:] {
				exclude = append(exclude, ctyStrings(a)...)
			}
			for _, p := range append(append([]string(nil), include...), exclude...) {
				if err := glob.Valid(p); err != nil {
					return cty.NilVal, err
				}
			}
			files, err := pl.list()
			if err != nil {
				return cty.NilVal, err
			}
			matched := glob.Filter(files, include, exclude)
			if len(matched) == 0 {
				return cty.NilVal, fmt.Errorf("glob(%q) matches no files in %s", include, pl.pkg.PkgString())
			}
			vals := make([]cty.Value, len(matched))
			for i, m := range matched {
				vals[i] = cty.StringVal(m)
			}
			return cty.ListVal(vals), nil
		},
	})
}

// list returns the package's files, without BUILD.hcl, everything.hcl
// and anything in subpackages or skipped directories.
func (pl *pkgLoader) list() ([]string, error) {
	if pl.listd {
		return pl.files, nil
	}
	files, err := glob.Files(pl.dir, func(rel string) bool {
		full := path.Join(pl.pkg.Pkg, rel)
		return pl.t.pkgs[full] || pl.t.skip(full)
	})
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if f != BuildFile && f != ConfigFile {
			pl.files = append(pl.files, f)
		}
	}
	pl.listd = true
	return pl.files, nil
}

// fileSrcs turns srcs labels that name no target into files when the
// label's directory in the same repo has that file, as in
// srcs = ["//deploy:agent.yaml"], or with *, ? or [ in the name, the
// files there that match it, as in "//spec:*.go".
func (w *Workspace) fileSrcs() {
	known := map[label.Label]bool{}
	for _, t := range w.Targets {
		known[t.Label] = true
	}
	trees := map[*Repo]*tree{}
	for _, t := range w.Targets {
		var refs []Ref
		for _, r := range t.Refs {
			if r.Kind == Src && !known[r.To] && r.To.Repo == t.Label.Repo {
				if files := w.sourceFiles(r.To, trees); len(files) > 0 {
					for _, f := range files {
						if !contains(t.Srcs, f) {
							t.Srcs = append(t.Srcs, f)
						}
					}
					continue
				}
			}
			refs = append(refs, r)
		}
		t.Refs = refs
	}
}

// sourceFiles returns the files l names, as slash paths from its repo's
// root, when they're in a directory the loader doesn't skip.
func (w *Workspace) sourceFiles(l label.Label, trees map[*Repo]*tree) []string {
	r := w.Repo(l.Repo)
	if r == nil {
		return nil
	}
	t := trees[r]
	if t == nil {
		t = w.newTree(r)
		trees[r] = t
	}
	for d := l.Pkg; d != "" && d != "."; d = path.Dir(d) {
		if strings.HasPrefix(path.Base(d), ".") || t.skip(d) {
			return nil
		}
	}
	dir := filepath.Join(r.Dir, filepath.FromSlash(l.Pkg))
	source := func(name string) bool {
		if name == BuildFile || name == ConfigFile {
			return false
		}
		fi, err := os.Stat(filepath.Join(dir, name))
		return err == nil && fi.Mode().IsRegular()
	}
	if !strings.ContainsAny(l.Name, "*?[") {
		if !source(l.Name) {
			return nil
		}
		return []string{path.Join(l.Pkg, l.Name)}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if ok, _ := path.Match(l.Name, e.Name()); ok && source(e.Name()) {
			out = append(out, path.Join(l.Pkg, e.Name()))
		}
	}
	return out
}

// inDir returns the target making dir or a directory above it.
func inDir(dirs map[string]*Target, dir string) *Target {
	for d := dir; d != "." && d != "/" && d != ""; d = path.Dir(d) {
		if t := dirs[d]; t != nil {
			return t
		}
	}
	return nil
}

// inDirSlash is inDir over the outs map, where directories end in "/".
func inDirSlash(outs map[string]*Target, dir string) *Target {
	for d := dir; d != "." && d != "/" && d != ""; d = path.Dir(d) {
		if t := outs[d+"/"]; t != nil {
			return t
		}
	}
	return nil
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func ctyStrings(v cty.Value) []string {
	var out []string
	for it := v.ElementIterator(); it.Next(); {
		_, e := it.Element()
		if !e.IsNull() && e.IsKnown() {
			out = append(out, e.AsString())
		}
	}
	return out
}
