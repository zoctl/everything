package gen

import (
	"bufio"
	"bytes"
	"fmt"
	"go/build/constraint"
	"go/parser"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/gc"
	"github.com/zoctl/everything/internal/glob"
	"github.com/zoctl/everything/internal/label"
)

// A goModule is a go.mod in one of the workspace's repos.
type goModule struct {
	repo *build.Repo
	dir  string // slash path from the repo root
	path string // the module path
	sum  bool   // there's a go.sum beside it
	// goMinor is N in the go 1.N line: every Go that builds the module
	// has the go1.N release tag and those before it.
	goMinor int
}

func (m *goModule) label() label.Label {
	return label.Label{Repo: m.repo.Name, Pkg: m.dir, Name: goModName}
}

// goModName is the go_module target's name in a module's root package.
const goModName = "go_mod"

// A goPkg is one directory of Go files.
type goPkg struct {
	mod        *goModule
	dir        string // slash path from the repo root
	importPath string
	name       string // the package clause of the non-test files
	srcs       []string
	testSrcs   []string
	imports    []string
	testImps   []string // the tests', in-package and _test
	embeds     []string // files go:embed puts in the package
	testEmbeds []string
	testFiles  []string // files beside the tests that they name
	testdata   bool     // testdata has files the tests can read
	cgo        bool     // a file of it imports "C"
	needsCgo   int8     // cgo or something it imports is: 0 unknown, 1 yes, -1 no
}

func (p *goPkg) target() string {
	return targetName(p.importPath)
}

func (p *goPkg) label() label.Label {
	return label.Label{Repo: p.mod.repo.Name, Pkg: p.dir, Name: p.target()}
}

// targetName names a package's target after its import path's last
// element, so //app/store means //app/store:store.
func targetName(importPath string) string {
	name := path.Base(importPath)
	if label.ValidName(name) == nil {
		return name
	}
	name = strings.Map(func(r rune) rune {
		if r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.') {
			return r
		}
		return '_'
	}, name)
	if label.ValidName(name) != nil {
		return "lib"
	}
	return name
}

// goSkip reports whether Go itself leaves rel out: testdata, vendor and
// directories starting with _ or a dot.
func goSkip(rel string) bool {
	for _, e := range strings.Split(rel, "/") {
		if e == "testdata" || e == "vendor" || strings.HasPrefix(e, "_") || strings.HasPrefix(e, ".") {
			return true
		}
	}
	return false
}

// otherSrcs are files beside the Go files that go build compiles too.
var otherSrcs = map[string]bool{".s": true, ".S": true, ".c": true, ".h": true, ".cc": true, ".cpp": true, ".cxx": true, ".hh": true, ".hpp": true, ".hxx": true, ".m": true, ".syso": true}

// scanGo finds r's Go modules and packages among dirs, the directories
// the loader would see, reading Go files through c when it isn't nil.
func scanGo(r *build.Repo, dirs []string, outs map[string][]string, c *scanCache) ([]*goModule, []*goPkg, []string) {
	var warns []string
	mods := map[string]*goModule{}
	var modList []*goModule
	for _, d := range dirs {
		abs := filepath.Join(r.Dir, filepath.FromSlash(d))
		src, err := os.ReadFile(filepath.Join(abs, "go.mod"))
		if err != nil {
			continue
		}
		mp, minor := modulePath(src)
		if mp == "" {
			warns = append(warns, fmt.Sprintf("%s: no module line", filepath.Join(abs, "go.mod")))
			continue
		}
		_, err = os.Stat(filepath.Join(abs, "go.sum"))
		m := &goModule{repo: r, dir: d, path: mp, sum: err == nil, goMinor: minor}
		mods[d] = m
		modList = append(modList, m)
	}
	var pkgs []*goPkg
	for _, d := range dirs {
		if goSkip(d) {
			continue
		}
		m := nearestModule(mods, d)
		if m == nil {
			continue
		}
		p, w := readGoDir(r, d, m, goOuts(outs[d]), c)
		warns = append(warns, w...)
		if p != nil {
			pkgs = append(pkgs, p)
		}
	}
	return modList, pkgs, warns
}

func nearestModule(mods map[string]*goModule, dir string) *goModule {
	for d := dir; ; d = path.Dir(d) {
		if d == "." {
			d = ""
		}
		if m := mods[d]; m != nil {
			return m
		}
		if d == "" {
			return nil
		}
	}
}

