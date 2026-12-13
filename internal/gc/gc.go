// Package gc keeps the cache under a size limit. Everything in it is
// an entry with a size and a last use: a blob in cas/, an action result
// in ac/, an unpacked toolchain in toolchains/, its archive in
// archives/, a git repo's tree in repos/, a toolchain's caches in
// caches/, the Go module cache gomod/ as a whole, a workspace's scan in
// scan/. Using an entry sets its mtime (Touch), and Run removes what
// hasn't been used in MaxAge, then the least recently used until the
// cache fits, but never what was used in the last Keep, which a build
// running beside it may still need.
// Leftovers in tmp/ and sandbox/ from builds that died go after a day.
//
// Nothing breaks when an entry goes: an action result whose outputs are
// gone runs again, and the rest is fetched or made again.
package gc

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultMax is the cache's size limit unless one is given.
	DefaultMax = 10 << 30
	// DefaultMaxAge is how long an entry stays unused unless told.
	DefaultMaxAge = 30 * 24 * time.Hour
	// DefaultSize and DefaultAge are the two as ParseSize and ParseAge
	// read them, for writing down.
	DefaultSize = "10G"
	DefaultAge  = "30d"
	// Keep is how long after its last use an entry can't be removed.
	Keep = time.Hour
	// Every is how often Due says it's time to run.
	Every = time.Hour
	// touchAfter is how stale an mtime gets before Touch sets it again,
	// well under Keep.
	touchAfter = 10 * time.Minute
	// leftover is how old what's in tmp/ and sandbox/ gets before it's
	// taken for what a dead build left.
	leftover = 24 * time.Hour
)

const (
	stampFile = "gc"
	lockFile  = "gc.lock"
)

// Touch marks path used now, unless it was in the last few minutes. fi
// is path's, when the caller has it.
func Touch(path string, fi fs.FileInfo) {
	if fi == nil {
		var err error
		if fi, err = os.Stat(path); err != nil {
			return
		}
	}
	now := time.Now()
	if now.Sub(fi.ModTime()) > touchAfter {
		os.Chtimes(path, now, now)
	}
}

// An Entry is a piece of the cache Run removes whole.
type Entry struct {
	Path string // relative to the cache, slash-separated
	Size int64  // bytes on disk, about
	Used time.Time
}

// A Result is what Run found and did.
type Result struct {
	Max     int64
	MaxAge  time.Duration
	Size    int64 // before
	Left    int64 // after
	Removed []Entry
	Freed   int64
}

// Options are Run's.
type Options struct {
	Max    int64         // the size limit, < 0 for none
	MaxAge time.Duration // what wasn't used this recently goes, 0 for no limit
	Keep   time.Duration // what was used this recently stays, whatever its size or age
	DryRun bool          // remove nothing, only say what would go
	Now    time.Time     // zero for time.Now()
}

// Run removes the entries of the cache in dir not used in opts.MaxAge,
// then the least recently used until it's no bigger than opts.Max, and
// the leftovers of dead builds.
func Run(dir string, opts Options) (*Result, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	unlock, err := lock(dir, now)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if !opts.DryRun {
		touchStamp(dir, now)
	}
	entries, err := Entries(dir)
	if err != nil {
		return nil, err
	}
	res := &Result{Max: opts.Max, MaxAge: opts.MaxAge}
	var lru []Entry
	for _, e := range entries {
		res.Size += e.Size
		top, _, _ := strings.Cut(e.Path, "/")
		if top == "tmp" || top == "sandbox" {
			if now.Sub(e.Used) > leftover {
				res.remove(dir, e, opts.DryRun)
			}
			continue
		}
		lru = append(lru, e)
	}
	sort.SliceStable(lru, func(i, j int) bool { return lru[i].Used.Before(lru[j].Used) })
	// Oldest first: once one is young enough and the cache fits, so are
	// the rest.
	for _, e := range lru {
		age := now.Sub(e.Used)
		old := opts.MaxAge > 0 && age > opts.MaxAge
		over := opts.Max >= 0 && res.Size-res.Freed > opts.Max
		if age < opts.Keep || !old && !over {
			break
		}
		res.remove(dir, e, opts.DryRun)
	}
	res.Left = res.Size - res.Freed
	return res, nil
}

func (r *Result) remove(dir string, e Entry, dryRun bool) {
	if !dryRun {
		if err := RemoveAll(filepath.Join(dir, filepath.FromSlash(e.Path))); err != nil {
			return
		}
	}
	r.Removed = append(r.Removed, e)
	r.Freed += e.Size
}

// Entries lists the cache's entries.
func Entries(dir string) ([]Entry, error) {
	var out []Entry
	add := func(rel string, fi fs.FileInfo) {
		e := Entry{Path: rel, Used: fi.ModTime()}
		if fi.IsDir() {
			e.Size = treeSize(filepath.Join(dir, filepath.FromSlash(rel)))
		} else {
			e.Size = diskSize(fi)
		}
		out = append(out, e)
	}
	// Two levels: cas/ab/<hash>, ac/ab/<hash>.
	for _, top := range []string{"cas", "ac"} {
		shards, _ := os.ReadDir(filepath.Join(dir, top))
		for _, s := range shards {
			if !s.IsDir() {
				continue
			}
			files, _ := os.ReadDir(filepath.Join(dir, top, s.Name()))
			for _, f := range files {
				if fi, err := f.Info(); err == nil {
					add(top+"/"+s.Name()+"/"+f.Name(), fi)
				}
			}
		}
	}
	// One level.
	for _, top := range []string{"toolchains", "archives", "repos", "caches", "scan", "tmp", "sandbox"} {
		items, _ := os.ReadDir(filepath.Join(dir, top))
		for _, it := range items {
			if fi, err := it.Info(); err == nil {
				add(top+"/"+it.Name(), fi)
			}
		}
	}
	// The module cache whole, last used when gomod/.everything was.
	if fi, err := os.Stat(filepath.Join(dir, "gomod")); err == nil {
		if m, err := os.Stat(filepath.Join(dir, "gomod", ".everything")); err == nil {
			fi = withTime{fi, m.ModTime()}
		}
		add("gomod", fi)
	}
	return out, nil
}

