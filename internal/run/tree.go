package run

import (
	"fmt"
	"sort"
	"strings"

	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/reapi"
)

// dirTree is an input root being put together.
type dirTree struct {
	files map[string]reapi.FileNode
	links map[string]reapi.SymlinkNode
	dirs  map[string]*dirTree
}

func newDirTree() *dirTree {
	return &dirTree{files: map[string]reapi.FileNode{}, links: map[string]reapi.SymlinkNode{}, dirs: map[string]*dirTree{}}
}

// taken reports whether name is a file or a symlink of d.
func (d *dirTree) taken(name string) bool {
	_, file := d.files[name]
	_, link := d.links[name]
	return file || link
}

// mkdir returns the directory at the slash path p, making what's missing.
func (d *dirTree) mkdir(p string) (*dirTree, error) {
	if p == "" {
		return d, nil
	}
	cur := d
	for i, name := range strings.Split(p, "/") {
		if cur.taken(name) {
			return nil, fmt.Errorf("%s is a file and a directory in the inputs", strings.Join(strings.Split(p, "/")[:i+1], "/"))
		}
		next := cur.dirs[name]
		if next == nil {
			next = newDirTree()
			cur.dirs[name] = next
		}
		cur = next
	}
	return cur, nil
}

// buildTree stores the input root holding files and the directories
// dirs, as REAPI Directory messages, and returns its digest and those
// of every directory in it, the root's among them.
func buildTree(s *cas.Store, files []File, dirs []string) (reapi.Digest, []reapi.Digest, error) {
	root := newDirTree()
	for _, f := range files {
		parent, name := "", f.Path
		if i := strings.LastIndex(f.Path, "/"); i >= 0 {
			parent, name = f.Path[:i], f.Path[i+1:]
		}
		d, err := root.mkdir(parent)
		if err != nil {
			return reapi.Digest{}, nil, err
		}
		if d.dirs[name] != nil {
			return reapi.Digest{}, nil, fmt.Errorf("%s is a file and a directory in the inputs", f.Path)
		}
		// The same path again replaces what it was.
		delete(d.files, name)
		delete(d.links, name)
		if f.Link != "" {
			if err := CheckLink(f.Path, f.Link); err != nil {
				return reapi.Digest{}, nil, err
			}
			d.links[name] = reapi.SymlinkNode{Name: name, Target: f.Link}
			continue
		}
		d.files[name] = reapi.FileNode{Name: name, Digest: f.Digest, Executable: f.Executable}
	}
	for _, p := range dirs {
		if _, err := root.mkdir(p); err != nil {
			return reapi.Digest{}, nil, err
		}
	}
	var all []reapi.Digest
	dg, err := root.store(s, &all)
	return dg, all, err
}

func (d *dirTree) store(s *cas.Store, all *[]reapi.Digest) (reapi.Digest, error) {
	var msg reapi.Directory
	for _, name := range sortedKeys(d.files) {
		msg.Files = append(msg.Files, d.files[name])
	}
	for _, name := range sortedKeys(d.dirs) {
		dg, err := d.dirs[name].store(s, all)
		if err != nil {
			return reapi.Digest{}, err
		}
		msg.Directories = append(msg.Directories, reapi.DirectoryNode{Name: name, Digest: dg})
	}
	for _, name := range sortedKeys(d.links) {
		msg.Symlinks = append(msg.Symlinks, d.links[name])
	}
	dg, err := s.Put(msg.Marshal())
	*all = append(*all, dg)
	return dg, err
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
