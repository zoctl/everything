package server_test

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/fetch"
	"github.com/zoctl/everything/internal/gc"
	"github.com/zoctl/everything/internal/reapi"
	"github.com/zoctl/everything/internal/run"
	"github.com/zoctl/everything/internal/server"
)

// h1 is go.sum's hash of files, by name.
func h1(files map[string]string) string {
	var names []string
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, name := range names {
		fmt.Fprintf(h, "%x  %s\n", sha256.Sum256([]byte(files[name])), name)
	}
	return "h1:" + base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// goProxy writes a module proxy with one module, example.com/dep
// v1.0.0, and returns its directory and the go.sum lines for it.
func goProxy(t *testing.T) (dir, sum string) {
	t.Helper()
	dir = t.TempDir()
	mod := "module example.com/dep\n\ngo 1.21\n"
	files := map[string]string{
		"example.com/dep@v1.0.0/go.mod": mod,
		"example.com/dep@v1.0.0/dep.go": "package dep\n",
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, map[string]string{
		"example.com/dep/@v/v1.0.0.info": `{"Version":"v1.0.0","Time":"2020-01-01T00:00:00Z"}`,
		"example.com/dep/@v/v1.0.0.mod":  mod,
		"example.com/dep/@v/v1.0.0.zip":  buf.String(),
	})
	sum = "example.com/dep v1.0.0 " + h1(files) + "\n" +
		"example.com/dep v1.0.0/go.mod " + h1(map[string]string{"go.mod": mod}) + "\n"
	return dir, sum
}

// goWorkspace is a workspace whose one action reads a module from the
// module cache: its go toolchain runs the host's go, and its go.sum is
// sum.
func goWorkspace(t *testing.T, sum string) string {
	t.Helper()
	goroot, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Skipf("no go: %v", err)
	}
	dir := t.TempDir()
	t.Cleanup(func() { gc.RemoveAll(dir) })
	sha := tarball(t, filepath.Join(dir, "go.tar.gz"), map[string]string{
		"go/bin/go": "#!/bin/sh\nexec '" + filepath.Join(strings.TrimSpace(string(goroot)), "bin", "go") + "' \"$@\"\n",
	})
	writeFiles(t, dir, map[string]string{
		"ws/everything.hcl": fmt.Sprintf("toolchain \"go\" {\n  url    = \"file://%s\"\n  sha256 = { %s = \"%s\" }\n}\n",
			filepath.Join(dir, "go.tar.gz"), build.Platform(), sha),
		"ws/m/go.mod": "module example.com/m\n\ngo 1.21\n\nrequire example.com/dep v1.0.0\n",
		"ws/m/go.sum": sum,
		"ws/m/in.txt": "one\n",
		"ws/m/BUILD.hcl": `
genrule "dep" {
  srcs       = ["go.mod", "go.sum", "in.txt"]
  outs       = ["dep.txt"]
  toolchains = ["go"]
  cmd        = "cat \"$GOMODCACHE/example.com/dep@v1.0.0/dep.go\" in.txt > $OUT"
}
`,
	})
	return dir
}

// goKey is the key of the workspace's go toolchain, as its actions'
// platform has it.
func goKey(t *testing.T, dir string) string {
	t.Helper()
	w, diags := build.Load(filepath.Join(dir, "ws"))
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	tc := w.Toolchains["go"]
	return fetch.Key(tc.SHA256, tc.Strip, tc.Path, tc.Caches)
}

