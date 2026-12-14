// Package fetch gets what actions need from the network before any of
// them run: toolchain archives, checked against their sha256 and
// unpacked read-only into the cache, and the Go modules a go.sum names.
// Actions themselves get no network.
package fetch

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/gc"
	"github.com/zoctl/everything/internal/graph"
	"github.com/zoctl/everything/internal/label"
	"github.com/zoctl/everything/internal/xz"
)

// A Fetcher fetches into a cache directory.
type Fetcher struct {
	Dir    string       // the cache directory
	Client *http.Client // nil for one that also reads file:// URLs
	// GoReleases is the index of Go releases go versions are picked
	// from, "" for go.dev's.
	GoReleases string
	// Log hears what's being fetched, one line at a time.
	Log func(format string, args ...any)
	// KeysOnly is for actions that run on remote workers: All works out
	// each toolchain's key without unpacking it here, and fetches no Go
	// modules.
	KeysOnly bool
	// NoSandbox runs a toolchain's install and a system one's probe
	// without the OS sandbox, as the actions are.
	NoSandbox bool

	mu       sync.Mutex
	done     map[string]bool
	probed   map[string]probed // what a system toolchain's probe printed, by its key without it
	releases []goRelease
	mods     map[string]*sync.Mutex // by marker, held while its Go modules are downloaded
}

// A Toolchain is a toolchain as actions get it.
type Toolchain struct {
	*build.Toolchain
	Dir  string   // the unpacked archive, or what its install made; "" for the system's
	Root string   // Dir, after strip
	Dirs []string // what goes on PATH, absolute
	// Readable are the host paths its actions read: Dir, or a system
	// one's path and read.
	Readable []string
	// Key is what the cache key holds for it: everything about it that
	// decides what its tools do.
	Key string
	// Probed is what a system one's probe printed here.
	Probed string

	cacheDir string
}

// Tools is what a set of actions needs fetched.
type Tools struct {
	// Toolchains are this platform's, by name.
	Toolchains map[string]*Toolchain
	// Foreign are the toolchains of targets for another platform, by
	// os_arch and name: their keys only, as remote workers unpack them.
	Foreign map[string]map[string]*Toolchain
	// GoModCache is the module cache the go toolchain's actions read,
	// "" when there's no go toolchain.
	GoModCache string
}

// Get returns the toolchain named name for platform, an os_arch.
func (t *Tools) Get(name, platform string) *Toolchain {
	if platform == build.Platform() {
		return t.Toolchains[name]
	}
	return t.Foreign[platform][name]
}

// Key is what an action's cache key holds for a toolchain: everything
// about it that decides what its tools do, and what a remote worker
// needs to unpack it.
func Key(sum, strip string, path, caches []string) string {
	return fmt.Sprintf("sha256:%s strip:%s path:%s caches:%s", sum, strip, strings.Join(path, ":"), strings.Join(caches, ","))
}

// installPart is where a Key's install command starts: base64, as a
// command has spaces of its own.
const installPart = " install:"

// InstallKey is Key for a toolchain whose archive install is run in.
func InstallKey(sum, strip string, path, caches []string, install string) string {
	key := Key(sum, strip, path, caches)
	if install != "" {
		key += installPart + base64.RawURLEncoding.EncodeToString([]byte(install))
	}
	return key
}

// systemPrefix starts the key of a system toolchain, which is the rest
// as JSON: paths have spaces and a probe's output has lines.
const systemPrefix = "system:"

// A SystemKey is the key of a system toolchain: which one the machine
// has, and what a worker needs to give its actions the same.
type SystemKey struct {
	Version  string            `json:"version"` // what Probe printed
	Probe    string            `json:"probe"`
	Path     []string          `json:"path,omitempty"`
	Read     []string          `json:"read,omitempty"`
	Env      map[string]string `json:"env,omitempty"` // what Probe runs with
	Caches   []string          `json:"caches,omitempty"`
	UserTemp bool              `json:"user_temp,omitempty"`
}

func (k SystemKey) String() string {
	b, _ := json.Marshal(k)
	return systemPrefix + string(b)
}

// KeyParts is a Key taken apart.
type KeyParts struct {
	Sum, Strip   string
	Path, Caches []string
	Install      string
	// System is set for a system toolchain's key, and nothing else is.
	System *SystemKey
}

