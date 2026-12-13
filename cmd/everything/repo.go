package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/gc"
	"github.com/zoctl/everything/internal/label"
)

func (a *app) fmt(args []string) int {
	fs := a.flags("fmt", "[-check] [paths]", `Formats everything.hcl and BUILD.hcl files the way HCL's own formatter
does: two-space indents, and the equals signs of a run of arguments
lined up. Without paths it's every one in the workspace's main repo; a
path is a file or a directory to look under. It prints each file it
changes. A file that doesn't parse is an error and stays as it is.`)
	check := fs.Bool("check", false, "change nothing; list the files that aren't formatted and exit 1 if any are")
	paths, err := parse(fs, args)
	if err != nil {
		return flagExit(err)
	}
	var files []string
	if len(paths) == 0 {
		root, ok := a.root(false)
		if !ok {
			return 1
		}
		var ignore []string
		if w, _ := build.LoadConfig(root); w != nil && len(w.Repos) > 0 {
			ignore = w.Repos[0].Ignore
		}
		if files, err = hclFiles(root, ignore); err != nil {
			return a.fail(err)
		}
	}
	for _, p := range paths {
		p = abs(a.cwd, p)
		fi, err := os.Stat(p)
		if err != nil {
			return a.fail(err)
		}
		if !fi.IsDir() {
			files = append(files, p)
			continue
		}
		more, err := hclFiles(p, nil)
		if err != nil {
			return a.fail(err)
		}
		files = append(files, more...)
	}
	parser := map[string]*hcl.File{}
	var diags hcl.Diagnostics
	stale := 0
	for _, file := range files {
		src, err := os.ReadFile(file)
		if err != nil {
			return a.fail(err)
		}
		name := a.relPath(file)
		f, ds := hclsyntax.ParseConfig(src, name, hcl.InitialPos)
		if ds.HasErrors() {
			parser[name] = f
			diags = append(diags, ds...)
			continue
		}
		out := hclwrite.Format(src)
		if bytes.Equal(out, src) {
			continue
		}
		stale++
		fmt.Fprintln(a.stdout, name)
		if *check {
			continue
		}
		if err := os.WriteFile(file, out, 0o644); err != nil {
			return a.fail(err)
		}
	}
	if diags.HasErrors() {
		hcl.NewDiagnosticTextWriter(a.stderr, parser, 0, false).WriteDiagnostics(diags)
		return 1
	}
	if *check && stale > 0 {
		return 1
	}
	return 0
}

// relPath names a file relative to the working directory when it's
// under it.
func (a *app) relPath(file string) string {
	if r, err := filepath.Rel(a.cwd, file); err == nil && !strings.HasPrefix(r, "..") {
		return r
	}
	return file
}

