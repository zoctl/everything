package fetch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/gc"
	"github.com/zoctl/everything/internal/sandbox"
)

// SystemPath is PATH in every action's key, and what a toolchain's
// install and probe run with behind the toolchain's own.
const SystemPath = "/usr/bin:/bin:/usr/sbin:/sbin"

// maxProbe is the most a probe may print: it's in every key.
const maxProbe = 4096

// probeFor is how long what a probe printed stands: a build's length
// and more for a build, which asks once, and how soon a worker, which
// asks for every action, sees its tools updated.
const probeFor = time.Minute

type probed struct {
	version string
	at      time.Time
}

// installID names what install makes of the archive with the sha256
// sum, under strip.
func installID(sum, strip, install string) string {
	h := sha256.Sum256([]byte("install\x00" + sum + "\x00" + strip + "\x00" + install))
	return hex.EncodeToString(h[:])
}

// install runs a toolchain's install command in its unpacked archive,
// toolchains/<sum>, under strip, with $OUT_DIR an empty directory to
// fill, and keeps that read-only as toolchains/<installID>. It gets
// the system's tools, no network and nothing else of the host's, as an
// action does.
func (f *Fetcher) install(ctx context.Context, name, sum, strip, install string) error {
	if install == "" {
		return nil
	}
	dir := filepath.Join(f.Dir, "toolchains", installID(sum, strip, install))
	if exists(dir) {
		return nil
	}
	src := filepath.Join(f.Dir, "toolchains", sum)
	root := filepath.Join(src, filepath.FromSlash(strip))
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return fmt.Errorf("toolchain %q: its archive has no directory %s to strip", name, strip)
	}
	gc.Touch(src, nil)
	box, err := f.scratch("install")
	if err != nil {
		return err
	}
	defer RemoveAll(box)
	out := filepath.Join(box, "out")
	if err := os.Mkdir(out, 0o755); err != nil {
		return err
	}
	f.log("install toolchain %s", name)
	if _, msg, err := f.sh(ctx, box, install, root, []string{"OUT_DIR=" + out, "PATH=" + SystemPath}, []string{src}, nil); err != nil {
		return fmt.Errorf("toolchain %q: its install failed: %w\n%s", name, err, bytes.TrimSpace(msg))
	}
	if items, err := os.ReadDir(out); err != nil || len(items) == 0 {
		return fmt.Errorf("toolchain %q: its install left nothing in $OUT_DIR", name)
	}
	if err := readOnly(out); err != nil {
		return err
	}
	if err := os.Rename(out, dir); err != nil {
		if exists(dir) {
			return nil // another build installed it first
		}
		return err
	}
	return os.Chmod(dir, 0o555)
}

// systemKey is the key of the system toolchain tc on a machine whose
// probe prints version.
func systemKey(tc *build.Toolchain, version string) string {
	return SystemKey{Version: version, Probe: tc.Probe, Path: tc.Path, Read: tc.Read, Env: tc.Env, Caches: tc.Caches, UserTemp: tc.UserTemp}.String()
}

// system returns the system toolchain tc as this machine's actions get
// it: nothing fetched, its paths the host's, and in its key what its
// probe printed, which has to be tc's version when it has one.
func (f *Fetcher) system(ctx context.Context, tc *build.Toolchain) (*Toolchain, error) {
	if tc.Platform != build.Platform() {
		return nil, fmt.Errorf("toolchain %q is the system's on %s, and this machine is %s", tc.Name, tc.Platform, build.Platform())
	}
	version, err := f.probe(ctx, tc)
	if err != nil {
		return nil, err
	}
	if tc.Version != "" && version != tc.Version {
		return nil, fmt.Errorf("toolchain %q: this machine has %q, not version %q: %s printed it", tc.Name, version, tc.Version, tc.Probe)
	}
	key := systemKey(tc, version)
	h := sha256.Sum256([]byte(key))
	out := &Toolchain{
		Toolchain: tc,
		Dirs:      append([]string(nil), tc.Path...),
		Readable:  append(append([]string(nil), tc.Path...), tc.Read...),
		Key:       key,
		Probed:    version,
		cacheDir:  filepath.Join(f.Dir, "caches", hex.EncodeToString(h[:])),
	}
	for _, c := range tc.Caches {
		if err := os.MkdirAll(filepath.Join(out.cacheDir, c), 0o755); err != nil {
			return nil, err
		}
	}
	if len(tc.Caches) > 0 {
		gc.Touch(out.cacheDir, nil)
	}
	return out, nil
}

