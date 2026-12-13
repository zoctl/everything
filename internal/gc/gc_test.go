package gc

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRun(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	// What each entry holds and how long ago it was used.
	for _, f := range []struct {
		path string
		size int
		ago  time.Duration
	}{
		{"cas/aa/aaaa", 8192, 50 * time.Hour},
		{"cas/aa/aaaa.x", 8192, 2 * time.Hour},
		{"cas/bb/bbbb", 8192, 30 * time.Minute},
		{"ac/cc/cccc", 100, 40 * time.Hour},
		{"toolchains/t1/bin/go", 20000, 0},
		{"caches/t1/GOCACHE/x", 4096, 0},
		{"gomod/example.com/m@v1/m.go", 4096, 0},
		{"scan/v1-x", 10, 3 * time.Hour},
		{"tmp/archive1", 10, 48 * time.Hour},
		{"sandbox/123/in", 10, 30 * time.Minute},
	} {
		p := filepath.Join(dir, filepath.FromSlash(f.path))
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, make([]byte, f.size), 0o444); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(p, now.Add(-f.ago), now.Add(-f.ago))
	}
	at := func(rel string, ago time.Duration) {
		os.Chtimes(filepath.Join(dir, filepath.FromSlash(rel)), now.Add(-ago), now.Add(-ago))
	}
	at("toolchains/t1", 10*time.Hour)
	at("caches/t1", 10*time.Hour)
	os.MkdirAll(filepath.Join(dir, "gomod", ".everything"), 0o755)
	at("gomod", time.Minute)
	at("gomod/.everything", 20*time.Hour)
	at("tmp", 0)
	at("sandbox/123", 30*time.Minute)
	// The toolchain is read-only, as fetch leaves it.
	os.Chmod(filepath.Join(dir, "toolchains", "t1", "bin"), 0o555)
	os.Chmod(filepath.Join(dir, "toolchains", "t1"), 0o555)
	t.Cleanup(func() { RemoveAll(dir) })

	paths := func(es []Entry) []string {
		var out []string
		for _, e := range es {
			out = append(out, e.Path)
		}
		return out
	}

	// No limit: only the dead build's leftover goes.
	res, err := Run(dir, Options{Max: -1, Keep: Keep, Now: now, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(res.Removed); !slices.Equal(got, []string{"tmp/archive1"}) {
		t.Errorf("no limit removes %v", got)
	}
	all := res.Size
	sizes := map[string]int64{}
	ents, _ := Entries(dir)
	for _, e := range ents {
		sizes[e.Path] = e.Size
	}
	if sizes["cas/aa/aaaa"] < 8192 || sizes["toolchains/t1"] < 20000 {
		t.Errorf("sizes %v", sizes)
	}

	// An age limit takes what wasn't used in it, whatever the size.
	res, err = Run(dir, Options{Max: -1, MaxAge: 45 * time.Hour, Keep: Keep, Now: now, DryRun: true})
	if got := paths(res.Removed); err != nil || !slices.Equal(got, []string{"tmp/archive1", "cas/aa/aaaa"}) {
		t.Errorf("age limit removes %v, %v", got, err)
	}

	// A size limit takes the least recently used first, and stops at what
	// was used within Keep.
	want := []string{"tmp/archive1", "cas/aa/aaaa", "ac/cc/cccc", "gomod"}
	max := all
	for _, p := range want {
		max -= sizes[p]
	}
	res, err = Run(dir, Options{Max: max, Keep: Keep, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(res.Removed); !slices.Equal(got, want) {
		t.Errorf("removed %v, want %v", got, want)
	}
	for _, p := range want {
		if _, err := os.Stat(filepath.Join(dir, p)); !os.IsNotExist(err) {
			t.Errorf("%s still there: %v", p, err)
		}
	}
	if res.Left != res.Size-res.Freed || res.Left > max || res.Left+res.Removed[len(res.Removed)-1].Size <= max {
		t.Errorf("size %d, freed %d, left %d", res.Size, res.Freed, res.Left)
	}

	// Limit 0 leaves only what was used within Keep.
	res, err = Run(dir, Options{Max: 0, Keep: Keep, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	ents, _ = Entries(dir)
	if got := paths(ents); !slices.Equal(got, []string{"cas/bb/bbbb", "sandbox/123"}) {
		t.Errorf("left %v", got)
	}
	if Due(dir, now.Add(Every/2)) || !Due(dir, now.Add(Every)) {
		t.Errorf("Due after a run")
	}
}

func TestLockAndTouch(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	unlock, err := lock(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Run(dir, Options{Max: -1, Now: now}); err != ErrBusy {
		t.Errorf("Run while locked = %v", err)
	}
	// A lock older than Keep was left by a dead run.
	if _, err := Run(dir, Options{Max: -1, Now: now.Add(2 * Keep)}); err != nil {
		t.Errorf("Run after a stale lock = %v", err)
	}
	unlock()

	p := filepath.Join(dir, "f")
	os.WriteFile(p, nil, 0o444)
	old := now.Add(-time.Hour)
	os.Chtimes(p, old, old)
	Touch(p, nil)
	if fi, _ := os.Stat(p); time.Since(fi.ModTime()) > time.Minute {
		t.Errorf("Touch left mtime %v", fi.ModTime())
	}
	recent := now.Add(-time.Minute)
	os.Chtimes(p, recent, recent)
	Touch(p, nil)
	if fi, _ := os.Stat(p); !fi.ModTime().Equal(recent) {
		t.Errorf("Touch moved a recent mtime")
	}
}

func TestSize(t *testing.T) {
	for s, want := range map[string]int64{"10G": 10 << 30, "500MB": 500 << 20, "1.5GiB": 3 << 29, "4096": 4096, "1k": 1024, "off": -1, "0": 0} {
		if got, err := ParseSize(s); got != want || err != nil {
			t.Errorf("ParseSize(%q) = %d, %v", s, got, err)
		}
	}
	for _, s := range []string{"", "ten", "-1G", "5X"} {
		if _, err := ParseSize(s); err == nil || !strings.Contains(err.Error(), "isn't a size") {
			t.Errorf("ParseSize(%q) = %v", s, err)
		}
	}
	if s := FormatSize(3 << 29); s != "1.5 GiB" {
		t.Errorf("FormatSize = %q", s)
	}
	for s, want := range map[string]time.Duration{"30d": 30 * 24 * time.Hour, "1.5d": 36 * time.Hour, "12h": 12 * time.Hour, "off": 0} {
		if got, err := ParseAge(s); got != want || err != nil {
			t.Errorf("ParseAge(%q) = %v, %v", s, got, err)
		}
	}
	for _, s := range []string{"", "0", "-1d", "soon"} {
		if _, err := ParseAge(s); err == nil {
			t.Errorf("ParseAge(%q) works", s)
		}
	}
	if s := FormatAge(30 * 24 * time.Hour); s != "30d" {
		t.Errorf("FormatAge = %q", s)
	}
	// The defaults as text are the defaults.
	if n, err := ParseSize(DefaultSize); n != DefaultMax || err != nil {
		t.Errorf("ParseSize(DefaultSize) = %d, %v", n, err)
	}
	if d, err := ParseAge(DefaultAge); d != DefaultMaxAge || err != nil {
		t.Errorf("ParseAge(DefaultAge) = %v, %v", d, err)
	}
}
