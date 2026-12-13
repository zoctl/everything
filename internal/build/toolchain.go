package build

import (
	"encoding/hex"
	"fmt"
	"path"
	"runtime"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
)

// A Toolchain is a toolchain block in the workspace's everything.hcl: an
// archive fetched once, checked against its sha256 and unpacked into the
// cache, whose directories go on the PATH of the actions that name it.
// Actions see no other tools besides the system's /usr/bin and /bin.
//
// A block without sha256 takes its sums, and go's its version when the
// block gives a constraint or none, from everything.hcl.lock; fetching
// fills in what the lock doesn't have yet.
//
// One with install is what that command makes of the archive, once.
// A system one is nothing fetched: tools the machine has, at the host
// paths it names, with what its probe prints in the key.
type Toolchain struct {
	Name     string
	Version  string            // "" until picked, for a go one with a constraint
	URL      string            // this platform's, with os, arch and version filled in
	SHA256   string            // this platform's, "" when there's none yet
	Platform string            // os_arch, the key sha256 is looked up by
	Strip    string            // the directory the archive's files are in, if any
	Path     []string          // directories to put on PATH, after strip
	Env      map[string]string // for the actions using it; part of their key
	Caches   []string          // variables naming a directory kept between actions, outside the key
	// Install is a command run once in the unpacked archive, after
	// strip, that puts the toolchain in $OUT_DIR. Path is then under
	// that.
	Install string
	// System is true for the machine's own tools. Path and Read are
	// then absolute host paths, Read what its actions may read besides
	// Path, Probe the command whose output says which one is
	// installed, and Version what that has to be, "" for whatever it
	// is here. UserTemp lets its actions write the per-user temporary
	// and cache directories the OS gives every process, which Apple's
	// tools use whatever TMPDIR says.
	System   bool
	Read     []string
	Probe    string
	UserTemp bool
	Range    hcl.Range

	// Want is the version as written: exact, or for go a constraint
	// like "~> 1.26" or "" for the newest.
	Want string
	// SHA256s are every platform's sums known: the block's, else the
	// lock's.
	SHA256s map[string]string
	// Pinned is true when the block gives sha256 itself, which the lock
	// then leaves alone.
	Pinned bool

	picks bool // Version is picked for Want
	block *hclsyntax.Block
}

// Platform returns the os_arch key sha256 maps are looked up by.
func Platform() string { return runtime.GOOS + "_" + runtime.GOARCH }

// GoEnv is what a go toolchain gives its actions unless its env says
// otherwise: no network, no toolchain switching, no files from outside
// the input root, no cgo (the C compiler would be the host's).
var GoEnv = map[string]string{
	"CGO_ENABLED": "0",
	"GOENV":       "off",
	"GOFLAGS":     "-mod=readonly -buildvcs=false",
	"GOPROXY":     "off",
	"GOTELEMETRY": "off",
	"GOTOOLCHAIN": "local",
	"GOWORK":      "off",
}

var toolchainAttrs = map[string]bool{"version": true, "url": true, "sha256": true, "strip": true, "path": true, "env": true, "caches": true, "install": true, "system": true, "read": true, "probe": true, "user_temp": true}

// systemOnly and fetchedOnly are the attributes only one of the two
// kinds of toolchain takes.
var (
	systemOnly  = []string{"read", "probe", "user_temp"}
	fetchedOnly = []string{"url", "sha256", "strip", "install"}
)

