package run

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/fetch"
	"github.com/zoctl/everything/internal/reapi"
	"github.com/zoctl/everything/internal/sandbox"
)

// A File is a file in an input root or an output directory, by its
// slash path there and its content in the store. One with a Link is a
// symlink to that and has no content.
type File struct {
	Path       string
	Digest     reapi.Digest
	Executable bool
	Link       string
}

// CheckLink refuses a symlink at the slash path p of a tree whose
// target isn't relative or leaves the tree: neither would be the same
// link on another machine.
func CheckLink(p, target string) error {
	switch to := path.Join(path.Dir(p), target); {
	case target == "":
		return fmt.Errorf("%s is a symlink to nothing", p)
	case path.IsAbs(target) || filepath.IsAbs(target):
		return fmt.Errorf("%s is a symlink to %s: a link's target has to be relative", p, target)
	case to == ".." || strings.HasPrefix(to, "../"):
		return fmt.Errorf("%s is a symlink to %s, which is outside the input root", p, target)
	}
	return nil
}

// A Job is one action for this machine: a command over an input root.
type Job struct {
	Cmd   *reapi.Command
	Files []File
	// Toolchains are what goes on PATH before the command's own, in
	// order, with their env and caches. Tools is what they came with.
	Toolchains []*fetch.Toolchain
	Tools      *fetch.Tools
	Network    bool          // let it reach the network
	Timeout    time.Duration // 0 for none
	// Dirs are directories of the input root to make even when no file
	// is in them, by their slash paths.
	Dirs []string
	// Prepare, when set, is called with the input root once its files
	// are there and before the command runs, outside the sandbox.
	Prepare func(root string) error
}

// Local runs actions in sandboxes on this machine.
type Local struct {
	Store     *cas.Store
	Sandboxes string // a directory for the sandboxes
	// NoSandbox runs actions without the OS sandbox.
	NoSandbox bool
}

// ErrTimeout is what Run returns for a command that ran past its
// Timeout.
var ErrTimeout = errors.New("the action ran out of time")