// modulePath reads the module line of a go.mod, and N from its go 1.N
// line (0 without one).
func modulePath(src []byte) (string, int) {
	var mod string
	minor := 0
	sc := bufio.NewScanner(bytes.NewReader(src))
	for sc.Scan() {
		line := sc.Text()
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		switch f[0] {
		case "module":
			mod = f[1]
			if s, err := strconv.Unquote(f[1]); err == nil {
				mod = s
			}
		case "go":
			v, ok := strings.CutPrefix(f[1], "1.")
			v, _, _ = strings.Cut(v, ".")
			if n, err := strconv.Atoi(v); ok && err == nil {
				minor = n
			}
		}
	}
	return mod, minor
}

// goOuts keeps the Go files among a package's outs that are in its own
// directory: what a target there makes for the package to compile.
func goOuts(outs []string) []string {
	var out []string
	for _, o := range outs {
		if strings.HasSuffix(o, ".go") && !strings.Contains(o, "/") && !strings.HasPrefix(o, ".") && !strings.HasPrefix(o, "_") {
			out = append(out, o)
		}
	}
	return out
}

// readGoDir reads the Go files in one directory, nil when there are
// none. made are the Go files its BUILD.hcl targets make: they're in
// the package whether or not they're there yet, and since they can't
// be read their imports are for the BUILD.hcl to add.
func readGoDir(r *build.Repo, dir string, m *goModule, made []string, c *scanCache) (*goPkg, []string) {
	abs := filepath.Join(r.Dir, filepath.FromSlash(dir))
	entries, err := os.ReadDir(abs)
	if err != nil {
		return nil, []string{err.Error()}
	}
	importPath := m.path
	if dir != m.dir {
		rel := strings.TrimPrefix(dir, m.dir)
		importPath = m.path + "/" + strings.TrimPrefix(rel, "/")
	}
	p := &goPkg{mod: m, dir: dir, importPath: importPath}
	var warns []string
	var others []string
	imports := map[string]bool{}
	testImps := map[string]bool{}
	var embeds, testEmbeds, testNames []string
	names := map[string][]string{}
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_") {
			if e.IsDir() && n == "testdata" {
				p.testdata = hasFiles(filepath.Join(abs, n))
			}
			continue
		}
		if !strings.HasSuffix(n, ".go") {
			if otherSrcs[path.Ext(n)] {
				others = append(others, n)
			}
			continue
		}
		f, err := c.read(filepath.Join(abs, n))
		if err != nil {
			warns = append(warns, err.Error())
			continue
		}
		if !f.builds(m.goMinor) {
			continue
		}
		if strings.HasSuffix(n, "_test.go") {
			p.testSrcs = append(p.testSrcs, n)
			for _, i := range f.imports {
				testImps[i] = true
			}
			testEmbeds = append(testEmbeds, f.embeds...)
			testNames = append(testNames, f.names...)
			continue
		}
		names[f.pkg] = append(names[f.pkg], n)
		p.srcs = append(p.srcs, n)
		p.cgo = p.cgo || f.cgo
		for _, i := range f.imports {
			imports[i] = true
		}
		embeds = append(embeds, f.embeds...)
	}
	for _, n := range made {
		switch {
		case slices.Contains(p.srcs, n) || slices.Contains(p.testSrcs, n):
		case strings.HasSuffix(n, "_test.go"):
			p.testSrcs = append(p.testSrcs, n)
		default:
			p.srcs = append(p.srcs, n)
		}
	}
	if len(p.srcs) == 0 && len(p.testSrcs) == 0 {
		return nil, warns
	}
	if len(names) > 1 {
		var all []string
		for n, files := range names {
			all = append(all, fmt.Sprintf("%s (%s)", n, strings.Join(files, ", ")))
		}
		sort.Strings(all)
		return nil, append(warns, fmt.Sprintf("%s: more than one package: %s", abs, strings.Join(all, ", ")))
	}
	for n := range names {
		p.name = n
	}
	if len(p.srcs) > 0 {
		p.srcs = append(p.srcs, others...)
	}
	p.imports = keys(imports)
	p.testImps = keys(testImps)
	var w []string
	p.embeds, w = resolveEmbeds(abs, embeds)
	warns = append(warns, w...)
	p.testEmbeds, w = resolveEmbeds(abs, testEmbeds)
	warns = append(warns, w...)
	p.testFiles = namedFiles(abs, entries, testNames, p.testdata)
	sort.Strings(p.srcs)
	sort.Strings(p.testSrcs)
	return p, warns
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// hasFiles reports whether dir has a file the loader's glob would see.
func hasFiles(dir string) bool {
	found := false
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || found {
			return filepath.SkipDir
		}
		if d.IsDir() {
			if p != dir && (strings.HasPrefix(d.Name(), ".") || exists(filepath.Join(p, build.ConfigFile)) || exists(filepath.Join(p, build.BuildFile)) || gc.Tagged(p)) {
				return filepath.SkipDir
			}
			return nil
		}
		found = true
		return filepath.SkipAll
	})
	return found
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