// readToolchain reads a toolchain block. One named go gets defaults:
// the archive from go.dev for its version, GoEnv and GOCACHE kept.
func readToolchain(b *hclsyntax.Block) (*Toolchain, hcl.Diagnostics) {
	var diags hcl.Diagnostics
	if len(b.Labels) != 1 {
		return nil, append(diags, errorAt(b.DefRange(), "Invalid toolchain block", "A toolchain block has one label, its name: toolchain \"go\" { ... }."))
	}
	name := b.Labels[0]
	if !hclsyntax.ValidIdentifier(name) {
		return nil, append(diags, errorAt(b.LabelRanges[0], "Invalid toolchain name", "%q isn't an identifier.", name))
	}
	tc := &Toolchain{Name: name, Platform: Platform(), Range: b.DefRange(), block: b}
	for _, nb := range b.Body.Blocks {
		diags = append(diags, unsupportedBlock(nb, "A toolchain block"))
	}
	for _, a := range sortedAttrs(b.Body) {
		if !toolchainAttrs[a.Name] {
			diags = append(diags, unsupportedAttr(a, "A toolchain block"))
		}
	}
	if a := b.Body.Attributes["system"]; a != nil {
		var ds hcl.Diagnostics
		tc.System, ds = evalBool(a, tc.ctx())
		diags = append(diags, ds...)
	}
	diags = append(diags, tc.checkKind()...)
	if a := b.Body.Attributes["version"]; a != nil {
		var ds hcl.Diagnostics
		tc.Want, ds = evalString(a, tc.ctx())
		diags = append(diags, ds...)
		// A system one's version is what its probe prints, any text.
		if !ds.HasErrors() && !tc.System && isConstraint(tc.Want) {
			if name != "go" {
				diags = append(diags, errorAt(a.Expr.Range(), "Invalid version", "toolchain %q needs an exact version: only go's can be a constraint, picked from go.dev.", name))
			} else if _, err := parseConstraints(tc.Want); err != nil {
				diags = append(diags, errorAt(a.Expr.Range(), "Invalid version", "version: %v.", err))
			}
		}
	}
	// A go block with a url of its own and no version has nothing to pick.
	tc.picks = name == "go" && !tc.System && (isConstraint(tc.Want) || tc.Want == "" && b.Body.Attributes["url"] == nil)
	if !tc.picks {
		tc.Version = tc.Want
	}
	if diags.HasErrors() {
		return tc, diags
	}
	diags = append(diags, tc.eval()...)
	if tc.URL == "" && !tc.picks && !tc.System && !diags.HasErrors() {
		detail := "toolchain %q needs a url, which can use ${version}, ${os} and ${arch}."
		if name == "go" {
			detail = "toolchain %q needs a version, or a url."
		}
		diags = append(diags, errorAt(b.DefRange(), "Missing url", detail, name))
	}
	return tc, diags
}

// checkKind refuses what a system toolchain can't have and what only
// one has.
func (tc *Toolchain) checkKind() hcl.Diagnostics {
	var diags hcl.Diagnostics
	attrs := tc.block.Body.Attributes
	if !tc.System {
		for _, n := range systemOnly {
			if a := attrs[n]; a != nil {
				diags = append(diags, errorAt(a.NameRange, "Unsupported argument", "%s is for a toolchain with system = true: the machine's own tools, which nothing fetches.", n))
			}
		}
		return diags
	}
	if tc.Name == "go" {
		diags = append(diags, errorAt(attrs["system"].Expr.Range(), "Invalid toolchain", "toolchain \"go\" can't be the system's: its modules and its cache go by the archive it's fetched from."))
	}
	for _, n := range fetchedOnly {
		if a := attrs[n]; a != nil {
			diags = append(diags, errorAt(a.NameRange, "Unsupported argument", "A system toolchain is what the machine has, so it takes no %s: path, read, env, caches, probe, version and user_temp.", n))
		}
	}
	if attrs["probe"] == nil {
		diags = append(diags, errorAt(tc.block.DefRange(), "Missing probe", "A system toolchain needs a probe: a command whose output says which one is installed, like \"cc --version\". It's in the key of the actions using it."))
	}
	return diags
}

// isConstraint says whether a version is a constraint rather than one
// version.
func isConstraint(v string) bool { return strings.ContainsAny(v, "<>=!~,") }

func (tc *Toolchain) ctx() *hcl.EvalContext {
	goos, goarch, _ := strings.Cut(tc.Platform, "_")
	return tc.ctxFor(goos, goarch)
}

// For returns tc as another platform, an os_arch, gets it: its url, sum
// and whatever else of the block uses os and arch.
func (tc *Toolchain) For(platform string) (*Toolchain, error) {
	if platform == tc.Platform {
		return tc, nil
	}
	if _, _, ok := strings.Cut(platform, "_"); !ok {
		return nil, fmt.Errorf("%q isn't an os_arch", platform)
	}
	c := *tc
	c.Platform = platform
	if diags := c.eval(); diags.HasErrors() {
		return nil, diags
	}
	return &c, nil
}

// OSFamily and ISA name an os and an architecture as the Remote
// Execution API's platform lexicon does.
func OSFamily(goos string) string {
	if goos == "darwin" {
		return "macos"
	}
	return goos
}

func ISA(goarch string) string {
	switch goarch {
	case "amd64":
		return "x86-64"
	case "386":
		return "x86-32"
	case "arm64":
		return "arm-a64"
	case "arm":
		return "arm-a32"
	}
	return goarch
}

// OSArch returns the os_arch a platform's OSFamily and ISA name, this
// machine's for what it leaves out.
func OSArch(platform map[string]string) string {
	goos, goarch := runtime.GOOS, runtime.GOARCH
	if v := platform["OSFamily"]; v != "" {
		goos = strings.ToLower(v)
		if goos == "macos" {
			goos = "darwin"
		}
	}
	switch v := platform["ISA"]; strings.ToLower(v) {
	case "":
	case "x86-64":
		goarch = "amd64"
	case "x86-32":
		goarch = "386"
	case "arm-a64":
		goarch = "arm64"
	case "arm-a32":
		goarch = "arm"
	default:
		goarch = strings.ToLower(v)
	}
	return goos + "_" + goarch
}

