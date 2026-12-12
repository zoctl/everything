package fetch

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strings"

	"github.com/zoctl/everything/internal/build"
)

// GoReleases is go.dev's index of Go releases and their archives' sums.
const GoReleases = "https://go.dev/dl/?mode=json&include=all"

// LockPlatforms are the platforms a picked go version's sums are locked
// for, besides this one: the ones everything runs on.
var LockPlatforms = []string{"darwin_amd64", "darwin_arm64", "linux_amd64", "linux_arm64"}

type goRelease struct {
	Version string `json:"version"`
	Stable  bool   `json:"stable"`
	Files   []struct {
		OS     string `json:"os"`
		Arch   string `json:"arch"`
		SHA256 string `json:"sha256"`
		Kind   string `json:"kind"`
	} `json:"files"`
}

// Pick gives the named toolchains what they need from go.dev and the
// lock doesn't have: a go toolchain's version, the newest stable release
// its version allows, and, when its archive is go.dev's, the sums from
// go.dev's index for LockPlatforms. Other toolchains get their sums when
// they're fetched.
func (f *Fetcher) Pick(ctx context.Context, w *build.Workspace, names []string) error {
	for _, n := range names {
		tc := w.Toolchains[n]
		if tc == nil || tc.Pinned || !tc.Picks() && !tc.DefaultURL() {
			continue
		}
		if tc.Version != "" && (tc.SHA256 != "" || !tc.DefaultURL()) {
			continue
		}
		rels, err := f.goReleases(ctx)
		if err != nil {
			return fmt.Errorf("toolchain %q: %w", n, err)
		}
		version := tc.Version
		if version == "" {
			for _, r := range rels {
				v := strings.TrimPrefix(r.Version, "go")
				if r.Stable && tc.Allows(v) && (version == "" || build.CompareVersions(v, version) > 0) {
					version = v
				}
			}
			if version == "" {
				return fmt.Errorf("toolchain %q: go.dev has no stable go %s", n, tc.Want)
			}
		}
		var sums map[string]string
		if tc.DefaultURL() {
			rel := findRelease(rels, version)
			if rel == nil {
				return fmt.Errorf("toolchain %q: go.dev has no go %s", n, version)
			}
			sums = releaseSums(rel, tc.Platform)
			if sums[tc.Platform] == "" {
				return fmt.Errorf("toolchain %q: go %s has no archive for %s", n, version, tc.Platform)
			}
		}
		if version != tc.Version {
			f.log("pick go %s for toolchain %q", version, n)
		}
		if err := tc.Lock(version, sums); err != nil {
			return err
		}
	}
	return nil
}

func findRelease(rels []goRelease, version string) *goRelease {
	for i := range rels {
		if rels[i].Version == "go"+version {
			return &rels[i]
		}
	}
	return nil
}

// releaseSums returns the sums of rel's archives for LockPlatforms and
// platform.
func releaseSums(rel *goRelease, platform string) map[string]string {
	want := map[string]bool{platform: true}
	for _, p := range LockPlatforms {
		want[p] = true
	}
	sums := map[string]string{}
	for _, file := range rel.Files {
		p := file.OS + "_" + file.Arch
		if file.Kind == "archive" && want[p] && file.SHA256 != "" {
			sums[p] = file.SHA256
		}
	}
	return sums
}

// goReleases reads the index of Go releases, once.
func (f *Fetcher) goReleases(ctx context.Context) ([]goRelease, error) {
	f.mu.Lock()
	rels := f.releases
	f.mu.Unlock()
	if rels != nil {
		return rels, nil
	}
	url := f.GoReleases
	if url == "" {
		url = GoReleases
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := f.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(&rels); err != nil {
		return nil, fmt.Errorf("%s: %w", url, err)
	}
	f.mu.Lock()
	f.releases = rels
	f.mu.Unlock()
	return rels, nil
}

// LatestGo returns the newest stable Go release.
func (f *Fetcher) LatestGo(ctx context.Context) (string, error) {
	rels, err := f.goReleases(ctx)
	if err != nil {
		return "", err
	}
	latest := ""
	for _, r := range rels {
		v := strings.TrimPrefix(r.Version, "go")
		if r.Stable && (latest == "" || build.CompareVersions(v, latest) > 0) {
			latest = v
		}
	}
	if latest == "" {
		return "", fmt.Errorf("no stable go release in the index")
	}
	return latest, nil
}

// Lock picks and fetches what each of the workspace's toolchains without
// a sha256 of its own needs for this platform, and writes the lock. With
// upgrade it forgets what the lock had first, so go versions move to the
// newest their blocks allow and other archives are summed again.
func (f *Fetcher) Lock(ctx context.Context, w *build.Workspace, upgrade bool) error {
	var names []string
	for n := range w.Toolchains {
		names = append(names, n)
	}
	sort.Strings(names)
	if upgrade {
		for _, n := range names {
			w.Toolchains[n].Unlock()
		}
	}
	if err := f.Pick(ctx, w, names); err != nil {
		return err
	}
	for _, n := range names {
		tc := w.Toolchains[n]
		if tc.Pinned || tc.SHA256 != "" {
			continue
		}
		if _, err := f.Toolchain(ctx, tc); err != nil {
			return err
		}
	}
	return f.writeLock(w)
}

func (f *Fetcher) writeLock(w *build.Workspace) error {
	changed, err := w.WriteLock()
	if err != nil {
		return err
	}
	if changed {
		f.log("wrote %s", filepath.Join(w.Root, build.LockFile))
	}
	return nil
}
