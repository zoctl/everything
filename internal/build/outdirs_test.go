package build

import (
	"reflect"
	"strings"
	"testing"
)

func TestOutDirsAndPlatform(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"everything.hcl": `rule "site" {
  cmd      = "make-site"
  out_dirs = ["public"]
  platform = { OSFamily = "linux", pool = "big" }
}`,
		"BUILD.hcl": `genrule "docs" {
  out_dirs = ["html"]
  cmd      = "mkdir html"
  platform = { ISA = "arm-a64" }
}

site "www" {
  platform = { pool = "small" }
}

genrule "index" {
  srcs = ["html/index.html", "public/a/b.css"]
  outs = ["index.txt"]
  cmd  = "cat $SRCS > $OUT"
}
`,
		"sub/BUILD.hcl": `genrule "x" {
  out_dirs = ["d"]
  cmd      = "mkdir d"
}`,
	})
	w := load(t, dir)
	docs := target(t, w, "//:docs")
	if !reflect.DeepEqual(docs.OutDirs, []string{"html"}) || !docs.Makes() {
		t.Errorf("docs out_dirs = %v", docs.OutDirs)
	}
	if got := docs.Platform; !reflect.DeepEqual(got, map[string]string{"ISA": "arm-a64"}) {
		t.Errorf("docs platform = %v", got)
	}
	if got, want := OSArch(docs.Platform), Platform()[:strings.Index(Platform(), "_")]+"_arm64"; got != want {
		t.Errorf("docs runs on %s, want %s", got, want)
	}
	www := target(t, w, "//:www")
	if !reflect.DeepEqual(www.OutDirs, []string{"public"}) {
		t.Errorf("www out_dirs = %v", www.OutDirs)
	}
	if got := www.Platform; !reflect.DeepEqual(got, map[string]string{"OSFamily": "linux", "pool": "small"}) {
		t.Errorf("www platform = %v", got)
	}
	if got := OSArch(www.Platform); !strings.HasPrefix(got, "linux_") {
		t.Errorf("www runs on %s", got)
	}
	// Files in a directory another target makes are that target's.
	index := target(t, w, "//:index")
	if got := labels(index.RefsOf(Src)); !reflect.DeepEqual(got, []string{"//:docs", "//:www"}) {
		t.Errorf("index src targets = %v", got)
	}
	if len(index.Srcs) != 0 {
		t.Errorf("index srcs = %v, want none: they're generated", index.Srcs)
	}
	if got := target(t, w, "//sub:x").OutDirs; !reflect.DeepEqual(got, []string{"sub/d"}) {
		t.Errorf("sub out_dirs = %v", got)
	}
}

func TestOutDirErrors(t *testing.T) {
	for _, tc := range []struct {
		name, file, want string
	}{
		{"out inside an out dir", `genrule "a" {
  out_dirs = ["d"]
  cmd      = "x"
}
genrule "b" {
  outs = ["d/f"]
  cmd  = "x"
}`, "which is inside a directory //:a makes"},
		{"same dir twice", `genrule "a" {
  out_dirs = ["d"]
  cmd      = "x"
}
genrule "b" {
  out_dirs = ["d"]
  cmd      = "x"
}`, "which //:a already makes"},
		{"reserved property", `genrule "a" {
  outs     = ["f"]
  cmd      = "x"
  platform = { network = "true" }
}`, `"network" can't be set`},
		{"platform not a map", `genrule "a" {
  outs     = ["f"]
  cmd      = "x"
  platform = ["linux"]
}`, "platform has to be a map of strings"},
		{"group with platform", `group "a" {
  platform = { OSFamily = "linux" }
}`, "A group takes only srcs, deps and tags"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := loadErr(t, writeTree(t, map[string]string{"everything.hcl": "", "BUILD.hcl": tc.file}))
			if !strings.Contains(got, tc.want) {
				t.Errorf("errors don't mention %q:\n%s", tc.want, got)
			}
		})
	}
}
