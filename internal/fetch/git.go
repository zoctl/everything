package fetch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/zoctl/everything/internal/gc"
)

// Git fetches repos with the git command into the cache's repos/, one
// directory per commit holding its files (tree, read-only and without
// the .git) and their sum (sha256). It's a
// build.GitSource.
type Git struct {
	Dir string // the cache
	Ctx context.Context
	// Log hears what's being fetched, one line at a time.
	Log func(format string, args ...any)
}

func (g *Git) run(dir string, args ...string) ([]byte, error) {
	ctx := g.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	c := exec.CommandContext(ctx, "git", args...)
	c.Dir = dir
	// The user's git: its credentials and ssh, but never a prompt.
	c.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := c.Run(); err != nil {
		if _, lerr := exec.LookPath("git"); lerr != nil {
			return nil, fmt.Errorf("git isn't installed, and repos with a git URL need it")
		}
		msg := strings.TrimSpace(stderr.String())
		if i := strings.LastIndexByte(msg, '\n'); i >= 0 {
			msg = msg[i+1:]
		}
		return nil, fmt.Errorf("git %s: %s", args[0], strings.TrimPrefix(msg, "fatal: "))
	}
	return stdout.Bytes(), nil
}

// Resolve returns the commit rev is at in the repository at url: a tag
// (the commit it points to), a branch, or HEAD.
func (g *Git) Resolve(url, rev string) (string, error) {
	if g.Log != nil {
		g.Log("resolve %s %s", url, rev)
	}
	out, err := g.run("", "ls-remote", "--", url, rev, rev+"^{}")
	if err != nil {
		return "", err
	}
	found := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		sha, name, ok := strings.Cut(line, "\t")
		if ok && len(sha) == 40 {
			found[name] = sha
		}
	}
	for _, name := range []string{"refs/tags/" + rev + "^{}", "refs/tags/" + rev, "refs/heads/" + rev, rev} {
		if sha := found[name]; sha != "" {
			return sha, nil
		}
	}
	return "", fmt.Errorf("%s has no tag or branch %s; a commit is all 40 hex digits of it", url, rev)
}

// Checkout returns the cache's directory of the repository's files at
// commit and their sha256, fetching them when they aren't there.
func (g *Git) Checkout(url, commit string) (string, string, error) {
	entry := filepath.Join(g.Dir, "repos", commit)
	dir, sumFile := filepath.Join(entry, "tree"), filepath.Join(entry, "sha256")
	if b, err := os.ReadFile(sumFile); err == nil {
		gc.Touch(entry, nil)
		return dir, strings.TrimSpace(string(b)), nil
	}
	tmpDir := filepath.Join(g.Dir, "tmp")
	if err := gc.Tag(g.Dir); err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return "", "", err
	}
	tmp, err := os.MkdirTemp(tmpDir, "repo")
	if err != nil {
		return "", "", err
	}
	defer RemoveAll(tmp)
	tree := filepath.Join(tmp, "tree")
	if err := os.Mkdir(tree, 0o755); err != nil {
		return "", "", err
	}
	if g.Log != nil {
		g.Log("fetch %s %s", url, commit[:12])
	}
	if _, err := g.run(tree, "init", "-q"); err != nil {
		return "", "", err
	}
	// Only the commit when the server lets a client ask for one, else
	// everything it has.
	if _, err := g.run(tree, "fetch", "-q", "--depth", "1", "--", url, commit); err != nil {
		if _, err := g.run(tree, "fetch", "-q", "--tags", "--", url, "+refs/heads/*:refs/remotes/origin/*"); err != nil {
			return "", "", err
		}
	}
	if _, err := g.run(tree, "-c", "advice.detachedHead=false", "checkout", "-q", commit); err != nil {
		return "", "", fmt.Errorf("%s has no commit %s", url, commit)
	}
	out, err := g.run(tree, "rev-parse", "HEAD")
	if err != nil {
		return "", "", err
	}
	if got := strings.TrimSpace(string(out)); got != commit {
		return "", "", fmt.Errorf("%s: checked out %s, not %s", url, got, commit)
	}
	if err := os.RemoveAll(filepath.Join(tree, ".git")); err != nil {
		return "", "", err
	}
	sum, err := TreeSum(tree)
	if err != nil {
		return "", "", err
	}
	if err := readOnly(tree); err != nil {
		return "", "", err
	}
	if err := os.Chmod(tree, 0o555); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(filepath.Join(tmp, "sha256"), []byte(sum+"\n"), 0o644); err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(filepath.Dir(entry), 0o755); err != nil {
		return "", "", err
	}
	if err := os.Rename(tmp, entry); err != nil {
		if b, rerr := os.ReadFile(sumFile); rerr == nil {
			return dir, strings.TrimSpace(string(b)), nil // another command fetched it first
		}
		return "", "", err
	}
	return dir, sum, nil
}

// TreeSum returns the sha256 of the files under dir: of a line for each
// in path order, with its slash path, whether it's a file, an
// executable or a symlink, and its content's sha256 or its target.
func TreeSum(dir string) (string, error) {
	h := sha256.New()
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		fi, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "l %s\x00%s\n", rel, target)
		case fi.Mode().IsRegular():
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			fh := sha256.New()
			_, err = io.Copy(fh, f)
			f.Close()
			if err != nil {
				return err
			}
			kind := "f"
			if fi.Mode()&0o111 != 0 {
				kind = "x"
			}
			fmt.Fprintf(h, "%s %s\x00%x\n", kind, rel, fh.Sum(nil))
		default:
			return fmt.Errorf("%s isn't a file or a symlink", rel)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
