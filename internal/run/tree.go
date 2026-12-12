package run

import (
	"fmt"
	"sort"
	"strings"

	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/reapi"
)

// A file is an input's path in the input root and its content.
type file struct {
	path       string
	digest     reapi.Digest
	executable bool
}

// dirTree is an input root being put together.
type dirTree struct {
	files map[string]reapi.FileNode
	dirs  map[string]*dirTree
}

func newDirTree() *dirTree {
	return &dirTree{files: map[string]reapi.FileNode{}, dirs: map[string]*dirTree{}}
}

// mkdir returns the directory at the slash path p, making what's missing.
func (d *dirTree) mkdir(p string) (*dirTree, error) {
	if p == "" {
		return d, nil
	}
	cur := d
	for i, name := range strings.Split(p, "/") {
		if _, ok := cur.files[name]; ok {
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
// dirs, as REAPI Directory messages, and returns its digest.
func buildTree(s *cas.Store, files []file, dirs []string) (reapi.Digest, error) {
	root := newDirTree()
	for _, f := range files {
		parent, name := "", f.path
		if i := strings.LastIndex(f.path, "/"); i >= 0 {
			parent, name = f.path[:i], f.path[i+1:]
		}
		d, err := root.mkdir(parent)
		if err != nil {
			return reapi.Digest{}, err
		}
		if d.dirs[name] != nil {
			return reapi.Digest{}, fmt.Errorf("%s is a file and a directory in the inputs", f.path)
		}
		d.files[name] = reapi.FileNode{Name: name, Digest: f.digest, Executable: f.executable}
	}
	for _, p := range dirs {
		if _, err := root.mkdir(p); err != nil {
			return reapi.Digest{}, err
		}
	}
	return root.store(s)
}

func (d *dirTree) store(s *cas.Store) (reapi.Digest, error) {
	var msg reapi.Directory
	for _, name := range sortedKeys(d.files) {
		msg.Files = append(msg.Files, d.files[name])
	}
	for _, name := range sortedKeys(d.dirs) {
		dg, err := d.dirs[name].store(s)
		if err != nil {
			return reapi.Digest{}, err
		}
		msg.Directories = append(msg.Directories, reapi.DirectoryNode{Name: name, Digest: dg})
	}
	return s.Put(msg.Marshal())
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