type withTime struct {
	fs.FileInfo
	t time.Time
}

func (w withTime) ModTime() time.Time { return w.t }

// treeSize adds up what dir and everything in it take on disk, a file
// with more than one link in dir once.
func treeSize(dir string) int64 {
	var n int64
	seen := map[[2]uint64]bool{}
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		if id, ok := linkID(fi); ok {
			if seen[id] {
				return nil
			}
			seen[id] = true
		}
		n += diskSize(fi)
		return nil
	})
	return n
}

// Due says whether Run hasn't run on the cache in dir in the last Every.
func Due(dir string, now time.Time) bool {
	fi, err := os.Stat(filepath.Join(dir, stampFile))
	return err != nil || now.Sub(fi.ModTime()) >= Every
}

func touchStamp(dir string, now time.Time) {
	p := filepath.Join(dir, stampFile)
	if err := os.Chtimes(p, now, now); errors.Is(err, fs.ErrNotExist) {
		if os.WriteFile(p, nil, 0o644) == nil {
			os.Chtimes(p, now, now)
		}
	}
}

// ErrBusy is Run's error when another one is running on the cache.
var ErrBusy = errors.New("another gc is running on the cache")

// lock keeps two Runs off one cache. A lock older than Keep is taken
// for one a dead Run left.
func lock(dir string, now time.Time) (func(), error) {
	p := filepath.Join(dir, lockFile)
	for range 2 {
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			f.Close()
			return func() { os.Remove(p) }, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		fi, err := os.Stat(p)
		if err != nil || now.Sub(fi.ModTime()) < Keep {
			return nil, ErrBusy
		}
		os.Remove(p)
	}
	return nil, ErrBusy
}

// RemoveAll removes path, read-only directories in it too.
func RemoveAll(path string) error {
	if os.RemoveAll(path) == nil {
		return nil
	}
	filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			os.Chmod(p, 0o755)
		}
		return nil
	})
	return os.RemoveAll(path)
}

// TagFile marks a cache directory (bford.info/cachedir). The cache has
// one, so backup tools can leave it out, and so the loader does when the
// cache is inside a workspace; cargo's target directories have one too.
const TagFile = "CACHEDIR.TAG"

const tagSignature = "Signature: 8a477f597d28d172789f06886806bc55"

// Tag makes the cache directory dir, if need be, and its TagFile.
func Tag(dir string) error {
	p := filepath.Join(dir, TagFile)
	if Tagged(dir) {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(tagSignature+`
# This file is a cache directory tag created by everything.
# For information about cache directory tags, see:
#	https://bford.info/cachedir/
`), 0o644)
}

// Tagged reports whether dir is a cache directory: whether it has a
// TagFile that starts with the signature.
func Tagged(dir string) bool {
	f, err := os.Open(filepath.Join(dir, TagFile))
	if err != nil {
		return false
	}
	defer f.Close()
	b := make([]byte, len(tagSignature))
	_, err = io.ReadFull(f, b)
	return err == nil && string(b) == tagSignature
}

// ParseSize reads a size like 10G, 500MB, 1.5GiB or 1048576 (bytes), in
// powers of 1024, or "off" for no limit (-1).
func ParseSize(s string) (int64, error) {
	t := strings.ToUpper(strings.TrimSpace(s))
	if t == "OFF" || t == "NONE" {
		return -1, nil
	}
	t = strings.TrimSuffix(strings.TrimSuffix(t, "B"), "I")
	mult := int64(1)
	if n := len(t); n > 0 {
		if i := strings.IndexByte("KMGT", t[n-1]); i >= 0 {
			mult = 1 << (10 * (i + 1))
			t = t[:n-1]
		}
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
	if err != nil || f < 0 {
		return 0, fmt.Errorf("%q isn't a size like 10G, 500M or off", s)
	}
	return int64(f * float64(mult)), nil
}

// ParseAge reads an age like 30d, 12h or 90m, or "off" for no limit (0).
func ParseAge(s string) (time.Duration, error) {
	t := strings.ToLower(strings.TrimSpace(s))
	if t == "off" || t == "none" {
		return 0, nil
	}
	var d time.Duration
	var err error
	if days, ok := strings.CutSuffix(t, "d"); ok {
		var f float64
		f, err = strconv.ParseFloat(days, 64)
		d = time.Duration(f * float64(24*time.Hour))
	} else {
		d, err = time.ParseDuration(t)
	}
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%q isn't an age like 30d, 12h or off", s)
	}
	return d, nil
}

// FormatAge prints d in days when it's whole days.
func FormatAge(d time.Duration) string {
	switch {
	case d <= 0:
		return "no limit"
	case d%(24*time.Hour) == 0:
		return strconv.FormatInt(int64(d/(24*time.Hour)), 10) + "d"
	}
	return d.String()
}

// FormatSize prints n in the largest unit it has at least one of.
func FormatSize(n int64) string {
	if n < 0 {
		return "no limit"
	}
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	f, u := float64(n), 0
	for f >= 1024 && u < len(units)-1 {
		f /= 1024
		u++
	}
	if u == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", f, units[u])
}

// onDisk rounds a file's size up to 4 KiB blocks, about what it takes
// where the file system won't say.
func onDisk(n int64) int64 { return (n + 4095) &^ 4095 }
