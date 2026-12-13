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
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"github.com/zoctl/everything/internal/gc"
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

	// A directory's .proto files, inferred too. It runs nothing unless
	// a rule block gives it a cmd: what uses it gets the files.
	KindProtoLibrary = "proto_library"
)

var builtinKinds = map[string]bool{
	KindGenrule: true, KindTest: true, KindGroup: true,
	KindGoModule: true, KindGoLibrary: true, KindGoBinary: true, KindGoTest: true,
	KindProtoLibrary: true,
}

// Languages are what targets are inferred for, each of which a repo's
// gen block can turn off.
var Languages = []string{"go", "proto"}

// CToolchain is the toolchain whose presence beside go on a target
// turns cgo on.
const CToolchain = "cc"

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
	// Remote is the workspace's remote block, nil without one.
	Remote *Remote
	// Cache is the workspace's cache block, nil without one.
	Cache *Cache
	// Warnings are what's odd about the code targets were inferred
	// from, like a directory with two Go packages, which loading leaves
	// out.
	Warnings []string

	parser *hclparse.Parser
	dirs   map[*Repo][]string
	// protos are each repo's .proto files by directory, found on the
	// walk for dirs.
	protos map[*Repo]map[string][]string
	// repoLocks are the lock's repo entries by name, and lockStale says
	// loading resolved a commit the lock doesn't have.
	repoLocks map[string]GitRepo
	lockStale bool
}

// A Repo is one source tree with its own labels: //pkg:name inside it,
// @name//pkg:name from elsewhere.
type Repo struct {
	Name   string
	Dir    string
	Ignore []string // directories to skip, slash paths from Dir
	// Infer is false when the repo's everything.hcl says infer = false:
	// its targets are only the ones in its BUILD.hcl files.
	Infer bool
	// Off are the languages the repo's gen block turns off: no targets
	// are inferred for them, and gen leaves theirs alone.
	Off      map[string]bool
	Rules    map[string]*Rule
	Packages []string // sorted
	Range    hcl.Range
	// Git is where a repo fetched from git comes from, nil for one
	// that's a directory.
	Git *GitRepo
}

// A Remote is the workspace's remote block: the Remote Execution API
// server its builds use.
type Remote struct {
	Cache string // the server whose cache builds read and add to
	Exec  string // the server that runs the actions, and caches them
	// NoUpload is upload = false: what runs here isn't added to the
	// cache.
	NoUpload bool
	// CA and TokenFile are files, absolute: certificates to trust for
	// the server, and the token to bring it.
	CA        string
	TokenFile string
	// Cert and Key are files, absolute: the certificate to bring a
	// server that wants one, and its key.
	Cert  string
	Key   string
	Range hcl.Range
}

// A Cache is the workspace's cache block: where the cache is and its
// limits, unless the environment says otherwise.
type Cache struct {
	// Dir is the cache's directory, absolute, "" for the default.
	Dir string
	// Size is the size limit in bytes, under 0 for none, when HasSize.
	Size    int64
	HasSize bool
	// Age is how long an entry stays unused, 0 for ever, when HasAge.
	Age    time.Duration
	HasAge bool
	Range  hcl.Range
}

// Lang reports whether targets are worked out for a language in r.
func (r *Repo) Lang(name string) bool { return !r.Off[name] }

// A GitRepo is a repo block's git source: a URL, the rev it names (a
// tag, a branch or a commit, the default branch without one), and what
// the lock holds for it: the commit that's checked out and the sha256
// of its files.
type GitRepo struct {
	URL    string
	Rev    string
	Commit string
	SHA256 string
}

// A GitSource fetches repos from git.
type GitSource interface {
	// Resolve returns the commit a tag or branch of the repository at
	// url is at, its default branch's for "HEAD".
	Resolve(url, rev string) (string, error)
	// Checkout returns a directory holding the repository's files at
	// commit, and their sha256.
	Checkout(url, commit string) (dir, sum string, err error)
}

// Git is what loading uses for repo blocks with a git URL. Commands set
// it; without one such a repo is an error.
var Git GitSource

