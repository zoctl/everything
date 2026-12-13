// Package build loads a workspace: everything.hcl at its root, the repos
// it names, and every BUILD.hcl in them, into targets.
package build

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"github.com/zoctl/everything/internal/label"
)

const (
	// ConfigFile marks a repo's root: its rules and ignored directories,
	// and in the workspace's root, the other repos.
	ConfigFile = "everything.hcl"
	// BuildFile makes a directory a package and holds its targets.
	BuildFile = "BUILD.hcl"
)

// Built-in kinds. Every other kind comes from a rule block.
const (
	KindGenrule = "genrule" // runs cmd to make outs
	KindTest    = "test"    // runs cmd; it passes when cmd exits 0
	KindGroup   = "group"   // names srcs and deps, runs nothing

	// Go, usually inferred from the code. A rule block can give these
	// defaults.
	KindGoModule  = "go_module"  // go.mod and go.sum
	KindGoLibrary = "go_library" // a package
	KindGoBinary  = "go_binary"  // a main package
	KindGoTest    = "go_test"    // a package's tests
)

var builtinKinds = map[string]bool{
	KindGenrule: true, KindTest: true, KindGroup: true,
	KindGoModule: true, KindGoLibrary: true, KindGoBinary: true, KindGoTest: true,
}

// goDefaults are the Go kinds' built-in defaults, for what neither the
// target nor a rule block sets. A go_binary's outs default to its name.
// Each runs in its package's directory with the go command from PATH.
var goDefaults = map[string]*Rule{
	KindGoLibrary: {Kind: KindGoLibrary, Cmd: "go build .", Toolchains: goToolchain, set: goSet},
	KindGoBinary:  {Kind: KindGoBinary, Cmd: `go build -trimpath -o "$OUT" .`, Toolchains: goToolchain, set: goSet},
	KindGoTest:    {Kind: KindGoTest, Test: true, Cmd: "go test .", Toolchains: goToolchain, set: goSet},
}

var (
	goToolchain = []string{"go"}
	goSet       = map[string]bool{"cmd": true, "toolchains": true}
)

// fixedKinds can't be redeclared with a rule block.
var fixedKinds = map[string]bool{KindGenrule: true, KindTest: true, KindGroup: true}

// A Workspace is everything.hcl's directory, the repos it names and
// their targets.
type Workspace struct {
	Root       string
	Repos      []*Repo   // Repos[0] is the main repo, named ""
	Targets    []*Target // sorted by label
	Toolchains map[string]*Toolchain
	// Warnings are what's odd about the code targets were inferred
	// from, like a directory with two Go packages, which loading leaves
	// out.
	Warnings []string

	parser *hclparse.Parser
	dirs   map[*Repo][]string
}

// A Repo is one source tree with its own labels: //pkg:name inside it,
// @name//pkg:name from elsewhere.
type Repo struct {
	Name   string
	Dir    string
	Ignore []string // directories to skip, slash paths from Dir
	// Infer is false when the repo's everything.hcl says infer = false:
	// its targets are only the ones in its BUILD.hcl files.
	Infer    bool
	Rules    map[string]*Rule
	Packages []string // sorted
	Range    hcl.Range
}

// A Rule is a kind of target declared in a repo's everything.hcl. Its
// attributes are defaults for the targets of that kind.
type Rule struct {
	Kind       string
	Test       bool
	Cmd        string
	Outs       []string
	OutDirs    []string
	Tools      []label.Label
	Toolchains []string
	Env        map[string]string
	Tags       []string
	Platform   map[string]string
	Range      hcl.Range

	set map[string]bool
}

// Find returns the nearest directory at or above dir with an
// everything.hcl.
func Find(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for d := dir; ; {
		if fi, err := os.Stat(filepath.Join(d, ConfigFile)); err == nil && !fi.IsDir() {
			return d, nil
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", fmt.Errorf("no %s in %s or any directory above it", ConfigFile, dir)
		}
		d = parent
	}
}

// Files returns the parsed files by the names diagnostics use, for
// printing them with their source.
func (w *Workspace) Files() map[string]*hcl.File { return w.parser.Files() }

// Repo returns the repo named name, nil if there's none.
func (w *Workspace) Repo(name string) *Repo {
	for _, r := range w.Repos {
		if r.Name == name {
			return r
		}
	}
	return nil
}

