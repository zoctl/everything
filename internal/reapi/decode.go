package reapi

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// pair decodes a message of two strings, fields 1 and 2: a SymlinkNode
// or an OutputSymlink.
func pair(b []byte) (one, two string, err error) {
	err = fields(b, func(num int, v uint64, data []byte) error {
		switch num {
		case 1:
			one = string(data)
		case 2:
			two = string(data)
		}
		return nil
	})
	return one, two, err
}

// UnmarshalDirectory decodes a Directory.
func UnmarshalDirectory(b []byte) (*Directory, error) {
	d := &Directory{}
	err := fields(b, func(num int, v uint64, data []byte) error {
		switch num {
		case 1:
			var f FileNode
			err := fields(data, func(num int, v uint64, data []byte) error {
				var err error
				switch num {
				case 1:
					f.Name = string(data)
				case 2:
					f.Digest, err = UnmarshalDigest(data)
				case 4:
					f.Executable = v != 0
				}
				return err
			})
			d.Files = append(d.Files, f)
			return err
		case 2:
			var n DirectoryNode
			err := fields(data, func(num int, v uint64, data []byte) error {
				var err error
				switch num {
				case 1:
					n.Name = string(data)
				case 2:
					n.Digest, err = UnmarshalDigest(data)
				}
				return err
			})
			d.Directories = append(d.Directories, n)
			return err
		case 3:
			name, target, err := pair(data)
			d.Symlinks = append(d.Symlinks, SymlinkNode{Name: name, Target: target})
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return d, nil
}

// UnmarshalPlatform decodes a Platform.
func UnmarshalPlatform(b []byte) (Platform, error) {
	var p Platform
	err := fields(b, func(num int, v uint64, data []byte) error {
		if num != 1 {
			return nil
		}
		var pr Property
		err := fields(data, func(num int, v uint64, data []byte) error {
			switch num {
			case 1:
				pr.Name = string(data)
			case 2:
				pr.Value = string(data)
			}
			return nil
		})
		p = append(p, pr)
		return err
	})
	return p, err
}

// UnmarshalCommand decodes a Command.
func UnmarshalCommand(b []byte) (*Command, error) {
	c := &Command{}
	err := fields(b, func(num int, v uint64, data []byte) error {
		var err error
		switch num {
		case 1:
			c.Arguments = append(c.Arguments, string(data))
		case 2:
			var ev EnvVar
			err = fields(data, func(num int, v uint64, data []byte) error {
				switch num {
				case 1:
					ev.Name = string(data)
				case 2:
					ev.Value = string(data)
				}
				return nil
			})
			c.Env = append(c.Env, ev)
		case 3:
			c.OutputFiles = append(c.OutputFiles, string(data))
		case 4:
			c.OutputDirectories = append(c.OutputDirectories, string(data))
		case 5:
			c.Platform, err = UnmarshalPlatform(data)
		case 6:
			c.WorkingDirectory = string(data)
		case 7:
			c.OutputPaths = append(c.OutputPaths, string(data))
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return c, nil
}

// UnmarshalAction decodes an Action. Platform is the action's own, which
// newer clients set beside the command's.
func UnmarshalAction(b []byte) (*Action, error) {
	a := &Action{}
	err := fields(b, func(num int, v uint64, data []byte) error {
		var err error
		switch num {
		case 1:
			a.CommandDigest, err = UnmarshalDigest(data)
		case 2:
			a.InputRootDigest, err = UnmarshalDigest(data)
		case 6:
			err = fields(data, func(num int, v uint64, _ []byte) error {
				switch num {
				case 1:
					a.Timeout += time.Duration(v) * time.Second
				case 2:
					a.Timeout += time.Duration(v)
				}
				return nil
			})
		case 7:
			a.DoNotCache = v != 0
		case 10:
			a.Platform, err = UnmarshalPlatform(data)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return a, nil
}

// Marshal encodes t.
func (t *Tree) Marshal() []byte {
	var e enc
	root := t.Root
	if root == nil {
		root = &Directory{}
	}
	e.bytes(1, root.Marshal())
	for _, c := range t.Children {
		e.bytes(2, c.Marshal())
	}
	return e
}

// UnmarshalTree decodes a Tree.
func UnmarshalTree(b []byte) (*Tree, error) {
	t := &Tree{Root: &Directory{}}
	err := fields(b, func(num int, v uint64, data []byte) error {
		switch num {
		case 1:
			d, err := UnmarshalDirectory(data)
			t.Root = d
			return err
		case 2:
			d, err := UnmarshalDirectory(data)
			t.Children = append(t.Children, d)
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return t, nil
}

// MaxTreeFiles is how many files, symlinks and directories a tree may
// come to.
// Directories are named by digest, so one a few kilobytes long can
// hold the same directory under many names, level upon level, and
// walk out to more files than there's memory for.
const MaxTreeFiles = 1 << 22

// ValidName reports whether name can be an entry of a directory: one
// path element, and not one that leads somewhere else.
func ValidName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00") && !strings.ContainsRune(name, filepath.Separator)
}

// Dirs calls f with t's root and each of its children: every
// directory once, under however many names the tree has it.
func (t *Tree) Dirs(f func(d *Directory)) {
	if t.Root != nil {
		f(t.Root)
	}
	for _, c := range t.Children {
		if c != nil {
			f(c)
		}
	}
}

// Walk calls file with every file in t and link with every symlink, by
// their slash paths from the root. A directory t doesn't hold counts as
// empty. A tree that couldn't be laid out as it reads is an error: an
// entry whose name isn't one, a name twice in a directory, or more
// files than MaxTreeFiles.
func (t *Tree) Walk(file func(path string, n FileNode), link func(path string, n SymlinkNode)) error {
	byDigest := map[Digest]*Directory{}
	for _, c := range t.Children {
		byDigest[DigestOf(c.Marshal())] = c
	}
	count := 0
	var walk func(prefix string, d *Directory, depth int) error
	walk = func(prefix string, d *Directory, depth int) error {
		if d == nil {
			return nil
		}
		if depth > 1000 {
			return fmt.Errorf("the tree is more than 1000 directories deep at %s", prefix)
		}
		if count += len(d.Files) + len(d.Symlinks) + len(d.Directories); count > MaxTreeFiles {
			return fmt.Errorf("the tree has more than %d files", MaxTreeFiles)
		}
		names := make(map[string]bool, len(d.Files)+len(d.Symlinks)+len(d.Directories))
		name := func(s string) error {
			switch {
			case !ValidName(s):
				return fmt.Errorf("the tree has an entry named %q in %q", s, prefix)
			case names[s]:
				return fmt.Errorf("the tree has %s%s twice", prefix, s)
			}
			names[s] = true
			return nil
		}
		for _, n := range d.Files {
			if err := name(n.Name); err != nil {
				return err
			}
			file(prefix+n.Name, n)
		}
		for _, n := range d.Symlinks {
			if err := name(n.Name); err != nil {
				return err
			}
			link(prefix+n.Name, n)
		}
		for _, sub := range d.Directories {
			if err := name(sub.Name); err != nil {
				return err
			}
			if err := walk(prefix+sub.Name+"/", byDigest[sub.Digest], depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	return walk("", t.Root, 0)
}
