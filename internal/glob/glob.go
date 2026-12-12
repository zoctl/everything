// Package glob lists files and matches slash paths against patterns
// where *, ? and [...] stay inside one path element and ** spans any
// number of them.
package glob

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Valid checks a pattern: relative, no . or .. elements, ** only as a
// whole element.
func Valid(pattern string) error {
	if pattern == "" {
		return errors.New("empty glob pattern")
	}
	if strings.HasPrefix(pattern, "/") {
		return fmt.Errorf("glob pattern %q is absolute", pattern)
	}
	for _, seg := range strings.Split(pattern, "/") {
		switch {
		case seg == "":
			return fmt.Errorf("glob pattern %q has an empty path element", pattern)
		case seg == "." || seg == "..":
			return fmt.Errorf("glob pattern %q can't use . or ..", pattern)
		case seg == "**":
		case strings.Contains(seg, "**"):
			return fmt.Errorf("glob pattern %q: ** has to be a whole path element", pattern)
		default:
			if _, err := path.Match(seg, ""); err != nil {
				return fmt.Errorf("glob pattern %q: %w", pattern, err)
			}
		}
	}
	return nil
}

// Match reports whether the slash path name matches pattern.
func Match(pattern, name string) bool {
	return match(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

func match(pat, name []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			for len(pat) > 0 && pat[0] == "**" {
				pat = pat[1:]
			}
			if len(pat) == 0 {
				return true
			}
			for i := range len(name) + 1 {
				if match(pat, name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		if ok, _ := path.Match(pat[0], name[0]); !ok {
			return false
		}
		pat, name = pat[1:], name[1:]
	}
	return len(name) == 0
}

// Filter returns the files matching any include pattern and no exclude
// pattern, in their order.
func Filter(files, include, exclude []string) []string {
	var out []string
	for _, f := range files {
		if matchAny(include, f) && !matchAny(exclude, f) {
			out = append(out, f)
		}
	}
	return out
}

func matchAny(patterns []string, name string) bool {
	for _, p := range patterns {
		if Match(p, name) {
			return true
		}
	}
	return false
}

// Files lists the files under dir as sorted slash paths relative to it.
// It skips directories whose names start with a dot and those skip
// returns true for (rel is the directory's slash path from dir), and
// symlinks to directories.
func Files(dir string, skip func(rel string) bool) ([]string, error) {
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case d.IsDir():
			if strings.HasPrefix(d.Name(), ".") || (skip != nil && skip(rel)) {
				return filepath.SkipDir
			}
			return nil
		case d.Type()&fs.ModeSymlink != 0:
			if fi, err := os.Stat(p); err != nil || !fi.Mode().IsRegular() {
				return nil
			}
		case !d.Type().IsRegular():
			return nil
		}
		out = append(out, rel)
		return nil
	})
	sort.Strings(out)
	return out, err
}