// Run runs j in a fresh sandbox holding its files, and stores what it
// makes: the output paths that are there afterwards, files and
// directories. The bytes are its stdout and stderr as they came. A
// command that exits non-zero is a result, not an error.
func (l *Local) Run(ctx context.Context, j Job) (*reapi.ActionResult, []byte, error) {
	box, err := os.MkdirTemp(l.Sandboxes, "a")
	if err != nil {
		return nil, nil, err
	}
	defer removeAll(box)
	root, tmp, home := filepath.Join(box, "root"), filepath.Join(box, "tmp"), filepath.Join(box, "home")
	for _, d := range []string{root, tmp, home} {
		if err := os.Mkdir(d, 0o755); err != nil {
			return nil, nil, err
		}
	}
	// A link's target is checked as it reads, and a chain of links can
	// lead where no one of them reads as going. So nothing goes under
	// one: no tree has a link and a directory by the same name.
	links := map[string]bool{}
	for _, f := range j.Files {
		if f.Link != "" {
			links[path.Clean(f.Path)] = true
		}
	}
	clear := func(p string, self bool) error {
		if len(links) == 0 {
			return nil
		}
		at := path.Clean(p)
		p = at
		if !self {
			p = path.Dir(p)
		}
		for ; p != "." && p != "/"; p = path.Dir(p) {
			if links[p] {
				return fmt.Errorf("%s is under the symlink %s", at, p)
			}
		}
		return nil
	}
	// Files come sorted, so one directory's are together: it's made
	// once, not looked at for each of them.
	made := ""
	for _, f := range j.Files {
		dst, err := inside(root, f.Path)
		if err != nil {
			return nil, nil, err
		}
		if err := clear(f.Path, false); err != nil {
			return nil, nil, err
		}
		if dir := filepath.Dir(dst); dir != made {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, nil, err
			}
			made = dir
		}
		if f.Link != "" {
			if err := CheckLink(f.Path, f.Link); err != nil {
				return nil, nil, err
			}
			if err := os.Symlink(filepath.FromSlash(f.Link), dst); err != nil {
				return nil, nil, err
			}
			continue
		}
		if err := l.Store.Link(f.Digest, dst, f.Executable); err != nil {
			return nil, nil, err
		}
	}
	cmd := j.Cmd
	wd, err := inside(root, cmd.WorkingDirectory)
	if err != nil {
		return nil, nil, err
	}
	if err := clear(cmd.WorkingDirectory, true); err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(wd, 0o755); err != nil {
		return nil, nil, err
	}
	for _, d := range j.Dirs {
		p, err := inside(root, d)
		if err != nil {
			return nil, nil, err
		}
		if err := clear(d, true); err != nil {
			return nil, nil, err
		}
		if err := os.MkdirAll(p, 0o755); err != nil {
			return nil, nil, err
		}
	}
	if j.Prepare != nil {
		if err := j.Prepare(root); err != nil {
			return nil, nil, err
		}
	}
	outputs := outputPaths(cmd)
	for _, o := range outputs {
		p, err := inside(wd, o)
		if err != nil || !within(root, p) {
			return nil, nil, fmt.Errorf("output %s is outside the input root", o)
		}
		if err := clear(path.Join(cmd.WorkingDirectory, o), false); err != nil {
			return nil, nil, err
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return nil, nil, err
		}
	}
	if len(cmd.Arguments) == 0 {
		return nil, nil, errors.New("the command has no arguments")
	}

	spec := sandbox.Spec{Args: append([]string(nil), cmd.Arguments...), Dir: wd, Writable: []string{box}, Network: j.Network}
	// Besides the key's environment: where this system's SDK is, where
	// the toolchains are, their caches, and a home and temporary
	// directory of its own. What comes later wins.
	spec.Env = sandbox.Env()
	var dirs []string
	for _, tc := range j.Toolchains {
		j.Tools.Use(tc)
		dirs = append(dirs, tc.Dirs...)
		spec.Readable = append(spec.Readable, tc.Readable...)
		if tc.UserTemp {
			spec.Writable = append(spec.Writable, sandbox.UserDirs()...)
		}
		if len(tc.Caches) > 0 {
			spec.Writable = append(spec.Writable, tc.CacheDir())
		}
		spec.Env = append(spec.Env, j.Tools.Env(tc)...)
		if tc.Name == "go" && j.Tools.GoModCache != "" {
			if err := os.MkdirAll(j.Tools.GoModCache, 0o755); err != nil {
				return nil, nil, err
			}
			spec.Readable = append(spec.Readable, j.Tools.GoModCache)
		}
	}
	spec.Env = append(spec.Env, "HOME="+home, "TMPDIR="+tmp)
	pathVar := ""
	for _, v := range cmd.Env {
		if v.Name == "PATH" {
			if len(dirs) > 0 {
				v.Value = strings.Join(dirs, string(os.PathListSeparator)) + string(os.PathListSeparator) + v.Value
			}
			pathVar = v.Value
		}
		spec.Env = append(spec.Env, v.Name+"="+v.Value)
	}
	if spec.Args[0], err = lookup(spec.Args[0], wd, pathVar); err != nil {
		return nil, nil, err
	}
	if j.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, j.Timeout)
		defer cancel()
	}
	var c *exec.Cmd
	if l.NoSandbox {
		c = sandbox.Direct(ctx, spec)
	} else if c, err = sandbox.Command(ctx, spec); err != nil {
		return nil, nil, err
	}
	var stdout, stderr bytes.Buffer
	all := &lockedBuffer{}
	c.Stdout = multi{&stdout, all}
	c.Stderr = multi{&stderr, all}
	err = c.Run()
	// What it started and left behind goes with it, before the outputs
	// are read: nothing is there to change them under the reading.
	sandbox.Stop(c)
	res := &reapi.ActionResult{}
	var exit *exec.ExitError
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded) && j.Timeout > 0:
		return nil, all.Bytes(), ErrTimeout
	case ctx.Err() != nil:
		return nil, all.Bytes(), ctx.Err()
	case errors.As(err, &exit):
		res.ExitCode = int32(exit.ExitCode()) // -1 when a signal stopped it
	case err != nil:
		return nil, all.Bytes(), err
	}
	for _, b := range []struct {
		buf *bytes.Buffer
		d   *reapi.Digest
	}{{&stdout, &res.StdoutDigest}, {&stderr, &res.StderrDigest}} {
		if b.buf.Len() > 0 {
			if *b.d, err = l.Store.Put(b.buf.Bytes()); err != nil {
				return nil, all.Bytes(), err
			}
		}
	}
	if res.ExitCode != 0 {
		return res, all.Bytes(), nil
	}
	// An output is read where the action left it, and only there: one
	// under a link it made out of the input root is a file the sandbox
	// kept from it, which reading here would hand over.
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, all.Bytes(), err
	}
	for _, o := range outputs {
		p := filepath.Join(wd, filepath.FromSlash(o))
		parent, err := filepath.EvalSymlinks(filepath.Dir(p))
		switch {
		case os.IsNotExist(err):
			continue
		case err != nil:
			return nil, all.Bytes(), err
		case !within(realRoot, parent):
			return nil, all.Bytes(), fmt.Errorf("output %s is under a link out of the input root", o)
		}
		p = filepath.Join(parent, filepath.Base(p))
		fi, err := os.Lstat(p)
		switch {
		case os.IsNotExist(err):
			continue
		case err != nil:
			return nil, all.Bytes(), err
		case fi.Mode().IsRegular():
			d, err := l.Store.PutFile(p)
			if err != nil {
				return nil, all.Bytes(), err
			}
			res.OutputFiles = append(res.OutputFiles, reapi.OutputFile{Path: o, Digest: d, Executable: fi.Mode()&0o111 != 0})
		case fi.IsDir():
			d, err := l.storeTree(p, fromRoot(realRoot, p))
			if err != nil {
				return nil, all.Bytes(), fmt.Errorf("%s: %w", o, err)
			}
			res.OutputDirectories = append(res.OutputDirectories, reapi.OutputDirectory{Path: o, Tree: d})
		case fi.Mode()&os.ModeSymlink != 0:
			target, err := readLink(p, fromRoot(realRoot, p))
			if err != nil {
				return nil, all.Bytes(), err
			}
			res.OutputSymlinks = append(res.OutputSymlinks, reapi.OutputSymlink{Path: o, Target: target})
		default:
			return nil, all.Bytes(), fmt.Errorf("%s isn't a regular file, a directory or a symlink", o)
		}
	}
	return res, all.Bytes(), nil
}

