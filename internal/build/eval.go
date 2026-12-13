package build

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"
)

// funcs are the functions every file can call. BUILD.hcl adds glob.
func funcs() map[string]function.Function {
	return map[string]function.Function{
		"concat":   stdlib.ConcatFunc,
		"distinct": stdlib.DistinctFunc,
		"format":   stdlib.FormatFunc,
		"join":     stdlib.JoinFunc,
		"length":   stdlib.LengthFunc,
		"lower":    stdlib.LowerFunc,
		"replace":  stdlib.ReplaceFunc,
		"sort":     stdlib.SortFunc,
		"split":    stdlib.SplitFunc,
		"upper":    stdlib.UpperFunc,
	}
}

func errorAt(rng hcl.Range, summary, format string, args ...any) *hcl.Diagnostic {
	return &hcl.Diagnostic{
		Severity: hcl.DiagError,
		Summary:  summary,
		Detail:   fmt.Sprintf(format, args...),
		Subject:  rng.Ptr(),
	}
}

func errorf(summary, format string, args ...any) *hcl.Diagnostic {
	return &hcl.Diagnostic{Severity: hcl.DiagError, Summary: summary, Detail: fmt.Sprintf(format, args...)}
}

func where(r hcl.Range) string {
	return fmt.Sprintf("%s:%d", r.Filename, r.Start.Line)
}

// sortedAttrs returns a body's attributes in source order.
func sortedAttrs(body *hclsyntax.Body) []*hclsyntax.Attribute {
	attrs := make([]*hclsyntax.Attribute, 0, len(body.Attributes))
	for _, a := range body.Attributes {
		attrs = append(attrs, a)
	}
	sort.Slice(attrs, func(i, j int) bool {
		return attrs[i].SrcRange.Start.Byte < attrs[j].SrcRange.Start.Byte
	})
	return attrs
}

func unsupportedAttr(a *hclsyntax.Attribute, where string) *hcl.Diagnostic {
	return errorAt(a.NameRange, "Unsupported argument", "%s doesn't take an argument named %q.", where, a.Name)
}

func unsupportedBlock(b *hclsyntax.Block, where string) *hcl.Diagnostic {
	return errorAt(b.TypeRange, "Unsupported block type", "%s doesn't take %s blocks.", where, b.Type)
}

// known reports whether v holds no unknowns. Unknown values only come
// from expressions that already failed, so callers skip them quietly.
func known(v cty.Value) bool { return v.IsWhollyKnown() }

// evalStrings evaluates a as a list of strings. Each element's range is
// its own when the list is written out, the attribute's otherwise.
func evalStrings(a *hclsyntax.Attribute, ctx *hcl.EvalContext) ([]string, []hcl.Range, hcl.Diagnostics) {
	v, diags := a.Expr.Value(ctx)
	if diags.HasErrors() || !known(v) {
		return nil, nil, diags
	}
	if v.IsNull() {
		return nil, nil, diags
	}
	lv, err := convert.Convert(v, cty.List(cty.String))
	if err != nil {
		return nil, nil, append(diags, errorAt(a.Expr.Range(), "Incorrect argument type", "%s has to be a list of strings.", a.Name))
	}
	var out []string
	for it := lv.ElementIterator(); it.Next(); {
		_, e := it.Element()
		if e.IsNull() {
			return nil, nil, append(diags, errorAt(a.Expr.Range(), "Incorrect argument value", "%s can't hold null.", a.Name))
		}
		out = append(out, e.AsString())
	}
	ranges := make([]hcl.Range, len(out))
	tc, literal := a.Expr.(*hclsyntax.TupleConsExpr)
	for i := range ranges {
		if literal && len(tc.Exprs) == len(out) {
			ranges[i] = tc.Exprs[i].Range()
		} else {
			ranges[i] = a.Expr.Range()
		}
	}
	return out, ranges, diags
}