// ParseKey takes a Key apart.
func ParseKey(key string) (*KeyParts, error) {
	bad := fmt.Errorf("%q isn't a toolchain key", key)
	if js, ok := strings.CutPrefix(key, systemPrefix); ok {
		var k SystemKey
		dec := json.NewDecoder(strings.NewReader(js))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&k); err != nil || dec.More() || k.Probe == "" || k.Version == "" {
			return nil, bad
		}
		for _, p := range append(append([]string(nil), k.Path...), k.Read...) {
			if !path.IsAbs(p) || path.Clean(p) != p || strings.ContainsRune(p, 0) {
				return nil, bad
			}
		}
		if !validCaches(k.Caches) {
			return nil, bad
		}
		return &KeyParts{System: &k}, nil
	}
	rest, ok := strings.CutPrefix(key, "sha256:")
	k := &KeyParts{}
	if n := strings.LastIndex(rest, installPart); n >= 0 {
		b, err := base64.RawURLEncoding.DecodeString(rest[n+len(installPart):])
		if err != nil || len(b) == 0 {
			return nil, bad
		}
		k.Install, rest = string(b), rest[:n]
	}
	i, j, c := strings.Index(rest, " strip:"), strings.Index(rest, " path:"), strings.LastIndex(rest, " caches:")
	if !ok || i < 0 || j < i || c < j {
		return nil, bad
	}
	k.Sum, k.Strip = rest[:i], rest[i+len(" strip:"):j]
	if b, err := hex.DecodeString(k.Sum); err != nil || len(b) != sha256.Size {
		return nil, bad
	}
	if p := rest[j+len(" path:") : c]; p != "" {
		k.Path = strings.Split(p, ":")
	}
	if cs := rest[c+len(" caches:"):]; cs != "" {
		k.Caches = strings.Split(cs, ",")
	}
	for _, p := range append([]string{k.Strip}, k.Path...) {
		if p != "" && p != "." && (strings.HasPrefix(p, "/") || !fs.ValidPath(p)) {
			return nil, bad
		}
	}
	if !validCaches(k.Caches) {
		return nil, bad
	}
	return k, nil
}

// validCaches says whether each of a key's caches can name a directory
// under a toolchain's cache directory.
func validCaches(caches []string) bool {
	for _, c := range caches {
		if c == "" || c == "." || c == ".." || strings.ContainsAny(c, "/\\=\x00") {
			return false
		}
	}
	return true
}

// Env returns the variables tc's actions get outside their cache key:
// its caches, and for go the module cache.
func (t *Tools) Env(tc *Toolchain) []string {
	var env []string
	for _, c := range tc.Caches {
		env = append(env, c+"="+filepath.Join(tc.CacheDir(), c))
	}
	if tc.Name == "go" && t.GoModCache != "" {
		env = append(env, "GOMODCACHE="+t.GoModCache)
	}
	return env
}

// Use marks tc, its caches, and for go the module cache, used now, so gc
// leaves them to an action that runs long after they were fetched.
func (t *Tools) Use(tc *Toolchain) {
	if tc.Dir != "" {
		gc.Touch(tc.Dir, nil)
	}
	if len(tc.Caches) > 0 {
		gc.Touch(tc.cacheDir, nil)
	}
	if tc.Name == "go" && t.GoModCache != "" {
		gc.Touch(filepath.Join(t.GoModCache, ".everything"), nil)
	}
}

// CacheDir returns the directory tc's caches go under: one per archive,
// shared by every action using it.
func (tc *Toolchain) CacheDir() string { return tc.cacheDir }

func (f *Fetcher) log(format string, args ...any) {
	if f.Log != nil {
		f.Log(format, args...)
	}
}

