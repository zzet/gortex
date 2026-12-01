package server

import (
	"cmp"
	"container/heap"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"go.uber.org/zap"
)

const (
	constellationNodeLimit  = 1600
	constellationEdgeLimit  = 3000
	constellationCacheLimit = 4
)

type constellationNode struct {
	ID     string         `json:"id"`
	Name   string         `json:"name"`
	Kind   graph.NodeKind `json:"kind"`
	File   string         `json:"file_path,omitempty"`
	Repo   string         `json:"repo_prefix,omitempty"`
	Line   int            `json:"start_line,omitempty"`
	Degree int            `json:"degree"`
	X      int            `json:"x"`
	Y      int            `json:"y"`
}

// Edges contain source index, target index and a cross-repository flag (0/1).
type constellationEdge [3]int

type constellationSnapshot struct {
	Nodes      []constellationNode `json:"nodes"`
	Edges      []constellationEdge `json:"edges"`
	TotalNodes int                 `json:"total_nodes"`
	TotalEdges int                 `json:"total_edges"`
	View       *BaseScopedRider    `json:"view,omitempty"`
}

type constellationEntry struct {
	key      string
	revision uint64
	body     []byte
	etag     string
}

type constellationCache struct {
	mu      sync.Mutex
	entries []constellationEntry
	once    sync.Once
	build   chan struct{}
}

func (c *constellationCache) lookup(key string) (constellationEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.entries {
		if c.entries[i].key == key {
			return c.entries[i], true
		}
	}
	return constellationEntry{}, false
}

func (c *constellationCache) remember(entry constellationEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = slices.DeleteFunc(c.entries, func(old constellationEntry) bool { return old.key == entry.key })
	if len(c.entries) == constellationCacheLimit {
		c.entries = slices.Delete(c.entries, 0, 1)
	}
	c.entries = append(c.entries, entry)
}

func (h *Handler) handleConstellation(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if len(r.URL.RawQuery) > 4096 || len(q["repo"]) > 64 || len(q["kind"]) > 64 {
		WriteJSONError(w, http.StatusBadRequest, "Constellation filters exceed their limits")
		return
	}
	repos, err := h.resolveRepoFilter(strings.TrimSpace(q.Get("project")), "")
	if err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	for _, repo := range q["repo"] {
		if repo = strings.TrimSpace(repo); repo != "" {
			if repos == nil {
				repos = make(map[string]struct{})
			}
			repos[repo] = struct{}{}
		}
	}
	kinds := make(map[string]bool)
	for _, kind := range q["kind"] {
		if kind = strings.TrimSpace(kind); kind != "" {
			kinds[kind] = true
		}
	}
	// A cache key records resolved scope (rather than a potentially changed
	// project configuration) and the request's view selector for the rider.
	keyJSON, _ := json.Marshal([3]any{repos, kinds, requestViewCWD(r)})
	key := string(keyJSON)
	read := h.beginBaseRead(r, strings.TrimSpace(q.Get("repo")), graphview.CapSyntaxGraph, graphview.CapResolutionLocal)
	defer read.release()
	revision, hasRevision := h.graph.(interface{ MutationRevision() uint64 })
	current := func(entry constellationEntry) bool {
		return hasRevision && revision.MutationRevision() == entry.revision && read.pin.ValidateCurrent() != graphview.ErrBaseCorpusChanged
	}
	c := &h.constellation
	if entry, ok := c.lookup(key); ok && current(entry) {
		writeConstellation(w, r, entry, false)
		return
	}
	c.once.Do(func() { c.build = make(chan struct{}, 1) })
	select {
	case c.build <- struct{}{}:
		defer func() { <-c.build }()
	case <-r.Context().Done():
		return
	default:
		if entry, ok := c.lookup(key); ok {
			writeConstellation(w, r, entry, !current(entry))
		} else {
			WriteJSONError(w, http.StatusServiceUnavailable, "Constellation snapshot is being prepared; retry shortly")
		}
		return
	}
	var start uint64
	if hasRevision {
		start = revision.MutationRevision()
	}
	snapshot, err := buildConstellation(r.Context(), h.graph, repos, kinds)
	if r.Context().Err() != nil {
		return
	}
	if err != nil {
		h.logger.Warn("constellation read failed", zap.Error(err))
		WriteJSONError(w, http.StatusInternalServerError, "Constellation snapshot could not be read")
		return
	}
	snapshot.View = read.close()
	changed := (hasRevision && revision.MutationRevision() != start) || (snapshot.View != nil && snapshot.View.BaseChanged)
	if changed {
		if entry, ok := c.lookup(key); ok {
			writeConstellation(w, r, entry, true)
			return
		}
		// SQLite reads both projections in one transaction. A concurrent change
		// can make that snapshot old, but it cannot mix its node/edge positions.
		// A generic graph reader cannot make the same snapshot guarantee.
		if _, ok := h.graph.(constellationReader); !ok {
			WriteJSONError(w, http.StatusServiceUnavailable, "Graph changed during Constellation read; retry shortly")
			return
		}
	}
	body, err := json.Marshal(snapshot)
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, "Constellation encoding failed")
		return
	}
	entry := constellationEntry{key: key, revision: start, body: body, etag: fmt.Sprintf(`"%x"`, sha256.Sum256(body))}
	if hasRevision && !changed {
		c.remember(entry)
	}
	writeConstellation(w, r, entry, changed)
}