func evalString(a *hclsyntax.Attribute, ctx *hcl.EvalContext) (string, hcl.Diagnostics) {
	v, diags := a.Expr.Value(ctx)
	if diags.HasErrors() || !known(v) {
		return "", diags
	}
	sv, err := convert.Convert(v, cty.String)
	if err != nil || sv.IsNull() {
		return "", append(diags, errorAt(a.Expr.Range(), "Incorrect argument type", "%s has to be a string.", a.Name))
	}
	return sv.AsString(), diags
}

func evalBool(a *hclsyntax.Attribute, ctx *hcl.EvalContext) (bool, hcl.Diagnostics) {
	v, diags := a.Expr.Value(ctx)
	if diags.HasErrors() || !known(v) {
		return false, diags
	}
	bv, err := convert.Convert(v, cty.Bool)
	if err != nil || bv.IsNull() {
		return false, append(diags, errorAt(a.Expr.Range(), "Incorrect argument type", "%s has to be true or false.", a.Name))
	}
	return bv.True(), diags
}

// evalEnv evaluates a as a map of environment variables.
func evalEnv(a *hclsyntax.Attribute, ctx *hcl.EvalContext) (map[string]string, hcl.Diagnostics) {
	v, diags := a.Expr.Value(ctx)
	if diags.HasErrors() || !known(v) || v.IsNull() {
		return nil, diags
	}
	mv, err := convert.Convert(v, cty.Map(cty.String))
	if err != nil {
		return nil, append(diags, errorAt(a.Expr.Range(), "Incorrect argument type", "%s has to be a map of strings.", a.Name))
	}
	out := map[string]string{}
	for k, e := range mv.AsValueMap() {
		if !validEnvName(k) {
			return nil, append(diags, errorAt(a.Expr.Range(), "Invalid environment variable", "%q isn't a valid environment variable name.", k))
		}
		if e.IsNull() {
			return nil, append(diags, errorAt(a.Expr.Range(), "Incorrect argument value", "%s.%s can't be null.", a.Name, k))
		}
		out[k] = e.AsString()
	}
	return out, diags
}

// ReservedProperty reports whether a platform property is one everything
// sets itself.
func ReservedProperty(name string) bool {
	return name == "toolchains" || name == "network" || strings.HasPrefix(name, "toolchain:")
}

// evalProperties reads platform: a map of property names to strings.
func evalProperties(a *hclsyntax.Attribute, ctx *hcl.EvalContext) (map[string]string, hcl.Diagnostics) {
	v, diags := a.Expr.Value(ctx)
	if diags.HasErrors() || !known(v) || v.IsNull() {
		return nil, diags
	}
	mv, err := convert.Convert(v, cty.Map(cty.String))
	if err != nil {
		return nil, append(diags, errorAt(a.Expr.Range(), "Incorrect argument type", "%s has to be a map of strings, like { OSFamily = \"linux\" }.", a.Name))
	}
	out := map[string]string{}
	for k, e := range mv.AsValueMap() {
		if k == "" || ReservedProperty(k) {
			return nil, append(diags, errorAt(a.Expr.Range(), "Invalid platform property", "%q can't be set: everything fills it in.", k))
		}
		if e.IsNull() {
			return nil, append(diags, errorAt(a.Expr.Range(), "Incorrect argument value", "%s.%s can't be null.", a.Name, k))
		}
		out[k] = e.AsString()
	}
	return out, diags
}

func validEnvName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r == '_', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// cleanRel checks a slash path relative to a package or repo: not
// absolute, no empty, . or .. elements.
func cleanRel(p string) error {
	if p == "" || p == "." {
		return fmt.Errorf("%q isn't a file path", p)
	}
	if strings.HasPrefix(p, "/") {
		return fmt.Errorf("%q is absolute", p)
	}
	if path.Clean(p) != p {
		return fmt.Errorf("%q isn't a clean path (no //, ., .. or trailing /)", p)
	}
	if p == ".." || strings.HasPrefix(p, "../") {
		return fmt.Errorf("%q leaves the package", p)
	}
	return nil
}
