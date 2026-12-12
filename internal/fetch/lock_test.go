package fetch

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zoctl/everything/internal/build"
)

// releases writes a go.dev style index of versions, stable unless they
// have rc in them, and returns its file:// URL and each version's sum
// for this platform.
func releases(t *testing.T, versions ...string) (string, map[string]string) {
	t.Helper()
	var rels []map[string]any
	sums := map[string]string{}
	for _, v := range versions {
		var files []map[string]string
		for _, p := range append(LockPlatforms, build.Platform(), "windows_amd64") {
			goos, arch, _ := strings.Cut(p, "_")
			s := sha256.Sum256([]byte(v + p))
			files = append(files, map[string]string{"os": goos, "arch": arch, "sha256": hex.EncodeToString(s[:]), "kind": "archive"})
			if p == build.Platform() {
				sums[v] = hex.EncodeToString(s[:])
			}
		}
		files = append(files, map[string]string{"os": "", "arch": "", "sha256": strings.Repeat("0", 64), "kind": "source"})
		rels = append(rels, map[string]any{"version": "go" + v, "stable": !strings.Contains(v, "rc"), "files": files})
	}
	b, _ := json.Marshal(rels)
	p := filepath.Join(t.TempDir(), "releases.json")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return "file://" + p, sums
}

func TestLock(t *testing.T) {
	ctx := context.Background()
	archive := tarOf(t, tar.Header{Name: "tc/bin/tool", Mode: 0o755, Typeflag: tar.TypeReg})
	archive.Close()
	data, _ := os.ReadFile(archive.Name())
	s := sha256.Sum256(data)
	toolSum := hex.EncodeToString(s[:])

	ws := t.TempDir()
	os.WriteFile(filepath.Join(ws, build.ConfigFile), []byte(`
toolchain "go" { version = ">= 1.25, < 1.27" }

toolchain "tool" {
  url   = "file://`+archive.Name()+`"
  strip = "tc"
}
`), 0o644)
	index, sums := releases(t, "1.27.0", "1.26.2", "1.26.3", "1.26.4rc1", "1.25.9")
	cache := t.TempDir()
	t.Cleanup(func() { RemoveAll(cache) })
	f := &Fetcher{Dir: cache, GoReleases: index}
	w, diags := build.LoadConfig(ws)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	if err := f.Lock(ctx, w, false); err != nil {
		t.Fatal(err)
	}
	g, tool := w.Toolchains["go"], w.Toolchains["tool"]
	if g.Version != "1.26.3" || g.SHA256 != sums["1.26.3"] || len(g.SHA256s) < len(LockPlatforms) || g.SHA256s["windows_amd64"] != "" {
		t.Errorf("go = %+v", g)
	}
	if tool.SHA256 != toolSum || len(tool.SHA256s) != 1 {
		t.Errorf("tool = %+v", tool)
	}
	if fi, err := os.Stat(filepath.Join(cache, "toolchains", toolSum, "tc", "bin", "tool")); err != nil || fi.Mode()&0o222 != 0 {
		t.Errorf("tool unpacked: %v %v", fi, err)
	}
	lock, err := os.ReadFile(filepath.Join(ws, build.LockFile))
	if err != nil || !strings.Contains(string(lock), `version = "1.26.3"`) || !strings.Contains(string(lock), toolSum) {
		t.Errorf("lock file %q: %v", lock, err)
	}

	// A newer release stays out until -upgrade.
	index, sums = releases(t, "1.26.5", "1.26.3")
	f = &Fetcher{Dir: cache, GoReleases: index}
	w, _ = build.LoadConfig(ws)
	if err := f.Lock(ctx, w, false); err != nil || w.Toolchains["go"].Version != "1.26.3" {
		t.Errorf("lock again: go %s, %v", w.Toolchains["go"].Version, err)
	}
	if err := f.Lock(ctx, w, true); err != nil || w.Toolchains["go"].Version != "1.26.5" || w.Toolchains["go"].SHA256 != sums["1.26.5"] {
		t.Errorf("lock -upgrade: go %+v, %v", w.Toolchains["go"], err)
	}
	if w.Toolchains["tool"].SHA256 != toolSum {
		t.Errorf("tool after -upgrade = %+v", w.Toolchains["tool"])
	}

	// An archive that's changed since it was locked is refused.
	os.WriteFile(archive.Name(), append(data, 0), 0o644)
	w, _ = build.LoadConfig(ws)
	_, err = (&Fetcher{Dir: t.TempDir()}).Toolchain(ctx, w.Toolchains["tool"])
	if err == nil || !strings.Contains(err.Error(), "everything.hcl.lock says") {
		t.Errorf("changed archive: %v", err)
	}

	// No release allowed.
	os.WriteFile(filepath.Join(ws, build.ConfigFile), []byte(`toolchain "go" { version = "~> 1.30" }`), 0o644)
	w, _ = build.LoadConfig(ws)
	if err := f.Lock(ctx, w, false); err == nil || !strings.Contains(err.Error(), "no stable go ~> 1.30") {
		t.Errorf("go ~> 1.30: %v", err)
	}
	if v, err := f.LatestGo(ctx); v != "1.26.5" || err != nil {
		t.Errorf("LatestGo = %q, %v", v, err)
	}
}
