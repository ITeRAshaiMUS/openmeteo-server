package searoute

import (
	"math"
	"slices"
)

// Port of geojson-path-finder 2.1.0 (topology, preprocessor, compactor, dijkstra, PathFinder)
// as searoute-ts' lib/finder.js configures it.
//
// JavaScript objects keyed by vertex strings are replaced by int32 vertex ids, and every object
// whose key order the library iterates (Object.keys) is replaced by an ordered slice with the
// same insertion/deletion semantics (updating keeps the position, a re-added key goes last), so
// compaction, phantom nodes and Dijkstra's tie-breaking visit vertices in the same order.

// topology is the network exploded to vertices: geojson-path-finder's createTopology.
type topology struct {
	// coords[id] is the vertex's source coordinate: the *last* network coordinate that rounds to
	// the vertex key (later writes win in the JS object).
	coords [][2]float64
	// ids maps a rounded coordinate (the key c.join(",") of roundCoord(c, 1e-5)) to its id.
	ids   map[[2]float64]int32
	edges []topoEdge
}

type topoEdge struct {
	a, b int32
	pass string
}

const tolerance = 1e-5

// jsRound is JavaScript Math.round (halves toward +Infinity).
func jsRound(x float64) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return x
	}
	r := math.Floor(x)
	if x-r >= 0.5 {
		r++
	}
	return r
}

// roundKey is the vertex key: roundCoord(c, tolerance). Two rounded values give the same JS key
// string exactly when they are equal numbers (-0 and 0 both print "0"), so the pair itself is
// the key once -0 is folded into 0.
func roundKey(c [2]float64) [2]float64 {
	return [2]float64{jsRound(c[0]/tolerance)*tolerance + 0, jsRound(c[1]/tolerance)*tolerance + 0}
}

func buildTopology(feats []feature) *topology {
	t := &topology{ids: make(map[[2]float64]int32, 64000)}
	featIDs := make([][]int32, len(feats))
	for fi, f := range feats {
		ids := make([]int32, len(f.coords))
		for i, c := range f.coords {
			k := roundKey(c)
			id, ok := t.ids[k]
			if !ok {
				id = int32(len(t.coords))
				t.ids[k] = id
				t.coords = append(t.coords, c)
			} else {
				t.coords[id] = c
			}
			ids[i] = id
		}
		featIDs[fi] = ids
	}
	for fi, f := range feats {
		ids := featIDs[fi]
		for i := 1; i < len(ids); i++ {
			t.edges = append(t.edges, topoEdge{a: ids[i-1], b: ids[i], pass: f.pass})
		}
	}
	return t
}

// edge is one entry of a vertex's ordered adjacency. coords (vertex ids) is only used in the
// compacted graph: the source coordinates walked along the edge, excluding its target.
type edge struct {
	to     int32
	w      float64
	coords []int32
}

type adjList []edge

func (l adjList) find(to int32) int {
	for i := range l {
		if l[i].to == to {
			return i
		}
	}
	return -1
}

// weightOf is `obj[to]` (0 when absent, which is falsy like undefined).
func (l adjList) weightOf(to int32) (float64, bool) {
	if i := l.find(to); i >= 0 {
		return l[i].w, true
	}
	return 0, false
}

// set is `obj[to] = e`: update in place, or append.
func (l *adjList) set(e edge) {
	if i := l.find(e.to); i >= 0 {
		(*l)[i] = e
		return
	}
	*l = append(*l, e)
}

// del is `delete obj[to]`.
func (l *adjList) del(to int32) {
	if i := l.find(to); i >= 0 {
		*l = slices.Delete(*l, i, i+1)
	}
}

// pathGraph is a PathFinder instance (one per restriction set). It is immutable after
// construction; per-query phantom nodes live in an overlay, so concurrent queries are safe.
type pathGraph struct {
	topo *topology
	// vertices is the uncompacted graph (graph.vertices); inGraph marks the vertices it holds.
	vertices []adjList
	inGraph  []bool
	// compacted is graph.compactedVertices + compactedCoordinates; isFork marks its vertices.
	compacted []adjList
	isFork    []bool
}

// weightFunc returns the edge weight; 0 means impassable (the edge is not added at all).
type weightFunc func(a, b [2]float64, pass string) float64

