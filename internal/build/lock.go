package build

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
)

// LockFile, beside the workspace's everything.hcl, holds what was picked
// for its toolchains without a sha256 of their own: the version, for go
// with a constraint or none, and each platform's archive sha256. It's
// written by everything and kept in version control, so every machine
// builds with the same archives.
const LockFile = "everything.hcl.lock"

const lockHeader = `# What everything picked for the toolchains in everything.hcl that don't
# give their own sha256, and for its git repos, the commit and the
# sha256 of its files. everything writes it; keep it in version control.

`

// readLock gives the workspace's toolchains what the lock has for them.
// An entry whose version the block no longer allows is left out, to be
// picked again.
func (w *Workspace) readLock() hcl.Diagnostics {
	file := filepath.Join(w.Root, LockFile)
	src, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return hcl.Diagnostics{errorf("Can't read "+LockFile, "%v", err)}
	}
	f, diags := w.parser.ParseHCL(src, w.display(file))
	if diags.HasErrors() {
		return diags
	}
	body := f.Body.(*hclsyntax.Body)
	for _, a := range sortedAttrs(body) {
		diags = append(diags, unsupportedAttr(a, LockFile))
	}
	ctx := &hcl.EvalContext{}
	w.repoLocks = map[string]GitRepo{}
	for _, b := range body.Blocks {
		if b.Type == "repo" && len(b.Labels) == 1 {
			var g GitRepo
			for _, a := range sortedAttrs(b.Body) {
				var ds hcl.Diagnostics
				switch a.Name {
				case "git":
					g.URL, ds = evalString(a, ctx)
				case "rev":
					g.Rev, ds = evalString(a, ctx)
				case "commit":
					g.Commit, ds = evalString(a, ctx)
				case "sha256":
					g.SHA256, ds = evalString(a, ctx)
				default:
					ds = hcl.Diagnostics{unsupportedAttr(a, "A lock entry")}
				}
				diags = append(diags, ds...)
			}
			if !ValidCommit(g.Commit) {
				diags = append(diags, errorAt(b.DefRange(), "Invalid lock entry", "repo %q has no commit of 40 hex digits.", b.Labels[0]))
				continue
			}
			w.repoLocks[b.Labels[0]] = g
			continue
		}
		if b.Type != "toolchain" || len(b.Labels) != 1 {
			diags = append(diags, errorAt(b.DefRange(), "Invalid lock entry", "%s holds toolchain \"name\" { version, sha256 } and repo \"name\" { git, rev, commit, sha256 } blocks only.", LockFile))
			continue
		}
		var version string
		var sums map[string]string
		for _, a := range sortedAttrs(b.Body) {
			var ds hcl.Diagnostics
			switch a.Name {
			case "version":
				version, ds = evalString(a, ctx)
			case "sha256":
				sums, ds = evalSHA256(a, ctx)
			default:
				ds = hcl.Diagnostics{unsupportedAttr(a, "A lock entry")}
			}
			diags = append(diags, ds...)
		}
		tc := w.Toolchains[b.Labels[0]]
		if tc == nil || tc.Pinned || tc.System || !tc.Allows(version) || diags.HasErrors() {
			continue
		}
		if err := tc.Lock(version, sums); err != nil {
			diags = append(diags, errorAt(b.DefRange(), "Invalid lock entry", "%v", err))
		}
	}
	return diags
}

// WriteLock writes the lock file from the workspace's toolchains, or
// removes it when there's nothing to lock, and says whether that changed
// it.
func (w *Workspace) WriteLock() (bool, error) {
	file := filepath.Join(w.Root, LockFile)
	src := w.lockFile()
	old, err := os.ReadFile(file)
	switch {
	case err == nil && bytes.Equal(old, src):
		return false, nil
	case src == nil && os.IsNotExist(err):
		return false, nil
	case src == nil:
		return true, os.Remove(file)
	}
	tmp, err := os.CreateTemp(w.Root, "."+LockFile+".*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(src); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return false, err
	}
	return true, os.Rename(tmp.Name(), file)
}

// lockFile returns the lock file's contents, nil when no toolchain or
// repo needs an entry.
func (w *Workspace) lockFile() []byte {
	var names []string
	for n, tc := range w.Toolchains {
		if !tc.Pinned && len(tc.SHA256s) > 0 {
			names = append(names, n)
		}
	}
	var repos []*Repo
	for _, r := range w.Repos {
		if r.Git != nil {
			repos = append(repos, r)
		}
	}
	if len(names)+len(repos) == 0 {
		return nil
	}
	sort.Strings(names)
	sort.Slice(repos, func(i, j int) bool { return repos[i].Name < repos[j].Name })
	f := hclwrite.NewEmptyFile()
	body := f.Body()
	for i, r := range repos {
		if i > 0 {
			body.AppendNewline()
		}
		b := body.AppendNewBlock("repo", []string{r.Name}).Body()
		b.SetAttributeValue("git", cty.StringVal(r.Git.URL))
		if r.Git.Rev != "" {
			b.SetAttributeValue("rev", cty.StringVal(r.Git.Rev))
		}
		b.SetAttributeValue("commit", cty.StringVal(r.Git.Commit))
		b.SetAttributeValue("sha256", cty.StringVal(r.Git.SHA256))
	}
	for i, n := range names {
		tc := w.Toolchains[n]
		if i > 0 || len(repos) > 0 {
			body.AppendNewline()
		}
		b := body.AppendNewBlock("toolchain", []string{n}).Body()
		if tc.Version != "" {
			b.SetAttributeValue("version", cty.StringVal(tc.Version))
		}
		sums := map[string]cty.Value{}
		for k, v := range tc.SHA256s {
			sums[k] = cty.StringVal(v)
		}
		b.SetAttributeValue("sha256", cty.ObjectVal(sums))
	}
	return hclwrite.Format(append([]byte(lockHeader), f.Bytes()...))
}