// outputPaths returns what cmd says it makes, sorted: output_paths, and
// the output_files and output_directories older clients send.
func outputPaths(cmd *reapi.Command) []string {
	seen := map[string]bool{}
	var out []string
	for _, list := range [][]string{cmd.OutputPaths, cmd.OutputFiles, cmd.OutputDirectories} {
		for _, o := range list {
			if !seen[o] {
				seen[o] = true
				out = append(out, o)
			}
		}
	}
	sort.Strings(out)
	return out
}

// fromRoot returns p as a slash path from root, which holds it.
func fromRoot(root, p string) string {
	r, err := filepath.Rel(root, p)
	if err != nil {
		return filepath.ToSlash(p)
	}
	return filepath.ToSlash(r)
}

// readLink returns the target of the symlink p, which is at the slash
// path at of the input root, with slashes.
func readLink(p, at string) (string, error) {
	target, err := os.Readlink(p)
	if err != nil {
		return "", err
	}
	target = filepath.ToSlash(target)
	return target, CheckLink(at, target)
}

// storeTree stores the files under dir, which is at the slash path at
// of the input root, and a Tree message naming them and its symlinks,
// and returns the Tree's digest.
func (l *Local) storeTree(dir, at string) (reapi.Digest, error) {
	tree := &reapi.Tree{}
	var walk func(dir, at string) (*reapi.Directory, error)
	walk = func(dir, at string) (*reapi.Directory, error) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		d := &reapi.Directory{}
		for _, e := range entries { // sorted by name
			p := filepath.Join(dir, e.Name())
			fi, err := e.Info()
			if err != nil {
				return nil, err
			}
			switch {
			case fi.IsDir():
				sub, err := walk(p, at+"/"+e.Name())
				if err != nil {
					return nil, err
				}
				tree.Children = append(tree.Children, sub)
				d.Directories = append(d.Directories, reapi.DirectoryNode{Name: e.Name(), Digest: reapi.DigestOf(sub.Marshal())})
			case fi.Mode().IsRegular():
				dg, err := l.Store.PutFile(p)
				if err != nil {
					return nil, err
				}
				d.Files = append(d.Files, reapi.FileNode{Name: e.Name(), Digest: dg, Executable: fi.Mode()&0o111 != 0})
			case fi.Mode()&os.ModeSymlink != 0:
				target, err := readLink(p, at+"/"+e.Name())
				if err != nil {
					return nil, err
				}
				d.Symlinks = append(d.Symlinks, reapi.SymlinkNode{Name: e.Name(), Target: target})
			default:
				return nil, fmt.Errorf("%s isn't a regular file, a directory or a symlink", e.Name())
			}
		}
		return d, nil
	}
	top, err := walk(dir, at)
	if err != nil {
		return reapi.Digest{}, err
	}
	tree.Root = top
	return l.Store.Put(tree.Marshal())
}

