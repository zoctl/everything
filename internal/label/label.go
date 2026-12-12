// Package label parses and prints target labels and target patterns.
//
// A label names one target: @repo//pkg/path:name. The repo part is left
// out for the workspace's main repo, //pkg/path alone means
// //pkg/path:path, and :name is a target in the same package.
package label

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode"
)

// A Label names one target.
type Label struct {
	Repo string // "" for the workspace's main repo
	Pkg  string // slash path from the repo root, "" for the root package
	Name string
}

func (l Label) String() string {
	return l.PkgString() + ":" + l.Name
}

// PkgString prints the label's package: //pkg or @repo//pkg.
func (l Label) PkgString() string {
	if l.Repo == "" {
		return "//" + l.Pkg
	}
	return "@" + l.Repo + "//" + l.Pkg
}

// Compare orders labels by repo, then package, then name.
func Compare(a, b Label) int {
	if c := strings.Compare(a.Repo, b.Repo); c != 0 {
		return c
	}
	if c := strings.Compare(a.Pkg, b.Pkg); c != 0 {
		return c
	}
	return strings.Compare(a.Name, b.Name)
}

// IsLabel reports whether s is written as a label rather than a file
// path: it starts with //, @ or :.
func IsLabel(s string) bool {
	return strings.HasPrefix(s, "//") || strings.HasPrefix(s, "@") || strings.HasPrefix(s, ":")
}

// Parse parses s as a label. A label starting with : is in the package
// of from, and one starting with // is in the repo of from. @//pkg:name
// is the main repo from anywhere.
func Parse(s string, from Label) (Label, error) {
	var l Label
	switch {
	case strings.HasPrefix(s, ":"):
		l = Label{Repo: from.Repo, Pkg: from.Pkg, Name: s[1:]}
	case strings.HasPrefix(s, "//"), strings.HasPrefix(s, "@"):
		repo, rest, err := splitRepo(s, from.Repo)
		if err != nil {
			return Label{}, err
		}
		pkg, name, hasName := strings.Cut(rest, ":")
		if !hasName {
			if pkg == "" {
				return Label{}, fmt.Errorf("label %q: the root package needs a target name, like //:name", s)
			}
			name = path.Base(pkg)
		}
		l = Label{Repo: repo, Pkg: pkg, Name: name}
	default:
		return Label{}, fmt.Errorf("label %q: a label starts with //, @ or :", s)
	}
	if err := l.Valid(); err != nil {
		return Label{}, fmt.Errorf("label %q: %w", s, err)
	}
	return l, nil
}

// splitRepo takes the repo off s, which starts with // or @repo//, and
// returns what follows the //.
func splitRepo(s, current string) (repo, rest string, err error) {
	if strings.HasPrefix(s, "//") {
		return current, s[2:], nil
	}
	i := strings.Index(s, "//")
	if i < 0 {
		return "", "", fmt.Errorf("%q: a label in another repo looks like @repo//pkg:name", s)
	}
	return s[1:i], s[i+2:], nil
}

// Valid checks the label's repo, package and name.
func (l Label) Valid() error {
	if l.Repo != "" {
		if err := ValidRepo(l.Repo); err != nil {
			return err
		}
	}
	if err := ValidPkg(l.Pkg); err != nil {
		return err
	}
	return ValidName(l.Name)
}

// ValidRepo checks a repo name: letters, digits, _, - and ., not
// starting with a dot.
func ValidRepo(s string) error {
	if s == "" {
		return errors.New("empty repo name")
	}
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' && r != '.' {
			return fmt.Errorf("repo name %q can only have letters, digits, _, - and .", s)
		}
	}
	if s[0] == '.' {
		return fmt.Errorf("repo name %q can't start with a dot", s)
	}
	return nil
}