// An Inferred is a target worked out from a package's sources rather
// than written in its BUILD.hcl.
type Inferred struct {
	Kind  string
	Name  string
	Srcs  []string // files, relative to the package
	Globs []string // glob patterns added to Srcs
	Deps  []string // labels, relative to the package
}

// An Inference is what an Inferrer works out for each repo: targets by
// package directory (a slash path from the repo root), and warnings.
type Inference struct {
	Targets  map[*Repo]map[string][]Inferred
	Warnings map[*Repo][]string
}

// An Inferrer works out the targets of the repos in w.
type Inferrer func(w *Workspace) (*Inference, error)

// Load reads the workspace rooted at root with only its BUILD.hcl
// targets. The workspace comes back even with errors so the diagnostics
// can be printed with their source.
func Load(root string) (*Workspace, hcl.Diagnostics) {
	return LoadWith(root, nil)
}

// LoadWith reads the workspace rooted at root, adding the targets infer
// works out to those of each repo that doesn't say infer = false. A
// BUILD.hcl target of the same name and kind as an inferred one adds to
// it: srcs, deps and tools join the inferred ones, and the rest replaces
// what the kind would default to. One of another kind replaces it.
func LoadWith(root string, infer Inferrer) (*Workspace, hcl.Diagnostics) {
	w, diags := LoadConfig(root)
	if diags.HasErrors() {
		return w, diags
	}
	inf := &Inference{}
	if infer != nil && w.infers() {
		var err error
		if inf, err = infer(w); err != nil {
			return w, append(diags, errorf("Can't infer targets", "%v", err))
		}
	}
	for _, r := range w.Repos {
		var in map[string][]Inferred
		if r.Infer {
			in = inf.Targets[r]
			w.Warnings = append(w.Warnings, inf.Warnings[r]...)
		}
		diags = append(diags, w.loadRepo(r, in)...)
	}
	sort.Strings(w.Warnings)
	w.Warnings = slices.Compact(w.Warnings)
	sort.Slice(w.Targets, func(i, j int) bool {
		return label.Compare(w.Targets[i].Label, w.Targets[j].Label) < 0
	})
	w.fileSrcs()
	return w, diags
}

func (w *Workspace) infers() bool {
	for _, r := range w.Repos {
		if r.Infer {
			return true
		}
	}
	return false
}

// LoadConfig reads the workspace's everything.hcl files and finds its
// repos, but none of their BUILD.hcl.
func LoadConfig(root string) (*Workspace, hcl.Diagnostics) {
	w := &Workspace{parser: hclparse.NewParser(), Toolchains: map[string]*Toolchain{}, dirs: map[*Repo][]string{}}
	abs, err := realDir(root)
	if err != nil {
		return w, hcl.Diagnostics{errorf("No workspace", "%v", err)}
	}
	w.Root = abs
	main := &Repo{Dir: abs}
	decls, diags := w.readConfig(main, true)
	if !diags.HasErrors() {
		diags = append(diags, w.readLock()...)
	}
	w.Repos = append(w.Repos, main)
	for _, d := range decls {
		r, ds := w.addRepo(d)
		diags = append(diags, ds...)
		if r != nil {
			w.Repos = append(w.Repos, r)
		}
	}
	return w, diags
}

func realDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%s isn't a directory", abs)
	}
	return abs, nil
}

// display names a file for diagnostics: relative to the workspace root
// when that's shorter.
func (w *Workspace) display(p string) string {
	if rel, err := filepath.Rel(w.Root, p); err == nil && len(rel) < len(p) {
		return filepath.ToSlash(rel)
	}
	return p
}

type repoDecl struct {
	name  string
	path  string
	rng   hcl.Range
	pathR hcl.Range
}

