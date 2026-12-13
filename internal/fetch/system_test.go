package fetch

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/sandbox"
)

// sandboxes are the ways to run a toolchain's commands here: without
// the OS sandbox, and with it where there's one.
func sandboxes(t *testing.T) map[string]bool {
	t.Helper()
	ways := map[string]bool{"direct": true}
	if err := sandbox.Check(t.TempDir()); err == nil {
		ways["sandboxed"] = false
	} else if os.Getenv("EVERYTHING_REQUIRE_SANDBOX") != "" {
		t.Fatalf("no sandbox: %v", err)
	}
	return ways
}

func cache(t *testing.T) string {
	dir := t.TempDir()
	t.Cleanup(func() { RemoveAll(dir) })
	return dir
}

func TestKeys(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	install := "./install.sh --prefix=\"$OUT_DIR\" install:x\n"
	k, err := ParseKey(InstallKey(sum, "rust-1.90", []string{"bin", "."}, []string{"CARGO_HOME"}, install))
	if err != nil {
		t.Fatal(err)
	}
	if want := (&KeyParts{Sum: sum, Strip: "rust-1.90", Path: []string{"bin", "."}, Caches: []string{"CARGO_HOME"}, Install: install}); !reflect.DeepEqual(k, want) {
		t.Errorf("install key = %+v, want %+v", k, want)
	}
	if InstallKey(sum, "s", nil, nil, "") != Key(sum, "s", nil, nil) {
		t.Errorf("a toolchain without an install has a key of its own")
	}
	sys := SystemKey{
		Version: "Apple Swift version 6.2\nTarget: arm64-apple-macosx26.0", Probe: "swift --version",
		Path: []string{"/Applications/Some Xcode.app/usr/bin"}, Read: []string{"/Applications/Some Xcode.app"},
		Env: map[string]string{"DEVELOPER_DIR": "/Applications/Some Xcode.app"}, Caches: []string{"MODULES"}, UserTemp: true,
	}
	k, err = ParseKey(sys.String())
	if err != nil {
		t.Fatal(err)
	}
	if k.System == nil || !reflect.DeepEqual(*k.System, sys) || k.Sum != "" {
		t.Errorf("system key = %+v", k.System)
	}
	for _, bad := range []string{
		"",
		"sha256:" + sum,
		Key(sum, "s", nil, []string{"../../x"}),
		Key(sum, "/etc", nil, nil),
		Key(sum, "s", nil, nil) + " install:",
		Key(sum, "s", nil, nil) + " install:not base64!",
		"system:",
		"system:{}",
		`system:{"version":"","probe":"x"}`,
		`system:{"version":"1","probe":""}`,
		`system:{"version":"1","probe":"x","path":["bin"]}`,
		`system:{"version":"1","probe":"x","read":["/opt/../etc"]}`,
		`system:{"version":"1","probe":"x","caches":["../x"]}`,
		`system:{"version":"1","probe":"x","more":true}`,
		`system:{"version":"1","probe":"x"} {}`,
	} {
		if k, err := ParseKey(bad); err == nil {
			t.Errorf("ParseKey(%q) = %+v", bad, k)
		}
	}
}