// UpgradeRepos makes loading resolve every git repo's rev again
// instead of taking the lock's commit.
var UpgradeRepos bool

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
	// Cgo says the target compiles C through cgo, so it takes the cc
	// toolchain as well as its kind's.
	Cgo bool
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
	w := &Workspace{parser: hclparse.NewParser(), Toolchains: map[string]*Toolchain{}, dirs: map[*Repo][]string{}, protos: map[*Repo]map[string][]string{}}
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
	if !diags.HasErrors() {
		// A lock entry for a repo that's gone goes too.
		for name := range w.repoLocks {
			if r := w.Repo(name); r == nil || r.Git == nil {
				w.lockStale = true
			}
		}
	}
	if w.lockStale && !diags.HasErrors() {
		if _, err := w.WriteLock(); err != nil {
			diags = append(diags, errorf("Can't write "+LockFile, "%v", err))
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
	// git and rev are a repo fetched from git, instead of path.
	git, rev string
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
		case "gen":
			diags = append(diags, readGenBlock(b, ctx, r)...)
		case "cache":
			// A repo's own is for its use as a workspace.
			if !root {
				continue
			}
			diags = append(diags, w.addCache(b, ctx, r.Dir)...)
		case "remote":
			// A repo's own is for its use as a workspace.
			if !root {
				continue
			}
			if w.Remote != nil {
				diags = append(diags, errorAt(b.DefRange(), "Duplicate remote block", "The remote block is already at %s.", where(w.Remote.Range)))
				continue
			}
			rem, ds := readRemoteBlock(b, ctx, r.Dir)
			diags = append(diags, ds...)
			w.Remote = rem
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
			diags = append(diags, errorAt(b.TypeRange, "Unsupported block type", "%s takes repo, rule, toolchain, gen, cache and remote blocks, not %s.", ConfigFile, b.Type))
		}
	}
	return decls, diags
}

// readGenBlock reads gen { go = false }: the languages a repo has no
// targets worked out for.
func readGenBlock(b *hclsyntax.Block, ctx *hcl.EvalContext, r *Repo) hcl.Diagnostics {
	var diags hcl.Diagnostics
	if len(b.Labels) != 0 {
		return append(diags, errorAt(b.DefRange(), "Invalid gen block", "A gen block has no label: gen { go = false }."))
	}
	for _, nb := range b.Body.Blocks {
		diags = append(diags, unsupportedBlock(nb, "A gen block"))
	}
	for _, a := range sortedAttrs(b.Body) {
		if !slices.Contains(Languages, a.Name) {
			diags = append(diags, errorAt(a.NameRange, "Unsupported argument", "A gen block turns languages on and off, and %s isn't one: it's %s.", a.Name, strings.Join(Languages, " or ")))
			continue
		}
		on, ds := evalBool(a, ctx)
		diags = append(diags, ds...)
		if ds.HasErrors() {
			continue
		}
		if r.Off == nil {
			r.Off = map[string]bool{}
		}
		r.Off[a.Name] = !on
	}
	return diags
}

// configPath is a path an everything.hcl in dir names: absolute, under
// the home directory with ~/, or relative to dir. "" stays "".
func configPath(dir, s string) string {
	switch {
	case s == "" || filepath.IsAbs(s):
		return s
	case strings.HasPrefix(s, "~/"):
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, s[2:])
		}
	}
	return filepath.Join(dir, filepath.FromSlash(s))
}

// LoadCache reads only the cache block of root's everything.hcl. Where
// the cache is has to be known before loading, which fetches git repos
// into it, and by the commands that load nothing. The rest of the file
// is left for loading to check.
func LoadCache(root string) (*Workspace, hcl.Diagnostics) {
	w := &Workspace{parser: hclparse.NewParser(), Root: root}
	abs, err := realDir(root)
	if err != nil {
		return w, hcl.Diagnostics{errorf("No workspace", "%v", err)}
	}
	w.Root = abs
	file := filepath.Join(abs, ConfigFile)
	src, err := os.ReadFile(file)
	if err != nil {
		return w, hcl.Diagnostics{errorf("Can't read "+ConfigFile, "%v", err)}
	}
	f, diags := w.parser.ParseHCL(src, w.display(file))
	if diags.HasErrors() {
		return w, diags
	}
	ctx := &hcl.EvalContext{Functions: funcs()}
	for _, b := range f.Body.(*hclsyntax.Body).Blocks {
		if b.Type == "cache" {
			diags = append(diags, w.addCache(b, ctx, abs)...)
		}
	}
	return w, diags
}

