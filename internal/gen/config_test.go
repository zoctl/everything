package gen

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/gc"
)

func TestConfig(t *testing.T) {
	defer func(v string) { build.Version = v }(build.Version)
	build.Version = "v1.2.3"
	want := `# This repo's root for everything, which made this file. everything's
# docs/workspace.md has the format; everything.hcl.lock holds the
# toolchains' sums.

required_version = "~> 1.2"

# The cache's limits; dir moves it out of the user cache directory. The
# environment wins over each: EVERYTHING_CACHE_SIZE, EVERYTHING_CACHE_AGE
# and EVERYTHING_CACHE.
cache {
  size = "10G"
  age  = "30d"
}

toolchain "go" {
  version = "1.26.10"
}

toolchain "node" {
}
`
	got := Config(map[string]string{"node": "", "go": "1.26.10"})
	if string(got) != want {
		t.Errorf("Config =\n%s\nwant\n%s", got, want)
	}

	// What it writes loads, as the limits everything has without it.
	build.Version = ""
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, build.ConfigFile), Config(nil), 0o644); err != nil {
		t.Fatal(err)
	}
	w, diags := build.LoadConfig(dir)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	if c := w.Cache; c == nil || c.Dir != "" || !c.HasSize || c.Size != gc.DefaultMax || !c.HasAge || c.Age != gc.DefaultMaxAge {
		t.Errorf("cache = %+v", c)
	}
}
