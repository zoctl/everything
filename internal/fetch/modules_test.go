package fetch

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zoctl/everything/internal/build"
)

// A download from a proxy directory takes nothing from the host that
// would send go anywhere else.
func TestGoProxyEnv(t *testing.T) {
	host := []string{
		"HOME=/home/u", "PATH=/bin",
		"GOPROXY=https://proxy.example", "GOSUMDB=sum.example", "GONOSUMDB=*", "GONOSUMCHECK=1",
		"GOPRIVATE=corp.example", "GONOPROXY=corp.example", "GOINSECURE=*", "GOVCS=*:all", "GOAUTH=netrc",
		"GOENV=/home/u/env", "GOFLAGS=-mod=vendor", "GOMODCACHE=/elsewhere", "GOTOOLCHAIN=auto", "GOWORK=/w/go.work",
		"GOROOT=/opt/go", "GOPATH=/home/u/go",
	}
	got := goProxyEnv(host, "/cache/gomod", "/tmp/a proxy")
	want := []string{
		"HOME=/home/u", "PATH=/bin",
		"GOMODCACHE=/cache/gomod", "GOFLAGS=-modcacherw", "GOTOOLCHAIN=local", "GOWORK=off",
		"GOPROXY=file:///tmp/a%20proxy", "GOSUMDB=off", "GOENV=off",
	}
	if !slices.Equal(got, want) {
		t.Errorf("goProxyEnv:\n got %q\nwant %q", got, want)
	}
	// The network's keeps the host's proxy settings.
	net := goFetchEnv(host, "/cache/gomod")
	for _, kv := range []string{"GOPROXY=https://proxy.example", "GOPRIVATE=corp.example", "GOSUMDB=sum.example", "GOENV=/home/u/env"} {
		if !slices.Contains(net, kv) {
			t.Errorf("goFetchEnv lost %s: %q", kv, net)
		}
	}
	for _, kv := range net {
		if k, _, _ := strings.Cut(kv, "="); k == "GOROOT" || k == "GOPATH" || kv == "GOFLAGS=-mod=vendor" {
			t.Errorf("goFetchEnv kept %s", kv)
		}
	}
}

// fakeGo is a toolchain whose go writes its GOPROXY to the file out and
// fails when the proxy is the directory bad.
func fakeGo(t *testing.T, out, bad string) *Toolchain {
	t.Helper()
	root := t.TempDir()
	script := "#!/bin/sh\necho \"$GOPROXY\" >> '" + out + "'\ncase \"$GOPROXY\" in *'" + bad + "') echo nothing there >&2; exit 1;; esac\n"
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &Toolchain{Toolchain: &build.Toolchain{Name: "go", SHA256: "0"}, Root: root}
}