func (tc *Toolchain) ctxFor(goos, goarch string) *hcl.EvalContext {
	vars := map[string]cty.Value{
		"os":      cty.StringVal(goos),
		"arch":    cty.StringVal(goarch),
		"version": cty.StringVal(tc.Version),
	}
	return &hcl.EvalContext{Variables: vars, Functions: funcs()}
}

// URLFor returns the url of tc's archive for platform, an os_arch.
func (tc *Toolchain) URLFor(platform string) (string, error) {
	if platform == tc.Platform {
		return tc.URL, nil
	}
	goos, goarch, ok := strings.Cut(platform, "_")
	if !ok {
		return "", fmt.Errorf("%q isn't an os_arch", platform)
	}
	if a := tc.block.Body.Attributes["url"]; a != nil {
		url, diags := evalString(a, tc.ctxFor(goos, goarch))
		if diags.HasErrors() {
			return "", diags
		}
		return url, nil
	}
	if tc.Name == "go" && tc.Version != "" {
		return "https://go.dev/dl/go" + tc.Version + "." + goos + "-" + goarch + ".tar.gz", nil
	}
	return "", fmt.Errorf("toolchain %q has no url", tc.Name)
}

// eval evaluates the block's attributes but version, for tc.Version.
func (tc *Toolchain) eval() hcl.Diagnostics {
	var diags hcl.Diagnostics
	ctx := tc.ctx()
	tc.URL, tc.Strip, tc.Path, tc.Env, tc.Caches = "", "", nil, nil, nil
	tc.Install, tc.Read, tc.Probe, tc.UserTemp = "", nil, "", false
	set := map[string]bool{}
	for _, a := range sortedAttrs(tc.block.Body) {
		if a.Name == "version" || a.Name == "system" || !toolchainAttrs[a.Name] {
			continue
		}
		set[a.Name] = true
		var ds hcl.Diagnostics
		switch a.Name {
		case "url":
			tc.URL, ds = evalString(a, ctx)
		case "sha256":
			tc.SHA256s, ds = evalSHA256(a, ctx)
			tc.Pinned = true
		case "strip":
			tc.Strip, ds = evalString(a, ctx)
			if tc.Strip != "" {
				if err := cleanRel(tc.Strip); err != nil {
					ds = append(ds, errorAt(a.Expr.Range(), "Invalid strip", "strip: %v.", err))
				}
			}
		case "path":
			var ranges []hcl.Range
			tc.Path, ranges, ds = evalStrings(a, ctx)
			for i, p := range tc.Path {
				if tc.System {
					if !cleanAbs(p) {
						ds = append(ds, errorAt(ranges[i], "Invalid path", "path: a system toolchain's are the machine's directories, and %q isn't an absolute path without . or .. in it.", p))
					}
					continue
				}
				if p == "." {
					continue
				}
				if err := cleanRel(p); err != nil {
					ds = append(ds, errorAt(ranges[i], "Invalid path", "path: %v.", err))
				}
			}
		case "read":
			var ranges []hcl.Range
			tc.Read, ranges, ds = evalStrings(a, ctx)
			for i, p := range tc.Read {
				if !cleanAbs(p) {
					ds = append(ds, errorAt(ranges[i], "Invalid read", "read: %q isn't an absolute path without . or .. in it.", p))
				}
			}
		case "probe":
			tc.Probe, ds = evalString(a, ctx)
			if tc.Probe == "" && !ds.HasErrors() {
				ds = append(ds, errorAt(a.Expr.Range(), "Invalid probe", "probe can't be empty."))
			}
		case "user_temp":
			tc.UserTemp, ds = evalBool(a, ctx)
		case "install":
			tc.Install, ds = evalString(a, ctx)
		case "env":
			tc.Env, ds = evalEnv(a, ctx)
		case "caches":
			var ranges []hcl.Range
			tc.Caches, ranges, ds = evalStrings(a, ctx)
			for i, c := range tc.Caches {
				if !validEnvName(c) {
					ds = append(ds, errorAt(ranges[i], "Invalid cache", "caches: %q isn't a valid environment variable name.", c))
				}
			}
		}
		diags = append(diags, ds...)
	}
	if tc.Name == "go" {
		if !set["url"] && tc.Version != "" {
			goos, goarch, _ := strings.Cut(tc.Platform, "_")
			tc.URL = "https://go.dev/dl/go" + tc.Version + "." + goos + "-" + goarch + ".tar.gz"
		}
		if !set["strip"] {
			tc.Strip = "go"
		}
		if !set["caches"] {
			tc.Caches = []string{"GOCACHE"}
		}
		env := map[string]string{}
		for k, v := range GoEnv {
			env[k] = v
		}
		for k, v := range tc.Env {
			env[k] = v
		}
		tc.Env = env
	}
	if !set["path"] && !tc.System {
		tc.Path = []string{"bin"}
	}
	tc.SHA256 = tc.SHA256s[tc.Platform]
	return diags
}

