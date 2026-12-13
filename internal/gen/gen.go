// Package gen works out targets from the source tree, the way Gazelle
// does for Bazel: a go_module per go.mod, a go_library or go_binary per
// Go package and a go_test for its tests, with deps from the imports,
// and a proto_library per directory of .proto files. Imports of
// packages in any of the workspace's repos turn into labels; the rest
// come through the module's go.mod. Infer hands them to the loader; Run
// writes them into BUILD.hcl files.
package gen

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/label"
)

// Kinds are the kinds gen owns, by language: it adds, updates and
// removes targets of these kinds, and leaves every other target alone.
var Kinds = map[string]string{
	build.KindGoModule:     "go",
	build.KindGoLibrary:    "go",
	build.KindGoBinary:     "go",
	build.KindGoTest:       "go",
	build.KindProtoLibrary: "proto",
}

// owned are the kinds gen owns in r: those of the languages its gen
// block leaves on.
func owned(r *build.Repo) map[string]bool {
	out := map[string]bool{}
	for kind, lang := range Kinds {
		if r.Lang(lang) {
			out[kind] = true
		}
	}
	return out
}

// A Rule is a target gen wants in a package.
type Rule = build.Inferred

// A Change is one BUILD.hcl gen would write or remove.
type Change struct {
	Path   string // absolute
	Old    []byte // nil when the file is new
	New    []byte // nil when the file goes
	Delete bool
}

// A Result is what Run found.
type Result struct {
	Changes  []Change
	Warnings []string
	// Inferring are the repos Run left alone: they infer their Go
	// targets, so they need no BUILD.hcl for them.
	Inferring []*build.Repo
}

// Options limits what Run writes.
type Options struct {
	// Dirs limits changes to BUILD.hcl files at or below these absolute
	// directories; empty means the whole workspace.
	Dirs []string
	// Cache is the directory Run keeps what it read of Go files in, as
	// CachedInfer does; empty for none.
	Cache string
}

// Infer works out the Go targets of every repo in w, by repo and package
// directory: what the loader adds to the BUILD.hcl ones.
func Infer(w *build.Workspace) (*build.Inference, error) {
	return infer(w, nil)
}

// CachedInfer is Infer keeping what it reads of each Go file in a file
// under dir, by the workspace root, so a load reads only the files that
// changed since the last one.
func CachedInfer(dir string) build.Inferrer {
	return func(w *build.Workspace) (*build.Inference, error) {
		c := openCache(dir, w.Root)
		inf, err := infer(w, c)
		if err == nil {
			c.save()
		}
		return inf, err
	}
}

func infer(w *build.Workspace, c *scanCache) (*build.Inference, error) {
	type repoScan struct {
		repo *build.Repo
		mods []*goModule
		pkgs []*goPkg
	}
	var scans []*repoScan
	inf := &build.Inference{Targets: map[*build.Repo]map[string][]Rule{}, Warnings: map[*build.Repo][]string{}}
	byImport := map[string]*goPkg{}
	var allMods []*goModule
	for _, r := range w.Repos {
		dirs, err := w.Dirs(r)
		if err != nil {
			return nil, err
		}
		if !r.Lang("go") {
			scans = append(scans, &repoScan{repo: r})
			continue
		}
		mods, pkgs, warns := scanGo(r, dirs, w.Outs(r), c)
		inf.Warnings[r] = append(inf.Warnings[r], warns...)
		scans = append(scans, &repoScan{repo: r, mods: mods, pkgs: pkgs})
		allMods = append(allMods, mods...)
		for _, p := range pkgs {
			if prev := byImport[p.importPath]; prev != nil {
				inf.Warnings[r] = append(inf.Warnings[r], fmt.Sprintf("%s is in %s and %s; deps use the first", p.importPath, prev.label().PkgString(), p.label().PkgString()))
				continue
			}
			byImport[p.importPath] = p
		}
	}
	for _, s := range scans {
		dirs, _ := w.Dirs(s.repo)
		ownFiles(s.pkgs, s.mods, dirs)
		want := map[string][]Rule{}
		for _, m := range s.mods {
			srcs := []string{"go.mod"}
			if m.sum {
				srcs = append(srcs, "go.sum")
			}
			want[m.dir] = append(want[m.dir], Rule{Kind: build.KindGoModule, Name: goModName, Srcs: srcs})
		}
		// cgo needs both declared: a target can't name a toolchain
		// the workspace doesn't have.
		cc := w.Toolchains[build.CToolchain] != nil && w.Toolchains["go"] != nil
		for _, p := range s.pkgs {
			rules, warns := goRules(p, byImport, allMods, cc)
			want[p.dir] = append(want[p.dir], rules...)
			inf.Warnings[s.repo] = append(inf.Warnings[s.repo], warns...)
		}
		inf.Targets[s.repo] = want
	}
	if err := protoRules(w, inf, c); err != nil {
		return nil, err
	}
	return inf, nil
}

