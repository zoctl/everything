package run

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"

	"github.com/zoctl/everything/internal/fetch"
	"github.com/zoctl/everything/internal/reapi"
)

// ModulesPath is the one output directory of the result ModulesKey
// names: a module cache's download directory, cut down to what a module
// proxy serves.
const ModulesPath = "cache/download"

// ModulesKey is where an instance's action cache has the modules of a
// go.mod and its go.sum, for the workers: a result that no action made,
// whose output directory ModulesPath holds each module's .info, .mod
// and .zip as a proxy lays them out. A build leaves it before its first
// action with that go.mod runs remotely, and a worker downloads the
// modules from it instead of the network. toolchain is the go
// toolchain's key in the action's platform, which both have without
// unpacking anything: another Go may ask a proxy for other files.
func ModulesKey(toolchain string, mod, sum []byte) reapi.Digest {
	var b bytes.Buffer
	fmt.Fprintf(&b, "everything go modules 1\x00%s\x00%d\x00", toolchain, len(mod))
	b.Write(mod)
	b.Write(sum)
	return reapi.DigestOf(b.Bytes())
}

// sent is one go.mod's modules, left on the server once a build for
// each go toolchain, or staged for it once.
type sent struct {
	once  sync.Once
	blobs []reapi.Digest // staged: the Tree last, after its files
	err   error
}

// once returns the entry of m under key, made when it isn't there.
func (r *runner) once(m map[string]*sent, key string) *sent {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := m[key]
	if s == nil {
		s = &sent{}
		m[key] = s
	}
	return s
}

// goModules leaves on the server the modules of the go.mods among n's
// sources, for the worker that runs n. Failing isn't n's failure: a
// worker without them asks the network.
func (r *runner) goModules(ctx context.Context, n *node) {
	if !slices.Contains(n.t.Toolchains, "go") {
		return
	}
	tc := r.tools.Get("go", n.platform)
	if tc == nil {
		return
	}
	sources := map[string]bool{}
	for _, in := range n.in {
		sources[in.path] = in.from == nil && !in.dir
	}
	for _, in := range n.in {
		// What a worker looks for in the input root: a go.mod with its
		// go.sum beside it.
		if path.Base(in.path) != "go.mod" || !sources[in.path] || !sources[path.Join(path.Dir(in.path), "go.sum")] {
			continue
		}
		dir := filepath.Dir(in.src)
		s := r.once(r.mods, dir+"\x00"+tc.Key)
		s.once.Do(func() {
			s.err = r.sendModules(ctx, dir, tc.Key)
			if s.err != nil && ctx.Err() == nil && r.warn != nil {
				r.warn("go modules of %s: %v; the workers get them from the network instead", filepath.Join(dir, "go.mod"), s.err)
			}
		})
	}
}

// sendModules leaves the modules of the go.mod in dir on the server,
// for the workers whose go toolchain has the key toolchain, unless it
// has them.
func (r *runner) sendModules(ctx context.Context, dir, toolchain string) error {
	mod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return err
	}
	sum, err := os.ReadFile(filepath.Join(dir, "go.sum"))
	if errors.Is(err, fs.ErrNotExist) || len(bytes.TrimSpace(sum)) == 0 {
		return nil // nothing to download
	}
	if err != nil {
		return err
	}
	key := ModulesKey(toolchain, mod, sum)
	// A result the server returns has every blob it names.
	if res, err := r.remote.ActionResult(ctx, key); err != nil || res != nil {
		return err
	}
	s := r.once(r.staged, dir)
	s.once.Do(func() { s.blobs, s.err = r.stageModules(ctx, dir) })
	if s.err != nil {
		return s.err
	}
	if err := r.remote.Upload(ctx, r.store, s.blobs); err != nil {
		return fmt.Errorf("uploading them: %w", err)
	}
	tree := s.blobs[len(s.blobs)-1]
	res := &reapi.ActionResult{OutputDirectories: []reapi.OutputDirectory{{Path: ModulesPath, Tree: tree}}}
	return r.remote.PutActionResult(ctx, key, res)
}

// stageModules stores the files a proxy needs for the go.mod in dir,
// and a Tree of them, which is the last of the blobs it returns. The
// modules are downloaded here as a local build would, then once more
// from that module cache into an empty one, which leaves exactly the
// files go asks a proxy for. The go is this machine's, whatever the
// actions' platform: the same release.
func (r *runner) stageModules(ctx context.Context, dir string) ([]reapi.Digest, error) {
	r.fetching.Lock()
	tc, err := r.goHere()
	r.fetching.Unlock()
	if err != nil {
		return nil, err
	}
	cache := filepath.Join(r.fetcher.Dir, "gomod")
	if err := r.fetcher.GoModules(ctx, tc, cache, dir); err != nil {
		return nil, err
	}
	tmp := filepath.Join(r.store.Dir(), "tmp")
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return nil, err
	}
	stage, err := os.MkdirTemp(tmp, "gomod")
	if err != nil {
		return nil, err
	}
	defer fetch.RemoveAll(stage)
	files, err := r.fetcher.GoModuleFiles(ctx, tc, cache, dir, stage)
	if err != nil {
		return nil, err
	}
	tree, err := r.local.storeTree(files, ModulesPath)
	if err != nil {
		return nil, err
	}
	made, err := TreeFiles(r.store, tree)
	if err != nil {
		return nil, err
	}
	var blobs []reapi.Digest
	for _, f := range made {
		blobs = append(blobs, f.Digest)
	}
	return append(blobs, tree), nil
}