// probe runs tc's probe as its actions would run it and returns what
// it printed, which stands for probeFor.
func (f *Fetcher) probe(ctx context.Context, tc *build.Toolchain) (string, error) {
	id := systemKey(tc, "")
	f.mu.Lock()
	was, ok := f.probed[id]
	f.mu.Unlock()
	if ok && time.Since(was.at) < probeFor {
		return was.version, nil
	}
	box, err := f.scratch("probe")
	if err != nil {
		return "", err
	}
	defer RemoveAll(box)
	var env []string
	for k, v := range tc.Env {
		env = append(env, k+"="+v)
	}
	env = append(env, "PATH="+strings.Join(append(append([]string(nil), tc.Path...), SystemPath), string(os.PathListSeparator)))
	var writable []string
	if tc.UserTemp {
		writable = sandbox.UserDirs()
	}
	out, msg, err := f.sh(ctx, box, tc.Probe, box, env, append(append([]string(nil), tc.Path...), tc.Read...), writable)
	if err != nil {
		return "", fmt.Errorf("toolchain %q: its probe, %s, failed: %w\n%s", tc.Name, tc.Probe, err, bytes.TrimSpace(msg))
	}
	version := strings.TrimSpace(string(out))
	switch {
	case version == "":
		return "", fmt.Errorf("toolchain %q: its probe, %s, printed nothing: it has to say which one is installed", tc.Name, tc.Probe)
	case len(version) > maxProbe:
		return "", fmt.Errorf("toolchain %q: its probe, %s, printed more than %d bytes", tc.Name, tc.Probe, maxProbe)
	}
	f.mu.Lock()
	if f.probed == nil {
		f.probed = map[string]probed{}
	}
	f.probed[id] = probed{version, time.Now()}
	f.mu.Unlock()
	return version, nil
}

// scratch makes a directory in the cache's tmp/ for one command.
func (f *Fetcher) scratch(what string) (string, error) {
	tmp := filepath.Join(f.Dir, "tmp")
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return "", err
	}
	return os.MkdirTemp(tmp, what)
}

// sh runs cmd with /bin/sh in dir, in the OS sandbox unless
// f.NoSandbox: it can write box, a scratch directory holding its home
// and its TMPDIR, and writable, and read the system's files and
// readable. It returns what it wrote to stdout, and to both.
func (f *Fetcher) sh(ctx context.Context, box, cmd, dir string, env, readable, writable []string) ([]byte, []byte, error) {
	home, tmp := filepath.Join(box, "home"), filepath.Join(box, "tmp")
	for _, d := range []string{home, tmp} {
		if err := os.Mkdir(d, 0o755); err != nil {
			return nil, nil, err
		}
	}
	spec := sandbox.Spec{
		Args:     []string{"/bin/sh", "-c", cmd},
		Dir:      dir,
		Env:      append(append(sandbox.Env(), env...), "HOME="+home, "TMPDIR="+tmp),
		Writable: append([]string{box}, writable...),
		Readable: readable,
	}
	var c *exec.Cmd
	if f.NoSandbox {
		c = sandbox.Direct(ctx, spec)
	} else {
		var err error
		if c, err = sandbox.Command(ctx, spec); err != nil {
			return nil, nil, err
		}
	}
	// One writer for both, so exec hands it one stream at a time.
	w := &output{}
	c.Stdout, c.Stderr = stdoutOf{w}, w
	err := c.Run()
	sandbox.Stop(c) // what it left running, before what it made is used
	if ctx.Err() != nil {
		return nil, w.all.Bytes(), ctx.Err()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		err = fmt.Errorf("exit status %d", exit.ExitCode())
	}
	return w.stdout.Bytes(), w.all.Bytes(), err
}

// output keeps a command's stdout, and its stdout and stderr together
// as they came.
type output struct {
	mu          sync.Mutex
	stdout, all bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.all.Write(p)
}

type stdoutOf struct{ o *output }

func (s stdoutOf) Write(p []byte) (int, error) {
	s.o.mu.Lock()
	defer s.o.mu.Unlock()
	s.o.stdout.Write(p)
	return s.o.all.Write(p)
}