// hclFiles lists the everything.hcl and BUILD.hcl files at or below
// dir, leaving out hidden directories, caches, the ignored ones (slash
// paths from dir) and other repos below it.
func hclFiles(dir string, ignore []string) ([]string, error) {
	skip := map[string]bool{}
	for _, d := range ignore {
		skip[filepath.Join(dir, filepath.FromSlash(d))] = true
	}
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p == dir {
				return nil
			}
			if strings.HasPrefix(d.Name(), ".") || skip[p] || gc.Tagged(p) || fileExists(filepath.Join(p, build.ConfigFile)) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == build.ConfigFile || d.Name() == build.BuildFile {
			out = append(out, p)
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

func (a *app) repo(args []string) int {
	const help = `Lists the workspace's repos, or adds one to its everything.hcl.

  everything repo                          list them: name, directory, source
  everything repo add name ../dir          a directory, relative to the workspace
  everything repo add name url [-rev r]    a git repository, at a tag, a
                                           branch or a commit

A git repo's files are fetched into the cache, one directory per
commit. The commit a tag or a branch is at (the default branch without
-rev) goes into everything.hcl.lock with the sha256 of its files, and
stays until everything lock -upgrade.`
	if len(args) > 0 && args[0] == "add" {
		return a.repoAdd(args[1:], help)
	}
	fs := a.flags("repo", "[add name path|url [-rev r]]", help)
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
	w, diags := build.LoadConfig(root)
	if diags.HasErrors() {
		a.printDiags(w, diags)
		return 1
	}
	for _, r := range w.Repos {
		name, src := "@"+r.Name, ""
		if r.Name == "" {
			name = "(main)"
		}
		if g := r.Git; g != nil {
			src = "  " + g.URL
			if g.Rev != "" && g.Rev != g.Commit {
				src += " " + g.Rev
			}
			src += " " + g.Commit[:12]
		}
		fmt.Fprintf(a.stdout, "%s  %s%s\n", name, r.Dir, src)
	}
	return 0
}

func (a *app) repoAdd(args []string, help string) int {
	fs := a.flags("repo add", "name path|url [-rev r]", help)
	rev := fs.String("rev", "", "the tag, branch or commit (all 40 hex digits) of a git repository (default its default branch)")
	rest, err := parse(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(rest) != 2 {
		fs.Usage()
		return 2
	}
	name, src := strings.TrimPrefix(rest[0], "@"), rest[1]
	if err := label.ValidRepo(name); err != nil {
		return a.fail(err)
	}
	root, ok := a.root(true)
	if !ok {
		return 1
	}
	file := filepath.Join(root, build.ConfigFile)
	old, err := os.ReadFile(file)
	if err != nil {
		return a.fail(err)
	}
	f, diags := hclwrite.ParseConfig(old, file, hcl.InitialPos)
	if diags.HasErrors() {
		return a.fail(diags)
	}
	body := f.Body()
	for _, b := range body.Blocks() {
		if b.Type() == "repo" && len(b.Labels()) == 1 && b.Labels()[0] == name {
			return a.fail(fmt.Errorf("%s already has a repo %q", build.ConfigFile, name))
		}
	}
	if len(old) > 0 {
		body.AppendNewline()
	}
	b := body.AppendNewBlock("repo", []string{name}).Body()
	if isGitURL(src) {
		b.SetAttributeValue("git", cty.StringVal(src))
		if *rev != "" {
			b.SetAttributeValue("rev", cty.StringVal(*rev))
		}
	} else {
		if *rev != "" {
			return a.fail(fmt.Errorf("-rev is for a git URL, and %s is a directory", src))
		}
		// As written when relative to the workspace, which is what the
		// file means by it.
		p := src
		if !filepath.IsAbs(p) {
			if p, err = filepath.Rel(root, abs(a.cwd, src)); err != nil {
				return a.fail(err)
			}
		}
		b.SetAttributeValue("path", cty.StringVal(filepath.ToSlash(p)))
	}
	if err := os.WriteFile(file, hclwrite.Format(f.Bytes()), 0o644); err != nil {
		return a.fail(err)
	}
	// Load it: a repo that isn't there, or a rev the remote lacks,
	// takes the block back out.
	w, diags := build.LoadConfig(root)
	if diags.HasErrors() {
		a.printDiags(w, diags)
		if err := os.WriteFile(file, old, 0o644); err != nil {
			return a.fail(err)
		}
		fmt.Fprintf(a.stderr, "everything: left %s as it was\n", build.ConfigFile)
		return 1
	}
	r := w.Repo(name)
	fmt.Fprintf(a.stdout, "@%s  %s\n", name, r.Dir)
	return 0
}

// isGitURL tells a git URL from a directory: a scheme, or an scp-like
// user@host:path.
func isGitURL(s string) bool {
	if strings.Contains(s, "://") {
		return true
	}
	if i := strings.Index(s, ":"); i > 0 && strings.Contains(s[:i], "@") && !strings.ContainsAny(s[:i], `/\`) {
		return true
	}
	return false
}
