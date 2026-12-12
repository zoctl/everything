package build

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// Version is the running everything's version, which required_version
// is checked against. A build without one ("dev") passes every check.
var Version = "dev"

// checkVersion checks required_version, a list of constraints split by
// commas: "1.2.3" or "= 1.2.3", "!=", ">", ">=", "<", "<=", and "~>",
// which lets only the last given part grow ("~> 0.5" is >= 0.5 and < 1,
// "~> 0.5.1" is >= 0.5.1 and < 0.6).
func checkVersion(a *hclsyntax.Attribute, ctx *hcl.EvalContext) hcl.Diagnostics {
	s, diags := evalString(a, ctx)
	if diags.HasErrors() {
		return diags
	}
	cs, err := parseConstraints(s)
	if err != nil {
		return hcl.Diagnostics{errorAt(a.Expr.Range(), "Invalid required_version", "required_version: %v.", err)}
	}
	have, ok := parseVersion(Version)
	if !ok {
		return nil
	}
	for _, c := range cs {
		if !c.allows(have) {
			return hcl.Diagnostics{errorAt(a.Expr.Range(), "Wrong everything version", "This repo needs everything %s, and this one is %s.", s, Version)}
		}
	}
	return nil
}

// RequiredVersion is the required_version a new everything.hcl gets:
// "~> major.minor" of the running everything, "" when it has no
// version.
func RequiredVersion() string {
	v, ok := parseVersion(Version)
	if !ok {
		return ""
	}
	return fmt.Sprintf("~> %d.%d", v[0], v[1])
}

type version [3]int

func (v version) cmp(o version) int {
	for i := range v {
		if v[i] != o[i] {
			if v[i] < o[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// parseVersion reads 1, 1.2 or 1.2.3, with or without a v, and ignores
// what follows a - or +: a build git describe names v0.4.0-3-gabc is
// taken as 0.4.0.
func parseVersion(s string) (version, bool) {
	v, _ := parseParts(s)
	return v, v != (version{-1})
}

// parseParts is parseVersion that also says how many parts were given,
// and returns {-1} when s isn't a version.
func parseParts(s string) (version, int) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if s == "" || len(parts) > 3 {
		return version{-1}, 0
	}
	var v version
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return version{-1}, 0
		}
		v[i] = n
	}
	return v, len(parts)
}

type constraint struct {
	op    string
	v     version
	parts int
}

var versionOps = []string{">=", "<=", "!=", "~>", ">", "<", "="}

func parseConstraints(s string) ([]constraint, error) {
	var out []constraint
	for _, c := range strings.Split(s, ",") {
		c = strings.TrimSpace(c)
		op := "="
		for _, o := range versionOps {
			if rest, ok := strings.CutPrefix(c, o); ok {
				op, c = o, rest
				break
			}
		}
		v, n := parseParts(c)
		if n == 0 {
			return nil, fmt.Errorf("%q isn't a version constraint like \">= 0.5.0\"", strings.TrimSpace(c))
		}
		if op == "~>" && n == 1 {
			return nil, fmt.Errorf("~> %s needs a minor version, as in ~> %d.0", strings.TrimSpace(c), v[0])
		}
		out = append(out, constraint{op: op, v: v, parts: n})
	}
	return out, nil
}

func (c constraint) allows(v version) bool {
	d := v.cmp(c.v)
	switch c.op {
	case "=":
		return d == 0
	case "!=":
		return d != 0
	case ">":
		return d > 0
	case ">=":
		return d >= 0
	case "<":
		return d < 0
	case "<=":
		return d <= 0
	}
	// ~>: at least c.v, below the next version up of the part before
	// the last one given.
	upper := c.v
	upper[c.parts-2]++
	for i := c.parts - 1; i < len(upper); i++ {
		upper[i] = 0
	}
	return d >= 0 && v.cmp(upper) < 0
}