// A worker gets a go.mod's modules from what the build left in the
// CAS: with the proxy gone, a worker and a client that have nothing
// still build, and so does another instance from a client that has the
// modules. Without either, the worker asks the network and says so.
func TestRemoteGoModules(t *testing.T) {
	needSandbox(t)
	proxy, sum := goProxy(t)
	dir := goWorkspace(t, sum)
	t.Setenv("GOPROXY", "file://"+proxy)
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOENV", "off")
	t.Setenv("GOFLAGS", "")
	r := start(t, server.Options{}, "")
	const fromCache, fromNetwork = "go modules for %s from the cache", "fetch go modules for %s"
	ran := map[string]run.Status{"//m:dep": run.Ran}
	remote := map[string]bool{"//m:dep": true}
	out := filepath.Join(dir, "ws", ".everything", "out", "m", "dep.txt")

	stop := r.worker(1, true, nil)
	r.buildWith(dir, "cache1", true, true, "//m:dep").check(t, ran, remote)
	if got := read(t, out); got != "package dep\none\n" {
		t.Errorf("dep.txt = %q", got)
	}
	if !r.workers.has(fromCache) || r.workers.has(fromNetwork) {
		t.Errorf("the worker's log: %q", r.workers.lines)
	}
	// What the build left: the three files go asks a proxy for.
	key := run.ModulesKey(goKey(t, dir), []byte(read(t, filepath.Join(dir, "ws", "m", "go.mod"))), []byte(sum))
	res, err := r.client.ActionResult(ctx(t), key)
	if err != nil || res == nil || len(res.OutputDirectories) != 1 || res.OutputDirectories[0].Path != run.ModulesPath {
		t.Fatalf("the modules' result = %+v, %v", res, err)
	}
	tree := res.OutputDirectories[0].Tree
	if err := r.client.Download(ctx(t), r.local, []reapi.Digest{tree}); err != nil {
		t.Fatal(err)
	}
	files, err := run.TreeFiles(r.local, tree)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range files {
		names = append(names, f.Path)
	}
	sort.Strings(names)
	want := "example.com/dep/@v/v1.0.0.info example.com/dep/@v/v1.0.0.mod example.com/dep/@v/v1.0.0.zip"
	if got := strings.Join(names, " "); got != want {
		t.Errorf("the modules' files = %s, want %s", got, want)
	}

	// Modules that aren't what go.sum says are no use to go, whoever
	// left them: the worker asks the network, and builds from that.
	stop()
	whole := r.client
	r.client = whole.Instance("spoiled")
	// The same three files, the .zip with other bytes in it.
	at := &reapi.Directory{}
	var blobs []reapi.Digest
	for _, f := range files {
		body, err := r.server.Read(f.Digest)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(f.Path, ".zip") {
			body = bytes.Replace(body, []byte("package dep"), []byte("package bad"), 1)
		}
		d := put(t, r.local, body)
		blobs = append(blobs, d)
		at.Files = append(at.Files, reapi.FileNode{Name: filepath.Base(f.Path), Digest: d})
	}
	dep := &reapi.Directory{Directories: []reapi.DirectoryNode{{Name: "@v", Digest: reapi.DigestOf(at.Marshal())}}}
	site := &reapi.Directory{Directories: []reapi.DirectoryNode{{Name: "dep", Digest: reapi.DigestOf(dep.Marshal())}}}
	spoiled := &reapi.Tree{
		Root:     &reapi.Directory{Directories: []reapi.DirectoryNode{{Name: "example.com", Digest: reapi.DigestOf(site.Marshal())}}},
		Children: []*reapi.Directory{site, dep, at},
	}
	blobs = append(blobs, put(t, r.local, spoiled.Marshal()))
	if err := r.client.Upload(ctx(t), r.local, blobs); err != nil {
		t.Fatal(err)
	}
	left := &reapi.ActionResult{OutputDirectories: []reapi.OutputDirectory{{Path: run.ModulesPath, Tree: blobs[len(blobs)-1]}}}
	if err := r.client.PutActionResult(ctx(t), key, left); err != nil {
		t.Fatal(err)
	}
	r.workers = &logger{}
	stop = r.worker(1, true, nil)
	writeFiles(t, dir, map[string]string{"ws/m/in.txt": "spoiled\n"})
	r.buildWith(dir, "cache1", true, true, "//m:dep").check(t, ran, remote)
	if got := read(t, out); got != "package dep\nspoiled\n" {
		t.Errorf("dep.txt = %q", got)
	}
	const refused = "go modules for %s: the cache doesn't have them all: %v"
	if !r.workers.has(fromCache) || !r.workers.has(refused) || !r.workers.has(fromNetwork) {
		t.Errorf("the worker's log with spoiled modules: %q", r.workers.lines)
	}
	r.client = whole

	// The network goes away. A new worker and a client that has
	// nothing need neither it nor a go of the client's own.
	stop()
	if err := os.RemoveAll(proxy); err != nil {
		t.Fatal(err)
	}
	r.workers = &logger{}
	stop = r.worker(1, true, nil)
	writeFiles(t, dir, map[string]string{"ws/m/in.txt": "two\n"})
	r.buildWith(dir, "cache2", true, true, "//m:dep").check(t, ran, remote)
	if got := read(t, out); got != "package dep\ntwo\n" {
		t.Errorf("dep.txt = %q", got)
	}
	if !r.workers.has(fromCache) || r.workers.has(fromNetwork) {
		t.Errorf("the second worker's log: %q", r.workers.lines)
	}
	for _, sub := range []string{"gomod", "toolchains"} {
		if entries, _ := os.ReadDir(filepath.Join(dir, "cache2", sub)); len(entries) != 0 {
			t.Errorf("the client has %d entries in its %s", len(entries), sub)
		}
	}

	// Another instance has its own action cache and so none of this:
	// the client that has the modules leaves them there too.
	stop()
	r.client = whole.Instance("other")
	if res, err := r.client.ActionResult(ctx(t), key); res != nil || err != nil {
		t.Fatalf("the other instance's result = %+v, %v", res, err)
	}
	r.workers = &logger{}
	stop = r.worker(1, true, nil)
	writeFiles(t, dir, map[string]string{"ws/m/in.txt": "three\n"})
	r.buildWith(dir, "cache1", true, true, "//m:dep").check(t, ran, remote)
	if !r.workers.has(fromCache) || r.workers.has(fromNetwork) {
		t.Errorf("the third worker's log: %q", r.workers.lines)
	}

	// A client with neither the modules nor a network leaves nothing,
	// and warns; the worker then asks the network, which isn't there.
	stop()
	r.client = whole.Instance("bare")
	var warned []string
	r.warn = func(format string, args ...any) { warned = append(warned, fmt.Sprintf(format, args...)) }
	r.workers = &logger{}
	r.worker(1, true, nil)
	b := r.buildWith(dir, "cache3", true, true, "//m:dep")
	if ev := b.events["//m:dep"]; b.err != nil || ev.Status != run.Failed || !strings.Contains(fmt.Sprint(ev.Err), "go mod download") {
		t.Errorf("without the modules anywhere: %v, %+v", b.err, ev)
	}
	if len(warned) != 1 || !strings.Contains(warned[0], "the workers get them from the network instead") {
		t.Errorf("warnings = %q", warned)
	}
	if r.workers.has(fromCache) || !r.workers.has(fromNetwork) {
		t.Errorf("the last worker's log: %q", r.workers.lines)
	}
}