// An archive in parts, as Rust's is, and the install that puts them
// together.
func TestInstall(t *testing.T) {
	ctx := context.Background()
	a := tarOf(t,
		tar.Header{Name: "tc/rustc/bin/rustc", Mode: 0o755, Typeflag: tar.TypeReg},
		tar.Header{Name: "tc/cargo/bin/cargo", Mode: 0o755, Typeflag: tar.TypeReg},
		tar.Header{Name: "tc/std/lib/libstd.rlib", Mode: 0o644, Typeflag: tar.TypeReg},
	)
	a.Close()
	data, _ := os.ReadFile(a.Name())
	s := sha256.Sum256(data)
	sum := hex.EncodeToString(s[:])
	const merge = `set -e
mkdir "$OUT_DIR/bin" "$OUT_DIR/lib"
cp rustc/bin/* cargo/bin/* "$OUT_DIR/bin/"
cp std/lib/* "$OUT_DIR/lib/"
pwd > "$OUT_DIR/from"`
	block := func(install string) *build.Toolchain {
		return &build.Toolchain{
			Name: "rust", Platform: build.Platform(), URL: "file://" + a.Name(), Strip: "tc", Path: []string{"bin"},
			Caches: []string{"CARGO_HOME"}, Install: install, SHA256: sum, SHA256s: map[string]string{build.Platform(): sum}, Pinned: true,
		}
	}
	for way, direct := range sandboxes(t) {
		dir := cache(t)
		var logs []string
		f := &Fetcher{Dir: dir, NoSandbox: direct, Log: func(format string, args ...any) { logs = append(logs, format) }}
		tc, err := f.Toolchain(ctx, block(merge))
		if err != nil {
			t.Fatalf("%s: %v", way, err)
		}
		id := installID(sum, "tc", merge)
		if tc.Dir != filepath.Join(dir, "toolchains", id) || tc.Root != tc.Dir || len(tc.Dirs) != 1 || tc.Dirs[0] != filepath.Join(tc.Dir, "bin") ||
			tc.CacheDir() != filepath.Join(dir, "caches", id) || tc.Key != InstallKey(sum, "tc", []string{"bin"}, []string{"CARGO_HOME"}, merge) {
			t.Errorf("%s: toolchain = %+v", way, tc)
		}
		for _, p := range []string{"bin/rustc", "bin/cargo", "lib/libstd.rlib"} {
			if _, err := os.Stat(filepath.Join(tc.Dir, p)); err != nil {
				t.Errorf("%s: %v", way, err)
			}
		}
		// It ran in the archive, under strip.
		from, _ := os.ReadFile(filepath.Join(tc.Dir, "from"))
		if !strings.HasSuffix(strings.TrimSpace(string(from)), filepath.Join("toolchains", sum, "tc")) {
			t.Errorf("%s: install ran in %s", way, from)
		}
		if err := os.WriteFile(filepath.Join(tc.Dir, "bin", "new"), nil, 0o644); err == nil {
			t.Errorf("%s: wrote into an installed toolchain", way)
		}
		// What it made outlives the archive, and isn't made again.
		RemoveAll(filepath.Join(dir, "toolchains", sum))
		logs = nil
		if again, err := f.Toolchain(ctx, block(merge)); err != nil || again.Dir != tc.Dir || len(logs) != 0 {
			t.Errorf("%s: again = %+v, %v, logged %v", way, again, err, logs)
		}
		if looked, err := f.Unpacked(ctx, "rust", tc.Key, nil); err != nil || looked.Dir != tc.Dir {
			t.Errorf("%s: Unpacked = %+v, %v", way, looked, err)
		}

		// A worker makes the same of the archive and the key.
		w := &Fetcher{Dir: cache(t), NoSandbox: direct}
		if _, err := w.Unpacked(ctx, "rust", tc.Key, nil); err == nil {
			t.Errorf("%s: a toolchain nobody unpacked was there", way)
		}
		got, err := w.Unpacked(ctx, "rust", tc.Key, func() (*os.File, error) { return os.Open(a.Name()) })
		if err != nil {
			t.Fatalf("%s: %v", way, err)
		}
		if got.Key != tc.Key || filepath.Base(got.Dir) != id || len(got.Dirs) != 1 {
			t.Errorf("%s: the worker's = %+v", way, got)
		}
		if _, err := os.Stat(filepath.Join(got.Dir, "bin", "cargo")); err != nil {
			t.Errorf("%s: %v", way, err)
		}

		for install, want := range map[string]string{
			"echo broken >&2; exit 3": "its install failed: exit status 3\nbroken",
			"true":                    "left nothing in $OUT_DIR",
		} {
			if _, err := f.Toolchain(ctx, block(install)); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: install %q: %v, want %q", way, install, err, want)
			}
		}
	}
}