func buildPathGraph(t *topology, weight weightFunc) *pathGraph {
	n := len(t.coords)
	g := &pathGraph{
		topo:      t,
		vertices:  make([]adjList, n),
		inGraph:   make([]bool, n),
		compacted: make([]adjList, n),
		isFork:    make([]bool, n),
	}
	// preprocess: reduceEdges. order is Object.keys(graph.vertices).
	order := make([]int32, 0, n)
	for _, e := range t.edges {
		w := weight(t.coords[e.a], t.coords[e.b], e.pass)
		if w == 0 || math.IsNaN(w) {
			continue
		}
		for _, v := range [2]int32{e.a, e.b} {
			if !g.inGraph[v] {
				g.inGraph[v] = true
				order = append(order, v)
			}
		}
		g.vertices[e.a].set(edge{to: e.b, w: w})
		g.vertices[e.b].set(edge{to: e.a, w: w})
	}

	// compactGraph: clone with single-vertex coordinate lists.
	cv := g.compacted
	for _, v := range order {
		src := g.vertices[v]
		l := make(adjList, len(src))
		for i, e := range src {
			l[i] = edge{to: e.to, w: e.w, coords: []int32{v}}
		}
		cv[v] = l
		g.isFork[v] = true
	}
	var toCompact []int32
	for _, v := range order {
		if g.shouldCompact(v) {
			toCompact = append(toCompact, v)
		}
	}
	compact := func(v, nb, other int32) {
		wFromN, _ := cv[nb].weightOf(v)
		if _, has := cv[nb].weightOf(other); has || wFromN == 0 {
			return
		}
		vi := cv[v].find(other)
		ni := cv[nb].find(v)
		coords := make([]int32, 0, len(cv[nb][ni].coords)+len(cv[v][vi].coords))
		coords = append(coords, cv[nb][ni].coords...)
		coords = append(coords, cv[v][vi].coords...)
		cv[nb].set(edge{to: other, w: wFromN + cv[v][vi].w, coords: coords})
	}
	for _, v := range toCompact {
		if len(cv[v]) == 0 {
			continue
		}
		nbrs := make([]int32, len(cv[v]))
		for i, e := range cv[v] {
			nbrs[i] = e.to
		}
		for _, a := range nbrs {
			for _, b := range nbrs {
				if a != b {
					compact(v, a, b)
					compact(v, b, a)
				}
			}
		}
		for _, a := range nbrs {
			cv[a].del(v)
		}
		cv[v] = nil
		g.isFork[v] = false
	}
	// Give the compacted adjacency lists exact capacity so the overlay's appends always copy.
	for i := range cv {
		if cv[i] != nil {
			cv[i] = slices.Clip(cv[i])
		}
	}
	return g
}