// readConfig reads r's everything.hcl into r. In the workspace root it
// also returns the repo blocks; elsewhere those are left to the repo's
// own use as a workspace.
func (w *Workspace) readConfig(r *Repo, root bool) ([]repoDecl, hcl.Diagnostics) {
	r.Rules = map[string]*Rule{}
	r.Infer = true
	file := filepath.Join(r.Dir, ConfigFile)
	src, err := os.ReadFile(file)
	if err != nil {
		if !root && os.IsNotExist(err) {
			return nil, nil
		}
		return nil, hcl.Diagnostics{errorf("Can't read "+ConfigFile, "%v", err)}
	}
	f, diags := w.parser.ParseHCL(src, w.display(file))
	if diags.HasErrors() {
		return nil, diags
	}
	body := f.Body.(*hclsyntax.Body)
	ctx := &hcl.EvalContext{Functions: funcs()}
	for _, a := range sortedAttrs(body) {
		if a.Name == "infer" {
			v, ds := evalBool(a, ctx)
			diags = append(diags, ds...)
			r.Infer = v
			continue
		}
		if a.Name == "required_version" {
			diags = append(diags, checkVersion(a, ctx)...)
			continue
		}
		if a.Name != "ignore" {
			diags = append(diags, unsupportedAttr(a, ConfigFile))
			continue
		}
		dirs, ranges, ds := evalStrings(a, ctx)
		diags = append(diags, ds...)
		for i, d := range dirs {
			if err := cleanRel(d); err != nil {
				diags = append(diags, errorAt(ranges[i], "Invalid ignore", "ignore: %v.", err))
				continue
			}
			r.Ignore = append(r.Ignore, d)
		}
	}
	// Toolchains first, so rules can name them wherever they are.
	for _, b := range body.Blocks {
		if b.Type != "toolchain" || !root {
			continue
		}
		tc, ds := readToolchain(b)
		diags = append(diags, ds...)
		if tc == nil {
			continue
		}
		if prev := w.Toolchains[tc.Name]; prev != nil {
			diags = append(diags, errorAt(b.LabelRanges[0], "Duplicate toolchain", "toolchain %q is already declared at %s.", tc.Name, where(prev.Range)))
			continue
		}
		w.Toolchains[tc.Name] = tc
	}
	var decls []repoDecl
	for _, b := range body.Blocks {
		switch b.Type {
		case "toolchain":
			// Read above in the workspace root; a repo's own are for its
			// use as a workspace.
		case "repo":
			if !root {
				continue
			}
			d, ds := readRepoBlock(b, ctx)
			diags = append(diags, ds...)
			if !ds.HasErrors() {
				decls = append(decls, d)
			}
		case "rule":
			rule, ds := w.readRule(b, ctx, r)
			diags = append(diags, ds...)
			if rule == nil {
				continue
			}
			if prev := r.Rules[rule.Kind]; prev != nil {
				diags = append(diags, errorAt(b.LabelRanges[0], "Duplicate rule", "rule %q is already declared at %s.", rule.Kind, where(prev.Range)))
				continue
			}
			r.Rules[rule.Kind] = rule
		default:
			diags = append(diags, errorAt(b.TypeRange, "Unsupported block type", "%s takes repo, rule and toolchain blocks, not %s.", ConfigFile, b.Type))
		}
	}
	return decls, diags
}

func readRepoBlock(b *hclsyntax.Block, ctx *hcl.EvalContext) (repoDecl, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	if len(b.Labels) != 1 {
		return repoDecl{}, append(diags, errorAt(b.DefRange(), "Invalid repo block", "A repo block has one label, its name: repo \"name\" { path = \"...\" }."))
	}
	d := repoDecl{name: b.Labels[0], rng: b.DefRange()}
	if err := label.ValidRepo(d.name); err != nil {
		diags = append(diags, errorAt(b.LabelRanges[0], "Invalid repo name", "%v.", err))
	}
	for _, nb := range b.Body.Blocks {
		diags = append(diags, unsupportedBlock(nb, "A repo block"))
	}
	for _, a := range sortedAttrs(b.Body) {
		if a.Name != "path" {
			diags = append(diags, unsupportedAttr(a, "A repo block"))
			continue
		}
		p, ds := evalString(a, ctx)
		diags = append(diags, ds...)
		d.path, d.pathR = p, a.Expr.Range()
	}
	if d.path == "" && !diags.HasErrors() {
		diags = append(diags, errorAt(b.DefRange(), "Missing path", "repo %q needs a path to its directory, relative to %s.", d.name, ConfigFile))
	}
	return d, diags
}