// TreeFiles returns the files and symlinks of the Tree stored as d, by
// their slash paths from its root.
func TreeFiles(s *cas.Store, d reapi.Digest) ([]File, error) {
	b, err := s.Read(d)
	if err != nil {
		return nil, err
	}
	tree, err := reapi.UnmarshalTree(b)
	if err != nil {
		return nil, err
	}
	var out []File
	err = tree.Walk(func(p string, n reapi.FileNode) {
		out = append(out, File{Path: p, Digest: n.Digest, Executable: n.Executable})
	}, func(p string, n reapi.SymlinkNode) {
		out = append(out, File{Path: p, Link: n.Target})
	})
	return out, err
}

// inside returns the slash path p under dir, which it mustn't leave.
func inside(dir, p string) (string, error) {
	abs := filepath.Join(dir, filepath.FromSlash(p))
	if strings.HasPrefix(p, "/") || !within(dir, abs) {
		return "", fmt.Errorf("%s leaves the input root", p)
	}
	return abs, nil
}

func within(base, dir string) bool {
	return dir == base || strings.HasPrefix(dir, base+string(filepath.Separator))
}

// lookup returns the absolute path of the program arg names: as it is
// when absolute, under wd when it has a slash, else the first on path.
func lookup(arg, wd, path string) (string, error) {
	switch {
	case filepath.IsAbs(arg):
		return arg, nil
	case strings.ContainsRune(arg, '/'):
		return filepath.Join(wd, filepath.FromSlash(arg)), nil
	}
	for _, d := range filepath.SplitList(path) {
		if !filepath.IsAbs(d) {
			d = filepath.Join(wd, d)
		}
		p := filepath.Join(d, arg)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s isn't on the command's PATH", arg)
}

// removeAll removes a sandbox, even one whose command left read-only
// directories behind.
func removeAll(dir string) { fetch.RemoveAll(dir) }

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Bytes()
}

// multi writes to each writer; unlike io.MultiWriter it's two named
// fields, enough for stdout and stderr.
type multi struct {
	a *bytes.Buffer
	b *lockedBuffer
}

func (m multi) Write(p []byte) (int, error) {
	m.a.Write(p)
	return m.b.Write(p)
}
