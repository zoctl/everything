package build

import (
	"encoding/hex"
	"runtime"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
)

// A Toolchain is a toolchain block in the workspace's everything.hcl: an
// archive fetched once, checked against its sha256 and unpacked into the
// cache, whose directories go on the PATH of the actions that name it.
// Actions see no other tools besides the system's /usr/bin and /bin.
type Toolchain struct {
	Name     string
	Version  string
	URL      string            // this platform's, with os, arch and version filled in
	SHA256   string            // this platform's, "" when there's none
	Platform string            // os_arch, the key sha256 is looked up by
	Strip    string            // the directory the archive's files are in, if any
	Path     []string          // directories to put on PATH, after strip
	Env      map[string]string // for the actions using it; part of their key
	Caches   []string          // variables naming a directory kept between actions, outside the key
	Range    hcl.Range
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

var toolchainAttrs = map[string]bool{"version": true, "url": true, "sha256": true, "strip": true, "path": true, "env": true, "caches": true}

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
	tc := &Toolchain{Name: name, Platform: Platform(), Range: b.DefRange()}
	for _, nb := range b.Body.Blocks {
		diags = append(diags, unsupportedBlock(nb, "A toolchain block"))
	}
	vars := map[string]cty.Value{"os": cty.StringVal(runtime.GOOS), "arch": cty.StringVal(runtime.GOARCH)}
	ctx := &hcl.EvalContext{Variables: vars, Functions: funcs()}
	attrs := b.Body.Attributes
	if a := attrs["version"]; a != nil {
		var ds hcl.Diagnostics
		tc.Version, ds = evalString(a, ctx)
		diags = append(diags, ds...)
	}
	vars["version"] = cty.StringVal(tc.Version)
	set := map[string]bool{}
	for _, a := range sortedAttrs(b.Body) {
		if !toolchainAttrs[a.Name] {
			diags = append(diags, unsupportedAttr(a, "A toolchain block"))
			continue
		}
		set[a.Name] = true
		var ds hcl.Diagnostics
		switch a.Name {
		case "url":
			tc.URL, ds = evalString(a, ctx)
		case "sha256":
			tc.SHA256, ds = evalSHA256(a, ctx)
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
				if p == "." {
					continue
				}
				if err := cleanRel(p); err != nil {
					ds = append(ds, errorAt(ranges[i], "Invalid path", "path: %v.", err))
				}
			}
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
	if name == "go" {
		if !set["url"] && tc.Version != "" {
			tc.URL = "https://go.dev/dl/go" + tc.Version + "." + runtime.GOOS + "-" + runtime.GOARCH + ".tar.gz"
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
	if !set["path"] {
		tc.Path = []string{"bin"}
	}
	if tc.URL == "" && !diags.HasErrors() {
		detail := "toolchain %q needs a url, which can use ${version}, ${os} and ${arch}."
		if name == "go" {
			detail = "toolchain %q needs a version, or a url."
		}
		diags = append(diags, errorAt(b.DefRange(), "Missing url", detail, name))
	}
	if !set["sha256"] && !diags.HasErrors() {
		diags = append(diags, errorAt(b.DefRange(), "Missing sha256", "toolchain %q needs sha256 = { %s = \"...\" }, one per platform it runs on.", name, Platform()))
	}
	return tc, diags
}

// evalSHA256 reads a map of os_arch to hex sha256 and returns this
// platform's.
func evalSHA256(a *hclsyntax.Attribute, ctx *hcl.EvalContext) (string, hcl.Diagnostics) {
	v, diags := a.Expr.Value(ctx)
	if diags.HasErrors() || !known(v) || v.IsNull() {
		return "", diags
	}
	mv, err := convert.Convert(v, cty.Map(cty.String))
	if err != nil {
		return "", append(diags, errorAt(a.Expr.Range(), "Incorrect argument type", "sha256 has to be a map of os_arch to the archive's sha256, like { linux_amd64 = \"...\" }."))
	}
	m := map[string]string{}
	for k, e := range mv.AsValueMap() {
		if e.IsNull() {
			return "", append(diags, errorAt(a.Expr.Range(), "Incorrect argument value", "sha256.%s can't be null.", k))
		}
		s := e.AsString()
		if b, err := hex.DecodeString(s); err != nil || len(b) != 32 {
			return "", append(diags, errorAt(a.Expr.Range(), "Invalid sha256", "sha256.%s: %q isn't 64 hex digits.", k, s))
		}
		m[k] = s
	}
	return m[Platform()], diags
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