// addCache reads a cache block into w, which takes one.
func (w *Workspace) addCache(b *hclsyntax.Block, ctx *hcl.EvalContext, dir string) hcl.Diagnostics {
	if w.Cache != nil {
		return hcl.Diagnostics{errorAt(b.DefRange(), "Duplicate cache block", "The cache block is already at %s.", where(w.Cache.Range))}
	}
	c, diags := readCacheBlock(b, ctx, dir)
	w.Cache = c
	return diags
}

// readCacheBlock reads cache { size = "10G" }: where the cache is and
// its limits, unless the environment names others.
func readCacheBlock(b *hclsyntax.Block, ctx *hcl.EvalContext, dir string) (*Cache, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	c := &Cache{Range: b.DefRange()}
	if len(b.Labels) != 0 {
		return c, append(diags, errorAt(b.DefRange(), "Invalid cache block", "A cache block has no label: cache { size = \"10G\" }."))
	}
	for _, nb := range b.Body.Blocks {
		diags = append(diags, unsupportedBlock(nb, "A cache block"))
	}
	for _, a := range sortedAttrs(b.Body) {
		if a.Name != "dir" && a.Name != "size" && a.Name != "age" {
			diags = append(diags, errorAt(a.NameRange, "Unsupported argument", "A cache block takes dir, size and age, not %s.", a.Name))
			continue
		}
		s, ds := evalString(a, ctx)
		diags = append(diags, ds...)
		if ds.HasErrors() {
			continue
		}
		var err error
		switch a.Name {
		case "dir":
			c.Dir = configPath(dir, s)
		case "size":
			c.Size, err = gc.ParseSize(s)
			c.HasSize = err == nil
		case "age":
			c.Age, err = gc.ParseAge(s)
			c.HasAge = err == nil
		}
		if err != nil {
			diags = append(diags, errorAt(a.Expr.Range(), "Invalid cache block", "%s: %v.", a.Name, err))
		}
	}
	return c, diags
}

// readRemoteBlock reads remote { cache = "grpcs://..." }: the server
// builds use, unless a flag or the environment names another.
func readRemoteBlock(b *hclsyntax.Block, ctx *hcl.EvalContext, dir string) (*Remote, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	if len(b.Labels) != 0 {
		return nil, append(diags, errorAt(b.DefRange(), "Invalid remote block", "A remote block has no label: remote { cache = \"grpcs://host:port\" }."))
	}
	for _, nb := range b.Body.Blocks {
		diags = append(diags, unsupportedBlock(nb, "A remote block"))
	}
	rem := &Remote{Range: b.DefRange()}
	file := func(s string) string { return configPath(dir, s) }
	for _, a := range sortedAttrs(b.Body) {
		var ds hcl.Diagnostics
		switch a.Name {
		case "cache":
			rem.Cache, ds = evalString(a, ctx)
		case "exec":
			rem.Exec, ds = evalString(a, ctx)
		case "ca":
			rem.CA, ds = evalString(a, ctx)
			rem.CA = file(rem.CA)
		case "token_file":
			rem.TokenFile, ds = evalString(a, ctx)
			rem.TokenFile = file(rem.TokenFile)
		case "cert":
			rem.Cert, ds = evalString(a, ctx)
			rem.Cert = file(rem.Cert)
		case "key":
			rem.Key, ds = evalString(a, ctx)
			rem.Key = file(rem.Key)
		case "upload":
			var on bool
			on, ds = evalBool(a, ctx)
			rem.NoUpload = !on && !ds.HasErrors()
		default:
			ds = hcl.Diagnostics{errorAt(a.NameRange, "Unsupported argument", "A remote block takes cache, exec, upload, ca, token_file, cert and key, not %s.", a.Name)}
		}
		diags = append(diags, ds...)
	}
	for _, u := range []struct{ name, url string }{{"cache", rem.Cache}, {"exec", rem.Exec}} {
		if u.url != "" && !strings.HasPrefix(u.url, "grpc://") && !strings.HasPrefix(u.url, "grpcs://") {
			diags = append(diags, errorAt(b.DefRange(), "Invalid remote block", "%s is %q, which isn't grpc://host:port or grpcs://host:port.", u.name, u.url))
		}
	}
	if rem.Cache != "" && rem.Exec != "" && rem.Cache != rem.Exec {
		diags = append(diags, errorAt(b.DefRange(), "Invalid remote block", "cache and exec name two servers; the one that runs the actions is the cache too, so exec alone will do."))
	}
	return rem, diags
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
	set := map[string]hcl.Range{}
	for _, a := range sortedAttrs(b.Body) {
		var dst *string
		switch a.Name {
		case "path":
			dst = &d.path
		case "git":
			dst = &d.git
		case "rev":
			dst = &d.rev
		default:
			diags = append(diags, unsupportedAttr(a, "A repo block"))
			continue
		}
		s, ds := evalString(a, ctx)
		diags = append(diags, ds...)
		*dst, set[a.Name] = s, a.Expr.Range()
		if a.Name == "path" || a.Name == "git" {
			d.pathR = a.Expr.Range()
		}
	}
	if diags.HasErrors() {
		return d, diags
	}
	switch {
	case d.path == "" && d.git == "":
		diags = append(diags, errorAt(b.DefRange(), "Missing path", "repo %q needs a path to its directory, relative to %s, or a git URL.", d.name, ConfigFile))
	case d.path != "" && d.git != "":
		diags = append(diags, errorAt(set["git"], "Invalid repo block", "repo %q has a path and a git URL; it's one or the other.", d.name))
	case d.git == "" && d.rev != "":
		diags = append(diags, errorAt(set["rev"], "Invalid repo block", "repo %q has a rev but no git URL.", d.name))
	case strings.HasPrefix(d.git, "-") || strings.HasPrefix(d.rev, "-"):
		diags = append(diags, errorAt(b.DefRange(), "Invalid repo block", "repo %q: a git URL or rev can't start with a dash.", d.name))
	}
	return d, diags
}