// Modules come from a proxy directory when there's one, from the
// network when there's none or it doesn't do, and once per go.mod.
func TestGoModulesFrom(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	t.Setenv("GOPROXY", "https://proxy.example")
	out := filepath.Join(t.TempDir(), "calls")
	good, bad := filepath.Join(t.TempDir(), "good"), filepath.Join(t.TempDir(), "bad")
	tc := fakeGo(t, out, bad)
	calls := func() string {
		b, _ := os.ReadFile(out)
		os.Remove(out)
		return strings.Join(strings.Fields(string(b)), " ")
	}
	module := func(sum string) string {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/m\n"), 0o644)
		if sum != "" {
			os.WriteFile(filepath.Join(dir, "go.sum"), []byte(sum), 0o644)
		}
		return dir
	}
	var logged []string
	f := &Fetcher{Dir: t.TempDir(), Log: func(format string, args ...any) { logged = append(logged, format) }}
	cache := filepath.Join(f.Dir, "gomod")
	asked, finished := 0, 0
	from := func(dir string, err error) GoProxy {
		return func(ctx context.Context, mod, sum []byte) (string, func(), error) {
			asked++
			if string(mod) != "module example.com/m\n" || len(sum) == 0 {
				t.Errorf("the proxy was asked for %q and %q", mod, sum)
			}
			return dir, func() { finished++ }, err
		}
	}
	ctx := context.Background()

	// Without a go.sum there's nothing to download, and nobody's asked.
	if err := f.GoModulesFrom(ctx, tc, cache, module(""), from(good, nil)); err != nil || asked != 0 || calls() != "" {
		t.Errorf("without a go.sum: %v, asked %d", err, asked)
	}
	// A proxy directory is where go downloads from, once.
	dir := module("a v1 h1:x\n")
	for i := 0; i < 2; i++ {
		if err := f.GoModulesFrom(ctx, tc, cache, dir, from(good, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if got := calls(); got != "file://"+good || asked != 1 || finished != 1 {
		t.Errorf("from a proxy: go ran with %q, asked %d, finished %d", got, asked, finished)
	}
	// Another Fetcher over the same cache sees it's done.
	again := &Fetcher{Dir: f.Dir}
	if err := again.GoModulesFrom(ctx, tc, cache, dir, from(good, nil)); err != nil || asked != 1 || calls() != "" {
		t.Errorf("a second fetcher: %v, asked %d", err, asked)
	}
	// One that doesn't have them all: the network, and the directory
	// is still given back.
	logged = nil
	if err := f.GoModulesFrom(ctx, tc, cache, module("b v1 h1:x\n"), from(bad, nil)); err != nil {
		t.Fatal(err)
	}
	if got := calls(); got != "file://"+bad+" https://proxy.example" || finished != 2 {
		t.Errorf("from a proxy without them: go ran with %q, finished %d", got, finished)
	}
	want := []string{"go modules for %s from the cache", "go modules for %s: the cache doesn't have them all: %v", "fetch go modules for %s"}
	if !slices.Equal(logged, want) {
		t.Errorf("logged %q, want %q", logged, want)
	}
	// No directory, an error, or no proxy at all: the network.
	for i, p := range []GoProxy{from("", nil), from("", os.ErrPermission), nil} {
		if err := f.GoModulesFrom(ctx, tc, cache, module(strings.Repeat("c", i+1)+" v1 h1:x\n"), p); err != nil {
			t.Fatal(err)
		}
		if got := calls(); got != "https://proxy.example" {
			t.Errorf("proxy %d: go ran with %q", i, got)
		}
	}
	// And when the network fails too, that's the error, with nothing
	// marked done.
	t.Setenv("GOPROXY", "file://"+bad)
	dir = module("d v1 h1:x\n")
	for i := 0; i < 2; i++ {
		err := f.GoModulesFrom(ctx, tc, cache, dir, nil)
		if err == nil || !strings.Contains(err.Error(), "nothing there") {
			t.Errorf("a failing download: %v", err)
		}
	}
	if got := calls(); got != "file://"+bad+" file://"+bad {
		t.Errorf("a failing download ran go with %q", got)
	}
}

// What a proxy serves is what's left of a download directory.
func TestGoModuleFiles(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	root := t.TempDir()
	// A go that leaves what a download does in $GOMODCACHE.
	script := `#!/bin/sh
d="$GOMODCACHE/cache/download"
mkdir -p "$d/example.com/dep/@v" "$d/sumdb/sum.example/lookup" "$GOMODCACHE/example.com/dep@v1.0.0"
for f in v1.0.0.info v1.0.0.mod v1.0.0.zip v1.0.0.ziphash v1.0.0.lock list; do echo "$GOPROXY" > "$d/example.com/dep/@v/$f"; done
echo x > "$d/sumdb/sum.example/lookup/example.com@v1.0.0"
echo x > "$GOMODCACHE/example.com/dep@v1.0.0/dep.go"
`
	os.MkdirAll(filepath.Join(root, "bin"), 0o755)
	if err := os.WriteFile(filepath.Join(root, "bin", "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f := &Fetcher{Dir: t.TempDir()}
	cache, stage := filepath.Join(f.Dir, "gomod"), filepath.Join(f.Dir, "stage")
	files, err := f.GoModuleFiles(context.Background(), &Toolchain{Toolchain: &build.Toolchain{Name: "go"}, Root: root}, cache, t.TempDir(), stage)
	if err != nil {
		t.Fatal(err)
	}
	if files != filepath.Join(stage, "cache", "download") {
		t.Errorf("files = %s", files)
	}
	var got []string
	filepath.WalkDir(files, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(files, p)
			got = append(got, filepath.ToSlash(rel))
		}
		return err
	})
	want := []string{"example.com/dep/@v/v1.0.0.info", "example.com/dep/@v/v1.0.0.mod", "example.com/dep/@v/v1.0.0.zip"}
	if !slices.Equal(got, want) {
		t.Errorf("files = %q, want %q", got, want)
	}
	// It read from the module cache's download directory.
	b, _ := os.ReadFile(filepath.Join(files, "example.com/dep/@v/v1.0.0.zip"))
	if got := strings.TrimSpace(string(b)); got != "file://"+filepath.ToSlash(filepath.Join(cache, "cache", "download")) {
		t.Errorf("GOPROXY = %q", got)
	}
}