func (f *Fetcher) client() *http.Client {
	if f.Client != nil {
		return f.Client
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.RegisterProtocol("file", http.NewFileTransport(http.Dir("/")))
	return &http.Client{Transport: tr}
}

// All fetches what the closure of roots needs: the toolchains its
// targets name, and the modules of its go_module targets.
func (f *Fetcher) All(ctx context.Context, w *build.Workspace, g *graph.Graph, roots []label.Label) (*Tools, error) {
	tools := &Tools{Toolchains: map[string]*Toolchain{}, Foreign: map[string]map[string]*Toolchain{}}
	closure := g.Closure(roots)
	host := build.Platform()
	type need struct{ name, platform string }
	var needs []need
	seen := map[need]bool{}
	var names []string
	for _, l := range closure {
		t := g.Target(l)
		for _, n := range t.Toolchains {
			nd := need{n, build.OSArch(t.Platform)}
			if seen[nd] {
				continue
			}
			seen[nd] = true
			if w.Toolchains[n] == nil {
				return nil, fmt.Errorf("%s needs toolchain %q: declare it with toolchain %q { ... } in %s", l, n, n, filepath.Join(w.Root, build.ConfigFile))
			}
			needs = append(needs, nd)
			names = append(names, n)
		}
	}
	sort.Strings(names)
	if err := f.Pick(ctx, w, names); err != nil {
		return nil, err
	}
	sort.Slice(needs, func(i, j int) bool {
		if needs[i].name != needs[j].name {
			return needs[i].name < needs[j].name
		}
		return needs[i].platform < needs[j].platform
	})
	for _, nd := range needs {
		if nd.platform == host && !f.KeysOnly {
			tc, err := f.Toolchain(ctx, w.Toolchains[nd.name])
			if err != nil {
				return nil, err
			}
			tools.Toolchains[nd.name] = tc
			continue
		}
		tc, err := f.keyOnly(ctx, w.Toolchains[nd.name], nd.platform)
		if err != nil {
			return nil, err
		}
		if nd.platform == host {
			tools.Toolchains[nd.name] = tc
			continue
		}
		if tools.Foreign[nd.platform] == nil {
			tools.Foreign[nd.platform] = map[string]*Toolchain{}
		}
		tools.Foreign[nd.platform][nd.name] = tc
	}
	if err := f.writeLock(w); err != nil {
		return nil, err
	}
	goTC := tools.Toolchains["go"]
	if goTC == nil || f.KeysOnly {
		return tools, nil
	}
	tools.GoModCache = filepath.Join(f.Dir, "gomod")
	for _, l := range closure {
		t := g.Target(l)
		if t.Kind != build.KindGoModule {
			continue
		}
		dir := filepath.Join(w.Repo(l.Repo).Dir, filepath.FromSlash(l.Pkg))
		if err := f.GoModules(ctx, goTC, tools.GoModCache, dir); err != nil {
			return nil, fmt.Errorf("%s: %w", l, err)
		}
	}
	return tools, nil
}

// Toolchain returns tc as this machine's actions get it. An archive is
// fetched and unpacked, and its install run, once per cache; one
// without a sha256 for this platform yet, from its block or the lock, is
// downloaded to find it, and tc keeps it for the lock. A system one is
// probed.
func (f *Fetcher) Toolchain(ctx context.Context, tc *build.Toolchain) (*Toolchain, error) {
	if tc.System {
		return f.system(ctx, tc)
	}
	sum := tc.SHA256
	// What install made outlives the archive it was made from.
	if sum == "" || !exists(f.toolchainDir(tc, sum)) {
		var err error
		if sum, err = f.Sum(ctx, tc); err != nil {
			return nil, err
		}
		if err := f.install(ctx, tc.Name, sum, tc.Strip, tc.Install); err != nil {
			return nil, err
		}
	}
	return f.unpacked(tc, sum)
}

// Sum fetches and unpacks tc's archive, without running its install,
// and returns its sha256, which tc keeps for the lock when it had none.
func (f *Fetcher) Sum(ctx context.Context, tc *build.Toolchain) (string, error) {
	if tc.SHA256 == "" && tc.Pinned {
		return "", fmt.Errorf("toolchain %q has no sha256 for %s, this platform; add %s = \"...\" to its sha256", tc.Name, tc.Platform, tc.Platform)
	}
	if tc.URL == "" {
		return "", fmt.Errorf("toolchain %q has no version picked yet; everything lock picks one", tc.Name)
	}
	sum := tc.SHA256
	if sum == "" || !exists(filepath.Join(f.Dir, "toolchains", sum)) {
		got, err := f.unpackURL(ctx, tc)
		if err != nil {
			return "", fmt.Errorf("toolchain %q: %w", tc.Name, err)
		}
		if sum == "" {
			if err := tc.Lock(tc.Version, map[string]string{tc.Platform: got}); err != nil {
				return "", err
			}
		}
		sum = got
	}
	return sum, nil
}

// keyOnly returns tc for platform without unpacking it: what its
// actions' keys hold, for a worker to unpack. A platform the lock has no
// sum for has its archive downloaded and summed.
func (f *Fetcher) keyOnly(ctx context.Context, tc *build.Toolchain, platform string) (*Toolchain, error) {
	ptc, err := tc.For(platform)
	if err != nil {
		return nil, fmt.Errorf("toolchain %q: %w", tc.Name, err)
	}
	if ptc.System {
		// Which one a worker has is for the worker to say: the key
		// holds the version the block wants, or what this machine has
		// when it's one of the action's kind.
		switch {
		case ptc.Version != "":
			return &Toolchain{Toolchain: ptc, Key: systemKey(ptc, ptc.Version)}, nil
		case platform == build.Platform():
			return f.system(ctx, ptc)
		}
		return nil, fmt.Errorf("toolchain %q is the system's, and this machine can't say which one a %s worker has: give it a version, what its probe prints there", tc.Name, platform)
	}
	if ptc.SHA256 == "" {
		if tc.Pinned {
			return nil, fmt.Errorf("toolchain %q has no sha256 for %s; add %s = \"...\" to its sha256", tc.Name, platform, platform)
		}
		_, sum, _, err := f.Archive(ctx, ptc)
		if err != nil {
			return nil, err
		}
		if err := tc.Lock(tc.Version, map[string]string{platform: sum}); err != nil {
			return nil, err
		}
		if ptc, err = tc.For(platform); err != nil {
			return nil, err
		}
	}
	return &Toolchain{Toolchain: ptc, Key: InstallKey(ptc.SHA256, ptc.Strip, ptc.Path, ptc.Caches, ptc.Install)}, nil
}

// Archive returns tc's archive as a file in the cache's archives/, with
// its sha256 and size, downloading it when it isn't there: what a
// remote worker is sent to unpack.
func (f *Fetcher) Archive(ctx context.Context, tc *build.Toolchain) (string, string, int64, error) {
	dir := filepath.Join(f.Dir, "archives")
	if tc.SHA256 != "" {
		p := filepath.Join(dir, tc.SHA256)
		if fi, err := os.Stat(p); err == nil {
			gc.Touch(p, fi)
			return p, tc.SHA256, fi.Size(), nil
		}
	}
	if tc.URL == "" {
		return "", "", 0, fmt.Errorf("toolchain %q has no version picked yet; everything lock picks one", tc.Name)
	}
	archive, sum, err := f.download(ctx, tc)
	if err != nil {
		return "", "", 0, fmt.Errorf("toolchain %q: %w", tc.Name, err)
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	fi, err := archive.Stat()
	if err != nil {
		return "", "", 0, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", 0, err
	}
	p := filepath.Join(dir, sum)
	if err := os.Rename(archive.Name(), p); err != nil {
		return "", "", 0, err
	}
	return p, sum, fi.Size(), nil
}

// Unpacked returns the toolchain a Key names as actions get it, from
// the cache's toolchains/, unpacking archive, a file with that sha256,
// and running its install when it isn't there yet. A nil archive only
// looks. A system toolchain's key is checked against what this
// machine's probe prints.
func (f *Fetcher) Unpacked(ctx context.Context, name, key string, archive func() (*os.File, error)) (*Toolchain, error) {
	k, err := ParseKey(key)
	if err != nil {
		return nil, err
	}
	if s := k.System; s != nil {
		return f.system(ctx, &build.Toolchain{
			Name: name, Platform: build.Platform(), System: true, Version: s.Version, Want: s.Version,
			Probe: s.Probe, Path: s.Path, Read: s.Read, Env: s.Env, Caches: s.Caches, UserTemp: s.UserTemp,
		})
	}
	sum, strip, path, caches := k.Sum, k.Strip, k.Path, k.Caches
	tc := &build.Toolchain{Name: name, Strip: strip, Path: path, Caches: caches, Install: k.Install, SHA256: sum, Platform: build.Platform()}
	if exists(f.toolchainDir(tc, sum)) {
		return f.unpacked(tc, sum)
	}
	dir := filepath.Join(f.Dir, "toolchains", sum)
	if !exists(dir) {
		if archive == nil {
			return nil, fmt.Errorf("toolchain %q isn't unpacked here", name)
		}
		a, err := archive()
		if err != nil {
			return nil, fmt.Errorf("toolchain %q: %w", name, err)
		}
		defer a.Close()
		h := sha256.New()
		if _, err := io.Copy(h, a); err != nil {
			return nil, err
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != sum {
			return nil, fmt.Errorf("toolchain %q: its archive has sha256 %s, not %s", name, got, sum)
		}
		f.log("unpack toolchain %s %s", name, sum)
		if err := f.unpackInto(a, sum); err != nil {
			return nil, fmt.Errorf("toolchain %q: %w", name, err)
		}
	}
	if k.Install != "" && archive == nil {
		return nil, fmt.Errorf("toolchain %q isn't installed here", name)
	}
	if err := f.install(ctx, name, sum, strip, k.Install); err != nil {
		return nil, err
	}
	return f.unpacked(tc, sum)
}

// toolchainDir is where tc's files are in the cache once its archive,
// with the sha256 sum, is unpacked: toolchains/<sum>, or for one with
// an install, a directory named for the archive and the command.
func (f *Fetcher) toolchainDir(tc *build.Toolchain, sum string) string {
	if tc.Install != "" {
		sum = installID(sum, tc.Strip, tc.Install)
	}
	return filepath.Join(f.Dir, "toolchains", sum)
}

// unpacked returns tc as actions get it, from toolchainDir.
func (f *Fetcher) unpacked(tc *build.Toolchain, sum string) (*Toolchain, error) {
	dir, strip := f.toolchainDir(tc, sum), tc.Strip
	if tc.Install != "" {
		strip = "" // install ran under it
	}
	gc.Touch(dir, nil)
	out := &Toolchain{
		Toolchain: tc,
		Dir:       dir,
		Root:      filepath.Join(dir, filepath.FromSlash(strip)),
		Readable:  []string{dir},
		cacheDir:  filepath.Join(f.Dir, "caches", filepath.Base(dir)),
		Key:       InstallKey(sum, tc.Strip, tc.Path, tc.Caches, tc.Install),
	}
	for _, p := range tc.Path {
		out.Dirs = append(out.Dirs, filepath.Join(out.Root, filepath.FromSlash(p)))
	}
	if fi, err := os.Stat(out.Root); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("toolchain %q: its archive has no directory %s to strip", tc.Name, tc.Strip)
	}
	for _, c := range tc.Caches {
		if err := os.MkdirAll(filepath.Join(out.cacheDir, c), 0o755); err != nil {
			return nil, err
		}
	}
	gc.Touch(out.cacheDir, nil)
	return out, nil
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// unpackURL downloads tc's archive, checks it against tc.SHA256 when
// there's one, and unpacks it into the cache's toolchains/<sha256>,
// returning the sha256. An archive already in archives/ isn't
// downloaded again.
func (f *Fetcher) unpackURL(ctx context.Context, tc *build.Toolchain) (string, error) {
	var archive *os.File
	got := tc.SHA256
	if got != "" {
		archive, _ = os.Open(filepath.Join(f.Dir, "archives", got))
	}
	if archive == nil {
		var err error
		if archive, got, err = f.download(ctx, tc); err != nil {
			return "", err
		}
		defer os.Remove(archive.Name())
	}
	defer archive.Close()
	if exists(filepath.Join(f.Dir, "toolchains", got)) {
		return got, nil
	}
	if err := f.unpackInto(archive, got); err != nil {
		return "", fmt.Errorf("%s: %w", tc.URL, err)
	}
	return got, nil
}

// download gets tc's archive into a temporary file, checked against
// tc.SHA256 when there's one, and returns it with its sha256.
func (f *Fetcher) download(ctx context.Context, tc *build.Toolchain) (*os.File, string, error) {
	tmpDir := filepath.Join(f.Dir, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return nil, "", err
	}
	f.log("fetch %s", tc.URL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tc.URL, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := f.client().Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("%s: %s", tc.URL, resp.Status)
	}
	archive, err := os.CreateTemp(tmpDir, "archive")
	if err != nil {
		return nil, "", err
	}
	fail := func(err error) (*os.File, string, error) {
		archive.Close()
		os.Remove(archive.Name())
		return nil, "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(archive, h), resp.Body); err != nil {
		return fail(fmt.Errorf("%s: %w", tc.URL, err))
	}
	got := hex.EncodeToString(h.Sum(nil))
	if tc.SHA256 != "" && got != tc.SHA256 {
		if tc.Pinned {
			return fail(fmt.Errorf("%s has sha256 %s, not the %s its toolchain block says", tc.URL, got, tc.SHA256))
		}
		return fail(fmt.Errorf("%s has sha256 %s, not the %s %s says; if the archive changed on purpose, everything lock -upgrade takes the new one", tc.URL, got, tc.SHA256, build.LockFile))
	}
	return archive, got, nil
}

// unpackInto unpacks archive, whose sha256 is sum, into the cache's
// toolchains/<sum>, read-only.
func (f *Fetcher) unpackInto(archive *os.File, sum string) error {
	tmpDir := filepath.Join(f.Dir, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return err
	}
	dir := filepath.Join(f.Dir, "toolchains", sum)
	tmp, err := os.MkdirTemp(tmpDir, "toolchain")
	if err != nil {
		return err
	}
	defer RemoveAll(tmp)
	if err := unpack(archive, tmp); err != nil {
		return err
	}
	if err := readOnly(tmp); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	if err := os.Rename(tmp, dir); err != nil {
		if exists(dir) {
			return nil // another build unpacked it first
		}
		return err
	}
	return os.Chmod(dir, 0o555)
}

// unpack unpacks a .tar.gz, .tar.xz, .tar.bz2, .tar or .zip into dir,
// by its first bytes.
func unpack(f *os.File, dir string) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	br := bufio.NewReader(f)
	magic, _ := br.Peek(6)
	switch {
	case bytes.HasPrefix(magic, []byte("BZh")):
		return untar(bzip2.NewReader(br), dir)
	case bytes.HasPrefix(magic, []byte("\xfd7zXZ\x00")):
		return untar(xz.NewReader(br), dir)
	case bytes.HasPrefix(magic, []byte("\x28\xb5\x2f\xfd")):
		return errors.New("it's a zstd archive, which isn't supported: .tar.gz, .tar.xz, .tar.bz2, .tar and .zip are")
	case bytes.HasPrefix(magic, []byte{0x1f, 0x8b}):
		zr, err := gzip.NewReader(br)
		if err != nil {
			return err
		}
		return untar(zr, dir)
	case bytes.HasPrefix(magic, []byte("PK\x03\x04")):
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		return unzip(f, fi.Size(), dir)
	default:
		return untar(br, dir)
	}
}

// within returns name as a path under the archive's top, "." for the
// top itself, or an error when it'd be outside it.
func within(name string) (string, error) {
	clean := path.Clean(strings.TrimPrefix(name, "./"))
	if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%q is outside the archive", name)
	}
	return filepath.FromSlash(clean), nil
}

// An unpacker writes an archive's entries under one directory and
// nowhere else. Names are checked as they read, and os.Root holds what
// reading can't see: a link that leads out through another link, and
// the file, directory or hard link an archive then names through it.
type unpacker struct {
	root *os.Root
	made map[string]bool // directories that are there
}

func newUnpacker(dir string) (*unpacker, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &unpacker{root: root, made: map[string]bool{".": true}}, nil
}

func (u *unpacker) mkdir(name string) error {
	if u.made[name] {
		return nil
	}
	if err := u.root.MkdirAll(name, 0o755); err != nil {
		return err
	}
	u.made[name] = true
	return nil
}

func (u *unpacker) file(name string, r io.Reader, mode fs.FileMode) error {
	if err := u.mkdir(filepath.Dir(name)); err != nil {
		return err
	}
	out, err := u.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644|mode.Perm()&0o111)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, r); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// symlink makes a link whose target reads as inside the archive.