// ValidCommit reports whether s is a whole commit: 40 hex digits.
func ValidCommit(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// gitDir returns the directory of a repo fetched from git: at the rev
// when it's a commit, else at the lock's commit, else at what the rev
// resolves to now. What it checks out has to match the lock's sha256.
func (w *Workspace) gitDir(d repoDecl) (string, *GitRepo, hcl.Diagnostics) {
	fail := func(format string, args ...any) (string, *GitRepo, hcl.Diagnostics) {
		return "", nil, hcl.Diagnostics{errorAt(d.pathR, "Can't fetch repo", "repo %q: %s.", d.name, fmt.Sprintf(format, args...))}
	}
	if Git == nil {
		return fail("it comes from git, which this command can't fetch")
	}
	g := &GitRepo{URL: d.git, Rev: d.rev}
	l, locked := w.repoLocks[d.name]
	locked = locked && l.URL == g.URL && l.Rev == g.Rev
	switch {
	case ValidCommit(d.rev):
		g.Commit = d.rev
	case locked && !UpgradeRepos:
		g.Commit = l.Commit
	default:
		rev := g.Rev
		if rev == "" {
			rev = "HEAD"
		}
		c, err := Git.Resolve(g.URL, rev)
		if err != nil {
			return fail("%v", err)
		}
		g.Commit = c
	}
	dir, sum, err := Git.Checkout(g.URL, g.Commit)
	if err != nil {
		return fail("%v", err)
	}
	if locked && l.Commit == g.Commit && l.SHA256 != "" && l.SHA256 != sum {
		return fail("the files of commit %s have the sha256 %s, and %s says %s; if that's right, remove its entry there", g.Commit, sum, LockFile, l.SHA256)
	}
	g.SHA256 = sum
	if !locked || l != *g {
		w.lockStale = true
	}
	return dir, g, nil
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
	var git *GitRepo
	if d.git != "" {
		var diags hcl.Diagnostics
		if dir, git, diags = w.gitDir(d); diags.HasErrors() {
			return nil, diags
		}
	}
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
	r := &Repo{Name: d.name, Dir: abs, Range: d.rng, Git: git}
	_, diags := w.readConfig(r, false)
	return r, diags
}

// within reports whether dir is base or inside it.
func within(base, dir string) bool {
	return dir == base || strings.HasPrefix(dir, base+string(filepath.Separator))
}