// needsCgo reports whether p or a package of the workspace it imports,
// directly or not, compiles C: go build compiles them all, so each
// needs the C toolchain.
func needsCgo(p *goPkg, imports []string, byImport map[string]*goPkg) bool {
	if p.needsCgo == 0 {
		p.needsCgo = -1 // an import cycle isn't ours to report
		if p.cgo {
			p.needsCgo = 1
		}
		for _, imp := range p.imports {
			if dep := byImport[imp]; dep != nil && dep != p && needsCgo(dep, nil, byImport) {
				p.needsCgo = 1
			}
		}
	}
	if p.needsCgo == 1 {
		return true
	}
	for _, imp := range imports {
		if dep := byImport[imp]; dep != nil && dep != p && needsCgo(dep, nil, byImport) {
			return true
		}
	}
	return false
}

// ownFiles keeps each package's test files to those it owns: not in
// another package's directory or one the loader skips, which a
// BUILD.hcl couldn't name.
func ownFiles(pkgs []*goPkg, mods []*goModule, dirs []string) {
	seen := map[string]bool{}
	for _, d := range dirs {
		seen[d] = true
	}
	other := map[string]bool{}
	for _, p := range pkgs {
		other[p.dir] = true
	}
	for _, m := range mods {
		other[m.dir] = true
	}
	for _, p := range pkgs {
		var keep []string
	files:
		for _, f := range p.testFiles {
			for d := path.Dir(f); d != "."; d = path.Dir(d) {
				full := path.Join(p.dir, d)
				if other[full] || !seen[full] || exists(filepath.Join(p.mod.repo.Dir, filepath.FromSlash(full), build.BuildFile)) {
					continue files
				}
			}
			keep = append(keep, f)
		}
		p.testFiles = keep
	}
}

// Run reads the workspace's config and source tree and works out the
// BUILD.hcl changes in the repos with infer = false, where gen owns the
// Go targets' srcs and deps and removes the targets it no longer finds.
// A repo that infers its targets (the default) has nothing to write
// down. Run writes nothing: Apply does.
func Run(root string, opts Options) (*build.Workspace, *Result, hcl.Diagnostics) {
	w, diags := build.LoadConfig(root)
	if diags.HasErrors() {
		return w, nil, diags
	}
	var c *scanCache
	if opts.Cache != "" {
		c = openCache(opts.Cache, w.Root)
	}
	inf, err := infer(w, c)
	if err != nil {
		return w, nil, append(diags, &hcl.Diagnostic{Severity: hcl.DiagError, Summary: "Can't read repo", Detail: err.Error()})
	}
	c.save()
	res := &Result{}
	for _, r := range w.Repos {
		res.Warnings = append(res.Warnings, inf.Warnings[r]...)
	}
	for _, r := range w.Repos {
		if r.Infer {
			if (inDirs(r.Dir, opts.Dirs) || under(opts.Dirs, r.Dir)) && len(owned(r)) > 0 {
				res.Inferring = append(res.Inferring, r)
			}
			continue
		}
		if r.Git != nil {
			continue // fetched, read-only: its BUILD.hcl files are its own
		}
		want := inf.Targets[r]
		dirs, _ := w.Dirs(r)
		for _, dir := range dirs {
			abs := filepath.Join(r.Dir, filepath.FromSlash(dir))
			if !inDirs(abs, opts.Dirs) {
				continue
			}
			file := filepath.Join(abs, build.BuildFile)
			old, err := os.ReadFile(file)
			if err != nil {
				if !os.IsNotExist(err) {
					res.Warnings = append(res.Warnings, err.Error())
					continue
				}
				old = nil
			}
			if old == nil && len(want[dir]) == 0 {
				continue
			}
			out, warns, err := merge(file, old, want[dir], owned(r))
			res.Warnings = append(res.Warnings, warns...)
			if err != nil {
				res.Warnings = append(res.Warnings, err.Error())
				continue
			}
			switch {
			case old != nil && len(strings.TrimSpace(string(out))) == 0:
				res.Changes = append(res.Changes, Change{Path: file, Old: old, Delete: true})
			case string(out) != string(old):
				res.Changes = append(res.Changes, Change{Path: file, Old: old, New: out})
			}
		}
	}
	res.Warnings = union(res.Warnings, nil)
	return w, res, diags
}