func writeConstellation(w http.ResponseWriter, r *http.Request, entry constellationEntry, stale bool) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Add("Access-Control-Expose-Headers", "X-Gortex-Snapshot-Stale")
	if stale {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Gortex-Snapshot-Stale", "true")
	} else {
		w.Header().Set("Cache-Control", "private, no-cache")
		w.Header().Set("ETag", entry.etag)
		for _, tag := range strings.Split(r.Header.Get("If-None-Match"), ",") {
			tag = strings.TrimPrefix(strings.TrimSpace(tag), "W/")
			if tag == entry.etag || tag == "*" {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
	}
	_, _ = w.Write(entry.body)
}

type constellationReader interface {
	ReadConstellation(context.Context, func(graph.Node), func(string, string, bool)) error
}

func buildConstellation(ctx context.Context, store graph.Store, repos map[string]struct{}, kinds map[string]bool) (constellationSnapshot, error) {
	var nodes []constellationNode
	var degree []int
	ids := make(map[string]int)
	var edges []constellationEdge
	acceptNode := func(n graph.Node) {
		ids[n.ID] = len(nodes)
		nodes = append(nodes, constellationNode{ID: n.ID, Name: n.Name, Kind: n.Kind, File: n.FilePath, Line: n.StartLine, Repo: n.RepoPrefix})
		degree = append(degree, 0)
	}
	acceptEdge := func(from, to string, cross bool) {
		a, aok := ids[from]
		b, bok := ids[to]
		if !aok || !bok {
			return
		}
		degree[a]++
		degree[b]++
		flag := 0
		if cross {
			flag = 1
		}
		edges = append(edges, constellationEdge{a, b, flag})
	}
	if reader, ok := store.(constellationReader); ok {
		if err := reader.ReadConstellation(ctx, acceptNode, acceptEdge); err != nil {
			return constellationSnapshot{}, err
		}
	} else {
		for n := range graph.NodesLightSeq(graph.BindReadContext(store, ctx)) {
			if ctx.Err() != nil {
				return constellationSnapshot{}, ctx.Err()
			}
			acceptNode(*n)
		}
		all := store.AllEdges
		if light, ok := store.(graph.LightEdgeScanner); ok {
			all = func() []*graph.Edge { return light.AllEdgesLight() }
		}
		for _, e := range all() {
			if ctx.Err() != nil {
				return constellationSnapshot{}, ctx.Err()
			}
			acceptEdge(e.From, e.To, e.CrossRepo)
		}
	}
	if err := ctx.Err(); err != nil {
		return constellationSnapshot{}, err
	}
	result := constellationSnapshot{Nodes: []constellationNode{}, Edges: []constellationEdge{}, TotalNodes: len(nodes), TotalEdges: len(edges)}
	visible := make([]int, 0, len(nodes))
	for i, n := range nodes {
		if _, ok := repos[n.Repo]; repos != nil && !ok {
			continue
		}
		if len(kinds) > 0 && !kinds[string(n.Kind)] || len(kinds) == 0 && n.Kind == graph.KindFile {
			continue
		}
		visible = append(visible, i)
	}
	slices.SortFunc(visible, func(a, b int) int {
		if order := cmp.Compare(degree[b], degree[a]); order != 0 {
			return order
		}
		return cmp.Compare(nodes[a].ID, nodes[b].ID)
	})
	visible = visible[:min(len(visible), constellationNodeLimit)]
	selected := make([]int, len(nodes))
	for i := range selected {
		selected[i] = -1
	}
	for _, i := range visible {
		selected[i] = len(result.Nodes)
		n := nodes[i]
		n.Degree = degree[i]
		result.Nodes = append(result.Nodes, n)
	}
	ranked := make(constellationEdgeHeap, 0, constellationEdgeLimit)
	// Rank by the degree on the complete corpus, as the browser did before
	// applying display filters. Keep a bounded set rather than sorting all edges.
	for _, e := range edges {
		a, b := selected[e[0]], selected[e[1]]
		if a < 0 || b < 0 || a == b {
			continue
		}
		row := rankedConstellationEdge{constellationEdge{a, b, e[2]}, degree[e[0]] + degree[e[1]]}
		if len(ranked) < constellationEdgeLimit {
			heap.Push(&ranked, row)
		} else if compareConstellationEdge(row, ranked[0]) > 0 {
			ranked[0] = row
			heap.Fix(&ranked, 0)
		}
	}
	slices.SortFunc(ranked, func(a, b rankedConstellationEdge) int { return compareConstellationEdge(b, a) })
	for _, e := range ranked {
		result.Edges = append(result.Edges, e.edge)
	}
	layoutConstellation(ctx, result.Nodes, result.Edges)
	return result, ctx.Err()
}

type rankedConstellationEdge struct {
	edge  constellationEdge
	score int
}
type constellationEdgeHeap []rankedConstellationEdge

func compareConstellationEdge(a, b rankedConstellationEdge) int {
	if order := cmp.Compare(a.score, b.score); order != 0 {
		return order
	}
	return slices.Compare(b.edge[:], a.edge[:])
}
func (h constellationEdgeHeap) Len() int           { return len(h) }
func (h constellationEdgeHeap) Less(i, j int) bool { return compareConstellationEdge(h[i], h[j]) < 0 }
func (h constellationEdgeHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *constellationEdgeHeap) Push(x any)        { *h = append(*h, x.(rankedConstellationEdge)) }
func (h *constellationEdgeHeap) Pop() any          { i := len(*h) - 1; x := (*h)[i]; *h = (*h)[:i]; return x }

// Deterministic bounded force layout: repulsion samples at most 32 points per
// node, and attraction uses one spring per visible undirected pair. Coordinates
// are fixed-point thousandths in a centered 22 by 13 display rectangle.
func layoutConstellation(ctx context.Context, nodes []constellationNode, edges []constellationEdge) {
	type point struct{ x, y float64 }
	n := len(nodes)
	if n < 2 {
		return
	}
	pos, force := make([]point, n), make([]point, n)
	for i := range pos {
		r := math.Sqrt(float64(i) + 0.5)
		theta := float64(i) * 2.399963229728653
		pos[i] = point{r * math.Cos(theta), r * math.Sin(theta)}
	}
	springs := make([][2]int, 0, len(edges))
	seen := make(map[[2]int]bool, len(edges))
	for _, e := range edges {
		k := [2]int{min(e[0], e[1]), max(e[0], e[1])}
		if !seen[k] {
			seen[k] = true
			springs = append(springs, k)
		}
	}
	const rounds = 80
	samples := min(32, n-1)
	for round := range rounds {
		if ctx.Err() != nil {
			return
		}
		for i, p := range pos {
			f := point{-.035 * p.x, -.035 * p.y}
			for s := range samples {
				j := i + 1 + (s*(n-1)/samples+round)%(n-1)
				if j >= n {
					j -= n
				}
				dx, dy := p.x-pos[j].x, p.y-pos[j].y
				rep := 1.4 / (dx*dx + dy*dy + .25)
				f.x += dx * rep
				f.y += dy * rep
			}
			force[i] = f
		}
		for _, e := range springs {
			a, b := e[0], e[1]
			dx, dy := (pos[b].x-pos[a].x)*.055, (pos[b].y-pos[a].y)*.055
			force[a].x += dx
			force[a].y += dy
			force[b].x -= dx
			force[b].y -= dy
		}
		step := .65*(1-float64(round)/rounds) + .04
		for i, f := range force {
			pos[i].x += step * max(-2, min(2, f.x))
			pos[i].y += step * max(-2, min(2, f.y))
		}
	}
	lo, hi := pos[0], pos[0]
	for _, p := range pos {
		lo.x = min(lo.x, p.x)
		lo.y = min(lo.y, p.y)
		hi.x = max(hi.x, p.x)
		hi.y = max(hi.y, p.y)
	}
	scale := min(22000/max(.001, hi.x-lo.x), 13000/max(.001, hi.y-lo.y))
	for i, p := range pos {
		nodes[i].X = int(math.Round((p.x - (lo.x+hi.x)/2) * scale))
		nodes[i].Y = int(math.Round((p.y - (lo.y+hi.y)/2) * scale))
	}
}
