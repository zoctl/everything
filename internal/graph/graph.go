// Package graph checks a workspace's targets as one dependency graph and
// answers questions about it: what a target needs, what needs it, and
// how two are connected.
package graph

import (
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/label"
)

// An Edge is one target using another.
type Edge struct {
	From, To label.Label
	Kind     build.RefKind
}

// A Graph is a set of targets whose refs all resolve, with no cycles.
type Graph struct {
	targets map[label.Label]*build.Target
	labels  []label.Label
	out     map[label.Label][]Edge
	in      map[label.Label][]Edge
}

// New checks targets and returns their graph: every ref has to name a
// target, and nothing can depend on itself.
func New(targets []*build.Target) (*Graph, hcl.Diagnostics) {
	g := &Graph{
		targets: map[label.Label]*build.Target{},
		out:     map[label.Label][]Edge{},
		in:      map[label.Label][]Edge{},
	}
	pkgs := map[string]bool{}
	for _, t := range targets {
		g.targets[t.Label] = t
		g.labels = append(g.labels, t.Label)
		pkgs[t.Label.PkgString()] = true
	}
	sort.Slice(g.labels, func(i, j int) bool { return label.Compare(g.labels[i], g.labels[j]) < 0 })

	var diags hcl.Diagnostics
	for _, l := range g.labels {
		t := g.targets[l]
		for _, r := range t.Refs {
			if g.targets[r.To] == nil {
				why := fmt.Sprintf("there's no target %s in %s", r.To.Name, r.To.PkgString())
				if !pkgs[r.To.PkgString()] {
					why = fmt.Sprintf("%s has no targets", r.To.PkgString())
				}
				diags = append(diags, &hcl.Diagnostic{
					Severity: hcl.DiagError,
					Summary:  "Unknown target",
					Detail:   fmt.Sprintf("%s refers to %s, but %s.", l, r.To, why),
					Subject:  r.Range.Ptr(),
				})
				continue
			}
			e := Edge{From: l, To: r.To, Kind: r.Kind}
			g.out[l] = append(g.out[l], e)
			g.in[r.To] = append(g.in[r.To], e)
		}
	}
	if diags.HasErrors() {
		return nil, diags
	}
	for _, es := range g.in {
		sort.SliceStable(es, func(i, j int) bool { return label.Compare(es[i].From, es[j].From) < 0 })
	}
	if cyc := g.cycle(); cyc != nil {
		names := make([]string, len(cyc))
		for i, l := range cyc {
			names[i] = l.String()
		}
		return nil, hcl.Diagnostics{{
			Severity: hcl.DiagError,
			Summary:  "Dependency cycle",
			Detail:   strings.Join(names, " -> "),
			Subject:  g.refRange(cyc[0], cyc[1]).Ptr(),
		}}
	}
	return g, nil
}

// refRange is where from refers to to.
func (g *Graph) refRange(from, to label.Label) hcl.Range {
	t := g.targets[from]
	for _, r := range t.Refs {
		if r.To == to {
			return r.Range
		}
	}
	return t.Range
}

// cycle returns one dependency cycle, first target repeated at the end,
// or nil.
func (g *Graph) cycle() []label.Label {
	const (
		unseen = iota
		open
		done
	)
	state := map[label.Label]int{}
	var stack, found []label.Label
	var visit func(l label.Label) bool
	visit = func(l label.Label) bool {
		state[l] = open
		stack = append(stack, l)
		for _, e := range g.out[l] {
			switch state[e.To] {
			case open:
				for i := len(stack) - 1; i >= 0; i-- {
					if stack[i] == e.To {
						found = append(append(found, stack[i:]...), e.To)
						return true
					}
				}
			case unseen:
				if visit(e.To) {
					return true
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[l] = done
		return false
	}
	for _, l := range g.labels {
		if state[l] == unseen && visit(l) {
			return found
		}
	}
	return nil
}

// Labels returns every target's label, sorted.
func (g *Graph) Labels() []label.Label { return g.labels }

// Target returns the target labeled l, nil if there's none.
func (g *Graph) Target(l label.Label) *build.Target { return g.targets[l] }

// Out returns the edges from l, in the order its target names them.
func (g *Graph) Out(l label.Label) []Edge { return g.out[l] }

// In returns the edges to l, sorted by where they come from.
func (g *Graph) In(l label.Label) []Edge { return g.in[l] }

// Deps returns what the roots depend on, directly or not, sorted. depth
// limits how many edges away (no limit below 0). A root is in the
// result only when another root depends on it.
func (g *Graph) Deps(roots []label.Label, depth int) []label.Label {
	return g.walk(roots, depth, func(l label.Label) []label.Label {
		return ends(g.out[l], func(e Edge) label.Label { return e.To })
	})
}

// RDeps returns what depends on the roots, directly or not, sorted, as
// Deps does the other way.
func (g *Graph) RDeps(roots []label.Label, depth int) []label.Label {
	return g.walk(roots, depth, func(l label.Label) []label.Label {
		return ends(g.in[l], func(e Edge) label.Label { return e.From })
	})
}

// Closure returns the roots and everything they depend on, sorted.
func (g *Graph) Closure(roots []label.Label) []label.Label {
	set := map[label.Label]bool{}
	for _, l := range roots {
		set[l] = true
	}
	for _, l := range g.Deps(roots, -1) {
		set[l] = true
	}
	return sorted(set)
}

func ends(es []Edge, end func(Edge) label.Label) []label.Label {
	out := make([]label.Label, len(es))
	for i, e := range es {
		out[i] = end(e)
	}
	return out
}

func (g *Graph) walk(roots []label.Label, depth int, next func(label.Label) []label.Label) []label.Label {
	seen := map[label.Label]bool{}
	frontier := roots
	for d := 0; len(frontier) > 0 && (depth < 0 || d < depth); d++ {
		var nf []label.Label
		for _, l := range frontier {
			for _, n := range next(l) {
				if !seen[n] {
					seen[n] = true
					nf = append(nf, n)
				}
			}
		}
		frontier = nf
	}
	return sorted(seen)
}

// Path returns a shortest chain of dependencies from one target to
// another, both included, or nil when from doesn't depend on to.
func (g *Graph) Path(from, to label.Label) []label.Label {
	if from == to {
		return []label.Label{from}
	}
	prev := map[label.Label]label.Label{from: from}
	queue := []label.Label{from}
	for len(queue) > 0 {
		l := queue[0]
		queue = queue[1:]
		for _, e := range g.out[l] {
			if _, ok := prev[e.To]; ok {
				continue
			}
			prev[e.To] = l
			if e.To == to {
				var path []label.Label
				for n := to; n != from; n = prev[n] {
					path = append(path, n)
				}
				path = append(path, from)
				for i, j := 0, len(path)-1; i < j; i, j = i+1, j-1 {
					path[i], path[j] = path[j], path[i]
				}
				return path
			}
			queue = append(queue, e.To)
		}
	}
	return nil
}

// Edges returns the edges between the given targets.
func (g *Graph) Edges(among []label.Label) []Edge {
	in := map[label.Label]bool{}
	for _, l := range among {
		in[l] = true
	}
	var out []Edge
	for _, l := range among {
		for _, e := range g.out[l] {
			if in[e.To] {
				out = append(out, e)
			}
		}
	}
	return out
}

func sorted(set map[label.Label]bool) []label.Label {
	out := make([]label.Label, 0, len(set))
	for l := range set {
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return label.Compare(out[i], out[j]) < 0 })
	return out
}
