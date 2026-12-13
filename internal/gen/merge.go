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

	"github.com/zoctl/everything/internal/build"
)

// merge puts the wanted rules into a BUILD.hcl's source and returns it
// formatted. A target of one of gen's kinds gets its srcs and deps
// rewritten, and goes when gen no longer finds it, unless it has more
// than srcs and deps; then gen leaves it and says so. A "# keep"
// comment on a target, or on its srcs or deps, keeps gen's hands off
// it, and one on an element of either list keeps that element. Comments
// and every other target stay as they are. kinds are the ones gen owns
// here.
func merge(file string, old []byte, want []Rule, kinds map[string]bool) ([]byte, []string, error) {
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
		if !kinds[b.Type()] {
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
	owns := func(name string) (bool, map[string]bool) {
		a := b.GetAttribute(name)
		if a == nil {
			return true, nil
		}
		if keep(a.LeadComments()) || keep(a.LineComments()) {
			return false, nil
		}
		return true, keptItems(a.Expr().BuildTokens(nil))
	}
	set := func(name string, toks hclwrite.Tokens) {
		if toks == nil {
			b.RemoveAttribute(name)
			return
		}
		b.SetAttributeRaw(name, toks)
	}
	if ok, kept := owns("srcs"); ok {
		items := r.Srcs
		if len(kept) > 0 {
			items = union(items, keys(kept))
		}
		var srcs hclwrite.Tokens
		switch {
		case len(r.Globs) > 0 && len(items) > 0:
			srcs = hclwrite.TokensForFunctionCall("concat", list(items, kept), globCall(r.Globs))
		case len(r.Globs) > 0:
			srcs = globCall(r.Globs)
		case len(items) > 0:
			srcs = list(items, kept)
		}
		set("srcs", srcs)
	}
	if ok, kept := owns("deps"); ok {
		items := r.Deps
		if len(kept) > 0 {
			items = sortLabels(append(append([]string(nil), items...), keys(kept)...))
		}
		var deps hclwrite.Tokens
		if len(items) > 0 {
			deps = list(items, kept)
		}
		set("deps", deps)
	}
	// A target that compiles C names its toolchains; gen writes them
	// once and leaves them to the file after.
	if r.Cgo && b.GetAttribute("toolchains") == nil {
		b.SetAttributeRaw("toolchains", list([]string{"go", build.CToolchain}, nil))
	}
}

// keptItems are the strings of a list that have a "# keep" comment:
// after them on their line, or on the line above.
func keptItems(toks hclwrite.Tokens) map[string]bool {
	var kept map[string]bool
	add := func(s string) {
		if kept == nil {
			kept = map[string]bool{}
		}
		kept[s] = true
	}
	last, have, next := "", false, false
	for i, t := range toks {
		switch t.Type {
		case hclsyntax.TokenQuotedLit:
			// Only a whole literal: "a.go", not "${x}.go".
			if i == 0 || i+1 >= len(toks) || toks[i-1].Type != hclsyntax.TokenOQuote || toks[i+1].Type != hclsyntax.TokenCQuote {
				continue
			}
			v, diags := hclsyntax.ParseExpression([]byte(`"`+string(t.Bytes)+`"`), "", hcl.InitialPos)
			if diags.HasErrors() {
				continue
			}
			val, diags := v.Value(nil)
			if diags.HasErrors() || !val.Type().Equals(cty.String) || val.IsNull() {
				continue
			}
			last, have = val.AsString(), true
			if next {
				add(last)
				next = false
			}
		case hclsyntax.TokenNewline:
			have = false
		case hclsyntax.TokenComment:
			// A # or // comment holds its line's end.
			if keepRE.Match(bytes.TrimSpace(t.Bytes)) {
				if have {
					add(last)
				} else {
					next = true
				}
			}
			if bytes.HasSuffix(t.Bytes, []byte("\n")) {
				have = false
			}
		}
	}
	return kept
}

func globCall(patterns []string) hclwrite.Tokens {
	return hclwrite.TokensForFunctionCall("glob", list(patterns, nil))
}

// list writes strings as a list, one a line when there's more than one
// or a kept one, which gets its "# keep" back.
func list(items []string, kept map[string]bool) hclwrite.Tokens {
	if len(items) == 1 && !kept[items[0]] {
		return hclwrite.TokensForTuple([]hclwrite.Tokens{hclwrite.TokensForValue(cty.StringVal(items[0]))})
	}
	toks := hclwrite.Tokens{
		{Type: hclsyntax.TokenOBrack, Bytes: []byte("[")},
		{Type: hclsyntax.TokenNewline, Bytes: []byte("\n")},
	}
	for _, s := range items {
		toks = append(toks, hclwrite.TokensForValue(cty.StringVal(s))...)
		toks = append(toks, &hclwrite.Token{Type: hclsyntax.TokenComma, Bytes: []byte(",")})
		if kept[s] {
			toks = append(toks, &hclwrite.Token{Type: hclsyntax.TokenComment, Bytes: []byte("# keep\n"), SpacesBefore: 1})
			continue
		}
		toks = append(toks, &hclwrite.Token{Type: hclsyntax.TokenNewline, Bytes: []byte("\n")})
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