type goFile struct {
	pkg     string
	imports []string
	embeds  []string // go:embed patterns
	build   []string // //go:build lines
	names   []string // a test's strings that could name a file
	cgo     bool     // it imports "C"
}

// builds reports whether some build of a module whose go line is
// 1.goMinor compiles f: false for //go:build ignore, or for !go1.21
// in a module that needs Go 1.21 or later.
func (f *goFile) builds(goMinor int) bool {
	for _, line := range f.build {
		if x, err := constraint.Parse(line); err == nil && !satisfiable(x, goMinor) {
			return false
		}
	}
	return true
}

func readGoFile(name string) (*goFile, error) {
	src, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.ImportsOnly|parser.ParseComments)
	if err != nil {
		return nil, err
	}
	gf := &goFile{pkg: f.Name.Name}
	for _, cg := range f.Comments {
		if cg.Pos() > f.Package {
			break
		}
		for _, c := range cg.List {
			if constraint.IsGoBuild(c.Text) {
				gf.build = append(gf.build, c.Text)
			}
		}
	}
	for _, i := range f.Imports {
		p, err := strconv.Unquote(i.Path.Value)
		if err != nil {
			continue
		}
		if p == "C" {
			gf.cgo = true
			continue
		}
		gf.imports = append(gf.imports, p)
	}
	if strings.HasSuffix(name, "_test.go") {
		gf.names = fileNames(fset, name, src)
	}
	if !bytes.Contains(src, []byte("//go:embed")) {
		return gf, nil
	}
	// The directives are comments: a whole parse tells them from
	// strings that happen to hold //go:embed.
	f, err = parser.ParseFile(fset, name, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			rest, ok := strings.CutPrefix(c.Text, "//go:embed")
			if !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t') {
				continue
			}
			pats, err := embedArgs(rest)
			if err != nil {
				return nil, fmt.Errorf("%s: %v", name, err)
			}
			gf.embeds = append(gf.embeds, pats...)
		}
	}
	return gf, nil
}