func (u *unpacker) symlink(name, target string) error {
	if filepath.IsAbs(target) || path.IsAbs(target) {
		return fmt.Errorf("%s links outside the archive, to %s", name, target)
	}
	if to := filepath.Join(filepath.Dir(name), filepath.FromSlash(target)); to == ".." || strings.HasPrefix(to, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%s links outside the archive, to %s", name, target)
	}
	if err := u.mkdir(filepath.Dir(name)); err != nil {
		return err
	}
	return u.root.Symlink(target, name)
}

func untar(r io.Reader, dir string) error {
	u, err := newUnpacker(dir)
	if err != nil {
		return err
	}
	defer u.root.Close()
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		dst, err := within(h.Name)
		if err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			err = u.mkdir(dst)
		case tar.TypeReg:
			err = u.file(dst, tr, h.FileInfo().Mode())
		case tar.TypeSymlink:
			err = u.symlink(dst, h.Linkname)
		case tar.TypeLink:
			var src string
			if src, err = within(h.Linkname); err == nil {
				if err = u.mkdir(filepath.Dir(dst)); err == nil {
					err = u.root.Link(src, dst)
				}
			}
		default:
			// Devices, FIFOs and the like have no place in a toolchain.
		}
		if err != nil {
			return err
		}
	}
}