// ValidPkg checks a package path: slash separated, no empty elements and
// none starting with a dot. The root package is "".
func ValidPkg(s string) error {
	if s == "" {
		return nil
	}
	for _, seg := range strings.Split(s, "/") {
		switch {
		case seg == "":
			return fmt.Errorf("package %q has an empty path element", s)
		case seg[0] == '.':
			return fmt.Errorf("package %q has a path element starting with a dot", s)
		case badChars(seg):
			return fmt.Errorf("package %q can't have :, @, quotes, backslashes or spaces", s)
		}
	}
	return nil
}

// ValidName checks a target name. all and ... are kept for patterns.
func ValidName(s string) error {
	switch {
	case s == "":
		return errors.New("empty target name")
	case s == "all", s == "...":
		return fmt.Errorf("target name %q is kept for patterns", s)
	case s == ".", s == "..":
		return fmt.Errorf("target name %q isn't allowed", s)
	case strings.Contains(s, "/") || badChars(s):
		return fmt.Errorf("target name %q can't have /, :, @, quotes, backslashes or spaces", s)
	}
	return nil
}

func badChars(s string) bool {
	return strings.ContainsAny(s, ":@\"\\") || strings.IndexFunc(s, unicode.IsSpace) >= 0
}

// A Pattern selects targets: //pkg:name, //pkg:all, //pkg/... or
// @repo//..., absolute or relative to a working package.
type Pattern struct {
	Repo      string
	Pkg       string
	Recursive bool   // Pkg and every package under it
	Name      string // "" for every target in the package
	text      string
}

func (p Pattern) String() string { return p.text }

// Relative reports whether s is a pattern relative to the working
// package rather than one starting with // or @.
func Relative(s string) bool {
	return !strings.HasPrefix(s, "//") && !strings.HasPrefix(s, "@")
}

// ParsePattern parses s. A relative pattern (:name, sub:all, sub/...,
// ...) is resolved against the package and repo of from.
func ParsePattern(s string, from Label) (Pattern, error) {
	abs := s
	if Relative(s) {
		p, name, hasName := strings.Cut(s, ":")
		abs = "//" + joinPkg(from.Pkg, p)
		if hasName {
			abs += ":" + name
		}
	}
	repo, rest, err := splitRepo(abs, from.Repo)
	if err != nil {
		return Pattern{}, fmt.Errorf("pattern %w", err)
	}
	pat := Pattern{Repo: repo, text: s}
	pkg, name, hasName := strings.Cut(rest, ":")
	switch {
	case pkg == "..." || strings.HasSuffix(pkg, "/..."):
		pat.Recursive = true
		pkg = strings.TrimSuffix(strings.TrimSuffix(pkg, "..."), "/")
		if hasName && name != "all" {
			return Pattern{}, fmt.Errorf("pattern %q: a /... pattern takes no target name", s)
		}
	case hasName:
		if name != "all" {
			if err := ValidName(name); err != nil {
				return Pattern{}, fmt.Errorf("pattern %q: %w", s, err)
			}
			pat.Name = name
		}
	default:
		if pkg == "" {
			return Pattern{}, fmt.Errorf("pattern %q: use //:all or //... for the root package", s)
		}
		pat.Name = path.Base(pkg)
	}
	if repo != "" {
		if err := ValidRepo(repo); err != nil {
			return Pattern{}, fmt.Errorf("pattern %q: %w", s, err)
		}
	}
	if err := ValidPkg(pkg); err != nil {
		return Pattern{}, fmt.Errorf("pattern %q: %w", s, err)
	}
	pat.Pkg = pkg
	return pat, nil
}

// Match reports whether the pattern selects l.
func (p Pattern) Match(l Label) bool {
	if l.Repo != p.Repo {
		return false
	}
	if p.Recursive {
		return p.Pkg == "" || l.Pkg == p.Pkg || strings.HasPrefix(l.Pkg, p.Pkg+"/")
	}
	return l.Pkg == p.Pkg && (p.Name == "" || l.Name == p.Name)
}

func joinPkg(base, rel string) string {
	switch {
	case rel == "" || rel == ".":
		return base
	case base == "":
		return rel
	}
	return base + "/" + rel
}