func (w *Workspace) readRule(b *hclsyntax.Block, ctx *hcl.EvalContext, r *Repo) (*Rule, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	if len(b.Labels) != 1 {
		return nil, append(diags, errorAt(b.DefRange(), "Invalid rule block", "A rule block has one label, the kind it declares: rule \"go_binary\" { ... }."))
	}
	kind := b.Labels[0]
	if !hclsyntax.ValidIdentifier(kind) || kind == "locals" {
		return nil, append(diags, errorAt(b.LabelRanges[0], "Invalid rule name", "%q can't be a kind: it has to be an identifier other than locals.", kind))
	}
	if fixedKinds[kind] {
		return nil, append(diags, errorAt(b.LabelRanges[0], "Invalid rule name", "%q is a built-in kind.", kind))
	}
	rule := &Rule{Kind: kind, Range: b.DefRange(), set: map[string]bool{}}
	for _, nb := range b.Body.Blocks {
		diags = append(diags, unsupportedBlock(nb, "A rule block"))
	}
	repoRoot := label.Label{Repo: r.Name}
	for _, a := range sortedAttrs(b.Body) {
		var ds hcl.Diagnostics
		switch a.Name {
		case "test":
			rule.Test, ds = evalBool(a, ctx)
		case "cmd":
			rule.Cmd, ds = evalString(a, ctx)
		case "outs":
			var ranges []hcl.Range
			rule.Outs, ranges, ds = evalStrings(a, ctx)
			for i, o := range rule.Outs {
				if err := cleanRel(o); err != nil {
					ds = append(ds, errorAt(ranges[i], "Invalid out", "outs: %v.", err))
				}
			}
		case "out_dirs":
			var ranges []hcl.Range
			rule.OutDirs, ranges, ds = evalStrings(a, ctx)
			for i, o := range rule.OutDirs {
				if err := cleanRel(o); err != nil {
					ds = append(ds, errorAt(ranges[i], "Invalid out", "out_dirs: %v.", err))
				}
			}
		case "platform":
			rule.Platform, ds = evalProperties(a, ctx)
		case "tools":
			var ss []string
			var ranges []hcl.Range
			ss, ranges, ds = evalStrings(a, ctx)
			for i, s := range ss {
				l, err := label.Parse(s, repoRoot)
				if err != nil {
					ds = append(ds, errorAt(ranges[i], "Invalid label", "tools: %v.", err))
					continue
				}
				rule.Tools = append(rule.Tools, l)
			}
		case "toolchains":
			var ranges []hcl.Range
			rule.Toolchains, ranges, ds = evalStrings(a, ctx)
			ds = append(ds, w.checkToolchains(rule.Toolchains, ranges, "toolchains")...)
		case "env":
			rule.Env, ds = evalEnv(a, ctx)
		case "tags":
			rule.Tags, _, ds = evalStrings(a, ctx)
		default:
			ds = hcl.Diagnostics{unsupportedAttr(a, "A rule block")}
		}
		diags = append(diags, ds...)
		rule.set[a.Name] = true
	}
	if diags.HasErrors() {
		return nil, diags
	}
	return rule, diags
}

// addRepo checks a repo block and reads the repo's own everything.hcl.
func (w *Workspace) addRepo(d repoDecl) (*Repo, hcl.Diagnostics) {
	if prev := w.Repo(d.name); prev != nil && prev.Name != "" {
		return nil, hcl.Diagnostics{errorAt(d.rng, "Duplicate repo", "repo %q is already declared at %s.", d.name, where(prev.Range))}
	}
	dir := filepath.FromSlash(d.path)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(w.Root, dir)
	}
	abs, err := realDir(dir)
	if err != nil {
		return nil, hcl.Diagnostics{errorAt(d.pathR, "Missing repo", "repo %q: %v.", d.name, err)}
	}
	for _, other := range w.Repos {
		if other.Dir == abs {
			what := "the main repo"
			if other.Name != "" {
				what = "repo " + other.Name
			}
			return nil, hcl.Diagnostics{errorAt(d.pathR, "Duplicate repo", "repo %q is the same directory as %s.", d.name, what)}
		}
	}
	r := &Repo{Name: d.name, Dir: abs, Range: d.rng}
	_, diags := w.readConfig(r, false)
	return r, diags
}

// within reports whether dir is base or inside it.
func within(base, dir string) bool {
	return dir == base || strings.HasPrefix(dir, base+string(filepath.Separator))
}