func inDirs(abs string, dirs []string) bool {
	if len(dirs) == 0 {
		return true
	}
	for _, d := range dirs {
		if abs == d || strings.HasPrefix(abs, d+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// under reports whether one of dirs is at or below abs.
func under(dirs []string, abs string) bool {
	for _, d := range dirs {
		if inDirs(d, []string{abs}) {
			return true
		}
	}
	return false
}

// Apply writes the changes.
func Apply(changes []Change) error {
	for _, c := range changes {
		if c.Delete {
			if err := os.Remove(c.Path); err != nil {
				return err
			}
			continue
		}
		if err := os.WriteFile(c.Path, c.New, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// goRules is a package's go_library or go_binary and its go_test.
func goRules(p *goPkg, byImport map[string]*goPkg, mods []*goModule, cc bool) ([]Rule, []string) {
	from := label.Label{Repo: p.mod.repo.Name, Pkg: p.dir}
	modDep := Rel(p.mod.label(), from)
	var warns []string
	deps := func(imports []string) []string {
		out := []string{modDep}
		for _, imp := range imports {
			if imp == p.importPath {
				continue
			}
			if dep := byImport[imp]; dep != nil {
				if dep.name == "main" || len(dep.srcs) == 0 {
					warns = append(warns, fmt.Sprintf("%s imports %s, which has no library", p.label().PkgString(), imp))
					continue
				}
				out = append(out, Rel(dep.label(), from))
				continue
			}
			if m := ownerModule(mods, imp); m != nil {
				warns = append(warns, fmt.Sprintf("%s imports %s: module %s (%s) has no such package", p.label().PkgString(), imp, m.path, m.label().PkgString()))
			}
		}
		return sortLabels(out)
	}
	var rules []Rule
	name := p.target()
	if len(p.srcs) > 0 {
		kind := build.KindGoLibrary
		if p.name == "main" {
			kind = build.KindGoBinary
		}
		rules = append(rules, Rule{Kind: kind, Name: name, Srcs: union(p.srcs, p.embeds), Deps: deps(p.imports), Cgo: cc && needsCgo(p, nil, byImport)})
	}
	if len(p.testSrcs) > 0 {
		d := deps(p.testImps)
		if len(p.srcs) > 0 {
			d = sortLabels(append(d, ":"+name))
		}
		r := Rule{Kind: build.KindGoTest, Name: name + "_test", Srcs: union(union(p.testSrcs, p.testEmbeds), p.testFiles), Deps: d, Cgo: cc && needsCgo(p, p.testImps, byImport)}
		if p.testdata {
			r.Globs = []string{"testdata/**"}
		}
		rules = append(rules, r)
	}
	return rules, warns
}

// ownerModule returns the workspace module imp would be in, if any.
func ownerModule(mods []*goModule, imp string) *goModule {
	var best *goModule
	for _, m := range mods {
		if (imp == m.path || strings.HasPrefix(imp, m.path+"/")) && (best == nil || len(m.path) > len(best.path)) {
			best = m
		}
	}
	return best
}

func union(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range append(append([]string(nil), a...), b...) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// sortLabels puts : labels first, then // ones, then other repos'.
func sortLabels(ls []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range ls {
		if !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	rank := func(s string) int {
		switch {
		case strings.HasPrefix(s, ":"):
			return 0
		case strings.HasPrefix(s, "//"):
			return 1
		}
		return 2
	}
	sort.Slice(out, func(i, j int) bool {
		if ri, rj := rank(out[i]), rank(out[j]); ri != rj {
			return ri < rj
		}
		return out[i] < out[j]
	})
	return out
}

// Rel writes l as a target in package from would: :name in the same
// package, //pkg in the same repo, @repo//pkg in another, @//pkg for the
// main repo from another, and the name left off when it's the
// package's last element.
func Rel(l, from label.Label) string {
	if l.Repo == from.Repo && l.Pkg == from.Pkg {
		return ":" + l.Name
	}
	var s string
	switch {
	case l.Repo == from.Repo:
		s = "//" + l.Pkg
	case l.Repo == "":
		s = "@//" + l.Pkg
	default:
		s = "@" + l.Repo + "//" + l.Pkg
	}
	if l.Pkg == "" || path.Base(l.Pkg) != l.Name {
		s += ":" + l.Name
	}
	return s
}