// cleanAbs says whether p is an absolute slash path with nothing to
// clean: a host path a build file may name.
func cleanAbs(p string) bool {
	return path.IsAbs(p) && path.Clean(p) == p && !strings.ContainsRune(p, 0)
}

// Picks says whether tc's version is picked from go.dev for Want rather
// than given.
func (tc *Toolchain) Picks() bool { return tc.picks }

// DefaultURL says whether tc's archive is go.dev's, whose index has its
// sums.
func (tc *Toolchain) DefaultURL() bool {
	return tc.Name == "go" && tc.block.Body.Attributes["url"] == nil
}

// Allows says whether version can be tc's: the one written, or for one
// that picks, a stable version meeting Want.
func (tc *Toolchain) Allows(version string) bool {
	if !tc.picks {
		return version == tc.Want
	}
	have, ok := parseVersion(version)
	if !ok || strings.ContainsAny(strings.TrimPrefix(version, "v"), "abcdefghijklmnopqrstuvwxyz") {
		return false
	}
	if tc.Want == "" {
		return true
	}
	cs, err := parseConstraints(tc.Want)
	if err != nil {
		return false
	}
	for _, c := range cs {
		if !c.allows(have) {
			return false
		}
	}
	return true
}

// Lock sets tc's version and adds sums, the sha256 of the archive by
// os_arch, as fetching or the lock file found them. A new version drops
// the sums of the old one.
func (tc *Toolchain) Lock(version string, sums map[string]string) error {
	if tc.Pinned {
		return fmt.Errorf("toolchain %q gives its own sha256", tc.Name)
	}
	if version != tc.Version {
		if !tc.Allows(version) {
			return fmt.Errorf("toolchain %q can't be version %q: it wants %q", tc.Name, version, tc.Want)
		}
		tc.Version, tc.SHA256s = version, nil
	}
	merged := map[string]string{}
	for k, v := range tc.SHA256s {
		merged[k] = v
	}
	for k, v := range sums {
		merged[k] = v
	}
	tc.SHA256s = merged
	if diags := tc.eval(); diags.HasErrors() {
		return diags
	}
	return nil
}

// Unlock forgets what the lock or fetching picked, so it's picked again:
// the sums, and the version when tc picks one.
func (tc *Toolchain) Unlock() {
	if tc.Pinned {
		return
	}
	tc.SHA256s = nil
	if tc.picks {
		tc.Version = ""
	}
	tc.eval()
}

// CompareVersions compares two versions like 1.26.3, -1, 0 or 1. One
// that isn't a version sorts first.
func CompareVersions(a, b string) int {
	va, _ := parseParts(a)
	vb, _ := parseParts(b)
	return va.cmp(vb)
}

// evalSHA256 reads a map of os_arch to hex sha256.
func evalSHA256(a *hclsyntax.Attribute, ctx *hcl.EvalContext) (map[string]string, hcl.Diagnostics) {
	v, diags := a.Expr.Value(ctx)
	if diags.HasErrors() || !known(v) || v.IsNull() {
		return nil, diags
	}
	mv, err := convert.Convert(v, cty.Map(cty.String))
	if err != nil {
		return nil, append(diags, errorAt(a.Expr.Range(), "Incorrect argument type", "sha256 has to be a map of os_arch to the archive's sha256, like { linux_amd64 = \"...\" }."))
	}
	m := map[string]string{}
	for k, e := range mv.AsValueMap() {
		if e.IsNull() {
			return nil, append(diags, errorAt(a.Expr.Range(), "Incorrect argument value", "sha256.%s can't be null.", k))
		}
		s := e.AsString()
		if b, err := hex.DecodeString(s); err != nil || len(b) != 32 {
			return nil, append(diags, errorAt(a.Expr.Range(), "Invalid sha256", "sha256.%s: %q isn't 64 hex digits.", k, s))
		}
		m[k] = s
	}
	return m, diags
}

// checkToolchains checks that every name in names is a declared
// toolchain.
func (w *Workspace) checkToolchains(names []string, ranges []hcl.Range, what string) hcl.Diagnostics {
	var diags hcl.Diagnostics
	for i, n := range names {
		if w.Toolchains[n] == nil {
			diags = append(diags, errorAt(ranges[i], "Unknown toolchain", "%s: there's no toolchain %q; declare it with toolchain %q { ... } in the workspace's %s.", what, n, n, ConfigFile))
		}
	}
	return diags
}
