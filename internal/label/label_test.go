package label

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	from := Label{Repo: "lib", Pkg: "a/b"}
	for _, tc := range []struct {
		in   string
		want string
	}{
		{":x", "@lib//a/b:x"},
		{"//c/d:y", "@lib//c/d:y"},
		{"//c/d", "@lib//c/d:d"},
		{"//:root", "@lib//:root"},
		{"@other//p:q", "@other//p:q"},
		{"@other//p", "@other//p:p"},
		{"@//p:q", "//p:q"},
		{"//c/d:with.dots-and_more+", "@lib//c/d:with.dots-and_more+"},
	} {
		l, err := Parse(tc.in, from)
		if err != nil {
			t.Errorf("Parse(%q): %v", tc.in, err)
			continue
		}
		if got := l.String(); got != tc.want {
			t.Errorf("Parse(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

func TestParseErrors(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"x", "starts with"},
		{"//", "root package needs a target name"},
		{"//a:", "empty target name"},
		{"//a:all", "kept for patterns"},
		{"//a:b/c", "can't have /"},
		{"//a//b:c", "empty path element"},
		{"//a/.git:c", "starting with a dot"},
		{"//a/../b:c", "starting with a dot"},
		{"@bad repo//a:b", "letters, digits"},
		{"@nodoubleslash", "looks like @repo//"},
		{"//a b:c", "spaces"},
	} {
		_, err := Parse(tc.in, Label{})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Parse(%q) error = %v, want %q", tc.in, err, tc.want)
		}
	}
}

func TestPatterns(t *testing.T) {
	from := Label{Pkg: "a"}
	labels := []Label{
		{Pkg: "", Name: "root"},
		{Pkg: "a", Name: "x"},
		{Pkg: "a", Name: "y"},
		{Pkg: "a/b", Name: "z"},
		{Pkg: "ab", Name: "w"},
		{Repo: "r", Pkg: "a", Name: "x"},
	}
	for _, tc := range []struct {
		pattern string
		want    string
	}{
		{"//...", "//:root //a:x //a:y //a/b:z //ab:w"},
		{"//a/...", "//a:x //a:y //a/b:z"},
		{"//a:all", "//a:x //a:y"},
		{"//a/...:all", "//a:x //a:y //a/b:z"},
		{"//a:x", "//a:x"},
		{"//a/b", ""}, // //a/b:b
		{"//a/b:z", "//a/b:z"},
		{"//:all", "//:root"},
		{"@r//...", "@r//a:x"},
		{":all", "//a:x //a:y"},
		{":y", "//a:y"},
		{"...", "//a:x //a:y //a/b:z"},
		{"b:all", "//a/b:z"},
		{"b/...", "//a/b:z"},
	} {
		p, err := ParsePattern(tc.pattern, from)
		if err != nil {
			t.Errorf("ParsePattern(%q): %v", tc.pattern, err)
			continue
		}
		var got []string
		for _, l := range labels {
			if p.Match(l) {
				got = append(got, l.String())
			}
		}
		if g := strings.Join(got, " "); g != tc.want {
			t.Errorf("%q matched %q, want %q", tc.pattern, g, tc.want)
		}
	}
	for _, bad := range []string{"//a/...:x", "//", "//a:b/c", "@x y//..."} {
		if _, err := ParsePattern(bad, from); err == nil {
			t.Errorf("ParsePattern(%q) succeeded", bad)
		}
	}
}

func TestCompare(t *testing.T) {
	a := Label{Pkg: "a", Name: "z"}
	b := Label{Pkg: "b", Name: "a"}
	c := Label{Repo: "r", Pkg: "a", Name: "a"}
	if Compare(a, b) >= 0 || Compare(b, c) >= 0 || Compare(a, a) != 0 {
		t.Error("labels sort by repo, package, then name")
	}
}
