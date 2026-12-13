package gen

import (
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"os"
	"path/filepath"
	"time"

	"github.com/zoctl/everything/internal/gc"
)

// scanFormat changes whenever what readGoFile keeps does, so caches
// from older versions go unread.
const scanFormat = 3

// A scanCache keeps what readGoFile found in each Go file by its
// absolute path, with the size and modification time it had, so the
// next scan reads only the files that changed.
type scanCache struct {
	file string
	old  map[string]cachedFile
	new  map[string]cachedFile
	now  time.Time
}

type cachedFile struct {
	Size    int64
	Mod     int64 // UnixNano
	Pkg     string
	Imports []string
	Embeds  []string
	Build   []string
	Names   []string
	Cgo     bool
	Err     string
}

// openCache reads the cache in dir for the workspace at root. A missing
// or unreadable cache is an empty one.
func openCache(dir, root string) *scanCache {
	sum := sha256.Sum256([]byte(root))
	c := &scanCache{
		file: filepath.Join(dir, "scan", "v1-"+hex.EncodeToString(sum[:8])),
		old:  map[string]cachedFile{},
		new:  map[string]cachedFile{},
		now:  time.Now(),
	}
	f, err := os.Open(c.file)
	if err != nil {
		return c
	}
	defer f.Close()
	gc.Touch(c.file, nil)
	var hdr int
	d := gob.NewDecoder(f)
	if d.Decode(&hdr) != nil || hdr != scanFormat || d.Decode(&c.old) != nil {
		c.old = map[string]cachedFile{}
	}
	return c
}

// read is readGoFile through the cache.
func (c *scanCache) read(name string) (*goFile, error) {
	if c == nil {
		return readGoFile(name)
	}
	fi, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	size, mod := fi.Size(), fi.ModTime().UnixNano()
	if e, ok := c.old[name]; ok && e.Size == size && e.Mod == mod {
		c.new[name] = e
		return e.goFile()
	}
	f, err := readGoFile(name)
	// A file changed within the last two seconds could change again
	// with the same time and size; leave it for the next scan to read.
	if c.now.Sub(fi.ModTime()) < 2*time.Second {
		return f, err
	}
	e := cachedFile{Size: size, Mod: mod}
	if err != nil {
		e.Err = err.Error()
	} else {
		e.Pkg, e.Imports, e.Embeds, e.Build, e.Names, e.Cgo = f.pkg, f.imports, f.embeds, f.build, f.names, f.cgo
	}
	c.new[name] = e
	return f, err
}

func (e cachedFile) goFile() (*goFile, error) {
	if e.Err != "" {
		return nil, cachedErr(e.Err)
	}
	return &goFile{pkg: e.Pkg, imports: e.Imports, embeds: e.Embeds, build: e.Build, names: e.Names, cgo: e.Cgo}, nil
}

// readProto is protoImports through the cache.
func (c *scanCache) readProto(name string) ([]string, error) {
	if c == nil {
		return protoImports(name)
	}
	fi, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	size, mod := fi.Size(), fi.ModTime().UnixNano()
	if e, ok := c.old[name]; ok && e.Size == size && e.Mod == mod {
		c.new[name] = e
		if e.Err != "" {
			return nil, cachedErr(e.Err)
		}
		return e.Imports, nil
	}
	imports, err := protoImports(name)
	if c.now.Sub(fi.ModTime()) < 2*time.Second {
		return imports, err
	}
	e := cachedFile{Size: size, Mod: mod, Imports: imports}
	if err != nil {
		e.Err = err.Error()
	}
	c.new[name] = e
	return imports, err
}

type cachedErr string

func (e cachedErr) Error() string { return string(e) }

// save writes the files this scan saw, dropping the rest, when that
// changes anything. It's a cache: failing to write it isn't an error.
func (c *scanCache) save() {
	if c == nil || sameEntries(c.old, c.new) {
		return
	}
	if err := os.MkdirAll(filepath.Dir(c.file), 0o755); err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(c.file), ".scan-*")
	if err != nil {
		return
	}
	e := gob.NewEncoder(tmp)
	err = e.Encode(scanFormat)
	if err == nil {
		err = e.Encode(c.new)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), c.file)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
}

// sameEntries reports whether the scan found the cache as it was: every
// entry still there, none added. Entries are equal when their stats
// are, since read keeps a hit as it found it.
func sameEntries(old, new map[string]cachedFile) bool {
	if len(old) != len(new) {
		return false
	}
	for k, n := range new {
		o, ok := old[k]
		if !ok || o.Size != n.Size || o.Mod != n.Mod {
			return false
		}
	}
	return true
}
