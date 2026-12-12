package gen

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
)

// merge puts the wanted rules into a BUILD.hcl's source and returns it
// formatted. A target of one of gen's kinds gets its srcs and deps
// rewritten, and goes when gen no longer finds it, unless it has more
// than srcs and deps; then gen leaves it and says so. A "# keep"
// comment on a target, or on its srcs or deps, keeps gen's hands off
// it. Comments and every other target stay as they are.
func merge(file string, old []byte, want []Rule) ([]byte, []string, error) {
	f, diags := hclwrite.ParseConfig(old, file, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, nil, fmt.Errorf("%s: %s", file, diags.Error())
	}
	var warns []string
	body := f.Body()
	wanted := map[string]*Rule{}
	for i := range want {
		wanted[want[i].Name] = &want[i]
	}
	done := map[string]bool{}
	for _, b := range body.Blocks() {
		labels := b.Labels()
		if len(labels) != 1 || b.Type() == "locals" {
			continue
		}
		name := labels[0]
		r := wanted[name]
		if !Kinds[b.Type()] {
			if r != nil {
				warns = append(warns, fmt.Sprintf("%s: %s %q is already a %s, so gen leaves it out", file, r.Kind, name, b.Type()))
				done[name] = true
			}
			continue
		}
		if keep(b.LeadComments()) {
			done[name] = true
			continue
		}
		if r == nil || r.Kind != b.Type() {
			if extra := extraAttrs(b.Body()); len(extra) > 0 {
				if r == nil {
					warns = append(warns, fmt.Sprintf("%s: gen no longer finds %s %q, but it has %s: remove it by hand", file, b.Type(), name, strings.Join(extra, ", ")))
				} else {
					warns = append(warns, fmt.Sprintf("%s: %q is a %s now, but the %s has %s: fix it by hand", file, name, r.Kind, b.Type(), strings.Join(extra, ", ")))
					done[name] = true
				}
				continue
			}
			body.RemoveBlock(b)
			continue
		}
		done[name] = true
		setAttrs(b.Body(), r)
	}
	for i := range want {
		r := &want[i]
		if done[r.Name] {
			continue
		}
		if len(body.Blocks()) > 0 || len(bytes.TrimSpace(old)) > 0 {
			body.AppendNewline()
		}
		b := body.AppendNewBlock(r.Kind, []string{r.Name})
		setAttrs(b.Body(), r)
	}
	return tidy(hclwrite.Format(f.Bytes())), warns, nil
}

// extraAttrs lists a block's attributes other than srcs and deps.
func extraAttrs(b *hclwrite.Body) []string {
	var out []string
	for name := range b.Attributes() {
		if name != "srcs" && name != "deps" {
			out = append(out, name)
		}
	}
	if len(b.Blocks()) > 0 {
		out = append(out, "blocks")
	}
	return out
}

func setAttrs(b *hclwrite.Body, r *Rule) {
	set := func(name string, toks hclwrite.Tokens) {
		if a := b.GetAttribute(name); a != nil && (keep(a.LeadComments()) || keep(a.LineComments())) {
			return
		}
		if toks == nil {
			b.RemoveAttribute(name)
			return
		}
		b.SetAttributeRaw(name, toks)
	}
	var srcs hclwrite.Tokens
	switch {
	case len(r.Globs) > 0 && len(r.Srcs) > 0:
		srcs = hclwrite.TokensForFunctionCall("concat", list(r.Srcs), globCall(r.Globs))
	case len(r.Globs) > 0:
		srcs = globCall(r.Globs)
	case len(r.Srcs) > 0:
		srcs = list(r.Srcs)
	}
	set("srcs", srcs)
	var deps hclwrite.Tokens
	if len(r.Deps) > 0 {
		deps = list(r.Deps)
	}
	set("deps", deps)
}

func globCall(patterns []string) hclwrite.Tokens {
	return hclwrite.TokensForFunctionCall("glob", list(patterns))
}

// list writes strings as a list, one a line when there's more than one.
func list(items []string) hclwrite.Tokens {
	if len(items) == 1 {
		return hclwrite.TokensForTuple([]hclwrite.Tokens{hclwrite.TokensForValue(cty.StringVal(items[0]))})
	}
	toks := hclwrite.Tokens{
		{Type: hclsyntax.TokenOBrack, Bytes: []byte("[")},
		{Type: hclsyntax.TokenNewline, Bytes: []byte("\n")},
	}
	for _, s := range items {
		toks = append(toks, hclwrite.TokensForValue(cty.StringVal(s))...)
		toks = append(toks,
			&hclwrite.Token{Type: hclsyntax.TokenComma, Bytes: []byte(",")},
			&hclwrite.Token{Type: hclsyntax.TokenNewline, Bytes: []byte("\n")},
		)
	}
	return append(toks, &hclwrite.Token{Type: hclsyntax.TokenCBrack, Bytes: []byte("]")})
}

var keepRE = regexp.MustCompile(`^(#|//|/\*)\s*keep\b`)

// keep reports whether comments hold a "# keep".
func keep(toks hclwrite.Tokens) bool {
	for _, t := range toks {
		if t.Type == hclsyntax.TokenComment && keepRE.Match(bytes.TrimSpace(t.Bytes)) {
			return true
		}
	}
	return false
}

var blankRuns = regexp.MustCompile(`\n{3,}`)

// tidy leaves at most one blank line between things, none at the start
// and one newline at the end.
func tidy(src []byte) []byte {
	src = blankRuns.ReplaceAll(src, []byte("\n\n"))
	src = bytes.TrimLeft(src, "\n")
	src = bytes.TrimRight(src, "\n")
	if len(src) == 0 {
		return nil
	}
	return append(src, '\n')
}