func TestSystem(t *testing.T) {
	ctx := context.Background()
	host := t.TempDir()
	bin := filepath.Join(host, "sdk", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	tool := func(version string) {
		t.Helper()
		script := "#!/bin/sh\necho \"tool $TOOL_FLAVOR " + version + "\"\necho noise >&2\n"
		if err := os.WriteFile(filepath.Join(bin, "tool"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tool("1.0")
	secret := filepath.Join(host, "plist")
	if err := os.WriteFile(secret, []byte("selected\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	block := func() *build.Toolchain {
		return &build.Toolchain{
			Name: "sdk", Platform: build.Platform(), System: true, Probe: "tool --version",
			Path: []string{bin}, Env: map[string]string{"TOOL_FLAVOR": "pro"}, Caches: []string{"SDK_CACHE"},
		}
	}
	for way, direct := range sandboxes(t) {
		dir := cache(t)
		f := &Fetcher{Dir: dir, NoSandbox: direct}
		tc, err := f.Toolchain(ctx, block())
		if err != nil {
			t.Fatalf("%s: %v", way, err)
		}
		if tc.Probed != "tool pro 1.0" || tc.Dir != "" || !reflect.DeepEqual(tc.Dirs, []string{bin}) || !reflect.DeepEqual(tc.Readable, []string{bin}) {
			t.Errorf("%s: toolchain = %+v", way, tc)
		}
		k, err := ParseKey(tc.Key)
		if err != nil || k.System == nil || k.System.Version != "tool pro 1.0" || k.System.Env["TOOL_FLAVOR"] != "pro" {
			t.Errorf("%s: key %q: %+v, %v", way, tc.Key, k, err)
		}
		if fi, err := os.Stat(filepath.Join(tc.CacheDir(), "SDK_CACHE")); err != nil || !fi.IsDir() {
			t.Errorf("%s: its cache: %v", way, err)
		}

		// An upgrade is another key, to the next build.
		tool("2.0")
		if same, err := f.Toolchain(ctx, block()); err != nil || same.Key != tc.Key {
			t.Errorf("%s: probed twice in one build: %v", way, err)
		}
		next := &Fetcher{Dir: dir, NoSandbox: direct}
		up, err := next.Toolchain(ctx, block())
		if err != nil || up.Probed != "tool pro 2.0" || up.Key == tc.Key || up.CacheDir() == tc.CacheDir() {
			t.Errorf("%s: after an upgrade = %+v, %v", way, up, err)
		}

		// The block's version, and a key's, is what the probe has to
		// print.
		pinned := block()
		pinned.Version = "tool pro 2.0"
		if got, err := next.Toolchain(ctx, pinned); err != nil || got.Key != up.Key {
			t.Errorf("%s: with its version: %v", way, err)
		}
		pinned.Version = "tool pro 1.0"
		if _, err := next.Toolchain(ctx, pinned); err == nil || !strings.Contains(err.Error(), `this machine has "tool pro 2.0", not version "tool pro 1.0"`) {
			t.Errorf("%s: with another version: %v", way, err)
		}
		if got, err := next.Unpacked(ctx, "sdk", up.Key, nil); err != nil || got.Key != up.Key || !reflect.DeepEqual(got.Dirs, []string{bin}) {
			t.Errorf("%s: Unpacked = %+v, %v", way, got, err)
		}
		if _, err := next.Unpacked(ctx, "sdk", tc.Key, nil); err == nil || !strings.Contains(err.Error(), "this machine has") {
			t.Errorf("%s: Unpacked with the old key: %v", way, err)
		}

		for probe, want := range map[string]string{
			"tool --version >/dev/null": "printed nothing",
			"echo gone >&2; exit 4":     "failed: exit status 4\ngone",
			"missing-tool --version":    "failed: exit status 127",
			"yes | head -c 5000":        "printed more than 4096 bytes",
		} {
			b := block()
			b.Probe = probe
			if _, err := next.Toolchain(ctx, b); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: probe %q: %v, want %q", way, probe, err, want)
			}
		}

		// A probe is held to what the toolchain names, as its actions
		// are.
		b := block()
		b.Probe = "cat " + secret
		_, err = next.Toolchain(ctx, b)
		if direct != (err == nil) {
			t.Errorf("%s: a probe reading outside path and read: %v", way, err)
		}
		b.Read = []string{secret}
		if got, err := next.Toolchain(ctx, b); err != nil || got.Probed != "selected" {
			t.Errorf("%s: a probe reading what read names: %+v, %v", way, got, err)
		}
		tool("1.0")
	}

	other := "linux_amd64"
	if build.Platform() == other {
		other = "darwin_arm64"
	}
	foreign := block()
	foreign.Platform = other
	if _, err := (&Fetcher{Dir: cache(t), NoSandbox: true}).Toolchain(ctx, foreign); err == nil || !strings.Contains(err.Error(), "this machine is") {
		t.Errorf("another platform's: %v", err)
	}
}
