package graph

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/label"
)

// WriteLabels prints one label a line.
func WriteLabels(w io.Writer, ls []label.Label) error {
	bw := bufio.NewWriter(w)
	for _, l := range ls {
		fmt.Fprintln(bw, l)
	}
	return bw.Flush()
}

// WriteKinds prints the kind and label of each target, one a line.
func WriteKinds(w io.Writer, g *Graph, ls []label.Label) error {
	bw := bufio.NewWriter(w)
	for _, l := range ls {
		fmt.Fprintf(bw, "%s %s\n", g.Target(l).Kind, l)
	}
	return bw.Flush()
}

// TargetJSON is a target as `-o json` prints it.
type TargetJSON struct {
	Label      string            `json:"label"`
	Kind       string            `json:"kind"`
	Test       bool              `json:"test,omitempty"`
	Srcs       []string          `json:"srcs,omitempty"`
	SrcTargets []string          `json:"src_targets,omitempty"`
	Deps       []string          `json:"deps,omitempty"`
	Tools      []string          `json:"tools,omitempty"`
	Outs       []string          `json:"outs,omitempty"`
	OutDirs    []string          `json:"out_dirs,omitempty"`
	Toolchains []string          `json:"toolchains,omitempty"`
	Cmd        string            `json:"cmd,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Tags       []string          `json:"tags,omitempty"`
	Platform   map[string]string `json:"platform,omitempty"`
	Location   string            `json:"location"`
}

// Target returns t as JSON prints it.
func Target(t *build.Target) TargetJSON {
	return TargetJSON{
		Label:      t.Label.String(),
		Kind:       t.Kind,
		Test:       t.Test,
		Srcs:       t.Srcs,
		SrcTargets: strs(t.RefsOf(build.Src)),
		Deps:       strs(t.RefsOf(build.Dep)),
		Tools:      strs(t.RefsOf(build.Tool)),
		Outs:       t.Outs,
		OutDirs:    t.OutDirs,
		Toolchains: t.Toolchains,
		Cmd:        t.Cmd,
		Env:        t.Env,
		Tags:       t.Tags,
		Platform:   t.Platform,
		Location:   fmt.Sprintf("%s:%d", t.Range.Filename, t.Range.Start.Line),
	}
}

func strs(ls []label.Label) []string {
	if len(ls) == 0 {
		return nil
	}
	out := make([]string, len(ls))
	for i, l := range ls {
		out[i] = l.String()
	}
	return out
}

// WriteTargetsJSON prints the targets as a JSON array.
func WriteTargetsJSON(w io.Writer, g *Graph, ls []label.Label) error {
	ts := make([]TargetJSON, len(ls))
	for i, l := range ls {
		ts[i] = Target(g.Target(l))
	}
	return writeJSON(w, ts)
}

// GraphJSON is a graph as `graph -o json` prints it.
type GraphJSON struct {
	Nodes []NodeJSON `json:"nodes"`
	Edges []EdgeJSON `json:"edges"`
}

type NodeJSON struct {
	Label string `json:"label"`
	Kind  string `json:"kind"`
}

type EdgeJSON struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"`
}

// WriteGraphJSON prints the targets and the edges between them.
func WriteGraphJSON(w io.Writer, g *Graph, ls []label.Label) error {
	out := GraphJSON{Nodes: []NodeJSON{}, Edges: []EdgeJSON{}}
	for _, l := range ls {
		out.Nodes = append(out.Nodes, NodeJSON{Label: l.String(), Kind: g.Target(l).Kind})
	}
	for _, e := range g.Edges(ls) {
		out.Edges = append(out.Edges, EdgeJSON{From: e.From.String(), To: e.To.String(), Kind: string(e.Kind)})
	}
	return writeJSON(w, out)
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// WriteDot prints the targets and the edges between them for Graphviz.
// Tools are dashed, srcs bold.
func WriteDot(w io.Writer, g *Graph, ls []label.Label) error {
	bw := bufio.NewWriter(w)
	fmt.Fprintln(bw, "digraph everything {")
	fmt.Fprintln(bw, "  node [shape=box];")
	for _, l := range ls {
		fmt.Fprintf(bw, "  %s [label=%s];\n", dotQuote(l.String()), dotQuote(l.String()+"\n"+g.Target(l).Kind))
	}
	for _, e := range g.Edges(ls) {
		style := ""
		switch e.Kind {
		case build.Tool:
			style = " [style=dashed]"
		case build.Src:
			style = " [style=bold]"
		}
		fmt.Fprintf(bw, "  %s -> %s%s;\n", dotQuote(e.From.String()), dotQuote(e.To.String()), style)
	}
	fmt.Fprintln(bw, "}")
	return bw.Flush()
}

func dotQuote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return `"` + r.Replace(s) + `"`
}