// fileNames lists the string literals in a test's source that could be
// a file's path relative to its package, as in os.ReadFile("data.sh"):
// go test runs a test in its package's directory. Which ones name a
// file is up to namedFiles, at every load.
func fileNames(fset *token.FileSet, name string, src []byte) []string {
	var s scanner.Scanner
	s.Init(fset.AddFile(name, -1, len(src)), src, nil, 0)
	seen := map[string]bool{}
	var out []string
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if tok != token.STRING {
			continue
		}
		v, err := strconv.Unquote(lit)
		if err != nil {
			continue
		}
		v = strings.TrimPrefix(v, "./")
		if seen[v] || !maybeFile(v) {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// maybeFile reports whether s could be a file below a package other
// than a Go file, which the targets have anyway.
func maybeFile(s string) bool {
	if len(s) > 200 || s == "." || !fs.ValidPath(s) || strings.HasSuffix(s, ".go") {
		return false
	}
	for _, r := range s {
		if r < ' ' || r == 0x7f {
			return false
		}
	}
	return true
}

// namedFiles returns the names that are files in dir, whose entries
// are those given: plain files or below a directory there, but not in
// testdata when its glob has them already, or anywhere hidden.
func namedFiles(dir string, entries []fs.DirEntry, names []string, testdata bool) []string {
	if len(names) == 0 {
		return nil
	}
	files, dirs := map[string]bool{}, map[string]bool{}
	for _, e := range entries {
		if e.IsDir() {
			dirs[e.Name()] = true
		} else {
			files[e.Name()] = e.Type().IsRegular()
		}
	}
	seen := map[string]bool{}
	for _, n := range names {
		first, _, sub := strings.Cut(n, "/")
		if dotPath(n) || (testdata && first == "testdata") {
			continue
		}
		if regular, ok := files[n]; ok && regular {
			seen[n] = true
			continue
		}
		// A link, or a file below a directory: only these need a stat.
		if _, ok := files[n]; !ok && !(sub && dirs[first]) {
			continue
		}
		if fi, err := os.Stat(filepath.Join(dir, filepath.FromSlash(n))); err == nil && fi.Mode().IsRegular() {
			seen[n] = true
		}
	}
	return keys(seen)
}

func dotPath(rel string) bool {
	for _, e := range strings.Split(rel, "/") {
		if strings.HasPrefix(e, ".") {
			return true
		}
	}
	return false
}

// satisfiable reports whether some set of tags without ignore, and with
// the release tags up to go1.goMinor, makes x true. Files behind
// //go:build ignore, or a constraint nothing meets, aren't part of any
// build.
func satisfiable(x constraint.Expr, goMinor int) bool {
	tags := map[string]bool{}
	fixed := map[string]bool{"ignore": false}
	x.Eval(func(t string) bool {
		if v, ok := strings.CutPrefix(t, "go1."); ok && goMinor > 0 {
			if n, err := strconv.Atoi(v); err == nil && n <= goMinor {
				fixed[t] = true
			}
		}
		if _, ok := fixed[t]; !ok {
			tags[t] = true
		}
		return true
	})
	names := keys(tags)
	if len(names) > 16 {
		return true
	}
	for bits := 0; bits < 1<<len(names); bits++ {
		on := map[string]bool{}
		for t, v := range fixed {
			on[t] = v
		}
		for i, n := range names {
			on[n] = bits&(1<<i) != 0
		}
		if x.Eval(func(t string) bool { return on[t] }) {
			return true
		}
	}
	return false
}

// embedArgs splits a go:embed line's patterns, plain or quoted.
func embedArgs(s string) ([]string, error) {
	var out []string
	s = strings.TrimSpace(s)
	for s != "" {
		var arg string
		switch s[0] {
		case '"', '`':
			end := strings.IndexByte(s[1:], s[0])
			if end < 0 {
				return nil, fmt.Errorf("go:embed: unterminated %c", s[0])
			}
			q := s[:end+2]
			u, err := strconv.Unquote(q)
			if err != nil {
				return nil, fmt.Errorf("go:embed: %v", err)
			}
			arg, s = u, s[end+2:]
		default:
			i := strings.IndexAny(s, " \t")
			if i < 0 {
				i = len(s)
			}
			arg, s = s[:i], s[i:]
		}
		out = append(out, arg)
		s = strings.TrimSpace(s)
	}
	return out, nil
}

// resolveEmbeds lists the files go:embed patterns take from dir, the way
// the go command does: a directory brings the files below it, leaving
// out names starting with . or _ unless the pattern starts with all:.
func resolveEmbeds(dir string, patterns []string) ([]string, []string) {
	var warns []string
	seen := map[string]bool{}
	for _, pat := range patterns {
		all := false
		if p, ok := strings.CutPrefix(pat, "all:"); ok {
			pat, all = p, true
		}
		matches, err := filepath.Glob(filepath.Join(dir, filepath.FromSlash(pat)))
		if err != nil || len(matches) == 0 {
			warns = append(warns, fmt.Sprintf("%s: go:embed %s matches nothing", dir, pat))
			continue
		}
		for _, m := range matches {
			fi, err := os.Stat(m)
			if err != nil {
				continue
			}
			if !fi.IsDir() {
				rel, _ := filepath.Rel(dir, m)
				seen[filepath.ToSlash(rel)] = true
				continue
			}
			files, err := glob.Files(m, nil)
			if err != nil {
				warns = append(warns, err.Error())
				continue
			}
			base, _ := filepath.Rel(dir, m)
			for _, f := range files {
				if !all && hiddenPath(f) {
					continue
				}
				seen[path.Join(filepath.ToSlash(base), f)] = true
			}
		}
	}
	return keys(seen), warns
}

func hiddenPath(rel string) bool {
	for _, e := range strings.Split(rel, "/") {
		if strings.HasPrefix(e, ".") || strings.HasPrefix(e, "_") {
			return true
		}
	}
	return false
}