func (g *pathGraph) shouldCompact(v int32) bool {
	edges := g.vertices[v]
	switch len(edges) {
	case 1:
		_, back := g.vertices[edges[0].to].weightOf(v)
		return !back
	case 2:
		for _, e := range edges {
			if w, _ := g.vertices[e.to].weightOf(v); w == 0 {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// phantom is the result of compactNode for a start/finish vertex that is not a fork.
type phantom struct {
	edges    adjList // outgoing, keyed by fork, coords [n, c1..ck]
	incoming adjList // keyed by fork, coords reverse([n, c1..ck])
}

func (g *pathGraph) compactNode(key int32, isEnd func(int32) bool) phantom {
	var res phantom
	for _, first := range g.vertices[key] {
		fork, weight, rev, coords, ok := g.findNextFork(key, first.to, isEnd)
		if !ok || fork == key {
			continue
		}
		if i := res.edges.find(fork); i < 0 || res.edges[i].w == 0 || res.edges[i].w > weight {
			c := append([]int32{key}, coords...)
			res.edges.set(edge{to: fork, w: weight, coords: c})
		}
		if !math.IsNaN(rev) {
			if i := res.incoming.find(fork); i < 0 || res.incoming[i].w == 0 || res.incoming[i].w > rev {
				c := append([]int32{key}, coords...)
				slices.Reverse(c)
				res.incoming.set(edge{to: fork, w: rev, coords: c})
			}
		}
	}
	return res
}

func (g *pathGraph) findNextFork(prev, v int32, isEnd func(int32) bool) (int32, float64, float64, []int32, bool) {
	weight, _ := g.vertices[prev].weightOf(v)
	rev, _ := g.vertices[v].weightOf(prev)
	var coords []int32
	var seen map[int32]bool
	for !isEnd(v) {
		if !g.inGraph[v] {
			break
		}
		next := int32(-1)
		for _, e := range g.vertices[v] {
			if e.to != prev {
				next = e.to
				break
			}
		}
		if next < 0 {
			// JS reads edges[undefined] here and the walk degenerates to NaN; the network has
			// no such vertex (non-fork vertices always have two neighbours).
			return v, 0, 0, nil, false
		}
		w, _ := g.vertices[v].weightOf(next)
		weight += w
		rw, _ := g.vertices[next].weightOf(v)
		if rw == 0 {
			rw = math.Inf(1)
		}
		rev += rw
		if seen[v] {
			// A ring without forks. JS also stores the vertex in compactedVertices permanently
			// (a cross-query side effect we deliberately do not reproduce); compaction always
			// leaves one vertex of such a ring in place, so this does not occur on marnet.
			break
		}
		if seen == nil {
			seen = map[int32]bool{}
		}
		seen[v] = true
		coords = append(coords, v)
		prev = v
		v = next
	}
	return v, weight, rev, coords, true
}

// overlay holds the adjacency lists PathFinder._createPhantom adds/changes for one query.
type overlay map[int32]adjList

func (o overlay) adj(g *pathGraph, v int32) adjList {
	if l, ok := o[v]; ok {
		return l
	}
	return g.compacted[v]
}

func (g *pathGraph) createPhantom(n int32, o overlay, isEnd func(int32) bool) {
	if g.isFork[n] {
		return
	}
	ph := g.compactNode(n, isEnd)
	o[n] = slices.Clip(ph.edges)
	for _, in := range ph.incoming {
		f := in.to
		// [sourceCoordinates[f], ...incomingCoordinates[f].slice(0, -1)]
		c := make([]int32, 0, len(in.coords))
		c = append(c, f)
		c = append(c, in.coords[:len(in.coords)-1]...)
		l := slices.Clone(o.adj(g, f)) // never write into the shared base slice
		l.set(edge{to: n, w: in.w, coords: c})
		o[f] = l
	}
}

// findPath is PathFinder.findPath: nil when there is no path (or start/finish are not graph
// vertices). The returned coordinates are source coordinates.
func (g *pathGraph) findPath(a, b [2]float64) [][2]float64 {
	t := g.topo
	start, ok1 := t.ids[roundKey(a)]
	finish, ok2 := t.ids[roundKey(b)]
	if !ok1 || !ok2 || !g.inGraph[start] || !g.inGraph[finish] {
		return nil
	}
	o := overlay{}
	g.createPhantom(start, o, func(v int32) bool { return g.isFork[v] })
	if finish != start { // JS: compactedVertices[finish] already holds the start phantom
		g.createPhantom(finish, o, func(v int32) bool { return g.isFork[v] || v == start })
	}

	path := g.dijkstra(o, start, finish)
	if path == nil {
		return nil
	}
	var out [][2]float64
	for i := 1; i < len(path); i++ {
		l := o.adj(g, path[i-1])
		e := l[l.find(path[i])]
		for _, id := range e.coords {
			out = append(out, t.coords[id])
		}
	}
	return append(out, t.coords[finish])
}

// dijkstra is geojson-path-finder's findPath over a tinyqueue binary heap (ported verbatim so
// equal-cost ties resolve identically). Paths are kept as parent links instead of arrays.
func (g *pathGraph) dijkstra(o overlay, start, end int32) []int32 {
	type state struct {
		cost   float64
		node   int32
		parent int32
	}
	states := []state{{cost: 0, node: start, parent: -1}}
	costs := make(map[int32]float64, 4096)
	costs[start] = 0
	q := tinyQueue{less: func(a, b int32) float64 { return states[a].cost - states[b].cost }}
	q.data = []int32{0}
	for {
		si, ok := q.pop()
		if !ok {
			return nil
		}
		s := states[si]
		if s.node == end {
			var path []int32
			for i := si; i >= 0; i = states[i].parent {
				path = append(path, states[i].node)
			}
			slices.Reverse(path)
			return path
		}
		for _, e := range o.adj(g, s.node) {
			nc := s.cost + e.w
			if old, seen := costs[e.to]; nc < math.Inf(1) && (!seen || nc < old) {
				costs[e.to] = nc
				states = append(states, state{cost: nc, node: e.to, parent: si})
				q.push(int32(len(states) - 1))
			}
		}
	}
}

// tinyQueue is a port of tinyqueue 2.0.3 with compare(a, b) = a.cost - b.cost.
type tinyQueue struct {
	data []int32
	less func(a, b int32) float64
}

func (q *tinyQueue) push(item int32) {
	q.data = append(q.data, item)
	q.up(len(q.data) - 1)
}

func (q *tinyQueue) pop() (int32, bool) {
	if len(q.data) == 0 {
		return 0, false
	}
	top := q.data[0]
	bottom := q.data[len(q.data)-1]
	q.data = q.data[:len(q.data)-1]
	if len(q.data) > 0 {
		q.data[0] = bottom
		q.down(0)
	}
	return top, true
}

func (q *tinyQueue) up(pos int) {
	item := q.data[pos]
	for pos > 0 {
		parent := (pos - 1) >> 1
		cur := q.data[parent]
		if q.less(item, cur) >= 0 {
			break
		}
		q.data[pos] = cur
		pos = parent
	}
	q.data[pos] = item
}

func (q *tinyQueue) down(pos int) {
	n := len(q.data)
	half := n >> 1
	item := q.data[pos]
	for pos < half {
		left := (pos << 1) + 1
		best := q.data[left]
		right := left + 1
		if right < n && q.less(q.data[right], best) < 0 {
			left = right
			best = q.data[right]
		}
		if q.less(best, item) >= 0 {
			break
		}
		q.data[pos] = best
		pos = left
	}
	q.data[pos] = item
}