func unzip(r io.ReaderAt, size int64, dir string) error {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return err
	}
	u, err := newUnpacker(dir)
	if err != nil {
		return err
	}
	defer u.root.Close()
	for _, zf := range zr.File {
		dst, err := within(zf.Name)
		if err != nil {
			return err
		}
		mode := zf.Mode()
		switch {
		case mode.IsDir():
			err = u.mkdir(dst)
		case mode&fs.ModeSymlink != 0:
			var rc io.ReadCloser
			if rc, err = zf.Open(); err == nil {
				var target []byte
				target, err = io.ReadAll(io.LimitReader(rc, maxLink))
				rc.Close()
				if err == nil {
					err = u.symlink(dst, string(target))
				}
			}
		default:
			var rc io.ReadCloser
			if rc, err = zf.Open(); err == nil {
				err = u.file(dst, rc, mode)
				rc.Close()
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// maxLink is more than a symlink's target can be anywhere.
const maxLink = 1 << 16

// readOnly takes write permission off everything under dir, but dir
// itself: renaming a directory takes writing its "..".
func readOnly(dir string) error {
	var dirs []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			dirs = append(dirs, p)
		case d.Type().IsRegular():
			fi, err := d.Info()
			if err != nil {
				return err
			}
			return os.Chmod(p, fi.Mode().Perm()&^0o222)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Directories last, deepest first, or the walk couldn't finish.
	for i := len(dirs) - 1; i >= 1; i-- {
		if err := os.Chmod(dirs[i], 0o555); err != nil {
			return err
		}
	}
	return nil
}

// RemoveAll removes dir, read-only directories in it too.
func RemoveAll(dir string) error { return gc.RemoveAll(dir) }

// GoModules downloads the modules the go.mod in dir needs into modCache,
// with the network, the host's GOPROXY and the go toolchain. go checks
// each against go.sum, so what actions build from is what go.sum says.
// It's done once per go.mod and go.sum.
func (f *Fetcher) GoModules(ctx context.Context, tc *Toolchain, modCache, dir string) error {
	return f.GoModulesFrom(ctx, tc, modCache, dir, nil)
}

// A GoProxy returns a directory laid out as a module proxy, what go
// reads through a file:// GOPROXY, holding what a go.mod and its go.sum
// need, and a func to call once go has read it. It returns "" when
// there's none.
type GoProxy func(ctx context.Context, mod, sum []byte) (dir string, done func(), err error)

// GoModulesFrom is GoModules on a machine that may be handed the
// modules: go downloads them from proxy's directory with no network and
// no checksum database, go.sum being the check. Without a directory, or
// when go can't get everything from it, the network it is.
func (f *Fetcher) GoModulesFrom(ctx context.Context, tc *Toolchain, modCache, dir string, proxy GoProxy) error {
	gomod := filepath.Join(dir, "go.mod")
	mod, err := os.ReadFile(gomod)
	if err != nil {
		return err
	}
	sum, err := os.ReadFile(filepath.Join(dir, "go.sum"))
	if errors.Is(err, fs.ErrNotExist) || len(bytes.TrimSpace(sum)) == 0 {
		return nil // nothing to download
	}
	if err != nil {
		return err
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%d\x00%s\x00%s", tc.SHA256, len(mod), mod, sum)
	marker := filepath.Join(modCache, ".everything", hex.EncodeToString(h.Sum(nil)))
	defer gc.Touch(filepath.Dir(marker), nil) // the module cache's last use
	if f.fetched(marker) {
		return nil
	}
	// One download of a go.mod's modules at a time: the actions that
	// start together want the same ones.
	f.mu.Lock()
	if f.mods == nil {
		f.mods = map[string]*sync.Mutex{}
	}
	one := f.mods[marker]
	if one == nil {
		one = &sync.Mutex{}
		f.mods[marker] = one
	}
	f.mu.Unlock()
	one.Lock()
	defer one.Unlock()
	if f.fetched(marker) {
		return nil
	}
	handed := false
	if proxy != nil {
		from, done, err := proxy(ctx, mod, sum)
		switch {
		case err != nil:
			f.log("go modules for %s aren't to be had from the cache: %v", gomod, err)
		case from != "":
			f.log("go modules for %s from the cache", gomod)
			err = goModDownload(ctx, tc, dir, goProxyEnv(os.Environ(), modCache, from))
			if err != nil {
				f.log("go modules for %s: the cache doesn't have them all: %v", gomod, err)
			}
			handed = err == nil
		}
		if done != nil {
			done()
		}
	}
	if !handed {
		f.log("fetch go modules for %s", gomod)
		if err := goModDownload(ctx, tc, dir, goFetchEnv(os.Environ(), modCache)); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		return err
	}
	f.mu.Lock()
	if f.done == nil {
		f.done = map[string]bool{}
	}
	f.done[marker] = true
	f.mu.Unlock()
	return nil
}

// fetched reports whether a module download left marker.
func (f *Fetcher) fetched(marker string) bool {
	f.mu.Lock()
	seen := f.done[marker]
	f.mu.Unlock()
	if seen {
		return true
	}
	_, err := os.Stat(marker)
	return err == nil
}

func goModDownload(ctx context.Context, tc *Toolchain, dir string, env []string) error {
	cmd := exec.CommandContext(ctx, filepath.Join(tc.Root, "bin", "go"), "mod", "download")
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("go mod download: %w\n%s", err, out)
	}
	return nil
}

// GoModuleFiles downloads what the go.mod in dir needs once more, from
// modCache, which has it, into the empty module cache stage. It returns
// stage's download directory holding only what go asked a proxy for:
// the directory another machine needs as its proxy for that go.mod,
// worked out by the go that will read it.
func (f *Fetcher) GoModuleFiles(ctx context.Context, tc *Toolchain, modCache, dir, stage string) (string, error) {
	from := filepath.Join(modCache, "cache", "download")
	if err := goModDownload(ctx, tc, dir, goProxyEnv(os.Environ(), stage, from)); err != nil {
		return "", err
	}
	files := filepath.Join(stage, "cache", "download")
	if err := os.MkdirAll(files, 0o755); err != nil {
		return "", err
	}
	if err := os.RemoveAll(filepath.Join(files, "sumdb")); err != nil {
		return "", err
	}
	err := filepath.WalkDir(files, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || goProxyFile(d.Name()) {
			return err
		}
		return os.Remove(p) // go's locks and its own sums
	})
	return files, err
}

// goProxyFile reports whether a file of a module cache's download
// directory is one a proxy serves.
func goProxyFile(name string) bool {
	switch filepath.Ext(name) {
	case ".info", ".mod", ".zip":
		return true
	}
	return false
}

// goFetchEnv is the host's environment for go mod download, minus what
// would change what it fetches or where.
func goFetchEnv(host []string, modCache string) []string {
	var env []string
	for _, kv := range host {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GOMODCACHE", "GOFLAGS", "GOTOOLCHAIN", "GOWORK", "GOROOT", "GOPATH":
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"GOMODCACHE="+modCache,
		"GOFLAGS=-modcacherw",
		"GOTOOLCHAIN=local",
		"GOWORK=off",
	)
}

// goProxyEnv is goFetchEnv for a download from the proxy directory
// proxy and nowhere else: no network, no checksum database, and none of
// the host's settings that send go around a proxy.
func goProxyEnv(host []string, modCache, proxy string) []string {
	var env []string
	for _, kv := range goFetchEnv(host, modCache) {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GOPROXY", "GOSUMDB", "GONOSUMDB", "GONOSUMCHECK", "GONOPROXY", "GOPRIVATE", "GOINSECURE", "GOVCS", "GOAUTH", "GOENV":
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"GOPROXY="+(&url.URL{Scheme: "file", Path: filepath.ToSlash(proxy)}).String(),
		"GOSUMDB=off",
		"GOENV=off", // what go env -w set, GOPRIVATE among it
	)
}
